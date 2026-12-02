package kinetica

// The BulkInserter's routing: the routing state, the striped worker queues,
// and how a record finds its rank.

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ============================================================================
// Routing state
// ============================================================================

// routingState is everything a record's destination depends on, held as one
// immutable value. Every insert loads it once and routes the whole call
// from it, so a concurrent rebuild is seen whole or not at all.
//
// A rebuild publishes a new state, then retires the old one's stripes as it
// drains them, queuing their records through the new state. A producer that
// routed through the old state and finds its stripe retired routes again
// through the new one; a flush waits for requeued before visiting the
// queues.
type routingState struct {
	// useHeadNode is derived, never given: see useHeadNodeFor.
	useHeadNode      bool
	multiHeadEnabled bool
	tableReplicated  bool
	// queues is the queue per destination: exactly one, the head node's,
	// in head-node mode, and otherwise one per live worker rank.
	queues []*rankQueue
	// routingTable is the shard mapping, a rank per shard; empty when not
	// known, or in head-node mode.
	routingTable []int32
	// rankToWorker maps a rank to its queue, -1 for none: rank 0 (the head)
	// and removed ranks.
	rankToWorker []int
	// insertURLs are the queues' /insert/records URLs.
	insertURLs []string
	version    uint64
	// cluster is where the connection was when the queues were built for its
	// cluster: read before the rank addresses and the shard mapping, and
	// found again after them. A batch carries it, so that a failover tells a
	// batch that failed on the cluster in use from one routed for a cluster
	// since left.
	cluster clusterPosition
	// requeued is closed once the records of the state this one replaced
	// have been queued through it; at once for a state that replaced none,
	// or that shares its queues.
	requeued chan struct{}
}

// awaitRequeued waits until the records of the state this one replaced have
// been queued through it, at once once they have: a producer's records then
// go after them, as they were inserted after them. The rebuild queuing them
// must not call it.
func (rs *routingState) awaitRequeued() {
	select {
	case <-rs.requeued:
	default:
		<-rs.requeued
	}
}

// requeuedAlready is the requeued channel of a state with no records to
// wait for.
var requeuedAlready = func() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}()

// useHeadNodeFor is the one statement of when records go to the head node:
// multi-head is unusable, or the table is replicated, so that every rank
// holds it already.
func useHeadNodeFor(multiHeadEnabled, tableReplicated bool) bool {
	return !multiHeadEnabled || tableReplicated
}

// newRoutingState returns a routing state. It panics if the queues cannot
// serve the routing mode: head-node routing resolves to queues[0], so that
// must be the only queue there is.
//
// It takes a multi-head state with no queues, a cluster whose every worker
// rank has been removed: every record is then refused.
func newRoutingState(multiHeadEnabled, tableReplicated bool, queues []*rankQueue, routingTable []int32,
	rankToWorker []int, insertURLs []string, version uint64) *routingState {
	useHeadNode := useHeadNodeFor(multiHeadEnabled, tableReplicated)
	if useHeadNode && len(queues) != 1 {
		panic(fmt.Sprintf("Head-node routing needs exactly one queue, got %d", len(queues)))
	}
	if len(insertURLs) != len(queues) {
		panic(fmt.Sprintf("Routing needs a URL per queue, got %d for %d", len(insertURLs), len(queues)))
	}
	return &routingState{
		useHeadNode:      useHeadNode,
		multiHeadEnabled: multiHeadEnabled,
		tableReplicated:  tableReplicated,
		queues:           queues,
		routingTable:     routingTable,
		rankToWorker:     rankToWorker,
		insertURLs:       insertURLs,
		version:          version,
		requeued:         requeuedAlready,
	}
}

// withRoutingTable returns a copy carrying another shard mapping. The queues
// are shared, not rebuilt: a new mapping describes the same destinations, so
// the records already buffered stay where they are.
func (rs *routingState) withRoutingTable(routingTable []int32) *routingState {
	copied := *rs
	copied.routingTable = routingTable
	copied.version = rs.version + 1
	return &copied
}

// withCluster returns a copy labelled with another position of the
// connection, sharing the queues: a rebuild that found the connection on a
// cluster whose ranks the queues already serve.
func (rs *routingState) withCluster(cluster clusterPosition) *routingState {
	copied := *rs
	copied.cluster = cluster
	copied.version = rs.version + 1
	return &copied
}

