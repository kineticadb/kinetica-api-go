package kinetica

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
)

// Kinetica is a connection to a Kinetica database.
//
// It discovers the clusters of an HA ring and the worker ranks of each,
// fails over between the clusters, fails back to the primary, and routes
// multi-head operations. It is safe for concurrent use. Call Close when done
// with it, to stop its background work and release its idle connections.
type Kinetica struct {
	// connectionState holds all of the connection's state behind one
	// pointer, so that a copy of a Kinetica, such as the deprecated by-value
	// ExecuteSQLStructWithOpts and GetRecordsStructWithOpts take, shares that
	// state instead of copying its locks, atomics and caches.
	*connectionState
}

// connectionState is the state of a Kinetica, which every copy of it shares.
type connectionState struct {
	// url is the first URL given at construction, without a trailing "/".
	// Failover does not change it; GetURL gives the cluster in use.
	url string
	// options is the connection's own copy of the options it was created
	// with; the primary URL it identifies is written back here, under mu.
	options        *KineticaOptions
	transport      *transport
	tracer         trace.Tracer
	kineticaLogger *zap.Logger

	// headers are sent with every request, and shared with the fail-back
	// poller.
	headers *headerState
	// session is the connection's session for SQL #name temp tables, whose
	// ID every request carries, and which Close drops once it has been used.
	session *session
	// username and password are the credentials requests authenticate with,
	// from the options or from a Basic Authorization header among them.
	username      string
	password      string
	clientName    string
	clientVersion string
	hostnameRegex *hostnameRegex
	useSnappy     bool
	// didSnappyCompressionSizeWarning records whether a payload too large
	// for Snappy has been warned about; later ones are logged at debug.
	didSnappyCompressionSizeWarning atomic.Bool
	disableFailover                 bool
	// disableAutoDiscovery may be turned on by the connection itself, when it
	// falls back to using the given URLs as they are.
	disableAutoDiscovery            atomic.Bool
	hostManagerPort                 int
	initialConnectionAttemptTimeout time.Duration
	haFailoverOrder                 HAFailoverOrder
	failbackPollingInterval         time.Duration
	traceHTTP                       bool
	// serverVersion is the version of the server connected to, read when the
	// connection is made.
	serverVersion *KineticaVersion

	// mu guards the HA ring: hostAddresses, primaryURLHostname,
	// haURLIndices, the cluster pointer, switch count and move count, and
	// the primary URL in options. It is never held across network I/O.
	mu                         sync.RWMutex
	hostAddresses              []*ClusterAddressInfo
	primaryURLHostname         string
	haURLIndices               []int
	currentClusterIndexPointer int
	numClusterSwitches         int
	// clusterMoves counts every move of the cluster pointer: each step of a
	// failover's walk, its reset to the primary, and each fail-back. It is
	// kept apart from numClusterSwitches, which a fail-back leaves alone for
	// switchURL's arithmetic, so that a multi-head object can tell from it
	// that the connection moved, and how (see clusterPosition).
	clusterMoves int

	// switchLock serializes cluster switches: switchURL holds it while it
	// reads and advances the cluster index. It is held across the health
	// check of each candidate cluster, so it is a channel a caller can stop
	// waiting on.
	switchLock chan struct{}
	// probeLock serializes multi-head probes.
	// It is not switchLock, which would block failover for the length of a
	// probe's network I/O.
	probeLock chan struct{}

	// failbackMu guards failbackPoller, the fail-back poller started by the
	// last failover off the primary, which switches the connection back
	// itself (see failBackToPrimaryCluster).
	failbackMu     sync.Mutex
	failbackPoller *failbackPoller

	// lifetime is cancelled by Close, stopping the connection's background
	// work.
	lifetime       context.Context
	cancelLifetime context.CancelFunc
	closeOnce      sync.Once

	// knownTypes maps type IDs to the *Type their records are decoded by
	// (see known_types.go). Its zero value is empty.
	knownTypes sync.Map
}

// Connect creates a connection to Kinetica, in these steps:
//
//   - Each of urls may hold several comma-separated URLs, of the head node or
//     worker ranks of any number of clusters.
//   - The clusters of the HA ring and their worker ranks are discovered,
//     unless auto-discovery is disabled; a failed attempt is retried for up
//     to the initial connection attempt timeout.
//   - A first cluster that is not usable (down, or draining its HA queue) is
//     failed over from, then the server version is read from the cluster
//     selected.
//
// Any failure fails the connection: an invalid URL, an unreadable trust
// store, an invalid hostname regex or HA synchronicity header, and a server
// that cannot be reached ("Connectivity check for <url> failed: ..."). nil
// options means NewKineticaOptions().
//
// ctx bounds the construction only; the connection lives until Close.
func Connect(ctx context.Context, urls []string, options *KineticaOptions) (*Kinetica, error) {
	tracer := otel.GetTracerProvider().Tracer("kinetica-api-go")
	ctx, span := tracer.Start(ctx, "Connect()")
	defer span.End()

	kinetica, err := connect(ctx, urls, options)
	if err == nil {
		err = kinetica.checkConnectivity(ctx)
	}
	if err != nil {
		if kinetica != nil {
			kinetica.Close()
		}
		span.RecordError(err)
		return nil, err
	}
	return kinetica, nil
}

// New creates a client for the given URL with default options.
//
// Deprecated: use Connect, which reports a connection that cannot be made.
// New never fails: it logs the failure and returns a client, which may not
// work.
func New(ctx context.Context, url string) *Kinetica {
	return NewWithOptions(ctx, url, &KineticaOptions{LogConfigFile: defaultLogConfigFile})
}

// NewWithOptions creates a client for the given URL, which may hold several
// comma-separated URLs, with the given options.
//
// Deprecated: use Connect, which reports a connection that cannot be made.
// NewWithOptions never fails: it logs the failure and returns a client, which
// may not work.
func NewWithOptions(ctx context.Context, url string, options *KineticaOptions) *Kinetica {
	return connectOrLog(ctx, "NewWithOptions()", []string{url}, options)
}

// NewWithMultipleURLs creates a client for the given URLs, for an HA ring
// whose head nodes are known, with the given options.
//
// Deprecated: use Connect, which reports a connection that cannot be made.
// NewWithMultipleURLs never fails, and never panics: it logs the failure and
// returns a client, which may not work.
func NewWithMultipleURLs(ctx context.Context, urls []string, options *KineticaOptions) *Kinetica {
	return connectOrLog(ctx, "NewWithMultipleURLs()", urls, options)
}

// connectOrLog runs Connect for the deprecated constructors: a connection
// that cannot be made is logged, and a client is returned anyway, as those
// constructors always have.
func connectOrLog(ctx context.Context, spanName string, urls []string, options *KineticaOptions) *Kinetica {
	tracer := otel.GetTracerProvider().Tracer("kinetica-api-go")
	ctx, span := tracer.Start(ctx, spanName)
	defer span.End()

	kinetica, err := connect(ctx, urls, options)
	if err == nil {
		err = kinetica.checkConnectivity(ctx)
	}
	if err == nil {
		return kinetica
	}
	span.RecordError(err)
	if kinetica == nil {
		kinetica = newFallbackClient(urls, options)
	}
	kinetica.log().Sugar().Warnf("Failed to process URLs during initialization: %v", err)
	return kinetica
}

