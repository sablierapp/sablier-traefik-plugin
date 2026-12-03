package sablier_traefik_plugin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// cacheSablier is a fake Sablier that counts the strategy and poke calls.
type cacheSablier struct {
	server     *httptest.Server
	strategies atomic.Int32
	pokes      atomic.Int32

	mu sync.Mutex
	// poke answers the poke calls; ready by default.
	poke http.HandlerFunc
}

func newCacheSablier(t *testing.T) *cacheSablier {
	t.Helper()
	s := &cacheSablier{}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/poke") {
			s.pokes.Add(1)
			s.mu.Lock()
			poke := s.poke
			s.mu.Unlock()
			if poke != nil {
				poke(w, r)
				return
			}
			w.Header().Set("X-Sablier-Session-Status", "ready")
			_, _ = w.Write([]byte(`{}`))
			return
		}
		s.strategies.Add(1)
		w.Header().Set("X-Sablier-Session-Status", "ready")
		_, _ = w.Write([]byte("waiting page"))
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *cacheSablier) setPoke(poke http.HandlerFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.poke = poke
}

// fakeClock is a clock the test moves forward.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// switchableBackend is reached until it is told there is no backend server.
type switchableBackend struct {
	calls atomic.Int32
	gone  atomic.Bool
}

func (b *switchableBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.calls.Add(1)
	if b.gone.Load() {
		// What Traefik's load balancer answers with no server in the pool.
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	httptrace.ContextClientTrace(r.Context()).WroteHeaders()
	_, _ = w.Write([]byte("backend"))
}

// newCachedMiddleware returns a middleware with a sessionDuration of 1m, so a
// window of 6s, and the clock of its session cache.
func newCachedMiddleware(t *testing.T, sablierURL string, next http.Handler, strategyConfig func(*Config)) (*SablierMiddleware, *fakeClock) {
	t.Helper()
	config := &Config{SablierURL: sablierURL, Group: "default", SessionDuration: "1m"}
	strategyConfig(config)
	handler, err := New(context.Background(), next, config, "middleware")
	if err != nil {
		t.Fatal(err)
	}
	sm := handler.(*SablierMiddleware)
	clock := &fakeClock{now: time.Unix(1_000_000, 0)}
	sm.sessionCache.now = clock.Now
	return sm, clock
}

func dynamicOnly(c *Config)  { c.Dynamic = &DynamicConfiguration{} }
func blockingOnly(c *Config) { c.Blocking = &BlockingConfiguration{} }

func get(t *testing.T, h http.Handler) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	return rec
}

