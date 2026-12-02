package kinetica

// The BulkInserter's part in HA failover, fail-back and shard mapping
// changes: failing over, updating the shard mapping and rebuilding the
// worker queues, serialized by one lock, with the routing state published
// whole.

import (
	"context"
	"errors"
	"time"
)

// fetchInitialShardMapping fetches the shard mapping at construction: a
// connection failure leaves the inserter without one, with an update owed,
// so that a record refused for want of it fetches it again (see
// rebuildForRefusal), as does a batch before it is sent; any other failure
// is returned.
func (bi *bulkInserter) fetchInitialShardMapping(ctx context.Context) error {
	shards, err := bi.kinetica.AdminShowShards(withOwnRead(ctx), &AdminShowShardsRequest{Options: map[string]string{}})
	if err != nil {
		if isBulkConnectionError(err) {
			bi.logger().Sugar().Debugf("Had connection failure: %s", ErrorMessage(err))
			bi.rebuildOwed.Store(true)
			return nil
		}
		return err
	}
	bi.logger().Sugar().Debugf("Fetched routing table with %d entries", len(shards.Rank))
	bi.shardVersion.Store(shards.Version)
	bi.shardUpdateTime.Store(time.Now().UnixMilli())
	bi.routing.Store(bi.routing.Load().withRoutingTable(int32sOf(shards.Rank)))
	// The request may have failed over
	bi.setCurrentHeadURL(bi.kinetica.getURL())
	return nil
}

// int32sOf returns ranks as int32s.
func int32sOf(ranks []int) []int32 {
	table := make([]int32, len(ranks))
	for i, rank := range ranks {
		table[i] = int32(rank)
	}
	return table
}

// forceFailover asks the connection to fail over from the cluster a batch
// was routed for, and records where it ended up. The connection chooses;
// this gives it that cluster's head node URL and the switch count the
// connection had made when the queues were built for it, which tells a
// first failover from one another caller has already made.
//
// It reports false, failing over nothing, if the inserter has rebuilt its
// queues for another cluster since: the batch failed on a cluster left
// behind, not on the one in use, and its records are only to be routed
// again. Failing over from the cluster in use would leave a healthy cluster
// for the one that failed.
func (bi *bulkInserter) forceFailover(ctx context.Context, from clusterPosition) (bool, error) {
	bi.monitor.Lock()
	defer bi.monitor.Unlock()
	if !bi.routing.Load().cluster.same(from) {
		return false, nil
	}
	if _, err := bi.kinetica.switchURL(ctx, from.headURL, from.switches); err != nil {
		return false, err
	}
	bi.setCurrentHeadURL(bi.kinetica.getURL())
	return true, nil
}

// updateShardMapping updates the shard mapping, and with reconstruct
// rebuilds the worker queues, after a cluster change or a shard version
// change. It reports whether the mapping was updated.
//
// The queues are never rebuilt in head-node mode, so the head node's queue
// keeps the URL it was built with across a failover.
func (bi *bulkInserter) updateShardMapping(ctx context.Context, reconstruct bool) (bool, error) {
	bi.monitor.Lock()
	defer bi.monitor.Unlock()
	return bi.updateShardMappingLocked(ctx, reconstruct)
}