// newClient builds a client from the options, without contacting any server:
// its logger, its transport (with its trust store), its headers and its
// hostname regex. A lenient build carries on past an invalid setting with the
// default, and returns the first failure with the client.
func newClient(options *KineticaOptions, lenient bool) (*Kinetica, error) {
	if options == nil {
		options = NewKineticaOptions()
	}
	opts := options.clone()
	logger := loggerFor(opts)
	var failure error
	fail := func(err error) error {
		if failure == nil {
			failure = err
		}
		if lenient {
			return nil
		}
		return err
	}

	// Out-of-range option values, which the setters cannot refuse
	if err := opts.validate(); err != nil {
		if err := fail(err); err != nil {
			return nil, err
		}
	}

	// The HTTP transport. A trust store named but unreadable fails the
	// connection's creation.
	requestTimeout, err := parseTimeout(opts.Timeout)
	if err != nil && !errors.Is(err, errNegativeTimeout) {
		if err := fail(NewError(KindConfig, fmt.Sprintf("Invalid timeout '%s': %v", opts.Timeout, err))); err != nil {
			return nil, err
		}
	}
	config := transportConfigFromOptions(opts, requestTimeout)
	store, err := trustStoreFromOptions(opts, logger)
	if err != nil {
		if err := fail(err); err != nil {
			return nil, err
		}
	}
	config.trustStore = store

	// The headers, set before any call is made: the caller's, whose Basic
	// credentials are taken, less the protected ones, plus the
	// X-Kinetica-Client identification. The User-Agent is the caller's, if
	// given, or else the HTTP client's own. An X-Kinetica-Group header gives
	// the HA synchronicity mode the connection starts with, which is kept and
	// sent as its wire value.
	httpHeaders := maps.Clone(opts.httpHeaders)
	if httpHeaders == nil {
		httpHeaders = map[string]string{}
	}
	username, password, err := credentialsFromHTTPHeaders(httpHeaders, opts.Username, opts.Password)
	if err != nil {
		if err := fail(err); err != nil {
			return nil, err
		}
		username, password = opts.Username, opts.Password
	}
	authorization := authorizationHeader(opts.oauthToken, username, password)
	haSyncMode := HASyncModeDefault
	if value, ok := headerValue(httpHeaders, headerHASyncMode); ok {
		mode, err := haSyncModeFromHeader(value)
		if err != nil {
			if err := fail(err); err != nil {
				return nil, err
			}
		}
		haSyncMode = mode
	}
	for name := range httpHeaders {
		if isProtectedHeader(name) {
			delete(httpHeaders, name)
		}
	}
	httpHeaders[headerClient] = buildClientHeader(opts.clientName, opts.clientVersion)

	regex, err := compileHostnameRegex(opts.hostnameRegex)
	if err != nil {
		if err := fail(err); err != nil {
			return nil, err
		}
	}

	// The connection's own session for SQL #name temp tables, unless the
	// caller names one to share
	session := newSession(opts.sessionID, config, logger)

	lifetime, cancel := context.WithCancel(context.Background())
	kinetica := &Kinetica{connectionState: &connectionState{
		options:                         opts,
		transport:                       newTransport(config, logger),
		tracer:                          otel.GetTracerProvider().Tracer("kinetica-api-go"),
		kineticaLogger:                  logger,
		headers:                         newHeaderState(authorization, session.id, httpHeaders, haSyncMode),
		session:                         session,
		username:                        username,
		password:                        password,
		clientName:                      opts.clientName,
		clientVersion:                   opts.clientVersion,
		hostnameRegex:                   regex,
		useSnappy:                       opts.UseSnappy,
		disableFailover:                 opts.disableFailover,
		hostManagerPort:                 opts.GetHostManagerPort(),
		initialConnectionAttemptTimeout: opts.initialConnectionAttemptTimeout,
		haFailoverOrder:                 opts.haFailoverOrder,
		failbackPollingInterval:         opts.GetFailbackPollingInterval(),
		traceHTTP:                       opts.TraceHTTP,
		primaryURLHostname:              opts.primaryURL,
		switchLock:                      make(chan struct{}, 1),
		probeLock:                       make(chan struct{}, 1),
		lifetime:                        lifetime,
		cancelLifetime:                  cancel,
	}}
	kinetica.disableAutoDiscovery.Store(opts.disableAutoDiscovery)
	return kinetica, failure
}

// newFallbackClient returns the client the deprecated constructors hand back
// when no connection could be made: built leniently, with each URL that
// parses registered as it is, head-node only.
func newFallbackClient(urls []string, options *KineticaOptions) *Kinetica {
	kinetica, _ := newClient(options, true)
	kinetica.disableAutoDiscovery.Store(true)
	for _, list := range urls {
		for _, text := range splitDroppingTrailingEmpty(list, ",") {
			u, err := parseGivenURL(text)
			if err != nil {
				continue
			}
			if kinetica.url == "" {
				kinetica.url = strings.TrimSuffix(u.String(), "/")
			}
			if cluster, err := NewClusterAddressInfoWithHostManagerPort(u, kinetica.hostManagerPort); err == nil {
				kinetica.hostAddresses = append(kinetica.hostAddresses, cluster)
			}
		}
	}
	kinetica.randomizeURLs()
	return kinetica
}

// connect builds the client and processes its URLs, without the connectivity
// check Connect then runs. Once the client is built, it is returned even when
// processing its URLs fails.
func connect(ctx context.Context, urls []string, options *KineticaOptions) (*Kinetica, error) {
	if options == nil {
		options = NewKineticaOptions()
	}
	log := loggerFor(options).Sugar()
	log.Debugf("Initializing Kinetica client with %d URL(s)", len(urls))
	log.Debugf("URLs: %v", urls)
	// The passwords and the OAuth token masked
	log.Debugf("Options: %s", options)

	if len(urls) == 0 {
		message := "Must provide at least one URL; gave none!"
		log.Error(message)
		return nil, NewError(KindAPI, message)
	}

	// Parse the URLs, each a comma-separated list; one that does not parse
	// fails the connection with parseGivenURL's message
	var parsedURLs []*url.URL
	for _, list := range urls {
		for _, text := range splitDroppingTrailingEmpty(list, ",") {
			u, err := parseGivenURL(text)
			if err != nil {
				log.Error(err.Error())
				return nil, newErrorWithCause(KindAPI, err.Error(), err)
			}
			parsedURLs = append(parsedURLs, u)
		}
	}

	kinetica, err := newClient(options, false)
	if err != nil {
		return nil, err
	}
	kinetica.url = strings.TrimSuffix(parsedURLs[0].String(), "/")

	if err := kinetica.processURLs(ctx, parsedURLs); err != nil {
		return kinetica, err
	}

	log.Debugf("Kinetica client initialized successfully, connected to %s", kinetica.url)
	hostAddresses := kinetica.GetHostAddresses()
	if len(hostAddresses) == 0 {
		log.Debug("No cluster address info gathered (single-node or discovery disabled)")
	} else {
		log.Debugf("Discovered %d cluster(s):", len(hostAddresses))
		for i, cluster := range hostAddresses {
			log.Debugf("  Cluster %d: %s", i, cluster)
		}
	}
	return kinetica, nil
}

// checkConnectivity verifies the connection when it is created, after it has
// processed the URLs.
//
// With failover and auto-discovery on, a first cluster that is not usable
// (down, or draining its HA queue) is failed over from, by the same test
// runtime failover uses. Then the system properties are read from the
// cluster selected and the server version recorded. Any failure fails the
// construction: "Connectivity check for <url> failed: ...".
func (kinetica *Kinetica) checkConnectivity(ctx context.Context) error {
	version, err := func() (KineticaVersion, error) {
		current := kinetica.getURL()
		if current == nil {
			return KineticaVersion{}, NewError(KindConnection, "No URL available")
		}
		if !kinetica.disableFailover && kinetica.IsAutoDiscoveryEnabled() && !kinetica.isClusterUsable(ctx, current, false) {
			kinetica.log().Sugar().Debugf("Initially selected cluster <%s> is not usable (down or draining); failing over", current)
			if _, err := kinetica.switchURL(ctx, current, kinetica.GetNumClusterSwitches()); err != nil {
				return KineticaVersion{}, err
			}
		}

		current = kinetica.getURL()
		if current == nil {
			return KineticaVersion{}, NewError(KindConnection, "No URL available")
		}
		properties, err := kinetica.getSystemPropertiesAtURL(ctx, current)
		if err != nil {
			return KineticaVersion{}, err
		}
		return parseServerVersion(properties)
	}()
	if err != nil {
		return NewCausedError(fmt.Sprintf("Connectivity check for <%s> failed: %s", kinetica.GetURL(), ErrorMessage(err)), err)
	}
	kinetica.serverVersion = &version
	return nil
}

