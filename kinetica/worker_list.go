package kinetica

import (
	"context"
	"net/url"
	"regexp"
)

// WorkerList is the list of worker rank URLs a bulk inserter or record
// retriever uses for multi-head operations: a view of the addresses the
// connection has already discovered.
//
// The addresses belong to the connection, not to this list. A Kinetica
// discovers each cluster's rank addresses, applies the connection's hostname
// regex to them, and keeps the result per cluster; this is a view of that.
// It does not resolve or filter addresses of its own: a filter could not
// survive a failover, as one tuned for a cluster's addressing may match
// nothing on the next. Set the regex on the connection instead, with
// KineticaOptions.SetHostnameRegex.
//
// The one choice that is meaningful per object is declining multi-head
// altogether; see NewWorkerListEmpty. A WorkerList literal, &WorkerList{}
// included, is a list of given URLs: it does not decline multi-head, and the
// object given it takes the cluster's ranks when it rebuilds its worker list.
//
// Entry i of URLs is rank i+1; the head rank is not a member, and a rank
// removed from the cluster keeps its slot as nil. The worker indices of the
// shard routing table are rank numbers, so compacting the list would
// misroute every rank above the hole.
type WorkerList struct {
	// URLs holds the worker URLs; nil entries are removed ranks.
	URLs []*url.URL

	// disableMultiHead records that the caller asked for head-node-only
	// operation by handing over NewWorkerListEmpty.
	disableMultiHead bool
}

// NewWorkerListEmpty returns an empty WorkerList, which declines multi-head
// operations for the bulk inserter or record retriever it is given to. That
// object routes through the head node for its lifetime: the choice is not
// undone when its worker list is rebuilt after a failover or a shard
// rebalance.
//
// This declines multi-head for one object while keeping the connection's
// failover; disabling auto-discovery is not the same, as it also stops the
// client discovering the other clusters of an HA ring. Nothing inside this
// package may use it: it is a caller's statement of intent.
func NewWorkerListEmpty() *WorkerList {
	return &WorkerList{URLs: []*url.URL{}, disableMultiHead: true}
}

// NewWorkerListFromCluster returns the worker rank addresses the connection
// holds for the cluster it is on, filtered by the connection's hostname
// regex.
//
// The addresses are those the connection has found to answer. A cluster the
// connection has just arrived on, by connecting, failing over or failing
// back, is probed for them once; the first caller to ask performs that probe,
// or waits for the one under way, and every later one is answered from what
// the connection holds, without a request. The wait ends when the connection
// is closed.
//
// Where the connection has no worker addresses for the cluster (multi-head is
// off at the server, the cluster advertises none this client can use, or
// those advertised do not answer) the list is empty, and the object using it
// operates through the head node.
func NewWorkerListFromCluster(db *Kinetica) *WorkerList {
	return newWorkerListFromSnapshot(db.acquireMultiHeadState(db.lifetime, false))
}

// newWorkerListFromSnapshot returns the worker list of the multi-head state
// the caller already holds. A caller rebuilding its worker list builds from
// the state it took, so that no probe can land in between. No state, or one
// of a cluster that cannot give this client multi-head, gives an empty list,
// which is not a declined one: a later rebuild can still populate it.
func newWorkerListFromSnapshot(snapshot *multiHeadState) *WorkerList {
	if snapshot != nil && snapshot.isMultiHeadAvailable() {
		return newWorkerListWithURLs(snapshot.getWorkerRankURLs())
	}
	packageLogger().Debug("Multi-head is not available on the current cluster; worker list is empty")
	return newWorkerListWithURLs(nil)
}

// newWorkerListWithURLs returns a list of the given worker rank URLs.
func newWorkerListWithURLs(urls []*url.URL) *WorkerList {
	if urls == nil {
		urls = []*url.URL{}
	}
	return &WorkerList{URLs: urls}
}

// NewWorkerListFromURLs returns a WorkerList of the given URLs, nil in the
// slot of a removed rank. The list is honored as given, but is not
// maintained: after the connection fails over or back, the object using it
// adopts that cluster's addresses instead.
//
// Deprecated: this is for internal use. Give a BulkInserter or
// RecordRetriever no worker list to use the connection's own addresses, or
// NewWorkerListEmpty to decline multi-head.
func NewWorkerListFromURLs(urls []*url.URL) *WorkerList {
	return newWorkerListWithURLs(urls)
}

// NewWorkerList returns the connection's discovered worker addresses. It
// never fails; the error is kept for compatibility.
//
// Deprecated: use NewWorkerListFromCluster, which cannot fail.
func NewWorkerList(db *Kinetica) (*WorkerList, error) {
	return NewWorkerListFromCluster(db), nil
}

