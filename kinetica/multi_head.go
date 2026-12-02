package kinetica

// The multi-head capability of the cluster in use: which worker rank
// addresses this client reaches, probed once per arrival on a cluster, and
// published as an immutable snapshot that bulk inserters and record
// retrievers build their routing from.

import (
	"context"
	"net/url"
)

// ProbeCurrentClusterMultiHead re-reads the current cluster's worker rank
// addresses from that cluster's own system properties and records whether
// multi-head operations are usable there, returning that.
//
// This is a capability probe, not a health check: a cluster whose head node
// is up is usable whatever its workers are doing, and the answer only
// decides multi-head versus head-node-only. Each rank's candidate addresses
// are tried, so a rank is only written off once every address advertised for
// it has failed.
//
// Addresses are resolved with the connection's hostname regex: what this
// writes is connection-scoped state that every multi-head object reads.
//
// With auto-discovery off, whether by the options or by the connection
// itself on finding it could not discover, nothing is read and the answer is
// false: multi-head is then used on no cluster of the ring.
func (kinetica *Kinetica) ProbeCurrentClusterMultiHead(ctx context.Context) bool {
	// One probe at a time: the addresses and the verdict it publishes are
	// not a pair that can be interleaved with another probe's.
	if err := acquireLock(ctx, kinetica.probeLock, "the multi-head probe"); err != nil {
		return kinetica.IsMultiHeadAvailable()
	}
	defer releaseLock(kinetica.probeLock)
	return kinetica.probeCurrentClusterMultiHeadLocked(ctx)
}

// probeCurrentClusterMultiHeadLocked is the probe itself, run under
// probeLock.
func (kinetica *Kinetica) probeCurrentClusterMultiHeadLocked(ctx context.Context) bool {
	log := kinetica.log().Sugar()

	// Auto-discovery off is a choice for the whole connection that multi-head
	// is used on no cluster of the ring. A cluster then holds no rank
	// addresses, and reading some here would turn multi-head on against that
	// choice, on the cluster a failover or a fail-back has just arrived at.
	// The arrival is owed nothing beyond that answer.
	if !kinetica.IsAutoDiscoveryEnabled() {
		kinetica.mu.Lock()
		if cluster := kinetica.currentClusterLocked(); cluster != nil {
			cluster.probeOwed = false
		}
		kinetica.mu.Unlock()
		return false
	}

	kinetica.mu.RLock()
	slot := kinetica.currentClusterSlotLocked()
	if slot < 0 {
		kinetica.mu.RUnlock()
		return false
	}
	cluster := kinetica.hostAddresses[slot]
	wasAvailable := cluster.IsMultiHeadAvailable()
	headNodeURL := cloneURL(cluster.activeHeadNodeURL)
	heldWorkerURLs := cluster.snapshot.getWorkerRankURLs()
	kinetica.mu.RUnlock()

	// Whether the server has multi-head on at all, for the reason given when
	// it is found unavailable. Taken to be on where the properties cannot be
	// read.
	serverMultiHeadEnabled := true

	// Resolution draws on four properties, ordered so that addresses an
	// operator configured are tried before ones the server discovered for
	// itself.
	workerURLs, available, probeDecided, err := func() ([]*url.URL, bool, bool, error) {
		properties, err := kinetica.getSystemPropertiesAtURL(ctx, headNodeURL)
		if err != nil {
			return nil, false, false, err
		}
		serverMultiHeadEnabled = getIsMultiHeadEnabled(properties)
		retained, err := retainMatchingRankCandidateURLs(extractRankCandidateURLs(properties), kinetica.hostnameRegex)
		if err != nil {
			return nil, false, false, err
		}
		rankHost := extractRankHostMapping(properties, len(retained))
		// A server on this machine is checked against its own identity, as
		// no address it advertises can be ruled out by locality.
		referenceSignature := ""
		if isLocalAddress(ctx, headNodeURL.Hostname()) {
			referenceSignature = clusterIdentitySignature(properties)
		}
		available, selected := kinetica.probeRankCandidateURLs(ctx, retained, rankHost, headNodeURL, referenceSignature)
		return selected, available, true, nil
	}()
	if err != nil {
		log.Debugf("Could not refresh worker addresses for cluster <%s>: %v", headNodeURL, err)
		workerURLs, available, probeDecided = heldWorkerURLs, false, false
	}

	if len(workerURLs) == 0 {
		available = false
	} else if !probeDecided {
		// Fell back to the addresses already held, which carry no candidates
		// to search: probe them as they are. Empty slots are ranks removed
		// from the cluster, not ranks that are down.
		available = true
		for _, worker := range workerURLs {
			if worker != nil && !kinetica.isRankRunning(ctx, worker) {
				available = false
				break
			}
		}
	}

	// The single publication: a new snapshot carries the addresses and the
	// verdict together, and its identity tells every multi-head object that
	// this cluster's answer has been replaced. The arrival's probe is then
	// done; the marker is cleared with it, so a caller that sees it clear
	// sees the snapshot that goes with it.
	kinetica.mu.Lock()
	if slot < len(kinetica.hostAddresses) {
		kinetica.hostAddresses[slot].snapshot = newMultiHeadState(workerURLs, available)
		kinetica.hostAddresses[slot].probeOwed = false
	}
	kinetica.mu.Unlock()

	// Announce only the transition; a cluster already known to be degraded
	// is reported when the switch onto it happens.
	if wasAvailable && !available {
		log.Warnf("Multi-head operations are not available on cluster <%s>: %s. Operations will use the head node only.",
			headNodeURL, multiHeadUnavailableReason(len(workerURLs) > 0, serverMultiHeadEnabled))
	}
	return available
}

