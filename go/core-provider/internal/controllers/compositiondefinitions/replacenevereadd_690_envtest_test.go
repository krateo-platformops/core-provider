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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
)

// selfservice's shape (the #686 regression in 2.13.137 to 2.13.140): the chart forbids users from
// setting platform-owned keys with CEL (`!has(self.vcluster)`), its values.schema.json declares NO
// default for `vcluster` or `global` (only openstackScope has one), and its values.yaml sets all
// three. 2.13.130's CRD had no default on vcluster/global; 2.13.137's added them, so the apiserver
// defaulted them BEFORE validation and every CR was rejected.
const (
	selfserviceSchema = `{"type":"object","properties":{` +
		`"openstackScope":{"type":"object","properties":{"name":{"type":"string","default":"schema-name"}}},` +
		`"vcluster":{"type":"object"},` +
		`"global":{"type":"object","properties":{"imageRegistry":{"type":"string"}}}}}`
	selfserviceValues = "openstackScope:\n  name: values-name\nvcluster:\n  enabled: true\n  sync:\n    nodes: true\nglobal:\n  imageRegistry: registry.example\n"
)

// withSelfserviceCEL adds the chart's CEL rules to the spec schema of crd's only version. They are
// added to the generated CRD, the way the chart's schema would carry them.
func withSelfserviceCEL(crd *apiextensionsv1.CustomResourceDefinition) {
	s := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	s.XValidations = apiextensionsv1.ValidationRules{
		{Rule: "!has(self.vcluster)", Message: "vcluster is platform-owned"},
		{Rule: "!has(self.global)", Message: "global is platform-owned"},
	}
	crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"] = s
}

// as2_13_137 puts back what 2.13.137's generator did: values.yaml's value as the default at EVERY leaf
// it sets, the schema declaring a default or not. `vcluster` is a free-form object (a leaf), so its
// default became the whole values.yaml map; `global.imageRegistry` got its string. It is the CONTROL
// arm only: it reconstructs the defect so the test can show the harness rejects what it produced.
func as2_13_137(crd *apiextensionsv1.CustomResourceDefinition) {
	s := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	set := func(p apiextensionsv1.JSONSchemaProps, raw string) apiextensionsv1.JSONSchemaProps {
		p.Default = &apiextensionsv1.JSON{Raw: []byte(raw)}
		return p
	}
	s.Properties["vcluster"] = set(s.Properties["vcluster"], `{"enabled":true,"sync":{"nodes":true}}`)
	gl := s.Properties["global"]
	gl.Properties["imageRegistry"] = set(gl.Properties["imageRegistry"], `"registry.example"`)
	s.Properties["global"] = gl
	crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"] = s
}

// createCR creates a CR with spec in ns, retrying only while the CRD is not yet serving (NotFound).
// Any other error, a validation rejection included, is returned.
func createCR(ctx context.Context, dyn dynamic.Interface, gvr schema.GroupVersionResource, kind, ns, name string, spec map[string]any) (*unstructured.Unstructured, error) {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gvr.GroupVersion().String(), "kind": kind,
		"metadata": map[string]any{"name": name, "namespace": ns},
		"spec":     spec,
	}}
	var out *unstructured.Unstructured
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		c, err := dyn.Resource(gvr).Namespace(ns).Create(ctx, obj.DeepCopy(), metav1.CreateOptions{})
		if err != nil {
			lastErr = err
			if apierrors.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}
		out = c
		return true, nil
	})
	if err != nil {
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, err
	}
	return out, nil
}

func selfserviceChart(t *testing.T, name string) (chart.SpecSchemaResult, schema.GroupVersionKind) {
	t.Helper()
	pkg, err := chartfs.FromReader(bytes.NewReader(chartTGZWithSchema(t, name, selfserviceSchema, selfserviceValues)), "test://"+name+"-0.1.0.tgz")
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
	return spec, gvk
}

