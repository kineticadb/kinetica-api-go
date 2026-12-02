package kinetica

// The BulkInserter's send pipeline: batches handed to the flush workers
// through an unbounded queue, sent and retried, with the results counted,
// the failures queued for the caller, and the timed flush.

import (
	"context"
	"fmt"
	"sync"
	"time"

	"go.uber.org/zap"
)

// ============================================================================
// The job queue
// ============================================================================

// flushJob is a batch handed to the flush workers: the URL it was routed
// against and the cluster that URL belongs to travel with it, as a rebuild
// may have replaced the routing state by the time it is sent, with whether
// it took an in-flight permit and the flush generation it was handed over
// in.
type flushJob struct {
	workerIdx  int
	insertURL  string
	cluster    clusterPosition
	records    []queuedRecord
	permit     bool
	generation uint64
	// failovers is how many failovers the batch's records have been
	// through: those of the batches they were re-routed from.
	failovers int
	// turn is the batch's place among the batches sharing its keys, for an
	// inserter that keeps their order; the batches its records are re-routed
	// into share it.
	turn *batchTurn
	// sole reports a batch cut from the one queue every record goes to: the
	// head node's, or a lone worker rank's (see routingState.soleQueue).
	sole bool
}

// flushTracker counts the batches pending by the flush generation they were
// handed over in, so that a flush waits for the batches handed over before
// it, and not for those producers inserting meanwhile keep handing over.
// Each flush starts a new generation.
type flushTracker struct {
	mu      sync.Mutex
	current uint64
	pending map[uint64]int
	// changed is closed, and replaced, when a generation's batches are done.
	changed chan struct{}
}

func newFlushTracker() *flushTracker {
	return &flushTracker{pending: map[uint64]int{}, changed: make(chan struct{})}
}

// begin counts a batch handed over now, and returns its generation.
func (f *flushTracker) begin() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pending[f.current]++
	return f.current
}

// beginIn counts a batch of an earlier generation: one a batch of it was
// split into.
func (f *flushTracker) beginIn(generation uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pending[generation]++
}

// end counts a batch of a generation done.
func (f *flushTracker) end(generation uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pending[generation]--; f.pending[generation] <= 0 {
		delete(f.pending, generation)
		close(f.changed)
		f.changed = make(chan struct{})
	}
}

// cut ends the current generation, returning it: the batches handed over
// from now on belong to the next one.
func (f *flushTracker) cut() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.current++
	return f.current - 1
}

// doneThrough reports whether every batch of a generation up to through is
// done, and returns the channel closed at the next change otherwise.
func (f *flushTracker) doneThrough(through uint64) (bool, <-chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for generation := range f.pending {
		if generation <= through {
			return false, f.changed
		}
	}
	return true, nil
}

// jobQueue is the unbounded, multi-producer, multi-consumer queue of batches
// for the flush workers: handing a batch over never blocks. Backpressure
// comes from the in-flight permits instead.
//
// With ordered set, for a table with a primary key, a batch is handed out
// only once every batch handed over before it that holds one of its keys is
// done: sent, failed or dropped, together with the batches its records were
// re-routed into. So a later batch's record of a key never lands before an
// earlier batch's, whichever rank either goes to. Batches that share no key
// are handed out at once, to as many workers as there are.
//
// A batch waits in the queue, not on a worker: the workers only ever take
// batches that are ready, so a batch waiting for another never keeps a
// worker from it. A batch only ever waits for batches handed over before it,
// which are being sent, ready or waiting in turn for earlier ones, so the
// earliest of them is always ready or being sent. The batches a batch's
// records are re-routed into wait for nothing: the batch they come from had
// its turn, and keeps it, holding back the batches after it, until they are
// done.
//
// With keyless set too, for an inserter of JSON records, whose keys it does
// not read, there are no keys to tell batches apart by. The batches cut from
// a sole queue, where every record goes, then all share one key, and so are
// sent one at a time in the order they were handed over: a later record of a
// key never lands before an earlier one. The batches of a queue that is one
// of several are handed out at once: their records went to ranks picked at
// random, and so were in no order when they were cut.
type jobQueue struct {
	mu     sync.Mutex
	ready  *sync.Cond
	items  []flushJob
	head   int
	closed bool

	ordered bool
	// keyless reports that the records' keys are not read; set before the
	// first push.
	keyless bool
	// holders maps a key's hash to the turn of the last batch handed over
	// holding the key, of those not yet done. An entry goes once that batch
	// is done, so the map holds the keys of the batches in flight, no more.
	holders map[uint64]*batchTurn
	// holdersPeak is the most keys holders has held since it was made: a
	// map keeps the room it grew to, so one emptied after a peak is made
	// again.
	holdersPeak int
	// waiting holds the turns of the batches waiting for earlier ones.
	waiting map[*batchTurn]struct{}
}

// holdersShrinkPeak is the peak above which an emptied holders map is made
// again.
const holdersShrinkPeak = 1 << 16

// batchTurn is a batch's place among the batches sharing its keys.
type batchTurn struct {
	// keys are the hashes of the batch's records' keys (see orderKey), one
	// per record, as they were registered.
	keys []uint64
	// job is the batch, while it waits.
	job flushJob
	// earlier is the number of earlier batches it waits for.
	earlier int
	// later are the batches that wait for it.
	later []*batchTurn
	// out counts the batch and the batches its records were re-routed into
	// that are not yet done.
	out int
}

