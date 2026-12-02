package kinetica

import (
	"fmt"
	"maps"
	"net/url"
	"sort"
	"strings"
)

// multiHeadState is a snapshot of a cluster's multi-head addresses and of
// whether multi-head is usable there, kept as one value.
//
// It is immutable, and replaced rather than edited. Its identity is the
// change signal: multi-head objects decide whether to rebuild by comparing
// the snapshot they last built from with the current one by pointer. That
// works only because a probe publishes a new one, so leaving a cluster and
// returning to it shows as a change. For the same reason every cluster has
// its own, never one shared between clusters.
type multiHeadState struct {
	workerRankURLs     []*url.URL
	multiHeadAvailable bool
}

func newMultiHeadState(workerRankURLs []*url.URL, multiHeadAvailable bool) *multiHeadState {
	return &multiHeadState{workerRankURLs: cloneURLs(workerRankURLs), multiHeadAvailable: multiHeadAvailable}
}

// getWorkerRankURLs returns a copy of the worker rank URLs, where entry i is
// rank i+1 and nil is a removed rank.
func (s *multiHeadState) getWorkerRankURLs() []*url.URL {
	return cloneURLs(s.workerRankURLs)
}

// isMultiHeadAvailable reports whether multi-head operations are usable.
func (s *multiHeadState) isMultiHeadAvailable() bool {
	return s.multiHeadAvailable
}

// cloneURLs returns a deep copy of a list of URLs, keeping nil entries.
func cloneURLs(urls []*url.URL) []*url.URL {
	if urls == nil {
		return []*url.URL{}
	}
	c := make([]*url.URL, len(urls))
	for i, u := range urls {
		c[i] = cloneURL(u)
	}
	return c
}

// ClusterAddressInfo holds the addresses of one cluster of a connection's HA
// ring: its active head node URL, worker rank URLs, host names, host manager
// URL and system properties.
//
// The values a Kinetica returns are copies: changing one does not change the
// connection.
type ClusterAddressInfo struct {
	activeHeadNodeURL *url.URL
	systemProperties  map[string]string
	// snapshot holds the worker rank URLs and the multi-head verdict, as one
	// value.
	snapshot *multiHeadState
	// probeOwed says the cluster still owes a capability probe for the
	// client's current visit to it: set when the connection arrives on the
	// cluster, and cleared by the probe that runs for that arrival. It
	// exists because the probe runs outside the switch lock, so a caller
	// that piggybacked on another's switch can ask for addresses before
	// that switch's probe has published any; this makes it wait for the
	// probe instead of reading what the last visit left behind.
	probeOwed        bool
	hostNames        map[string]struct{}
	hostManagerURL   *url.URL
	isPrimaryCluster bool
	// haStatus is the HA drained status ("drained", "draining",
	// "not_drained") as last reported, or nil.
	haStatus *string
}

// NewClusterAddressInfo returns the addresses of a discovered cluster.
// workerRankURLs holds nil in the slot of each rank removed from the
// cluster. The head and worker hosts are added to hostNames. Multi-head is
// taken to be available until a probe says otherwise.
func NewClusterAddressInfo(
	activeHeadNodeURL *url.URL,
	systemProperties map[string]string,
	workerRankURLs []*url.URL,
	hostNames map[string]struct{},
	hostManagerURL *url.URL,
) *ClusterAddressInfo {
	if hostNames == nil {
		hostNames = map[string]struct{}{}
	}
	if systemProperties == nil {
		systemProperties = map[string]string{}
	}
	info := &ClusterAddressInfo{
		activeHeadNodeURL: activeHeadNodeURL,
		systemProperties:  systemProperties,
		snapshot:          newMultiHeadState(workerRankURLs, true),
		probeOwed:         true,
		hostNames:         maps.Clone(hostNames),
		hostManagerURL:    hostManagerURL,
	}
	// Ensure that all the known ranks' hostnames are also accounted for
	info.updateHostnamesBasedOnRankURLs()
	return info
}

