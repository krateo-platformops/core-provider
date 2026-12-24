package tracer

import (
	"context"
	"net/http"
	"time"

	xcontext "github.com/krateo-platformops/unstructured-runtime/pkg/context"
)

// Tracer is an http.RoundTripper that logs, with verbose on, each write that passes: method, path without the
// query string, status, duration, content type. It logs no request or response body. It holds no state: helm
// sends objects of one kind side by side.
type Tracer struct {
	next    http.RoundTripper
	verbose bool
	context context.Context
}

// NewTracer is a Tracer around next that logs with ctx's logger.
func NewTracer(ctx context.Context, verbose bool, next http.RoundTripper) *Tracer {
	return &Tracer{next: next, verbose: verbose, context: ctx}
}

// RoundTrip implements http.RoundTripper.
func (t *Tracer) RoundTrip(req *http.Request) (*http.Response, error) {
	start := time.Now()
	resp, err := t.next.RoundTrip(req)
	if err != nil || !t.verbose || t.context == nil {
		return resp, err
	}
	if req.Method == http.MethodDelete || (req.Method != http.MethodGet && req.URL.Query().Get("fieldManager") != "") {
		// No request or response body goes into the log line: a body can be the object itself (a
		// Secret, a ConfigMap, helm's release record), and the line is for finding which call it was.
		xcontext.Logger(t.context).WithValues("op", "http-tracer").
			WithValues("method", req.Method).
			WithValues("path", req.URL.Path).
			WithValues("responseStatus", resp.Status).
			WithValues("duration", time.Since(start).String()).
			WithValues("content-type", req.Header.Get("Content-Type")).
			Debug("HTTP Request traced")
	}
	return resp, nil
}
