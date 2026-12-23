package sablier_traefik_plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/sablierapp/sablier/client"
)

// eventsPathSuffix ends the path of the events endpoint. Any path that ends
// with it is answered by the middleware, so that a waiting page can ask for it
// relative to its own URL ("./.sablier/events"), through the same router,
// whatever the rule of that router.
const eventsPathSuffix = "/.sablier/events"

// eventsRetry is how long a browser waits before it reconnects to the events
// endpoint after the stream ends without the session being ready.
const eventsRetry = 3 * time.Second

// eventsRecheck is how often the events endpoint asks Sablier for the state
// of the session when no event came.
const eventsRecheck = 15 * time.Second

// sessionStatus is the data of a status event.
type sessionStatus struct {
	Ready bool `json:"ready"`
	// Instances is only filled with dynamic.showDetails set to true, as on
	// the waiting page.
	Instances []instanceStatus `json:"instances,omitempty"`
}

type instanceStatus struct {
	Name   string `json:"name"`
	Status string `json:"status,omitempty"`
	Error  string `json:"error,omitempty"`
}

// isEventsRequest reports whether req is for the events endpoint.
func (sm *SablierMiddleware) isEventsRequest(req *http.Request) bool {
	return sm.events && strings.HasSuffix(req.URL.Path, eventsPathSuffix)
}

// serveEvents streams the state of the session to a waiting page, as
// Server-Sent Events:
//
//	event: status
//	data: {"ready":false,"instances":[{"name":"whoami","status":"starting"}]}
//
//	event: ready
//	data: {}
//
// It sends the state when the stream opens, then again on each event Sablier
// sends for the instances of the middleware, and at least every eventsRecheck,
// until the session is ready: it then sends a ready event and ends the
// stream. The page can reload on ready.
//
// The state comes from poke, which also starts the session or renews it, as
// the waiting page does when it refreshes. Sablier's events are only a signal
// to ask again: they carry the details of the providers, which do not go to
// the browser.
func (sm *SablierMiddleware) serveEvents(rw http.ResponseWriter, req *http.Request) {
	// Canceled when the stream ends, to stop the subscription.
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()

	changes, ended := sm.subscribe(ctx)

	preventCaching(rw)
	rw.Header().Set("Content-Type", "text/event-stream")
	// Tell nginx-like proxies in front of Traefik not to buffer the stream.
	rw.Header().Set("X-Accel-Buffering", "no")
	rw.WriteHeader(http.StatusOK)
	controller := http.NewResponseController(rw)
	// The retry field is in milliseconds.
	if _, err := fmt.Fprintf(rw, "retry: %d\n\n", eventsRetry.Milliseconds()); err != nil {
		return
	}
	_ = controller.Flush()

	recheck := time.NewTicker(sm.eventsRecheck)
	defer recheck.Stop()

	for {
		status, err := sm.sessionStatus(ctx)
		if err != nil {
			if ctx.Err() == nil {
				sm.logf("events: %v", err)
			}
			return
		}
		if err := writeEvent(rw, "status", status); err != nil {
			return
		}
		if status.Ready {
			_ = writeEvent(rw, "ready", struct{}{})
			_ = controller.Flush()
			return
		}
		_ = controller.Flush()

		select {
		case <-changes:
		case <-recheck.C:
			// Catches a change Sablier reported before the subscription
			// was in place, and keeps proxies from closing an idle stream.
		case err := <-ended:
			// The browser reconnects after eventsRetry.
			if ctx.Err() == nil && !errors.Is(err, io.EOF) {
				sm.logf("events: Sablier's events: %v", err)
			}
			return
		case <-ctx.Done():
			return
		}
	}
}

// subscribe subscribes to Sablier's events for the instances of the
// middleware, in the background: Sablier sends the headers of its events
// stream with the first event only, so that waiting for them would hold the
// first state back until something changes. Each event is signaled on
// changes, several events in a row as one; ended receives why the
// subscription ended, unless ctx was canceled.
func (sm *SablierMiddleware) subscribe(ctx context.Context) (changes <-chan struct{}, ended <-chan error) {
	changed := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		stream, err := sm.sablier.Events(ctx, *sm.eventsParams)
		if err != nil {
			done <- fmt.Errorf("cannot subscribe: %w", err)
			return
		}
		defer func() { _ = stream.Close() }()
		for {
			if _, err := stream.Next(); err != nil {
				done <- err
				return
			}
			select {
			case changed <- struct{}{}:
			default: // a change is already signaled
			}
		}
	}()
	return changed, done
}

// sessionStatus asks Sablier for the state of the session, with poke.
func (sm *SablierMiddleware) sessionStatus(ctx context.Context) (*sessionStatus, error) {
	resp, err := sm.sablier.StartPoke(ctx, *sm.pokeParams)
	if err != nil {
		return nil, fmt.Errorf("cannot reach Sablier: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound && resp.Problem() == nil {
		return nil, fmt.Errorf("answer from Sablier: %s: events needs Sablier v1.17.0 or later", describeError(resp))
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, fmt.Errorf("answer from Sablier: %s", describeError(resp))
	}

	status := &sessionStatus{Ready: resp.Ready()}
	if !sm.showDetails {
		return status, nil
	}
	session, err := resp.Session()
	if err != nil || session.Session == nil || session.Session.Instances == nil {
		return status, nil
	}
	for _, entry := range *session.Session.Instances {
		var instance instanceStatus
		if entry.Instance != nil {
			if entry.Instance.Name != nil {
				instance.Name = *entry.Instance.Name
			}
			if entry.Instance.Status != nil {
				instance.Status = string(*entry.Instance.Status)
			}
		}
		if entry.Error != nil {
			instance.Error = *entry.Error
		}
		status.Instances = append(status.Instances, instance)
	}
	return status, nil
}

// writeEvent writes one Server-Sent Event, its data as JSON.
func writeEvent(w io.Writer, event string, data any) error {
	payload, err := json.Marshal(data)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, payload)
	return err
}

// eventsParams builds the parameters of the subscription to Sablier's events
// for the instances of the middleware. Call it after BuildParams, which
// validates the configuration.
func (c *Config) eventsParams() *client.StreamInstanceEventsParams {
	return &client.StreamInstanceEventsParams{
		Names: c.names(),
		Group: optional(c.Group),
	}
}
