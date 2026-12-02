package kinetica

// The HTTP transport every request goes through, built on net/http: pooled
// HTTP/1.1 connections with limits, timeouts and retries.

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.uber.org/zap"
)

const (
	// fastConnectionTimeout is the connect and response timeout of the fast
	// client, which quick status checks use.
	fastConnectionTimeout = 2000 * time.Millisecond
	// evictIdleConnectionsAfter is how long a pooled connection may sit idle
	// before it is closed.
	evictIdleConnectionsAfter = 100 * time.Second
	// defaultConnectionRequestTimeout is how long a request waits for a free
	// connection.
	defaultConnectionRequestTimeout = 5 * time.Minute
)

// connectionTimeToLive is the longest a connection is used for, from when it
// is made. A request that would start on an older one is sent over a new
// connection instead. A variable, so that tests can shorten it.
var connectionTimeToLive = time.Minute

// The content types a request is sent with.
const (
	contentTypeAvro   = "application/octet-stream"
	contentTypeSnappy = "application/x-snappy"
	contentTypeJSON   = "application/json; charset=UTF-8"
)

// transportConfig holds a transport's connection settings, derived from the
// options.
type transportConfig struct {
	// bypassSSLCertCheck accepts any server certificate.
	bypassSSLCertCheck bool
	// trustStore, if any, replaces the system's roots.
	trustStore *trustStore
	// connectTimeout limits establishing a connection; 0 waits indefinitely.
	connectTimeout time.Duration
	// requestTimeout limits each stage of a request, applied separately to
	// the TLS handshake, the response arriving and its body being read; 0
	// waits indefinitely. It does not bound establishing the TCP connection,
	// which connectTimeout alone does. A quick status check waits
	// fastConnectionTimeout for its response and for each read of its body
	// instead.
	requestTimeout time.Duration
	// maxConnectionsPerHost caps the requests in flight to one host, and the
	// idle connections kept per host. At least 1.
	maxConnectionsPerHost int
	// maxTotalConnections caps the requests in flight across all hosts. At
	// least 1.
	maxTotalConnections int
	// connectionRequestTimeout limits waiting for a free connection.
	connectionRequestTimeout time.Duration
	// maxRetries is the connection's budget of re-sends to the same server,
	// for a request with no budget of its own; post re-sends within it as the
	// request retry rules say. A TLS failure is never re-sent, and neither are
	// health checks.
	maxRetries int
	// tcp holds the keep-alive settings.
	tcp tcpSettings
}

// transportConfigFromOptions takes the connection settings from the
// options. A timeout of 0 means no limit. Connect refuses the values
// KineticaOptions.validate rejects; for the deprecated constructors, which
// carry on past them, a connection limit below 1 is raised to 1 and a
// negative retry count taken as 0.
func transportConfigFromOptions(options *KineticaOptions, requestTimeout time.Duration) transportConfig {
	return transportConfig{
		bypassSSLCertCheck:       options.ByPassSslCertCheck,
		connectTimeout:           options.GetServerConnectionTimeout(),
		requestTimeout:           requestTimeout,
		maxConnectionsPerHost:    max(options.GetMaxConnectionsPerHost(), 1),
		maxTotalConnections:      max(options.GetMaxTotalConnections(), 1),
		connectionRequestTimeout: defaultConnectionRequestTimeout,
		maxRetries:               max(options.GetMaxRetries(), 0),
		tcp: tcpSettings{
			keepAlive:    options.GetTCPKeepAlive(),
			keepIdle:     options.GetTCPKeepIdle(),
			keepInterval: options.GetTCPKeepInterval(),
			keepCount:    options.GetTCPKeepCount(),
		},
	}
}

// transport sends the client's requests.
type transport struct {
	client *http.Client
	// fastClient has its own connection pool, connecting within
	// fastConnectionTimeout. Quick status checks go through it, without
	// retries.
	fastClient               *http.Client
	requestTimeout           time.Duration
	connectionRequestTimeout time.Duration
	maxRetries               int
	// limits caps concurrent API requests.
	limits *connLimits
	// healthCheckLimits caps concurrent health checks apart from limits, so
	// that long-running API requests holding every slot of limits cannot
	// make a live server look down.
	healthCheckLimits *connLimits
	logger            *zap.Logger
	// closed is set once the connection is closed, after which post sends
	// no request.
	closed atomic.Bool
}