func TestSessionCache(t *testing.T) {
	t.Run("requests within the window skip Sablier", func(t *testing.T) {
		sablier := newCacheSablier(t)
		backend := &switchableBackend{}
		sm, _ := newCachedMiddleware(t, sablier.server.URL, backend, dynamicOnly)

		for range 50 {
			if rec := get(t, sm); rec.Body.String() != "backend" {
				t.Fatalf("got %q, want the backend", rec.Body.String())
			}
		}

		if got := sablier.strategies.Load(); got != 1 {
			t.Errorf("got %d strategy calls for 50 requests, want 1", got)
		}
		if got := sablier.pokes.Load(); got != 0 {
			t.Errorf("got %d pokes within the first half of the window, want 0", got)
		}
	})

	t.Run("while a long-lived connection is open, other requests skip Sablier", func(t *testing.T) {
		sablier := newCacheSablier(t)
		held := make(chan struct{})
		reached := make(chan struct{}, 1)
		var first atomic.Bool
		sm, _ := newCachedMiddleware(t, sablier.server.URL, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httptrace.ContextClientTrace(r.Context()).WroteHeaders()
			if first.CompareAndSwap(false, true) {
				reached <- struct{}{}
				<-held // an SSE stream or a WebSocket
			}
		}), dynamicOnly)

		done := make(chan struct{})
		go func() {
			get(t, sm)
			close(done)
		}()
		<-reached
		get(t, sm)
		close(held)
		<-done

		if got := sablier.strategies.Load(); got != 1 {
			t.Errorf("got %d strategy calls, want 1: the second request comes while the first connection is open", got)
		}
	})

	t.Run("halfway through the window, a request renews with poke", func(t *testing.T) {
		sablier := newCacheSablier(t)
		sm, clock := newCachedMiddleware(t, sablier.server.URL, &switchableBackend{}, dynamicOnly)

		get(t, sm)
		clock.advance(4 * time.Second) // past half of the 6s window
		get(t, sm)
		waitUntil(t, func() bool { return sablier.pokes.Load() == 1 }, "the renewal")
		waitUntil(t, func() bool { return !sm.sessionCache.renewingNow() }, "the renewal ends")

		// 8s after the first request, 4s after the renewal: still in the window.
		clock.advance(4 * time.Second)
		get(t, sm)

		if got := sablier.strategies.Load(); got != 1 {
			t.Errorf("got %d strategy calls, want 1: the renewal keeps the window open", got)
		}
	})

	t.Run("after the window, a request asks Sablier", func(t *testing.T) {
		sablier := newCacheSablier(t)
		sm, clock := newCachedMiddleware(t, sablier.server.URL, &switchableBackend{}, dynamicOnly)

		get(t, sm)
		clock.advance(7 * time.Second)
		get(t, sm)

		if got := sablier.strategies.Load(); got != 2 {
			t.Errorf("got %d strategy calls, want 2", got)
		}
	})

	t.Run("backend gone, dynamic: Sablier's page, without trying the backend twice", func(t *testing.T) {
		sablier := newCacheSablier(t)
		backend := &switchableBackend{}
		sm, _ := newCachedMiddleware(t, sablier.server.URL, backend, dynamicOnly)

		get(t, sm)
		backend.gone.Store(true)
		before := backend.calls.Load()
		rec := get(t, sm)

		if rec.Body.String() != "waiting page" {
			t.Errorf("got %q, want Sablier's page", rec.Body.String())
		}
		if got := backend.calls.Load() - before; got != 1 {
			t.Errorf("the request went %d times to the backend, want 1", got)
		}
		if got := sablier.strategies.Load(); got != 2 {
			t.Errorf("got %d strategy calls, want 2: the second request asks Sablier", got)
		}

		// The cache is forgotten: the next request asks Sablier too.
		get(t, sm)
		if got := sablier.strategies.Load(); got != 3 {
			t.Errorf("got %d strategy calls, want 3", got)
		}
	})

	t.Run("backend gone, blocking: redirected to itself", func(t *testing.T) {
		sablier := newCacheSablier(t)
		backend := &switchableBackend{}
		sm, _ := newCachedMiddleware(t, sablier.server.URL, backend, blockingOnly)
		sm.redirectDelay = 0

		get(t, sm)
		backend.gone.Store(true)
		rec := get(t, sm)

		if rec.Code != http.StatusFound {
			t.Errorf("got status %d, want a 302 to itself", rec.Code)
		}
	})

	t.Run("renewal says not ready: the next request asks Sablier", func(t *testing.T) {
		sablier := newCacheSablier(t)
		sablier.setPoke(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Sablier-Session-Status", "not-ready")
			_, _ = w.Write([]byte(`{}`))
		})
		sm, clock := newCachedMiddleware(t, sablier.server.URL, &switchableBackend{}, dynamicOnly)

		get(t, sm)
		clock.advance(4 * time.Second)
		get(t, sm) // renews in the background
		waitUntil(t, func() bool { return sablier.pokes.Load() == 1 && !sm.sessionCache.renewingNow() }, "the renewal ends")
		get(t, sm)

		if got := sablier.strategies.Load(); got != 2 {
			t.Errorf("got %d strategy calls, want 2", got)
		}
	})

	t.Run("Sablier without poke: the cache turns off, logged once", func(t *testing.T) {
		logs := captureErrorLog(t)
		sablier := newCacheSablier(t)
		sablier.setPoke(http.NotFound) // a Sablier older than v1.17.0
		sm, clock := newCachedMiddleware(t, sablier.server.URL, &switchableBackend{}, dynamicOnly)

		get(t, sm)
		clock.advance(4 * time.Second)
		get(t, sm)
		waitUntil(t, func() bool { return sablier.pokes.Load() == 1 && !sm.sessionCache.renewingNow() }, "the renewal ends")
		for range 5 {
			clock.advance(4 * time.Second)
			get(t, sm)
		}

		if got := sablier.pokes.Load(); got != 1 {
			t.Errorf("got %d pokes, want 1: the cache must stop renewing", got)
		}
		// The first request, then the 5 requests after the cache turned off;
		// the second request was served from the cache.
		if got := sablier.strategies.Load(); got != 6 {
			t.Errorf("got %d strategy calls, want 6: every request asks Sablier once the cache is off", got)
		}
		want := "session cache: Sablier answered 404 Not Found: skipping Sablier while the session is ready needs Sablier v1.17.0 or later"
		if got := logs.String(); strings.Count(got, want) != 1 {
			t.Errorf("got log %q, want %q once", got, want)
		}
	})

	t.Run("no sessionDuration: every request asks Sablier", func(t *testing.T) {
		sablier := newCacheSablier(t)
		handler, err := New(context.Background(), &switchableBackend{}, &Config{
			SablierURL: sablier.server.URL,
			Group:      "default",
			Dynamic:    &DynamicConfiguration{},
		}, "middleware")
		if err != nil {
			t.Fatal(err)
		}

		for range 5 {
			get(t, handler)
		}

		if got := sablier.strategies.Load(); got != 5 {
			t.Errorf("got %d strategy calls for 5 requests, want 5", got)
		}
	})
}

