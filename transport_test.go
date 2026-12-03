package sablier_traefik_plugin

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

// Concurrent requests reuse their connections to Sablier: Go's default
// transport keeps 2 idle connections per host, so past 2 concurrent requests,
// about one call to Sablier in three opened a new connection.
func TestSablierMiddleware_ReusesConnectionsToSablier(t *testing.T) {
	const concurrency, requestsEach = 50, 40

	for _, dialTimeout := range []string{"", "2s"} {
		t.Run("dialTimeout="+dialTimeout, func(t *testing.T) {
			var conns atomic.Int64
			sablier := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Sablier-Session-Status", "ready")
				_, _ = w.Write(make([]byte, 4096)) // about the size of a waiting page
			}))
			sablier.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateNew {
					conns.Add(1)
				}
			}
			sablier.Start()
			defer sablier.Close()

			handler, err := New(context.Background(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}), &Config{
				SablierURL:  sablier.URL,
				Group:       "default",
				Dynamic:     &DynamicConfiguration{},
				DialTimeout: dialTimeout,
			}, "middleware")
			if err != nil {
				t.Fatal(err)
			}

			var wg sync.WaitGroup
			for range concurrency {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for range requestsEach {
						handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
					}
				}()
			}
			wg.Wait()

			// About one connection per concurrent request: a few more, as
			// the transport finishes a dial even when a connection frees up
			// in the meantime, and keeps both. With Go's default of 2 idle
			// connections per host, this was about 700.
			got := conns.Load()
			t.Logf("%d requests, %d at a time: %d connections to Sablier", concurrency*requestsEach, concurrency, got)
			if want := int64(2 * concurrency); got > want {
				t.Errorf("opened %d connections to Sablier, want at most %d", got, want)
			}
		})
	}
}
