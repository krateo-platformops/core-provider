package compositiondefinitions

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/plumbing/helm/getter"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
)

// #834: plumbing >= v1.128.0 types the chart-fetch failures (getter.ErrChartNotFound, getter.ErrUnauthorized,
// matched with errors.Is). Every error below is built by the getter against a real server, not by hand, so
// the test is about what plumbing really returns.

const indexYAML = "apiVersion: v1\nentries:\n  app:\n    - name: app\n      version: 1.0.0\n      urls: [app-1.0.0.tgz]\n"

func statusServer834(code int) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }))
}

func indexServer834() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(indexYAML)) }))
}

// provServer834 serves a chart .tgz and answers the .prov with code.
func provServer834(code int) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".prov") {
			w.WriteHeader(code)
			return
		}
		_, _ = w.Write([]byte("fake-tgz-content"))
	}))
}

// registry834 answers every OCI request with code (the /v2/ ping with 200).
func registry834(code int) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(code)
	}))
}

func reasonOf(err error) string { return string(chartUnreadableCondition(err).Reason) }

func TestRetryableChartFetch_834_TypedSentinels(t *testing.T) {
	ctx := context.Background()
	get := func(uri string, opts ...getter.Option) error {
		_, _, err := getter.Get(ctx, uri, append([]getter.Option{getter.WithRepo("app"), getter.WithVersion("1.0.0")}, opts...)...)
		if err == nil {
			t.Fatalf("control: getter.Get(%s) returned no error", uri)
		}
		return err
	}
	status := func(code int, suffix string) error {
		srv := statusServer834(code)
		defer srv.Close()
		return get(srv.URL + suffix)
	}
	index := func(chart, version string) error {
		srv := indexServer834()
		defer srv.Close()
		_, _, err := getter.Get(ctx, srv.URL, getter.WithRepo(chart), getter.WithVersion(version))
		if err == nil {
			t.Fatalf("control: index lookup for %s@%s returned no error", chart, version)
		}
		return err
	}
	oci := func(code int) error {
		srv := registry834(code)
		defer srv.Close()
		_, _, err := getter.Get(ctx, "oci://"+strings.TrimPrefix(srv.URL, "http://")+"/test/chart:1.0.0")
		if err == nil {
			t.Fatalf("control: oci %d returned no error", code)
		}
		return err
	}

	for _, tc := range []struct {
		name         string
		err          error
		notFound     bool // the sentinel plumbing must report
		unauthorized bool
		retryable    bool
	}{
		{"http 404 on the .tgz", status(404, "/app-1.0.0.tgz"), true, false, false},
		{"http 404 on index.yaml", status(404, ""), true, false, false},
		{"http 401", status(401, "/app-1.0.0.tgz"), false, true, false},
		{"http 403 on index.yaml", status(403, ""), false, true, false},
		{"version absent from the index", index("app", "9.9.9"), true, false, false},
		{"chart name absent from the index", index("nope", "1.0.0"), true, false, false},
		{"oci 404", oci(404), true, false, false},
		{"oci 401", oci(401), false, true, false},
		{"http 503", status(503, "/app-1.0.0.tgz"), false, false, true},
		{"http 429", status(429, "/app-1.0.0.tgz"), false, false, true},
		{"http 400 (another 4xx)", status(400, "/app-1.0.0.tgz"), false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := errors.Is(tc.err, getter.ErrChartNotFound); got != tc.notFound {
				t.Fatalf("control: plumbing reports ErrChartNotFound=%v, want %v (%v)", got, tc.notFound, tc.err)
			}
			if got := errors.Is(tc.err, getter.ErrUnauthorized); got != tc.unauthorized {
				t.Fatalf("control: plumbing reports ErrUnauthorized=%v, want %v (%v)", got, tc.unauthorized, tc.err)
			}
			if got := retryableChartFetch(tc.err); got != tc.retryable {
				t.Fatalf("retryableChartFetch = %v, want %v (%v)", got, tc.retryable, tc.err)
			}
			want := cdreason.ReasonChartUnreadable
			if tc.retryable {
				want = string(rtv1.ReasonUnavailable)
			}
			if got := reasonOf(tc.err); got != want {
				t.Fatalf("chartUnreadableCondition reason = %q, want %q", got, want)
			}
		})
	}
}

// The sentinels decide on their own, wrapped however the caller wraps them.
func TestRetryableChartFetch_834_BareSentinels(t *testing.T) {
	for name, err := range map[string]error{
		"ErrChartNotFound":              fmt.Errorf("reading chart: %w", getter.ErrChartNotFound),
		"ErrUnauthorized":               fmt.Errorf("reading chart: %w", getter.ErrUnauthorized),
		"ErrResponseTooLarge":           fmt.Errorf("reading chart: %w", getter.ErrResponseTooLarge),
		"sentinel beside another error": fmt.Errorf("%w: %w", getter.ErrChartNotFound, errors.New("x")),
	} {
		t.Run(name, func(t *testing.T) {
			if retryableChartFetch(err) {
				t.Fatal("a sentinel must not be retryable")
			}
			if got := reasonOf(err); got != cdreason.ReasonChartUnreadable {
				t.Fatalf("reason = %q, want ChartUnreadable", got)
			}
		})
	}
}

// A .prov failure is ErrProvenance only (plumbing v1.128.0): judged by the cause it wraps, and never read as
// chart-not-found or unauthorized.
func TestRetryableChartFetch_834_Provenance(t *testing.T) {
	keyring := filepath.Join(t.TempDir(), "pubring.gpg")
	if err := os.WriteFile(keyring, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	fetch := func(code int) error {
		srv := provServer834(code)
		defer srv.Close()
		_, _, err := getter.Get(context.Background(), srv.URL+"/c-1.0.0.tgz", getter.WithVerify(keyring))
		if err == nil {
			t.Fatalf("control: verified fetch with a %d .prov returned no error", code)
		}
		return err
	}
	for _, tc := range []struct {
		code int
		want bool
	}{{503, true}, {500, true}, {429, true}, {404, false}, {403, false}, {401, false}} {
		t.Run(fmt.Sprint(tc.code), func(t *testing.T) {
			err := fetch(tc.code)
			if !errors.Is(err, getter.ErrProvenance) {
				t.Fatalf("control: not ErrProvenance: %v", err)
			}
			if errors.Is(err, getter.ErrChartNotFound) || errors.Is(err, getter.ErrUnauthorized) {
				t.Fatalf("control: a .prov failure matches a chart sentinel: %v", err)
			}
			if got := retryableChartFetch(err); got != tc.want {
				t.Fatalf("retryableChartFetch(.prov %d) = %v, want %v (%v)", tc.code, got, tc.want, err)
			}
			if tc.code == 404 || tc.code == 403 || tc.code == 401 {
				if got := reasonOf(err); got != cdreason.ReasonChartUnreadable {
					t.Fatalf("reason = %q, want ChartUnreadable", got)
				}
			}
		})
	}
	// A provenance failure that carries no typed cause (a verification failure, or the OCI layer, whose
	// error plumbing formats with %v) is not retryable.
	if retryableChartFetch(fmt.Errorf("%w: signature by no key in the keyring", getter.ErrProvenance)) {
		t.Fatal("an untyped provenance failure must not be retryable")
	}
	// ... and one that wraps a network timeout is.
	if !retryableChartFetch(fmt.Errorf("%w: fetching c.tgz.prov: %w", getter.ErrProvenance, context.DeadlineExceeded)) {
		t.Fatal("a provenance fetch that timed out must be retryable")
	}
}