// multiHeadUnavailableReason says why a probe found multi-head unavailable
// on a cluster: worker addresses are held and some rank answers on none of
// its own, the server has multi-head on and advertises no worker rank
// address, or the server has multi-head off.
func multiHeadUnavailableReason(hasWorkerURLs, serverMultiHeadEnabled bool) string {
	switch {
	case hasWorkerURLs:
		return "its worker addresses are not reachable from this client"
	case serverMultiHeadEnabled:
		return "it advertises no worker rank addresses, though multi-head is enabled at the server (" +
			systemPropertiesResponseServerURLs + " names none)"
	default:
		return "multi-head is off at the server"
	}
}

// probeRankCandidateURLs probes each rank's candidate URLs and records the
// one that answered.
//
// It is ordered by host rather than by rank: the first candidate that
// answers for any rank on a host has its address noted as that host's
// preferred one, and the host's other ranks try their candidate on that
// address first. A success settles the preferred address for the host, not
// the other ranks, which are each still probed; a failure settles nothing;
// and the preference is an ordering, never a restriction. The head node's
// own address seeds its host's preference, unless it names more than one
// host.
//
// referenceSignature is the identity signature of the cluster being probed,
// or "" to accept any address that answers; it is passed on to each rank's
// search (see getRunningRankURL).
//
// It returns whether every live rank answered on some candidate, and the
// worker slots (entry i is rank i+1), with nil for a removed rank and an
// unreachable rank's first candidate.
func (kinetica *Kinetica) probeRankCandidateURLs(ctx context.Context, candidates rankCandidates, rankHost []int,
	headNodeURL *url.URL, referenceSignature string) (bool, []*url.URL) {
	log := kinetica.log().Sugar()
	// Keyed by the full address text
	answeredByAddress := map[string]bool{}
	preferredHostByHost := map[int]string{}
	differentClusterByAddress := map[string]bool{}

	// An address naming more than one host cannot stand for any of them
	nonIdentifying := getNonIdentifyingHosts(candidates, rankHost)
	if len(rankHost) > 0 && rankHost[0] >= 0 && headNodeURL.Hostname() != "" {
		if _, ok := nonIdentifying[headNodeURL.Hostname()]; !ok {
			preferredHostByHost[rankHost[0]] = headNodeURL.Hostname()
		}
	}

	allReachable := true
	selected := []*url.URL{}
	// Slot 0 is the head rank, which is not a worker and is not probed
	for rank := 1; rank < len(candidates); rank++ {
		slot := candidates[rank]
		if slot == nil {
			selected = append(selected, nil) // slot kept for a removed rank
			continue
		}

		host := -1
		if rank < len(rankHost) {
			host = rankHost[rank]
		}
		preferredHost := ""
		if host >= 0 {
			preferredHost = preferredHostByHost[host]
		}

		answered := kinetica.getRunningRankURL(ctx, orderURLsByPreferredHostFirst(*slot, preferredHost),
			answeredByAddress, rankLabel(rank), referenceSignature, differentClusterByAddress)
		if answered == nil {
			// Keep the first so the published addresses still describe what
			// would be used, and report the addresses tried.
			log.Debugf("%s answered on none of %s", rankLabel(rank), urlList(*slot))
			var first *url.URL
			if len(*slot) > 0 {
				first = (*slot)[0]
			}
			selected = append(selected, first)
			allReachable = false
			continue
		}

		// A success settles the address for the host, not the ranks, and
		// only where the address identifies that host in the first place.
		if host >= 0 {
			answeredHost := answered.Hostname()
			if _, ambiguous := nonIdentifying[answeredHost]; ambiguous {
				log.Debugf("%s answered at <%s>, which names more than one host; using it for this rank only",
					rankLabel(rank), answered)
			} else if _, ok := preferredHostByHost[host]; !ok {
				preferredHostByHost[host] = answeredHost
			}
		}
		selected = append(selected, answered)
	}
	return allReachable, selected
}