// Close drops the SQL #name temp tables the connection created, if any, then
// stops the connection's background work, the fail-back poller among it, and
// closes its idle connections.
//
// The temp tables are dropped with /drop/session, through failover as any
// request, once a response has reported the connection's session used; a
// failure is logged, not returned. A connection that is never closed has
// them dropped when it is garbage collected, on a best-effort basis. A
// session given by KineticaOptions.SetSessionID is not dropped: the caller
// drops it with DropSession.
//
// A closed connection cannot be used: every request then fails, as a
// connection error ("Connection pool shut down"), after trying the other
// clusters of the ring as any connection failure does. A ping (Ping,
// IsKineticaRunning) still goes out. Close is safe to call more than once.
func (kinetica *Kinetica) Close() error {
	kinetica.closeOnce.Do(func() {
		kinetica.dropSession(context.Background())
		kinetica.cancelLifetime()
		kinetica.failbackMu.Lock()
		poller := kinetica.failbackPoller
		kinetica.failbackPoller = nil
		kinetica.failbackMu.Unlock()
		if poller != nil {
			poller.stop()
		}
		kinetica.transport.close()
	})
	return nil
}

// ==================== URL processing ====================

// processURLs processes the given URLs, which may name the head node or
// worker ranks of any number of clusters, into the ring of clusters this
// connection uses.
//
// A failed attempt is retried for up to the initial connection attempt
// timeout, waiting a minute and then twice as long each time; with a timeout
// of 0 auto-discovery is disabled instead and the URLs used as given. When
// the hostname regex matches nothing the server advertises but does match
// some of the URLs given, those are used directly, head-node only. An
// unauthorized failure is never retried, and neither is one of a context that
// has ended.
func (kinetica *Kinetica) processURLs(ctx context.Context, urls []*url.URL) error {
	log := kinetica.log().Sugar()
	// The very first time we sleep, if at all, will be for one minute
	reattemptWaitInterval := time.Minute
	startTime := time.Now()

	for keepTrying := true; keepTrying; {
		log.Debugf("Attempting to parse the user-given URLs: %s", urlList(urls))
		discoveryWasDisabled := !kinetica.IsAutoDiscoveryEnabled()
		err := kinetica.processClusterInformationForAllURLs(ctx, urls)
		if err == nil {
			log.Debugf("Processed the cluster URLs successfully: %v", kinetica.GetHostAddresses())
			return nil
		}
		if ctx.Err() != nil {
			return err
		}

		switch KindOf(err) {
		case KindHostnameRegexFailure:
			acceptedURLs := urlsAcceptedByHostnameRegex(urls, kinetica.hostnameRegex)
			pattern := ""
			if kinetica.hostnameRegex != nil {
				pattern = kinetica.hostnameRegex.pattern
			}
			if len(acceptedURLs) == 0 {
				return NewError(KindAPI, fmt.Sprintf("Could not connect to any working Kinetica server due to "+
					"hostname regex mismatch (given URLs: %s): the pattern <%s> matches no address the server "+
					"advertises and none of the given URLs either; %s", urlList(urls), pattern, ErrorMessage(err)))
			}
			// The regex eliminates every address the server advertises but
			// matches a URL given: fall back to degraded mode.
			log.Warnf("Disabling auto-discovery & multi-head operations for this connection: the hostname regex "+
				"<%s> matches no address the server advertises, but does match %s, which will be used directly; %s",
				pattern, urlList(acceptedURLs), ErrorMessage(err))
			kinetica.disableAutoDiscovery.Store(true)
			return kinetica.processClusterInformationForAllURLs(ctx, acceptedURLs)
		case KindUnauthorized:
			log.Error("Got Unauthorized while communicating to server, cannot proceed ..")
			return err
		}

		log.Debugf("Attempt at parsing URLs failed: %v", err)

		if kinetica.initialConnectionAttemptTimeout == 0 {
			// Discovery off, the URLs are registered as they are; that
			// failing too is not retried.
			if discoveryWasDisabled {
				return err
			}
			log.Warnf("Disabling auto-discovery & multi-head operations for this connection (no retry: the "+
				"initial connection attempt timeout is 0): %v", err)
			kinetica.disableAutoDiscovery.Store(true)
			continue
		}

		// The check comes before the sleep and the sleep is not capped at
		// the time left, so the first wait alone is a minute and the last
		// can run past the timeout.
		keepTrying = time.Since(startTime) <= kinetica.initialConnectionAttemptTimeout
		log.Debugf("Keep trying to parse URLs?: %t", keepTrying)
		if keepTrying {
			minutes := int64(reattemptWaitInterval / time.Minute)
			log.Warnf("Attempt at parsing user given URLs %s failed; waiting for %d minute(s) before retrying",
				urlList(urls), minutes)
			log.Debugf("Sleeping for %d minutes before trying again", minutes)
			timer := time.NewTimer(reattemptWaitInterval)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return contextError(ctx, urlList(urls))
			}
			// The next time, we will sleep for twice as long
			reattemptWaitInterval *= 2
		}
	}

	// Out of time: carry on with whatever clusters the last attempt
	// registered, and fail only if there are none.
	if kinetica.GetHARingSize() == 0 {
		log.Debug("No cluster found!")
		return NewError(KindAPI, "Could not connect to any working Kinetica server! Given URLs: "+urlList(urls))
	}
	return nil
}