// mapRanksToWorkers returns the URLs of the live worker ranks and the
// rank-to-queue mapping, from a worker list that keeps a nil slot for each
// removed rank (slot i is rank i+1).
//
// Queues exist only for live ranks, so the mapping is the only correct way
// from a rank to a queue: deriving it from the compacted position would
// shift every rank above a removed one. The mapping has an entry per rank,
// rank 0 (the head) included, so it is one longer than the list; -1 marks
// the head and the removed ranks.
func mapRanksToWorkers(slots []*url.URL) ([]string, []int) {
	urls := []string{}
	rankToWorker := make([]int, len(slots)+1)
	for i := range rankToWorker {
		rankToWorker[i] = -1
	}
	for slot, u := range slots {
		if u == nil {
			continue
		}
		rankToWorker[slot+1] = len(urls)
		urls = append(urls, u.String())
	}
	return urls, rankToWorker
}

// insertURLOf returns the /insert/records URL of a rank's base URL.
func insertURLOf(base string) string {
	return strings.TrimRight(base, "/") + "/insert/records"
}

// insertURLsOf returns the /insert/records URLs of base URLs.
func insertURLsOf(bases []string) []string {
	urls := make([]string, len(bases))
	for i, base := range bases {
		urls[i] = insertURLOf(base)
	}
	return urls
}

// headNodeURL returns the head node URL of the cluster the connection is on
// now, without a trailing "/", or else the URL it was made with.
func (bi *bulkInserter) headNodeURL() string {
	if u := bi.kinetica.getURL(); u != nil {
		return trimmedURL(u)
	}
	return bi.kinetica.url
}

// currentHeadNodeURL returns the head node URL of the cluster the inserter
// last built for, or nil.
func (bi *bulkInserter) currentHeadNodeURL() *url.URL { return bi.currentHeadURL.Load() }

// setCurrentHeadURL records the head node URL of the cluster now in use.
func (bi *bulkInserter) setCurrentHeadURL(u *url.URL) { bi.currentHeadURL.Store(u) }

// ============================================================================
// Worker queues
// ============================================================================

// queuedRecord is a buffered record, with its routing hash once its key has
// been built, so that it can be routed again after a rebuild.
type queuedRecord struct {
	record any
	hash   uint64
	key    keyState
}

// keyState is what is known of a buffered record's key.
type keyState uint8

const (
	// keyUnknown: the record was not routed by key (head-node mode, or a
	// single worker slot), or its key could not be built there; a re-route
	// builds its key.
	keyUnknown keyState = iota
	// keyHashed: hash is the key's routing hash.
	keyHashed
	// keyRandom: the record goes to a random shard (no key, or JSON).
	keyRandom
	// keyUnshardable: the key the record was given with it, in head-node
	// mode or with a single queue, cannot be built; a re-route refuses it.
	keyUnshardable
)

// cacheLinePad keeps neighboring stripes' locks off one cache line.
type cacheLinePad [64]byte

// stripe is one part of a worker queue, with a lock of its own; a stripe is
// what becomes a batch.
type stripe struct {
	mu      sync.Mutex
	records []queuedRecord
	// n is len(records), for the readers that do not take the lock: a count,
	// and a flush passing over the stripes, which skips those with nothing to
	// take rather than hold them.
	n atomic.Int32
	// retired is set by the rebuild that drained the stripe: a record routed
	// through the state it belongs to is routed again through the new one,
	// as the rebuild routed the stripe's records.
	retired bool
	_       cacheLinePad
}

// rankQueue is the queue of records bound for one destination, split into
// stripes so that producers inserting at once rarely wait on one another; an
// inserter that keeps the order of the batches sharing a key has one (see
// lock).
type rankQueue struct {
	stripes []stripe
	// spill picks the stripe a producer waits on when every stripe is busy.
	spill atomic.Uint32
	// passes counts the flushes passing over the stripes now.
	passes atomic.Int32
}

// newQueues returns n empty worker queues. The lone queue of a JSON
// inserter that keeps the order has one stripe, as an ordered queue has (see
// rankQueue.lock): its batches are sent in the order they are cut, so its
// records must be cut in the order they were buffered.
func (bi *bulkInserter) newQueues(n int) []*rankQueue {
	numStripes := bi.numStripes
	if bi.ordered && n == 1 {
		numStripes = 1
	}
	queues := make([]*rankQueue, n)
	for i := range queues {
		queues[i] = &rankQueue{stripes: make([]stripe, numStripes)}
	}
	return queues
}

