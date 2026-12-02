package kinetica

// HA failover between the clusters of a connection's ring, and fail-back to
// the primary.

import (
	"context"
	"math/rand/v2"
	"net/url"
)

// acquireLock takes a lock held across network I/O, a channel of capacity
// one, unless ctx ends first. A caller whose ctx has already ended never
// takes it, free or not: select would choose at random between the two.
func acquireLock(ctx context.Context, lock chan struct{}, what string) error {
	if ctx.Err() != nil {
		return contextError(ctx, what)
	}
	select {
	case lock <- struct{}{}:
		return nil
	case <-ctx.Done():
		return contextError(ctx, what)
	}
}

// releaseLock releases a lock taken with acquireLock.
func releaseLock(lock chan struct{}) {
	<-lock
}

// randomizeURLs builds the order in which the HA clusters are tried:
// sequential, or for a random order shuffled, keeping the primary cluster
// first when one was given. It does not move the cluster pointer.
func (kinetica *Kinetica) randomizeURLs() {
	kinetica.mu.Lock()
	defer kinetica.mu.Unlock()
	indices := make([]int, len(kinetica.hostAddresses))
	for i := range indices {
		indices[i] = i
	}
	if kinetica.haFailoverOrder == HAFailoverOrderRandom {
		shuffle := func(s []int) { rand.Shuffle(len(s), func(i, j int) { s[i], s[j] = s[j], s[i] }) }
		if kinetica.primaryURLHostname == "" {
			kinetica.log().Debug("Randomizing all clusters for HA failover--no primary host given")
			shuffle(indices)
		} else {
			kinetica.log().Sugar().Debugf("Randomizing all cluster for HA failover except for primary host %s",
				kinetica.primaryURLHostname)
			if len(indices) > 2 {
				shuffle(indices[1:])
			}
		}
	}
	kinetica.haURLIndices = indices
}

// selectNextCluster moves the cluster pointer to the next cluster of the
// ring, counting the switch. Caller holds switchLock.
func (kinetica *Kinetica) selectNextCluster() {
	log := kinetica.log().Sugar()
	kinetica.mu.Lock()
	defer kinetica.mu.Unlock()
	ringSize := len(kinetica.hostAddresses)
	if ringSize == 0 {
		return
	}
	currentURL := func() string {
		if cluster := kinetica.currentClusterLocked(); cluster != nil {
			return cluster.activeHeadNodeURL.String()
		}
		return "None"
	}
	log.Debugf("Cluster switch #%d from cluster #%d (%s) to the next one",
		kinetica.numClusterSwitches+1, kinetica.currentClusterIndexPointer+1, currentURL())

	// Increment the index by one (wrapping around at the list end), and keep
	// a running count of how many times we had to switch clusters
	kinetica.currentClusterIndexPointer = (kinetica.currentClusterIndexPointer + 1) % ringSize
	kinetica.numClusterSwitches++
	kinetica.clusterMoves++

	log.Debugf("Cluster switch #%d to cluster #%d (%s)",
		kinetica.numClusterSwitches, kinetica.currentClusterIndexPointer+1, currentURL())

	// Announce a switch that lands on a cluster which cannot give this client
	// multi-head; capability is per cluster, so a failover can silently
	// reduce a connection that was running multi-head to head-node only.
	// Skipped while the cluster still owes a probe: "not available" is then
	// only "not yet established".
	if cluster := kinetica.currentClusterLocked(); cluster != nil && !cluster.probeOwed && !cluster.IsMultiHeadAvailable() {
		log.Warnf("Failed over to a cluster with no multi-head available <%s>: its worker addresses are not "+
			"reachable from this client. Operations will use the head node only.", cluster.activeHeadNodeURL)
	}
}

// setCurrentClusterIndexPointer moves the cluster pointer to index, counting
// the move if it is one.
func (kinetica *Kinetica) setCurrentClusterIndexPointer(index int) {
	kinetica.mu.Lock()
	if kinetica.currentClusterIndexPointer != index {
		kinetica.currentClusterIndexPointer = index
		kinetica.clusterMoves++
	}
	kinetica.mu.Unlock()
}