// processClusterInformationForAllURLs processes the given URLs, which may
// name the head node or worker ranks of any number of clusters, into this
// connection's ring of clusters.
//
// Each cluster is registered as it is found, so an attempt that fails part
// way leaves the clusters found before the failure. Clusters that are down,
// or whose properties cannot be read, are registered with just their URL.
// A user-given URL that is not the head rank address its cluster
// advertises is checked against every candidate for that address: if one
// answers, the cluster is reached at the given URL with multi-head; if none
// does, at the given URL with no multi-head. The HA ring head nodes each
// cluster advertises are added to the URLs to process.
func (kinetica *Kinetica) processClusterInformationForAllURLs(ctx context.Context, urls []*url.URL) error {
	log := kinetica.log().Sugar()
	kinetica.mu.Lock()
	kinetica.hostAddresses = nil
	primaryURLText := kinetica.options.primaryURL
	kinetica.primaryURLHostname = primaryURLText
	kinetica.mu.Unlock()

	// De-duplicate the URLs, keeping their order, into a queue that the HA
	// ring addresses found along the way are added to. Two URLs naming the
	// same address under different host names are the same (see urlsEqual).
	var queue []*url.URL
	for _, u := range urls {
		if !containsURL(ctx, queue, u) {
			queue = append(queue, u)
		}
	}

	// If a fully qualified URL is given for the primary URL, process that
	// too; its host name is kept either way. Text that parseGivenURL
	// refuses, such as "localhost:9191" (no protocol it knows), is taken for
	// a host name.
	if primaryURLText != "" {
		if primaryURL, err := parseGivenURL(primaryURLText); err == nil {
			if !containsURL(ctx, queue, primaryURL) {
				log.Debug("Primary URL not in user-given URLs; adding it")
				queue = append(queue, primaryURL)
			}
			kinetica.mu.Lock()
			kinetica.primaryURLHostname = primaryURL.Hostname()
			kinetica.mu.Unlock()
		}
	}
	log.Debugf("Consolidated list of %d URLs to process: %s", len(queue), urlList(queue))

	// API-discovered URLs are stored even if no server can be reached at
	// them (it might be temporarily down)
	numUserGivenURLs := len(queue)
	numProcessedURLs := 0
	isUserGivenURL := true
	// Whether all the user-given URLs belong to the same cluster, for the
	// purpose of choosing a primary
	var clusterIndicesOfUserGivenURLs []int
	which := func() string {
		if isUserGivenURL {
			return "user-given"
		}
		return "server-known"
	}

	for len(queue) > 0 {
		u := queue[0]
		queue = queue[1:]
		if numProcessedURLs >= numUserGivenURLs {
			isUserGivenURL = false
		}
		numProcessedURLs++
		log.Debugf("Processing %s URL: %s; remaining %d URL(s): %s", which(), u, len(queue), urlList(queue))

		// Skip this URL if its host is in any already registered cluster
		if index := kinetica.indexOfClusterContainingNode(u.Hostname()); index >= 0 {
			if isUserGivenURL {
				log.Debugf("Skipping URL %s (already found); adding index %d to user-given processed cluster list", u, index)
				clusterIndicesOfUserGivenURLs = append(clusterIndicesOfUserGivenURLs, index)
			} else {
				log.Debugf("Skipping URL %s (already found)", u)
			}
			continue
		}

		// Skip auto-discovery of cluster information if the user says so
		if !kinetica.IsAutoDiscoveryEnabled() {
			index := kinetica.GetHARingSize()
			if isUserGivenURL {
				log.Debugf("Skipping connect verification of user-given URL %s (auto-discovery disabled); "+
					"adding index %d to user-given processed cluster list", u, index)
				clusterIndicesOfUserGivenURLs = append(clusterIndicesOfUserGivenURLs, index)
			} else {
				log.Debugf("Skipping connect verification of server-known URL %s (auto-discovery disabled)", u)
			}
			cluster, err := NewClusterAddressInfoWithHostManagerPort(u, kinetica.hostManagerPort)
			if err != nil {
				return err
			}
			log.Debugf("Added cluster: %s", cluster)
			kinetica.registerCluster(cluster)
			continue
		}

		// A cluster that is not running is registered anyway, with its HA
		// status; whether it could come up later is not known.
		isRunning, haStatus, err := kinetica.getSystemRunningStatus(ctx, u, false)
		if err != nil {
			return err
		}
		if !isRunning {
			cluster, err := NewClusterAddressInfoWithHostManagerPort(u, kinetica.hostManagerPort)
			if err != nil {
				return err
			}
			cluster.setHAStatus(haStatus)
			kinetica.registerCluster(cluster)
			log.Debugf("Added non-running cluster with %s URL: %s (haStatus=%s)", which(), u, nullable(haStatus))
			continue
		}

		// Get the cluster's system properties; if that fails, skip to the
		// next URL, registering a server-known one anyway
		systemProperties, err := kinetica.getSystemPropertiesAtURL(ctx, u)
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			if isUserGivenURL {
				log.Debugf("Skipping failed system properties lookup user-given URL: %s", u)
			} else {
				cluster, err := NewClusterAddressInfoWithHostManagerPort(u, kinetica.hostManagerPort)
				if err != nil {
					return err
				}
				log.Debugf("Added failed system properties lookup cluster with server-known URL: %s", cluster)
				kinetica.registerCluster(cluster)
			}
			continue
		}

		// This could fail on a hostname regex mismatch
		cluster, err := kinetica.createClusterAddressInfo(ctx, u, systemProperties)
		if err != nil {
			return err
		}
		cluster.setHAStatus(haStatus)

		// For a user-given URL, verify connectivity to its cluster at that
		// cluster's own head rank address. The two are compared by
		// urlsEqual, which resolves host names: that decides which of them
		// the connection is made through.
		if isUserGivenURL {
			clusterHeadNodeURL := cluster.activeHeadNodeURL
			if !urlsEqual(ctx, u, clusterHeadNodeURL) {
				// Try every server-advertised address for the head rank; if
				// none answers, use the given URL head-node-only.
				reachableHeadNodeURL := kinetica.resolveReachableHeadNodeURL(ctx, systemProperties, clusterHeadNodeURL,
					isLocalAddress(ctx, u.Hostname()))
				if reachableHeadNodeURL == nil {
					if ctx.Err() != nil {
						return contextError(ctx, u.String())
					}
					// Recorded, not announced, until a connection is
					// attempted to this cluster.
					log.Debugf("Multi-head operations unavailable for the cluster reached via <%s>: reachable "+
						"with the user-given URL but not with its server-known URL <%s>", u, clusterHeadNodeURL)

					// Record the lost capability against this cluster only,
					// keyed on the URL that does work. The record still knows
					// every host the cluster's properties name, those not
					// reachable from here included, so that a ring peer naming
					// the cluster by its advertised address finds this record
					// rather than adding the cluster a second time.
					degraded, err := NewClusterAddressInfoWithHostManagerPort(u, kinetica.hostManagerPort)
					if err != nil {
						return err
					}
					for hostName := range cluster.hostNames {
						degraded.hostNames[hostName] = struct{}{}
					}
					degraded.isPrimaryCluster = cluster.isPrimaryCluster
					degraded.setHAStatus(haStatus)
					degraded.SetMultiHeadAvailable(false)
					clusterIndicesOfUserGivenURLs = append(clusterIndicesOfUserGivenURLs, kinetica.GetHARingSize())
					kinetica.registerCluster(degraded)

					// Only multi-head is lost: the properties arrived through
					// the given URL and name the cluster's HA ring peers,
					// which are queued as for any other cluster.
					if queue, err = kinetica.queueHARingHeadNodes(ctx, queue, systemProperties); err != nil {
						return err
					}
					continue
				}

				// A head rank answered, so the cluster's advertised address
				// space is reachable and multi-head is viable. That is all the
				// probe establishes: not that what answered is this cluster,
				// as an address that resolves elsewhere from here (loopback, a
				// container bridge present on every host, a name in two
				// namespaces) reaches a different Kinetica that answers
				// exactly as this one would. So the connection stays on the
				// URL the caller gave, the only address with an authority
				// behind it: the caller asserted it, and the cluster's own
				// properties arrived through it.
				if !sameURL(reachableHeadNodeURL, clusterHeadNodeURL) {
					log.Debugf("Head rank did not answer at its preferred address <%s> but did at <%s>; multi-head "+
						"stays enabled and the connection continues through the user-given URL <%s>",
						clusterHeadNodeURL, reachableHeadNodeURL, u)
				}
				hostManagerURL, err := kinetica.buildHostManagerURL(u, getIsHTTPDEnabled(systemProperties), systemProperties)
				if err != nil {
					return err
				}
				cluster.activeHeadNodeURL = u
				cluster.hostManagerURL = hostManagerURL
				log.Debugf("Verified connectivity with user-given URL %s at server-known URL %s; adding index %d to "+
					"user-given processed cluster list", u, cluster.activeHeadNodeURL, kinetica.GetHARingSize())
			}
			clusterIndicesOfUserGivenURLs = append(clusterIndicesOfUserGivenURLs, kinetica.GetHARingSize())
		}

		log.Debugf("Added URL %s -> cluster %s", u, cluster)
		kinetica.registerCluster(cluster)

		if queue, err = kinetica.queueHARingHeadNodes(ctx, queue, systemProperties); err != nil {
			return err
		}
	}

	// Check that we have got at least one working URL
	if kinetica.GetHARingSize() == 0 {
		log.Errorf("No clusters found at user given URLs %s!", urlList(urls))
		return NewError(KindAPI, "Could not connect to any working Kinetica server, given URLs: "+urlList(urls))
	}

	kinetica.selectPrimaryCluster(clusterIndicesOfUserGivenURLs)

	// Order the clusters for failover, the primary first
	kinetica.randomizeURLs()

	// Announce a degraded connection once, and only for the cluster the
	// connection is going to talk to; a failover onto one is announced when
	// it happens.
	kinetica.mu.RLock()
	if active := kinetica.currentClusterLocked(); active != nil && !active.probeOwed && !active.IsMultiHeadAvailable() {
		log.Warnf("Multi-head operations unavailable for the cluster being connected to <%s>: its worker "+
			"addresses are not reachable from this client. Operations will use the head node only.",
			active.activeHeadNodeURL)
	}
	kinetica.mu.RUnlock()
	return nil
}