// unknownKeyHash is the hash a record whose key is not known is ordered by:
// one all such records share, so that they keep their order among
// themselves.
const unknownKeyHash = ^uint64(0)

// orderKey returns the hash a buffered record is ordered by: its key's
// routing hash, or unknownKeyHash for a record whose key could not be built.
// Records of one primary key share their routing hash, as the shard key is
// part of the primary key; records that share only the hash are kept in
// order too, which costs a wait and changes no row.
func orderKey(entry *queuedRecord) uint64 {
	if entry.key == keyHashed {
		return entry.hash
	}
	return unknownKeyHash
}

// orderKeysPool holds the key slices of the batches done, for reuse.
var orderKeysPool sync.Pool

// newOrderKeys returns an empty key slice, a pooled one if there is one.
func newOrderKeys() []uint64 {
	if pooled, ok := orderKeysPool.Get().(*[]uint64); ok {
		return (*pooled)[:0]
	}
	return nil
}

// orderKeys returns the hashes the records of a batch are ordered by.
func orderKeys(records []queuedRecord) []uint64 {
	keys := newOrderKeys()
	for i := range records {
		keys = append(keys, orderKey(&records[i]))
	}
	return keys
}

// recycleOrderKeys returns a batch's key slice to the pool.
func recycleOrderKeys(keys []uint64) {
	if keys != nil {
		keys = keys[:0]
		orderKeysPool.Put(&keys)
	}
}

// newJobQueue returns an empty queue, keeping batches that share a key in
// order if ordered.
func newJobQueue(ordered bool) *jobQueue {
	q := &jobQueue{ordered: ordered, holders: map[uint64]*batchTurn{}, waiting: map[*batchTurn]struct{}{}}
	q.ready = sync.NewCond(&q.mu)
	return q
}

// push queues a job, and reports false, queueing nothing, once the queue is
// closed. With ordered set, a job holding a key of an earlier batch not yet
// done waits for it; a job with a turn already, one of re-routed records,
// shares that turn and waits for nothing. With keyless set too, a job cut
// from a sole queue holds the one key all such jobs share, and any other has
// no turn.
func (q *jobQueue) push(job flushJob) bool {
	var keys []uint64
	ordered := q.ordered
	if ordered && job.turn == nil {
		switch {
		case !q.keyless:
			keys = orderKeys(job.records)
		case job.sole:
			keys = append(newOrderKeys(), unknownKeyHash)
		default:
			ordered = false
		}
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		recycleOrderKeys(keys)
		return false
	}
	if ordered {
		if job.turn != nil {
			job.turn.out++
		} else {
			turn := &batchTurn{keys: keys, out: 1}
			job.turn = turn
			if q.register(turn) {
				turn.job = job
				q.waiting[turn] = struct{}{}
				return true
			}
		}
	}
	q.items = append(q.items, job)
	q.ready.Signal()
	return true
}

// register makes a turn the last holder of each of its keys, and reports
// whether it must wait: whether a batch handed over before it holding one of
// its keys is not yet done. It waits for the last such batch of each key,
// which itself waits for the one before, and so on. Caller holds the lock.
func (q *jobQueue) register(turn *batchTurn) bool {
	for _, key := range turn.keys {
		holder := q.holders[key]
		if holder == turn {
			continue
		}
		if holder != nil && (len(holder.later) == 0 || holder.later[len(holder.later)-1] != turn) {
			holder.later = append(holder.later, turn)
			turn.earlier++
		}
		q.holders[key] = turn
	}
	q.holdersPeak = max(q.holdersPeak, len(q.holders))
	return turn.earlier > 0
}

// done is told that a worker has finished with a job it popped. With ordered
// set, once the job and the jobs its records were re-routed into are all
// done, the batches waiting for it alone become ready, and its keys are
// forgotten.
func (q *jobQueue) done(job flushJob) {
	turn := job.turn
	if turn == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if turn.out--; turn.out > 0 {
		return
	}
	for _, key := range turn.keys {
		if q.holders[key] == turn {
			delete(q.holders, key)
		}
	}
	if len(q.holders) == 0 && q.holdersPeak > holdersShrinkPeak {
		q.holders, q.holdersPeak = map[uint64]*batchTurn{}, 0
	}
	for _, later := range turn.later {
		if later.earlier--; later.earlier > 0 {
			continue
		}
		// Unless the queue was closed discarding it
		if _, waiting := q.waiting[later]; waiting {
			delete(q.waiting, later)
			q.items = append(q.items, later.job)
			later.job = flushJob{}
			q.ready.Signal()
		}
	}
	turn.later = nil
	recycleOrderKeys(turn.keys)
	turn.keys = nil
	if q.closed {
		// Workers waiting for the jobs that wait stop once there are none
		q.ready.Broadcast()
	}
}

// pop takes the next job ready, waiting for one, and reports false once the
// queue is closed and empty, with no job waiting for an earlier one: the
// workers drain what was queued before stopping.
func (q *jobQueue) pop() (flushJob, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for q.head == len(q.items) && (!q.closed || len(q.waiting) > 0) {
		q.ready.Wait()
	}
	if q.head == len(q.items) {
		return flushJob{}, false
	}
	job := q.items[q.head]
	q.items[q.head] = flushJob{}
	q.head++
	switch {
	case q.head == len(q.items):
		q.items, q.head = q.items[:0], 0
	case q.head >= 64 && 2*q.head >= len(q.items):
		n := copy(q.items, q.items[q.head:])
		clear(q.items[n:])
		q.items, q.head = q.items[:n], 0
	}
	return job, true
}

