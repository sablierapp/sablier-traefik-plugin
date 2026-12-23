package sablier_traefik_plugin

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"time"

	"github.com/sablierapp/sablier/client"
)

// statusClientClosedRequest is the status Traefik logs for a request the client
// closed before the response (nginx's 499, which net/http does not define).
const statusClientClosedRequest = 499

// noBackendRedirectDelay is how long a blocking request waits before being
// redirected to itself when Sablier reports the session ready but Traefik has
// no backend server to forward it to yet (see noBackendYet).
//
// Traefik serves a request with the configuration it had when the request
// arrived, so only a new request can reach the new server, and Traefik's
// providers apply changes at most every providersThrottleDuration (2s by
// default). Redirecting straight away made the client loop hundreds of times
// in that window, past the ~20 redirects browsers follow (issue #72).
var noBackendRedirectDelay = time.Second

type SablierMiddleware struct {
	// client is the HTTP client the Sablier client sends its requests with.
	client  *http.Client
	sablier *client.Client
	// dynamicParams and blockingParams are the Sablier parameters of the
	// configured strategies. One of them is nil unless both strategies are
	// configured (auto mode).
	dynamicParams    *client.StartDynamicParams
	blockingParams   *client.StartBlockingParams
	next             http.Handler
	failOpen         bool
	ignoreUserAgents []*regexp.Regexp
	// pokeParams are the parameters of the poke calls that renew the session.
	pokeParams *client.StartPokeParams
	// keepAlive renews the session while connections are held open; nil when
	// keepAliveInterval is not set.
	keepAlive *keepAlive
	// sessionCache lets requests skip Sablier while the session is known to
	// be ready; nil when sessionDuration is not set.
	sessionCache *sessionCache
	// calls shares the calls to Sablier of concurrent requests.
	calls *sharedCalls
	// events turns on the events endpoint (see serveEvents), which
	// subscribes with eventsParams and only sends the details of the
	// instances with showDetails.
	events       bool
	eventsParams *client.StreamInstanceEventsParams
	showDetails  bool
	// eventsRecheck is eventsRecheck, kept per middleware for tests.
	eventsRecheck time.Duration
	// redirectDelay is noBackendRedirectDelay, kept per middleware for tests.
	redirectDelay time.Duration
	// logf logs an error of the middleware in Traefik's logs (see newLogf).
	logf func(format string, args ...any)
}

// New function creates the configuration
func New(ctx context.Context, next http.Handler, config *Config, name string) (http.Handler, error) {
	dynamicParams, blockingParams, err := config.BuildParams(name)
	if err != nil {
		return nil, err
	}

	keepAliveInterval, err := config.keepAliveInterval()
	if err != nil {
		return nil, err
	}

	dialTimeout, err := config.dialTimeout()
	if err != nil {
		return nil, err
	}

	ignoreUserAgents, err := compileIgnoreUserAgents(config.IgnoreUserAgent)
	if err != nil {
		return nil, err
	}

	httpClient := &http.Client{
		Transport: sharedTransport(transportOptions{dialTimeout: dialTimeout}),
	}

	sablier, err := client.New(config.SablierURL,
		client.WithHTTPClient(httpClient),
		client.WithUserAgent("sablier-traefik-plugin/"+Version),
	)
	if err != nil {
		return nil, err
	}

	sm := &SablierMiddleware{
		dynamicParams:    dynamicParams,
		blockingParams:   blockingParams,
		pokeParams:       config.pokeParams(),
		client:           httpClient,
		sablier:          sablier,
		next:             next,
		failOpen:         config.FailOpen,
		ignoreUserAgents: ignoreUserAgents,
		redirectDelay:    noBackendRedirectDelay,
		logf:             newLogf(name),
		calls:            &sharedCalls{},
		events:           config.Events,
		eventsParams:     config.eventsParams(),
		showDetails:      config.Dynamic != nil && config.Dynamic.ShowDetails != nil && *config.Dynamic.ShowDetails,
		eventsRecheck:    eventsRecheck,
	}

	if keepAliveInterval > 0 {
		sm.keepAlive = newKeepAlive(keepAliveInterval, func(ctx context.Context) {
			sm.poke(ctx, "keep-alive", "keepAliveInterval")
		})
	}

	if window := config.sessionCacheWindow(); window > 0 {
		sm.sessionCache = newSessionCache(window, func(ctx context.Context) (bool, bool) {
			return sm.poke(ctx, "session cache", "skipping Sablier while the session is ready")
		})
	}

	return sm, nil
}

// ServeHTTP asks Sablier for a session, then serves the backend once Sablier
// says it is ready. Each outcome returns as soon as it is known.
func (sm *SablierMiddleware) ServeHTTP(rw http.ResponseWriter, req *http.Request) {
	if sm.matchesIgnoredUserAgent(req.Header.Get("User-Agent")) {
		rw.WriteHeader(http.StatusOK)
		_, _ = rw.Write([]byte("request with user agent ignored as configured"))
		return
	}

	if sm.isEventsRequest(req) {
		sm.serveEvents(rw, req)
		return
	}

	strategy := sm.pickStrategy(req)

	// The session is known to be ready: skip Sablier (see sessionCache),
	// unless a hard refresh asks for a fresh answer.
	if sm.sessionCache.ready() && !bypassesCache(req) {
		sm.sessionCache.renewIfDue()
		rw.Header().Set(sessionHeader, sessionCached)
		if sm.serve(rw, req) {
			return
		}
		// The backend can no longer be reached: ask Sablier, without trying
		// the backend again.
		sm.sessionCache.forget()
		rw.Header().Del(sessionHeader)
		sm.askSablier(rw, req, strategy, false)
		return
	}

	sm.askSablier(rw, req, strategy, true)
}