// selectPrimaryCluster sets the primary cluster and head node, flags the
// primary cluster as such, and moves it to the front of the ring.
func (kinetica *Kinetica) selectPrimaryCluster(clusterIndicesOfUserGivenURLs []int) {
	log := kinetica.log().Sugar()
	kinetica.mu.Lock()
	defer kinetica.mu.Unlock()

	if len(kinetica.hostAddresses) == 1 {
		kinetica.hostAddresses[0].isPrimaryCluster = true
		newPrimaryURL := kinetica.hostAddresses[0].activeHeadNodeURL
		kinetica.primaryURLHostname = newPrimaryURL.Hostname()
		log.Debugf("Updated primary URL %s -> %s for single-cluster connection", kinetica.options.primaryURL, newPrimaryURL)
		kinetica.options.primaryURL = newPrimaryURL.String()
	} else if kinetica.primaryURLHostname == "" {
		// With no primary given, if all the user-given URLs belong to a
		// single cluster, that is the primary
		distinct := map[int]struct{}{}
		for _, index := range clusterIndicesOfUserGivenURLs {
			distinct[index] = struct{}{}
		}
		if len(distinct) == 1 {
			newPrimaryURL := kinetica.hostAddresses[clusterIndicesOfUserGivenURLs[0]].activeHeadNodeURL
			kinetica.primaryURLHostname = newPrimaryURL.Hostname()
			log.Debugf("Updated primary host name %s -> %s for multi-cluster connection", kinetica.options.primaryURL, newPrimaryURL)
			kinetica.options.primaryURL = newPrimaryURL.String()
		} else {
			log.Debug("Could not update primary host name for multi-cluster connection, as user-given URLs belong " +
				"to different clusters")
		}
	}

	// Flag the primary cluster as such and ensure it is the first one
	primaryHostname := kinetica.primaryURLHostname
	if primaryHostname == "" {
		return
	}
	primaryIndex := indexOfClusterContainingNode(kinetica.hostAddresses, primaryHostname)
	log.Debugf("Checking if the primary cluster is in the ring; index: %d", primaryIndex)
	if primaryIndex < 0 {
		log.Debugf("Designated primary cluster with host %s not found in cluster list.", primaryHostname)
		return
	}
	log.Debug("Setting that cluster as primary")
	kinetica.hostAddresses[primaryIndex].isPrimaryCluster = true
	if primaryIndex > 0 {
		log.Debug("Moving primary cluster to the front of the list")
		primary := kinetica.hostAddresses[primaryIndex]
		kinetica.hostAddresses = append(kinetica.hostAddresses[:primaryIndex], kinetica.hostAddresses[primaryIndex+1:]...)
		kinetica.hostAddresses = append([]*ClusterAddressInfo{primary}, kinetica.hostAddresses...)
	}
}

// queueHARingHeadNodes returns queue with the head nodes of the HA ring
// peers that a cluster's properties name added, those neither in a known
// cluster nor queued already. It fails on a hostname regex mismatch.
func (kinetica *Kinetica) queueHARingHeadNodes(ctx context.Context, queue []*url.URL,
	systemProperties map[string]string) ([]*url.URL, error) {
	log := kinetica.log().Sugar()
	haRingHeadNodeURLs, err := getHARingHeadNodeURLs(systemProperties, kinetica.hostnameRegex)
	if err != nil {
		return nil, err
	}
	log.Debugf("Got HA ring head node URLs: %s", urlList(haRingHeadNodeURLs))
	for _, haURL := range haRingHeadNodeURLs {
		if kinetica.indexOfClusterContainingNode(haURL.Hostname()) < 0 {
			if !containsURL(ctx, queue, haURL) {
				log.Debugf("HA ring head node URL %s not found in known clusters; adding to queue to process", haURL)
				queue = append(queue, haURL)
			}
		} else {
			log.Debugf("HA ring head node URL %s found in known clusters; skipping", haURL)
		}
	}
	return queue, nil
}

// registerCluster adds a cluster to the ring.
func (kinetica *Kinetica) registerCluster(cluster *ClusterAddressInfo) {
	kinetica.mu.Lock()
	kinetica.hostAddresses = append(kinetica.hostAddresses, cluster)
	kinetica.mu.Unlock()
}

// indexOfClusterContainingNode returns the index of the registered cluster
// containing the given host, or -1.
func (kinetica *Kinetica) indexOfClusterContainingNode(hostname string) int {
	kinetica.mu.RLock()
	defer kinetica.mu.RUnlock()
	return indexOfClusterContainingNode(kinetica.hostAddresses, hostname)
}

func indexOfClusterContainingNode(hostAddresses []*ClusterAddressInfo, hostname string) int {
	for i, cluster := range hostAddresses {
		if cluster.DoesClusterContainNode(hostname) {
			return i
		}
	}
	return -1
}

// containsURL reports whether urls holds the same address as u, comparing
// them as urlsEqual does.
func containsURL(ctx context.Context, urls []*url.URL, u *url.URL) bool {
	for _, other := range urls {
		if urlsEqual(ctx, other, u) {
			return true
		}
	}
	return false
}

// nullable returns *value, or "null" if value is nil.
func nullable(value *string) string {
	if value == nil {
		return "null"
	}
	return *value
}

// buildHostManagerURL returns the host manager URL for the host that
// headNodeURL, the address the connection is made through, names.
//
// What the deployment publishes is preferred
// (conf.host<i>_host_manager_public_url, see publishedHostManagerURL). The
// two derived forms are not interchangeable: under httpd every host proxies
// the host manager path to the head node's host manager, while the direct
// port reaches whichever host was addressed, and some host manager endpoints
// are head-only and answer 503 elsewhere.
//
// Otherwise it is derived. Behind httpd the head node's protocol, host and
// port are kept and only the path's last segment is replaced (see
// hostManagerPathFor). Httpd takes two signals: the server reporting it, and
// this URL carrying a path other than a lone "/" (see hasHTTPDPath); a caller
// on a cluster with httpd may still be connected straight to the database
// port. Otherwise the host manager port is used with no path: the configured
// one, or where the caller left the default, the one the server reports
// (conf.hm_http_port), as deployments are found on other ports.
func (kinetica *Kinetica) buildHostManagerURL(headNodeURL *url.URL, isHTTPDEnabled bool,
	systemProperties map[string]string) (*url.URL, error) {
	if published := publishedHostManagerURL(systemProperties, headNodeURL); published != nil {
		kinetica.log().Sugar().Debugf("Using the published host manager URL: %s", published)
		return published, nil
	}

	hostManagerURL := cloneURL(headNodeURL)
	if isHTTPDEnabled && hasHTTPDPath(headNodeURL) {
		hostManagerURL.Path = hostManagerPathFor(headNodeURL)
		hostManagerURL.RawPath = ""
	} else {
		port := kinetica.hostManagerPort
		if port == DefaultHostManagerPort {
			port = publishedHostManagerPort(systemProperties, port)
		}
		host, err := hostManagerHost(headNodeURL.Hostname(), port)
		if err != nil {
			return nil, err
		}
		hostManagerURL.Host = host
		hostManagerURL.Path, hostManagerURL.RawPath = "", ""
	}
	hostManagerURL.User = nil
	hostManagerURL.RawQuery, hostManagerURL.ForceQuery = "", false
	hostManagerURL.Fragment, hostManagerURL.RawFragment = "", ""
	kinetica.log().Sugar().Debugf("Created host manager URL: %s", hostManagerURL)
	return hostManagerURL, nil
}

// createClusterAddressInfo creates a cluster's addresses from u, the address
// this connection was opened through, and the cluster's system properties,
// as reported through u: the head rank URL, the worker rank URLs, the host
// names and the host manager URL.
//
// Where u does not name this machine, rank addresses that do cannot name the
// server, and the rank addresses are withdrawn, all of them (see
// rankURLsIfAllCredible).
func (kinetica *Kinetica) createClusterAddressInfo(ctx context.Context, u *url.URL,
	systemProperties map[string]string) (*ClusterAddressInfo, error) {
	log := kinetica.log().Sugar()
	log.Debugf("Establishing a cluster record associated with URL: %s", u)
	isHTTPDEnabled := getIsHTTPDEnabled(systemProperties)

	// Whether the server the caller reached is on this machine, decided from
	// the caller's address rather than the advertised ones: addressing one's
	// own machine by a routable address is an ordinary choice.
	serverIsLocal := isLocalAddress(ctx, u.Hostname())

	// The rank URLs, head first. The rank-0 slot is removed whatever it
	// holds, so that the remaining worker URLs stay aligned with the rank
	// numbering. All or nothing: a rank cannot be marked unusable without
	// shifting the rest.
	rankURLs, err := extractRankURLs(systemProperties, kinetica.hostnameRegex)
	if err != nil {
		return nil, err
	}
	rankURLs = rankURLsIfAllCredible(ctx, rankURLs, serverIsLocal)
	activeHeadNodeURL := u
	if len(rankURLs) > 0 {
		log.Debugf("Assigning head rank URL %v from server-known rank URLs: %v", rankURLs[0], rankURLs)
		// Rank 0 cannot be removed from a cluster, but do not hand out a
		// missing head URL should the server ever report a blank slot.
		if rankURLs[0] != nil {
			activeHeadNodeURL = rankURLs[0]
		}
		rankURLs = rankURLs[1:]
	} else {
		log.Debugf("Assigning head rank URL to the user-given one %s, as no server-known worker rank URLs found", u)
	}

	hostNames, err := getHostNamesFromSystemProperties(systemProperties, kinetica.hostnameRegex)
	if err != nil {
		return nil, err
	}
	hostManagerURL, err := kinetica.buildHostManagerURL(activeHeadNodeURL, isHTTPDEnabled, systemProperties)
	if err != nil {
		return nil, err
	}

	cluster := NewClusterAddressInfo(activeHeadNodeURL, systemProperties, rankURLs, hostNames, hostManagerURL)

	// Check if this is the primary cluster
	kinetica.mu.RLock()
	primaryHostname := kinetica.primaryURLHostname
	kinetica.mu.RUnlock()
	if primaryHostname != "" && cluster.DoesClusterContainNode(primaryHostname) {
		cluster.isPrimaryCluster = true
		log.Debug("Marked this cluster as primary")
	}
	return cluster, nil
}