// #686 follow-up, on a real apiserver: with `!has(self.vcluster)` on the spec, a CR that omits
// vcluster is ACCEPTED by the CRD this generator produces (values.yaml sets vcluster, the schema
// declares no default for it), and a CR that sets it is still REJECTED (the rule is live). The
// control, a CRD with the 2.13.137 added defaults, rejects the very same CR.
func TestEnvtest_690_ACelHasRuleOnAKeyWithoutASchemaDefaultAcceptsACRThatOmitsIt(t *testing.T) {
	ctx := context.Background()
	cl, dyn := startAddEnv(t)
	if err := cl.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-690"}}); err != nil {
		t.Fatal(err)
	}

	apply := func(name string, mutate func(*apiextensionsv1.CustomResourceDefinition)) (schema.GroupVersionResource, schema.GroupVersionKind) {
		spec, gvk := selfserviceChart(t, name)
		gen, _, err := generatedFromChart(spec, gvk)
		if err != nil {
			t.Fatal(err)
		}
		crd := gen.CRD.DeepCopy()
		withSelfserviceCEL(crd)
		if mutate != nil {
			mutate(crd)
		}
		cr := &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team-690"}}
		cr.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: "test://" + name + "-0.1.0.tgz", Version: "0.1.0"}
		gvr, err := newExternal(cl, dyn).applyCompositionCRD(ctx, cr, gvk, crd)
		if err != nil {
			t.Fatalf("applyCompositionCRD: %v", err)
		}
		return gvr, gvk
	}

	// The generator under test.
	gvr, gvk := apply("selfservice", nil)
	got, err := createCR(ctx, dyn, gvr, gvk.Kind, "team-690", "omits-vcluster", map[string]any{})
	if err != nil {
		t.Fatalf("a CR omitting vcluster was refused by the generated CRD: %v", err)
	}
	specOut, _ := json.Marshal(got.Object["spec"])
	t.Logf("ACCEPTED, stored spec (created with spec: {}): %s", specOut)
	if _, found, _ := unstructured.NestedFieldNoCopy(got.Object, "spec", "vcluster"); found {
		t.Fatalf("vcluster was defaulted onto the CR: %s", specOut)
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(got.Object, "spec", "global"); found {
		t.Fatalf("global was defaulted onto the CR: %s", specOut)
	}
	// The one default the schema DECLARED is replaced by values.yaml's, as in #686.
	if n, _, _ := unstructured.NestedString(got.Object, "spec", "openstackScope", "name"); n != "values-name" {
		t.Fatalf("openstackScope.name = %q, want values.yaml's \"values-name\" (replaced); spec=%s", n, specOut)
	}
	// The rule is live: a CR that sets vcluster is refused, so the acceptance above is not vacuous.
	_, err = createCR(ctx, dyn, gvr, gvk.Kind, "team-690", "sets-vcluster", map[string]any{"vcluster": map[string]any{"enabled": true}})
	if !apierrors.IsInvalid(err) {
		t.Fatalf("a CR setting vcluster must be refused by the CEL rule; err = %v", err)
	}

	// Control: the same chart with 2.13.137's added defaults refuses the CR that omits vcluster.
	gvr2, gvk2 := apply("selfold", as2_13_137)
	_, err = createCR(ctx, dyn, gvr2, gvk2.Kind, "team-690", "omits-vcluster", map[string]any{})
	if !apierrors.IsInvalid(err) {
		t.Fatalf("control: the CRD with the added defaults must refuse a CR omitting vcluster (the defect); err = %v", err)
	}
	t.Logf("CONTROL (2.13.137's added defaults) refuses the same CR: %v", err)
}