// lock locks a stripe of the queue and returns it.
//
// A queue of one stripe, that of an inserter keeping the order of the
// batches sharing a key, is locked as it is, the producer waiting for it if
// it is busy: every record bound for the rank is buffered there, in the order
// it was buffered in, so a key's records are cut into batches, and handed
// over, in that order, whichever producers insert them.
//
// Otherwise the stripes are tried in order, and the first free one is taken:
// a producer inserting alone always fills stripe 0, so a rank's batch is sent
// once the batch size of its records are in, and a flush leaves at most one
// partial batch per rank. Producers inserting at once take the next free
// stripes, and when every stripe is busy, wait on one in turn. Go has no
// goroutine-local slot to give each producer a stripe of its own; taking the
// first free stripe gives a lone producer the batches of a single queue per
// rank.
//
// A flush passing over the stripes holds stripe 0 for a moment: a producer
// then waits for it rather than take the next, so that a producer inserting
// alone keeps to stripe 0. Taking the next would leave its records in two
// stripes, to be sent as two batches, each short of the batch size, and as
// two partial batches by the next flush.
func (q *rankQueue) lock() *stripe {
	first := &q.stripes[0]
	if len(q.stripes) == 1 {
		first.mu.Lock()
		return first
	}
	// Twice, in case a flush passed over the queue in between
	for attempt := 0; attempt < 2; attempt++ {
		if first.mu.TryLock() {
			return first
		}
		if q.passes.Load() > 0 {
			first.mu.Lock()
			return first
		}
	}
	for i := 1; i < len(q.stripes); i++ {
		if q.stripes[i].mu.TryLock() {
			return &q.stripes[i]
		}
	}
	s := &q.stripes[int(q.spill.Add(1))%len(q.stripes)]
	s.mu.Lock()
	return s
}

// newBatch returns an empty batch with room for a batch of records.
func (bi *bulkInserter) newBatch() []queuedRecord {
	return (*bi.batchPool.Get().(*[]queuedRecord))[:0]
}

// recycleBatch returns a batch to the pool once it has been sent.
func (bi *bulkInserter) recycleBatch(batch []queuedRecord) {
	if cap(batch) < bi.batchSize {
		return
	}
	clear(batch)
	batch = batch[:0]
	bi.batchPool.Put(&batch)
}

// cutBatch is a batch taken from a stripe: its records, the routing state
// and queue it was buffered in, whose URL it is sent to, and the flush
// generation it is counted in.
type cutBatch struct {
	routing    *routingState
	workerIdx  int
	records    []queuedRecord
	generation uint64
}

// insertURL returns the URL the batch is sent to.
func (b *cutBatch) insertURL() string { return b.routing.insertURLs[b.workerIdx] }

// takeLocked takes a stripe's records as a batch, counted in the flush
// generation now current. Counted before the stripe is unlocked, the batch
// is waited for by a flush that visits the stripe after, though it is
// handed over later: its records were queued before that flush. Caller holds
// the stripe's lock.
func (bi *bulkInserter) takeLocked(routing *routingState, workerIdx int, s *stripe) cutBatch {
	batch := cutBatch{routing: routing, workerIdx: workerIdx, records: s.records, generation: bi.flushes.begin()}
	s.records = nil
	s.n.Store(0)
	return batch
}

// permitMode is how the batch a record fills gets its in-flight permit.
type permitMode uint8

const (
	// permitIfFree: one if one is free, without waiting.
	permitIfFree permitMode = iota
	// permitHeld: the one the caller holds, which is returned if the record
	// fills no batch.
	permitHeld
	// permitWanted: one if one is free; if none is, a record that would fill
	// the stripe is not buffered, for the caller to wait for one first.
	permitWanted
	// permitNone: none.
	permitNone
)

// bufferOutcome is what became of a record bufferRecord was given.
type bufferOutcome uint8

const (
	// buffered: the record was buffered, and the batch it filled, if any,
	// handed over.
	buffered bufferOutcome = iota
	// bufferRetired: nothing was buffered, as a rebuild has retired the
	// stripe: the record is to be routed again through the state that
	// replaced it.
	bufferRetired
	// bufferPermitWanted: nothing was buffered, as the record would have
	// filled the stripe with no permit free (see permitWanted).
	bufferPermitWanted
	// bufferClosed: nothing was buffered, as the inserter has been closed.
	bufferClosed
)