// getRunningRankURL returns the first of a rank's candidate URLs that
// answers and, where referenceSignature is given, does not report a
// different cluster; or nil. answeredByAddress, if not nil, memoizes
// outcomes across ranks, keyed by the full address text.
//
// referenceSignature is the identity signature of the cluster this
// connection was opened against, or "" to accept any address that answers.
// It is given only where the locality filter cannot help: a server on this
// machine, where every advertised address looks legitimate and only the
// cluster's own report tells a second instance on another port apart.
// differentClusterByAddress holds the verdicts already reached (see
// isDifferentCluster).
func (kinetica *Kinetica) getRunningRankURL(ctx context.Context, candidates []*url.URL, answeredByAddress map[string]bool,
	what string, referenceSignature string, differentClusterByAddress map[string]bool) *url.URL {
	for _, candidate := range candidates {
		address := candidate.String()
		answered, known := answeredByAddress[address]
		if !known {
			answered = kinetica.isRankRunning(ctx, candidate)
			if answeredByAddress != nil {
				answeredByAddress[address] = answered
			}
		}
		if answered {
			// Answering is not belonging. A candidate that reports a different
			// cluster is treated as not having answered: this is the only
			// check that reaches two clusters on one machine, where neither
			// address is remote and the locality filter therefore abstains.
			if referenceSignature != "" &&
				kinetica.isDifferentCluster(ctx, candidate, referenceSignature, differentClusterByAddress) {
				continue
			}
			return candidate
		}
		kinetica.log().Sugar().Debugf("%s did not answer at <%s>", what, candidate)
	}
	return nil
}

// isDifferentCluster reports whether a candidate address, one that has
// already answered a liveness probe, demonstrably belongs to a different
// cluster than the one whose identity signature is reference.
//
// It rejects on evidence only. A differing signature proves the addresses are
// different clusters; a matching one proves nothing and is no objection.
// Where the candidate's properties cannot be read, or report an empty
// signature, or there is no reference, the candidate is accepted: an
// unreachable address fails its own probe, and a reachable one that will not
// answer this is not evidence of anything. The properties are read once per
// address; seen holds the verdicts by full address, not by host, since two
// clusters on one machine differ only by port.
func (kinetica *Kinetica) isDifferentCluster(ctx context.Context, candidate *url.URL, reference string,
	seen map[string]bool) bool {
	if reference == "" {
		return false // nothing to compare against
	}
	address := candidate.String()
	if decided, ok := seen[address]; ok {
		return decided
	}
	log := kinetica.log().Sugar()
	different := false
	if properties, err := kinetica.getSystemPropertiesAtURL(ctx, candidate); err != nil {
		log.Debugf("Could not read properties at <%s> to compare clusters: %s", candidate, ErrorMessage(err))
	} else {
		signature := clusterIdentitySignature(properties)
		different = signature != "" && signature != reference
		if different {
			log.Debugf("Address <%s> answers, but reports a different cluster than the one reached; skipping it",
				candidate)
		}
	}
	seen[address] = different
	return different
}

