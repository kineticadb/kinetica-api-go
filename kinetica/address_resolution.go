package kinetica

// Address resolution turns a cluster's system properties into the addresses
// a client will use.
//
// Everything here is a function of its arguments: a properties map, a
// hostname pattern, a list of candidates. Nothing contacts a server and
// nothing reads connection state; the probe phase lives on Kinetica, where
// the connection is. The one outside fact consulted is whether an address
// names this machine, which resolves host names and reads the local
// interfaces (isLocalAddress).
//
// Two conventions apply throughout:
//
//   - Lists are split with splitDroppingTrailingEmpty, which drops trailing
//     empty fields and returns the whole string when the separator does not
//     occur, so that, for one, a removed last rank compacts away.
//   - Addresses are parsed with net/url, which keeps a host's case and an
//     empty path as given: "http://h:9191" and "http://h:9191/" are different
//     addresses.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"regexp/syntax"
	"sort"
	"strconv"
	"strings"
)

// The system properties address resolution reads.
const (
	systemPropertiesResponseRingName      = "conf.ring_name"
	systemPropertiesResponseClusterName   = "conf.cluster_name"
	systemPropertiesResponseEnableHTTPD   = "conf.enable_httpd_proxy"
	systemPropertiesResponseEnableMH      = "conf.enable_worker_http_servers"
	systemPropertiesResponseNumHosts      = "conf.number_of_hosts"
	systemPropertiesResponseHeadNodeURLs  = "conf.ha_ring_head_nodes_full"
	systemPropertiesResponseServerURLs    = "conf.worker_http_server_urls"
	systemPropertiesResponseServerURLsPvt = "conf.worker_http_server_urls_private"
	systemPropertiesResponseServerIPs     = "conf.worker_http_server_ips"
	systemPropertiesResponseServerPorts   = "conf.worker_http_server_ports"
	systemPropertiesResponseUseHTTPS      = "conf.use_https"
	systemPropertiesResponseEnableHA      = "conf.enable_ha"
	// systemPropertiesResponseHMPublicURL is the address an operator has
	// published for a host's host manager, by host number. It is all-or-none
	// across hosts and unique per host, so where it is set at all it is a
	// complete table.
	systemPropertiesResponseHMPublicURL = "conf.host%d_host_manager_public_url"
	// systemPropertiesResponseHMPort is the port the host manager listens on.
	systemPropertiesResponseHMPort = "conf.hm_http_port"
	systemPropertiesResponseTrue   = "TRUE"
)

// trimControlAndSpace removes leading and trailing characters up to and
// including the space.
func trimControlAndSpace(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return r <= ' ' })
}

// rankCandidates holds each rank's candidate addresses, indexed by rank slot
// (entry 0 is the head rank). A nil entry is a rank removed from the cluster,
// whose slot is kept so that the indices stay rank numbers; a live rank whose
// advertised addresses were all unusable has an empty list.
type rankCandidates []*[]*url.URL

// splitDroppingTrailingEmpty splits text on separator: trailing empty fields
// are dropped, and text with no separator in it is returned whole, even when
// empty.
func splitDroppingTrailingEmpty(text, separator string) []string {
	if !strings.Contains(text, separator) {
		return []string{text}
	}
	fields := strings.Split(text, separator)
	for len(fields) > 0 && fields[len(fields)-1] == "" {
		fields = fields[:len(fields)-1]
	}
	return fields
}

// urlList formats URLs for messages as a bracketed, comma-separated list:
// "[http://a:9191, http://b:9191]".
func urlList(urls []*url.URL) string {
	shown := make([]string, len(urls))
	for i, u := range urls {
		shown[i] = u.String()
	}
	return "[" + strings.Join(shown, ", ") + "]"
}

// sameURL reports whether two URLs are the same address.
func sameURL(a, b *url.URL) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.String() == b.String()
}

// urlsEqual reports whether two URLs are equal, resolving host names, which
// sameURL does not: the same protocol in any case, the same path and query,
// the same fragment, the same port (an absent one being the protocol's
// default), and hosts that resolve to the same address, or that are the same
// name in any case where either does not resolve. So http://localhost:9191
// equals http://127.0.0.1:9191.
func urlsEqual(ctx context.Context, a, b *url.URL) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Fragment != b.Fragment || !strings.EqualFold(a.Scheme, b.Scheme) || urlFile(a) != urlFile(b) ||
		urlPort(a) != urlPort(b) {
		return false
	}
	addressA, addressB := resolveHostAddress(ctx, a.Hostname()), resolveHostAddress(ctx, b.Hostname())
	if addressA != nil && addressB != nil {
		return addressA.Equal(addressB)
	}
	return strings.EqualFold(a.Hostname(), b.Hostname())
}

// urlFile returns a URL's path and query.
func urlFile(u *url.URL) string {
	if u.ForceQuery || u.RawQuery != "" {
		return u.EscapedPath() + "?" + u.RawQuery
	}
	return u.EscapedPath()
}

// urlPort returns a URL's port, or where it names none, its protocol's
// default port: 80 for http, 443 for https and -1 for any other.
func urlPort(u *url.URL) int {
	if port, err := strconv.Atoi(u.Port()); err == nil {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return 80
	case "https":
		return 443
	}
	return -1
}

