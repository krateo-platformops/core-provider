package composition

import (
	"context"
	"strings"
	"testing"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/metrics"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

func TestSharedObjectsRemember(t *testing.T) {
	var s sharedObjects
	one := map[string]int{ownerExists: 1}
	if !s.remember("a", one, "x") || s.remember("a", one, "x") {
		t.Error("a text is told once")
	}
	if s.remember("a", nil, "") || s.counts()[ownerExists] != 0 {
		t.Error("an answer without shared objects counts nothing and tells nothing")
	}
	if s.remember("a", one, "x") {
		t.Error("two releases taking an object in turns would be told on every pass")
	}
	if !s.remember("a", one, "y") || !s.remember("b", one, "x") || s.counts()[ownerExists] != 2 {
		t.Error("another text, and another composition, are told")
	}
	s.forget("a")
	if s.counts()[ownerExists] != 1 || !s.remember("a", one, "y") {
		t.Error("a deleted composition is still remembered")
	}
}

// The last composition of a controller leaves no count behind.
func TestSharedCountsEndWithTheComposition(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	m, err := metrics.New(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test"), logging.NewNopLogger(), "ctrl")
	if err != nil {
		t.Fatal(err)
	}
	exported := func() (n int64) {
		t.Helper()
		var rm metricdata.ResourceMetrics
		if err := reader.Collect(context.Background(), &rm); err != nil {
			t.Fatal(err)
		}
		n = -1
		for _, sm := range rm.ScopeMetrics {
			for _, mt := range sm.Metrics {
				if mt.Name != "composition_shared_objects" {
					continue
				}
				for _, p := range mt.Data.(metricdata.Gauge[int64]).DataPoints {
					if s, _ := p.Attributes.Value("owner"); s.AsString() == ownerExists {
						n = p.Value
					}
				}
			}
		}
		return n
	}
	h, ctx := &handler{metrics: m}, metrics.NewContext(context.Background(), m)
	h.shared.remember("a", map[string]int{ownerExists: 2}, "x")
	h.writeSharedCounts(ctx)
	if n := exported(); n != 2 {
		t.Fatalf("control: %d", n)
	}
	// Whatever becomes of the deletion itself: this one ends at the missing client configuration.
	func() {
		defer func() { _ = recover() }()
		_ = h.Delete(ctx, &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"uid": "a"}}})
	}()
	if n := exported(); n != 0 {
		t.Errorf("after the deletion: %d", n)
	}
}

func TestSharedTextNamesFive(t *testing.T) {
	if sharedText(nil) != "" {
		t.Error("nothing shared, nothing said")
	}
	got := sharedText([]string{"o1", "o2", "o3", "o4", "o5", "o6", "o7"})
	if !strings.Contains(got, "deletes 7 object(s)") || !strings.Contains(got, "o5 and 2 more") || strings.Contains(got, "o6") {
		t.Error(got)
	}
}

func TestReleaseForEvent(t *testing.T) {
	owner := types.NamespacedName{Namespace: "n", Name: "other"}
	if s := releaseForEvent(owner, "n"); s != "release other" {
		t.Error(s)
	}
	if s := releaseForEvent(owner, "m"); strings.Contains(s, "other") {
		t.Errorf("names a release of another namespace: %s", s)
	}
}

// Helm can keep its releases elsewhere than in Secrets; no Secret then says nothing.
func TestReleaseStateOtherDriver(t *testing.T) {
	t.Setenv("HELM_DRIVER", "configmap")
	if s := (&handler{}).releaseState(context.Background(), types.NamespacedName{Namespace: "n", Name: "r"}); s != ownerUnknown {
		t.Error(s)
	}
}