// NewWorkerListWithRegex returns the connection's discovered worker
// addresses; the regex is ignored, with a warning. It never fails.
//
// Deprecated: the regex is ignored; set it on the connection with
// KineticaOptions.SetHostnameRegex, as a filter at this scope cannot survive
// a failover. Use NewWorkerListFromCluster.
func NewWorkerListWithRegex(db *Kinetica, ipRegex *regexp.Regexp) (*WorkerList, error) {
	if ipRegex != nil {
		db.log().Sugar().Warnf("Ignoring the IP regex given to a WorkerList <%s>; worker addresses are filtered by the "+
			"connection. Use KineticaOptions.SetHostnameRegex() instead.", ipRegex)
	}
	return NewWorkerListFromCluster(db), nil
}

// NewWorkerListWithPrefix returns the connection's discovered worker
// addresses; the prefix is ignored, with a warning. It never fails.
//
// Deprecated: the prefix is ignored; set a regex on the connection with
// KineticaOptions.SetHostnameRegex. Use NewWorkerListFromCluster.
func NewWorkerListWithPrefix(db *Kinetica, ipPrefix string) (*WorkerList, error) {
	if ipPrefix != "" {
		db.log().Sugar().Warnf("Ignoring the IP prefix given to a WorkerList <%s>; worker addresses are filtered by the "+
			"connection. Use KineticaOptions.SetHostnameRegex() instead.", ipPrefix)
	}
	return NewWorkerListFromCluster(db), nil
}

// GetIpRegex returns nil: a worker list has no regex of its own.
//
// Deprecated: addresses are filtered by the connection; see
// KineticaOptions.SetHostnameRegex.
func (wl *WorkerList) GetIpRegex() *regexp.Regexp {
	return nil
}

// IsMultiHeadEnabled reports whether multi-head operations can be used with
// this list: whether it names any worker rank.
func (wl *WorkerList) IsMultiHeadEnabled() bool {
	return !wl.IsEmpty()
}

// disablesMultiHead reports whether this list is a caller's request for
// head-node-only operation: true only for NewWorkerListEmpty. The rebuild
// paths consult it, and never replace such a list.
func (wl *WorkerList) disablesMultiHead() bool {
	return wl.disableMultiHead
}

// Size returns the number of worker slots, removed ranks included.
func (wl *WorkerList) Size() int {
	return len(wl.URLs)
}

// IsEmpty reports whether the list has no worker slots.
func (wl *WorkerList) IsEmpty() bool {
	return len(wl.URLs) == 0
}

// Get returns the URL of worker slot index (rank index+1), or nil for a
// removed rank or an index out of range.
func (wl *WorkerList) Get(index int) *url.URL {
	if index < 0 || index >= len(wl.URLs) {
		return nil
	}
	return wl.URLs[index]
}

// Push adds a worker slot: a URL, or nil for a removed rank.
func (wl *WorkerList) Push(u *url.URL) {
	wl.URLs = append(wl.URLs, u)
}

// Add adds a worker URL.
func (wl *WorkerList) Add(u *url.URL) {
	wl.URLs = append(wl.URLs, u)
}

// ToURLStrings returns the URLs of the live workers, skipping removed
// ranks. The result is compacted, so its indices are not rank numbers: never
// use it for shard routing, only where any live worker will do.
func (wl *WorkerList) ToURLStrings() []string {
	urls := []string{}
	for _, u := range wl.URLs {
		if u != nil {
			urls = append(urls, u.String())
		}
	}
	return urls
}

// GetURLStrings returns the URLs as strings, slot for slot, with "" for a
// removed rank.
func (wl *WorkerList) GetURLStrings() []string {
	result := make([]string, len(wl.URLs))
	for i, u := range wl.URLs {
		if u != nil {
			result[i] = u.String()
		}
	}
	return result
}

// Equal reports whether two lists name the same ranks, removed ranks
// included, comparing them slot for slot, each URL's host name resolved. So
// a list naming http://localhost:9192 equals one naming
// http://127.0.0.1:9192, and an explicit list survives a rebuild that finds
// the cluster's addresses spelled differently. The head-node-only intent is
// not compared: the rebuild paths use this to decide whether a cluster's
// addresses have changed.
func (wl *WorkerList) Equal(other *WorkerList) bool {
	return wl.equal(context.Background(), other)
}

// equal is Equal, resolving host names within ctx.
func (wl *WorkerList) equal(ctx context.Context, other *WorkerList) bool {
	if wl == nil || other == nil {
		return wl == other
	}
	if len(wl.URLs) != len(other.URLs) {
		return false
	}
	for i, u := range wl.URLs {
		// The same text is the same address without a lookup, even where two
		// lookups of its host name would disagree
		if !sameURL(u, other.URLs[i]) && !urlsEqual(ctx, u, other.URLs[i]) {
			return false
		}
	}
	return true
}