// resolveHostAddress returns the address a host name resolves to: the first
// IPv4 address it resolves to, or the first address where it resolves to no
// IPv4 one; nil if it is empty or does not resolve.
func resolveHostAddress(ctx context.Context, host string) net.IP {
	if host == "" {
		return nil
	}
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(addresses) == 0 {
		return nil
	}
	for _, address := range addresses {
		if address.IP.To4() != nil {
			return address.IP
		}
	}
	return addresses[0].IP
}

// cloneURL returns a copy of u, or nil.
func cloneURL(u *url.URL) *url.URL {
	if u == nil {
		return nil
	}
	c := *u
	if u.User != nil {
		user := *u.User
		c.User = &user
	}
	return &c
}

// trimmedURL returns the address of u that an endpoint path is appended to
// for a request: u's scheme, host, port and path alone, without a trailing
// "/". A query, a fragment and user info are dropped.
func trimmedURL(u *url.URL) string {
	base := url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawPath: u.RawPath}
	return strings.TrimSuffix(base.String(), "/")
}

// The errors for a URL that is not absolute and for one with no host.
var (
	errRelativeURL = errors.New("relative URL without a base")
	errEmptyHost   = errors.New("empty host")
)

// parseAbsoluteURL parses text as an absolute URL: it must have a scheme, and
// an http or https one a host. The characters up to and including the space
// at either end are skipped first.
func parseAbsoluteURL(text string) (*url.URL, error) {
	u, err := url.Parse(trimControlAndSpace(text))
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			return nil, urlErr.Err
		}
		return nil, err
	}
	if u.Scheme == "" {
		return nil, errRelativeURL
	}
	if (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() == "" {
		return nil, errEmptyHost
	}
	return u, nil
}

// urlProtocols are the protocols checkURLProtocol accepts.
var urlProtocols = map[string]bool{"http": true, "https": true, "ftp": true, "file": true, "jar": true,
	"mailto": true, "jrt": true}

// parseURLText parses text as a URL, for an address the server publishes:
// one with a protocol in urlProtocols. The characters up to and including the
// space at either end are skipped, and a URL with no protocol, or with one
// not in urlProtocols, is refused with checkURLProtocol's error.
func parseURLText(text string) (*url.URL, error) {
	if err := checkURLProtocol(text); err != nil {
		return nil, err
	}
	u, err := url.Parse(trimControlAndSpace(text))
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			return nil, urlErr.Err
		}
		return nil, err
	}
	return u, nil
}

// checkURLProtocol finds the protocol of text, refusing text without one,
// "no protocol: <text>", or with one not in urlProtocols, "unknown protocol:
// <protocol>". The protocol is what comes before the first ":" that precedes
// any "/", in any case, if it is a letter followed by letters, digits, "+",
// "-" or ".".
func checkURLProtocol(text string) error {
	spec := trimControlAndSpace(text)
	if len(spec) >= 4 && strings.EqualFold(spec[:4], "url:") {
		spec = spec[4:]
	}
	protocol := ""
	if !strings.HasPrefix(spec, "#") {
		if end := strings.IndexAny(spec, ":/"); end > 0 && spec[end] == ':' && isURLProtocolName(spec[:end]) {
			protocol = strings.ToLower(spec[:end])
		}
	}
	switch {
	case protocol == "":
		return errors.New("no protocol: " + text)
	case !urlProtocols[protocol]:
		return errors.New("unknown protocol: " + protocol)
	}
	return nil
}

// isURLProtocolName reports whether s can name a protocol: whether it is a
// letter followed by letters, digits, "+", "-" or ".".
func isURLProtocolName(s string) bool {
	for i, c := range s {
		letter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		if !letter && (i == 0 || !(c >= '0' && c <= '9' || c == '.' || c == '+' || c == '-')) {
			return false
		}
	}
	return s != ""
}

// parseGivenURL parses a URL the caller gave: the characters up to and
// including the space at either end are skipped, and one with no protocol,
// or with one not in urlProtocols, is refused with checkURLProtocol's error.
// What passes is then parsed as an absolute URL (see parseAbsoluteURL).
func parseGivenURL(text string) (*url.URL, error) {
	if err := checkURLProtocol(text); err != nil {
		return nil, err
	}
	return parseAbsoluteURL(text)
}

// hostnameRegex is the user-given hostname regex, kept with the pattern as
// given.
//
// Matching is a prefix match: the pattern is anchored at the start of the
// candidate and unanchored at the end, so `172\.17\.` selects every address
// in that range without a trailing `.*`. A pattern is therefore not
// implicitly exact: `10\.0\.0\.1` also selects 10.0.0.10. A pattern meant to
// name one address must end in `$`.
//
// The pattern is in the regexp package's syntax, RE2. One that uses
// look-around, a back-reference, a possessive quantifier or an atomic group,
// which that syntax leaves out, is refused as a KindConfig error naming the
// pattern and the construct; any other pattern that does not compile is a
// KindAPI error.
type hostnameRegex struct {
	pattern string
	regex   *regexp.Regexp
}