// NewClusterAddressInfoWithHostManagerPort returns the bare addresses of a
// cluster known only by its head node URL: one that was down at discovery,
// whose properties could not be read, or that was found with auto-discovery
// off. It has no workers and no claim to multi-head until a probe says
// otherwise.
//
// Behind httpd, inferred from the head node URL having a path (a lone "/" is
// none), the host manager is proxied on the head node's own port, beside it
// in the path; otherwise it is at hostManagerPort with no path.
func NewClusterAddressInfoWithHostManagerPort(activeHeadNodeURL *url.URL, hostManagerPort int) (*ClusterAddressInfo, error) {
	hostManagerURL := cloneURL(activeHeadNodeURL)
	if hasHTTPDPath(activeHeadNodeURL) {
		hostManagerURL.Path = hostManagerPathFor(activeHeadNodeURL)
		hostManagerURL.RawPath = ""
	} else {
		host, err := hostManagerHost(activeHeadNodeURL.Hostname(), hostManagerPort)
		if err != nil {
			return nil, err
		}
		hostManagerURL.Host = host
		hostManagerURL.Path, hostManagerURL.RawPath = "", ""
	}
	// Built from the protocol, host, port and path alone
	hostManagerURL.User = nil
	hostManagerURL.RawQuery, hostManagerURL.ForceQuery = "", false
	hostManagerURL.Fragment, hostManagerURL.RawFragment = "", ""
	packageLogger().Sugar().Debugf("Created host manager URL: %s", hostManagerURL)

	info := &ClusterAddressInfo{
		activeHeadNodeURL: activeHeadNodeURL,
		systemProperties:  map[string]string{},
		snapshot:          newMultiHeadState(nil, false),
		probeOwed:         true,
		hostNames:         map[string]struct{}{},
		hostManagerURL:    hostManagerURL,
	}
	info.updateHostnamesBasedOnRankURLs()
	return info, nil
}

// NewClusterAddressInfoFromURL returns the bare addresses of a cluster known
// only by its head node URL, with the host manager at the default port.
func NewClusterAddressInfoFromURL(activeHeadNodeURL *url.URL) (*ClusterAddressInfo, error) {
	return NewClusterAddressInfoWithHostManagerPort(activeHeadNodeURL, DefaultHostManagerPort)
}

// joinHostPort joins a host name and a port into a URL's host, bracketing an
// IPv6 address.
func joinHostPort(host string, port int) string {
	if strings.Contains(host, ":") {
		return fmt.Sprintf("[%s]:%d", host, port)
	}
	return fmt.Sprintf("%s:%d", host, port)
}

// hostManagerHost joins a host name and a host manager port into a URL's
// host, bracketing an IPv6 address, the port being the caller's or one the
// server reports: -1 leaves the port out, and one below -1 or above 65535
// fails.
func hostManagerHost(host string, port int) (string, error) {
	switch {
	case port < -1:
		return "", NewError(KindAPI, fmt.Sprintf("Error creating the host manager URL: Invalid port number :%d", port))
	case port > 65535:
		return "", NewError(KindAPI, "Error creating the host manager URL")
	case port == -1:
		if strings.Contains(host, ":") {
			return "[" + host + "]", nil
		}
		return host, nil
	}
	return joinHostPort(host, port), nil
}

// Clone returns a copy of the addresses that shares only the immutable
// multi-head snapshot with them.
func (c *ClusterAddressInfo) Clone() *ClusterAddressInfo {
	clone := *c
	clone.activeHeadNodeURL = cloneURL(c.activeHeadNodeURL)
	clone.systemProperties = maps.Clone(c.systemProperties)
	clone.hostNames = maps.Clone(c.hostNames)
	clone.hostManagerURL = cloneURL(c.hostManagerURL)
	if c.haStatus != nil {
		status := *c.haStatus
		clone.haStatus = &status
	}
	return &clone
}

