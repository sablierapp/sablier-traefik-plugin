package sablier_traefik_plugin

import (
	"context"
	"strconv"
	"sync/atomic"

	"github.com/sablierapp/sablier/client"
	"golang.org/x/sync/singleflight"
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
	group singleflight.Group
	// waiting counts the requests waiting for an answer.
	waiting atomic.Int32
}

// do returns the answer of call for the strategy s: the one of the call in
// flight, or of a new call.
//
// The call does not depend on the request that started it: when that client
// goes away, the other requests still get the answer, and the call goes on
// even when no request waits any more. A blocking call nobody waits for then
// stays in Sablier until the session is ready or its timeout elapses.
//
// Each request can go away on its own: do then returns ctx's error. The next
// requests then start a new call instead of waiting for that one, so that a
// call Sablier never answers does not hold every request that comes after.
func (c *sharedCalls) do(ctx context.Context, s strategy, call func(context.Context) (*client.Response, error)) (*client.Response, error) {
	key := strconv.Itoa(int(s))
	// Keep the values of ctx (tracing), not its cancellation.
	callCtx := context.WithoutCancel(ctx)

	c.waiting.Add(1)
	defer c.waiting.Add(-1)

	results := c.group.DoChan(key, func() (any, error) {
		return call(callCtx)
	})

	select {
	case result := <-results:
		resp, _ := result.Val.(*client.Response)
		return resp, result.Err
	case <-ctx.Done():
		c.group.Forget(key)
		return nil, ctx.Err()
	}
}
