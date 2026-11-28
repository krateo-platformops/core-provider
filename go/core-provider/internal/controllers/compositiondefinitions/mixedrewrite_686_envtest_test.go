//go:build envtest

package compositiondefinitions

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/chart"
	"github.com/krateo-platformops/core-provider/internal/tools/chart/chartfs"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
)

const (
	mixedSchema = `{"type":"object","properties":{` +
		`"replicas":{"type":"integer"},` +
		`"extraEnvVars":{"type":"array","items":{}},` +
		`"quota":{"type":"object","properties":{"enabled":{"type":"boolean","default":false}}}}}`
	mixedValues = "replicas: 3\nextraEnvVars: []\nquota:\n  enabled: true\n"
)

// oldGeneration re-renders a CURRENT spec schema the way core-provider rendered it before
// plumbing#186 and #686 (the krateo-057 rds-chart situation): an untyped `items` node carries
// `type: object` beside the preserve flag, and no values.yaml default is applied. It works on a
// copy and reports how many of each it touched, so the test can say its premise held.
func oldGeneration(s *apiextensionsv1.JSONSchemaProps) (typedItems, strippedDefaults int) {
	var walk func(p *apiextensionsv1.JSONSchemaProps, inProps bool)
	walk = func(p *apiextensionsv1.JSONSchemaProps, inProps bool) {
		if p.Default != nil {
			p.Default = nil
			strippedDefaults++
		}
		if p.Items != nil && p.Items.Schema != nil {
			it := p.Items.Schema
			if it.Type == "" && it.XPreserveUnknownFields != nil && *it.XPreserveUnknownFields {
				it.Type = "object"
				typedItems++
			}
			walk(it, false)
		}
		for k, c := range p.Properties {
			walk(&c, true)
			p.Properties[k] = c
		}
	}
	walk(s, false)
	return
}

