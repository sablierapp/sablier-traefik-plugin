package sablier_traefik_plugin

import (
	"context"
	"sync"
	"time"
)

// keepAlive renews the session of a middleware while long-lived connections
// (SSE, WebSocket, long-polling) are open through it: such a connection sends
// no new request, so the session would expire while it is in use.
//
// It is one per middleware, not one per connection: the session belongs to
// the middleware's names or group, so a single ping per interval renews it for
// every open connection. One goroutine pings while at least one connection is
// open, and stops at the first tick with none.
//
// With the Docker provider, Sablier's activity tracking is recommended
// instead: it renews the session from the container's own traffic
// (https://sablierapp.dev/features/activity/).
type keepAlive struct {
	interval time.Duration
	// ping asks Sablier to renew the session.
	ping func(ctx context.Context)

	mu sync.Mutex
	// open is the number of connections open through the middleware.
	open int
	// running is set while the pinging goroutine runs.
	running bool
}

func newKeepAlive(interval time.Duration, ping func(ctx context.Context)) *keepAlive {
	return &keepAlive{interval: interval, ping: ping}
}

// hold counts one more open connection until release is called. A nil
// keepAlive (keep-alive disabled) holds nothing.
func (k *keepAlive) hold() (release func()) {
	if k == nil {
		return func() {}
	}

	k.mu.Lock()
	k.open++
	if !k.running {
		k.running = true
		go k.run()
	}
	k.mu.Unlock()

	return func() {
		k.mu.Lock()
		k.open--
		k.mu.Unlock()
	}
}

// run pings Sablier every interval while a connection is open.
func (k *keepAlive) run() {
	ticker := time.NewTicker(k.interval)
	defer ticker.Stop()
	for range ticker.C {
		if !k.anyOpen() {
			return
		}
		// A ping that takes longer than the interval is overtaken by the next one.
		ctx, cancel := context.WithTimeout(context.Background(), k.interval)
		k.ping(ctx)
		cancel()
	}
}

// anyOpen reports whether a connection is open, and marks the goroutine as
// stopped when none is, under the same lock as hold, so that a connection
// opened right after starts a new one.
func (k *keepAlive) anyOpen() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.open == 0 {
		k.running = false
		return false
	}
	return true
}