// newTransport builds a transport with the given settings.
func newTransport(config transportConfig, logger *zap.Logger) *transport {
	tcp := config.tcp
	extended := tcp.keepIdle > 0 || tcp.keepInterval > 0 || tcp.keepCount > 0
	if !tcp.keepAlive && extended {
		logger.Sugar().Warnf("TCP keep-alive is disabled (tcpKeepAlive=false), but extended TCP keep-alive options "+
			"are set. These options will be ignored: tcpKeepIdle=%d, tcpKeepInterval=%d, tcpKeepCount=%d. "+
			"To use extended options, set tcpKeepAlive=true.",
			wholeSeconds(tcp.keepIdle), wholeSeconds(tcp.keepInterval), tcp.keepCount)
	}
	logger.Sugar().Debugf("Setting TCP keep-alive to <%t>", tcp.keepAlive)

	tlsSettings := newTLSSettings(config, logger)
	// Both clients' handshakes are bounded by the request timeout
	tlsSettings.handshakeTimeout = config.requestTimeout
	limits := func() *connLimits {
		return newConnLimits(max(config.maxTotalConnections, 1), max(config.maxConnectionsPerHost, 1))
	}
	return &transport{
		client:                   buildHTTPClient(config, config.connectTimeout, tlsSettings, logger),
		fastClient:               buildHTTPClient(config, fastConnectionTimeout, tlsSettings, logger),
		requestTimeout:           config.requestTimeout,
		connectionRequestTimeout: config.connectionRequestTimeout,
		maxRetries:               config.maxRetries,
		limits:                   limits(),
		healthCheckLimits:        limits(),
		logger:                   logger,
	}
}

// buildHTTPClient builds a pooled HTTP/1.1 client connecting within
// connectTimeout.
func buildHTTPClient(config transportConfig, connectTimeout time.Duration, tlsSettings tlsSettings,
	logger *zap.Logger) *http.Client {
	settings := config.tcp
	settings.connectTimeout = connectTimeout
	dialer := &connector{settings: settings, logger: logger}
	return &http.Client{
		Transport: &http.Transport{
			// No proxy, whatever the environment's proxy variables say
			Proxy: nil,
			// Each connection is used for connectionTimeToLive at most
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				return expiring(dialer.dialContext(ctx, network, address))
			},
			DialTLSContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				return expiring(tlsSettings.dialTLS(ctx, dialer, network, address))
			},
			// HTTP/1.1 cannot multiplex, so concurrent requests each need a
			// connection of their own; keeping them idle for reuse avoids a
			// TCP and TLS handshake per request.
			MaxIdleConns:        0,
			MaxIdleConnsPerHost: max(config.maxConnectionsPerHost, 1),
			IdleConnTimeout:     evictIdleConnectionsAfter,
			// No HTTP/2, which the server does not speak
			ForceAttemptHTTP2: false,
			TLSNextProto:      map[string]func(string, *tls.Conn) http.RoundTripper{},
			// Compression is asked for and undone by post, for more codings
			// than net/http's gzip alone (see acceptedEncodings)
			DisableCompression: true,
		},
	}
}

// closeIdleConnections closes the transport's idle pooled connections.
func (t *transport) closeIdleConnections() {
	t.client.CloseIdleConnections()
	t.fastClient.CloseIdleConnections()
}

// errPoolShutDown is the failure of a request on a closed connection.
var errPoolShutDown = errors.New("Connection pool shut down")

// close stops post from sending requests, and closes the transport's idle
// connections. A ping still goes out (see get).
func (t *transport) close() {
	t.closed.Store(true)
	t.closeIdleConnections()
}

// connLimits caps concurrent requests, in total and per host. A request
// holds one per-host and one total slot from before it is sent until its
// body has been read.
//
// These caps can throttle high-concurrency callers. With the defaults (10 per
// host, 40 in total), a BulkInserter running more than 10 flush workers
// against one host, or more than 40 across the cluster, queues the extra
// requests here instead of sending them; raise MaxConnectionsPerHost and
// MaxTotalConnections to match the insert concurrency.
type connLimits struct {
	total      chan struct{}
	maxPerHost int
	mu         sync.Mutex
	// perHost holds one semaphore per scheme://host:port, created on first
	// use; entries are never removed, as a client talks to a small, fixed
	// set of cluster hosts.
	perHost map[string]chan struct{}
}

func newConnLimits(maxTotal, maxPerHost int) *connLimits {
	return &connLimits{
		total:      make(chan struct{}, max(maxTotal, 1)),
		maxPerHost: max(maxPerHost, 1),
		perHost:    map[string]chan struct{}{},
	}
}

// acquire waits for room under both caps, up to wait (0 for no limit). The
// per-host slot is taken first, so a request queued for a busy host does not
// hold a total slot that requests to other hosts could use. The returned
// function releases both. Waiting too long is a KindConnection error, whose
// message the caller frames; shownURL names the request in a context error.
func (l *connLimits) acquire(ctx context.Context, u *url.URL, wait time.Duration, shownURL string) (func(), error) {
	route := u.Scheme + "://" + u.Host
	l.mu.Lock()
	host, ok := l.perHost[route]
	if !ok {
		host = make(chan struct{}, l.maxPerHost)
		l.perHost[route] = host
	}
	l.mu.Unlock()

	var expired <-chan time.Time
	if wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		expired = timer.C
	}
	timedOut := func() error {
		return NewError(KindConnection, fmt.Sprintf("Timed out after %d ms waiting for a free connection",
			wait.Milliseconds()))
	}

	select {
	case host <- struct{}{}:
	case <-expired:
		return nil, timedOut()
	case <-ctx.Done():
		return nil, contextError(ctx, shownURL)
	}
	select {
	case l.total <- struct{}{}:
	case <-expired:
		<-host
		return nil, timedOut()
	case <-ctx.Done():
		<-host
		return nil, contextError(ctx, shownURL)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			<-l.total
			<-host
		})
	}, nil
}