// clusterPosition is where the connection was: the head node URL of the
// cluster in use, and the cluster switches and the moves it had made. A
// failover's switch changes all three; a fail-back changes the URL and the
// moves, never the switches (see failBackToPrimaryCluster). Two positions
// read from one connection are the same only if it has not moved between
// them, whatever clusters it went through.
type clusterPosition struct {
	headURL  *url.URL
	switches int
	moves    int
}

// clusterPositionOf returns where the connection is now, read at once.
func clusterPositionOf(kinetica *Kinetica) clusterPosition {
	kinetica.mu.RLock()
	defer kinetica.mu.RUnlock()
	position := clusterPosition{switches: kinetica.numClusterSwitches, moves: kinetica.clusterMoves}
	if cluster := kinetica.currentClusterLocked(); cluster != nil {
		position.headURL = cloneURL(cluster.activeHeadNodeURL)
	}
	return position
}

// same reports whether two positions are the same.
func (p clusterPosition) same(other clusterPosition) bool {
	return p.moves == other.moves && p.switches == other.switches && sameURL(p.headURL, other.headURL)
}

// failedBackTo reports whether the connection has moved from p to now by
// fail-backs alone: it has moved, and switched no cluster on the way. A
// request in flight from p then failed on a cluster the connection had
// already left for a primary found ready, not on the one in use.
func (p clusterPosition) failedBackTo(now clusterPosition) bool {
	return now.moves != p.moves && now.switches == p.switches
}

// failedBackSince returns the head node URL of the cluster the connection has
// been failed back to since an attempt that began at start, or nil if it has
// not: if it has moved since by fail-backs alone, to a cluster that is not
// among failed, those the request has failed on, the attempt that failed went
// to a cluster the connection had left for a primary found ready, and the
// request is sent there next, failing over nothing. Failing over from the
// cluster left, with a switch count the fail-back did not move, would walk
// back to it and circle back. A cluster the request
// has already failed on is not tried again this way; the request fails over as
// before.
func (kinetica *Kinetica) failedBackSince(start clusterPosition, failed []*url.URL) *url.URL {
	now := clusterPositionOf(kinetica)
	if now.headURL == nil || !start.failedBackTo(now) {
		return nil
	}
	for _, u := range failed {
		if sameURL(u, now.headURL) {
			return nil
		}
	}
	return now.headURL
}

// getCurrentClusterIndexPointer returns the cluster pointer.
func (kinetica *Kinetica) getCurrentClusterIndexPointer() int {
	kinetica.mu.RLock()
	defer kinetica.mu.RUnlock()
	return kinetica.currentClusterIndexPointer
}

// SwitchURL switches the connection to the next usable cluster of its HA
// ring, and returns that cluster's head node URL. oldURL is the head node URL
// that was in use when the failure that initiated this switch occurred, and
// oldNumClusterSwitches the number of switches made before it (see
// GetNumClusterSwitches): with them, callers that fail on the same cluster at
// the same time switch once between them.
//
// It fails with KindFailoverDisabled when failover is disabled, and with
// KindHAUnavailable when no other cluster is usable.
func (kinetica *Kinetica) SwitchURL(ctx context.Context, oldURL string, oldNumClusterSwitches int) (string, error) {
	old, err := parseAbsoluteURL(oldURL)
	if err != nil {
		return "", NewError(KindAPI, "Invalid URL '"+oldURL+"': "+err.Error())
	}
	switched, err := kinetica.switchURL(ctx, old, oldNumClusterSwitches)
	if err != nil {
		return "", err
	}
	return switched.String(), nil
}