// #686 follow-up: clusters running 2.13.137 to 2.13.140 serve a CRD that carries ADDED defaults. The
// generator no longer produces them, which is a defaults-only difference, so the in-place rewrite
// takes it at the same chart version; existing compositions' helm values are byte-identical.
func TestEnvtest_690_AddedDefaultsAreRemovedInPlaceAndNoCompositionsHelmValuesChange(t *testing.T) {
	ctx := context.Background()
	cl, dyn := startAddEnv(t)

	spec, gvk := selfserviceChart(t, "cleanup")
	gen, _, err := generatedFromChart(spec, gvk)
	if err != nil {
		t.Fatal(err)
	}
	// 1. The served CRD: the generated one with 2.13.137's added defaults (no CEL, so compositions can exist).
	old := gen.CRD.DeepCopy()
	as2_13_137(old)
	cr := &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Name: "cleanup", Namespace: "team-690c"}}
	cr.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: "test://cleanup-0.1.0.tgz", Version: "0.1.0"}
	ext := newExternal(cl, dyn)
	gvr, err := ext.applyCompositionCRD(ctx, cr, gvk, old.DeepCopy())
	if err != nil {
		t.Fatalf("applying the old CRD: %v", err)
	}
	if err := cl.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-690c-instances"}}); err != nil {
		t.Fatal(err)
	}
	create := func(name string, s map[string]any) {
		t.Helper()
		if _, err := createCR(ctx, dyn, gvr, gvk.Kind, "team-690c-instances", name, s); err != nil {
			t.Fatalf("creating %s: %v", name, err)
		}
	}
	read := func(name string) map[string]any {
		t.Helper()
		o, err := dyn.Resource(gvr).Namespace("team-690c-instances").Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		s, _ := o.Object["spec"].(map[string]any)
		return s
	}
	specJSON := func(s map[string]any) string { b, _ := json.Marshal(s); return string(b) }
	create("omits", map[string]any{})
	create("explicit", map[string]any{"vcluster": map[string]any{"enabled": false}})
	beforeOmits, beforeExplicit := read("omits"), read("explicit")
	hvBeforeOmits := helmValues(t, selfserviceValues, beforeOmits)
	hvBeforeExplicit := helmValues(t, selfserviceValues, beforeExplicit)
	t.Logf("BEFORE spec omits=%s explicit=%s", specJSON(beforeOmits), specJSON(beforeExplicit))
	if v, _, _ := unstructured.NestedBool(beforeOmits, "vcluster", "enabled"); !v {
		t.Fatalf("premise: the served CRD must have defaulted vcluster onto the composition that omitted it; spec=%s", specJSON(beforeOmits))
	}

	// 2. The production decision against the SERVED CRD, then Update's write at the same chart version.
	live := &apiextensionsv1.CustomResourceDefinition{}
	if err := cl.Get(ctx, types.NamespacedName{Name: old.Name}, live); err != nil {
		t.Fatal(err)
	}
	cond, refresh, drift, err := specDriftDecision(live, gen.CRD)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("decision before: %s/%s refresh=%v defaultsOnly=%v: %s", cond.Status, cond.Reason, refresh, drift.DefaultsOnly, cond.Message)
	if cond.Reason != "LooserSchemaPending" || !refresh || !drift.DefaultsOnly {
		t.Fatalf("decision = %s refresh=%v defaultsOnly=%v (%s), want LooserSchemaPending, true, true", cond.Reason, refresh, drift.DefaultsOnly, cond.Message)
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
		t.Fatalf("after the rewrite: %s/%s refresh=%v (%s), want True/Current at the same chart version", cond.Status, cond.Reason, refresh, cond.Message)
	}
	served := live.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	if d := served.Properties["vcluster"].Default; d != nil {
		t.Fatalf("the served vcluster still carries an added default: %s", d.Raw)
	}
	if d := served.Properties["global"].Properties["imageRegistry"].Default; d != nil {
		t.Fatalf("the served global.imageRegistry still carries an added default: %s", d.Raw)
	}

	// 3. After: the stored values are as stored, helm's values byte-identical, and a new composition
	// is no longer given the added keys.
	afterOmits, afterExplicit := read("omits"), read("explicit")
	hvAfterOmits := helmValues(t, selfserviceValues, afterOmits)
	hvAfterExplicit := helmValues(t, selfserviceValues, afterExplicit)
	t.Logf("AFTER  spec omits=%s explicit=%s", specJSON(afterOmits), specJSON(afterExplicit))
	if !bytes.Equal(hvBeforeOmits, hvAfterOmits) {
		t.Fatalf("helm values changed for omits:\n before %s\n after  %s", hvBeforeOmits, hvAfterOmits)
	}
	if !bytes.Equal(hvBeforeExplicit, hvAfterExplicit) {
		t.Fatalf("helm values changed for explicit:\n before %s\n after  %s", hvBeforeExplicit, hvAfterExplicit)
	}
	create("fresh", map[string]any{})
	fresh := read("fresh")
	t.Logf("fresh composition after the rewrite: %s", specJSON(fresh))
	for _, k := range []string{"vcluster", "global"} {
		if _, found := fresh[k]; found {
			t.Fatalf("a new composition was given %s by a default; spec=%s", k, specJSON(fresh))
		}
	}
	// Helm fills them from values.yaml at render, which is what a `helm install` does.
	var hv map[string]any
	if err := json.Unmarshal(helmValues(t, selfserviceValues, fresh), &hv); err != nil {
		t.Fatal(err)
	}
	if v, _, _ := unstructured.NestedBool(hv, "vcluster", "enabled"); !v {
		t.Fatalf("helm's merged values for the new composition lack values.yaml's vcluster: %v", hv)
	}
}
