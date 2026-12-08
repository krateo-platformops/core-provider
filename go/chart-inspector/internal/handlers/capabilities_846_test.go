package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// #846. The inspector announces on every response that it renders a pinned chart by digest; the cdc
// refuses to ask one that does not. The literals are a contract with the cdc
// (internal/chartinspector.CapabilitiesHeader, CapabilityChartDigest), which pins the same strings.
func TestWithVersionHeader_AnnouncesTheChartDigestCapability(t *testing.T) {
	if CapabilitiesHeader != "X-Chart-Inspector-Capabilities" || CapabilityChartDigest != "chart-digest" {
		t.Fatalf("CapabilitiesHeader = %q, CapabilityChartDigest = %q", CapabilitiesHeader, CapabilityChartDigest)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/resources", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	srv := httptest.NewServer(WithVersionHeader("2.13.170", mux))
	defer srv.Close()
	for _, path := range []string{"/healthz", "/resources", "/nope"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if got := resp.Header.Get(CapabilitiesHeader); got != CapabilityChartDigest {
			t.Errorf("%s (%d): %s = %q, want %q", path, resp.StatusCode, CapabilitiesHeader, got, CapabilityChartDigest)
		}
	}
}