// compileHostnameRegex compiles pattern, or returns nil for an empty one,
// which every resolver treats as no pattern at all.
func compileHostnameRegex(pattern string) (*hostnameRegex, error) {
	if pattern == "" {
		return nil, nil
	}
	if _, err := regexp.Compile(pattern); err != nil {
		if construct := unsupportedRegexSyntax(err); construct != "" {
			return nil, NewError(KindConfig, fmt.Sprintf(
				"The hostname regex '%s' uses %s, which is not supported: the pattern must be in RE2 syntax, "+
					"which has no look-around, back-references, possessive quantifiers or atomic groups", pattern, construct))
		}
		return nil, NewError(KindAPI, fmt.Sprintf(
			"Error in parsing the pattern for hostname regex; given: '%s'; got error: %v", pattern, err))
	}
	// The pattern is wrapped in a non-capturing group so that a top-level
	// alternation binds as written: ^(?:a|b), not ^a|b.
	re, err := regexp.Compile("^(?:" + pattern + ")")
	if err != nil {
		return nil, NewError(KindAPI, fmt.Sprintf(
			"Error in parsing the pattern for hostname regex; given: '%s'; got error: %v", pattern, err))
	}
	return &hostnameRegex{pattern: pattern, regex: re}, nil
}

// unsupportedRegexSyntax names the construct a pattern failed to compile
// over, where it is one the regexp package leaves out by design rather than
// a mistake in the pattern: look-around, a back-reference, a possessive
// quantifier or an atomic group. It returns "" for any other failure.
func unsupportedRegexSyntax(err error) string {
	var syntaxErr *syntax.Error
	if !errors.As(err, &syntaxErr) {
		return ""
	}
	expr := syntaxErr.Expr
	hasPrefix := func(prefixes ...string) bool {
		for _, prefix := range prefixes {
			if strings.HasPrefix(expr, prefix) {
				return true
			}
		}
		return false
	}
	switch {
	case hasPrefix("(?=", "(?!", "(?<=", "(?<!"):
		return "look-around"
	case hasPrefix("(?>"):
		return "an atomic group"
	case syntaxErr.Code == syntax.ErrInvalidEscape && len(expr) == 2 && expr[0] == '\\' &&
		(expr[1] == 'k' || expr[1] >= '1' && expr[1] <= '9'):
		return "a back-reference"
	case syntaxErr.Code == syntax.ErrInvalidRepeatOp && len(expr) >= 2 && expr[len(expr)-1] == '+' &&
		strings.IndexByte("+*?}", expr[len(expr)-2]) >= 0:
		return "a possessive quantifier"
	}
	return ""
}

// String returns the pattern as the user gave it.
func (r *hostnameRegex) String() string {
	return r.pattern
}

// matches reports whether the pattern matches a prefix of candidate.
func (r *hostnameRegex) matches(candidate string) bool {
	return r.regex.MatchString(candidate)
}

// patternOrNull returns the regex's pattern, or "null" with none, as
// messages print it.
func patternOrNull(r *hostnameRegex) string {
	if r == nil {
		return "null"
	}
	return r.pattern
}

// hasHTTPDPath reports whether a head node URL has a path that httpd's host
// manager path can be put beside (see hostManagerPathFor). A lone "/", as in
// http://h:9191/, is no path, so that a trailing slash does not put the host
// manager on the database port.
func hasHTTPDPath(headNodeURL *url.URL) bool {
	return headNodeURL.Path != "" && headNodeURL.Path != "/"
}

// hostManagerPathFor returns the host manager path for a head node URL
// reached through httpd: the head node's own path with its last segment
// replaced by gpudb-host-manager.
func hostManagerPathFor(headNodeURL *url.URL) string {
	path := headNodeURL.Path
	lastSlash := strings.LastIndex(path, "/")
	if lastSlash < 0 {
		return "/gpudb-host-manager"
	}
	return path[:lastSlash+1] + "gpudb-host-manager"
}

func isTrue(systemProperties map[string]string, key string) bool {
	value, ok := systemProperties[key]
	return ok && strings.EqualFold(value, systemPropertiesResponseTrue)
}

// getIsHTTPDEnabled reports whether the cluster reports an httpd proxy.
func getIsHTTPDEnabled(systemProperties map[string]string) bool {
	return isTrue(systemProperties, systemPropertiesResponseEnableHTTPD)
}

// getIsMultiHeadEnabled reports whether the cluster has multi-head I/O
// enabled.
func getIsMultiHeadEnabled(systemProperties map[string]string) bool {
	return isTrue(systemProperties, systemPropertiesResponseEnableMH)
}

// getIntProperty returns an integer property, read as an int32 after
// trimming it, or fallback where it is absent or not an int32.
func getIntProperty(systemProperties map[string]string, key string, fallback int) int {
	value, ok := systemProperties[key]
	if !ok {
		return fallback
	}
	parsed, err := strconv.ParseInt(trimControlAndSpace(value), 10, 32)
	if err != nil {
		return fallback
	}
	return int(parsed)
}

// publishedHostManagerURL returns the host manager address the deployment
// publishes for the host that headNodeURL names, or nil where none is
// published.
//
// It is matched by host rather than by index, because what is held here is
// an address while the property is indexed by host number. nil properties or
// a nil headNodeURL yield nil, and so does a property that is unset,
// unparsable, or set for other hosts only.
func publishedHostManagerURL(systemProperties map[string]string, headNodeURL *url.URL) *url.URL {
	if systemProperties == nil || headNodeURL == nil {
		return nil
	}
	hostCount := getIntProperty(systemProperties, systemPropertiesResponseNumHosts, 0)
	for host := 0; host < hostCount; host++ {
		value, ok := systemProperties[fmt.Sprintf(systemPropertiesResponseHMPublicURL, host)]
		if !ok || trimControlAndSpace(value) == "" {
			continue
		}
		candidate, err := parseURLText(trimControlAndSpace(value))
		if err != nil {
			packageLogger().Sugar().Debugf("Ignoring malformed published host manager URL <%s>: %v", value, err)
			continue
		}
		if candidate.Hostname() == headNodeURL.Hostname() {
			return candidate
		}
	}
	return nil
}

