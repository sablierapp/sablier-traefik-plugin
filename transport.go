package sablier_traefik_plugin

import (
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"
)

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