// contextError reports a request abandoned because the caller's context
// ended. It never fails over and is never retried; errors.Is finds the
// context's error in it.
func contextError(ctx context.Context, shownURL string) error {
	cause := context.Cause(ctx)
	return newErrorWithCause(KindConnection, fmt.Sprintf("Request to %s failed: %v", shownURL, cause), cause)
}

// rawResponse is a response as received, before its status is interpreted.
// Kinetica can report an error with a non-2xx status and still send an Avro
// body that says what went wrong, so the caller needs both.
type rawResponse struct {
	// status is the HTTP status code.
	status int
	// reason is the reason phrase the server sent with the status, such as
	// "Bad Gateway" or "Kinetica is exiting" (see reasonPhrase).
	reason string
	// contentType is the Content-Type header; hasContentType says whether
	// there was one.
	contentType    string
	hasContentType bool
	// body is the response body.
	body []byte
}

// reasonPhrase returns the phrase the server sent with its status, or the
// standard one if it sent none.
func reasonPhrase(resp *http.Response) string {
	reason := strings.TrimSpace(strings.TrimPrefix(resp.Status, strconv.Itoa(resp.StatusCode)))
	if reason == "" {
		reason = http.StatusText(resp.StatusCode)
	}
	return reason
}

// Private causes of an abandoned attempt, telling the stage timeouts apart
// from the caller's own cancellation.
var (
	errResponseTimedOut = errors.New("response timed out")
	errBodyTimedOut     = errors.New("response body timed out")
)

// stageLimits bounds the stages of one exchange; 0 is no limit.
type stageLimits struct {
	// connect bounds obtaining a connection as a whole. API requests leave it
	// unbounded: the connector bounds each TCP connect by the connect
	// timeout, and a TLS handshake is bounded by the request timeout (see
	// tlsSettings). Writing the request is not bounded.
	connect time.Duration
	// response bounds the wait for the response once the request is
	// written.
	response time.Duration
	// body bounds each wait for more of the body: it times out a body that
	// stalls, not one that is slow to arrive in full.
	body time.Duration
}

// requestLimits are the stage limits of an API request, or of a quick
// status check through the fast client. A quick check waits
// fastConnectionTimeout for the response and for each read of its body,
// whatever the request timeout.
func (t *transport) requestLimits(fast bool) stageLimits {
	if fast {
		return stageLimits{response: fastConnectionTimeout, body: fastConnectionTimeout}
	}
	return stageLimits{response: t.requestTimeout, body: t.requestTimeout}
}

// stageTimer cancels an attempt when its current stage runs out of time.
type stageTimer struct {
	mu      sync.Mutex
	timer   *time.Timer
	expired time.Duration
	// stopped is set once the timed stages are over, after which nothing
	// starts or expires.
	stopped bool
	cancel  context.CancelCauseFunc
	cause   error
}

// start times a new stage of limit, 0 for no limit, ending the one before.
func (s *stageTimer) start(limit time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	if limit <= 0 || s.expired > 0 || s.stopped {
		return
	}
	s.timer = time.AfterFunc(limit, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.stopped {
			return
		}
		s.expired = limit
		s.cancel(s.cause)
	})
}

// stop ends the timed stages, and returns the limit of the stage that ran
// out of time, or 0.
func (s *stageTimer) stop() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	s.stopped = true
	return s.expired
}