func (c *sessionCache) renewingNow() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.renewing
}

func TestBypassesCache(t *testing.T) {
	tests := []struct {
		name    string
		headers map[string]string
		want    bool
	}{
		{"hard refresh: the page", map[string]string{"Cache-Control": "no-cache", "Pragma": "no-cache", "Sec-Fetch-Mode": "navigate"}, true},
		{"hard refresh: a script of the page", map[string]string{"Cache-Control": "no-cache", "Pragma": "no-cache", "Sec-Fetch-Mode": "no-cors"}, false},
		{"hard refresh: a fetch of the page", map[string]string{"Cache-Control": "no-cache", "Sec-Fetch-Mode": "cors"}, false},
		{"curl or another client, without Sec-Fetch-Mode", map[string]string{"Cache-Control": "no-cache"}, true},
		{"normal reload", map[string]string{"Cache-Control": "max-age=0"}, false},
		{"plain request", nil, false},
		{"no-cache among other directives", map[string]string{"Cache-Control": "max-age=0, No-Cache"}, true},
		{"Pragma alone, older clients", map[string]string{"Pragma": "no-cache"}, true},
		{"Pragma ignored when Cache-Control is set", map[string]string{"Cache-Control": "max-age=0", "Pragma": "no-cache"}, false},
		{"no-cache with a field name is not a directive match", map[string]string{"Cache-Control": `no-cache="set-cookie"`}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			for name, value := range tt.headers {
				req.Header.Set(name, value)
			}
			if got := bypassesCache(req); got != tt.want {
				t.Errorf("bypassesCache() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSessionCache_HardRefreshAsksSablier(t *testing.T) {
	sablier := newCacheSablier(t)
	sm, _ := newCachedMiddleware(t, sablier.server.URL, &switchableBackend{}, dynamicOnly)
	get(t, sm) // the session is now known to be ready

	reload := httptest.NewRequest(http.MethodGet, "/", nil)
	reload.Header.Set("Cache-Control", "max-age=0")
	sm.ServeHTTP(httptest.NewRecorder(), reload)
	if got := sablier.strategies.Load(); got != 1 {
		t.Errorf("a normal reload made %d strategy calls in total, want 1: it keeps the cache", got)
	}

	hardRefresh := httptest.NewRequest(http.MethodGet, "/", nil)
	hardRefresh.Header.Set("Cache-Control", "no-cache")
	hardRefresh.Header.Set("Pragma", "no-cache")
	hardRefresh.Header.Set("Sec-Fetch-Mode", "navigate")
	rec := httptest.NewRecorder()
	sm.ServeHTTP(rec, hardRefresh)
	if got := sablier.strategies.Load(); got != 2 {
		t.Errorf("a hard refresh made %d strategy calls in total, want 2: it asks Sablier", got)
	}
	if rec.Body.String() != "backend" {
		t.Errorf("the hard refresh got %q, want the backend", rec.Body.String())
	}

	// The resources of the hard-refreshed page send no-cache too, and come
	// after it: they keep the cache.
	script := httptest.NewRequest(http.MethodGet, "/app.js", nil)
	script.Header.Set("Cache-Control", "no-cache")
	script.Header.Set("Sec-Fetch-Mode", "no-cors")
	sm.ServeHTTP(httptest.NewRecorder(), script)
	if got := sablier.strategies.Load(); got != 2 {
		t.Errorf("a resource of the hard-refreshed page made %d strategy calls in total, want 2: it keeps the cache", got)
	}

	// curl, or any client without Sec-Fetch-Mode, asks Sablier with no-cache.
	curl := httptest.NewRequest(http.MethodGet, "/", nil)
	curl.Header.Set("Cache-Control", "no-cache")
	curl.Header.Set("Accept", "*/*")
	sm.ServeHTTP(httptest.NewRecorder(), curl)
	if got := sablier.strategies.Load(); got != 3 {
		t.Errorf("curl with no-cache made %d strategy calls in total, want 3: it asks Sablier", got)
	}
}

func TestSessionCache_Header(t *testing.T) {
	t.Run("checked when Sablier answered, cached when it was skipped", func(t *testing.T) {
		sablier := newCacheSablier(t)
		sm, _ := newCachedMiddleware(t, sablier.server.URL, &switchableBackend{}, dynamicOnly)

		if got := get(t, sm).Header().Get(sessionHeader); got != sessionChecked {
			t.Errorf("first request: %s = %q, want %q", sessionHeader, got, sessionChecked)
		}
		if got := get(t, sm).Header().Get(sessionHeader); got != sessionCached {
			t.Errorf("second request: %s = %q, want %q", sessionHeader, got, sessionCached)
		}
	})

	t.Run("checked when the cached session no longer has a backend", func(t *testing.T) {
		sablier := newCacheSablier(t)
		backend := &switchableBackend{}
		sm, _ := newCachedMiddleware(t, sablier.server.URL, backend, dynamicOnly)
		get(t, sm)
		backend.gone.Store(true)

		if got := get(t, sm).Header().Get(sessionHeader); got != sessionChecked {
			t.Errorf("%s = %q, want %q", sessionHeader, got, sessionChecked)
		}
	})

	t.Run("none when Sablier cannot be reached", func(t *testing.T) {
		captureErrorLog(t)
		sablier := newCacheSablier(t)
		backend := &switchableBackend{}
		sm, _ := newCachedMiddleware(t, sablier.server.URL, backend, dynamicOnly)
		get(t, sm)
		backend.gone.Store(true)
		sablier.server.Close()

		rec := get(t, sm)
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("got status %d, want 500", rec.Code)
		}
		if got := rec.Header().Get(sessionHeader); got != "" {
			t.Errorf("%s = %q, want none: Sablier did not answer", sessionHeader, got)
		}
	})

	t.Run("checked on the waiting page", func(t *testing.T) {
		sablier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Sablier-Session-Status", "not-ready")
			_, _ = w.Write([]byte("waiting page"))
		}))
		defer sablier.Close()
		sm, _ := newCachedMiddleware(t, sablier.URL, &switchableBackend{}, dynamicOnly)

		if got := get(t, sm).Header().Get(sessionHeader); got != sessionChecked {
			t.Errorf("%s = %q, want %q", sessionHeader, got, sessionChecked)
		}
	})
}