// bufferRecord appends a record to a stripe of the queue workerIdx of
// routing, and if that fills the stripe, takes its records as takeLocked
// does and hands them to the flush workers, with a permit as mode says. The
// batch is handed over before the stripe is unlocked, so that a batch cut
// from what the stripe holds after is handed over after it: batches sharing
// a key are kept in the order they were handed over, which is then the
// order their records were buffered in. Handing a batch over never waits.
//
// A record is refused once the inserter has been closed, which is read
// under the stripe's lock: a close sets it and then takes every stripe's lock
// in turn before its final flush (see stopAccepting), so a record buffered
// here is in its stripe before that flush visits it, and one arriving after
// is refused. With moved, the record is one a rebuild is moving out of a
// retired stripe, accepted before the close: it is buffered all the same.
//
// The batch handed over is returned with the error of a hand-over refused,
// whose records nothing else holds then; once handed over, the batch's
// records belong to the flush workers.
func (bi *bulkInserter) bufferRecord(routing *routingState, workerIdx int, entry queuedRecord,
	mode permitMode, moved bool) (bufferOutcome, cutBatch, error) {
	s := routing.queues[workerIdx].lock()
	defer s.mu.Unlock()
	if s.retired {
		return bufferRetired, cutBatch{}, nil
	}
	if !moved && bi.closing.Load() {
		return bufferClosed, cutBatch{}, nil
	}
	permit := false
	if len(s.records)+1 >= bi.batchSize {
		switch mode {
		case permitIfFree:
			permit = bi.tryPermit()
		case permitHeld:
			permit = true
		case permitWanted:
			if permit = bi.tryPermit(); !permit {
				return bufferPermitWanted, cutBatch{}, nil
			}
		}
	} else if mode == permitHeld {
		bi.releasePermit(true)
	}
	if s.records == nil {
		s.records = bi.newBatch()
	}
	s.records = append(s.records, entry)
	if len(s.records) < bi.batchSize {
		s.n.Store(int32(len(s.records)))
		return buffered, cutBatch{}, nil
	}
	batch := bi.takeLocked(routing, workerIdx, s)
	return buffered, batch, bi.dispatch(batch, permit)
}

// routeAndBuffer routes a record through the current routing state and
// buffers it, handing over the batch it fills, as bufferRecord does. A record
// whose stripe a rebuild retired meanwhile is routed again, through the state
// that replaced it, once that state has taken the records the rebuild moved.
// A record the state has no destination for while it may be stale is routed
// again after a rebuild (see rebuildForRefusal). One that cannot be routed
// fails with an *InsertErrors carrying it, as a list's does (see
// notQueuedError).
//
// It reports false, buffering nothing, for a record that would fill a batch
// with no permit free in permitWanted mode. A permit held in permitHeld mode
// is returned if the record is not routed, or is refused because the inserter
// has been closed.
func (bi *bulkInserter) routeAndBuffer(record any, src keySource, mode permitMode) (bool, error) {
	rebuilt := false
	for {
		routing := bi.routing.Load()
		routing.awaitRequeued()
		workerIdx, entry, err := bi.route(routing, record, src)
		if err != nil {
			if !rebuilt && bi.rebuildForRefusal(err) {
				rebuilt = true
				continue
			}
			bi.releasePermit(mode == permitHeld)
			return false, notQueuedError(1, 0, func(int) any { return record }, err)
		}
		switch outcome, _, err := bi.bufferRecord(routing, workerIdx, entry, mode, false); outcome {
		case buffered:
			return true, err
		case bufferPermitWanted:
			return false, nil
		case bufferClosed:
			bi.releasePermit(mode == permitHeld)
			return false, bi.closedError(1)
		}
	}
}

// shouldTakeQueue reports whether a flush takes a stripe holding n records:
// a non-empty one, or with onlyFull only one that has reached the batch size.
func shouldTakeQueue(n, batchSize int, onlyFull bool) bool {
	return n > 0 && (!onlyFull || n >= batchSize)
}

// ============================================================================
// Routing a record
// ============================================================================

// keySource says where a record's shard key values come from: the record
// itself, or values given with it.
type keySource struct {
	kind           keySourceKind
	values         map[string]any
	shardKeyValues ShardKeyValues
}

// keySourceKind is the kind of a keySource.
type keySourceKind uint8

const (
	keyFromRecord keySourceKind = iota
	keyFromMap
	keyFromValues
)

// routeFailure is why a record could not be routed.
type routeFailure uint8

const (
	// routeNoShardMapping: there is no shard mapping to route by.
	routeNoShardMapping routeFailure = iota + 1
	// routeRankRemoved: the mapping named a rank removed from the cluster.
	routeRankRemoved
	// routeUnshardable: the record's key could not be built.
	routeUnshardable
)