// post sends a POST with body, of contentType (none if empty), and returns
// the response whatever its status, for the caller to interpret. A fast post
// is a quick status check, through the fast client: its own connection pool
// and limits, connect and response timeouts of fastConnectionTimeout, and no
// retries.
//
// Failures are classified so:
//
//   - Failing to send the request or to receive a response, including a
//     timeout, waiting too long for a free connection and a connection that
//     has been closed, is a KindConnection error, which fails over. Its
//     message is "Error submitting endpoint <URL> request after <N>ms due
//     to: <cause>", with the cause in Go's words; N counts from the first
//     attempt.
//   - A TLS failure is a KindConfig error, which does not: another cluster
//     would present the same certificate problem.
//   - Failing to read the body, including a timeout, is a KindHTTP error,
//     except that a connection reset while it is read is a KindExit error.
//
// Before any of that, the request is re-sent to the same server as the request
// retry rules say (see retry_rules.go), within one budget: the request's retry
// policy's, by default the connection's maxRetries; a fast post is never
// re-sent. The last outcome is what is classified.
//
//   - A send that fails before the request is written in full is re-sent.
//   - One that fails after it, such as a response timeout or a connection
//     closed with no response, and a connection lost while the response is
//     read, are re-sent only if the request is repeatable: the server may have
//     acted on it, and a second copy could apply it twice.
//   - A response whose body arrived but cannot be decompressed is never
//     re-sent: the server would answer the same way again.
//   - A reply that failed is decided by what the server said, then by its
//     status: a busy 502, 503 or 504 is re-sent, a rank rebuilding its HA
//     client is re-sent after a wait (rankNotReadyWait), a rank that failed
//     while handling the request is re-sent only if the request is
//     repeatable, and a server state, any other 500 and any other rejection
//     are not.
//
// A repeatable request re-sent after a failure that leaves the first copy's
// outcome unknown has the failure recorded in its policy. A caller's context
// that ends is never retried.
//
// Every failure carries rawURL as its URL.
func (t *transport) post(ctx context.Context, fast bool, rawURL string, body []byte, contentType string,
	headers requestHeaders) (_ *rawResponse, err error) {
	defer func() { err = withRequestURL(err, rawURL) }()
	client, limits := t.client, t.limits
	if fast {
		client, limits = t.fastClient, t.healthCheckLimits
	}
	target, err := url.Parse(rawURL)
	if err != nil {
		return nil, NewError(KindHTTP, "Invalid URL: "+unwrapURLError(err).Error())
	}
	policy := retryPolicyOf(ctx)
	if policy == nil {
		policy = &retryPolicy{budget: connectionBudget}
	}
	maxRetries := policy.budget
	if maxRetries == connectionBudget {
		maxRetries = t.maxRetries
	}
	repeatable := policy.repeatable || isOwnRead(ctx) || isRepeatableEndpoint(target.Path)
	if fast {
		maxRetries, repeatable = 0, false
	}
	// resendUncertain notes that a repeatable request is re-sent after a
	// failure that leaves the first copy's outcome unknown
	resendUncertain := func(failure string) {
		policy.uncertainFailure = failure
		t.logger.Sugar().Debugf("Re-sending the repeatable request to %s after %s: an earlier copy may have been applied",
			rawURL, failure)
	}

	// The time a failure is reported after: from before the first wait for a
	// connection, through every retry
	started := time.Now()
	failed := func(cause string, err error) error {
		elapsed := time.Since(started).Milliseconds()
		if fast {
			// A quick check that fails has its answer: logged at debug only
			t.logger.Sugar().Debugf("Returning a server exit after %dms due to: %s", elapsed, cause)
		} else {
			t.logger.Sugar().Errorf("Returning a server exit after %dms due to  :: root cause : [ %s ] ", elapsed, cause)
		}
		return newErrorWithCause(KindConnection, fmt.Sprintf("Error submitting endpoint <%s> request after <%d>ms due to: %s",
			rawURL, elapsed, cause), err)
	}
	if t.closed.Load() {
		return nil, failed(errPoolShutDown.Error(), errPoolShutDown)
	}

	// executionCount counts sends from 1, and another is allowed while it is
	// at most maxRetries, so a request is sent up to maxRetries+1 times,
	// pausing only before a re-send to a rank that is not ready.
	executionCount := 1
	waits := 0
	for {
		req, err := http.NewRequest(http.MethodPost, rawURL, bytes.NewReader(body))
		if err != nil {
			return nil, NewError(KindHTTP, "Failed to build request: "+unwrapURLError(err).Error())
		}
		setRequestHeaders(req, headers)
		if contentType != "" {
			req.Header[headerContentType] = []string{contentType}
		}
		// Compressed responses, unless the caller asked for its own codings
		if !hasHeader(req.Header, headerAcceptEncoding) {
			req.Header[headerAcceptEncoding] = []string{acceptedEncodings}
		}

		// Wait for room under the connection limits, then send. The slot is
		// held until the body has been read.
		release, err := limits.acquire(ctx, target, t.connectionRequestTimeout, rawURL)
		if err != nil {
			if ctx.Err() != nil {
				return nil, err
			}
			return nil, failed(ErrorMessage(err), err)
		}
		mayRetry := executionCount <= maxRetries
		attempt, resp, written, err := t.send(ctx, client, req, t.requestLimits(fast))
		if err != nil {
			release()
			if ctx.Err() != nil {
				return nil, contextError(ctx, rawURL)
			}
			// A certificate, trust or protocol failure would be met again by
			// every attempt and every cluster; a handshake the server cut off
			// is a connection that could not be made, re-sent as one
			if isTLSFailure(err) && !isHandshakeCutOff(err) {
				message := sslErrorMessage(rawURL, err)
				t.logger.Error(message)
				return nil, newErrorWithCause(KindConfig, message, err)
			}
			cause := ErrorMessage(err)
			if KindOf(err) != KindConnection {
				cause = unwrapURLError(err).Error()
			}
			// One lost before it was written in full cannot have been applied;
			// one written in full may have been, so only a repeatable one is
			// sent again
			if mayRetry && written && !repeatable {
				t.logger.Sugar().Debugf("Not retrying the request to %s after %s: it was sent in full, and may have been acted on",
					rawURL, cause)
				mayRetry = false
			}
			t.logger.Sugar().Debugf("Retry #%d for error %s", executionCount, cause)
			if mayRetry {
				if written {
					resendUncertain(cause)
				}
				executionCount++
				continue
			}
			return nil, failed(cause, err)
		}

		raw, err := t.readBody(ctx, attempt, resp, t.requestLimits(fast).body, rawURL)
		release()
		if err != nil {
			// The server has begun to answer, so it has handled the request:
			// only a repeatable one is sent again, and only where the
			// connection was lost. A body that arrived but does not decode
			// would arrive again as it is.
			if mayRetry && repeatable && ctx.Err() == nil && !isBodyDecodeFailure(err) {
				t.logger.Sugar().Debugf("Retry #%d for error %s", executionCount, ErrorMessage(err))
				resendUncertain(ErrorMessage(err))
				executionCount++
				continue
			}
			return nil, err
		}
		if failed, message := failedReply(raw); mayRetry && failed {
			switch classifyReply(raw.status, raw.reason, message) {
			case replyResend:
				t.logger.Sugar().Debugf("Retry #%d for status %d", executionCount, raw.status)
				executionCount++
				continue
			case replyRankNotReady:
				// The rank refused the request before handling it, so any
				// request may be re-sent, once it has had time to get ready
				wait := rankNotReadyWait(waits)
				waits++
				t.logger.Sugar().Debugf("Waiting %d ms before retry #%d of request to %s; rank not ready: %s",
					wait.Milliseconds(), executionCount, rawURL, message)
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					timer.Stop()
					return nil, contextError(ctx, rawURL)
				case <-timer.C:
				}
				executionCount++
				continue
			case replyRankFailure:
				if repeatable {
					t.logger.Sugar().Debugf("Retry #%d for status %d, a rank failure", executionCount, raw.status)
					resendUncertain(fmt.Sprintf("a rank failure (status %d)", raw.status))
					executionCount++
					continue
				}
			}
		}
		return raw, nil
	}
}