// updateShardMappingLocked is updateShardMapping for a caller holding the
// monitor. The mapping it fetches is handed to the rebuild when the queues
// are rebuilt, which publishes it with them, and published on its own only
// when they are not, so that a mapping is never published alongside queues
// it does not describe. Publishing it first would, until the rebuild
// publishes, route records by a new cluster's mapping over the old cluster's
// queues, and refuse a record bound for a rank they lack.
//
// And for the same reason, what it reads must describe one cluster: the
// connection's position is read before the mapping is fetched, and found
// again after each read. A connection that moved meanwhile, failing over
// inside the request or failed back by the poller while the rebuild probes,
// may have answered from another cluster than the next read comes from.
// Nothing is then published, and the next batch rebuilds (see stillAt).
func (bi *bulkInserter) updateShardMappingLocked(ctx context.Context, doReconstruct bool) (bool, error) {
	log := bi.logger().Sugar()
	reconstruct := doReconstruct && !bi.routing.Load().useHeadNode
	log.Debugf("Reconstruct worker URLs?: %t", reconstruct)

	// This request may fail over
	at := clusterPositionOf(bi.kinetica)
	shards, err := bi.kinetica.AdminShowShards(withOwnRead(ctx), &AdminShowShardsRequest{Options: map[string]string{}})
	if err != nil {
		if isBulkConnectionError(err) {
			log.Debugf("Had connection failure: %s", ErrorMessage(err))
			return false, nil
		}
		return false, err
	}
	if !bi.stillAt(at) {
		return false, nil
	}

	newVersion := shards.Version
	mappingChanged := bi.shardVersion.Load() != newVersion
	routingTable := int32sOf(shards.Rank)
	// An update owed is made whole, whatever the version and the snapshot
	// say: the one that gave up may have recorded either
	if !mappingChanged && !bi.rebuildOwed.Load() {
		// Whether the connection moved to another cluster, by failover or
		// fail-back, or probed this one again, since the queues were built
		current := bi.kinetica.currentMultiHeadState()
		if current == bi.lastSnapshot {
			log.Debug("Same cluster and shard version")
			if reconstruct {
				return bi.rebuildRankQueuesLocked(ctx, at, false, routingTable), nil
			}
			log.Debug("Returning false")
			return false, nil
		}
		bi.lastSnapshot = current
	}

	bi.shardVersion.Store(newVersion)
	bi.shardUpdateTime.Store(time.Now().UnixMilli())

	// The cluster that answered, which the request may have failed over to
	bi.setCurrentHeadURL(at.headURL)

	if !reconstruct || !bi.rebuildRankQueuesLocked(ctx, at, mappingChanged, routingTable) {
		// Not after a rebuild that gave up when the connection moved
		if !bi.stillAt(at) {
			return false, nil
		}
		bi.routing.Store(bi.routing.Load().withRoutingTable(routingTable))
	}
	bi.rebuildOwed.Store(false)
	log.Debugf("Worker queues updated, new shard version: %d", newVersion)
	return true, nil
}

// stillAt reports whether the connection is still at at, the position read
// before what the caller has read since. If it is not, those reads may
// describe two clusters: it records that a rebuild is owed, which the next
// batch makes before it is sent. Caller holds the monitor.
func (bi *bulkInserter) stillAt(at clusterPosition) bool {
	now := clusterPositionOf(bi.kinetica)
	if now.same(at) {
		return true
	}
	bi.logger().Sugar().Debugf("The connection moved from %s to %s while the worker queues were being updated; "+
		"publishing nothing, and rebuilding before the next batch", urlText(at.headURL), urlText(now.headURL))
	bi.rebuildOwed.Store(true)
	return false
}

// mayBeStale reports whether the routing state may not describe the
// cluster in use: an update gave up when the connection moved under it, the
// construction could not fetch the shard mapping, or the connection is on
// another cluster than the queues were last built for, as after a
// fail-back.
func (bi *bulkInserter) mayBeStale() bool {
	return bi.rebuildOwed.Load() || !sameURL(bi.currentHeadNodeURL(), bi.kinetica.getURL())
}

// rebuildForRefusal rebuilds for the cluster in use when a record could not
// be routed for want of a destination, no shard mapping or no queue for its
// rank, while the routing state may be stale (see mayBeStale), and reports
// whether it did: the record is then routed once more. A rebuild that fails
// leaves the record refused as it was. Caller does not hold the monitor.
func (bi *bulkInserter) rebuildForRefusal(err error) bool {
	if !bi.isMissingDestination(err) || !bi.mayBeStale() {
		return false
	}
	log := bi.logger().Sugar()
	log.Debugf("A record could not be routed while the worker queues may be stale (%s); rebuilding them first",
		ErrorMessage(err))
	if _, err := bi.updateShardMapping(context.Background(), true); err != nil {
		log.Debugf("Updating the shard mapping failed with error: %s", ErrorMessage(err))
		return false
	}
	return true
}

// isMissingDestination reports whether err is a routing failure a rebuild
// may cure: no shard mapping, or a rank the routing state has no queue for.
func (bi *bulkInserter) isMissingDestination(err error) bool {
	switch ErrorMessage(err) {
	case ErrorMessage(routeNoShardMapping.err(bi.tableName, nil)), ErrorMessage(routeRankRemoved.err(bi.tableName, nil)):
		return true
	}
	return false
}

