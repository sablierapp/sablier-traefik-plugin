package sablier_traefik_plugin

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// eventsSablier is a fake Sablier: poke answers ready or not as the test
// says, and /api/events sends an event each time the test calls push.
type eventsSablier struct {
	server *httptest.Server
	ready  atomic.Bool
	events chan struct{}

	mu          sync.Mutex
	eventsQuery string
	// eventsStatus, when set, is the status /api/events answers with.
	eventsStatus int
	// holdHeaders makes /api/events send its headers with the first event
	// only, as Sablier does.
	holdHeaders bool
}

func newEventsSablier(t *testing.T) *eventsSablier {
	t.Helper()
	s := &eventsSablier{events: make(chan struct{}, 10)}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/api/events"):
			s.mu.Lock()
			s.eventsQuery = r.URL.RawQuery
			status := s.eventsStatus
			holdHeaders := s.holdHeaders
			s.mu.Unlock()
			if status != 0 {
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"title":"Internal error","detail":"boom"}`))
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if !holdHeaders {
				_ = http.NewResponseController(w).Flush()
			}
			for {
				select {
				case <-s.events:
					_, _ = fmt.Fprint(w, "event: updated\ndata: {\"name\":\"web\",\"docker\":{\"labels\":{\"secret\":\"x\"}}}\n\n")
					_ = http.NewResponseController(w).Flush()
				case <-r.Context().Done():
					return
				}
			}
		case strings.HasSuffix(r.URL.Path, "/poke"):
			status := "not-ready"
			if s.ready.Load() {
				status = "ready"
			}
			w.Header().Set("X-Sablier-Session-Status", status)
			_, _ = fmt.Fprintf(w, `{"session":{"status":%q,"instances":[{"instance":{"name":"web","status":%q}}]}}`, status, status)
		case strings.Contains(r.URL.Path, "/api/strategies/"):
			// A request that is not for the events endpoint.
			w.Header().Set("X-Sablier-Session-Status", "ready")
			_, _ = w.Write([]byte("waiting page"))
		default:
			t.Errorf("unexpected call to Sablier: %s", r.URL.Path)
		}
	}))
	t.Cleanup(s.server.Close)
	return s
}

// push makes Sablier send an event.
func (s *eventsSablier) push() { s.events <- struct{}{} }

// sse is a Server-Sent Event as read by a browser.
type sse struct{ event, data string }

// openEvents opens the events stream of handler at path, and returns a
// channel of its events, closed when the stream ends.
func openEvents(t *testing.T, handler http.Handler, path string) (*http.Response, <-chan sse) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })

	events := make(chan sse, 10)
	go func() {
		defer close(events)
		scanner := bufio.NewScanner(resp.Body)
		var current sse
		for scanner.Scan() {
			line := scanner.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				current.event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				current.data = strings.TrimPrefix(line, "data: ")
			case line == "" && current.event != "":
				events <- current
				current = sse{}
			}
		}
	}()
	return resp, events
}

func nextEvent(t *testing.T, events <-chan sse) sse {
	t.Helper()
	select {
	case e, ok := <-events:
		if !ok {
			t.Fatal("the stream ended, want an event")
		}
		return e
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for an event")
	}
	return sse{}
}

func expectEnd(t *testing.T, events <-chan sse) {
	t.Helper()
	select {
	case e, ok := <-events:
		if ok {
			t.Fatalf("got event %+v, want the end of the stream", e)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the end of the stream")
	}
}

func newEventsMiddleware(t *testing.T, sablierURL string, change func(*Config)) http.Handler {
	t.Helper()
	config := &Config{SablierURL: sablierURL, Group: "default", Dynamic: &DynamicConfiguration{}, Events: true}
	if change != nil {
		change(config)
	}
	handler, err := New(context.Background(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("backend"))
	}), config, "middleware")
	if err != nil {
		t.Fatal(err)
	}
	return handler
}

func TestEvents(t *testing.T) {
	t.Run("streams the state until the session is ready", func(t *testing.T) {
		sablier := newEventsSablier(t)
		handler := newEventsMiddleware(t, sablier.server.URL, nil)

		resp, events := openEvents(t, handler, "/app/.sablier/events")
		if got := resp.Header.Get("Content-Type"); got != "text/event-stream" {
			t.Errorf("Content-Type = %q, want text/event-stream", got)
		}
		if got := resp.Header.Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
		if e := nextEvent(t, events); e.event != "status" || e.data != `{"ready":false}` {
			t.Errorf("first event = %+v, want status not ready", e)
		}

		sablier.ready.Store(true)
		sablier.push()
		if e := nextEvent(t, events); e.event != "status" || e.data != `{"ready":true}` {
			t.Errorf("event = %+v, want status ready", e)
		}
		if e := nextEvent(t, events); e.event != "ready" {
			t.Errorf("event = %+v, want ready", e)
		}
		expectEnd(t, events)

		sablier.mu.Lock()
		defer sablier.mu.Unlock()
		if sablier.eventsQuery != "group=default" {
			t.Errorf("subscribed with %q, want group=default", sablier.eventsQuery)
		}
	})

	t.Run("a ready session is sent at once", func(t *testing.T) {
		sablier := newEventsSablier(t)
		sablier.ready.Store(true)
		handler := newEventsMiddleware(t, sablier.server.URL, nil)

		_, events := openEvents(t, handler, "/.sablier/events")
		if e := nextEvent(t, events); e.event != "status" || e.data != `{"ready":true}` {
			t.Errorf("event = %+v, want status ready", e)
		}
		if e := nextEvent(t, events); e.event != "ready" {
			t.Errorf("event = %+v, want ready", e)
		}
		expectEnd(t, events)

		// The stream ends at once: read it whole for the retry field.
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.sablier/events", nil))
		if !strings.HasPrefix(rec.Body.String(), "retry: 3000\n\n") {
			t.Errorf("stream starts with %q, want the retry field in milliseconds", rec.Body.String())
		}
	})

	t.Run("instances only with showDetails, without the details of the providers", func(t *testing.T) {
		sablier := newEventsSablier(t)
		handler := newEventsMiddleware(t, sablier.server.URL, func(c *Config) {
			showDetails := true
			c.Dynamic.ShowDetails = &showDetails
		})

		_, events := openEvents(t, handler, "/.sablier/events")
		if e := nextEvent(t, events); e.data != `{"ready":false,"instances":[{"name":"web","status":"not-ready"}]}` {
			t.Errorf("event = %+v, want the instance and its status", e)
		}
		sablier.push() // carries Docker labels, which must not reach the browser
		if e := nextEvent(t, events); strings.Contains(e.data, "secret") {
			t.Errorf("event = %+v, gives away the details of the provider", e)
		}
	})

	t.Run("the first state does not wait for Sablier's first event", func(t *testing.T) {
		sablier := newEventsSablier(t)
		sablier.holdHeaders = true // as Sablier does
		handler := newEventsMiddleware(t, sablier.server.URL, nil)

		_, events := openEvents(t, handler, "/.sablier/events")
		if e := nextEvent(t, events); e.event != "status" || e.data != `{"ready":false}` {
			t.Errorf("first event = %+v, want status not ready", e)
		}
		sablier.ready.Store(true)
		sablier.push()
		if e := nextEvent(t, events); e.data != `{"ready":true}` {
			t.Errorf("event = %+v, want status ready", e)
		}
	})

	t.Run("without events, the state is asked again every eventsRecheck", func(t *testing.T) {
		sablier := newEventsSablier(t)
		handler := newEventsMiddleware(t, sablier.server.URL, nil)
		handler.(*SablierMiddleware).eventsRecheck = 20 * time.Millisecond

		_, events := openEvents(t, handler, "/.sablier/events")
		if e := nextEvent(t, events); e.data != `{"ready":false}` {
			t.Errorf("first event = %+v, want status not ready", e)
		}
		sablier.ready.Store(true) // no event from Sablier
		for {
			e := nextEvent(t, events)
			if e.event == "ready" {
				break
			}
		}
		expectEnd(t, events)
	})

	t.Run("Sablier's events unavailable: the state, then the end, logged", func(t *testing.T) {
		logs := captureErrorLog(t)
		sablier := newEventsSablier(t)
		sablier.eventsStatus = http.StatusInternalServerError
		handler := newEventsMiddleware(t, sablier.server.URL, nil)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.sablier/events", nil))

		// The browser reconnects after the retry delay.
		if !strings.Contains(rec.Body.String(), "event: status") {
			t.Errorf("got %q, want the state before the end", rec.Body.String())
		}
		if got := logs.String(); !strings.Contains(got, "events: Sablier's events: cannot subscribe") {
			t.Errorf("got log %q, want the failed subscription", got)
		}
	})

	t.Run("other paths, and the endpoint turned off, go to the backend", func(t *testing.T) {
		sablier := newEventsSablier(t)
		sablier.ready.Store(true)
		for name, tt := range map[string]struct {
			events bool
			path   string
		}{
			"turned off":         {false, "/.sablier/events"},
			"not ending with it": {true, "/.sablier/events/more"},
			"a path of the app":  {true, "/app/events"},
		} {
			t.Run(name, func(t *testing.T) {
				handler := newEventsMiddleware(t, sablier.server.URL, func(c *Config) { c.Events = tt.events })
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tt.path, nil))
				if rec.Body.String() != "backend" {
					t.Errorf("got %q, want the backend", rec.Body.String())
				}
			})
		}
	})

	t.Run("ignored user agents do not open the stream", func(t *testing.T) {
		sablier := newEventsSablier(t)
		handler := newEventsMiddleware(t, sablier.server.URL, func(c *Config) { c.IgnoreUserAgent = StringOrStringSlice{"curl"} })

		req := httptest.NewRequest(http.MethodGet, "/.sablier/events", nil)
		req.Header.Set("User-Agent", "curl/8.0")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if !strings.Contains(rec.Body.String(), "ignored") {
			t.Errorf("got %q, want the ignored answer", rec.Body.String())
		}
	})
}