// #686, defaults AND a provable loosening together (krateo-057 rds-chart). The served CRD is
// rendered the old way (items `{type: object, preserve}`, no defaults), compositions exist, then the
// production decision and write run with the same chart version. The CRD is rewritten in place and
// the values handed to helm for every existing composition are byte-identical before and after.
func TestEnvtest_686_MixedDefaultsAndLooseningRewriteChangesNoCompositionsHelmValues(t *testing.T) {
	ctx := context.Background()
	cl, dyn := startAddEnv(t)

	pkg, err := chartfs.FromReader(bytes.NewReader(chartTGZWithSchema(t, "mixed", mixedSchema, mixedValues)), "test://mixed-0.1.0.tgz")
	if err != nil {
		t.Fatal(err)
	}
	spec, err := chart.SpecSchema(pkg.FS(), pkg.RootDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	gvk, err := chart.ChartGroupVersionKind(pkg.FS(), pkg.RootDir())
	if err != nil {
		t.Fatal(err)
	}
	gen, _, err := generatedFromChart(spec, gvk)
	if err != nil {
		t.Fatal(err)
	}

	// 1. The OLD CRD: the current render with the old generator's two traits put back.
	old := gen.CRD.DeepCopy()
	oldSpec := old.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	typed, stripped := oldGeneration(&oldSpec)
	old.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"] = oldSpec
	if typed == 0 || stripped == 0 {
		t.Fatalf("premise: the old render must differ in both classes (typed items %d, stripped defaults %d)", typed, stripped)
	}
	cr := &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Name: "mixed", Namespace: "team-686m"}}
	cr.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: "test://mixed-0.1.0.tgz", Version: "0.1.0"}
	ext := newExternal(cl, dyn)
	gvr, err := ext.applyCompositionCRD(ctx, cr, gvk, old.DeepCopy())
	if err != nil {
		t.Fatalf("applying the old CRD: %v", err)
	}
	if err := cl.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-686m-instances"}}); err != nil {
		t.Fatal(err)
	}
	create := func(name string, spec map[string]any) {
		t.Helper()
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": gvr.GroupVersion().String(), "kind": gvk.Kind,
			"metadata": map[string]any{"name": name, "namespace": "team-686m-instances"},
			"spec":     spec,
		}}
		if err := wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, 30*time.Second, true, func(ctx context.Context) (bool, error) {
			_, err := dyn.Resource(gvr).Namespace("team-686m-instances").Create(ctx, obj.DeepCopy(), metav1.CreateOptions{})
			return err == nil, nil
		}); err != nil {
			t.Fatalf("creating %s", name)
		}
	}
	create("omits", map[string]any{})
	create("explicit", map[string]any{
		"replicas":     int64(5),
		"extraEnvVars": []any{map[string]any{"name": "A", "value": "b"}},
		"quota":        map[string]any{"enabled": true},
	})
	read := func(name string) map[string]any {
		t.Helper()
		o, err := dyn.Resource(gvr).Namespace("team-686m-instances").Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		s, _ := o.Object["spec"].(map[string]any)
		return s
	}
	specJSON := func(s map[string]any) string { b, _ := json.Marshal(s); return string(b) }
	beforeOmits, beforeExplicit := read("omits"), read("explicit")
	hvBeforeOmits := helmValues(t, mixedValues, beforeOmits)
	hvBeforeExplicit := helmValues(t, mixedValues, beforeExplicit)
	t.Logf("BEFORE spec omits=%s explicit=%s", specJSON(beforeOmits), specJSON(beforeExplicit))
	t.Logf("BEFORE helm values omits=%s explicit=%s", hvBeforeOmits, hvBeforeExplicit)

	// 2. The production decision against the SERVED CRD.
	live := &apiextensionsv1.CustomResourceDefinition{}
	if err := cl.Get(ctx, types.NamespacedName{Name: old.Name}, live); err != nil {
		t.Fatal(err)
	}
	cond, refresh, drift, err := specDriftDecision(live, gen.CRD)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("decision before: %s/%s refresh=%v defaultsOnly=%v mixed=%v: %s", cond.Status, cond.Reason, refresh, drift.DefaultsOnly, drift.DefaultsAndLooser, cond.Message)
	if cond.Reason != "LooserSchemaPending" || !refresh || drift.DefaultsOnly || !drift.DefaultsAndLooser {
		t.Fatalf("decision = %s refresh=%v defaultsOnly=%v mixed=%v, want LooserSchemaPending, true, false, true", cond.Reason, refresh, drift.DefaultsOnly, drift.DefaultsAndLooser)
	}
	if _, err := ext.applyCompositionCRD(ctx, cr, gvk, gen.CRD.DeepCopy()); err != nil {
		t.Fatalf("the rewrite: %v", err)
	}
	if err := cl.Get(ctx, types.NamespacedName{Name: old.Name}, live); err != nil {
		t.Fatal(err)
	}
	cond, refresh, _, err = specDriftDecision(live, gen.CRD)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("decision after: %s/%s refresh=%v", cond.Status, cond.Reason, refresh)
	if cond.Reason != "Current" || cond.Status != metav1.ConditionTrue || refresh {
		t.Fatalf("after the rewrite: %s/%s refresh=%v (%s), want True/Current without a chart change", cond.Status, cond.Reason, refresh, cond.Message)
	}

	// 3. After: stored values unchanged, helm values byte-identical.
	afterOmits, afterExplicit := read("omits"), read("explicit")
	hvAfterOmits := helmValues(t, mixedValues, afterOmits)
	hvAfterExplicit := helmValues(t, mixedValues, afterExplicit)
	t.Logf("AFTER  spec omits=%s explicit=%s", specJSON(afterOmits), specJSON(afterExplicit))
	t.Logf("AFTER  helm values omits=%s explicit=%s", hvAfterOmits, hvAfterExplicit)
	if !bytes.Equal(hvBeforeOmits, hvAfterOmits) {
		t.Fatalf("helm values changed for omits:\n before %s\n after  %s", hvBeforeOmits, hvAfterOmits)
	}
	if !bytes.Equal(hvBeforeExplicit, hvAfterExplicit) {
		t.Fatalf("helm values changed for explicit:\n before %s\n after  %s", hvBeforeExplicit, hvAfterExplicit)
	}
	// The served schema is now the generated one, items included.
	var sawItems bool
	for _, p := range live.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties {
		if p.Items != nil && p.Items.Schema != nil && p.Items.Schema.Type == "" {
			sawItems = true
		}
	}
	if !sawItems {
		t.Fatalf("the served items node must have lost type: object")
	}
}