// publishedHostManagerPort returns the host manager port the deployment
// reports, or fallback where the property is absent or not a number.
// fallback is normally the caller's configured port, which is why it is not
// defaulted here.
func publishedHostManagerPort(systemProperties map[string]string, fallback int) int {
	if systemProperties == nil {
		return fallback
	}
	return getIntProperty(systemProperties, systemPropertiesResponseHMPort, fallback)
}

// clusterIdentitySignature returns a value that differs between two clusters
// whose configurations differ. It is made of the ring name, the cluster
// name, and the public and private rank URLs, each that is present as
// "key=value\n"; it is empty where none is, and for nil properties.
//
// It is one-sided, and that is the whole of what it claims. Two signatures
// differing proves the addresses belong to different clusters. Two matching
// proves nothing: no property is guaranteed to differ, the ones that do are
// addresses, and two deployments built from one configuration are identical
// in every value a client can see. Use it to reject, never to confirm.
func clusterIdentitySignature(systemProperties map[string]string) string {
	if systemProperties == nil {
		return ""
	}
	var signature strings.Builder
	for _, key := range []string{systemPropertiesResponseRingName, systemPropertiesResponseClusterName,
		systemPropertiesResponseServerURLs, systemPropertiesResponseServerURLsPvt} {
		if value, ok := systemProperties[key]; ok && trimControlAndSpace(value) != "" {
			signature.WriteString(key + "=" + trimControlAndSpace(value) + "\n")
		}
	}
	return signature.String()
}

// isLocalAddress reports whether host, a host name or literal address, names
// this machine: whether any address it resolves to is loopback or sits on a
// local interface. It is false if host cannot be resolved.
//
// It decides whether an address a server advertises could refer to that
// server from here. The question is not whether the caller wrote a loopback
// URL (addressing one's own machine by a routable address is an ordinary
// choice) but whether the server is on this machine at all. It resolves
// first, so a host alias classifies the same as the literal it names, and
// considers every resolved address, as only one need be local.
func isLocalAddress(ctx context.Context, host string) bool {
	if host == "" {
		return false
	}
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		packageLogger().Sugar().Debugf("Could not classify <%s> as local: %v", host, err)
		return false
	}
	var interfaceAddresses []net.Addr
	interfacesRead := false
	for _, address := range addresses {
		if address.IP.IsLoopback() {
			return true
		}
		if !interfacesRead {
			if interfaceAddresses, err = net.InterfaceAddrs(); err != nil {
				packageLogger().Sugar().Debugf("Could not classify <%s> as local: %v", host, err)
				return false
			}
			interfacesRead = true
		}
		for _, local := range interfaceAddresses {
			if network, ok := local.(*net.IPNet); ok && network.IP.Equal(address.IP) {
				return true
			}
		}
	}
	return false
}

// isCredibleAddress reports whether an advertised address is one this
// connection may use.
//
// It rejects exactly one case: the server was reached on another machine, and
// u names the machine this client is running on, by loopback or by any
// address on a local interface. Such an address cannot be the server. A probe
// sent there reaches whatever is listening locally, and that answers
// indistinguishably from the cluster that was asked for, which is how a
// client ends up talking to the wrong one with every check passing.
//
// Everything else is accepted, including addresses that turn out to be
// unreachable: being wrong about an address is the probe's business. A nil u
// is accepted, being a rank slot held open for a removed rank rather than an
// address to judge, and so is everything where serverIsLocal, as the client
// and the server are then the same machine. localityCache holds the
// resolutions already made, by host name, so that a host repeated across
// ranks costs one lookup.
func isCredibleAddress(ctx context.Context, u *url.URL, serverIsLocal bool, localityCache map[string]bool) bool {
	if serverIsLocal || u == nil {
		return true
	}
	host := u.Hostname()
	local, ok := localityCache[host]
	if !ok {
		local = isLocalAddress(ctx, host)
		localityCache[host] = local
	}
	return !local
}

// rankURLsIfAllCredible returns the rank addresses, or an empty list where
// any of them could not name this server. nil and empty lists are returned
// as they are, and so is every list where serverIsLocal.
//
// All or nothing, deliberately. The list is index-aligned, entry i being rank
// i and nil a rank removed from the cluster. Dropping an entry would shift
// every rank above it, which silently misroutes sharded records; and nil
// cannot stand in for "not credible", because it already means something
// else. So one incredible address withdraws the whole list, and multi-head
// with it, rather than routing shard keys at an address that may be a
// different cluster.
func rankURLsIfAllCredible(ctx context.Context, urls []*url.URL, serverIsLocal bool) []*url.URL {
	if serverIsLocal || len(urls) == 0 {
		return urls
	}
	localityCache := map[string]bool{}
	for _, u := range urls {
		if !isCredibleAddress(ctx, u, serverIsLocal, localityCache) {
			// Warned, not logged at debug: this costs the caller multi-head,
			// and the symptom otherwise is a silent throughput cliff that
			// looks exactly like a cluster with no worker servers configured.
			packageLogger().Sugar().Warnf("Multi-head operations disabled for this cluster: it advertises <%s> for a "+
				"rank, which names this machine and so cannot name a server reached elsewhere.  Requests will go "+
				"through the head node.  The advertised addresses are rank-indexed, so the rest cannot be used "+
				"without this one.", u)
			return []*url.URL{}
		}
	}
	return urls
}