// rebuildRankQueuesLocked rebuilds the worker queues for the cluster
// the connection is on now, and queues again the records the old ones held.
// It reports whether it rebuilt them.
//
// at is the connection's position, read by the caller before it fetched the
// shard mapping, which the queues are labelled with. Should the connection
// have moved from it by the time the rank addresses are read, nothing is
// published (see stillAt). A batch
// failing on the queues tells by the label whether it failed on the cluster
// in use or on one since left, and fails over only from the first.
//
// topologyMayHaveMoved is what the caller saw: true for a shard version
// change, which can move rank addresses without moving the connection, so
// that the connection probes the cluster again first; false after a cluster
// change, which the switch probed. A cluster with no usable worker ranks
// gets the head node's queue. A worker list given as
// NewWorkerListEmpty is never replaced.
//
// routingTable is the shard mapping the caller fetched at at, and has not
// published: the new queues are built with it, with no fetch of their own.
func (bi *bulkInserter) rebuildRankQueuesLocked(ctx context.Context, at clusterPosition, topologyMayHaveMoved bool,
	routingTable []int32) bool {
	log := bi.logger().Sugar()
	if bi.workerList.disablesMultiHead() {
		log.Debug("Worker list declines multi-head; not rebuilding")
		return false
	}

	// The addresses and the snapshot recorded below come from one answer,
	// the cluster's at at
	snapshot := bi.kinetica.acquireMultiHeadState(ctx, topologyMayHaveMoved)
	if !bi.stillAt(at) {
		return false
	}
	workers := newWorkerListFromSnapshot(snapshot)
	// Compared by URLs whose host names are resolved, within the rebuild's
	// context
	if workers.equal(ctx, bi.workerList) {
		// The queues serve this cluster's ranks: labelled with it, a batch
		// failing on them fails over from where the connection is
		if routing := bi.routing.Load(); !routing.cluster.same(at) {
			bi.routing.Store(routing.withCluster(at))
		}
		log.Debug("Worker list remained the same; returning false")
		return false
	}
	previousWorkers, previousSnapshot := bi.workerList, bi.lastSnapshot
	bi.workerList = workers
	bi.lastSnapshot = snapshot

	multiHeadEnabled := !workers.IsEmpty()
	useHeadNode := useHeadNodeFor(multiHeadEnabled, bi.isTableReplicated)
	var urls []string
	var rankToWorker []int
	if !useHeadNode {
		urls, rankToWorker = mapRanksToWorkers(workers.URLs)
	} else {
		// The head node of the cluster in use now, with no shard mapping
		urls, rankToWorker, routingTable = []string{bi.headNodeURL()}, []int{0, -1, -1}, nil
	}
	// Everything was read at at, or nothing is published, and the list
	// recorded is the queues' again
	if !bi.stillAt(at) {
		bi.workerList, bi.lastSnapshot = previousWorkers, previousSnapshot
		return false
	}

	// The whole new state is published at once, before the records the old
	// queues hold are routed through it
	next := newRoutingState(multiHeadEnabled, bi.isTableReplicated, bi.newQueues(len(urls)), routingTable,
		rankToWorker, insertURLsOf(urls), bi.routing.Load().version+1)
	next.cluster = at
	bi.replaceRouting(next)
	log.Debug("Worker list was updated, returning true")
	return true
}

// replaceRouting publishes next, a routing state with queues of its own, in
// place of the current one, and queues the records the current one's queues
// hold through it. Caller holds the monitor.
func (bi *bulkInserter) replaceRouting(next *routingState) {
	next.requeued = make(chan struct{})
	previous := bi.routing.Load()
	bi.routing.Store(next)
	bi.requeueRecords(previous)
	close(next.requeued)
}

// requeueRecords takes the records the queues of a replaced routing state
// still hold and queues them through the current one, retiring each stripe
// as it drains it, so that a producer still routing through the old state
// routes again rather than buffer where nothing would send. A record
// buffered for the old ranks has no place in the new ones: routing it again
// is the only way to its shard's rank.
func (bi *bulkInserter) requeueRecords(old *routingState) {
	requeued := 0
	for _, queue := range old.queues {
		for i := range queue.stripes {
			s := &queue.stripes[i]
			s.mu.Lock()
			entries := s.records
			s.records, s.retired = nil, true
			s.n.Store(0)
			s.mu.Unlock()
			moved, _ := bi.requeueEntries(entries, true)
			requeued += moved
			if entries != nil {
				bi.recycleBatch(entries)
			}
		}
	}
	if requeued > 0 {
		bi.logger().Sugar().Debugf("Re-queued %d buffered record(s) onto the new worker queues", requeued)
	}
}

