package archive

import (
	"context"
	"testing"

	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const digestCurrent = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const digestRecorded = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

// #846: the digest a controller renders by is the one recorded WITH the chart it renders. A retiring
// controller (an older version's) renders the chart core-provider recorded for that version; pairing it
// with the CURRENT spec's digest would fetch that older version by the new build's digest (or refuse it).
func TestChartForVersion_DigestIsTheResolvedCharts(t *testing.T) {
	cd := definition(true, map[string]any{"version": "v0-3-47", "served": true, "chart": map[string]any{
		"url": "oci://ghcr.io/x/glance", "version": "0.3.47", "digest": digestRecorded,
	}})
	spec := cd.Object["spec"].(map[string]any)["chart"].(map[string]any)
	spec["digest"] = digestCurrent

	cur, err := chartForVersion(cd, "v0-3-48")
	if err != nil || cur.digest != digestCurrent {
		t.Errorf("the current version's controller: digest %q, %v; want spec.chart.digest", cur.digest, err)
	}
	old, err := chartForVersion(cd, "v0-3-47")
	if err != nil || old.digest != digestRecorded {
		t.Errorf("an older version's controller: digest %q, %v; want the digest recorded with ITS chart", old.digest, err)
	}

	// Control: an older version recorded before the field has no digest, and does not inherit the
	// current one.
	cd2 := definition(true, recorded047)
	cd2.Object["spec"].(map[string]any)["chart"].(map[string]any)["digest"] = digestCurrent
	old2, err := chartForVersion(cd2, "v0-3-47")
	if err != nil || old2.digest != "" {
		t.Errorf("an older version recorded without a digest got %q (%v), want none", old2.digest, err)
	}
}

// Through Get: Info.ChartDigest is the digest of the chart the controller RENDERS, Info.DefinitionChartDigest
// the definition's current one. A retiring controller (composition at v2-0-3 while the definition is at
// v2-0-4) must not be handed the current digest for its older chart.
func TestGet_InfoCarriesTheRenderedChartsDigest(t *testing.T) {
	g, comp := pullGetter(t, "oci://registry.example/charts/fireworks-app", map[string]string{"name": "pull", "namespace": "demo-system"}, false, logging.NewNopLogger(),
		dockerSecret("demo-system", "pull", nil, map[string]map[string]any{"registry.example": {"auth": b64s("svc:tok")}}))
	res := g.dynamicClient.Resource(cdGVR).Namespace("demo-system")
	cd, err := res.Get(context.Background(), "fireworks-app", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(cd.Object, digestCurrent, "spec", "chart", "digest")
	_ = unstructured.SetNestedSlice(cd.Object, []any{map[string]any{
		"version": "v2-0-3", "served": true,
		"chart": map[string]any{"url": "oci://registry.example/charts/fireworks-app", "version": "2.0.3", "digest": digestRecorded},
	}}, "status", "managed", "versionInfo")
	if _, err := res.Update(context.Background(), cd, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	info, err := g.Get(comp)
	if err != nil || info.ChartDigest != digestCurrent || info.DefinitionChartDigest != digestCurrent {
		t.Fatalf("current: %+v, %v", info, err)
	}
	labels := comp.GetLabels()
	labels[compositionMeta.CompositionVersionLabel] = "v2-0-3"
	comp.SetAPIVersion("composition.krateo.io/v2-0-3")
	comp.SetLabels(labels)
	info, err = g.Get(comp)
	if err != nil || info.ChartDigest != digestRecorded || info.DefinitionChartDigest != digestCurrent {
		t.Fatalf("retiring: %+v, %v; want ChartDigest %s (its own) and DefinitionChartDigest %s", info, err, digestRecorded, digestCurrent)
	}
}
