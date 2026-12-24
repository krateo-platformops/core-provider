package tracer

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"

	xcontext "github.com/krateo-platformops/unstructured-runtime/pkg/context"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
)

// Only writes are logged, only with verbose on, and one tracer serves many requests at once (run with -race).
func TestTracerLogsWrites(t *testing.T) {
	for _, tc := range []struct {
		method, query string
		verbose       bool
		want          int
	}{
		{http.MethodPatch, "?fieldManager=m", true, 20},
		{http.MethodPost, "?fieldManager=m", true, 20},
		{http.MethodDelete, "", true, 20},
		{http.MethodGet, "", true, 0},
		{http.MethodPost, "", true, 0}, // a review, not a write
		{http.MethodPatch, "?fieldManager=m", false, 0},
	} {
		var logs bytes.Buffer
		lg := logging.NewSlogLogger(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
		tr := NewTracer(xcontext.BuildContext(context.Background(), xcontext.WithLogger(lg)), tc.verbose, answerRT{body: "{}"})
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				req, _ := http.NewRequest(tc.method, "http://example.com/api/v1/namespaces/n/configmaps/c"+tc.query, nil)
				if _, err := tr.RoundTrip(req); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if got := strings.Count(logs.String(), "HTTP Request traced"); got != tc.want {
			t.Errorf("%s %q verbose %v: %d lines, want %d", tc.method, tc.query, tc.verbose, got, tc.want)
		}
	}
}