// attempt is one send of a request, with the context its stages are timed
// by.
type attempt struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
}

// send sends req, waiting for its response as limits allow. A timeout is a
// KindConnection error carrying the request's URL: the server has stopped
// responding, which the HA logic handles like an unreachable server.
//
// written reports whether the request was written in full, so that the
// server may have acted on it even though send failed.
func (t *transport) send(ctx context.Context, client *http.Client, req *http.Request,
	limits stageLimits) (a *attempt, resp *http.Response, written bool, err error) {
	attemptCtx, cancel := context.WithCancelCause(ctx)
	a = &attempt{ctx: attemptCtx, cancel: cancel}
	timer := &stageTimer{cancel: cancel, cause: errResponseTimedOut}
	timer.start(limits.connect)
	// Set from the goroutine that writes the request
	var wrote atomic.Bool
	trace := &httptrace.ClientTrace{
		// The request is written with no limit
		GotConn: func(httptrace.GotConnInfo) { timer.start(0) },
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				wrote.Store(true)
			}
			timer.start(limits.response)
		},
	}
	resp, err = client.Do(req.WithContext(httptrace.WithClientTrace(attemptCtx, trace)))
	expired := timer.stop()
	if err == nil && expired == 0 {
		return a, resp, true, nil
	}
	if err == nil {
		resp.Body.Close()
	}
	cancel(nil)
	if expired > 0 && ctx.Err() == nil {
		timeout := NewError(KindConnection, fmt.Sprintf("Timed out after %d ms waiting for a response", expired.Milliseconds()))
		return nil, nil, wrote.Load(), withRequestURL(timeout, req.URL.String())
	}
	return nil, nil, wrote.Load(), err
}

// headerAcceptEncoding is the header a request asks for a compressed
// response with.
const headerAcceptEncoding = "Accept-Encoding"

// acceptedEncodings are the content codings a post accepts, unless its
// caller sets its own Accept-Encoding: those decodeBody undoes.
const acceptedEncodings = "gzip, deflate, x-gzip"

// hasHeader reports whether header holds name, in any case.
func hasHeader(header http.Header, name string) bool {
	for key := range header {
		if strings.EqualFold(key, name) {
			return true
		}
	}
	return false
}

// decodeBody undoes the content coding of resp's body: gzip, x-gzip and
// deflate (zlib-wrapped or raw), in any case, applied in the order the
// Content-Encoding header lists them. Any other coding, identity among them,
// is left as it is. A body that does not decode fails when it is read.
func decodeBody(resp *http.Response) *http.Response {
	var codings []string
	for _, value := range resp.Header.Values("Content-Encoding") {
		for _, coding := range strings.Split(value, ",") {
			codings = append(codings, strings.ToLower(strings.TrimSpace(coding)))
		}
	}
	source := &sourceReader{Reader: resp.Body}
	body := io.Reader(source)
	decoded := false
	for _, coding := range codings {
		switch coding {
		case "gzip", "x-gzip":
			body, decoded = &lazyReader{source: body, open: newGzipReader}, true
		case "deflate":
			body, decoded = &lazyReader{source: body, open: newDeflateReader}, true
		}
	}
	if !decoded {
		return resp
	}
	decodedResp := *resp
	decodedResp.Body = readCloser{Reader: &decodingReader{decoder: body, source: source,
		// A body with no declared length and no chunking ends with the
		// connection, so one cut off ends as cleanly as one complete
		closeDelimited: resp.ContentLength < 0 && len(resp.TransferEncoding) == 0}, Closer: resp.Body}
	decodedResp.ContentLength = -1
	return &decodedResp
}