// isRankRunning reports whether a rank is running at rankURL, by a quick
// check through the fast client (2 seconds to connect, 2 to answer, no
// retries); any error means not running, an authorization failure included.
func (kinetica *Kinetica) isRankRunning(ctx context.Context, rankURL *url.URL) bool {
	running, err := kinetica.isSystemRunning(ctx, rankURL)
	if err != nil {
		// Could not determine it; treat as unreachable, which is the safe
		// direction: it costs multi-head, not the failover.
		kinetica.log().Sugar().Debugf("Rank address <%s> could not be probed: %v", rankURL, err)
		return false
	}
	return running
}

// resolveReachableHeadNodeURL returns the address the cluster's head rank
// answers on, searched across every address advertised for it rather than only
// the one selection preferred: in the order selection established, with
// addresses naming more than one host last. It returns nil if none answered.
//
// serverIsLocal says whether the address this connection was opened through
// names this machine. Where it does not, a candidate naming this machine is
// not probed, as a probe there answers whenever anything local is listening;
// where it does, candidates are instead checked against the cluster's own
// identity, as no address can be ruled out by locality.
func (kinetica *Kinetica) resolveReachableHeadNodeURL(ctx context.Context, systemProperties map[string]string,
	selected *url.URL, serverIsLocal bool) *url.URL {
	var candidates []*url.URL
	retained, err := retainMatchingRankCandidateURLs(extractRankCandidateURLs(systemProperties), kinetica.hostnameRegex)
	if err != nil {
		// Selection already produced selected from these same properties,
		// so a failure here means only that there are no alternates.
		kinetica.log().Sugar().Debugf("Could not re-derive head rank candidates: %s", ErrorMessage(err))
	} else {
		// The same credibility filter as the rank addresses get
		for rank, slot := range retained {
			if slot != nil {
				credible := retainCredibleURLs(ctx, *slot, serverIsLocal, "head rank candidate")
				retained[rank] = &credible
			}
		}
		if len(retained) > 0 && retained[0] != nil {
			// An address naming several hosts must not be what a cluster
			// comes to be addressed by, so the ones naming a single host go
			// first; that takes the whole cluster's candidates, as an address
			// is only ambiguous relative to the other hosts it appears under.
			rankHost := extractRankHostMapping(systemProperties, len(retained))
			candidates = orderURLsByUniqueHostsFirst(*retained[0], getNonIdentifyingHosts(retained, rankHost))
		}
	}
	if len(candidates) == 0 {
		candidates = []*url.URL{selected}
	}

	// The identity comparison is spent only where the locality filter
	// abstains
	referenceSignature := ""
	if serverIsLocal {
		referenceSignature = clusterIdentitySignature(systemProperties)
	}
	return kinetica.getRunningRankURL(ctx, candidates, nil, "Head rank", referenceSignature, map[string]bool{})
}

// currentMultiHeadState returns the current cluster's multi-head state, or
// nil where there is no current cluster. Multi-head objects keep the one
// they last built from and compare by pointer; a new one means the cluster's
// answer was replaced.
func (kinetica *Kinetica) currentMultiHeadState() *multiHeadState {
	kinetica.mu.RLock()
	defer kinetica.mu.RUnlock()
	if cluster := kinetica.currentClusterLocked(); cluster != nil {
		return cluster.snapshot
	}
	return nil
}