// requeueEntries queues records buffered in, or bound for, retired stripes
// again through the current routing state, and returns how many it queued. A
// record that cannot be routed goes to the error queue with no URL, not lost
// silently. So does a batch the workers refuse.
//
// With moved, the records are those a rebuild is moving, which are queued
// though the inserter has been closed. Otherwise they are a producer's, not
// yet buffered anywhere: those a closed inserter refuses are counted in
// refused, and go nowhere.
func (bi *bulkInserter) requeueEntries(entries []queuedRecord, moved bool) (requeued, refused int) {
	for _, entry := range entries {
		if err := bi.requeueRecord(entry, moved); err != nil {
			if err == errInserterClosed {
				refused++
				continue
			}
			bi.logger().Sugar().Warnf("Could not re-queue a buffered record for table '%s' after the worker "+
				"queues were rebuilt: %s", bi.tableName, err)
			bi.queueError("", bi.tableName, []any{entry.record}, ErrorMessage(err), err)
			continue
		}
		requeued++
	}
	return requeued, refused
}

// errInserterClosed is requeueRecord's report of a record a closed inserter
// refused; callers see closedError instead.
var errInserterClosed = errors.New("inserter closed")

// requeueRecord queues a buffered record again through the current routing
// state, as insert queues one, and fails only if it cannot be routed or, not
// being moved by a rebuild, is refused by a closed inserter
// (errInserterClosed). A batch it fills that the workers refuse goes to the
// error queue whole.
func (bi *bulkInserter) requeueRecord(entry queuedRecord, moved bool) error {
	if bi.simulateErrorMode.Load() {
		return nil
	}
	for {
		routing := bi.routing.Load()
		workerIdx, routed, err := bi.routeEntry(routing, entry)
		if err != nil {
			return err
		}
		outcome, batch, err := bi.bufferRecord(routing, workerIdx, routed, permitIfFree, moved)
		switch outcome {
		case bufferRetired:
			continue
		case bufferClosed:
			return errInserterClosed
		}
		if err != nil {
			bi.queueError("", batch.insertURL(), recordsOf(batch.records), ErrorMessage(err), err)
		}
		return nil
	}
}