// ==================== System status ====================

// isSystemRunning reports whether the system at u is running, by a quick
// check through the fast client; an authorization failure is an error.
func (kinetica *Kinetica) isSystemRunning(ctx context.Context, u *url.URL) (bool, error) {
	running, _, err := kinetica.getSystemRunningStatus(ctx, u, true)
	return running, err
}

// getSystemRunningStatus reports whether the system at u is running, and the
// drained value of its HA status if it reports one.
//
// Running means the system entry of /show/system/status is JSON whose status
// is exactly "running". A missing entry, an answer that cannot be read, or
// any failure other than an authorization one or the end of ctx means "not
// running", and is logged as a warning; those two are returned as errors. A
// quick check goes through the fast client.
func (kinetica *Kinetica) getSystemRunningStatus(ctx context.Context, u *url.URL, quickCheck bool) (bool, *string, error) {
	log := kinetica.log().Sugar()
	running, drained, err := func() (bool, *string, error) {
		statusMap, err := kinetica.getSystemStatusAtURL(ctx, u, quickCheck)
		if err != nil {
			return false, nil, err
		}
		systemStatus, ok := statusMap["system"]
		if !ok {
			log.Warnf("No system status entry for URL %s", u)
			return false, nil, nil
		}
		var systemStatusInfo any
		if err := json.Unmarshal([]byte(systemStatus), &systemStatusInfo); err != nil {
			return false, nil, NewError(KindAPI, err.Error())
		}
		var haStatusInfo any
		haStatusText, hasHAStatus := statusMap["ha_status"]
		if hasHAStatus {
			if err := json.Unmarshal([]byte(haStatusText), &haStatusInfo); err != nil {
				return false, nil, NewError(KindAPI, err.Error())
			}
		}

		isRunning := jsonString(systemStatusInfo, "status") == "running"
		// A system with a draining HA queue is still running; the drain
		// state is reported separately, for isClusterUsable to consult.
		var haStatus *string
		if drained, ok := jsonStringOK(haStatusInfo, "drained"); ok {
			haStatus = &drained
		}
		if isRunning {
			log.Debugf("System running at URL %s (haStatus=%s)", u, nullable(haStatus))
		} else {
			log.Warnf("System not confirmed running at URL %s (running=%t, haStatus=%s)", u, isRunning, nullable(haStatus))
		}
		return isRunning, haStatus, nil
	}()
	if err == nil {
		return running, drained, nil
	}
	if KindOf(err) == KindUnauthorized || ctx.Err() != nil {
		return false, nil, err
	}
	// Any error means we don't know whether the system is running
	log.Warnf("Error checking running status of URL %s -- %v", u, err)
	return false, nil, nil
}

// jsonString returns the string at key of a JSON object, or "".
func jsonString(value any, key string) string {
	s, _ := jsonStringOK(value, key)
	return s
}

// jsonStringOK returns the string at key of a JSON object, if there is one.
func jsonStringOK(value any, key string) (string, bool) {
	object, ok := value.(map[string]any)
	if !ok {
		return "", false
	}
	s, ok := object[key].(string)
	return s, ok
}

// isClusterUsable reports whether the cluster at u can serve as the active
// cluster: running and not draining its HA queue, the acceptance test
// failover applies to each candidate cluster. It never fails;
// an error counts as "not usable".
func (kinetica *Kinetica) isClusterUsable(ctx context.Context, u *url.URL, quickCheck bool) bool {
	running, drained, err := kinetica.getSystemRunningStatus(ctx, u, quickCheck)
	if err != nil {
		kinetica.log().Sugar().Warnf("Cluster at %s deemed not usable: %v", u, err)
		return false
	}
	return running && (drained == nil || *drained != "draining")
}

// getSystemStatusAtURL gets the status_map of /show/system/status at u,
// through the fast client for a quick check.
func (kinetica *Kinetica) getSystemStatusAtURL(ctx context.Context, u *url.URL, quickCheck bool) (map[string]string, error) {
	kinetica.log().Sugar().Debugf("Getting system status for URL: %s", u)
	// A quick check is a probe, sent once; every other status check is made
	// while connecting, and is a read the client sends itself
	if !quickCheck {
		ctx = withOwnRead(ctx)
	}
	var response ShowSystemStatusResponse
	err := kinetica.submitRequestToURL(ctx, u, &showSystemStatusEndpoint,
		&ShowSystemStatusRequest{Options: map[string]string{}}, &response, quickCheck)
	if err != nil {
		return nil, err
	}
	return response.StatusMap, nil
}

// getSystemPropertiesAtURL gets the system properties at u, which discovery
// reads the cluster's workers and HA ring from. It is a read the client sends
// itself, so it is re-sent even after a failure that comes once it is written
// in full, also where it is the only check that the server answers.
func (kinetica *Kinetica) getSystemPropertiesAtURL(ctx context.Context, u *url.URL) (map[string]string, error) {
	var response ShowSystemPropertiesResponse
	err := kinetica.submitRequestToURL(withOwnRead(ctx), u, &showSystemPropertiesEndpoint,
		&ShowSystemPropertiesRequest{Options: map[string]string{}}, &response, false)
	if err != nil {
		return nil, err
	}
	if response.PropertyMap == nil {
		response.PropertyMap = map[string]string{}
	}
	return response.PropertyMap, nil
}

// ==================== Getters ====================

// log returns the client's logger.
func (kinetica *Kinetica) log() *zap.Logger {
	return kinetica.Logger()
}

// Logger returns the client's logger, so that the packages built on the
// client, such as kifs, log as it does. It never returns nil.
func (kinetica *Kinetica) Logger() *zap.Logger {
	if kinetica == nil || kinetica.connectionState == nil || kinetica.kineticaLogger == nil {
		return zap.NewNop()
	}
	return kinetica.kineticaLogger
}

// GetOptions returns a copy of the options the connection was created with,
// naming the primary cluster it identified.
func (kinetica *Kinetica) GetOptions() *KineticaOptions {
	kinetica.mu.RLock()
	defer kinetica.mu.RUnlock()
	return kinetica.options.clone()
}

// GetServerVersion returns the version of the server connected to, read when
// the connection was made, or nil if it was not.
func (kinetica *Kinetica) GetServerVersion() *KineticaVersion {
	if kinetica.serverVersion == nil {
		return nil
	}
	version := *kinetica.serverVersion
	return &version
}

// GetTimeout returns the request timeout, 0 for none.
func (kinetica *Kinetica) GetTimeout() time.Duration {
	return kinetica.transport.requestTimeout
}

// GetMaxRetries returns how many times a request is retried on the same
// server.
func (kinetica *Kinetica) GetMaxRetries() int {
	return kinetica.transport.maxRetries
}

// GetUsername returns the username requests authenticate with, from the
// options or from a Basic Authorization header among them.
func (kinetica *Kinetica) GetUsername() string {
	return kinetica.username
}