// sourceReader reads a body as it arrives, before its content coding is
// undone, and notes whether reading it failed.
type sourceReader struct {
	io.Reader
	failed bool
}

// Read reads from the body, noting a failure other than its end.
func (s *sourceReader) Read(p []byte) (int, error) {
	n, err := s.Reader.Read(p)
	if err != nil && err != io.EOF {
		s.failed = true
	}
	return n, err
}

// decodingReader reads a body through the decoders of its content coding,
// and tells a body that arrived but does not decode, a bodyDecodeError, from
// one that failed to arrive. A body delimited by the close of its connection
// that ends before its coding does is taken as cut off, not corrupt: nothing
// but its coding can tell, since the close ends a cut-off body as cleanly as
// a complete one.
type decodingReader struct {
	decoder        io.Reader
	source         *sourceReader
	closeDelimited bool
}

// Read reads decoded bytes of the body.
func (d *decodingReader) Read(p []byte) (int, error) {
	n, err := d.decoder.Read(p)
	if err != nil && err != io.EOF && !d.source.failed && !(d.closeDelimited && errors.Is(err, io.ErrUnexpectedEOF)) {
		err = &bodyDecodeError{err: err}
	}
	return n, err
}

// bodyDecodeError is a body that arrived but whose content coding could not
// be undone: one that is not what its coding says, is corrupt, or, where
// its length was declared and met, ends before its coding does. The server
// would send the same body again, so the request is not re-sent for it.
type bodyDecodeError struct {
	err error
}

func (e *bodyDecodeError) Error() string { return e.err.Error() }

func (e *bodyDecodeError) Unwrap() error { return e.err }

// isBodyDecodeFailure reports whether err is a failure to undo a body's
// content coding, rather than a failure to read the body.
func isBodyDecodeFailure(err error) bool {
	var decodeErr *bodyDecodeError
	return errors.As(err, &decodeErr)
}

// lazyReader opens its reader on the first read, so that a decoder's header
// is read under the body timeout, and fails each read as opening it failed.
type lazyReader struct {
	source io.Reader
	open   func(io.Reader) (io.Reader, error)
	reader io.Reader
	err    error
}

// Read reads from the reader, opening it on source first.
func (l *lazyReader) Read(p []byte) (int, error) {
	if l.reader == nil && l.err == nil {
		l.reader, l.err = l.open(l.source)
	}
	if l.err != nil {
		return 0, l.err
	}
	return l.reader.Read(p)
}

// readCloser reads from one source and closes another.
type readCloser struct {
	io.Reader
	io.Closer
}

// newGzipReader reads a gzip body.
func newGzipReader(r io.Reader) (io.Reader, error) {
	return gzip.NewReader(r)
}

// newDeflateReader reads a deflate body: zlib-wrapped if it starts with a
// zlib header, as RFC 9110 has it, else raw deflate, as some servers send
// it.
func newDeflateReader(r io.Reader) (io.Reader, error) {
	buffered := bufio.NewReader(r)
	header, err := buffered.Peek(2)
	if err != nil && len(header) < 2 {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	if header[0]&0x0f == 8 && header[0]>>4 <= 7 && (uint16(header[0])<<8|uint16(header[1]))%31 == 0 {
		return zlib.NewReader(buffered)
	}
	return flate.NewReader(buffered), nil
}

// expiringConn is a connection that refuses to start a request once
// connectionTimeToLive has passed since it was made, and closes it. The
// refusal writes nothing, so the HTTP client sends the request again over a
// new connection. An idle connection the server has closed is dropped by
// the HTTP client as soon as that is seen.
type expiringConn struct {
	net.Conn
	expires time.Time
	// betweenRequests is set until a request starts being written, and again
	// once its response has started arriving.
	betweenRequests atomic.Bool
}

// errConnectionExpired is the refusal of an expired connection.
var errConnectionExpired = errors.New("connection past its time to live")

// expiring wraps a connection just made, or passes on the failure to make
// one.
func expiring(conn net.Conn, err error) (net.Conn, error) {
	if err != nil {
		return nil, err
	}
	c := &expiringConn{Conn: conn, expires: time.Now().Add(connectionTimeToLive)}
	c.betweenRequests.Store(true)
	return c, nil
}

// Write writes to the connection, unless it starts a request on a
// connection past its time to live.
func (c *expiringConn) Write(p []byte) (int, error) {
	if c.betweenRequests.Swap(false) && time.Now().After(c.expires) {
		c.Conn.Close()
		return 0, errConnectionExpired
	}
	return c.Conn.Write(p)
}

// Read reads from the connection.
func (c *expiringConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.betweenRequests.Store(true)
	}
	return n, err
}