// close closes the queue; with discard, it also returns the jobs still
// queued, those waiting for earlier ones included, which then are not sent,
// and forgets every key.
func (q *jobQueue) close(discard bool) []flushJob {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	var dropped []flushJob
	if discard {
		dropped = append(dropped, q.items[q.head:]...)
		q.items, q.head = nil, 0
		for turn := range q.waiting {
			dropped = append(dropped, turn.job)
			turn.job = flushJob{}
		}
		clear(q.waiting)
		clear(q.holders)
	}
	q.ready.Broadcast()
	return dropped
}

// len returns the number of jobs ready to be handed out.
func (q *jobQueue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items) - q.head
}

// waitingLen returns the number of jobs waiting for earlier ones.
func (q *jobQueue) waitingLen() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.waiting)
}

// heldKeys returns the number of keys held by the batches not yet done.
func (q *jobQueue) heldKeys() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.holders)
}

// ============================================================================
// Dispatch and permits
// ============================================================================

// dispatch hands a batch, counted in its flush generation when it was cut,
// to the flush workers. It fails once the workers have been told to stop,
// when none would send the batch:
// "BulkInserter for table '<t>' is closed; <n> record(s) were not sent".
func (bi *bulkInserter) dispatch(batch cutBatch, permit bool) error {
	return bi.enqueue(newFlushJob(batch, permit))
}

// dispatchIn hands over records of the batch from: those re-routed once its
// retries ran out, as a batch of its flush generation, which a flush waiting
// for it waits for, with the failovers they have been through, and with its
// turn among the batches sharing its keys.
func (bi *bulkInserter) dispatchIn(from *flushJob, batch cutBatch, permit bool, failovers int) error {
	bi.flushes.beginIn(from.generation)
	batch.generation = from.generation
	job := newFlushJob(batch, permit)
	job.failovers = failovers
	job.turn = from.turn
	return bi.enqueue(job)
}

// newFlushJob returns the job of a batch, which carries the URL of the
// queue it was cut from, and the cluster that queue was built for.
func newFlushJob(batch cutBatch, permit bool) flushJob {
	_, sole := batch.routing.soleQueue()
	return flushJob{workerIdx: batch.workerIdx, insertURL: batch.insertURL(), cluster: batch.routing.cluster,
		records: batch.records, permit: permit, generation: batch.generation, sole: sole}
}

// enqueue queues a job counted in its generation, or, once the workers have
// been told to stop, refuses it and undoes the count.
func (bi *bulkInserter) enqueue(job flushJob) error {
	if !bi.closed.Load() {
		bi.pendingBatches.Add(1)
		if bi.jobs.push(job) {
			return nil
		}
		bi.pendingBatches.Add(-1)
	}
	bi.releasePermit(job.permit)
	bi.flushes.end(job.generation)
	return bi.closedError(len(job.records))
}

// finishJob counts a job done: its permit returned first, so that a flush
// that sees its batches done sees their permits back.
func (bi *bulkInserter) finishJob(job flushJob) {
	bi.releasePermit(job.permit)
	bi.pendingBatches.Add(-1)
	bi.flushes.end(job.generation)
}

// closedError refuses n records after the inserter has been closed, or, for
// n of 0, a call that brings none: "BulkInserter for table '<t>' is closed".
func (bi *bulkInserter) closedError(n int) error {
	if n == 0 {
		return NewError(KindConfig, fmt.Sprintf("BulkInserter for table '%s' is closed", bi.tableName))
	}
	return NewError(KindConfig, fmt.Sprintf("BulkInserter for table '%s' is closed; %d record(s) were not sent",
		bi.tableName, n))
}

// tryPermit takes an in-flight permit if one is free, without waiting. The
// non-blocking paths send a batch either way, so the permits bound
// InsertWithBackpressure alone.
func (bi *bulkInserter) tryPermit() bool {
	select {
	case bi.permits <- struct{}{}:
		return true
	default:
		return false
	}
}