// switchURL switches to the next usable cluster for HA failover.
//
//   - Failover disabled fails at once.
//   - With one cluster, or once callers between them have switched as many
//     times as there are clusters, there is nothing to switch to.
//   - If another caller has already switched, its choice is adopted, once it
//     is known to be usable.
//   - Otherwise the ring is walked to the next cluster that is running and
//     not draining its HA queue; circling back to oldURL gives up and resets
//     the walk to the primary.
//
// It runs under switchLock, held across the health checks, so concurrent
// failovers cannot read and advance the cluster index in between each other
// and skip a cluster. The multi-head probe of the cluster switched to runs
// after the lock is released.
func (kinetica *Kinetica) switchURL(ctx context.Context, oldURL *url.URL, oldNumClusterSwitches int) (*url.URL, error) {
	log := kinetica.log().Sugar()
	currentText := "None"
	if current := kinetica.getURL(); current != nil {
		currentText = current.String()
	}
	log.Debugf("Attempting to switch URLs, from: %s; originally failing URL: %s", currentText, oldURL)

	if kinetica.disableFailover {
		log.Debug("Failover is disabled; returning an error")
		return nil, NewError(KindFailoverDisabled, "Failover is disabled!")
	}

	if err := acquireLock(ctx, kinetica.switchLock, oldURL.String()); err != nil {
		return nil, err
	}
	locked := true
	defer func() {
		if locked {
			releaseLock(kinetica.switchLock)
		}
	}()

	// If there is only one URL, then we can't switch URLs
	ringSize := kinetica.GetHARingSize()
	if ringSize == 1 {
		log.Debug("Only one cluster in ring--no fail-over cluster available")
		return nil, NewError(KindHAUnavailable, "Only one cluster in ring; HA failover unavailable")
	}

	// How many more times other callers have switched clusters since this
	// one was invoked:
	//
	//   count = 0             -> this caller is the first; switch to the next cluster
	//   0 < count < ring size -> another caller is switching or has switched
	//   count >= ring size    -> another caller has tried every cluster; give up
	count := max(kinetica.GetNumClusterSwitches()-oldNumClusterSwitches, 0)
	log.Debugf("Cluster fail-over attempts across all threads vs. total clusters in ring: %d vs. %d", count, ringSize)
	if count >= ringSize {
		return nil, kinetica.failoverExhaustedError()
	}

	// Check if another caller beat us to switching the URL. Adopt its choice
	// only once it is known to be usable: the switch it made may be old, or
	// may have been a circle-back that left the index on a cluster just found
	// unusable.
	if current := kinetica.getURL(); current != nil && !sameURL(current, oldURL) && count > 0 {
		if kinetica.isClusterUsable(ctx, current, true) {
			log.Debugf("Already failed over to URL: %s", current)
			return current, nil
		}
		if ctx.Err() != nil {
			return nil, contextError(ctx, current.String())
		}
		log.Debugf("Already failed over to URL: %s, but it is not usable; continuing to switch", current)
	}

	// This caller is the first one here--select the next cluster to use
	var switchedTo *url.URL
	for {
		kinetica.selectNextCluster()
		current := kinetica.getURL()
		if current == nil {
			return nil, NewError(KindHAUnavailable, "No current URL available")
		}

		// If we've circled back, give up
		if sameURL(current, oldURL) {
			log.Debugf("Current URL is the same as the original URL: %s; resetting to the primary and returning an error", oldURL)
			// Reset the ring walk to its starting position, index 0 (the
			// primary), so that a walk which gave up does not leave the
			// pointer parked where it stopped.
			kinetica.setCurrentClusterIndexPointer(0)
			kinetica.markArrivalOwesProbe()
			return nil, NewError(KindHAUnavailable, "Circled back to original URL; no clusters available for fail-over among these: "+
				urlList(kinetica.getURLs()))
		}

		// Accept the cluster only if it is running and not draining its HA
		// queue, not merely answering a ping.
		if kinetica.isClusterUsable(ctx, current, true) {
			switchedTo = current
			break
		}
		if ctx.Err() != nil {
			return nil, contextError(ctx, current.String())
		}
	}

	// Haven't circled back to the old URL; so keep the new one
	log.Warnf("Switched to fail-over URL: %s", switchedTo)
	kinetica.startFailbackPollerIfNeeded()

	// Mark the arrival before releasing the lock. The probe below runs
	// outside it, so a caller piggybacking on this switch can return and ask
	// for addresses first; the marker makes it wait for this arrival's probe
	// instead of reading the last visit's addresses.
	kinetica.markArrivalOwesProbe()
	releaseLock(kinetica.switchLock)
	locked = false

	// Establish multi-head on the cluster just switched to, once per switch
	// rather than once per multi-head object, and outside the switch lock.
	kinetica.ProbeCurrentClusterMultiHead(ctx)
	return switchedTo, nil
}