// readAll reads a response's body, giving up when more of it takes longer
// than limit (0 for no limit) to arrive. It reports a body that stalled as
// errBodyTimedOut.
func readAll(a *attempt, resp *http.Response, limit time.Duration) ([]byte, error) {
	defer resp.Body.Close()
	timer := &stageTimer{cancel: a.cancel, cause: errBodyTimedOut}
	timer.start(limit)
	var body bytes.Buffer
	if resp.ContentLength > 0 {
		body.Grow(int(resp.ContentLength))
	}
	chunk := make([]byte, 64*1024)
	for {
		n, err := resp.Body.Read(chunk)
		if n > 0 {
			body.Write(chunk[:n])
			timer.start(limit)
		}
		if err == io.EOF {
			timer.stop()
			return body.Bytes(), nil
		}
		if err != nil {
			if timer.stop() > 0 {
				return nil, errBodyTimedOut
			}
			return nil, err
		}
	}
}

// readBody reads the response's body, even on an error status: it may say
// what went wrong. A failure part way through is not a connection failure:
// a body timeout or a body that ends early is a KindHTTP error, except that
// a connection broken off (a reset, say) is a KindExit error. Every failure
// carries shownURL, the request's URL.
func (t *transport) readBody(ctx context.Context, a *attempt, resp *http.Response, limit time.Duration,
	shownURL string) (_ *rawResponse, err error) {
	defer func() { err = withRequestURL(err, shownURL) }()
	defer a.cancel(nil)
	body, err := readAll(a, decodeBody(resp), limit)
	if err != nil {
		if ctx.Err() != nil {
			return nil, contextError(ctx, shownURL)
		}
		if err == errBodyTimedOut {
			timeout := NewError(KindConnection, fmt.Sprintf("Timed out after %d ms waiting for the response body from %s",
				limit.Milliseconds(), shownURL))
			timeout.URL = shownURL
			return nil, newErrorWithCause(KindHTTP, timeout.Error(), timeout)
		}
		// A connection the network or the server broke off (a reset, say):
		// a socket error, reported as an exit rather than a read failure
		var errno syscall.Errno
		if errors.As(err, &errno) {
			return nil, newErrorWithCause(KindExit, fmt.Sprintf("Failed to read response: %v", err), err)
		}
		return nil, newErrorWithCause(KindHTTP, fmt.Sprintf("Failed to read response: %v", err), err)
	}

	contentTypes := resp.Header.Values("Content-Type")
	raw := &rawResponse{
		status: resp.StatusCode,
		reason: reasonPhrase(resp),
		body:   body,
	}
	if len(contentTypes) > 0 {
		raw.contentType, raw.hasContentType = contentTypes[0], true
	}
	return raw, nil
}

// ping sends a GET with headers and returns the body as text, whatever the
// status. limit (0 for none) bounds each stage of the exchange (see get).
func (t *transport) ping(ctx context.Context, rawURL string, headers requestHeaders, limit time.Duration) (string, error) {
	resp, err := t.get(ctx, rawURL, headers, limit)
	if err != nil {
		return "", err
	}
	return strings.ToValidUTF8(string(resp.body), "\uFFFD"), nil
}

// get sends a GET with headers and returns the response, whatever its
// status. It goes through the health-check limits, and is sent even once
// the transport is closed. limit (0 for none) bounds the wait for a free
// connection, each address's connect and the TLS handshake (in place of the
// connect and request timeouts), the response and each wait for more of the
// body. Failing to get the response, or to read it, is a KindConnection
// error that says why in Go's words, and carries rawURL as its URL.
func (t *transport) get(ctx context.Context, rawURL string, headers requestHeaders, limit time.Duration) (_ *rawResponse, err error) {
	defer func() { err = withRequestURL(err, rawURL) }()
	ctx = withDialTimeout(ctx, limit)
	target, err := url.Parse(rawURL)
	if err != nil {
		return nil, NewError(KindHTTP, "Invalid URL: "+unwrapURLError(err).Error())
	}
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, NewError(KindHTTP, "Failed to build request: "+unwrapURLError(err).Error())
	}
	setRequestHeaders(req, headers)

	release, err := t.healthCheckLimits.acquire(ctx, target, limit, rawURL)
	if err != nil {
		return nil, err
	}
	defer release()
	a, resp, _, err := t.send(ctx, t.client, req, stageLimits{connect: limit, response: limit})
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return nil, contextError(ctx, rawURL)
		case KindOf(err) == KindConnection:
			return nil, err
		}
		return nil, newErrorWithCause(KindConnection, unwrapURLError(err).Error(), err)
	}
	defer a.cancel(nil)
	body, err := readAll(a, resp, limit)
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return nil, contextError(ctx, rawURL)
		case err == errBodyTimedOut:
			return nil, NewError(KindConnection, fmt.Sprintf("Timed out after %d ms waiting for the response body",
				limit.Milliseconds()))
		}
		return nil, newErrorWithCause(KindConnection, err.Error(), err)
	}
	return &rawResponse{status: resp.StatusCode, reason: reasonPhrase(resp), body: body}, nil
}

