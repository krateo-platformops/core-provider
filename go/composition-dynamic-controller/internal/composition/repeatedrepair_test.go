package composition

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/metrics"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestRepairsAreToldWhenTheyRepeat(t *testing.T) {
	start := time.Now()
	for name, tc := range map[string]struct {
		every time.Duration
		n     int
		again bool
		tells int
	}{
		"four in a row":                       {time.Second, repeatedRepairs - 1, false, 0},
		"five in a row":                       {time.Second, repeatedRepairs, true, 1},
		"every ten minutes, two hours":        {10 * time.Minute, 13, true, 2},
		"every twenty minutes, for a day":     {20 * time.Minute, 72, false, 0},
		"every minute for less than the span": {time.Minute, 60, true, 1},
	} {
		t.Run(name, func(t *testing.T) {
			var r repairs
			var again []string
			tells := 0
			for i := range tc.n {
				var tell bool
				if again, tell = r.note("u", []string{"o a"}, start.Add(time.Duration(i)*tc.every)); tell {
					tells++
				}
			}
			if (len(again) > 0) != tc.again || tells != tc.tells {
				t.Errorf("again %v, told %d times; want %v, %d", again, tells, tc.again, tc.tells)
			}
		})
	}

	var r repairs
	for i := range repeatedRepairs {
		if again, _ := r.note("u", []string{"o " + string(rune('a'+i))}, start); len(again) > 0 {
			t.Errorf("another path each time: %v", again)
		}
		if again, _ := r.note("other", []string{"o a"}, start); i < repeatedRepairs-1 && len(again) > 0 {
			t.Errorf("another composition's repairs are counted: %v", again)
		}
	}
	r.note("u", nil, start.Add(2*repeatedRepairSpan))
	if n := len(r.by["u"].at); n != 0 {
		t.Errorf("%d quiet paths are kept", n)
	}
	if r.forget("u"); r.by["u"] != nil {
		t.Error("a deleted composition is still remembered")
	}
}

func TestRepairKeys(t *testing.T) {
	got := repairKeys(&helmconfig.ReconcileResult{ChangedObjects: []string{"a", "b"}, ChangedPaths: map[string][]string{"a": {"spec.x", "spec.y"}}})
	if want := []string{"a spec.x", "a spec.y", "b"}; !reflect.DeepEqual(got, want) {
		t.Errorf("%v", got)
	}
}

func TestRepairKeysOfASecret(t *testing.T) {
	got := repairKeys(&helmconfig.ReconcileResult{ChangedObjects: []string{"v1/Secret/ns/s", "v1/ConfigMap/ns/c"}, ChangedPaths: map[string][]string{
		"v1/Secret/ns/s":    {"data[SENTINEL]", "data.SENTINEL", "stringData[SENTINEL]", "metadata.labels[a]"},
		"v1/ConfigMap/ns/c": {"data[k]"}}})
	want := []string{"v1/ConfigMap/ns/c data[k]", "v1/Secret/ns/s data", "v1/Secret/ns/s metadata.labels[a]", "v1/Secret/ns/s stringData"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%v", got)
	}
}

// The line is a contract: an alert compares msg and reads the keys.
func TestRepairedAgainLine(t *testing.T) {
	var buf bytes.Buffer
	logRepairedAgain(logging.NewSlogLogger(slog.New(slog.NewJSONHandler(&buf, nil))), []string{"a spec.x", "a spec.y", "b"})
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("%q", lines)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &got); err != nil {
		t.Fatal(err)
	}
	delete(got, "time")
	want := map[string]any{"level": "WARN", "msg": "composition repaired again", "object": "a", "paths": []any{"spec.x", "spec.y"}, "repairs": float64(5)}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%v", got)
	}
}

// An increase can be seen only from a series that is there before the first count.
func TestRepeatedRepairsStartAtZero(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	m, err := metrics.New(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test"), logging.NewNopLogger(), "ctrl")
	if err != nil {
		t.Fatal(err)
	}
	m.StartRepeatedRepairs(context.Background())
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	for _, sm := range rm.ScopeMetrics {
		for _, mt := range sm.Metrics {
			if mt.Name == "composition_repeated_repairs_total" {
				if p := mt.Data.(metricdata.Sum[int64]).DataPoints; len(p) != 1 || p[0].Value != 0 {
					t.Errorf("%v", p)
				}
				return
			}
		}
	}
	t.Error("no series")
}

func TestIsRepair(t *testing.T) {
	mg := func(generation, judged int64) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{}}
		u.SetGeneration(generation)
		if judged > 0 {
			_ = unstructured.SetNestedField(u.Object, judged, "status", "observedGeneration")
		}
		return u
	}
	for name, tc := range map[string]struct {
		mg                *unstructured.Unstructured
		installed, wanted string
		want              bool
	}{
		"nothing new":              {mg(2, 2), "1.0.0", "1.0.0", true},
		"no version pinned":        {mg(2, 2), "1.0.0", "", true},
		"a new generation":         {mg(3, 2), "1.0.0", "1.0.0", false},
		"another chart version":    {mg(2, 2), "1.0.0", "1.1.0", false},
		"never judged":             {mg(1, 0), "1.0.0", "1.0.0", false},
		"no release to compare to": {mg(2, 2), "", "", false},
	} {
		if got := isRepair(tc.mg, tc.installed, tc.wanted); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}