// failoverExhaustedError is switchURL's failure once its callers between
// them have failed over as many times as there are clusters in the ring.
func (kinetica *Kinetica) failoverExhaustedError() error {
	return NewError(KindHAUnavailable, "Fail-over attempted as many times as clusters in the ring; URLs attempted: "+
		urlList(kinetica.getURLs()))
}

// startFailbackPollerIfNeeded starts the fail-back poller after a failover
// has moved the connection off the primary cluster: only when there is a
// primary and more than one cluster, and not when a poller is already
// running.
func (kinetica *Kinetica) startFailbackPollerIfNeeded() {
	kinetica.mu.RLock()
	if kinetica.primaryURLHostname == "" || len(kinetica.hostAddresses) <= 1 {
		kinetica.mu.RUnlock()
		return
	}
	// The primary is kept at index 0 of the ring (see randomizeURLs).
	primary := cloneURL(kinetica.hostAddresses[0].activeHeadNodeURL)
	kinetica.mu.RUnlock()

	kinetica.failbackMu.Lock()
	defer kinetica.failbackMu.Unlock()
	if kinetica.lifetime.Err() != nil {
		return
	}
	if kinetica.failbackPoller != nil && kinetica.failbackPoller.isRunning() {
		return
	}
	access := primaryAccess{
		transport:          kinetica.transport,
		headers:            kinetica.headers,
		username:           kinetica.username,
		password:           kinetica.password,
		oauthToken:         kinetica.options.oauthToken,
		bypassSSLCertCheck: kinetica.options.ByPassSslCertCheck,
		trustStoreFilePath: kinetica.options.trustStoreFilePath,
		trustStorePassword: kinetica.options.trustStorePassword,
		logConfigFile:      kinetica.options.LogConfigFile,
		logger:             kinetica.log(),
	}
	// The poller holds the connection until it ends, to fail it back
	kinetica.failbackPoller = startFailbackPoller(kinetica.lifetime, primary, access,
		max(kinetica.failbackPollingInterval, minFailbackPollingInterval), kinetica.failBackToPrimaryCluster)
}

// failBackToPrimaryCluster switches the connection back to the primary
// cluster. The fail-back poller calls it from its own goroutine as soon as
// the primary is ready. From then on the getters, requests, host manager
// requests, bulk inserters and record retrievers all see the primary;
// requests already sent to the backup finish there.
//
// It does not touch the cluster switch count. That count is the baseline for
// switchURL's per-caller arithmetic, and bumping it here would spend one of
// every in-flight caller's attempts, so a cluster coming back could make
// another caller conclude the ring was exhausted. It counts the move
// instead (see clusterPosition). Multi-head objects notice the change by the
// identity of the snapshot they built from, which the probe below replaces,
// and a bulk inserter by the connection's URL having changed; a rebuild
// under way when it happens finds the connection's position moved, and
// publishes nothing it read.
//
// If ctx ends first (the connection is being closed), nothing changes.
func (kinetica *Kinetica) failBackToPrimaryCluster(ctx context.Context) {
	// Under the switch lock, so the move cannot interleave with a failover's
	// own index arithmetic
	if err := acquireLock(ctx, kinetica.switchLock, "the primary cluster"); err != nil {
		return
	}
	// Index 0 is the primary: the ring is ordered with it first
	kinetica.setCurrentClusterIndexPointer(0)
	// An arrival, exactly as a failover is
	kinetica.markArrivalOwesProbe()
	releaseLock(kinetica.switchLock)

	kinetica.log().Info("Failed back to the primary cluster; re-establishing multi-head")
	kinetica.ProbeCurrentClusterMultiHead(ctx)
}