// setRequestHeaders puts headers on req as given, in this order: the
// caller's, the session ID, the HA synchronicity mode, then the
// authorization. Header names keep their case.
func setRequestHeaders(req *http.Request, headers requestHeaders) {
	for _, header := range headers.user {
		req.Header[header[0]] = []string{header[1]}
	}
	if headers.session != "" {
		req.Header[headerSession] = []string{headers.session}
	}
	if headers.haSyncMode != "" {
		req.Header[headerHASyncMode] = []string{headers.haSyncMode}
	}
	if headers.authorization != "" {
		req.Header[headerAuthorization] = []string{headers.authorization}
	}
}

// unwrapURLError returns what a *url.Error wraps, which net/http reports
// with the method and URL already in a message's context.
func unwrapURLError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return urlErr.Err
	}
	return err
}

// isTLSFailure reports whether a request failed because of TLS: a failed
// handshake or a rejected certificate. A certificate, trust or protocol failure
// is reported as a plain error rather than as a connection failure, so it is
// neither retried nor failed over: another attempt, or another cluster, would
// meet the same problem. A handshake the server cut off
// is the exception (see isHandshakeCutOff).
func isTLSFailure(err error) bool {
	var (
		handshakeErr    *tlsHandshakeError
		verifyErr       *trustStoreVerifyError
		certificateErr  *tls.CertificateVerificationError
		unknownIssuer   x509.UnknownAuthorityError
		hostnameErr     x509.HostnameError
		invalidErr      x509.CertificateInvalidError
		recordHeaderErr tls.RecordHeaderError
		alertErr        tls.AlertError
		opErr           *net.OpError
	)
	switch {
	case errors.As(err, &handshakeErr), errors.As(err, &verifyErr), errors.As(err, &certificateErr),
		errors.As(err, &unknownIssuer),
		errors.As(err, &hostnameErr), errors.As(err, &invalidErr), errors.As(err, &recordHeaderErr),
		errors.As(err, &alertErr):
		return true
	case errors.As(err, &opErr) && opErr.Op == "remote error":
		// An alert from the server, such as a rejected handshake
		return true
	}
	for current := err; current != nil; current = errors.Unwrap(current) {
		if strings.HasPrefix(current.Error(), "tls: ") {
			return true
		}
	}
	return false
}

// handshakeCutOffMessage matches the texts of a TLS handshake the server
// ended by closing or resetting the connection.
var handshakeCutOffMessage = regexp.MustCompile(`(?i)terminated the handshake|connection reset|broken pipe|` +
	`unexpected EOF|closed by remote host`)

// isHandshakeCutOff reports whether a TLS handshake failed because the server
// closed or reset the connection before it completed, as an overloaded or
// restarting server does, rather than over a certificate, trust or protocol
// problem. Nothing of the request was written, so it is a connection that
// could not be made: re-sent to the same server within the budget, then
// failed over. A certificate problem anywhere in the chain is never a cut
// off; neither is an alert the server sent, or a reply that is not TLS at
// all, such as a plain-HTTP server's.
func isHandshakeCutOff(err error) bool {
	var (
		handshakeErr   *tlsHandshakeError
		verifyErr      *trustStoreVerifyError
		certificateErr *tls.CertificateVerificationError
		unknownIssuer  x509.UnknownAuthorityError
		hostnameErr    x509.HostnameError
		invalidErr     x509.CertificateInvalidError
	)
	if !errors.As(err, &handshakeErr) {
		return false
	}
	if errors.As(err, &verifyErr) || errors.As(err, &certificateErr) || errors.As(err, &unknownIssuer) ||
		errors.As(err, &hostnameErr) || errors.As(err, &invalidErr) {
		return false
	}
	cause := handshakeErr.err
	return errors.Is(cause, io.EOF) || errors.Is(cause, io.ErrUnexpectedEOF) || errors.Is(cause, syscall.ECONNRESET) ||
		errors.Is(cause, syscall.ECONNABORTED) || errors.Is(cause, syscall.EPIPE) ||
		handshakeCutOffMessage.MatchString(cause.Error())
}

// sslErrorFixes is the advice that ends the SSL error message.
const sslErrorFixes = ">.  To fix, either:\n" +
	"* Specify a trust store containing the server's certificate or a CA cert in the server's certificate path\n" +
	"* Skip the certificate check using the bypassSslCertCheck option\n" +
	"  Examples:  https://docs.kinetica.com/content/api/concepts/#https-without-certificate-validation"

// sslErrorMessage returns the message reported for a TLS failure reaching
// rawURL: a certificate not for the server's name, one from no trusted
// issuer, or any other failure, each followed by sslErrorFixes.
func sslErrorMessage(rawURL string, err error) string {
	var (
		hostnameErr   x509.HostnameError
		unknownIssuer x509.UnknownAuthorityError
		reason        string
	)
	switch {
	case errors.As(err, &hostnameErr):
		reason = "Server SSL certificate not found in specified trust store."
	case errors.As(err, &unknownIssuer):
		reason = "No trust store was specified, but server requires SSL certificate validation."
	default:
		reason = "Error: " + unwrapURLError(err).Error()
	}
	return fmt.Sprintf("Encountered SSL error when trying to connect to server at %s.  <%s%s", rawURL, reason, sslErrorFixes)
}
