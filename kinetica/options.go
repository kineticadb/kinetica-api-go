package kinetica

import (
	"errors"
	"fmt"
	"maps"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"
)

// Defaults of the connection options.
const (
	// DefaultHostManagerPort is the default port of the host manager.
	DefaultHostManagerPort = 9300
	// DefaultServerConnectionTimeout is the default limit on establishing a
	// connection.
	DefaultServerConnectionTimeout = 5 * time.Second
	// DefaultInitialConnectionAttemptTimeout is the default time spent
	// retrying the initial connection: none.
	DefaultInitialConnectionAttemptTimeout = time.Duration(0)
	// DefaultMaxTotalConnections is the default limit on requests in flight
	// across all hosts.
	DefaultMaxTotalConnections = 40
	// DefaultMaxConnectionsPerHost is the default limit on requests in flight
	// to one host.
	DefaultMaxConnectionsPerHost = 10
	// DefaultMaxRetries is the default number of times a request is re-sent to
	// the same server. A bulk-insert batch has its inserter's own budget
	// instead (DefaultInsertionRetryCount).
	DefaultMaxRetries = 3
	// DefaultFailbackPollingInterval is how often the primary cluster is
	// polled for fail-back by default.
	DefaultFailbackPollingInterval = 5 * time.Second
)

// HAFailoverOrder specifies the order in which to fail over to the other
// clusters of an HA ring.
type HAFailoverOrder int

const (
	// HAFailoverOrderSequential fails over to the clusters in the order they
	// were found, the primary first. It is the default.
	HAFailoverOrderSequential HAFailoverOrder = iota
	// HAFailoverOrderRandom fails over to the clusters in a random order,
	// keeping a primary cluster first.
	HAFailoverOrderRandom
)

// String returns the order's name.
func (o HAFailoverOrder) String() string {
	if o == HAFailoverOrderRandom {
		return "Random"
	}
	return "Sequential"
}

// optional holds an option a caller may set; one never set takes its
// default, so that a KineticaOptions literal, which cannot set it, gets the
// default rather than a zero.
type optional[T any] struct {
	value T
	set   bool
}

func (o *optional[T]) put(value T) {
	o.value, o.set = value, true
}

func (o optional[T]) or(fallback T) T {
	if o.set {
		return o.value
	}
	return fallback
}

// KineticaOptions provides the configuration of a Kinetica connection.
//
// The exported fields are kept as they were released. Every other option is
// set and read through its SetX and GetX methods; an option never set takes
// its default, so a literal such as
//
//	&KineticaOptions{Username: "u", Password: "p"}
//
// gets the default connection limits, retries, timeouts and keep-alive, as
// NewKineticaOptions does. NewKineticaOptions also turns UseSnappy on, which
// a literal leaves as written.
type KineticaOptions struct {
	// Username for authentication
	Username string
	// Password for authentication
	Password string
	// UseSnappy Snappy-compresses requests to the endpoints that carry bulk
	// record payloads, /insert/records and /update/records. Every other
	// endpoint is sent uncompressed whatever this is set to.
	UseSnappy bool
	// ByPassSslCertCheck accepts any server certificate, with no check of
	// the server's name. The connection is still encrypted, but the server
	// is not authenticated. A trust store is ignored when this is set.
	ByPassSslCertCheck bool
	// TraceHTTP records each HTTP exchange in the OpenTelemetry span of the
	// request.
	TraceHTTP bool
	// Timeout is the request timeout, as a Go duration ("30s", "1m"), or a
	// bare number of milliseconds; empty or zero means none, and a negative
	// one fails Connect. It bounds a TLS handshake, the wait for the response
	// once the request is written, and each wait for more of the response's
	// body, but not establishing the TCP connection (see
	// SetServerConnectionTimeout), the writing of the request or the reading
	// of a body that keeps arriving. A timeout waiting for the
	// response is re-sent to the same server only for a request a second copy
	// of cannot harm (a read the client sends itself, a file listing, a batch
	// into a table with a primary key), as the server may have acted on any
	// other; it is then treated like an unreachable server, triggering HA
	// failover. See SetTimeoutDuration.
	Timeout string
	// LogConfigFile is the path to the YAML log configuration file.
	LogConfigFile string

	primaryURL                      string
	oauthToken                      string
	hostnameRegex                   string
	trustStoreFilePath              string
	trustStorePassword              string
	disableFailover                 bool
	disableAutoDiscovery            bool
	haFailoverOrder                 HAFailoverOrder
	httpHeaders                     map[string]string
	clientName                      string
	clientVersion                   string
	sessionID                       string
	tcpKeepAlive                    optional[bool]
	tcpKeepIdle                     time.Duration
	tcpKeepInterval                 time.Duration
	tcpKeepCount                    int
	serverConnectionTimeout         optional[time.Duration]
	hostManagerPort                 optional[int]
	initialConnectionAttemptTimeout time.Duration
	maxTotalConnections             optional[int]
	maxConnectionsPerHost           optional[int]
	maxRetries                      optional[int]
	failbackPollingInterval         optional[time.Duration]
	logger                          *zap.Logger
}