// askSablier asks Sablier for a session, then serves the backend once Sablier
// says it is ready, unless tryBackend is false: the request already found no
// backend server. Each outcome returns as soon as it is known.
func (sm *SablierMiddleware) askSablier(rw http.ResponseWriter, req *http.Request, strategy strategy, tryBackend bool) {
	resp, err := sm.startSession(req.Context(), strategy)
	if err != nil {
		sm.sablierUnreachable(rw, req, err)
		return
	}
	rw.Header().Set(sessionHeader, sessionChecked)

	// Not ready: the waiting page, the blocking timeout, or an error from Sablier.
	if !resp.Ready() {
		if resp.StatusCode >= http.StatusBadRequest {
			sm.logf("Sablier answered %s", describeError(resp))
		}
		writeSablierResponse(rw, resp)
		return
	}

	if tryBackend {
		// From now on, other requests skip Sablier, also while this one holds
		// a long-lived connection (SSE, WebSocket).
		sm.sessionCache.confirmed()
		if sm.serve(rw, req) {
			return
		}
		sm.sessionCache.forget()
	}

	// Sablier says ready, but Traefik has no backend server for this request
	// yet. The dynamic page refreshes until it has one.
	if strategy == dynamicStrategy {
		writeSablierResponse(rw, resp)
		return
	}

	// A blocking request cannot wait in place: Traefik serves it with the
	// configuration it had when it arrived, so only a new request can reach
	// the new server.
	if !sm.waitBeforeRedirect(req.Context()) {
		// The client went away while waiting: nobody reads the redirect.
		rw.WriteHeader(statusClientClosedRequest)
		return
	}
	redirectToSelf(rw, req)
}

// sablierUnreachable answers a request for which Sablier gave no response.
func (sm *SablierMiddleware) sablierUnreachable(rw http.ResponseWriter, req *http.Request, err error) {
	switch {
	case errors.Is(req.Context().Err(), context.Canceled):
		// The client went away while Sablier was being asked: nobody reads
		// this response. Report it as Traefik does for a request the client
		// closed, not as a server error that would count against Sablier.
		rw.WriteHeader(statusClientClosedRequest)
	case sm.failOpen:
		sm.logf("cannot reach Sablier, passing the request through (failOpen): %v", err)
		sm.next.ServeHTTP(rw, req)
	default:
		// The error names Sablier's internal URL and the group or names:
		// it goes to Traefik's logs, not to the client.
		sm.logf("cannot reach Sablier: %v", err)
		http.Error(rw, "Sablier is unreachable", http.StatusInternalServerError)
	}
}

// serve passes req to the backend, and reports whether it reached a backend
// server. The backend may hold the connection open (SSE, WebSocket):
// serveBackend returns when it closes, and keepAlive renews the session until
// then.
func (sm *SablierMiddleware) serve(rw http.ResponseWriter, req *http.Request) bool {
	release := sm.keepAlive.hold()
	defer release()
	return sm.serveBackend(rw, req)
}

// serveBackend passes req to the next handler and reports whether it reached
// a backend server. When it did not, nothing was written to rw (see
// responseWriter).
func (sm *SablierMiddleware) serveBackend(rw http.ResponseWriter, req *http.Request) bool {
	w := newResponseWriter(rw)
	sm.next.ServeHTTP(w, req.WithContext(w.withTrace(req.Context())))
	return w.forwarding
}

// writeSablierResponse forwards Sablier's answer: its status, Content-Type
// and body.
func writeSablierResponse(rw http.ResponseWriter, resp *client.Response) {
	preventCaching(rw)
	rw.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	rw.WriteHeader(resp.StatusCode)
	_, _ = rw.Write(resp.Body)
}

// redirectToSelf redirects the client to the URL it asked for, so that its
// next request reaches the backend server Traefik has loaded since.
func redirectToSelf(rw http.ResponseWriter, req *http.Request) {
	status := http.StatusFound
	if req.Method != http.MethodGet {
		// 307 keeps the method and the body.
		status = http.StatusTemporaryRedirect
	}

	preventCaching(rw)
	rw.Header().Set("Location", req.URL.String())
	rw.WriteHeader(status)
	_, _ = rw.Write([]byte(http.StatusText(status)))
}

// preventCaching keeps browsers and proxies from caching the waiting page or a
// redirect. A cached 200 or 3xx would keep being served after the container is
// ready: the stuck-page bug (issue #28) and the stale-redirect bug (issue #30).
func preventCaching(rw http.ResponseWriter) {
	rw.Header().Set("Cache-Control", "no-store")
}

// waitBeforeRedirect waits redirectDelay, so that Traefik has a chance to load
// the new backend server before the redirected request comes back (see
// noBackendRedirectDelay). It returns false if ctx is done first.
func (sm *SablierMiddleware) waitBeforeRedirect(ctx context.Context) bool {
	if sm.redirectDelay <= 0 {
		return true
	}
	timer := time.NewTimer(sm.redirectDelay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
