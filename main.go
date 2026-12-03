package sablier_traefik_plugin

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"regexp"
	"strings"
	"sync"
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
	dynamicParams     *client.StartDynamicParams
	blockingParams    *client.StartBlockingParams
	next              http.Handler
	failOpen          bool
	ignoreUserAgents  []*regexp.Regexp
	keepAliveInterval time.Duration
	// redirectDelay is noBackendRedirectDelay, kept per middleware for tests.
	redirectDelay time.Duration
}

// New function creates the configuration
func New(ctx context.Context, next http.Handler, config *Config, name string) (http.Handler, error) {
	dynamicParams, blockingParams, err := config.BuildParams(name)
	if err != nil {
		return nil, err
	}

	var keepAliveInterval time.Duration
	if config.KeepAliveInterval != "" {
		keepAliveInterval, err = time.ParseDuration(config.KeepAliveInterval)
		if err != nil {
			return nil, fmt.Errorf("error parsing keepAliveInterval: %v", err)
		}
		if keepAliveInterval <= 0 {
			return nil, fmt.Errorf("keepAliveInterval must be positive")
		}
	}

	ignoreUserAgents, err := compileIgnoreUserAgents(config.IgnoreUserAgent)
	if err != nil {
		return nil, err
	}

	transportOpts, err := parseTransportOptions(config)
	if err != nil {
		return nil, err
	}

	httpClient := &http.Client{}
	if transportOpts != (transportOptions{}) {
		httpClient.Transport = sharedTransport(transportOpts)
	}

	sablier, err := client.New(config.SablierURL,
		client.WithHTTPClient(httpClient),
		client.WithUserAgent("sablier-traefik-plugin/"+Version),
	)
	if err != nil {
		return nil, err
	}

	return &SablierMiddleware{
		dynamicParams:     dynamicParams,
		blockingParams:    blockingParams,
		client:            httpClient,
		sablier:           sablier,
		next:              next,
		failOpen:          config.FailOpen,
		ignoreUserAgents:  ignoreUserAgents,
		keepAliveInterval: keepAliveInterval,
		redirectDelay:     noBackendRedirectDelay,
	}, nil
}

// transportOptions holds the settings that need a custom HTTP transport to Sablier.
// The zero value means Go's default transport is used.
type transportOptions struct {
	dialTimeout time.Duration
}

// parseTransportOptions reads the transport settings from config.
func parseTransportOptions(config *Config) (transportOptions, error) {
	var opts transportOptions
	if config.DialTimeout != "" {
		dialTimeout, err := time.ParseDuration(config.DialTimeout)
		if err != nil {
			return opts, fmt.Errorf("error parsing dialTimeout: %v", err)
		}
		if dialTimeout <= 0 {
			return opts, fmt.Errorf("dialTimeout must be positive")
		}
		opts.dialTimeout = dialTimeout
	}
	return opts, nil
}

var (
	sharedTransportsMu sync.Mutex
	sharedTransports   = map[transportOptions]*http.Transport{}
)

// sharedTransport returns a copy of http.DefaultTransport with opts applied.
//
// Transports are shared per set of options because Traefik calls New for every middleware
// on each configuration reload, and a transport per call would leave its idle
// connections open until they time out.
func sharedTransport(opts transportOptions) *http.Transport {
	sharedTransportsMu.Lock()
	defer sharedTransportsMu.Unlock()

	if transport, ok := sharedTransports[opts]; ok {
		return transport
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()

	// dialTimeout bounds only connection setup. Without it a connection to an unreachable
	// Sablier address waits for the default 30s dial timeout. Requests can still take long,
	// as they do with the blocking strategy.
	if opts.dialTimeout > 0 {
		dialer := &net.Dialer{Timeout: opts.dialTimeout, KeepAlive: 30 * time.Second}
		transport.DialContext = dialer.DialContext
	}

	sharedTransports[opts] = transport
	return transport
}

// compileIgnoreUserAgents compiles each pattern in the ignoreUserAgent config
// list into a regexp. Each element of patterns is treated as one Go regexp.
func compileIgnoreUserAgents(patterns []string) ([]*regexp.Regexp, error) {
	if len(patterns) == 0 {
		return nil, nil
	}
	var compiled []*regexp.Regexp
	for _, pattern := range patterns {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" {
			continue
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil, fmt.Errorf("invalid ignoreUserAgent pattern %q: %v", pattern, err)
		}
		compiled = append(compiled, re)
	}
	return compiled, nil
}