// GetPassword returns the password requests authenticate with, from the
// options or from a Basic Authorization header among them.
func (kinetica *Kinetica) GetPassword() string {
	return kinetica.password
}

// GetUseSnappy reports whether bulk record requests are Snappy-compressed.
func (kinetica *Kinetica) GetUseSnappy() bool {
	return kinetica.useSnappy
}

// GetBypassSslCertCheck reports whether server certificates go unchecked.
func (kinetica *Kinetica) GetBypassSslCertCheck() bool {
	return kinetica.options.ByPassSslCertCheck
}

// GetPrimaryURL returns the head node URL of the primary cluster, or nil if
// no cluster is identified as primary.
func (kinetica *Kinetica) GetPrimaryURL() *url.URL {
	kinetica.mu.RLock()
	defer kinetica.mu.RUnlock()
	if kinetica.primaryURLHostname == "" || len(kinetica.hostAddresses) == 0 {
		return nil
	}
	return cloneURL(kinetica.hostAddresses[0].activeHeadNodeURL)
}

// GetPrimaryHostname returns the host name or IP address of the primary
// cluster, or "" if no cluster is identified as primary.
func (kinetica *Kinetica) GetPrimaryHostname() string {
	kinetica.mu.RLock()
	defer kinetica.mu.RUnlock()
	return kinetica.primaryURLHostname
}

// GetSystemProperties returns the system properties of the cluster in use,
// as read at discovery.
func (kinetica *Kinetica) GetSystemProperties() map[string]string {
	kinetica.mu.RLock()
	defer kinetica.mu.RUnlock()
	if cluster := kinetica.currentClusterLocked(); cluster != nil {
		return maps.Clone(cluster.systemProperties)
	}
	return map[string]string{}
}

// GetAPIVersion returns this client's version.
func (kinetica *Kinetica) GetAPIVersion() string {
	return APIVersion
}

// GetHTTPHeaders returns a copy of the additional HTTP headers sent with each
// request, the X-Kinetica-Client among them.
func (kinetica *Kinetica) GetHTTPHeaders() map[string]string {
	kinetica.headers.mu.RLock()
	defer kinetica.headers.mu.RUnlock()
	return maps.Clone(kinetica.headers.user)
}

// AddHTTPHeader adds an HTTP header sent with each subsequent request,
// replacing one of the same name. The headers the
// client sets itself (Authorization, Content-type, X-Kinetica-Client,
// X-Kinetica-Group and X-Kinetica-Session, in any case) cannot be changed.
func (kinetica *Kinetica) AddHTTPHeader(header, value string) error {
	if isProtectedHeader(header) {
		message := "Not allowed to change protected header: " + header
		kinetica.log().Error(message)
		return NewError(KindAPI, message)
	}
	kinetica.headers.mu.Lock()
	kinetica.headers.user[header] = value
	kinetica.headers.mu.Unlock()
	return nil
}

// RemoveHTTPHeader stops sending an HTTP header.
// The headers the client sets itself cannot be removed.
func (kinetica *Kinetica) RemoveHTTPHeader(header string) error {
	if isProtectedHeader(header) {
		message := "Not allowed to remove protected header: " + header
		kinetica.log().Error(message)
		return NewError(KindAPI, message)
	}
	kinetica.headers.mu.Lock()
	delete(kinetica.headers.user, header)
	kinetica.headers.mu.Unlock()
	return nil
}

// GetClientHeader returns the X-Kinetica-Client header sent with each
// request: the client program's name and version, if given, then this
// client's, the Go runtime's and the platform's.
func (kinetica *Kinetica) GetClientHeader() string {
	kinetica.headers.mu.RLock()
	defer kinetica.headers.mu.RUnlock()
	return kinetica.headers.user[headerClient]
}

// GetUserAgent returns what GetClientHeader returns. The client identifies
// itself in the X-Kinetica-Client header, not in User-Agent.
//
// Deprecated: Use GetClientHeader.
func (kinetica *Kinetica) GetUserAgent() string {
	return kinetica.GetClientHeader()
}

// GetClientName returns the client program's name, from the options.
func (kinetica *Kinetica) GetClientName() string {
	return kinetica.clientName
}

// GetClientVersion returns the client program's version, from the options.
func (kinetica *Kinetica) GetClientVersion() string {
	return kinetica.clientVersion
}

// SetHASyncMode sets the HA synchronicity override sent with each
// subsequent request.
func (kinetica *Kinetica) SetHASyncMode(mode HASynchronicityMode) {
	kinetica.headers.setHASyncMode(mode)
}

// GetHASyncMode returns the HA synchronicity override sent with each
// request.
func (kinetica *Kinetica) GetHASyncMode() HASynchronicityMode {
	return kinetica.headers.getHASyncMode()
}

// runningCheckTimeout is how long isKineticaRunningAt waits for an answer to
// its ping.
const runningCheckTimeout = 5000 * time.Millisecond

// pingURL returns what u answers a GET with, or "" if it does not answer,
// within limit (0 for no limit).
func pingURL(ctx context.Context, t *transport, headers *headerState, u *url.URL, limit time.Duration) string {
	t.logger.Sugar().Debugf("Pinging URL: %s", u)
	response, err := t.ping(ctx, u.String(), headers.requestHeaders(), limit)
	if err != nil {
		return ""
	}
	return response
}

// isKineticaRunningAt reports whether Kinetica answers at u, without failing
// over. The fail-back poller uses it too, pinging with the connection's
// headers.
func isKineticaRunningAt(ctx context.Context, t *transport, headers *headerState, u *url.URL) bool {
	response := pingURL(ctx, t, headers, u, runningCheckTimeout)
	t.logger.Sugar().Debugf("HTTP server @ %s responded with: '%s'", u, response)
	return response == kineticaIsRunning
}

// Ping sends a GET to u, waiting as long as the request timeout, and returns
// what it answers, whatever its status, or "" if it does not answer.
func (kinetica *Kinetica) Ping(ctx context.Context, u *url.URL) string {
	return pingURL(ctx, kinetica.transport, kinetica.headers, u, kinetica.transport.requestTimeout)
}

// PingWithTimeout sends a GET to u, waiting up to timeout (0 for no limit),
// and returns what it answers, or "" if it does not answer.
func (kinetica *Kinetica) PingWithTimeout(ctx context.Context, u *url.URL, timeout time.Duration) string {
	return pingURL(ctx, kinetica.transport, kinetica.headers, u, timeout)
}

// kineticaIsRunning is what Kinetica answers a ping with.
const kineticaIsRunning = "Kinetica is running!"

// PingCluster verifies that Kinetica is running on the cluster in use,
// failing over through the HA ring while it cannot get an answer.
//
// It sends a GET to the cluster's head node, waiting as long as the request
// timeout. As with Ping, a closed connection still sends it.
//
//   - "Kinetica is running!" is success.
//   - Any other answer fails with "Server returned invalid response: <answer>"
//     (KindAPI), and is not failed over for.
//   - No answer (the request fails, or an error status comes with no body,
//     "Server returned HTTP <status> (<reason>).") switches to the next
//     usable cluster and pings again. With no cluster left, that failure is
//     returned, a KindConnection error; with failover disabled, the
//     KindFailoverDisabled error.
func (kinetica *Kinetica) PingCluster(ctx context.Context) error {
	log := kinetica.log().Sugar()
	current := kinetica.getURL()
	if current == nil {
		return NewError(KindConnection, "No URL available")
	}
	originalURL := current
	for {
		log.Debugf("Pinging URL: %s", current)
		resp, err := kinetica.transport.get(ctx, current.String(), kinetica.headers.requestHeaders(),
			kinetica.transport.requestTimeout)
		if err == nil && resp.status >= 400 && len(resp.body) == 0 {
			// An error status with no body counts as no answer
			err = withRequestURL(NewError(KindConnection, fmt.Sprintf("Server returned HTTP %d (%s).", resp.status, resp.reason)),
				current.String())
		}
		if err == nil {
			if answer := strings.ToValidUTF8(string(resp.body), "\uFFFD"); answer != kineticaIsRunning {
				return withRequestURL(NewError(KindAPI, "Server returned invalid response: "+answer), current.String())
			}
			return nil
		}
		if ctx.Err() != nil {
			return err
		}

		// Against the switches made so far, not those made before this
		// attempt
		switched, switchErr := kinetica.switchURL(ctx, originalURL, kinetica.GetNumClusterSwitches())
		if switchErr != nil {
			if KindOf(switchErr) == KindHAUnavailable {
				return failedEverywhere(ErrorMessage(err), err)
			}
			return switchErr
		}
		current = switched
	}
}