// ActiveHeadNodeURL returns the active head node URL.
func (c *ClusterAddressInfo) ActiveHeadNodeURL() *url.URL {
	return cloneURL(c.activeHeadNodeURL)
}

// SystemProperties returns a copy of the cluster's system properties, empty
// for a bare cluster.
func (c *ClusterAddressInfo) SystemProperties() map[string]string {
	return maps.Clone(c.systemProperties)
}

// WorkerRankURLs returns the worker rank URLs, where entry i is rank i+1.
//
// A rank removed from the cluster keeps its slot, as nil, so that these
// indices stay aligned with the rank numbering of the shard routing table.
// Callers walking this list must skip the nil slots; to visit only the ranks
// still present, use LiveWorkerRankURLs.
func (c *ClusterAddressInfo) WorkerRankURLs() []*url.URL {
	return c.snapshot.getWorkerRankURLs()
}

// LiveWorkerRankURLs returns the URLs of the worker ranks still present,
// skipping the slots of removed ranks. Use it for health checks and anything
// else that visits ranks without caring which rank each one is; never for
// routing, as its indices are not rank numbers.
func (c *ClusterAddressInfo) LiveWorkerRankURLs() []*url.URL {
	live := []*url.URL{}
	for _, u := range c.snapshot.workerRankURLs {
		if u != nil {
			live = append(live, cloneURL(u))
		}
	}
	return live
}

// HostNames returns the host names and IP addresses of the cluster, sorted.
func (c *ClusterAddressInfo) HostNames() []string {
	return sortedKeys(c.hostNames)
}

// HostManagerURL returns the host manager URL.
func (c *ClusterAddressInfo) HostManagerURL() *url.URL {
	return cloneURL(c.hostManagerURL)
}

// IsPrimaryCluster reports whether this is the primary cluster.
func (c *ClusterAddressInfo) IsPrimaryCluster() bool {
	return c.isPrimaryCluster
}

// IsMultiHeadAvailable reports whether multi-head operations are available
// on this cluster from this client.
//
// Distinct from the DisableAutoDiscovery option, which records what the user
// asked for and applies to the whole HA ring, this records what was observed
// for one cluster: a cluster whose worker addresses this client cannot reach
// is still usable through its head node.
func (c *ClusterAddressInfo) IsMultiHeadAvailable() bool {
	return c.snapshot.multiHeadAvailable
}

// HAStatus returns the HA drained status the cluster last reported
// ("drained", "draining" or "not_drained"); ok is false if it reported none.
func (c *ClusterAddressInfo) HAStatus() (status string, ok bool) {
	if c.haStatus == nil {
		return "", false
	}
	return *c.haStatus, true
}

// SetActiveHeadNodeURL sets the active head node URL.
func (c *ClusterAddressInfo) SetActiveHeadNodeURL(value *url.URL) *ClusterAddressInfo {
	c.activeHeadNodeURL = value
	return c
}

// SetSystemProperties sets the system properties.
func (c *ClusterAddressInfo) SetSystemProperties(value map[string]string) *ClusterAddressInfo {
	c.systemProperties = value
	return c
}

// SetWorkerRankURLs sets the worker rank URLs, nil marking the slot of a
// removed rank, keeping the multi-head verdict.
func (c *ClusterAddressInfo) SetWorkerRankURLs(value []*url.URL) *ClusterAddressInfo {
	c.snapshot = newMultiHeadState(value, c.snapshot.multiHeadAvailable)
	return c
}

// SetHostNames sets the host names.
func (c *ClusterAddressInfo) SetHostNames(value map[string]struct{}) *ClusterAddressInfo {
	c.hostNames = maps.Clone(value)
	if c.hostNames == nil {
		c.hostNames = map[string]struct{}{}
	}
	return c
}

// SetHostManagerURL sets the host manager URL.
func (c *ClusterAddressInfo) SetHostManagerURL(value *url.URL) *ClusterAddressInfo {
	c.hostManagerURL = value
	return c
}

