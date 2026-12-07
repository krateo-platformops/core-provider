package chartinspector

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// #846. The header name and the capability are a contract with chart-inspector
// (internal/handlers.CapabilitiesHeader, CapabilityChartDigest), which pins the same literals.
func TestCapabilityContractLiterals(t *testing.T) {
	if CapabilitiesHeader != "X-Chart-Inspector-Capabilities" || CapabilityChartDigest != "chart-digest" {
		t.Fatalf("CapabilitiesHeader = %q, CapabilityChartDigest = %q", CapabilitiesHeader, CapabilityChartDigest)
	}
}

func pinnedParams(require bool) Parameters {
	p := validParams()
	p.RequireChartDigest = require
	return p
}

// inspectorWith serves /healthz with the given capabilities header ("" sends none) and counts the
// render requests it receives.
func inspectorWith(capabilities string, renders *int) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if capabilities != "" {
			w.Header().Set(CapabilitiesHeader, capabilities)
		}
		w.Header().Set(VersionHeader, "2.13.100")
		if r.URL.Path == "/resources" {
			*renders++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
		}
	}))
}

func TestCapabilitiesReadsTheHeaderFromHealthz(t *testing.T) {
	var n int
	srv := inspectorWith(" chart-digest , other", &n)
	defer srv.Close()
	ci := NewChartInspector(srv.URL)
	caps, version, err := ci.Capabilities(context.Background())
	if err != nil || len(caps) != 2 || caps[0] != "chart-digest" || caps[1] != "other" || version != "2.13.100" {
		t.Fatalf("Capabilities = %v, %q, %v", caps, version, err)
	}
	if n != 0 {
		t.Error("a capability probe cost a render")
	}
}

func TestCapabilitiesOfAnUnreachableInspectorIsAnUnreachableError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	ci := NewChartInspector(srv.URL)
	if _, _, err := ci.Capabilities(context.Background()); !IsUnreachable(err) {
		t.Fatalf("err = %v, want unreachable (never read as no capability)", err)
	}
}

// A definition pinned by digest, and an inspector that does not say it renders by digest: refused,
// and no render is requested (which would have been by version).
func TestResources_PinnedWithAnInspectorThatLacksTheCapabilityIsRefusedBeforeTheRender(t *testing.T) {
	for name, caps := range map[string]string{"an inspector that predates the header": "", "another capability only": "other"} {
		t.Run(name, func(t *testing.T) {
			var renders int
			srv := inspectorWith(caps, &renders)
			defer srv.Close()
			ci := NewChartInspector(srv.URL)
			_, err := ci.Resources(context.Background(), pinnedParams(true))
			var m *MissingCapabilityError
			if !errors.As(err, &m) || m.Capability != CapabilityChartDigest || m.Version != "2.13.100" {
				t.Fatalf("err = %v, want a MissingCapabilityError naming chart-digest and build 2.13.100", err)
			}
			if renders != 0 {
				t.Errorf("%d render requests were sent to an inspector that cannot enforce the pin", renders)
			}
			if IsUnreachable(err) {
				t.Error("version skew was reported as chart-inspector being unreachable")
			}
		})
	}
}

// Controls: the capability present renders; an unpinned definition never probes.
func TestResources_PinnedWithTheCapabilityRendersAndUnpinnedNeverProbes(t *testing.T) {
	var renders int
	srv := inspectorWith("chart-digest", &renders)
	defer srv.Close()
	ci := NewChartInspector(srv.URL)
	if _, err := ci.Resources(context.Background(), pinnedParams(true)); err != nil || renders != 1 {
		t.Fatalf("err = %v, %d renders, want a render", err, renders)
	}
	var probes int
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			probes++
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer plain.Close()
	ci = NewChartInspector(plain.URL)
	if _, err := ci.Resources(context.Background(), pinnedParams(false)); err != nil || probes != 0 {
		t.Fatalf("err = %v, %d probes for an unpinned definition", err, probes)
	}
}
