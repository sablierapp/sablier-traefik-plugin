package sablier_traefik_plugin

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptrace"
)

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
	// DO NOT MERGE: flushing is disabled to check that the SSE test catches it.
	if true {
		return
	}
	if !r.forwarding {
		return
	}
	_ = http.NewResponseController(r.responseWriter).Flush()
}
