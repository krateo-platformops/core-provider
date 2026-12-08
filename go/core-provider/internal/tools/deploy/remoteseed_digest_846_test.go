package deploy

import (
	"testing"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// #846: the shadow CompositionDefinition a remote target's controller reads is the chart spec encoded
// the way SeedRemoteTarget encodes it (runtime.DefaultUnstructuredConverter.ToUnstructured(opts.Chart)).
// A digest dropped there would leave the spoke's cdc, which reads spec.chart.digest from the shadow,
// rendering by version while the hub's definition says it is pinned.
func TestShadowChartSpecCarriesTheDigest(t *testing.T) {
	const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&v1alpha1.ChartInfo{Url: "oci://x/demo", Version: "1.0.0", Digest: digest})
	if err != nil {
		t.Fatal(err)
	}
	got, found, _ := unstructured.NestedString(m, "digest")
	if !found || got != digest {
		t.Errorf("shadow spec.chart.digest = %q (found %v), want %q", got, found, digest)
	}
	// Control: an unpinned chart carries none, so the spoke's cdc reads an unpinned definition.
	m, _ = runtime.DefaultUnstructuredConverter.ToUnstructured(&v1alpha1.ChartInfo{Url: "oci://x/demo", Version: "1.0.0"})
	if _, found, _ := unstructured.NestedString(m, "digest"); found {
		t.Error("an unpinned chart's shadow carries a digest")
	}
}