// NewKineticaOptions returns options with the defaults, Snappy compression
// of bulk record requests included.
func NewKineticaOptions() *KineticaOptions {
	return &KineticaOptions{
		UseSnappy:     true,
		LogConfigFile: defaultLogConfigFile,
	}
}

// clone returns a copy of the options that shares nothing with them.
func (o *KineticaOptions) clone() *KineticaOptions {
	c := *o
	c.httpHeaders = maps.Clone(o.httpHeaders)
	return &c
}

// SetUsername sets the username. Returns self for method chaining.
func (o *KineticaOptions) SetUsername(value string) *KineticaOptions {
	o.Username = value
	return o
}

// SetPassword sets the password. Returns self for method chaining.
func (o *KineticaOptions) SetPassword(value string) *KineticaOptions {
	o.Password = value
	return o
}

// SetUseSnappy sets whether to Snappy-compress bulk record requests
// (/insert/records and /update/records); other endpoints are unaffected.
// Returns self for method chaining.
func (o *KineticaOptions) SetUseSnappy(value bool) *KineticaOptions {
	o.UseSnappy = value
	return o
}

// SetByPassSslCertCheck sets whether to accept any server certificate.
// Returns self for method chaining.
func (o *KineticaOptions) SetByPassSslCertCheck(value bool) *KineticaOptions {
	o.ByPassSslCertCheck = value
	return o
}

// SetTimeout sets the request timeout as a Go duration ("30s") or a bare
// number of milliseconds; see Timeout. Returns self for method chaining.
func (o *KineticaOptions) SetTimeout(value string) *KineticaOptions {
	o.Timeout = value
	return o
}

// SetTimeoutDuration sets the request timeout; 0 means none, and a negative
// one fails Connect. See Timeout. Returns self for method chaining.
func (o *KineticaOptions) SetTimeoutDuration(value time.Duration) *KineticaOptions {
	if value == 0 {
		o.Timeout = ""
	} else {
		o.Timeout = value.String()
	}
	return o
}

// GetTimeoutDuration returns the request timeout Timeout names, 0 for none
// or for a value that does not parse.
func (o *KineticaOptions) GetTimeoutDuration() time.Duration {
	timeout, err := parseTimeout(o.Timeout)
	if err != nil {
		return 0
	}
	return timeout
}

// errNegativeTimeout is the error a Timeout option below zero fails with.
var errNegativeTimeout = errors.New("Timeout must be greater than or equal to zero.")

// parseTimeout reads a Timeout option: a Go duration, or a bare number of
// milliseconds.
func parseTimeout(value string) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, nil
	}
	if ms, err := strconv.ParseInt(value, 10, 64); err == nil {
		if ms < 0 {
			return 0, errNegativeTimeout
		}
		return time.Duration(ms) * time.Millisecond, nil
	}
	timeout, err := time.ParseDuration(value)
	if err != nil {
		return 0, err
	}
	if timeout < 0 {
		return 0, errNegativeTimeout
	}
	return timeout, nil
}

