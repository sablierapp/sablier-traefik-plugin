package sablier_traefik_plugin

import (
	"fmt"
	"log"
	"net/http"
	"os"

	"github.com/sablierapp/sablier/client"
)

// errorLog writes to stderr, which Traefik shows in its logs at the error
// level: Yaegi v2 sends the stderr of a plugin there.
var errorLog = log.New(os.Stderr, "", 0)

// newLogf returns the function a middleware logs its errors with. Each line
// names the middleware, so that a failure can be traced to its router.
func newLogf(middlewareName string) func(format string, args ...any) {
	return func(format string, args ...any) {
		errorLog.Printf("sablier middleware %q: %s", middlewareName, fmt.Sprintf(format, args...))
	}
}

// describeError describes an error answer from Sablier: its status and, when
// the body is an RFC 7807 problem, its detail or title.
func describeError(resp *client.Response) string {
	description := fmt.Sprintf("%d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	problem := resp.Problem()
	switch {
	case problem == nil:
	case problem.Detail != nil && *problem.Detail != "":
		description += ": " + *problem.Detail
	case problem.Title != nil && *problem.Title != "":
		description += ": " + *problem.Title
	}
	return description
}
