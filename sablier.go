package sablier_traefik_plugin

import (
	"context"
	"net/http"
	"strings"

	"github.com/sablierapp/sablier/client"
)

// strategy is the way a request waits for its session.
type strategy int

const (
	// dynamicStrategy answers with Sablier's waiting page, which refreshes
	// until the session is ready.
	dynamicStrategy strategy = iota
	// blockingStrategy holds the request until the session is ready.
	blockingStrategy
)

// startSession asks Sablier for a session with the given strategy. The client reads the response to the end, so its connection goes
// back to the pool for the next request. The error is only for failures to
// get a response; an error answer from Sablier is a Response.
func (sm *SablierMiddleware) startSession(ctx context.Context, s strategy) (*client.Response, error) {
	if s == blockingStrategy {
		return sm.sablier.StartBlocking(ctx, *sm.blockingParams)
	}
	return sm.sablier.StartDynamic(ctx, *sm.dynamicParams)
}

// pickStrategy returns the strategy req gets.
//
// With both strategies configured (auto mode), a browser navigation gets the
// dynamic waiting page, and everything else is held by the blocking strategy:
// fetch and XHR calls from a page already open, subresources, WebSockets and
// clients that are not browsers. None of those can render the waiting page; a
// script expecting JSON would get HTML instead.
func (sm *SablierMiddleware) pickStrategy(req *http.Request) strategy {
	if sm.dynamicParams == nil {
		return blockingStrategy
	}
	if sm.blockingParams == nil || isNavigation(req) {
		return dynamicStrategy
	}
	return blockingStrategy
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