// validate returns a KindConfig error for the first option value it finds
// out of range, checking them in the order below, or nil if every value is
// in range. The setters cannot fail, so Connect calls this instead.
func (o *KineticaOptions) validate() error {
	invalid := func(message string) error {
		return NewError(KindConfig, message)
	}
	if _, err := parseTimeout(o.Timeout); errors.Is(err, errNegativeTimeout) {
		return invalid(err.Error())
	}
	switch port := o.GetHostManagerPort(); {
	case port < 0:
		return invalid(fmt.Sprintf("Host manager port number must be greater than zero; given %d", port))
	case port > 65536:
		return invalid(fmt.Sprintf("Host manager port number must be less than 65536; given %d", port))
	}
	switch {
	case o.tcpKeepIdle < 0:
		return invalid("TCP keep-alive idle time must be >= 0")
	case o.tcpKeepInterval < 0:
		return invalid("TCP keep-alive interval must be >= 0")
	case o.tcpKeepCount < 0:
		return invalid("TCP keep-alive count must be >= 0")
	case o.GetServerConnectionTimeout() < 0:
		return invalid("Server connection timeout must be greater than or equal to zero.")
	case o.GetMaxTotalConnections() < 1:
		return invalid("maxTotalConnections must be greater than zero.")
	case o.GetMaxConnectionsPerHost() < 1:
		return invalid("maxConnectionsPerHost must be greater than zero.")
	case o.GetMaxRetries() < 0:
		return invalid("maxRetries must be greater than or equal to zero.")
	case o.initialConnectionAttemptTimeout < 0:
		return invalid(fmt.Sprintf("initialConnectionAttemptTimeout must be greater than or equal to zero; given %d",
			min(o.initialConnectionAttemptTimeout.Milliseconds(), -1)))
	}
	return nil
}

// SetLogConfigFile sets the log configuration file path. With no file at
// that path, nor at the default one, the client logs to the console at
// INFO. Returns self for method chaining.
func (o *KineticaOptions) SetLogConfigFile(value string) *KineticaOptions {
	o.LogConfigFile = value
	return o
}

// SetLogger sets the logger the connection logs to, in place of the one the
// connections share, built from LogConfigFile or else logging to the
// console; nil restores that one. The connection's fail-back poller, and the packages
// built on the connection, such as kifs, log to it too. Its level is the
// caller's to set; SetLogLevel sets the shared logger's. Returns self for
// method chaining.
func (o *KineticaOptions) SetLogger(logger *zap.Logger) *KineticaOptions {
	o.logger = logger
	return o
}

// GetLogger returns the logger set with SetLogger, or nil.
func (o *KineticaOptions) GetLogger() *zap.Logger {
	return o.logger
}

// SetPrimaryURL sets the URL, or the host name, of the primary cluster of an
// HA ring. Returns self for method chaining.
func (o *KineticaOptions) SetPrimaryURL(value string) *KineticaOptions {
	o.primaryURL = value
	return o
}

// GetPrimaryURL returns the primary cluster's URL or host name. A
// connection's own options name the primary it identified.
func (o *KineticaOptions) GetPrimaryURL() string {
	return o.primaryURL
}

// SetOAuthToken sets an OAuth2 token, sent as a Bearer token in place of the
// username and password. Returns self for method chaining.
func (o *KineticaOptions) SetOAuthToken(value string) *KineticaOptions {
	o.oauthToken = value
	return o
}

// GetOAuthToken returns the OAuth2 token.
func (o *KineticaOptions) GetOAuthToken() string {
	return o.oauthToken
}

// SetHostnameRegex sets the regex the addresses of every cluster and rank
// are selected by, matched against the start of each host name or IP
// address: `172\.17\.` selects that range. An empty pattern selects the
// first address of each.
//
// The pattern is in the syntax of Go's regexp package, RE2 (see
// https://pkg.go.dev/regexp/syntax): character classes, groups, named
// groups, alternation, greedy and lazy quantifiers, anchors, flags such as
// (?i), and \Q...\E. Look-around ((?=...), (?!...), (?<=...), (?<!...)),
// back-references (\1, \k<name>), possessive quantifiers (a++, a*+) and
// atomic groups ((?>...)) are not supported: Connect refuses a pattern that
// uses one with a KindConfig error naming the pattern.
//
// Returns self for method chaining.
func (o *KineticaOptions) SetHostnameRegex(value string) *KineticaOptions {
	o.hostnameRegex = value
	return o
}