// err returns the failure as the error a caller sees.
func (f routeFailure) err(tableName string, cause error) error {
	switch f {
	case routeNoShardMapping:
		return NewError(KindAPI, "No shard mapping is available for table '"+tableName+
			"'; cannot route the record to a worker rank.  Maybe need to update the shard mapping.")
	case routeRankRemoved:
		return NewError(KindAPI, "Attempted to insert into worker rank that has been removed!  "+
			"Maybe need to update the shard mapping.")
	}
	// The key builder reports an unshardable record so already
	if KindOf(cause) == KindAPI && ErrorMessage(cause) == unshardableValueMessage {
		return cause
	}
	return newErrorWithCause(KindAPI, unshardableValueMessage, cause)
}

// soleQueue returns the queue every record goes to with no key work, and
// reports whether there is one: the head node's queue in head-node mode, and
// the one worker slot's for a cluster of one worker rank. A removed rank
// keeps its slot, empty: so it is counted, and its queue is -1. rankToWorker
// has an entry per slot and one for rank 0.
func (rs *routingState) soleQueue() (int, bool) {
	switch {
	case rs.useHeadNode:
		return 0, true
	case len(rs.rankToWorker) == 2:
		return rs.rankToWorker[1], true
	}
	return 0, false
}

// route returns the queue a record goes to, and the record as it is
// buffered:
//
//   - head-node mode, or a single worker slot: that queue, with no key work,
//     but for a key given with the record, which is kept for a re-route, as
//     the record's own key could be built again but the given one could not,
//     and for the record's own key when the inserter keeps batches sharing
//     a key in order, which needs it (one that cannot be built is left to a
//     re-route to build again); a removed rank's slot refuses the record;
//   - otherwise the shard mapping is needed;
//   - a JSON record, or one of a table with neither a shard key nor a
//     primary key, goes to the rank of a random shard, so that a rank takes
//     records in proportion to its shards;
//   - any other goes to the rank its key's hash selects;
//   - a removed rank refuses the record.
func (bi *bulkInserter) route(rs *routingState, record any, src keySource) (int, queuedRecord, error) {
	entry := queuedRecord{record: record}
	if workerIdx, sole := rs.soleQueue(); sole {
		if workerIdx < 0 {
			return -1, entry, routeRankRemoved.err(bi.tableName, nil)
		}
		switch {
		case src.kind != keyFromRecord && bi.hasKey:
			key, err := bi.recordKey(record, src)
			switch {
			case err != nil:
				entry.key = keyUnshardable
			case key == nil:
				entry.key = keyRandom
			default:
				entry.key, entry.hash = keyHashed, key.RoutingHash()
			}
		case bi.ordered && bi.hasKey:
			if key, err := bi.recordKey(record, src); err == nil && key != nil {
				entry.key, entry.hash = keyHashed, key.RoutingHash()
			}
		}
		return workerIdx, entry, nil
	}
	if len(rs.routingTable) == 0 {
		return -1, entry, routeNoShardMapping.err(bi.tableName, nil)
	}
	if bi.json || !bi.hasKey {
		entry.key = keyRandom
	} else {
		key, err := bi.recordKey(record, src)
		if err != nil {
			return -1, entry, routeUnshardable.err(bi.tableName, err)
		}
		if key == nil {
			entry.key = keyRandom
		} else {
			entry.key, entry.hash = keyHashed, key.RoutingHash()
		}
	}
	return bi.routeEntry(rs, entry)
}

// routeEntry routes a buffered record again, by its hash, at random, or by
// its key built now.
func (bi *bulkInserter) routeEntry(rs *routingState, entry queuedRecord) (int, queuedRecord, error) {
	if workerIdx, sole := rs.soleQueue(); sole {
		if workerIdx < 0 {
			return -1, entry, routeRankRemoved.err(bi.tableName, nil)
		}
		return workerIdx, entry, nil
	}
	if len(rs.routingTable) == 0 {
		return -1, entry, routeNoShardMapping.err(bi.tableName, nil)
	}
	var rank int32
	switch entry.key {
	case keyHashed:
		rank = rankForHash(entry.hash, rs.routingTable)
	case keyRandom:
		rank = rs.routingTable[rand.IntN(len(rs.routingTable))]
	case keyUnshardable:
		return -1, entry, routeUnshardable.err(bi.tableName, nil)
	default:
		return bi.route(rs, entry.record, keySource{})
	}
	if rank < 0 || int(rank) >= len(rs.rankToWorker) || rs.rankToWorker[rank] < 0 {
		return -1, entry, routeRankRemoved.err(bi.tableName, nil)
	}
	workerIdx := rs.rankToWorker[rank]
	// The queues and the mapping are published together, so this cannot
	// happen; refuse the record rather than index out of range if it does.
	if workerIdx >= len(rs.queues) {
		return -1, entry, NewError(KindAPI, fmt.Sprintf("Shard mapping for table '%s' routed a record to worker %d, "+
			"but this routing state has only %d worker queue(s).", bi.tableName, workerIdx, len(rs.queues)))
	}
	return workerIdx, entry, nil
}