// retainCredibleURLs returns the candidates that could name this server, from
// one rank's alternatives, in their original order. A nil list is returned
// as it is, and so is every list where serverIsLocal. what names the
// addresses, for the log line naming any that are dropped.
//
// Unlike rankURLsIfAllCredible this may filter: these are alternative
// addresses for one rank rather than one address per rank, so removing some
// reorders nothing and loses nothing but a probe that could only have reached
// the wrong machine.
func retainCredibleURLs(ctx context.Context, urls []*url.URL, serverIsLocal bool, what string) []*url.URL {
	if serverIsLocal || urls == nil {
		return urls
	}
	localityCache := map[string]bool{}
	retained := []*url.URL{}
	for _, u := range urls {
		if isCredibleAddress(ctx, u, serverIsLocal, localityCache) {
			retained = append(retained, u)
		} else {
			packageLogger().Sugar().Debugf("Skipping %s <%s>: it names this machine, not a server reached elsewhere",
				what, u)
		}
	}
	return retained
}

// hasUsableHost reports whether a parsed address names a host that can be
// connected to.
func hasUsableHost(u *url.URL) bool {
	return u != nil && u.Hostname() != ""
}

// hasUsableHostText reports whether a host, as bare text, names something
// that can be connected to, rejecting an empty entry and one that carries a
// port but no host.
func hasUsableHostText(host string) bool {
	return host != "" && !strings.HasPrefix(host, ":")
}

// hostOf returns the host component of an advertised address, whatever form
// it arrives in, so that every resolver matches the hostname regex against
// the same thing. A scheme is supplied when the text has none. The second
// result is false if the text cannot be parsed as an address.
func hostOf(address string) (string, bool) {
	withScheme := address
	if !strings.Contains(address, "://") {
		withScheme = "http://" + address
	}
	u, err := url.Parse(withScheme)
	if err != nil {
		return "", false
	}
	return u.Hostname(), true
}

// rankLabel names a rank for a user-facing message; rank 0 is the head.
func rankLabel(rankIndex int) string {
	if rankIndex == 0 {
		return "the head rank"
	}
	return fmt.Sprintf("worker rank %d", rankIndex)
}

// urlsAcceptedByHostnameRegex returns the caller-given URLs whose host the
// hostname regex accepts, in the order given; with no pattern, all of them.
// It is asked when the regex matches nothing the server advertises, to decide
// whether the connection can continue head-node-only rather than fail.
func urlsAcceptedByHostnameRegex(urls []*url.URL, re *hostnameRegex) []*url.URL {
	if re == nil {
		return append([]*url.URL(nil), urls...)
	}
	var accepted []*url.URL
	for _, u := range urls {
		if hasUsableHost(u) && re.matches(u.Hostname()) {
			accepted = append(accepted, u)
		}
	}
	return accepted
}

// extractRankURLs returns the head and worker rank URLs: one per rank slot,
// entry 0 the head rank, nil for a removed rank. It is empty if multi-head is
// off or the server advertises no rank addresses.
func extractRankURLs(systemProperties map[string]string, re *hostnameRegex) ([]*url.URL, error) {
	return selectRankURLs(extractRankCandidateURLs(systemProperties), re)
}

// parseUsableAlternateURLs splits one comma-separated alternate list into the
// usable addresses, in advertised order; an unusable one is skipped, not
// fatal.
func parseUsableAlternateURLs(alternateList, what string) []*url.URL {
	usable := []*url.URL{}
	for _, text := range splitDroppingTrailingEmpty(alternateList, ",") {
		u, err := parseAbsoluteURL(text)
		if err != nil {
			if errors.Is(err, errEmptyHost) {
				packageLogger().Sugar().Debugf("Skipping %s naming no host <%s>", what, text)
			} else {
				packageLogger().Sugar().Debugf("Skipping unusable %s <%s>: %v", what, text, err)
			}
			continue
		}
		if !hasUsableHost(u) {
			packageLogger().Sugar().Debugf("Skipping %s naming no host <%s>", what, text)
			continue
		}
		usable = append(usable, u)
	}
	return usable
}

// filterURLsByHostnameRegex keeps the candidates whose host the regex
// selects, in the order given; with no pattern, all of them. A filter, not a
// selector: every match is kept.
func filterURLsByHostnameRegex(candidates []*url.URL, re *hostnameRegex, what string) []*url.URL {
	if re == nil {
		return append([]*url.URL{}, candidates...)
	}
	retained := []*url.URL{}
	for _, u := range candidates {
		if re.matches(u.Hostname()) {
			packageLogger().Sugar().Debugf("Keeping matching %s: %s", what, u)
			retained = append(retained, u)
		} else {
			packageLogger().Sugar().Debugf("Skipping non-matching %s: %s", what, u)
		}
	}
	return retained
}

// extractRankSlotFields splits a ;-separated per-rank property into its slot
// fields; empty if the property is absent or empty. A removed rank is an
// empty field.
func extractRankSlotFields(systemProperties map[string]string, key string) []string {
	value, ok := systemProperties[key]
	if !ok || value == "" {
		return nil
	}
	return splitDroppingTrailingEmpty(value, ";")
}