// GetHostnameRegex returns the hostname regex.
func (o *KineticaOptions) GetHostnameRegex() string {
	return o.hostnameRegex
}

// SetTrustStoreFilePath sets the trust store HTTPS connections trust: a
// PKCS#12 or JKS file, or a PEM file of certificates. It is used when its
// password is given too and certificates are checked. A server whose own
// certificate is in it, or whose chain leads to one in it, is trusted, and
// its name is not checked. Returns self for method chaining.
func (o *KineticaOptions) SetTrustStoreFilePath(value string) *KineticaOptions {
	o.trustStoreFilePath = value
	return o
}

// GetTrustStoreFilePath returns the trust store file.
func (o *KineticaOptions) GetTrustStoreFilePath() string {
	return o.trustStoreFilePath
}

// SetTrustStorePassword sets the trust store's password. Returns self for
// method chaining.
func (o *KineticaOptions) SetTrustStorePassword(value string) *KineticaOptions {
	o.trustStorePassword = value
	return o
}

// GetTrustStorePassword returns the trust store's password.
func (o *KineticaOptions) GetTrustStorePassword() string {
	return o.trustStorePassword
}

// SetDisableFailover sets whether to disable failover to the other clusters
// of an HA ring. Returns self for method chaining.
func (o *KineticaOptions) SetDisableFailover(value bool) *KineticaOptions {
	o.disableFailover = value
	return o
}

// GetDisableFailover returns whether failover is disabled.
func (o *KineticaOptions) GetDisableFailover() bool {
	return o.disableFailover
}

// SetDisableAutoDiscovery sets whether to disable the discovery of the other
// clusters of an HA ring and of the worker ranks; with it disabled, the given
// URLs are used as they are, head-node only. Returns self for method
// chaining.
func (o *KineticaOptions) SetDisableAutoDiscovery(value bool) *KineticaOptions {
	o.disableAutoDiscovery = value
	return o
}

// GetDisableAutoDiscovery returns whether auto-discovery is disabled.
func (o *KineticaOptions) GetDisableAutoDiscovery() bool {
	return o.disableAutoDiscovery
}

// SetHAFailoverOrder sets the order in which to fail over to the other
// clusters of an HA ring. Returns self for method chaining.
func (o *KineticaOptions) SetHAFailoverOrder(value HAFailoverOrder) *KineticaOptions {
	o.haFailoverOrder = value
	return o
}

// GetHAFailoverOrder returns the HA failover order.
func (o *KineticaOptions) GetHAFailoverOrder() HAFailoverOrder {
	return o.haFailoverOrder
}

// SetHTTPHeaders replaces the additional HTTP headers sent with each request.
//
// The headers the client sets itself (Authorization, Content-type,
// X-Kinetica-Client, X-Kinetica-Group and X-Kinetica-Session, in any case)
// are not sent from here. A User-Agent is sent as given. Basic credentials in
// an Authorization header are used in place of the username and password. An
// X-Kinetica-Group header sets the HA synchronicity mode the connection
// starts with (see Kinetica.SetHASyncMode), given as its value on the wire,
// its HASynchronicityMode constant name, or the wire value without REPL_, in
// any case (REPL_SYNC, SYNCHRONOUS or sync); any other value fails Connect.
// Returns self for method chaining.
func (o *KineticaOptions) SetHTTPHeaders(headers map[string]string) *KineticaOptions {
	o.httpHeaders = maps.Clone(headers)
	return o
}

// AddHTTPHeader adds an HTTP header sent with each request, replacing one of
// the same name; see SetHTTPHeaders. Returns self for method chaining.
func (o *KineticaOptions) AddHTTPHeader(header, value string) *KineticaOptions {
	if o.httpHeaders == nil {
		o.httpHeaders = map[string]string{}
	}
	o.httpHeaders[header] = value
	return o
}

// GetHTTPHeaders returns a copy of the additional HTTP headers.
func (o *KineticaOptions) GetHTTPHeaders() map[string]string {
	headers := maps.Clone(o.httpHeaders)
	if headers == nil {
		headers = map[string]string{}
	}
	return headers
}