// ServeHTTP asks Sablier for a session, then serves the backend once Sablier
// says it is ready. Each outcome returns as soon as it is known.
func (sm *SablierMiddleware) ServeHTTP(rw http.ResponseWriter, req *http.Request) {
	if sm.matchesIgnoredUserAgent(req.Header.Get("User-Agent")) {
		rw.WriteHeader(http.StatusOK)
		_, _ = rw.Write([]byte("request with user agent ignored as configured"))
		return
	}

	blocking := sm.pickStrategy(req)
	resp, err := sm.startSession(req.Context(), blocking)
	if err != nil {
		sm.sablierUnreachable(rw, req, err)
		return
	}

	// Not ready: the waiting page, the blocking timeout, or an error from Sablier.
	if !resp.Ready() {
		writeSablierResponse(rw, resp)
		return
	}

	if sm.keepAliveInterval > 0 {
		go sm.keepAlive(req.Context(), blocking)
	}

	if sm.serveBackend(rw, req) {
		return
	}

	// Sablier says ready, but Traefik has no backend server for this request
	// yet. The dynamic page refreshes until it has one.
	if !blocking {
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
		sm.next.ServeHTTP(rw, req)
	default:
		http.Error(rw, err.Error(), http.StatusInternalServerError)
	}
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

// responseWriter is the writer the next handler gets once Sablier says the
// session is ready. It tells whether the request reached a backend server, and
// lets the middleware answer itself when it did not.
//
// It has two states:
//   - Until the response goes to the client, it holds the headers back, and
//     drops the errors Traefik answers with when it has no backend server yet
//     (see noBackendYet). Nothing reaches the client in this state.
//   - Once forwarding, it is transparent: Header, Write, Flush and Hijack go
//     straight to the client's writer, and nothing is buffered, so streamed
//     responses (Server-Sent Events) reach the client as they are flushed.
//
// It starts forwarding when the proxy sends the request to a backend server
// (see withTrace), or when the next handler writes anything but a no-backend
// error.
type responseWriter struct {
	responseWriter http.ResponseWriter
	headers        http.Header
	// forwarding is set once the response goes to the client.
	forwarding bool
	// connecting is set once the proxy tries to connect to a backend server.
	connecting bool
	// discarded is set once WriteHeader drops an error response produced
	// because there is no backend server yet (see noBackendYet), so that Write
	// drops its body too.
	discarded bool
}

func newResponseWriter(rw http.ResponseWriter) *responseWriter {
	return &responseWriter{
		responseWriter: rw,
		headers:        make(http.Header),
	}
}

// withTrace returns ctx with the httptrace hooks that tell the writer when the
// proxy connects to a backend server and sends it the request.
func (r *responseWriter) withTrace(ctx context.Context) context.Context {
	sent := func() { r.forwarding = true }
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn:      func(string) { r.connecting = true },
		WroteHeaders: sent,
		WroteRequest: func(httptrace.WroteRequestInfo) { sent() },
	})
}

func (r *responseWriter) Header() http.Header {
	if r.forwarding {
		return r.responseWriter.Header()
	}
	return r.headers
}

func (r *responseWriter) Write(buf []byte) (int, error) {
	if !r.forwarding {
		if r.discarded {
			// Body of an error response dropped by WriteHeader.
			return len(buf), nil
		}
		// Like net/http, a Write without a prior WriteHeader implies a 200.
		// Without this, a handler streaming a body (SSE, long-polling) without
		// calling WriteHeader first would have every Write silently dropped
		// whenever the httptrace callbacks did not fire (issue #73).
		r.WriteHeader(http.StatusOK)
	}
	return r.responseWriter.Write(buf)
}

func (r *responseWriter) WriteHeader(code int) {
	if !r.forwarding && r.noBackendYet(code) {
		// The request never reached a backend server: this error was produced
		// inside Traefik because there is no backend server to forward the
		// request to yet (see noBackendYet).
		//
		// The whole error response is discarded: its body is dropped by Write
		// and its status is never forwarded, so the headers it wrote must be
		// dropped too. http.Error — used by Traefik's load balancer when the
		// service has no available server — writes "Content-Type: text/plain;
		// charset=utf-8" and "X-Content-Type-Options: nosniff" into the
		// buffered headers; left in place, they would leak into the waiting
		// page and override its text/html Content-Type (the page then renders
		// as plain text).
		r.headers = make(http.Header)
		r.discarded = true
		return
	}

	// Once we commit to writing any other status, all subsequent Write calls
	// must reach the client. This is critical for streaming protocols (SSE,
	// WebSocket handshake) where Traefik may call WriteHeader(200) and then
	// stream the body without the httptrace WroteHeaders callback firing.
	r.forwarding = true

	headers := r.responseWriter.Header()
	for header, value := range r.headers {
		// Set-Cookie is multi-valued: each value is an independent cookie.
		// The buffered map may hold cookies written before the backend
		// replied (e.g. Traefik's sticky-session cookie, written by the
		// load balancer before proxying), while the real writer already
		// holds the cookies of the backend response. Overwriting would
		// drop the backend cookies (e.g. an OIDC state cookie), so append
		// instead.
		if header == "Set-Cookie" {
			headers[header] = append(headers[header], value...)
		} else {
			headers[header] = value
		}
	}

	r.responseWriter.WriteHeader(code)
}

