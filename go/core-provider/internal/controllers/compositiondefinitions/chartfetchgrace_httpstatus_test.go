package compositiondefinitions

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/krateo-platformops/plumbing/helm/getter"
)

// #773 follow-up: plumbing v1.120.0 returns *getter.HTTPStatusError for any non-200 from the plain-https
// getter (chart .tgz, index.yaml, .prov). The classifier reads StatusCode from the error chain.

func httpStatus(code int) error {
	return fmt.Errorf("reading chart: %w", fmt.Errorf("fetching: %w",
		&getter.HTTPStatusError{URL: "https://charts.example.com/c-1.0.0.tgz", StatusCode: code, Status: fmt.Sprintf("%d %s", code, http.StatusText(code))}))
}

func TestRetryableChartFetch_773_HTTPStatusError(t *testing.T) {
	for _, tc := range []struct {
		code int
		want bool
	}{
		{http.StatusInternalServerError, true},
		{http.StatusBadGateway, true},
		{http.StatusServiceUnavailable, true},
		{http.StatusGatewayTimeout, true},
		{http.StatusTooManyRequests, true},
		{http.StatusBadRequest, false},
		{http.StatusUnauthorized, false},
		{http.StatusForbidden, false},
		{http.StatusNotFound, false},
	} {
		t.Run(fmt.Sprint(tc.code), func(t *testing.T) {
			if got := retryableChartFetch(httpStatus(tc.code)); got != tc.want {
				t.Fatalf("retryableChartFetch(HTTPStatusError %d) = %v, want %v", tc.code, got, tc.want)
			}
		})
	}
}

// The end-to-end arm: the error comes out of getter.Get against a real server, not from a hand-built value.
func TestRetryableChartFetch_773_ThroughGetter(t *testing.T) {
	for _, tc := range []struct {
		code int
		want bool
	}{{503, true}, {429, true}, {404, false}, {401, false}} {
		t.Run(fmt.Sprint(tc.code), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tc.code) }))
			defer srv.Close()
			for name, uri := range map[string]string{"tgz": srv.URL + "/c-1.0.0.tgz", "index": srv.URL} {
				_, _, err := getter.Get(context.Background(), uri, getter.WithRepo("c"), getter.WithVersion("1.0.0"))
				if err == nil {
					t.Fatalf("%s: control: getter.Get returned no error for a %d answer", name, tc.code)
				}
				if got := retryableChartFetch(err); got != tc.want {
					t.Fatalf("%s: retryableChartFetch(getter.Get error for %d) = %v, want %v (err: %v)", name, tc.code, got, tc.want, err)
				}
			}
		})
	}
}