// SetClientInfo sets the client program's name and version, reported first
// in the X-Kinetica-Client header. An empty name clears both. Returns self
// for method chaining.
func (o *KineticaOptions) SetClientInfo(clientName, clientVersion string) *KineticaOptions {
	if clientName == "" {
		o.clientName, o.clientVersion = "", ""
	} else {
		o.clientName, o.clientVersion = clientName, clientVersion
	}
	return o
}

// GetClientName returns the client program's name.
func (o *KineticaOptions) GetClientName() string {
	return o.clientName
}

// GetClientVersion returns the client program's version.
func (o *KineticaOptions) GetClientVersion() string {
	return o.clientVersion
}

// SetSessionID sets the server session the connection's SQL #name temp
// tables belong to, so that several connections can share one session's
// temp tables. The caller must drop that session, by calling DropSession on
// a connection given the same session ID; Close does not, nor does garbage
// collection. Empty (the default) gives each connection a session of its
// own, which its Close drops. A session ID may contain only letters, digits
// and -, as a UUID does; the server refuses any other. Returns self for
// method chaining.
func (o *KineticaOptions) SetSessionID(value string) *KineticaOptions {
	o.sessionID = value
	return o
}

// GetSessionID returns the session ID set by SetSessionID, or "" if none
// has been set.
func (o *KineticaOptions) GetSessionID() string {
	return o.sessionID
}

// SetTCPKeepAlive sets whether connections send TCP keep-alive probes
// (default true), with the operating system's timings unless SetTCPKeepIdle,
// SetTCPKeepInterval or SetTCPKeepCount says otherwise. The first probe
// protects an idle connection, such as one waiting on a long-running query,
// only if it goes out before the idle timeout of any firewall or NAT device
// on the way; the system's idle time, typically 7200 seconds on Linux, is
// longer than many such timeouts, so SetTCPKeepIdle is where to shorten it.
// Returns self for method chaining.
func (o *KineticaOptions) SetTCPKeepAlive(value bool) *KineticaOptions {
	o.tcpKeepAlive.put(value)
	return o
}

// GetTCPKeepAlive returns whether connections send TCP keep-alive probes.
func (o *KineticaOptions) GetTCPKeepAlive() bool {
	return o.tcpKeepAlive.or(true)
}

// SetTCPKeepIdle sets how long a connection idles before the first
// keep-alive probe, in whole seconds. With 0 (the default) it is the
// system's, typically 7200 seconds on Linux. A negative one fails Connect.
// Ignored, with a warning, when keep-alive is off. Returns self for method
// chaining.
func (o *KineticaOptions) SetTCPKeepIdle(value time.Duration) *KineticaOptions {
	o.tcpKeepIdle = value
	return o
}

// GetTCPKeepIdle returns the keep-alive idle time; 0 means it was not set
// (see SetTCPKeepIdle).
func (o *KineticaOptions) GetTCPKeepIdle() time.Duration {
	return o.tcpKeepIdle
}

// SetTCPKeepInterval sets the time between keep-alive probes, in whole
// seconds. With 0 (the default) it is the system's, typically 75 seconds on
// Linux. A negative one fails Connect. Ignored, with a warning, when
// keep-alive is off. Returns self for method chaining.
func (o *KineticaOptions) SetTCPKeepInterval(value time.Duration) *KineticaOptions {
	o.tcpKeepInterval = value
	return o
}

// GetTCPKeepInterval returns the keep-alive interval; 0 means it was not set
// (see SetTCPKeepInterval).
func (o *KineticaOptions) GetTCPKeepInterval() time.Duration {
	return o.tcpKeepInterval
}

// SetTCPKeepCount sets the keep-alive probes that go unanswered before a
// connection is dropped. With 0 (the default) it is the system's, typically
// 9 on Linux. A negative one fails Connect. Ignored, with a warning, when
// keep-alive is off. Returns self for method chaining.
func (o *KineticaOptions) SetTCPKeepCount(value int) *KineticaOptions {
	o.tcpKeepCount = value
	return o
}

// GetTCPKeepCount returns the keep-alive probe count; 0 means it was not set
// (see SetTCPKeepCount).
func (o *KineticaOptions) GetTCPKeepCount() int {
	return o.tcpKeepCount
}

