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

const testKeepAliveInterval = 20 * time.Millisecond

// countingKeepAlive returns a keepAlive whose pings are counted.
func countingKeepAlive() (*keepAlive, *atomic.Int32) {
	var pings atomic.Int32
	return newKeepAlive(testKeepAliveInterval, func(context.Context) { pings.Add(1) }), &pings
}

func (k *keepAlive) isRunning() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.running
}

// waitUntil polls cond until it is true, or fails the test after a second.
func waitUntil(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestKeepAlive(t *testing.T) {
	t.Run("pings once per interval however many connections are open", func(t *testing.T) {
		k, pings := countingKeepAlive()

		var releases []func()
		for range 10 {
			releases = append(releases, k.hold())
		}
		time.Sleep(5*testKeepAliveInterval + testKeepAliveInterval/2)
		for _, release := range releases {
			release()
		}

		// 5 intervals: one ping each. One goroutine per connection would
		// have sent about 50.
		if got := pings.Load(); got < 3 || got > 6 {
			t.Errorf("got %d pings in 5 intervals with 10 connections open, want about 5", got)
		}
	})

	t.Run("stops after the last connection closes", func(t *testing.T) {
		k, pings := countingKeepAlive()

		release := k.hold()
		waitUntil(t, func() bool { return pings.Load() >= 1 }, "the first ping")
		release()

		waitUntil(t, func() bool { return !k.isRunning() }, "the goroutine stops")
		stopped := pings.Load()
		time.Sleep(3 * testKeepAliveInterval)
		if got := pings.Load(); got != stopped {
			t.Errorf("got %d pings after the goroutine stopped, want none", got-stopped)
		}
	})

	t.Run("starts again when a connection opens after it stopped", func(t *testing.T) {
		k, pings := countingKeepAlive()

		k.hold()()
		waitUntil(t, func() bool { return !k.isRunning() }, "the goroutine stops")

		release := k.hold()
		defer release()
		waitUntil(t, func() bool { return pings.Load() >= 1 }, "a ping after the restart")
	})

	t.Run("does nothing when disabled", func(t *testing.T) {
		var k *keepAlive
		k.hold()()
	})
}

// Connections held open at the same time through one middleware renew the
// session with one poke per interval, not one per connection.
func TestSablierMiddleware_KeepAliveIsSharedByConnections(t *testing.T) {
	var mu sync.Mutex
	var pokes int
	sablier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/poke") {
			mu.Lock()
			pokes++
			mu.Unlock()
		}
		w.Header().Set("X-Sablier-Session-Status", "ready")
	}))
	defer sablier.Close()

	handler, err := New(context.Background(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httptrace.ContextClientTrace(r.Context()).WroteHeaders()
		// A long-lived connection (SSE, WebSocket): held until the client goes away.
		<-r.Context().Done()
	}), &Config{
		SablierURL:        sablier.URL,
		Group:             "default",
		Blocking:          &BlockingConfiguration{},
		KeepAliveInterval: testKeepAliveInterval.String(),
	}, "middleware")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/events", nil).WithContext(ctx))
		}()
	}
	time.Sleep(5*testKeepAliveInterval + testKeepAliveInterval/2)
	cancel()
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	// 5 intervals: one poke each. One keep-alive per connection would have
	// sent about 25.
	if pokes < 3 || pokes > 7 {
		t.Errorf("got %d pokes in 5 intervals with 5 connections open, want about 5", pokes)
	}
}
