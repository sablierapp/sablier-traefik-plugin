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
)

// heldSablier is a fake Sablier that holds its answers until release is
// called, and counts the calls per strategy.
type heldSablier struct {
	server   *httptest.Server
	dynamic  atomic.Int32
	blocking atomic.Int32
	// canceled counts the calls whose request was canceled before release.
	canceled atomic.Int32

	mu       sync.Mutex
	gate     chan struct{}
	released bool
}

func newHeldSablier(t *testing.T) *heldSablier {
	t.Helper()
	s := &heldSablier{gate: make(chan struct{})}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/blocking") {
			s.blocking.Add(1)
		} else {
			s.dynamic.Add(1)
		}
		select {
		case <-s.currentGate():
		case <-r.Context().Done():
			s.canceled.Add(1)
			return
		}
		w.Header().Set("X-Sablier-Session-Status", "ready")
		_, _ = w.Write([]byte("waiting page"))
	}))
	t.Cleanup(func() {
		s.release()
		s.server.Close()
	})
	return s
}

func (s *heldSablier) currentGate() chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gate
}

// release lets the held answers, and the next ones, go.
func (s *heldSablier) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.released {
		s.released = true
		close(s.gate)
	}
}

// hold holds the next answers again, until release.
func (s *heldSablier) hold() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.released {
		s.released = false
		s.gate = make(chan struct{})
	}
}

var backendReached = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	httptrace.ContextClientTrace(r.Context()).WroteHeaders()
	_, _ = w.Write([]byte("backend"))
})

func newSharingMiddleware(t *testing.T, config *Config) *SablierMiddleware {
	t.Helper()
	handler, err := New(context.Background(), backendReached, config, "middleware")
	if err != nil {
		t.Fatal(err)
	}
	return handler.(*SablierMiddleware)
}

// serveConcurrently serves each request on its own goroutine, and returns a
// function that waits for them and returns their recorders.
func serveConcurrently(h http.Handler, reqs []*http.Request) func() []*httptest.ResponseRecorder {
	recs := make([]*httptest.ResponseRecorder, len(reqs))
	var wg sync.WaitGroup
	for i, req := range reqs {
		recs[i] = httptest.NewRecorder()
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.ServeHTTP(recs[i], req)
		}()
	}
	return func() []*httptest.ResponseRecorder {
		wg.Wait()
		return recs
	}
}

func requests(n int, prepare func(*http.Request)) []*http.Request {
	reqs := make([]*http.Request, n)
	for i := range reqs {
		reqs[i] = httptest.NewRequest(http.MethodGet, "/", nil)
		if prepare != nil {
			prepare(reqs[i])
		}
	}
	return reqs
}