// SetServerConnectionTimeout sets the limit on establishing a connection,
// applied to each address of a host in turn; 0 means none (default 5
// seconds), and a negative one fails Connect. It alone bounds the connect,
// and a connect that times out is retried as any failed send is. Returns
// self for method chaining.
func (o *KineticaOptions) SetServerConnectionTimeout(value time.Duration) *KineticaOptions {
	o.serverConnectionTimeout.put(value)
	return o
}

// GetServerConnectionTimeout returns the connection timeout; 0 means none.
func (o *KineticaOptions) GetServerConnectionTimeout() time.Duration {
	return o.serverConnectionTimeout.or(DefaultServerConnectionTimeout)
}

// SetHostManagerPort sets the host manager's port (default 9300). One below
// 0 or above 65536 fails Connect. Returns self for method chaining.
func (o *KineticaOptions) SetHostManagerPort(value int) *KineticaOptions {
	o.hostManagerPort.put(value)
	return o
}

// GetHostManagerPort returns the host manager's port.
func (o *KineticaOptions) GetHostManagerPort() int {
	return o.hostManagerPort.or(DefaultHostManagerPort)
}

// SetInitialConnectionAttemptTimeout sets how long the first connection is
// retried, waiting a minute and then twice as long each time; 0 (the default)
// means no retry, with auto-discovery disabled instead when the first attempt
// fails, and a negative one fails Connect. Returns self for method chaining.
func (o *KineticaOptions) SetInitialConnectionAttemptTimeout(value time.Duration) *KineticaOptions {
	o.initialConnectionAttemptTimeout = value
	return o
}

// GetInitialConnectionAttemptTimeout returns the initial connection attempt
// timeout.
func (o *KineticaOptions) GetInitialConnectionAttemptTimeout() time.Duration {
	return o.initialConnectionAttemptTimeout
}

// SetMaxTotalConnections sets the most requests in flight across all hosts
// (default 40); below 1 fails Connect. A request beyond the limit waits up
// to 5 minutes for a free connection and then fails as a connection error,
// so high-concurrency callers, such as a BulkInserter with many workers,
// should raise this to match. Returns self for method chaining.
func (o *KineticaOptions) SetMaxTotalConnections(value int) *KineticaOptions {
	o.maxTotalConnections.put(value)
	return o
}

// GetMaxTotalConnections returns the limit on requests in flight across all
// hosts.
func (o *KineticaOptions) GetMaxTotalConnections() int {
	return o.maxTotalConnections.or(DefaultMaxTotalConnections)
}

// SetMaxConnectionsPerHost sets the most requests in flight to one host, and
// the number of idle connections kept per host for reuse (default 10);
// below 1 fails Connect. Returns self for method chaining.
func (o *KineticaOptions) SetMaxConnectionsPerHost(value int) *KineticaOptions {
	o.maxConnectionsPerHost.put(value)
	return o
}

// GetMaxConnectionsPerHost returns the limit on requests in flight to one
// host.
func (o *KineticaOptions) GetMaxConnectionsPerHost() int {
	return o.maxConnectionsPerHost.or(DefaultMaxConnectionsPerHost)
}

// SetMaxRetries sets how many times a request is re-sent to the same server
// (default 3); 0 means none, and a negative count fails Connect. Every
// re-send of a request counts against this one
// budget, whatever caused it. A bulk-insert batch has its inserter's own
// budget instead (BulkInserterOptions.MaxRetries).
//
// What is re-sent follows the request retry rules: a failure before the
// request is written in full, and a busy 502, 503 or 504, are re-sent; a
// failure once it is written in full, such as a response timeout, is re-sent
// only for a read the client sends itself or a file listing, as the server may
// have acted on anything else; a reply reporting a server state is never
// re-sent. A worker rank whose HA client is not ready, as after its cluster
// comes back online, refuses a request before handling it; that request is
// re-sent after a wait of 1 second, doubling before each re-send after it, up
// to 8 seconds. Re-sends are otherwise made at once. Returns self for method
// chaining.
func (o *KineticaOptions) SetMaxRetries(value int) *KineticaOptions {
	o.maxRetries.put(value)
	return o
}

