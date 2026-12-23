package tracer

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	xcontext "github.com/krateo-platformops/unstructured-runtime/pkg/context"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
)

type answerRT struct{ body string }

func (a answerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Status: "200 OK", Header: http.Header{}, Body: io.NopCloser(strings.NewReader(a.body)), Request: r}, nil
}

// With verbose tracing on, neither the body of a write nor the body of its answer is in the log line,
// whatever the resource; both arrive unchanged at the caller; the recorded resources are the same.
func TestVerboseTraceLogsNoBodies(t *testing.T) {
	const reqBody = `{"stringData":{"p":"REQ-BODY-MARK-31ce"}}`
	const respBody = `{"data":{"k":"RESP-BODY-MARK-77aa"}}`
	for _, path := range []string{
		"/api/v1/namespaces/ns1/secrets/s1", "/api/v1/namespaces/ns1/configmaps/c1",
		"/api/v1/namespaces/ns1/pods/p1", "/apis/apps/v1/namespaces/ns1/deployments/d1",
	} {
		var logs bytes.Buffer
		lg := logging.NewSlogLogger(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
		ctx := xcontext.BuildContext(context.Background(), xcontext.WithLogger(lg))
		tr := NewTracer(ctx, true).WithRoundTripper(answerRT{body: respBody})
		req, _ := http.NewRequest("PATCH", "http://example.com"+path+"?fieldManager=m", strings.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/merge-patch+json")
		var seen string
		tr.RoundTripper = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			seen = string(b)
			return answerRT{body: respBody}.RoundTrip(r)
		})
		resp, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(resp.Body)
		if string(got) != respBody || seen != reqBody {
			t.Errorf("%s: the caller or the server got changed bodies: %q, %q", path, got, seen)
		}
		l := logs.String()
		if !strings.Contains(l, "HTTP Request traced") || !strings.Contains(l, path) || !strings.Contains(l, "200 OK") || !strings.Contains(l, "merge-patch") {
			t.Errorf("%s: the line lost what it is for: %s", path, l)
		}
		if strings.Contains(l, "MARK") || strings.Contains(l, "fieldManager") {
			t.Errorf("%s: a body or the query string is in the log: %s", path, l)
		}
		if len(tr.GetResources()) != 1 || tr.GetResources()[0].Name == "" {
			t.Errorf("%s: recorded resources %+v", path, tr.GetResources())
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
