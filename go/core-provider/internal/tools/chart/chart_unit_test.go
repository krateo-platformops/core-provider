package chart

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"testing/iotest"
	"time"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/plumbing/helm/getter"
	"oras.land/oras-go/v2/registry/remote/errcode"
)

func TestChartInfoFromSpecRetriesTransientFailures(t *testing.T) {
	origGetter := chartGetter
	origWait := chartRetryWait
	t.Cleanup(func() {
		chartGetter = origGetter
		chartRetryWait = origWait
	})
	chartRetryWait = func(context.Context, time.Duration) error { return nil }

	chartBytes := mustChartArchive(t, "demo-chart")

	t.Run("nil reader then success", func(t *testing.T) {
		attempts := 0
		chartGetter = func(context.Context, string, ...getter.Option) (*getter.Result, error) {
			attempts++
			if attempts == 1 {
				return nil, nil
			}

			return &getter.Result{Reader: bytes.NewReader(chartBytes)}, nil
		}

		pkg, rootDir, err := ChartInfoFromSpec(context.Background(), nil, &v1alpha1.ChartInfo{
			Url: "oci://example.invalid/chart",
		}, "")
		if err != nil {
			t.Fatalf("expected success, got error: %v", err)
		}
		if attempts != 2 {
			t.Fatalf("expected 2 attempts, got %d", attempts)
		}
		if rootDir != "demo-chart" {
			t.Fatalf("expected root dir demo-chart, got %q", rootDir)
		}
		if pkg == nil {
			t.Fatal("expected chart package, got nil")
		}
	})

	t.Run("getter error then success", func(t *testing.T) {
		attempts := 0
		chartGetter = func(context.Context, string, ...getter.Option) (*getter.Result, error) {
			attempts++
			if attempts == 1 {
				return nil, errors.New("storage is (re)initializing")
			}

			return &getter.Result{Reader: bytes.NewReader(chartBytes)}, nil
		}

		pkg, rootDir, err := ChartInfoFromSpec(context.Background(), nil, &v1alpha1.ChartInfo{
			Url: "oci://example.invalid/chart",
		}, "")
		if err != nil {
			t.Fatalf("expected success, got error: %v", err)
		}
		if attempts != 2 {
			t.Fatalf("expected 2 attempts, got %d", attempts)
		}
		if rootDir != "demo-chart" {
			t.Fatalf("expected root dir demo-chart, got %q", rootDir)
		}
		if pkg == nil {
			t.Fatal("expected chart package, got nil")
		}
	})

	t.Run("unknown getter error then success", func(t *testing.T) {
		attempts := 0
		chartGetter = func(context.Context, string, ...getter.Option) (*getter.Result, error) {
			attempts++
			if attempts == 1 {
				return nil, errors.New("boom")
			}

			return &getter.Result{Reader: bytes.NewReader(chartBytes)}, nil
		}

		pkg, rootDir, err := ChartInfoFromSpec(context.Background(), nil, &v1alpha1.ChartInfo{
			Url: "oci://example.invalid/chart",
		}, "")
		if err != nil {
			t.Fatalf("expected success, got error: %v", err)
		}
		if attempts != 2 {
			t.Fatalf("expected 2 attempts, got %d", attempts)
		}
		if rootDir != "demo-chart" {
			t.Fatalf("expected root dir demo-chart, got %q", rootDir)
		}
		if pkg == nil {
			t.Fatal("expected chart package, got nil")
		}
	})
}

func TestIsRetryableChartError(t *testing.T) {
	u, _ := url.Parse("https://ghcr.io/v2/krateoplatformops/chart/manifests/1.0.0")
	registry := func(code int) error {
		return fmt.Errorf("failed to resolve reference: %w", &errcode.ErrorResponse{Method: http.MethodGet, URL: u, StatusCode: code})
	}
	httpStatus := func(code int) error {
		return fmt.Errorf("failed to get chart: %w", &getter.HTTPStatusError{URL: "https://charts.example.com/c-1.0.0.tgz", StatusCode: code, Status: fmt.Sprintf("%d %s", code, http.StatusText(code))})
	}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "context canceled", err: context.Canceled, want: false},
		{name: "deadline exceeded", err: context.DeadlineExceeded, want: true},
		{name: "ErrChartNotFound", err: fmt.Errorf("failed to get chart: %w", getter.ErrChartNotFound), want: false},
		{name: "ErrUnauthorized", err: fmt.Errorf("failed to get chart: %w", getter.ErrUnauthorized), want: false},
		{name: "ErrResponseTooLarge", err: fmt.Errorf("failed to read body of https://x/c.tgz: %w", getter.ErrResponseTooLarge), want: false},
		{name: "http 404", err: httpStatus(404), want: false},
		{name: "http 401", err: httpStatus(401), want: false},
		{name: "http 403", err: httpStatus(403), want: false},
		{name: "http 400", err: httpStatus(400), want: false},
		{name: "http 503", err: httpStatus(503), want: true},
		{name: "http 500", err: httpStatus(500), want: true},
		{name: "http 429", err: httpStatus(429), want: true},
		{name: "registry 404", err: registry(404), want: false},
		{name: "registry 401", err: registry(401), want: false},
		{name: "registry 400", err: registry(400), want: false},
		{name: "registry 503", err: registry(503), want: true},
		{name: "registry 429", err: registry(429), want: true},
		{name: "net timeout", err: &net.DNSError{Err: "i/o timeout", IsTimeout: true}, want: true},
		{name: "truncated body", err: fmt.Errorf("failed to read chart: %w", io.ErrUnexpectedEOF), want: true},
		// UNKNOWN retries in the inner loop (see isRetryableChartError); the outer grace does not hold it.
		{name: "unknown", err: errors.New("boom"), want: true},
		{name: "storage init", err: errors.New("storage is (re)initializing"), want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isRetryableChartError(tt.err); got != tt.want {
				t.Fatalf("expected %v, got %v", tt.want, got)
			}
		})
	}
}