// acquirePermit waits for an in-flight permit, and reports false, with ctx's
// error, if ctx ends first.
func (bi *bulkInserter) acquirePermit(ctx context.Context) (bool, error) {
	if bi.tryPermit() {
		return true, nil
	}
	select {
	case bi.permits <- struct{}{}:
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// releasePermit returns a batch's permit, if it took one.
func (bi *bulkInserter) releasePermit(permit bool) {
	if permit {
		<-bi.permits
	}
}

// waitForFlushedBatches waits until every batch handed over in a flush
// generation up to through has succeeded or been queued as an error,
// rerouted batches included, logging every 10 seconds while it waits. It
// returns ctx's error if ctx ends first.
func (bi *bulkInserter) waitForFlushedBatches(ctx context.Context, through uint64) error {
	const logInterval = 10 * time.Second
	lastLog := time.Now()
	for {
		done, changed := bi.flushes.doneThrough(through)
		if done {
			return nil
		}
		timer := time.NewTimer(max(logInterval-time.Since(lastLog), 0))
		select {
		case <-changed:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
			bi.logger().Sugar().Debugf("Waiting for %d pending batches to complete... (%d inserted, %d updated so far)",
				bi.pendingBatches.Load(), bi.GetCountInserted(), bi.GetCountUpdated())
			lastLog = time.Now()
		}
		timer.Stop()
	}
}

// dispatchBuffered hands every buffered stripe, or with onlyFull only those
// that have reached the batch size, to the flush workers, and returns how
// many batches it handed over. In stop-on-error mode it discards them
// instead.
//
// A rebuild publishes its routing state before it moves the old state's
// records into it, retiring the stripes it drains. So a pass waits for the
// state it visits to have taken them, and is repeated over the new state if
// a rebuild replaced the one it visited: the records the rebuild moved out
// of the stripes not yet visited are then found where they went.
func (bi *bulkInserter) dispatchBuffered(onlyFull bool) (int, error) {
	n := 0
	for {
		routing := bi.routing.Load()
		<-routing.requeued
		for workerIdx, queue := range routing.queues {
			if handed, err := bi.dispatchQueue(routing, workerIdx, queue, onlyFull); handed > 0 || err != nil {
				n += handed
				if err != nil {
					return n, err
				}
			}
		}
		if bi.routing.Load() == routing {
			return n, nil
		}
	}
}

// dispatchQueue is dispatchBuffered's pass over one queue. A stripe with
// nothing to take is skipped without its lock, so that a producer inserting
// alone rarely finds stripe 0 held; while the pass is under way, one that
// does waits for it (see rankQueue.lock).
func (bi *bulkInserter) dispatchQueue(routing *routingState, workerIdx int, queue *rankQueue, onlyFull bool) (int, error) {
	queue.passes.Add(1)
	defer queue.passes.Add(-1)
	n := 0
	for i := range queue.stripes {
		s := &queue.stripes[i]
		if !shouldTakeQueue(int(s.n.Load()), bi.batchSize, onlyFull) && !(s.n.Load() > 0 && bi.simulateErrorMode.Load()) {
			continue
		}
		s.mu.Lock()
		if bi.simulateErrorMode.Load() {
			clear(s.records)
			s.records = s.records[:0]
			s.n.Store(0)
			s.mu.Unlock()
			continue
		}
		if !shouldTakeQueue(len(s.records), bi.batchSize, onlyFull) {
			s.mu.Unlock()
			continue
		}
		// Handed over before the stripe is unlocked, so that a batch the
		// producer cuts from what it holds after is handed over after it
		n++
		err := bi.dispatch(bi.takeLocked(routing, workerIdx, s), bi.tryPermit())
		s.mu.Unlock()
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// ============================================================================
// The flush workers
// ============================================================================

// startWorkers starts n flush workers.
func (bi *bulkInserter) startWorkers(n int) {
	for i := 0; i < n; i++ {
		bi.workersWG.Add(1)
		go bi.flushWorker()
	}
}

// flushWorker sends the batches handed over until the inserter closes and
// the queue is empty.
func (bi *bulkInserter) flushWorker() {
	defer bi.workersWG.Done()
	for {
		job, ok := bi.jobs.pop()
		if !ok {
			return
		}
		bi.doInsert(job)
		bi.jobs.done(job)
		bi.finishJob(job)
	}
}

// batchRequest is a batch ready to send: the /insert/records body,
// Snappy-compressed if snappy, kept so that a retry sends the same bytes,
// with the records that did not encode; or a JSON batch's array.
type batchRequest struct {
	body     []byte
	snappy   bool
	failures []encodeFailure
	json     bool
	payload  string
}

// batchOutcome is what the server reported for a batch it took. info is an
// Avro batch's; a JSON batch's is not read.
type batchOutcome struct {
	inserted, updated int64
	info              map[string]string
	// jsonWarnings are a JSON batch's warnings, from its answer's data
	jsonWarnings []string
}

// doInsert sends one batch.
func (bi *bulkInserter) doInsert(job flushJob) {
	ctx := context.Background()
	batchStart := time.Now()
	n := len(job.records)
	defer bi.recycleBatch(job.records)

	// In stop-on-error mode a batch not yet sent is dropped
	if bi.simulateErrorMode.Load() {
		return
	}

	// A fail-back moves the connection without a failure here: notice it by
	// the connection's URL having changed, and rebuild for the cluster now in
	// use before sending; so too when an update gave up because the
	// connection moved under it
	if bi.mayBeStale() {
		if _, err := bi.updateShardMapping(ctx, true); err != nil {
			// The failure's message, with no URL
			message := ErrorMessage(err)
			bi.queueError("", job.insertURL, recordsOf(job.records), message, err)
			bi.notify(&BatchInsertionResult{WorkerURL: job.insertURL, BatchSize: n, ErrorMessage: message})
			return
		}
	}

	// A batch cut for a cluster the inserter has failed over from since goes
	// to the cluster in use at once, keeping its turn, rather than to the
	// cluster that failed, with every re-send, before being re-routed: a hot
	// key's batches would pay those re-sends one after another. After
	// fail-backs alone the cluster left may well be up, and the batch goes
	// where it was routed.
	if routing := bi.routing.Load(); job.cluster.headURL != nil && routing.cluster.headURL != nil &&
		job.cluster.switches != routing.cluster.switches {
		bi.logger().Sugar().Debugf("The batch was routed for cluster %s, which the inserter has since failed over "+
			"from; re-routing its %d record(s) for the cluster in use", job.cluster.headURL, n)
		bi.rerouteRecords(&job, job.failovers)
		return
	}

	encodeStart := time.Now()
	req, err := bi.buildBatchRequest(job.records)
	encodeTime := time.Since(encodeStart)
	if err != nil {
		message := ErrorMessage(err)
		bi.queueError(bi.headURL(), job.insertURL, recordsOf(job.records), message, err)
		bi.notify(&BatchInsertionResult{WorkerURL: job.insertURL, BatchSize: n, ErrorMessage: message,
			EncodeTime: encodeTime, TotalTime: encodeTime})
		return
	}
	bi.sendBatch(ctx, job, req, batchStart, encodeTime)
}

// buildBatchRequest builds a batch's request: the records' JSON array, or the
// /insert/records body with the records encoded into it, compressed when
// Snappy applies.
func (bi *bulkInserter) buildBatchRequest(records []queuedRecord) (req *batchRequest, err error) {
	if bi.json {
		return &batchRequest{json: true, payload: jsonPayload(records)}, nil
	}
	defer func() {
		// A record whose encoding panics fails its batch, not the worker
		if r := recover(); r != nil {
			req, err = nil, NewError(KindAvro, fmt.Sprintf("Avro encoding task failed: %v", r))
		}
	}()
	body, failures := bi.encodeInsertBody(records)
	body, snappy := bi.kinetica.compressRequestBody(body, insertRecordsEndpoint.compress)
	return &batchRequest{body: body, snappy: snappy, failures: failures}, nil
}

// sendBatch sends a batch, failing over where it must, and reports how it
// went:
//
//   - the batch goes out with its own budget of re-sends to the same server,
//     GetMaxRetries, in place of the connection's, which the transport spends
//     as the request retry rules say; this layer re-sends nothing itself, so
//     re-sends never multiply. A batch into a table with a primary key is
//     repeatable;
//   - success: the counts, the response's record errors and warnings, the
//     listener, and the shard mapping refreshed if the server rerouted data.
//     A batch re-sent after a failure that leaves an earlier copy's outcome
//     unknown reports its primary key collisions as records that may
//     already have been stored, not as rejected ones;
//   - anything but a connection failure or an exit fails the batch at once;
//   - a connection failure or an exit that the transport's re-sends did not
//     get past fails the batch on a lone cluster ("Insertion failed.
//     ..."), and in an HA ring fails over and re-routes the batch's
//     records, which go out as new batches; records that have failed over as
//     many times as there are clusters give up instead, and a batch routed
//     for a cluster since left only re-routes its records.
func (bi *bulkInserter) sendBatch(ctx context.Context, job flushJob, req *batchRequest, batchStart time.Time,
	encodeTime time.Duration) {
	log := bi.logger().Sugar()
	n := len(job.records)
	workerURL := job.insertURL
	networkStart := time.Now()
	policy := &retryPolicy{budget: int(bi.maxRetries.Load()), repeatable: bi.primaryKeyTable}

	var failure error
	// failureURL is the head node URL a failure is reported with, read when
	// the batch fails
	var failureURL string
	// The head node URL a record error reports: the connection's when the
	// batch is sent
	sentHeadURL := urlText(bi.kinetica.getURL())
	outcome, err := bi.submitBatch(withRetryPolicy(ctx, policy), workerURL, req, n)
	switch {
	case err == nil:
		// An info whose record errors cannot be read fails the batch
		var recordErrors []recordError
		var messages []string
		if outcome.info != nil {
			recordErrors, messages, err = recordErrorsFromInfo(outcome.info, req.failures, n)
		}
		if err == nil {
			var warnings []InsertWarning
			if req.json {
				// A JSON answer's warnings are read only for the primary key
				// collisions of a batch re-sent after an uncertain failure
				_, _, warnings = possiblyStored(policy.uncertainFailure, sentHeadURL, job.records, nil, outcome.jsonWarnings)
			} else {
				var stored []InsertWarning
				recordErrors, messages, stored = possiblyStored(policy.uncertainFailure, sentHeadURL, job.records,
					recordErrors, messages)
				for _, message := range messages {
					warnings = append(warnings, InsertWarning{URL: sentHeadURL, Message: message})
				}
				warnings = append(warnings, stored...)
			}
			bi.batchSucceeded(ctx, job, outcome, recordErrors, warnings, sentHeadURL, batchStart, encodeTime, networkStart, 0)
			return
		}
		log.Warnf("Batch insert to %s failed: %s", workerURL, err)
		failure, failureURL = err, bi.headURL()
	case !isBulkConnectionError(err):
		log.Warnf("Batch insert to %s failed: %s", workerURL, err)
		failure, failureURL = err, bi.headURL()
	case bi.kinetica.GetHARingSize() <= 1:
		log.Warnf("Batch insert to %s failed: %s", workerURL, err)
		failure = NewCausedError("Insertion failed.  Original causes encountered by workers: "+
			originalCauses(workerURL, err), err)
		failureURL = bi.headURL()
	default:
		log.Debugf("Batch insert to %s failed: %s; attempting HA failover...", workerURL, err)
		// A failed failover, or a failed rebuild after one, is reported with
		// the head node URL taken before failing over
		headBefore := bi.headURL()
		stale, failoverErr := bi.handleConnectionError(ctx, err, workerURL, &job)
		if failoverErr != nil {
			failure, failureURL = failoverErr, headBefore
			break
		}
		// Route each failed record again through the new cluster's state;
		// they go out as batches of their own, each with its own budget
		failovers := job.failovers
		if stale {
			log.Debugf("Re-routing the batch's %d record(s) for the cluster in use", n)
		} else {
			log.Debugf("HA failover completed; re-routing the batch's %d record(s)", n)
			failovers++
		}
		bi.rerouteRecords(&job, failovers)
		return
	}

	// The batch failed
	message := ErrorMessage(failure)
	bi.queueError(failureURL, workerURL, recordsOf(job.records), message, failure)
	bi.notify(&BatchInsertionResult{
		WorkerURL:    workerURL,
		BatchSize:    n,
		ErrorMessage: message,
		EncodeTime:   encodeTime,
		NetworkTime:  time.Since(networkStart),
		TotalTime:    time.Since(batchStart),
	})
	log.Warnf("Batch of %d records failed: %s", n, message)
}

// possiblyStored reports the primary key collisions a batch met when it was
// re-sent after uncertainFailure, a failure that leaves an earlier copy's
// outcome unknown, as records that may already have been stored rather than as
// rejected ones: each record the reply names, or the batch as a whole where
// it names none. It returns the record errors and warnings left once the
// collisions are taken out, and the possibly-stored warnings to report in
// their place, each with headURL, the head node URL of the cluster the batch
// was sent to, and the records it concerns: the record named, or all of
// records, the batch's. A batch not re-sent so ("") keeps its errors and
// warnings as they are, and has none.
func possiblyStored(uncertainFailure, headURL string, records []queuedRecord, recordErrors []recordError,
	warnings []string) (kept []recordError, keptWarnings []string, stored []InsertWarning) {
	if uncertainFailure == "" {
		return recordErrors, warnings, nil
	}
	note := "may already have been stored by an earlier copy of the batch, which was re-sent after: " + uncertainFailure
	for _, e := range recordErrors {
		if isPrimaryKeyCollision(e.message) {
			warning := InsertWarning{URL: headURL, Message: fmt.Sprintf("Record %d %s", e.index, note)}
			if e.index >= 0 && e.index < len(records) {
				warning.Records = []any{records[e.index].record}
			}
			stored = append(stored, warning)
		} else {
			kept = append(kept, e)
		}
	}
	collided := false
	for _, w := range warnings {
		if isPrimaryKeyCollision(w) {
			collided = true
		} else {
			keptWarnings = append(keptWarnings, w)
		}
	}
	if collided {
		stored = append(stored, InsertWarning{URL: headURL, Message: "Records the server reported as already existing " + note,
			Records: recordsOf(records)})
	}
	return kept, keptWarnings, stored
}

// batchSucceeded counts a batch the server took, queues its record errors
// and warnings, tells the listener, and refreshes the shard mapping if the
// server rerouted its data. sentHeadURL is the connection's head node URL
// when the batch was sent.
func (bi *bulkInserter) batchSucceeded(ctx context.Context, job flushJob, outcome batchOutcome, recordErrors []recordError,
	warnings []InsertWarning, sentHeadURL string, batchStart time.Time, encodeTime time.Duration, networkStart time.Time,
	attempt int) {
	networkTime, totalTime := time.Since(networkStart), time.Since(batchStart)
	bi.countInserted.Add(outcome.inserted)
	bi.countUpdated.Add(outcome.updated)

	// With returnIndividualErrors, each record error switches stop-on-error
	// mode on
	for _, e := range recordErrors {
		if bi.returnIndividualErrors {
			bi.simulateErrorMode.Store(true)
		}
		bi.queueRecordError(sentHeadURL, job.insertURL, job.records[e.index].record, e.message)
	}
	bi.queueWarnings(warnings)

	if log := bi.logger(); log.Core().Enabled(zap.DebugLevel) {
		log.Sugar().Debugf("Batch complete: sent=%d inserted=%d updated=%d encode=%.1fms network=%.1fms total=%.1fms worker=%d",
			len(job.records), outcome.inserted, outcome.updated, milliseconds(encodeTime), milliseconds(networkTime),
			milliseconds(totalTime), job.workerIdx)
	}
	bi.notify(&BatchInsertionResult{
		WorkerURL:     job.insertURL,
		BatchSize:     len(job.records),
		CountInserted: outcome.inserted,
		CountUpdated:  outcome.updated,
		Success:       true,
		EncodeTime:    encodeTime,
		NetworkTime:   networkTime,
		TotalTime:     totalTime,
		Attempt:       attempt,
	})

	// The server took the batch but rerouted it: shards are being
	// rebalanced and the mapping is stale, so refresh it, and rebuild the
	// queues for the ranks now holding the shards. The batch succeeded; a
	// refresh that fails is an error of its own, with no records, for the
	// next flush to return.
	if isDataRerouted(outcome.info) {
		bi.logger().Sugar().Debugf("Server reported rerouted data for table '%s'; refreshing shard mapping", bi.tableName)
		headBefore := bi.headURL()
		if _, err := bi.updateShardMapping(ctx, true); err != nil {
			bi.logger().Sugar().Warnf("Failed to refresh shard mapping for table '%s' after the server reported rerouted data: %s",
				bi.tableName, err)
			bi.queueError(headBefore, job.insertURL, nil, ErrorMessage(err), err)
		}
	}
}

// submitBatchToURL sends a batch once to url, with no failover: an Avro batch
// or a JSON batch.
func (bi *bulkInserter) submitBatchToURL(ctx context.Context, url string, req *batchRequest, recordCount int) (batchOutcome, error) {
	if req.json {
		answer, err := bi.insertJSONBatch(ctx, url, req.payload)
		if err != nil {
			return batchOutcome{}, err
		}
		inserted, updated, err := jsonInsertCounts(answer, recordCount)
		return batchOutcome{inserted: inserted, updated: updated, jsonWarnings: jsonInsertWarnings(answer)}, err
	}
	var resp InsertRecordsResponse
	if err := bi.kinetica.submitEncodedRequestRaw(ctx, url, req.body, req.snappy, insertRecordsEndpoint.responseSchema(),
		&resp); err != nil {
		return batchOutcome{}, err
	}
	info := resp.Info
	if info == nil {
		info = map[string]string{}
	}
	return batchOutcome{inserted: int64(resp.CountInserted), updated: int64(resp.CountUpdated), info: info}, nil
}

// milliseconds is d in milliseconds.
func milliseconds(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// recordsOf returns the records of a batch.
func recordsOf(entries []queuedRecord) []any {
	records := make([]any, len(entries))
	for i := range entries {
		records[i] = entries[i].record
	}
	return records
}

// ============================================================================
// Errors, warnings and the listener
// ============================================================================

// queueError queues a failure, a batch that failed or records that could
// not be routed, for the next flush's InsertErrors and for DrainErrors, and
// hands it, with its records, to the DLQ. headURL is the URL reported for
// it, and workerURL the one the records went to. The error queue is
// unbounded, and holds these failures as well as the record errors.
func (bi *bulkInserter) queueError(headURL, workerURL string, records []any, message string, cause error) {
	bi.queueInsertError(headURL, workerURL, records, message, cause, true)
}

// queueRecordError queues a record error for DrainErrors alone, not for a
// flush to return, and hands it to the DLQ.
func (bi *bulkInserter) queueRecordError(headURL, workerURL string, record any, message string) {
	bi.queueInsertError(headURL, workerURL, []any{record}, message, nil, false)
}

// queueInsertError is queueError, and with raised false queueRecordError.
func (bi *bulkInserter) queueInsertError(headURL, workerURL string, records []any, message string, cause error, raised bool) {
	insertError := InsertError{
		URL:         headURL,
		WorkerURL:   workerURL,
		Records:     records,
		RecordCount: len(records),
		Message:     message,
		Timestamp:   time.Now(),
		Cause:       cause,
	}
	bi.errMu.Lock()
	bi.errs = append(bi.errs, insertError)
	if raised {
		bi.failures = append(bi.failures, insertError)
	}
	bi.errMu.Unlock()
	if len(records) > 0 {
		bi.sendToDLQ(FailedBatch{URL: workerURL, Records: records, Err: &insertError})
	}
}

// takeFailures returns the InsertErrors of the failures queued since the
// last call, as a flush returns it, and nil if there are none.
func (bi *bulkInserter) takeFailures() error {
	bi.errMu.Lock()
	failures := bi.failures
	bi.failures = nil
	bi.errMu.Unlock()
	if e := newInsertErrors(failures); e != nil {
		return e
	}
	return nil
}

// headURL returns the head node URL of the cluster the inserter last built
// for, as reported for a batch that failed, or "" for none.
func (bi *bulkInserter) headURL() string { return urlText(bi.currentHeadNodeURL()) }

// queueWarnings queues warnings for DrainWarnings.
func (bi *bulkInserter) queueWarnings(warnings []InsertWarning) {
	if len(warnings) == 0 {
		return
	}
	bi.errMu.Lock()
	bi.warnings = append(bi.warnings, warnings...)
	bi.errMu.Unlock()
}

// sendToDLQ hands a failure to the DLQ without blocking: nobody has to read
// it, and a flush worker waiting on it would stop sending. A failure it has
// no room for is logged and dropped from it.
func (bi *bulkInserter) sendToDLQ(failed FailedBatch) {
	bi.dlqMu.Lock()
	defer bi.dlqMu.Unlock()
	if !bi.dlqOpen {
		return
	}
	select {
	case bi.dlq <- failed:
	default:
		bi.logger().Sugar().Errorf("DLQ is full; dropping a failed batch of %d records for %s: %v",
			len(failed.Records), failed.URL, failed.Err)
	}
}

// closeDLQ closes the DLQ, once.
func (bi *bulkInserter) closeDLQ() {
	bi.dlqMu.Lock()
	defer bi.dlqMu.Unlock()
	if bi.dlqOpen {
		bi.dlqOpen = false
		close(bi.dlq)
	}
}

// notify tells the listener of a batch.
func (bi *bulkInserter) notify(result *BatchInsertionResult) {
	if bi.listener != nil {
		bi.listener.OnBatchInserted(result)
	}
}

// logger returns the client's logger.
func (bi *bulkInserter) logger() *zap.Logger { return bi.kinetica.Logger() }

// ============================================================================
// Timed flush
// ============================================================================

// startTimedFlush schedules the timed flush the options ask for, if their
// interval is positive: a run every interval, the next one an interval after
// the last finished (a fixed delay). Each run
// reads the options then: with FlushWhenFull, only full stripes are sent,
// otherwise every buffered record. A run hands its batches off rather than
// waiting for them; a failure is logged, and the schedule goes on.
func (bi *bulkInserter) startTimedFlush(restart bool) {
	bi.timedMu.Lock()
	defer bi.timedMu.Unlock()
	bi.startTimedFlushLocked(restart)
}

// startTimedFlushLocked is startTimedFlush, for a caller holding timedMu.
func (bi *bulkInserter) startTimedFlushLocked(restart bool) {
	log := bi.logger().Sugar()
	interval := bi.flushOptions.GetFlushInterval()
	if interval <= 0 {
		log.Debug("Timed flush turned off, flush interval set to negative value")
		return
	}
	if restart {
		log.Debugf("Timed flush restarted, flush interval set to <%d>", interval)
	} else {
		log.Debugf("Timed flush turned on, flush interval set to <%d>", interval)
	}
	if bi.closing.Load() {
		return
	}
	stop := make(chan struct{})
	bi.timedStop = stop
	bi.timedRunning.Store(true)
	go bi.timedFlushLoop(stop, time.Duration(interval)*time.Second)
}

// timedFlushLoop runs the timed flush until it is stopped, replaced or the
// inserter closes.
func (bi *bulkInserter) timedFlushLoop(stop <-chan struct{}, interval time.Duration) {
	log := bi.logger().Sugar()
	defer log.Debug("Timed flush task stopped")
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-timer.C:
		case <-stop:
			return
		case <-bi.done:
			return
		}
		if !bi.timedFlushRun() {
			return
		}
		timer.Reset(interval)
	}
}

// timedFlushRun is one run of the timed flush, and reports false, doing
// nothing, once the timed flush is stopped or the inserter closed.
//
// It runs under timedRunMu, which the shutdown takes too, so that the
// shutdown waits for a run under way, whose batches are then handed over
// before the workers stop rather than refused, and no run follows it.
func (bi *bulkInserter) timedFlushRun() bool {
	bi.timedRunMu.Lock()
	defer bi.timedRunMu.Unlock()
	if !bi.timedRunning.Load() || bi.closed.Load() {
		return false
	}
	log := bi.logger().Sugar()
	started := time.Now()
	log.Debugf("Timed flush started at : %s", started.Format("2006-01-02T15:04:05.999999999"))
	var err error
	if bi.GetTimedFlushOptions().IsFlushWhenFull() {
		log.Debug("Flushing full queues")
		var n int
		n, err = bi.dispatchBuffered(true)
		log.Debugf("Flushed %d full batches to workers", n)
	} else {
		err = bi.flushBuffered()
	}
	if err != nil {
		log.Error(ErrorMessage(err))
	} else {
		log.Debugf("Timed flush completed in : %d seconds", int64(time.Since(started)/time.Second))
	}
	return true
}

// ============================================================================
// Shutting down
// ============================================================================

// stopAccepting closes the inserter to its callers: from now on a record, a
// flush and a change of the timed flush options are refused, and the timed
// flush is stopped. On return every record accepted is in a stripe, for the
// flush that follows to take.
//
// The producers read closing under their stripe's lock (see bufferRecord).
// Taking every stripe's lock once it is set therefore waits out each producer
// that read it unset, and whose record is being buffered; a producer taking a
// stripe's lock after is refused. A producer may be buffering in the state a
// rebuild published meanwhile, so the pass is repeated over that state, once
// it has taken the records the rebuild moved, as a flush's is (see
// dispatchBuffered).
func (bi *bulkInserter) stopAccepting() {
	// Under timedMu, so that a change of the timed flush options either came
	// first, and its timed flush is stopped here, or is refused
	bi.timedMu.Lock()
	bi.closing.Store(true)
	bi.StopTimedFlush()
	bi.timedMu.Unlock()
	for {
		routing := bi.routing.Load()
		<-routing.requeued
		for _, queue := range routing.queues {
			for i := range queue.stripes {
				s := &queue.stripes[i]
				// Nothing to do under the lock: taking it is the wait
				s.mu.Lock()
				s.mu.Unlock()
			}
		}
		if bi.routing.Load() == routing {
			return
		}
	}
}

// shutdownWorkers stops the timed flush and the flush workers: from now on a
// batch is refused. A timed
// flush run under way hands its batches over first. The workers first send
// what was queued; with wait, it waits for them to finish. Then the DLQ is
// closed.
func (bi *bulkInserter) shutdownWorkers(wait bool) {
	bi.shutdownOnce.Do(func() {
		bi.timedRunMu.Lock()
		bi.closing.Store(true)
		bi.closed.Store(true)
		bi.StopTimedFlush()
		bi.timedRunMu.Unlock()
		close(bi.done)
		bi.jobs.close(false)
	})
	if wait {
		bi.workersWG.Wait()
	}
	bi.closeDLQ()
}

// abandon stops an inserter nobody holds: its workers and its timed flush
// stop, and what it buffered and queued is lost, with a warning.
func (bi *bulkInserter) abandon() {
	buffered := bi.GetBufferedRecordCount()
	var dropped []flushJob
	bi.shutdownOnce.Do(func() {
		bi.closing.Store(true)
		bi.closed.Store(true)
		bi.StopTimedFlush()
		close(bi.done)
		dropped = bi.jobs.close(true)
	})
	for _, job := range dropped {
		bi.finishJob(job)
	}
	if buffered > 0 || len(dropped) > 0 {
		bi.logger().Sugar().Warnf("BulkInserter for table '%s' dropped without Close(): %d buffered record(s) "+
			"and %d queued batch(es) were not sent", bi.tableName, buffered, len(dropped))
	}
	bi.closeDLQ()
}