// GetMaxRetries returns how many times a request is retried on the same
// server.
func (o *KineticaOptions) GetMaxRetries() int {
	return o.maxRetries.or(DefaultMaxRetries)
}

// SetFailbackPollingInterval sets how often the primary cluster is checked
// after an HA failover has moved the connection off it (default 5 seconds;
// at least a second is waited). Once the primary passes, the connection fails
// back to it. Returns self for method chaining.
func (o *KineticaOptions) SetFailbackPollingInterval(value time.Duration) *KineticaOptions {
	o.failbackPollingInterval.put(value)
	return o
}

// GetFailbackPollingInterval returns the fail-back polling interval.
func (o *KineticaOptions) GetFailbackPollingInterval() time.Duration {
	return o.failbackPollingInterval.or(DefaultFailbackPollingInterval)
}

// String prints the options with the passwords and the OAuth token masked:
// <********>, or "" when empty.
func (o KineticaOptions) String() string {
	masked := func(value string) string {
		if value == "" {
			return `""`
		}
		return "<********>"
	}
	names := make([]string, 0, len(o.httpHeaders))
	for name := range o.httpHeaders {
		names = append(names, name)
	}
	sort.Strings(names)
	headers := make([]string, len(names))
	for i, name := range names {
		headers[i] = fmt.Sprintf("%q: %q", name, o.httpHeaders[name])
	}

	fields := []string{
		fmt.Sprintf("PrimaryURL: %q", o.primaryURL),
		fmt.Sprintf("Username: %q", o.Username),
		"Password: " + masked(o.Password),
		"OAuthToken: " + masked(o.oauthToken),
		fmt.Sprintf("HostnameRegex: %q", o.hostnameRegex),
		fmt.Sprintf("UseSnappy: %t", o.UseSnappy),
		fmt.Sprintf("TrustStoreFilePath: %q", o.trustStoreFilePath),
		"TrustStorePassword: " + masked(o.trustStorePassword),
		fmt.Sprintf("ByPassSslCertCheck: %t", o.ByPassSslCertCheck),
		fmt.Sprintf("DisableFailover: %t", o.disableFailover),
		fmt.Sprintf("DisableAutoDiscovery: %t", o.disableAutoDiscovery),
		fmt.Sprintf("HAFailoverOrder: %s", o.haFailoverOrder),
		"HTTPHeaders: {" + strings.Join(headers, ", ") + "}",
		fmt.Sprintf("ClientName: %q", o.clientName),
		fmt.Sprintf("ClientVersion: %q", o.clientVersion),
		fmt.Sprintf("SessionID: %q", o.sessionID),
		fmt.Sprintf("Timeout: %q", o.Timeout),
		fmt.Sprintf("TCPKeepAlive: %t", o.GetTCPKeepAlive()),
		fmt.Sprintf("TCPKeepIdle: %s", o.tcpKeepIdle),
		fmt.Sprintf("TCPKeepInterval: %s", o.tcpKeepInterval),
		fmt.Sprintf("TCPKeepCount: %d", o.tcpKeepCount),
		fmt.Sprintf("ServerConnectionTimeout: %s", o.GetServerConnectionTimeout()),
		fmt.Sprintf("HostManagerPort: %d", o.GetHostManagerPort()),
		fmt.Sprintf("InitialConnectionAttemptTimeout: %s", o.initialConnectionAttemptTimeout),
		fmt.Sprintf("MaxTotalConnections: %d", o.GetMaxTotalConnections()),
		fmt.Sprintf("MaxConnectionsPerHost: %d", o.GetMaxConnectionsPerHost()),
		fmt.Sprintf("MaxRetries: %d", o.GetMaxRetries()),
		fmt.Sprintf("FailbackPollingInterval: %s", o.GetFailbackPollingInterval()),
		fmt.Sprintf("TraceHTTP: %t", o.TraceHTTP),
		fmt.Sprintf("LogConfigFile: %q", o.LogConfigFile),
	}
	return "KineticaOptions{" + strings.Join(fields, ", ") + "}"
}

// GoString prints the options as String does, so that %#v masks the
// passwords too.
func (o KineticaOptions) GoString() string {
	return o.String()
}