// rankForHash returns the rank a routing hash selects in a non-empty shard
// mapping: the signed hash modulo the mapping's length, made non-negative.
func rankForHash(hash uint64, routingTable []int32) int32 {
	index := int64(hash) % int64(len(routingTable))
	if index < 0 {
		index = -index
	}
	return routingTable[index]
}

// recordKey builds a record's key, from the values given with it or else
// from the record: a *GenericRecord's by its type, a ShardKeyExtractor's
// values, a map's values by column name, a struct's fields by column name.
func (bi *bulkInserter) recordKey(record any, src keySource) (*RecordKey, error) {
	switch src.kind {
	case keyFromValues:
		return bi.keyBuilder.BuildFromShardKeyValues(src.shardKeyValues)
	case keyFromMap:
		return bi.keyBuilder.BuildFromMap(src.values)
	}
	switch r := record.(type) {
	case *GenericRecord:
		return bi.keyBuilder.BuildFromRecord(r)
	case ShardKeyExtractor:
		return bi.keyBuilder.BuildFromShardKeyValues(r.GetShardKeyValues())
	case map[string]any:
		return bi.keyBuilder.BuildFromMap(r)
	}
	layout, err := bi.structLayoutOf(reflect.TypeOf(record))
	if err != nil {
		return nil, err
	}
	values, err := layout.keyValues(reflect.ValueOf(record), bi.keyBuilder)
	if err != nil {
		return nil, unshardable(err)
	}
	return bi.keyBuilder.BuildFromShardKeyValues(values)
}

// ============================================================================
// Checking records
// ============================================================================

// checkRecord refuses a record the inserter cannot send: one of a kind it
// does not take, or, for a JSON inserter asked to check, text that is not a
// JSON object.
func (bi *bulkInserter) checkRecord(record any) error {
	if bi.json {
		text, ok := jsonRecordText(record)
		if !ok {
			return notJSONTextError(record)
		}
		if bi.validateJSON() && !IsValidJSON(text) {
			return NewError(KindAPI, "String passed in is Not a valid JSON record")
		}
		return nil
	}
	return bi.checkRecordKind(record)
}

// checkRecords checks n records as InsertBatch does: their kinds, and, for a
// JSON inserter asked to check, that every one is a JSON object, refusing the
// list with an InsertErrors of its message alone, no records and no URL.
func (bi *bulkInserter) checkRecords(n int, record func(i int) any) error {
	if bi.json {
		validate := bi.validateJSON()
		for i := 0; i < n; i++ {
			text, ok := jsonRecordText(record(i))
			if !ok {
				return notJSONTextError(record(i))
			}
			if validate && !IsValidJSON(text) {
				const message = "List passed in is not a list of valid JSON strings"
				return newInsertErrors([]InsertError{{Message: message, Timestamp: time.Now(),
					Cause: NewError(KindAPI, message)}})
			}
		}
		return nil
	}
	for i := 0; i < n; i++ {
		if err := bi.checkRecordKind(record(i)); err != nil {
			return err
		}
	}
	return nil
}

// validateJSON reports whether the JSON options ask for records to be
// checked.
func (bi *bulkInserter) validateJSON() bool {
	options := bi.jsonOptions.Load()
	return options != nil && options.IsValidateJSON()
}

// checkRecordKind refuses a record of a kind the inserter cannot encode.
func (bi *bulkInserter) checkRecordKind(record any) error {
	switch r := record.(type) {
	case map[string]any:
		return nil
	case *GenericRecord:
		if r == nil {
			return NewError(KindAPI, "A nil *GenericRecord cannot be inserted")
		}
		return nil
	}
	if record == nil {
		return NewError(KindAPI, "A nil record cannot be inserted")
	}
	_, err := bi.structLayoutOf(reflect.TypeOf(record))
	return err
}

