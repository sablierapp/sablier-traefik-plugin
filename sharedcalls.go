package sablier_traefik_plugin

import (
	"context"
	"sync"

	"github.com/sablierapp/sablier/client"
)

// sharedCalls lets the requests of a middleware share their calls to Sablier:
// while a call is in flight for a strategy, the requests that come wait for
// its answer instead of making their own. A burst of requests on a session
// that is not known to be ready (see sessionCache) then makes one call per
// strategy, not one per request.
//
// Every request of a middleware sends the same parameters for a strategy, so
// they get the same answer. The answer is only read, so it is shared as is. A
// request that comes after a call ended starts a new one: it gets a fresh
// answer.
type sharedCalls struct {
	mu      sync.Mutex
	flights map[strategy]*flight
}

// flight is a call to Sablier in progress, and the requests waiting for it.
type flight struct {
	done chan struct{}
	resp *client.Response
	err  error

	// cancel stops the call; waiting is the number of requests waiting for
	// its answer. Both are guarded by sharedCalls.mu.
	cancel  context.CancelFunc
	waiting int
}

func newSharedCalls() *sharedCalls {
	return &sharedCalls{flights: map[strategy]*flight{}}
}

// do returns the answer of call for the strategy s: the one of the call in
// flight, or of a new call.
//
// The call does not depend on the request that started it: when that client
// goes away, the other requests still get the answer. Each request can go
// away on its own: do then returns ctx's error. When no request waits any
// more, the call is canceled, so that a blocking call nobody waits for does
// not stay held in Sablier.
func (c *sharedCalls) do(ctx context.Context, s strategy, call func(context.Context) (*client.Response, error)) (*client.Response, error) {
	c.mu.Lock()
	f, ok := c.flights[s]
	if !ok {
		// Keep the values of ctx (tracing), not its cancellation.
		callCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		f = &flight{done: make(chan struct{}), cancel: cancel}
		c.flights[s] = f
		go c.run(s, f, callCtx, call)
	}
	f.waiting++
	c.mu.Unlock()

	select {
	case <-f.done:
		c.leave(s, f)
		return f.resp, f.err
	case <-ctx.Done():
		c.leave(s, f)
		return nil, ctx.Err()
	}
}

func (c *sharedCalls) run(s strategy, f *flight, ctx context.Context, call func(context.Context) (*client.Response, error)) {
	resp, err := call(ctx)

	c.mu.Lock()
	if c.flights[s] == f {
		delete(c.flights, s)
	}
	f.resp, f.err = resp, err
	close(f.done)
	c.mu.Unlock()
	f.cancel()
}

// leave counts one request less waiting for f, and cancels f when it was the
// last one and the call is still in progress.
func (c *sharedCalls) leave(s strategy, f *flight) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f.waiting--
	if f.waiting > 0 {
		return
	}
	select {
	case <-f.done:
	default:
		// Nobody waits for the answer any more: stop the call, and let the
		// next request start a new one.
		f.cancel()
		if c.flights[s] == f {
			delete(c.flights, s)
		}
	}
}