// getRankSlotField returns the field for a rank slot, or "" where the
// property does not reach it.
func getRankSlotField(fields []string, slot int) string {
	if slot < len(fields) {
		return fields[slot]
	}
	return ""
}

// buildEnumeratedCandidateURLs builds one rank's direct-form candidates from
// its host's interface addresses, which arrive bare: the scheme is the rank's
// own (conf.use_https), not the one dressing the advertised URLs, and the
// port is the rank's. An IPv6 literal is skipped rather than emitted
// unbracketed.
func buildEnumeratedCandidateURLs(ipsField, portField string, useHTTPS bool) []*url.URL {
	built := []*url.URL{}
	if ipsField == "" || portField == "" {
		return built
	}
	scheme := "http"
	if useHTTPS {
		scheme = "https"
	}
	for _, address := range splitDroppingTrailingEmpty(ipsField, ",") {
		if address == "" {
			continue
		}
		if strings.Contains(address, ":") {
			packageLogger().Sugar().Debugf("Skipping enumerated address needing IPv6 bracketing <%s>", address)
			continue
		}
		text := fmt.Sprintf("%s://%s:%s", scheme, address, portField)
		u, err := parseAbsoluteURL(text)
		if err != nil {
			packageLogger().Sugar().Debugf("Skipping unbuildable enumerated address <%s>: %v", text, err)
			continue
		}
		if hasUsableHost(u) {
			built = append(built, u)
		}
	}
	return built
}

// orderRankCandidateURLs concatenates one rank's candidates in intent order,
// dropping duplicates.
//
// Configured addresses precede discovered ones, and intent is a property of
// the entry rather than of the property it arrived in: an advertised address
// whose host is also enumerated was discovered, any other was configured. So
// the order is configured advertised, private, discovered advertised, then
// enumerated.
func orderRankCandidateURLs(advertised, privateURLs, enumerated []*url.URL) []*url.URL {
	enumeratedHosts := map[string]struct{}{}
	for _, u := range enumerated {
		enumeratedHosts[u.Hostname()] = struct{}{}
	}
	var discoveredAdvertised, configuredAdvertised []*url.URL
	for _, u := range advertised {
		if _, ok := enumeratedHosts[u.Hostname()]; ok {
			discoveredAdvertised = append(discoveredAdvertised, u)
		} else {
			configuredAdvertised = append(configuredAdvertised, u)
		}
	}

	ordered := []*url.URL{}
	seen := map[string]struct{}{}
	for _, tier := range [][]*url.URL{configuredAdvertised, privateURLs, discoveredAdvertised, enumerated} {
		for _, u := range tier {
			if _, ok := seen[u.String()]; !ok {
				seen[u.String()] = struct{}{}
				ordered = append(ordered, u)
			}
		}
	}
	return ordered
}

// getNonIdentifyingHosts returns the host names or IPs advertised under more
// than one host, which identify none of them (a container bridge gateway is
// the same string on every machine of a fleet). rankHost maps a rank slot to
// its host, or -1.
func getNonIdentifyingHosts(candidates rankCandidates, rankHost []int) map[string]struct{} {
	firstHostByAddress := map[string]int{}
	nonIdentifying := map[string]struct{}{}
	for rank, slot := range candidates {
		if slot == nil {
			continue // slot kept for a removed rank
		}
		if rank >= len(rankHost) || rankHost[rank] < 0 {
			continue // ungrouped: it says nothing about any host
		}
		host := rankHost[rank]
		for _, candidate := range *slot {
			address := candidate.Hostname()
			seen, ok := firstHostByAddress[address]
			if !ok {
				firstHostByAddress[address] = host
				seen = host
			}
			if seen != host {
				nonIdentifying[address] = struct{}{}
			}
		}
	}
	if len(nonIdentifying) > 0 {
		packageLogger().Sugar().Debugf(
			"Addresses advertised under more than one host, and so usable only for the rank that named them: %v",
			sortedKeys(nonIdentifying))
	}
	return nonIdentifying
}

// orderURLsByUniqueHostsFirst orders a rank's candidates with those naming a
// single host first, the ambiguous ones after them in their established
// order. Ambiguous candidates are deprioritized, never dropped.
func orderURLsByUniqueHostsFirst(candidates []*url.URL, nonIdentifying map[string]struct{}) []*url.URL {
	if len(nonIdentifying) == 0 {
		return candidates
	}
	identifying := []*url.URL{}
	var ambiguous []*url.URL
	for _, u := range candidates {
		if _, ok := nonIdentifying[u.Hostname()]; ok {
			ambiguous = append(ambiguous, u)
		} else {
			identifying = append(identifying, u)
		}
	}
	if len(ambiguous) > 0 {
		packageLogger().Sugar().Debugf("Head rank addresses naming more than one host, tried last: %s", urlList(ambiguous))
	}
	return append(identifying, ambiguous...)
}

// orderURLsByPreferredHostFirst orders a rank's candidates with those on the
// host's preferred address first, the rest after them in their established
// order. Matched on the host alone: the preferred address was proven by a
// different rank, with its own port and path. An empty preferredHost leaves
// the order as it is.
func orderURLsByPreferredHostFirst(candidates []*url.URL, preferredHost string) []*url.URL {
	if preferredHost == "" {
		return append([]*url.URL{}, candidates...)
	}
	preferred := []*url.URL{}
	var rest []*url.URL
	for _, u := range candidates {
		if u.Hostname() == preferredHost {
			preferred = append(preferred, u)
		} else {
			rest = append(rest, u)
		}
	}
	return append(preferred, rest...)
}

