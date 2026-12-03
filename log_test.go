package sablier_traefik_plugin

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// syncBuffer is a bytes.Buffer safe for the writes of several goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureErrorLog sends the error log to a buffer for the duration of the test.
func captureErrorLog(t *testing.T) *syncBuffer {
	t.Helper()
	logs := &syncBuffer{}
	errorLog.SetOutput(logs)
	t.Cleanup(func() { errorLog.SetOutput(io.Writer(os.Stderr)) })
	return logs
}

// unreachableURL returns the URL of a port nothing listens on.
func unreachableURL(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()
	return "http://" + addr
}

func newLoggingMiddleware(t *testing.T, config *Config, next http.Handler) http.Handler {
	t.Helper()
	if next == nil {
		next = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("backend"))
		})
	}
	handler, err := New(context.Background(), next, config, "my-middleware")
	if err != nil {
		t.Fatal(err)
	}
	return handler
}

func TestSablierMiddleware_Logs(t *testing.T) {
	t.Run("Sablier unreachable: generic answer, details in the log", func(t *testing.T) {
		logs := captureErrorLog(t)
		sablierURL := unreachableURL(t)
		handler := newLoggingMiddleware(t, &Config{
			SablierURL: sablierURL,
			Group:      "secret-group",
			Blocking:   &BlockingConfiguration{},
		}, nil)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

		if rec.Code != http.StatusInternalServerError {
			t.Errorf("got status %d, want 500", rec.Code)
		}
		if body := rec.Body.String(); strings.Contains(body, sablierURL) || strings.Contains(body, "secret-group") {
			t.Errorf("the answer to the client gives away Sablier's URL or the group: %q", body)
		}
		if got := logs.String(); !strings.Contains(got, `sablier middleware "my-middleware": cannot reach Sablier:`) || !strings.Contains(got, sablierURL) {
			t.Errorf("got log %q, want the middleware name and the error with Sablier's URL", got)
		}
	})

	t.Run("Sablier unreachable with failOpen: passes through and logs", func(t *testing.T) {
		logs := captureErrorLog(t)
		handler := newLoggingMiddleware(t, &Config{
			SablierURL: unreachableURL(t),
			Group:      "default",
			Blocking:   &BlockingConfiguration{},
			FailOpen:   true,
		}, nil)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

		if rec.Body.String() != "backend" {
			t.Errorf("got body %q, want the backend's", rec.Body.String())
		}
		if got := logs.String(); !strings.Contains(got, "cannot reach Sablier, passing the request through (failOpen)") {
			t.Errorf("got log %q, want the failOpen pass-through", got)
		}
	})

	t.Run("error answer from Sablier: forwarded and logged with its detail", func(t *testing.T) {
		logs := captureErrorLog(t)
		sablier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"title":"Group not found","detail":"group \"missing\" not found","status":404}`))
		}))
		defer sablier.Close()
		handler := newLoggingMiddleware(t, &Config{
			SablierURL: sablier.URL,
			Group:      "missing",
			Blocking:   &BlockingConfiguration{},
		}, nil)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

		if rec.Code != http.StatusNotFound {
			t.Errorf("got status %d, want Sablier's 404", rec.Code)
		}
		if got := logs.String(); !strings.Contains(got, `Sablier answered 404 Not Found: group "missing" not found`) {
			t.Errorf("got log %q, want the status and the detail", got)
		}
	})

	t.Run("waiting page: nothing logged", func(t *testing.T) {
		logs := captureErrorLog(t)
		sablier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Sablier-Session-Status", "not-ready")
			_, _ = w.Write([]byte("waiting page"))
		}))
		defer sablier.Close()
		handler := newLoggingMiddleware(t, &Config{
			SablierURL: sablier.URL,
			Group:      "default",
			Dynamic:    &DynamicConfiguration{},
		}, nil)

		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))

		if got := logs.String(); got != "" {
			t.Errorf("got log %q, want none", got)
		}
	})

	t.Run("keep-alive against a Sablier without poke: logged with the version it needs", func(t *testing.T) {
		logs := captureErrorLog(t)
		sablier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/poke") {
				// What a Sablier older than v1.17.0 answers: no such route.
				http.NotFound(w, r)
				return
			}
			w.Header().Set("X-Sablier-Session-Status", "ready")
		}))
		defer sablier.Close()

		ctx, cancel := context.WithCancel(context.Background())
		handler := newLoggingMiddleware(t, &Config{
			SablierURL:        sablier.URL,
			Group:             "default",
			Blocking:          &BlockingConfiguration{},
			KeepAliveInterval: "10ms",
		}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			<-r.Context().Done() // a long-lived connection
		}))
		done := make(chan struct{})
		go func() {
			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/events", nil).WithContext(ctx))
			close(done)
		}()

		deadline := time.Now().Add(time.Second)
		for !strings.Contains(logs.String(), "keep-alive") && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		cancel()
		<-done

		if got := logs.String(); !strings.Contains(got, "keep-alive: Sablier answered 404 Not Found: keepAliveInterval needs Sablier v1.17.0 or later") {
			t.Errorf("got log %q, want the failed keep-alive and the Sablier version it needs", got)
		}
	})
}