// The inner retry, counted: a getter that answers 404 or 401 is called once, one that answers 503 or 429 is
// called chartRetryAttempts times. The errors are the ones the getter builds against a real server.
func TestChartInfoFromSpecInnerRetryCount(t *testing.T) {
	origGetter := chartGetter
	origWait := chartRetryWait
	t.Cleanup(func() {
		chartGetter = origGetter
		chartRetryWait = origWait
	})
	chartRetryWait = func(context.Context, time.Duration) error { return nil }

	for _, tc := range []struct {
		code int
		want int
	}{{404, 1}, {401, 1}, {403, 1}, {400, 1}, {503, chartRetryAttempts}, {429, chartRetryAttempts}} {
		t.Run(fmt.Sprint(tc.code), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tc.code) }))
			defer srv.Close()
			attempts := 0
			chartGetter = func(ctx context.Context, uri string, opts ...getter.Option) (*getter.Result, error) {
				attempts++
				return getter.GetResolved(ctx, uri, opts...)
			}
			_, _, err := ChartInfoFromSpec(context.Background(), nil, &v1alpha1.ChartInfo{Url: srv.URL + "/c-1.0.0.tgz"}, "")
			if err == nil {
				t.Fatal("expected an error")
			}
			if attempts != tc.want {
				t.Fatalf("getter called %d times for a %d answer, want %d (%v)", attempts, tc.code, tc.want, err)
			}
			var se *getter.HTTPStatusError
			if !errors.As(err, &se) || se.StatusCode != tc.code {
				t.Fatalf("control: the caller no longer sees the typed status error: %v", err)
			}
		})
	}

	// The server states a size above the limit: asked once, and the message says why.
	t.Run("a chart above the size limit", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", fmt.Sprint(getter.MaxResponseSize+1))
		}))
		defer srv.Close()
		attempts := 0
		chartGetter = func(ctx context.Context, uri string, opts ...getter.Option) (*getter.Result, error) {
			attempts++
			return getter.GetResolved(ctx, uri, opts...)
		}
		_, _, err := ChartInfoFromSpec(context.Background(), nil, &v1alpha1.ChartInfo{Url: srv.URL + "/c-1.0.0.tgz"}, "")
		if !errors.Is(err, getter.ErrResponseTooLarge) {
			t.Fatalf("expected ErrResponseTooLarge, got %v", err)
		}
		if attempts != 1 {
			t.Fatalf("getter called %d times, want 1", attempts)
		}
	})

	// An OCI chart is streamed: a registry that sends more than it stated is noticed while reading.
	t.Run("a stream above the size limit", func(t *testing.T) {
		attempts := 0
		chartGetter = func(context.Context, string, ...getter.Option) (*getter.Result, error) {
			attempts++
			return &getter.Result{Reader: io.MultiReader(bytes.NewReader([]byte("half a chart")), iotest.ErrReader(getter.ErrResponseTooLarge))}, nil
		}
		_, _, err := ChartInfoFromSpec(context.Background(), nil, &v1alpha1.ChartInfo{Url: "oci://registry.example/charts/c", Version: "1.0.0"}, "")
		if !errors.Is(err, getter.ErrResponseTooLarge) {
			t.Fatalf("expected ErrResponseTooLarge, got %v", err)
		}
		if attempts != 1 {
			t.Fatalf("the chart was read %d times, want 1", attempts)
		}
	})

	// The index.yaml path: a version the index does not list is ErrChartNotFound and is asked for once.
	t.Run("version absent from the index", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("apiVersion: v1\nentries:\n  app:\n    - name: app\n      version: 1.0.0\n      urls: [app-1.0.0.tgz]\n"))
		}))
		defer srv.Close()
		attempts := 0
		chartGetter = func(ctx context.Context, uri string, opts ...getter.Option) (*getter.Result, error) {
			attempts++
			return getter.GetResolved(ctx, uri, opts...)
		}
		_, _, err := ChartInfoFromSpec(context.Background(), nil, &v1alpha1.ChartInfo{Url: srv.URL, Repo: "app", Version: "9.9.9"}, "")
		if !errors.Is(err, getter.ErrChartNotFound) {
			t.Fatalf("expected ErrChartNotFound, got %v", err)
		}
		if attempts != 1 {
			t.Fatalf("getter called %d times, want 1", attempts)
		}
	})
}

func mustChartArchive(t *testing.T, rootDir string) []byte {
	t.Helper()

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	chartYAML := []byte("apiVersion: v2\nname: demo-chart\nversion: 1.2.3\n")
	hdr := &tar.Header{
		Name:    rootDir + "/Chart.yaml",
		Mode:    0o644,
		Size:    int64(len(chartYAML)),
		ModTime: time.Unix(0, 0),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatalf("failed to write tar header: %v", err)
	}
	if _, err := tw.Write(chartYAML); err != nil {
		t.Fatalf("failed to write chart bytes: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("failed to close tar writer: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("failed to close gzip writer: %v", err)
	}

	return buf.Bytes()
}