// extractRankHostMapping maps each rank slot to the host it runs on, by the
// join conf.rank<r>_ip_address == conf.host<h>_address on the raw configured
// values; -1 where the rank is removed or its host cannot be identified.
func extractRankHostMapping(systemProperties map[string]string, rankSlots int) []int {
	rankHost := make([]int, rankSlots)
	for i := range rankHost {
		rankHost[i] = -1
	}

	countText, ok := systemProperties[systemPropertiesResponseNumHosts]
	hostCount, err := strconv.ParseInt(countText, 10, 32)
	if !ok || err != nil {
		packageLogger().Debug("No usable host count; ranks will not be grouped by host")
		return rankHost
	}

	// A host with no address contributes nothing rather than matching every
	// rank that also has none.
	hostIndexByAddress := map[string]int{}
	for h := 0; h < int(hostCount); h++ {
		if address, ok := systemProperties[fmt.Sprintf("conf.host%d_address", h)]; ok && address != "" {
			hostIndexByAddress[address] = h
		}
	}

	for r := range rankHost {
		address, ok := systemProperties[fmt.Sprintf("conf.rank%d_ip_address", r)]
		// A removed rank is an empty value
		if !ok || address == "" {
			continue
		}
		if host, ok := hostIndexByAddress[address]; ok {
			rankHost[r] = host
		} else {
			packageLogger().Sugar().Debugf("No host matches the address of %s <%s>; it will not be grouped",
				rankLabel(r), address)
		}
	}
	return rankHost
}

// extractRankCandidateURLs is phase 1 of address resolution: each rank's
// candidate addresses, from the four address properties, in intent order.
func extractRankCandidateURLs(systemProperties map[string]string) rankCandidates {
	candidates := rankCandidates{}

	if !getIsMultiHeadEnabled(systemProperties) {
		packageLogger().Debug("Distributed I/O not enabled on server; skipping rank URL retrieval.")
		return candidates
	}

	propertyValue, ok := systemProperties[systemPropertiesResponseServerURLs]
	if !ok || propertyValue == "" {
		packageLogger().Sugar().Debugf("No entry for <%s> in /show/system/properties response",
			systemPropertiesResponseServerURLs)
		return candidates
	}
	packageLogger().Sugar().Debugf("Known rank URLs <%s> from server: %s", systemPropertiesResponseServerURLs, propertyValue)

	// The other three address properties are emitted together under the same
	// server setting; an absent one (an older server) contributes nothing.
	advertisedFields := splitDroppingTrailingEmpty(propertyValue, ";")
	privateFields := extractRankSlotFields(systemProperties, systemPropertiesResponseServerURLsPvt)
	ipsFields := extractRankSlotFields(systemProperties, systemPropertiesResponseServerIPs)
	portFields := extractRankSlotFields(systemProperties, systemPropertiesResponseServerPorts)
	useHTTPS := isTrue(systemProperties, systemPropertiesResponseUseHTTPS)

	for i, advertisedField := range advertisedFields {
		// A removed rank: the advertised list is the authority for which
		// slots are vacant, and its slot is kept so indices stay rank numbers.
		if advertisedField == "" {
			candidates = append(candidates, nil)
			continue
		}
		advertised := parseUsableAlternateURLs(advertisedField, "rank URL")
		privateURLs := parseUsableAlternateURLs(getRankSlotField(privateFields, i), "private rank URL")
		enumerated := buildEnumeratedCandidateURLs(getRankSlotField(ipsFields, i), getRankSlotField(portFields, i), useHTTPS)
		ordered := orderRankCandidateURLs(advertised, privateURLs, enumerated)
		candidates = append(candidates, &ordered)
	}
	return candidates
}

// selectRankURLs is phase 2 of address resolution: one address per rank
// slot, the first of its retained candidates, nil for a removed rank.
func selectRankURLs(candidates rankCandidates, re *hostnameRegex) ([]*url.URL, error) {
	retained, err := retainMatchingRankCandidateURLs(candidates, re)
	if err != nil {
		return nil, err
	}
	rankURLs := []*url.URL{}
	for _, slot := range retained {
		if slot == nil {
			rankURLs = append(rankURLs, nil)
			continue
		}
		// Before any probe has run, the first survivor is the one used; the
		// rest are kept so probing can re-select.
		packageLogger().Sugar().Debugf("Keeping rank URL: %s", (*slot)[0])
		rankURLs = append(rankURLs, (*slot)[0])
	}
	return rankURLs, nil
}

// retainMatchingRankCandidateURLs applies the hostname regex to every rank's
// candidates, keeping all matches, and requires every live rank to keep at
// least one.
//
// A rank with nothing usable advertised fails as an ordinary error, so the
// connection can degrade; a rank whose usable addresses the regex rejected
// fails as a KindHostnameRegexFailure.
func retainMatchingRankCandidateURLs(candidates rankCandidates, re *hostnameRegex) (rankCandidates, error) {
	if re != nil {
		packageLogger().Sugar().Debugf("Selecting rank URLs against user-given regex: %s", re)
	}
	retainedByRank := make(rankCandidates, 0, len(candidates))
	for i, slot := range candidates {
		if slot == nil {
			retainedByRank = append(retainedByRank, nil)
			continue
		}
		if len(*slot) == 0 {
			return nil, NewError(KindAPI, "No valid IP/hostname found for "+rankLabel(i))
		}
		retained := filterURLsByHostnameRegex(*slot, re, "rank URL")
		if len(retained) == 0 {
			return nil, NewError(KindHostnameRegexFailure, "No valid matching IP/hostname found for "+rankLabel(i))
		}
		retainedByRank = append(retainedByRank, &retained)
	}
	return retainedByRank, nil
}