// noBackendYet reports whether code is an error Traefik answers with when there
// is no backend server to forward the request to yet:
//   - 503 from the load balancer when there is no server in the pool.
//   - 500 from the proxy when it fails before trying to connect to the server,
//     which happens when the server has no URL because the container was not
//     running when the request arrived (issue #43).
//
// Errors raised once the proxy tries to connect to a server, such as a 502 when
// nothing listens on the configured port, are forwarded: retrying cannot fix
// them, and the plugin would keep redirecting to itself or showing the waiting
// page.
func (r *responseWriter) noBackendYet(code int) bool {
	switch code {
	case http.StatusServiceUnavailable:
		return true
	case http.StatusInternalServerError:
		return !r.connecting
	}
	return false
}

func (r *responseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(r.responseWriter).Hijack()
}

// Flush sends what the backend wrote so far to the client. Before forwarding,
// there is nothing to send, and flushing the client's writer would commit a
// 200 that the middleware may still need to replace.
func (r *responseWriter) Flush() {
	if !r.forwarding {
		return
	}
	_ = http.NewResponseController(r.responseWriter).Flush()
}

// matchesIgnoredUserAgent reports whether ua matches any of the compiled
// ignoreUserAgent patterns. An empty User-Agent is never considered a match.
func (sm *SablierMiddleware) matchesIgnoredUserAgent(ua string) bool {
	if ua == "" {
		return false
	}
	for _, re := range sm.ignoreUserAgents {
		if re.MatchString(ua) {
			return true
		}
	}
	return false
}

// keepAlive periodically sends requests to Sablier to renew the session while a
// long-lived connection (SSE, WebSocket, long-polling) is held open. It stops
// as soon as ctx is done, i.e. when the client disconnects.
func (sm *SablierMiddleware) keepAlive(ctx context.Context, blocking bool) {
	ticker := time.NewTicker(sm.keepAliveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, _ = sm.startSession(context.Background(), blocking)
		}
	}
}

// startSession asks Sablier for a session with the blocking or the dynamic
// strategy. The client reads the response to the end, so its connection goes
// back to the pool for the next request. The error is only for failures to
// get a response; an error answer from Sablier is a Response.
func (sm *SablierMiddleware) startSession(ctx context.Context, blocking bool) (*client.Response, error) {
	if blocking {
		return sm.sablier.StartBlocking(ctx, *sm.blockingParams)
	}
	return sm.sablier.StartDynamic(ctx, *sm.dynamicParams)
}

// pickStrategy reports whether req gets the blocking strategy rather than the
// dynamic one.
//
// With both strategies configured (auto mode), a browser navigation gets the
// dynamic waiting page, and everything else is held by the blocking strategy:
// fetch and XHR calls from a page already open, subresources, WebSockets and
// clients that are not browsers. None of those can render the waiting page; a
// script expecting JSON would get HTML instead.
func (sm *SablierMiddleware) pickStrategy(req *http.Request) bool {
	if sm.dynamicParams == nil {
		return true
	}
	if sm.blockingParams == nil || isNavigation(req) {
		return false
	}
	return true
}

// isNavigation reports whether req loads a page in a browser.
//
// Browsers send Sec-Fetch-Mode on every request (Chrome 76, Firefox 90,
// Safari 16.4), and only a navigation, top-level or into a frame, carries
// "navigate". Without that header, a GET asking for HTML is taken for a
// navigation: an older browser, or a client that would display the page.
func isNavigation(req *http.Request) bool {
	if mode := req.Header.Get("Sec-Fetch-Mode"); mode != "" {
		return mode == "navigate"
	}
	return req.Method == http.MethodGet && strings.Contains(req.Header.Get("Accept"), "text/html")
}