// handleConnectionError fails over after a batch's retries have run out on a
// connection failure: the connection switches from the cluster the batch was
// routed for to another, then the shard mapping and the queues are rebuilt
// for it. It returns why the batch fails: the
// failover's failure, with the workers' causes ("<failure>.  Original
// causes  encountered by workers: [ ... ]"), or the rebuild's.
//
// A batch routed for a cluster the inserter has rebuilt away from since, as
// a batch queued behind the one that failed over is, fails over nothing: it
// reports stale, for its records to be routed again for the cluster in use.
//
// So does a batch routed for a cluster the poller has since failed the
// connection back from, to a primary found ready: the queues are rebuilt for
// the primary first, and its records go there, with no failover counted and no
// switch made. Failing over from the cluster left instead, with a switch count
// the fail-back did not move, would walk from the primary back to it, circle
// back, and fail the batch, though the connection is on a healthy primary.
// Should the
// rebuild leave the queues as they were, as in head-node mode, the batch fails
// over as before.
//
// A batch whose records have failed over as many times as there are
// clusters gives up with the connection's own failure for a ring tried
// throughout, rather than fail over again: a failover that leaves the
// queues as they were, as in head-node mode or when the new cluster's shard
// mapping cannot be fetched, would send the records back where they failed,
// for ever.
func (bi *bulkInserter) handleConnectionError(ctx context.Context, cause error, workerURL string,
	job *flushJob) (stale bool, err error) {
	log := bi.logger().Sugar()
	log.Warnf("Caught connection failure on worker %s: %s", workerURL, cause)
	failoverFailed := func(err error) error {
		log.Errorf("HA failover failed: %s", err)
		return NewCausedError(ErrorMessage(err)+".  Original causes  encountered by workers: "+
			originalCauses(workerURL, cause), err)
	}
	routedForAnother := func() (bool, error) {
		log.Debugf("The batch was routed for cluster %s, which the inserter has since left; not failing over",
			job.cluster.headURL)
		return true, nil
	}
	if job.cluster.headURL != nil && !bi.routing.Load().cluster.same(job.cluster) {
		return routedForAnother()
	}
	if now := clusterPositionOf(bi.kinetica); job.cluster.headURL != nil && job.cluster.failedBackTo(now) {
		log.Debugf("The batch was routed for cluster %s, which the connection has since failed back from to %s; "+
			"rebuilding for it, not failing over", job.cluster.headURL, urlText(now.headURL))
		if _, err := bi.updateShardMapping(ctx, true); err != nil {
			log.Debugf("Updating the shard mapping failed with error: %s", ErrorMessage(err))
			return false, NewCausedError(ErrorMessage(err), err)
		}
		// A rebuild owed is made before the records' batches are sent
		if bi.rebuildOwed.Load() || !bi.routing.Load().cluster.same(job.cluster) {
			return true, nil
		}
	}
	if job.failovers >= bi.kinetica.GetHARingSize() {
		return false, failoverFailed(bi.kinetica.failoverExhaustedError())
	}
	if job.cluster.headURL != nil {
		failedOver, err := bi.forceFailover(ctx, job.cluster)
		if err != nil {
			return false, failoverFailed(err)
		}
		if !failedOver {
			return routedForAnother()
		}
		log.Debug("HA failover succeeded")
	}
	log.Debug("Updating worker queues")
	updated, err := bi.updateShardMapping(ctx, true)
	if err != nil {
		log.Debugf("Updating the shard mapping failed with error: %s", ErrorMessage(err))
		return false, NewCausedError(ErrorMessage(err), err)
	}
	log.Debugf("Did we update the worker queue? %t", updated)
	return false, nil
}

// rerouteRecords routes each record of a batch through the current routing
// state, and hands the records bound for each destination over as a batch at
// once, in the batch's flush generation, with the failovers they have been
// through, and sharing the batch's turn among the batches sharing its keys,
// which so holds back the batches after it until they are done: after a
// failover, for a batch routed for the cluster that failed, or for a batch
// routed for a cluster the inserter has since left. A record that cannot be
// routed goes to the error queue, as insert would refuse it, with no URL.
// Records the state has no destination for while it may be stale are all
// routed again after a rebuild (see rebuildForRefusal).
func (bi *bulkInserter) rerouteRecords(job *flushJob, failovers int) {
	routing, byWorker, refused := bi.routeEntries(job.records)
	if len(refused) > 0 && bi.rebuildForRefusal(refused[0].err) {
		routing, byWorker, refused = bi.routeEntries(job.records)
	}
	for _, r := range refused {
		bi.logger().Sugar().Warnf("Could not re-route a record for table '%s' after a failover: %s", bi.tableName, r.err)
		bi.queueError("", bi.tableName, []any{r.record}, ErrorMessage(r.err), r.err)
	}
	for workerIdx, records := range byWorker {
		if len(records) == 0 {
			continue
		}
		batch := cutBatch{routing: routing, workerIdx: workerIdx, records: records}
		if err := bi.dispatchIn(job, batch, bi.tryPermit(), failovers); err != nil {
			bi.queueError("", batch.insertURL(), recordsOf(records), ErrorMessage(err), err)
		}
	}
}

// refusedRecord is a record that could not be routed, and why.
type refusedRecord struct {
	record any
	err    error
}

// routeEntries routes buffered records through the current routing state,
// which it returns, with the records bound for each destination and those
// that have none, each in their order.
func (bi *bulkInserter) routeEntries(entries []queuedRecord) (*routingState, [][]queuedRecord, []refusedRecord) {
	routing := bi.routing.Load()
	byWorker := make([][]queuedRecord, len(routing.queues))
	var refused []refusedRecord
	for _, entry := range entries {
		workerIdx, routed, err := bi.routeEntry(routing, entry)
		if err != nil {
			refused = append(refused, refusedRecord{entry.record, err})
			continue
		}
		byWorker[workerIdx] = append(byWorker[workerIdx], routed)
	}
	return routing, byWorker, refused
}