// getHostNamesFromSystemProperties returns the host names or IP addresses of
// every machine in the cluster, one per host: the first of its public
// addresses, or with a regex the first it matches. Each keeps any port and
// path it was advertised with, with the scheme removed.
func getHostNamesFromSystemProperties(systemProperties map[string]string, re *hostnameRegex) (map[string]struct{}, error) {
	if re != nil {
		packageLogger().Sugar().Debugf("Extracting server-known host names from system properties using user-given regex: %s", re)
	} else {
		packageLogger().Debug("Extracting server-known host names from system properties")
	}

	numHostsText, ok := systemProperties[systemPropertiesResponseNumHosts]
	if !ok {
		return nil, NewError(KindAPI, "Missing value for "+systemPropertiesResponseNumHosts)
	}
	numHosts, err := strconv.ParseInt(numHostsText, 10, 32)
	if err != nil {
		return nil, NewError(KindAPI, fmt.Sprintf("Unparsable entry for '%s' (%s); need an integer",
			systemPropertiesResponseNumHosts, numHostsText))
	}

	clusterHostnames := map[string]struct{}{}
	for i := 0; i < int(numHosts); i++ {
		hostnameKey := fmt.Sprintf("conf.host%d_public_urls", i)
		hostnameText, ok := systemProperties[hostnameKey]
		if !ok {
			return nil, NewError(KindAPI, fmt.Sprintf("Missing value for %dth hostname '%s'", i, hostnameKey))
		}

		// Collect the usable ones first, so that "advertised nothing usable"
		// and "the regex rejected what was advertised" stay apart.
		var usableHosts []string
		for _, hostname := range splitDroppingTrailingEmpty(hostnameText, ",") {
			// Strip the protocol: keep the field after the first "://", where
			// there is one
			split := splitDroppingTrailingEmpty(hostname, "://")
			host := split[0]
			if len(split) > 1 {
				host = split[1]
			}
			hostText, parsed := hostOf(host)
			if !hasUsableHostText(host) || !parsed || !hasUsableHostText(hostText) {
				packageLogger().Sugar().Debugf("Skipping host entry naming no host <%s>", hostname)
				continue
			}
			usableHosts = append(usableHosts, host)
		}
		if len(usableHosts) == 0 {
			return nil, NewError(KindAPI, fmt.Sprintf("No matching hostname found for host #%d.", i))
		}

		selected, found := "", false
		for _, host := range usableHosts {
			if re == nil {
				packageLogger().Sugar().Debugf("Keeping hostname: %s", host)
				selected, found = host, true
				break
			}
			hostText, _ := hostOf(host)
			if re.matches(hostText) {
				packageLogger().Sugar().Debugf("Keeping matching hostname: %s", host)
				selected, found = host, true
				break
			}
			packageLogger().Sugar().Debugf("Skipping non-matching hostname: %s", host)
		}
		// Every hostname reaching the loop was usable, so nothing selected
		// means the regex is genuinely why.
		if !found {
			return nil, NewError(KindHostnameRegexFailure, fmt.Sprintf(
				"No matching hostname found for host #%d (given hostname regex %s)", i, patternOrNull(re)))
		}
		clusterHostnames[selected] = struct{}{}
	}
	return clusterHostnames, nil
}

// getHARingHeadNodeURLs returns the head node URLs of the clusters of the HA
// ring, one per cluster, if HA is enabled: the first usable address of each,
// or with a regex the first it matches.
func getHARingHeadNodeURLs(systemProperties map[string]string, re *hostnameRegex) ([]*url.URL, error) {
	headNodeURLs := []*url.URL{}
	if !isTrue(systemProperties, systemPropertiesResponseEnableHA) {
		return headNodeURLs, nil
	}
	headNodes, ok := systemProperties[systemPropertiesResponseHeadNodeURLs]
	if !ok || headNodes == "" {
		return headNodeURLs, nil
	}

	for _, clusterURLs := range splitDroppingTrailingEmpty(headNodes, ";") {
		clusterCandidates := parseUsableAlternateURLs(clusterURLs, "head node URL")
		if len(clusterCandidates) == 0 {
			return nil, NewError(KindAPI, "No matching IP/hostname found for cluster with head node URLs "+clusterURLs)
		}
		retained := filterURLsByHostnameRegex(clusterCandidates, re, "head node URL")
		if len(retained) == 0 {
			return nil, NewError(KindHostnameRegexFailure, fmt.Sprintf(
				"No matching IP/hostname found for cluster with head node URLs %s (given hostname regex %s)",
				clusterURLs, patternOrNull(re)))
		}
		packageLogger().Sugar().Debugf("Keeping head node URL: %s", retained[0])
		headNodeURLs = append(headNodeURLs, retained[0])
	}
	return headNodeURLs, nil
}

// sortedKeys returns the keys of a set, sorted, for messages.
func sortedKeys(set map[string]struct{}) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
