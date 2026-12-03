package sablier_traefik_plugin

import (
	"net"
	"net/http"
	"sync"
	"time"
)

// transportOptions holds the settings of an HTTP transport to Sablier. The zero
// value is Go's default transport, tuned for Sablier (see sharedTransport).
type transportOptions struct {
	dialTimeout time.Duration
}

var (
	sharedTransportsMu sync.Mutex
	sharedTransports   = map[transportOptions]*http.Transport{}
)

// sharedTransport returns a copy of http.DefaultTransport with opts applied,
// that keeps its connections to Sablier open between requests.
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

	// Go keeps 2 idle connections per host by default, and every request of
	// the middleware goes to one host, Sablier: past 2 concurrent requests,
	// each connection was closed after use and a new one opened for the next
	// call. Any of the idle connections the transport keeps may be to Sablier.
	transport.MaxIdleConnsPerHost = transport.MaxIdleConns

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