func TestSharedCalls(t *testing.T) {
	t.Run("concurrent requests share one call to Sablier", func(t *testing.T) {
		sablier := newHeldSablier(t)
		sm := newSharingMiddleware(t, &Config{SablierURL: sablier.server.URL, Group: "default", Dynamic: &DynamicConfiguration{}})

		wait := serveConcurrently(sm, requests(15, nil))
		waitUntil(t, func() bool { return sm.calls.waiting.Load() == 15 }, "15 requests wait")
		sablier.release()

		for i, rec := range wait() {
			if rec.Body.String() != "backend" {
				t.Errorf("request %d got %q, want the backend", i, rec.Body.String())
			}
		}
		if got := sablier.dynamic.Load(); got != 1 {
			t.Errorf("got %d calls to Sablier for 15 concurrent requests, want 1", got)
		}
	})

	t.Run("auto mode shares one call per strategy", func(t *testing.T) {
		sablier := newHeldSablier(t)
		sm := newSharingMiddleware(t, &Config{SablierURL: sablier.server.URL, Group: "default"})

		reqs := append(
			requests(5, func(r *http.Request) { r.Header.Set("Sec-Fetch-Mode", "navigate") }),
			requests(5, func(r *http.Request) { r.Header.Set("Sec-Fetch-Mode", "cors") })...,
		)
		wait := serveConcurrently(sm, reqs)
		waitUntil(t, func() bool { return sm.calls.waiting.Load() == 10 }, "10 requests wait")
		sablier.release()
		wait()

		if d, b := sablier.dynamic.Load(), sablier.blocking.Load(); d != 1 || b != 1 {
			t.Errorf("got %d dynamic and %d blocking calls, want 1 of each", d, b)
		}
	})

	t.Run("15 concurrent no-cache requests on a ready session share one call", func(t *testing.T) {
		sablier := newHeldSablier(t)
		sm := newSharingMiddleware(t, &Config{SablierURL: sablier.server.URL, Group: "default", SessionDuration: "1m", Dynamic: &DynamicConfiguration{}})
		sablier.release()
		get(t, sm) // the session is now known to be ready
		before := sablier.dynamic.Load()

		sablier.hold()
		wait := serveConcurrently(sm, requests(15, func(r *http.Request) { r.Header.Set("Cache-Control", "no-cache") }))
		waitUntil(t, func() bool { return sm.calls.waiting.Load() == 15 }, "15 requests wait")
		sablier.release()
		wait()

		if got := sablier.dynamic.Load() - before; got != 1 {
			t.Errorf("got %d calls to Sablier for 15 concurrent no-cache requests, want 1", got)
		}
	})

	t.Run("a request that goes away stops waiting, the others get the answer", func(t *testing.T) {
		sablier := newHeldSablier(t)
		sm := newSharingMiddleware(t, &Config{SablierURL: sablier.server.URL, Group: "default", Dynamic: &DynamicConfiguration{}})

		ctx, cancel := context.WithCancel(context.Background())
		leaving := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
		// The request that goes away is the one that started the call.
		waitLeaving := serveConcurrently(sm, []*http.Request{leaving})
		waitUntil(t, func() bool { return sm.calls.waiting.Load() == 1 }, "the first request waits")
		waitOthers := serveConcurrently(sm, requests(3, nil))
		waitUntil(t, func() bool { return sm.calls.waiting.Load() == 4 }, "4 requests wait")

		cancel()
		if rec := waitLeaving()[0]; rec.Code != statusClientClosedRequest {
			t.Errorf("the request that went away got %d, want %d", rec.Code, statusClientClosedRequest)
		}
		sablier.release()
		for i, rec := range waitOthers() {
			if rec.Body.String() != "backend" {
				t.Errorf("request %d got %q, want the backend", i, rec.Body.String())
			}
		}
		if got := sablier.canceled.Load(); got != 0 {
			t.Errorf("the call was canceled %d times, want 0: other requests waited for it", got)
		}
	})

	t.Run("when no request waits any more, the call goes on and the next request makes a new one", func(t *testing.T) {
		sablier := newHeldSablier(t)
		sm := newSharingMiddleware(t, &Config{SablierURL: sablier.server.URL, Group: "default", Blocking: &BlockingConfiguration{}})

		ctx, cancel := context.WithCancel(context.Background())
		reqs := requests(3, nil)
		for i := range reqs {
			reqs[i] = reqs[i].WithContext(ctx)
		}
		wait := serveConcurrently(sm, reqs)
		waitUntil(t, func() bool { return sm.calls.waiting.Load() == 3 }, "3 requests wait")
		cancel()
		for i, rec := range wait() {
			if rec.Code != statusClientClosedRequest {
				t.Errorf("request %d got %d, want %d", i, rec.Code, statusClientClosedRequest)
			}
		}

		// The call nobody waits for is still held in Sablier: a new request
		// does not wait for it, in case Sablier never answers it.
		wait = serveConcurrently(sm, requests(1, nil))
		waitUntil(t, func() bool { return sablier.blocking.Load() == 2 }, "the new request makes a new call")
		sablier.release()
		if rec := wait()[0]; rec.Body.String() != "backend" {
			t.Errorf("the new request got %q, want the backend", rec.Body.String())
		}
		if got := sablier.canceled.Load(); got != 0 {
			t.Errorf("Sablier saw %d calls canceled, want 0: the call goes on", got)
		}
	})

	t.Run("a request after the call ended makes a new call", func(t *testing.T) {
		sablier := newHeldSablier(t)
		sablier.release()
		sm := newSharingMiddleware(t, &Config{SablierURL: sablier.server.URL, Group: "default", Dynamic: &DynamicConfiguration{}})

		for range 3 {
			get(t, sm)
		}

		if got := sablier.dynamic.Load(); got != 3 {
			t.Errorf("got %d calls for 3 requests one after the other, want 3", got)
		}
	})
}