// markArrivalOwesProbe records that the cluster now current has been newly
// arrived on and so owes a capability probe. Every path that moves the
// connection to a different cluster calls it.
func (kinetica *Kinetica) markArrivalOwesProbe() {
	kinetica.mu.Lock()
	defer kinetica.mu.Unlock()
	if cluster := kinetica.currentClusterLocked(); cluster != nil {
		cluster.probeOwed = true
	}
}

// acquireMultiHeadState answers with the current cluster's multi-head
// state: the way a multi-head object obtains rank addresses.
//
// The caller says what it observed and the connection decides what that
// costs. topologyMayHaveMoved is true where the caller saw something that can
// move rank addresses without moving the connection, a change of shard
// version, and the cluster is probed again before answering. Otherwise the
// answer is what the connection holds, once this arrival's own probe has
// run: a cluster is probed once per arrival, not once per object.
func (kinetica *Kinetica) acquireMultiHeadState(ctx context.Context, topologyMayHaveMoved bool) *multiHeadState {
	if topologyMayHaveMoved {
		kinetica.ProbeCurrentClusterMultiHead(ctx)
	} else {
		kinetica.awaitArrivalProbe(ctx)
	}
	return kinetica.currentMultiHeadState()
}

// awaitArrivalProbe ensures this arrival's probe has happened before the
// caller reads addresses, without performing a second one. Usually the
// switching caller has already probed; otherwise this waits out its probe, or
// performs the one the arrival owes: the arrival made by connecting has no
// switching caller, so the first object built on the connection performs it.
//
// The marker is read under mu, which is released before the probe lock is
// asked for, and the probe lock is held across the probe's requests by
// itself: a failover or a fail-back marks the arrival under the switch lock,
// releases it, and only then probes, so no caller holds one of the two locks
// while waiting for the other. A caller whose ctx ends while it waits reads
// what the connection holds.
func (kinetica *Kinetica) awaitArrivalProbe(ctx context.Context) {
	if !kinetica.isProbeOwed() {
		return
	}
	if err := acquireLock(ctx, kinetica.probeLock, "the multi-head probe"); err != nil {
		return
	}
	defer releaseLock(kinetica.probeLock)
	if kinetica.isProbeOwed() {
		kinetica.probeCurrentClusterMultiHeadLocked(ctx)
	}
}

// isProbeOwed reports whether the current cluster owes a probe.
func (kinetica *Kinetica) isProbeOwed() bool {
	kinetica.mu.RLock()
	defer kinetica.mu.RUnlock()
	cluster := kinetica.currentClusterLocked()
	return cluster != nil && cluster.probeOwed
}

// IsMultiHeadAvailable reports whether multi-head operations can be used
// against the cluster in use: the user must not have disabled auto-discovery
// (a connection-wide choice), and the cluster must actually have given this
// client usable worker addresses (an observation about that one cluster).
func (kinetica *Kinetica) IsMultiHeadAvailable() bool {
	if !kinetica.IsAutoDiscoveryEnabled() {
		return false
	}
	kinetica.mu.RLock()
	defer kinetica.mu.RUnlock()
	// No cluster known yet is not a reason to declare multi-head
	// unavailable; nothing has observed otherwise.
	if cluster := kinetica.currentClusterLocked(); cluster != nil {
		return cluster.IsMultiHeadAvailable()
	}
	return true
}

// responseInfoDataRerouted is the key of the response info entry by which
// the server tells the client it routed the request's data somewhere other
// than where the client's shard mapping said it should go: shard rebalancing
// is under way and the client's mapping is stale.
const responseInfoDataRerouted = "data_rerouted"

// isDataRerouted reports whether a response's info map carries the
// data-rerouted flag, meaning the client's shard mapping is stale and should
// be refreshed. The server sets it to "1"; "true" is taken too.
func isDataRerouted(info map[string]string) bool {
	switch info[responseInfoDataRerouted] {
	case "1", "true":
		return true
	}
	return false
}