// jsonRecordText returns the text of a JSON record.
func jsonRecordText(record any) (string, bool) {
	switch r := record.(type) {
	case string:
		return r, true
	case []byte:
		return string(r), true
	case json.RawMessage:
		return string(r), true
	}
	return "", false
}

// notJSONTextError refuses a record a JSON inserter cannot take.
func notJSONTextError(record any) error {
	return NewError(KindAPI, fmt.Sprintf("A JSON BulkInserter takes records as string, []byte or json.RawMessage, not %T", record))
}

// ============================================================================
// Struct records
// ============================================================================

// structLayout is how records of a struct type map onto the table's
// columns: the struct's plan, how its fields are written as the table's
// columns, and the fields that hold its key.
type structLayout struct {
	plan *structPlan
	// encoding writes a record's fields as the record type's columns, each
	// from the field of its name; nil for an inserter with no record type.
	encoding *structEncoding
	// keyFields holds per key column the index of its field, or -1.
	keyFields []int
}

// structLayoutOf returns the layout of records of Go type rt, reading its
// fields once.
func (bi *bulkInserter) structLayoutOf(rt reflect.Type) (*structLayout, error) {
	if cached, ok := bi.structLayouts.Load(rt); ok {
		if err, isErr := cached.(error); isErr {
			return nil, err
		}
		return cached.(*structLayout), nil
	}
	layout, err := bi.newStructLayout(rt)
	if err != nil {
		bi.structLayouts.Store(rt, err)
		return nil, err
	}
	actual, _ := bi.structLayouts.LoadOrStore(rt, layout)
	if err, isErr := actual.(error); isErr {
		return nil, err
	}
	return actual.(*structLayout), nil
}

// newStructLayout maps the fields of struct type rt onto the table's
// columns, by name (structPlan.encoding): a column no field matches refuses
// records of the type.
func (bi *bulkInserter) newStructLayout(rt reflect.Type) (*structLayout, error) {
	if rt == nil {
		return nil, NewError(KindAPI, "A nil record cannot be inserted")
	}
	plan, err := structPlanOf(rt)
	if err != nil {
		return nil, NewError(KindAPI, fmt.Sprintf("Records of type %s cannot be inserted: they are neither "+
			"map[string]any, *GenericRecord nor a struct", rt))
	}
	layout := &structLayout{plan: plan}
	if bi.recordType != nil {
		if layout.encoding, err = plan.encoding(bi.recordType); err != nil {
			return nil, err
		}
	}
	if bi.keyBuilder != nil && bi.hasKey {
		for _, name := range bi.keyBuilder.ColumnNames() {
			layout.keyFields = append(layout.keyFields, plan.fieldOf(name, name))
		}
	}
	return layout, nil
}

// keyValues returns the record's key values, each field's value converted to
// its key column's type as BuildFromMap converts a map's: a nil pointer is
// null, and a key column no field holds is left out, so that it is taken as
// null.
func (l *structLayout) keyValues(v reflect.Value, builder *RecordKeyBuilder) (ShardKeyValues, error) {
	if l.plan.pointer {
		if v.IsNil() {
			return nil, nil
		}
		v = v.Elem()
	}
	values := make(ShardKeyValues, 0, len(l.keyFields))
	for i, f := range l.keyFields {
		if f < 0 {
			continue
		}
		column := builder.columns[i]
		value, err := shardKeyValueForColumn(v.FieldByIndex(l.plan.fields[f].index).Interface(), column)
		if err != nil {
			return nil, err
		}
		values = append(values, ShardKeyColumnValue{column.name, value})
	}
	return values, nil
}

// ============================================================================
// Queueing a list of records
// ============================================================================

// routedRecord is a record routed to a queue.
type routedRecord struct {
	workerIdx int
	entry     queuedRecord
}

// queueBatch routes n checked records against one routing state and queues
// them: InsertBatch once the records are checked. A record that cannot be
// routed fails the call, after the records before it have been queued, with
// an *InsertErrors carrying the records not queued (see notQueuedError).
// Records the state
// has no destination for while it may be stale are all routed again after a
// rebuild, nothing having been queued yet (see rebuildForRefusal).
func (bi *bulkInserter) queueBatch(n int, record func(i int) any) error {
	routing, routed, errs := bi.routeBatch(n, record)
	for _, err := range errs {
		if err != nil {
			if bi.rebuildForRefusal(err) {
				routing, routed, errs = bi.routeBatch(n, record)
			}
			break
		}
	}
	for i, err := range errs {
		if err != nil {
			refused := notQueuedError(n, i, record, err)
			if queueErr := bi.queueRouted(routing, routed[:i]); queueErr != nil {
				return errors.Join(refused, queueErr)
			}
			return refused
		}
	}
	return bi.queueRouted(routing, routed)
}

