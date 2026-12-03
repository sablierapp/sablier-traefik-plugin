package sablier_traefik_plugin

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"
)

// sessionCacheFraction sets the window of the session cache: sessionDuration
// divided by sessionCacheFraction.
const sessionCacheFraction = 10

// sessionHeader tells, on each response, whether the request asked Sablier:
// sessionCached when it skipped Sablier (see sessionCache), sessionChecked
// when Sablier answered it. It helps diagnose the cache from the browser.
const (
	sessionHeader  = "X-Sablier-Session"
	sessionCached  = "cached"
	sessionChecked = "checked"
)

// sessionCache lets requests skip Sablier while the session is known to be
// ready.
//
// Once Sablier said the session was ready, the requests of the next window go
// straight to the backend, unless the request that asked does not reach it.
// Halfway through the window, a request renews the session in the background
// with poke, which starts a new window when Sablier still says the session is
// ready. While
// requests flow, the session is renewed every half window, far more often
// than it expires (sessionDuration); a session left without requests expires
// as before.
//
// It is safe without listening to Sablier: when the backend can no longer be
// reached, the request asks Sablier as usual (see ServeHTTP), and the cache
// is forgotten.
type sessionCache struct {
	window time.Duration
	// renew asks Sablier to renew the session, and reports whether the
	// session is ready and whether Sablier has the poke endpoint.
	renew func(ctx context.Context) (ready, supported bool)
	now   func() time.Time

	mu sync.Mutex
	// readyAt is when Sablier last said the session was ready; zero when
	// unknown.
	readyAt  time.Time
	renewing bool
	// disabled is set when Sablier has no poke endpoint (before v1.17.0).
	disabled bool
}

func newSessionCache(window time.Duration, renew func(ctx context.Context) (ready, supported bool)) *sessionCache {
	return &sessionCache{window: window, renew: renew, now: time.Now}
}

// ready reports whether the session is known to be ready, so that a request
// can skip Sablier. A nil cache (no sessionDuration) knows nothing.
func (c *sessionCache) ready() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.freshLocked()
}

func (c *sessionCache) freshLocked() bool {
	return !c.disabled && !c.readyAt.IsZero() && c.now().Sub(c.readyAt) < c.window
}

// confirmed records that Sablier said the session is ready: the next requests
// of the window skip Sablier.
func (c *sessionCache) confirmed() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readyAt = c.now()
}

// forget drops what is known about the session: the backend could not be
// reached, so the next requests ask Sablier.
func (c *sessionCache) forget() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readyAt = time.Time{}
}

// renewIfDue renews the session in the background once half the window has
// passed since Sablier last said it was ready. One renewal runs at a time.
func (c *sessionCache) renewIfDue() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.renewing || !c.freshLocked() || c.now().Sub(c.readyAt) < c.window/2 {
		return
	}
	c.renewing = true
	go c.runRenewal()
}

func (c *sessionCache) runRenewal() {
	// A renewal that takes the rest of the window is too late anyway.
	ctx, cancel := context.WithTimeout(context.Background(), c.window/2)
	defer cancel()
	ready, supported := c.renew(ctx)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.renewing = false
	switch {
	case !supported:
		c.disabled = true
		c.readyAt = time.Time{}
	case ready:
		c.readyAt = c.now()
	default:
		c.readyAt = time.Time{}
	}
}

// bypassesCache reports whether req asks for a fresh answer, so that it asks
// Sablier even when the session is known to be ready: "Cache-Control:
// no-cache", or "Pragma: no-cache" from older clients. A hard refresh (Shift +
// reload, Ctrl + F5) sends it, and so can curl or any other client. A normal
// reload sends "Cache-Control: max-age=0", which keeps the cache.
//
// A browser sends no-cache on every resource of a hard-refreshed page too.
// Only the page asks Sablier: its resources come after it, and find the
// session it just confirmed. Browsers tell them apart with Sec-Fetch-Mode,
// "navigate" for the page only; a request without it (curl, scripts, older
// browsers) asks Sablier whenever it sends no-cache.
func bypassesCache(req *http.Request) bool {
	if !noCache(req) {
		return false
	}
	mode := req.Header.Get("Sec-Fetch-Mode")
	return mode == "" || mode == "navigate"
}

// noCache reports whether req carries the no-cache directive.
func noCache(req *http.Request) bool {
	for _, value := range req.Header.Values("Cache-Control") {
		for _, directive := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(directive), "no-cache") {
				return true
			}
		}
	}
	if len(req.Header.Values("Cache-Control")) > 0 {
		// Pragma only counts without Cache-Control (RFC 9111, section 5.4).
		return false
	}
	return strings.EqualFold(strings.TrimSpace(req.Header.Get("Pragma")), "no-cache")
}
