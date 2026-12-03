package sablier_traefik_plugin

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/sablierapp/sablier/client"
)

// keepAlive periodically sends requests to Sablier to renew the session while a
// long-lived connection (SSE, WebSocket, long-polling) is held open. It stops
// as soon as ctx is done, i.e. when the client disconnects.
//
// With the Docker provider, Sablier's activity tracking is recommended
// instead: it renews the session from the container's own traffic
// (https://sablierapp.dev/features/activity/).
func (sm *SablierMiddleware) keepAlive(ctx context.Context, blocking bool) {
	ticker := time.NewTicker(sm.keepAliveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, _ = sm.startSession(context.Background(), blocking)
		}
	}
}

// startSession asks Sablier for a session with the blocking or the dynamic
// strategy. The client reads the response to the end, so its connection goes
// back to the pool for the next request. The error is only for failures to
// get a response; an error answer from Sablier is a Response.
func (sm *SablierMiddleware) startSession(ctx context.Context, blocking bool) (*client.Response, error) {
	if blocking {
		return sm.sablier.StartBlocking(ctx, *sm.blockingParams)
	}
	return sm.sablier.StartDynamic(ctx, *sm.dynamicParams)
}

// pickStrategy reports whether req gets the blocking strategy rather than the
// dynamic one.
//
// With both strategies configured (auto mode), a browser navigation gets the
// dynamic waiting page, and everything else is held by the blocking strategy:
// fetch and XHR calls from a page already open, subresources, WebSockets and
// clients that are not browsers. None of those can render the waiting page; a
// script expecting JSON would get HTML instead.
func (sm *SablierMiddleware) pickStrategy(req *http.Request) bool {
	if sm.dynamicParams == nil {
		return true
	}
	if sm.blockingParams == nil || isNavigation(req) {
		return false
	}
	return true
}

// isNavigation reports whether req loads a page in a browser.
//
// Browsers send Sec-Fetch-Mode on every request (Chrome 76, Firefox 90,
// Safari 16.4), and only a navigation, top-level or into a frame, carries
// "navigate". Without that header, a GET asking for HTML is taken for a
// navigation: an older browser, or a client that would display the page.
func isNavigation(req *http.Request) bool {
	if mode := req.Header.Get("Sec-Fetch-Mode"); mode != "" {
		return mode == "navigate"
	}
	return req.Method == http.MethodGet && strings.Contains(req.Header.Get("Accept"), "text/html")
}