// SetIsPrimaryCluster sets whether this cluster is the primary one.
func (c *ClusterAddressInfo) SetIsPrimaryCluster(value bool) *ClusterAddressInfo {
	c.isPrimaryCluster = value
	return c
}

// SetMultiHeadAvailable records whether multi-head operations are available
// on this cluster; see IsMultiHeadAvailable.
func (c *ClusterAddressInfo) SetMultiHeadAvailable(value bool) *ClusterAddressInfo {
	c.snapshot = newMultiHeadState(c.snapshot.workerRankURLs, value)
	return c
}

// SetHAStatus sets the HA drained status.
func (c *ClusterAddressInfo) SetHAStatus(value string) *ClusterAddressInfo {
	c.haStatus = &value
	return c
}

// ClearHAStatus records that the cluster reported no HA drained status.
func (c *ClusterAddressInfo) ClearHAStatus() *ClusterAddressInfo {
	c.haStatus = nil
	return c
}

// setHAStatus sets the HA drained status, or none for nil.
func (c *ClusterAddressInfo) setHAStatus(value *string) {
	if value == nil {
		c.haStatus = nil
		return
	}
	status := *value
	c.haStatus = &status
}

// DoesClusterContainNode reports whether the given host name or IP address
// is one of this cluster's.
func (c *ClusterAddressInfo) DoesClusterContainNode(hostName string) bool {
	_, ok := c.hostNames[hostName]
	return ok
}

// Equal reports whether two clusters have the same head node URL, worker
// rank URLs (removed ranks included), host names and primary flag.
func (c *ClusterAddressInfo) Equal(other *ClusterAddressInfo) bool {
	if c == nil || other == nil {
		return c == other
	}
	if !sameURL(c.activeHeadNodeURL, other.activeHeadNodeURL) || c.isPrimaryCluster != other.isPrimaryCluster {
		return false
	}
	if !sameURLList(c.snapshot.workerRankURLs, other.snapshot.workerRankURLs) {
		return false
	}
	return maps.Equal(c.hostNames, other.hostNames)
}

// sameURLList reports whether two lists name the same URLs in the same
// slots, nil slots included.
func sameURLList(a, b []*url.URL) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !sameURL(a[i], b[i]) {
			return false
		}
	}
	return true
}

// updateHostnamesBasedOnRankURLs adds the host names of the head and live
// worker rank URLs to the host names. Removed ranks have no URL and so no
// host name to contribute.
func (c *ClusterAddressInfo) updateHostnamesBasedOnRankURLs() {
	if c.activeHeadNodeURL != nil {
		if host := c.activeHeadNodeURL.Hostname(); host != "" {
			c.hostNames[host] = struct{}{}
		}
	}
	for _, u := range c.snapshot.workerRankURLs {
		if u != nil && u.Hostname() != "" {
			c.hostNames[u.Hostname()] = struct{}{}
		}
	}
}

// String returns the addresses for display, with each removed rank shown as
// "<removed>".
func (c *ClusterAddressInfo) String() string {
	workers := make([]string, len(c.snapshot.workerRankURLs))
	for i, u := range c.snapshot.workerRankURLs {
		if u == nil {
			workers[i] = "<removed>"
		} else {
			workers[i] = u.String()
		}
	}
	hosts := sortedKeys(c.hostNames)
	sort.Strings(hosts)
	return fmt.Sprintf("{ activeHeadNodeUrl: %s, workerRankUrls: [%s], hostNames: [%s], hostManagerUrl: %s, isPrimaryCluster: %t }",
		urlText(c.activeHeadNodeURL), strings.Join(workers, ", "), strings.Join(hosts, ", "),
		urlText(c.hostManagerURL), c.isPrimaryCluster)
}

// urlText returns u's text, or "" for nil.
func urlText(u *url.URL) string {
	if u == nil {
		return ""
	}
	return u.String()
}