// IsKineticaRunning reports whether Kinetica answers at u, pinging it for up
// to 5 seconds, without failing over.
func (kinetica *Kinetica) IsKineticaRunning(ctx context.Context, u *url.URL) bool {
	return isKineticaRunningAt(ctx, kinetica.transport, kinetica.headers, u)
}

// currentClusterSlotLocked returns the index into hostAddresses of the
// cluster currently in use, or -1 if there is none. Caller holds mu.
func (kinetica *Kinetica) currentClusterSlotLocked() int {
	switch len(kinetica.hostAddresses) {
	case 0:
		return -1
	case 1:
		return 0
	}
	pointer := kinetica.currentClusterIndexPointer
	if pointer < 0 || pointer >= len(kinetica.haURLIndices) {
		return -1
	}
	if slot := kinetica.haURLIndices[pointer]; slot < len(kinetica.hostAddresses) {
		return slot
	}
	return -1
}

// currentClusterLocked returns the cluster currently in use, or nil. Caller
// holds mu.
func (kinetica *Kinetica) currentClusterLocked() *ClusterAddressInfo {
	if slot := kinetica.currentClusterSlotLocked(); slot >= 0 {
		return kinetica.hostAddresses[slot]
	}
	return nil
}

// getURL returns the head node URL of the cluster in use, or nil.
func (kinetica *Kinetica) getURL() *url.URL {
	kinetica.mu.RLock()
	defer kinetica.mu.RUnlock()
	if cluster := kinetica.currentClusterLocked(); cluster != nil {
		return cloneURL(cluster.activeHeadNodeURL)
	}
	return nil
}

// getHmURL returns the host manager URL of the cluster in use, or nil.
func (kinetica *Kinetica) getHmURL() *url.URL {
	kinetica.mu.RLock()
	defer kinetica.mu.RUnlock()
	if cluster := kinetica.currentClusterLocked(); cluster != nil {
		return cloneURL(cluster.hostManagerURL)
	}
	return nil
}

// GetURL returns the head node URL of the cluster in use, or "" if there is
// none.
func (kinetica *Kinetica) GetURL() string {
	if u := kinetica.getURL(); u != nil {
		return u.String()
	}
	return ""
}

// GetHmURL returns the host manager URL of the cluster in use, or "" if
// there is none.
func (kinetica *Kinetica) GetHmURL() string {
	if u := kinetica.getHmURL(); u != nil {
		return u.String()
	}
	return ""
}

// GetURLs returns the head node URLs of every cluster, in ring order.
func (kinetica *Kinetica) GetURLs() []string {
	kinetica.mu.RLock()
	defer kinetica.mu.RUnlock()
	urls := make([]string, len(kinetica.hostAddresses))
	for i, cluster := range kinetica.hostAddresses {
		urls[i] = cluster.activeHeadNodeURL.String()
	}
	return urls
}

// getURLs returns the head node URLs of every cluster, in ring order.
func (kinetica *Kinetica) getURLs() []*url.URL {
	kinetica.mu.RLock()
	defer kinetica.mu.RUnlock()
	urls := make([]*url.URL, len(kinetica.hostAddresses))
	for i, cluster := range kinetica.hostAddresses {
		urls[i] = cloneURL(cluster.activeHeadNodeURL)
	}
	return urls
}

// GetFailoverURLs returns the head node URLs of every cluster, in the order
// failover tries them.
func (kinetica *Kinetica) GetFailoverURLs() []string {
	kinetica.mu.RLock()
	defer kinetica.mu.RUnlock()
	urls := make([]string, 0, len(kinetica.haURLIndices))
	for _, index := range kinetica.haURLIndices {
		if index < len(kinetica.hostAddresses) {
			urls = append(urls, kinetica.hostAddresses[index].activeHeadNodeURL.String())
		}
	}
	return urls
}

// GetHmURLs returns the host manager URLs of every cluster, in ring order.
func (kinetica *Kinetica) GetHmURLs() []string {
	kinetica.mu.RLock()
	defer kinetica.mu.RUnlock()
	urls := make([]string, len(kinetica.hostAddresses))
	for i, cluster := range kinetica.hostAddresses {
		urls[i] = cluster.hostManagerURL.String()
	}
	return urls
}

// GetClusterInfo returns a copy of the addresses of the cluster in use, or
// nil if there is none.
func (kinetica *Kinetica) GetClusterInfo() *ClusterAddressInfo {
	kinetica.mu.RLock()
	defer kinetica.mu.RUnlock()
	if cluster := kinetica.currentClusterLocked(); cluster != nil {
		return cluster.Clone()
	}
	return nil
}

// GetCurrentCluster returns a copy of the addresses of the cluster in use,
// or nil if there is none; the same as GetClusterInfo.
func (kinetica *Kinetica) GetCurrentCluster() *ClusterAddressInfo {
	return kinetica.GetClusterInfo()
}

// GetPrimaryCluster returns a copy of the addresses of the primary cluster,
// or of the first cluster of the ring if none is flagged primary, or nil.
func (kinetica *Kinetica) GetPrimaryCluster() *ClusterAddressInfo {
	kinetica.mu.RLock()
	defer kinetica.mu.RUnlock()
	for _, cluster := range kinetica.hostAddresses {
		if cluster.isPrimaryCluster {
			return cluster.Clone()
		}
	}
	if len(kinetica.hostAddresses) > 0 {
		return kinetica.hostAddresses[0].Clone()
	}
	return nil
}

// GetHostAddresses returns copies of the addresses of every cluster of the
// ring, the primary first.
func (kinetica *Kinetica) GetHostAddresses() []*ClusterAddressInfo {
	kinetica.mu.RLock()
	defer kinetica.mu.RUnlock()
	clusters := make([]*ClusterAddressInfo, len(kinetica.hostAddresses))
	for i, cluster := range kinetica.hostAddresses {
		clusters[i] = cluster.Clone()
	}
	return clusters
}

// GetHARingInfo returns copies of the addresses of every cluster of the
// ring; the same as GetHostAddresses.
func (kinetica *Kinetica) GetHARingInfo() []*ClusterAddressInfo {
	return kinetica.GetHostAddresses()
}

// GetHARingSize returns the number of clusters in the HA ring.
func (kinetica *Kinetica) GetHARingSize() int {
	kinetica.mu.RLock()
	defer kinetica.mu.RUnlock()
	return len(kinetica.hostAddresses)
}

// IsHAEnabled reports whether the ring has more than one cluster.
func (kinetica *Kinetica) IsHAEnabled() bool {
	return kinetica.GetHARingSize() > 1
}

// IsAutoDiscoveryEnabled reports whether the clusters of an HA ring and
// their worker ranks are discovered. The connection disables it itself when
// it falls back to using the given URLs as they are.
func (kinetica *Kinetica) IsAutoDiscoveryEnabled() bool {
	return !kinetica.disableAutoDiscovery.Load()
}

// IsFailoverEnabled reports whether failover is enabled.
func (kinetica *Kinetica) IsFailoverEnabled() bool {
	return !kinetica.disableFailover
}

// GetURLProtocol returns "https" if the cluster in use is reached over
// HTTPS, else "http".
func (kinetica *Kinetica) GetURLProtocol() string {
	scheme := kinetica.url
	if u := kinetica.getURL(); u != nil {
		scheme = u.Scheme
	}
	if strings.HasPrefix(scheme, "https") {
		return "https"
	}
	return "http"
}

// GetNumClusterSwitches returns the number of times the connection has
// switched to a different cluster.
func (kinetica *Kinetica) GetNumClusterSwitches() int {
	kinetica.mu.RLock()
	defer kinetica.mu.RUnlock()
	return kinetica.numClusterSwitches
}