// routeBatch routes n records against the current routing state, which it
// returns, with each record's destination or why it has none.
func (bi *bulkInserter) routeBatch(n int, record func(i int) any) (*routingState, []routedRecord, []error) {
	routing := bi.routing.Load()
	routing.awaitRequeued()
	routed := make([]routedRecord, n)
	errs := make([]error, n)
	// From parallelThreshold records, on GOMAXPROCS goroutines. A panic in
	// the caller's code, a ShardKeyExtractor's say, is raised again on the
	// caller's goroutine rather than end the process; nothing is queued, and
	// once one has happened the rest is not routed.
	var panicked atomic.Bool
	var panicValue any
	forEachPartitioned(n, func(i int) {
		if panicked.Load() {
			return
		}
		defer func() {
			if r := recover(); r != nil && panicked.CompareAndSwap(false, true) {
				panicValue = r
			}
		}()
		workerIdx, entry, err := bi.route(routing, record(i), keySource{})
		routed[i], errs[i] = routedRecord{workerIdx, entry}, err
	})
	if panicked.Load() {
		panic(panicValue)
	}
	return routing, routed, errs
}

// notQueuedError is the error of a list of n records whose record i could
// not be routed, err saying why: an InsertErrors carrying the records not
// queued, record i and those after it, and no URL.
// Its kind and message are err's.
func notQueuedError(n, i int, record func(i int) any, err error) error {
	records := make([]any, 0, n-i)
	for j := i; j < n; j++ {
		records = append(records, record(j))
	}
	return newInsertErrors([]InsertError{{
		Records:     records,
		RecordCount: len(records),
		Message:     ErrorMessage(err),
		Timestamp:   time.Now(),
		Cause:       err,
	}})
}

// queueRouted buffers records routed against routing, locking a stripe of
// each destination once, and hands a batch to the flush workers each time
// the stripe reaches the batch size, before the stripe is unlocked: so a
// batch a flush cuts from what the stripe holds after is handed over after
// them, as batches sharing a key are kept in the order they were handed
// over. The records bound for a stripe a rebuild has retired are queued
// again through the state that replaced it, as the rebuild queued the
// stripe's own.
//
// Once the inserter has been closed, which is read under each stripe's lock
// as bufferRecord reads it, the records not yet buffered are refused, and
// counted in the error returned; those buffered before are sent by the close.
func (bi *bulkInserter) queueRouted(routing *routingState, routed []routedRecord) error {
	if len(routed) == 0 {
		return nil
	}
	// Group by destination, keeping the records' order
	counts := make([]int, len(routing.queues))
	for _, r := range routed {
		counts[r.workerIdx]++
	}
	byWorker := make([][]queuedRecord, len(routing.queues))
	for i, count := range counts {
		if count > 0 {
			byWorker[i] = make([]queuedRecord, 0, count)
		}
	}
	for _, r := range routed {
		byWorker[r.workerIdx] = append(byWorker[r.workerIdx], r.entry)
	}

	// Every batch is handed over; the records refused are counted in one
	// error
	notSent := 0
	var retired []queuedRecord
	var batches []cutBatch
	for workerIdx, entries := range byWorker {
		if len(entries) == 0 {
			continue
		}
		s := routing.queues[workerIdx].lock()
		if s.retired {
			s.mu.Unlock()
			retired = append(retired, entries...)
			continue
		}
		if bi.closing.Load() {
			s.mu.Unlock()
			notSent += len(entries)
			continue
		}
		batches = batches[:0]
		for _, entry := range entries {
			if s.records == nil {
				s.records = bi.newBatch()
			}
			s.records = append(s.records, entry)
			if len(s.records) >= bi.batchSize {
				batches = append(batches, bi.takeLocked(routing, workerIdx, s))
			}
		}
		s.n.Store(int32(len(s.records)))
		for _, b := range batches {
			if err := bi.dispatch(b, bi.tryPermit()); err != nil {
				notSent += len(b.records)
			}
		}
		s.mu.Unlock()
	}
	if len(retired) > 0 {
		bi.routing.Load().awaitRequeued()
		_, refused := bi.requeueEntries(retired, false)
		notSent += refused
	}
	if notSent > 0 {
		return bi.closedError(notSent)
	}
	return nil
}
