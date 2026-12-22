//go:build envtest

package compositiondefinitions

// A values.schema.json number generates a number field with its default, measured on a real
// apiserver: admission of 7.5 / "7.5" / omitted, the formats the apiserver accepts on a number, and
// the compatibility of an already-served version (kept as served, not rewritten in place; the next
// chart version gets the number).

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/core-provider/internal/envtestreap"
	crdtools "github.com/krateo-platformops/core-provider/internal/tools/crd"
	"github.com/krateo-platformops/core-provider/internal/tools/crd/generation"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func numberEnv(t *testing.T) (client.Client, dynamic.Interface) {
	t.Helper()
	env := &envtest.Environment{}
	cfg, err := envtestreap.Start(env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = envtestreap.Stop(env) })
	scheme := runtime.NewScheme()
	if err := apiextensionsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cl, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return cl, dynamic.NewForConfigOrDie(cfg)
}

func waitServed(t *testing.T, dyn dynamic.Interface, gvr schema.GroupVersionResource) {
	t.Helper()
	if err := wait.PollUntilContextTimeout(context.Background(), 200*time.Millisecond, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		_, err := dyn.Resource(gvr).Namespace("default").List(ctx, metav1.ListOptions{})
		return err == nil, nil
	}); err != nil {
		t.Fatalf("%s never served", gvr)
	}
}

func crOf(gvk schema.GroupVersionKind, name string, spec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gvk.GroupVersion().String(), "kind": gvk.Kind,
		"metadata": map[string]any{"name": name, "namespace": "default"},
		"spec":     spec,
	}}
}

func TestEnvtest_NumberStaysNumber_Admission(t *testing.T) {
	cl, dyn := numberEnv(t)
	ctx := context.Background()

	spec := chartWith(t, numberChartSchema, numberChartValues)
	gvk := schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v1-0-0", Kind: "NumberAdmission"}
	g, invalid, err := generatedFromChart(spec, gvk)
	if err != nil {
		t.Fatal(err)
	}
	if len(invalid) != 0 {
		t.Fatalf("values.yaml refused: %+v", invalid)
	}
	gvr, err := crdtools.ApplyOrUpdateCRD(ctx, cl, dyn, g.CRD.DeepCopy())
	if err != nil {
		t.Fatal(err)
	}
	waitServed(t, dyn, gvr)
	res := dyn.Resource(gvr).Namespace("default")

	// 7.5 is accepted.
	if _, err := res.Create(ctx, crOf(gvk, "number", map[string]any{"credits": map[string]any{"trialUsd": 7.5, "standardMonthlyUsd": int64(40)}}), metav1.CreateOptions{}); err != nil {
		t.Errorf("a number 7.5 is refused: %v", err)
	}
	// "7.5" is rejected: it is a string, and helm's own values.schema.json refuses it as well.
	_, err = res.Create(ctx, crOf(gvk, "string", map[string]any{"credits": map[string]any{"trialUsd": "7.5"}}), metav1.CreateOptions{})
	if err == nil || !strings.Contains(err.Error(), "Invalid value") {
		t.Errorf("the string \"7.5\" was not refused as an invalid value: %v", err)
	}
	// exclusiveMinimum 0 is enforced on the number.
	if _, err = res.Create(ctx, crOf(gvk, "zero", map[string]any{"credits": map[string]any{"trialUsd": int64(0)}}), metav1.CreateOptions{}); err == nil {
		t.Error("0 was admitted although exclusiveMinimum is 0")
	}
	// An omitted value takes the default.
	got, err := res.Create(ctx, crOf(gvk, "omitted", map[string]any{"credits": map[string]any{}}), metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	trial, _, _ := unstructured.NestedFieldNoCopy(got.Object, "spec", "credits", "trialUsd")
	std, _, _ := unstructured.NestedFieldNoCopy(got.Object, "spec", "credits", "standardMonthlyUsd")
	if fmt.Sprint(trial) != "7.5" || fmt.Sprint(std) != "40" {
		t.Errorf("omitted values read back trialUsd=%v standardMonthlyUsd=%v, want 7.5 and 40", trial, std)
	}
	// The whole `credits` object omitted is defaulted too (the parent default is materialized).
	got, err = res.Create(ctx, crOf(gvk, "nocredits", map[string]any{}), metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if v, _, _ := unstructured.NestedFieldNoCopy(got.Object, "spec", "credits", "trialUsd"); fmt.Sprint(v) != "7.5" {
		t.Errorf("with credits omitted entirely, trialUsd reads %v, want 7.5", v)
	}
}

// What the apiserver does with a `format` on a number. Measured here rather than assumed: for each
// format a CRD is generated from `{type: number, format: F}`, applied, and a CR with 1.5 created.
func TestEnvtest_NumberStaysNumber_FormatsOnANumber(t *testing.T) {
	cl, dyn := numberEnv(t)
	ctx := context.Background()

	for i, f := range []string{"float", "double", "decimal", "int32", "int64", "currency", "x-anything"} {
		sch := fmt.Sprintf(`{"type":"object","properties":{"n":{"type":"number","format":%q}}}`, f)
		gvk := schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v1-0-0", Kind: fmt.Sprintf("NumFmt%d", i)}
		crd, err := generation.GenerateCRD([]byte(sch), gvk)
		if err != nil {
			t.Fatalf("format %q: generate: %v", f, err)
		}
		gvr, err := crdtools.ApplyOrUpdateCRD(ctx, cl, dyn, crd.DeepCopy())
		if err != nil {
			t.Errorf("format %q: the apiserver refused the CRD: %v", f, err)
			continue
		}
		waitServed(t, dyn, gvr)
		var live apiextensionsv1.CustomResourceDefinition
		if err := cl.Get(ctx, client.ObjectKey{Name: crd.Name}, &live); err != nil {
			t.Fatal(err)
		}
		warn := ""
		for _, c := range live.Status.Conditions {
			if c.Type != apiextensionsv1.Established && c.Type != apiextensionsv1.NamesAccepted && c.Status == apiextensionsv1.ConditionTrue {
				warn += string(c.Type) + " "
			}
		}
		n := live.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["n"]
		_, errNum := dyn.Resource(gvr).Namespace("default").Create(ctx, crOf(gvk, "num", map[string]any{"n": 1.5}), metav1.CreateOptions{})
		_, errStr := dyn.Resource(gvr).Namespace("default").Create(ctx, crOf(gvk, "str", map[string]any{"n": "1.5"}), metav1.CreateOptions{})
		b, _ := json.Marshal(n)
		t.Logf("format %-10q served as %s; CR n=1.5 -> %v; CR n=\"1.5\" -> refused=%v; extra true conditions: [%s]", f, b, errNum, errStr != nil, warn)
		if n.Type != "number" || n.Format != f {
			t.Errorf("format %q: served schema %s", f, b)
		}
		if errNum != nil {
			t.Errorf("format %q: 1.5 refused: %v", f, errNum)
		}
		if errStr == nil {
			t.Errorf("format %q: \"1.5\" admitted on a number", f)
		}
	}
}

// Compatibility: an already-served version is NOT rewritten in place. The CRD served on the demo cluster
// has `{type: string, minimum: 0, exclusiveMinimum: true}` and no default for each credits field;
// string -> number is not provably looser, so it is kept (GeneratedSchemaNotLooser). The next chart
// version, a new CRD version, gets the number and its default.
func TestEnvtest_NumberStaysNumber_ServedVersionIsKept_NextVersionGetsNumber(t *testing.T) {
	cl, dyn := numberEnv(t)
	ctx := context.Background()

	spec := chartWith(t, numberChartSchema, numberChartValues)
	gvk1 := schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v1-0-0", Kind: "NumberCompat"}
	gvk2 := gvk1
	gvk2.Version = "v2-0-0"

	// The served v1, exactly as the generator rendered it before the fix.
	g1, _, err := generatedFromChart(spec, gvk1)
	if err != nil {
		t.Fatal(err)
	}
	old := g1.CRD.DeepCopy()
	sp := old.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	credits := sp.Properties["credits"]
	for name, n := range credits.Properties {
		n.Type, n.Default = "string", nil
		credits.Properties[name] = n
	}
	sp.Properties["credits"] = credits
	old.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"] = sp
	gvr, err := crdtools.ApplyOrUpdateCRD(ctx, cl, dyn, old.DeepCopy())
	if err != nil {
		t.Fatal(err)
	}
	waitServed(t, dyn, gvr)
	servedType := func(version, field string) (string, bool) {
		t.Helper()
		var c apiextensionsv1.CustomResourceDefinition
		if err := cl.Get(ctx, client.ObjectKey{Name: old.Name}, &c); err != nil {
			t.Fatal(err)
		}
		for _, v := range c.Spec.Versions {
			if v.Name == version {
				n := v.Schema.OpenAPIV3Schema.Properties["spec"].Properties["credits"].Properties[field]
				return n.Type, n.Default != nil
			}
		}
		t.Fatalf("version %s is not served", version)
		return "", false
	}
	if ty, hasDef := servedType("v1-0-0", "trialUsd"); ty != "string" || hasDef {
		t.Fatalf("premise: served v1 trialUsd is type %q default=%v, want the pre-fix string/no default", ty, hasDef)
	}

	// The same chart version regenerated with the fix: the decision, then the production write.
	fixed, _, err := generatedFromChart(spec, gvk1)
	if err != nil {
		t.Fatal(err)
	}
	var live apiextensionsv1.CustomResourceDefinition
	if err := cl.Get(ctx, client.ObjectKey{Name: old.Name}, &live); err != nil {
		t.Fatal(err)
	}
	cond, refresh, drift, err := specDriftDecision(&live, fixed.CRD)
	if err != nil {
		t.Fatal(err)
	}
	if cond.Reason != "GeneratedSchemaNotLooser" || refresh || drift.Looser() || drift.DefaultsOnly || drift.DefaultsAndLooser {
		t.Fatalf("string -> number must be NotLooser: reason=%s refresh=%v drift=%+v", cond.Reason, refresh, drift)
	}
	if !strings.Contains(cond.Message, "trialUsd.type: changed") {
		t.Errorf("the reason must name the field: %s", cond.Message)
	}
	t.Logf("reason: %s: %s", cond.Reason, cond.Message)
	if _, err := crdtools.ApplyOrUpdateCRD(ctx, cl, dyn, fixed.CRD.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"trialUsd", "standardMonthlyUsd"} {
		if ty, hasDef := servedType("v1-0-0", f); ty != "string" || hasDef {
			t.Errorf("v1 %s was rewritten in place: type %q default=%v, want string / none", f, ty, hasDef)
		}
	}
	// v1 still admits what it admitted (a string).
	if _, err := dyn.Resource(gvr).Namespace("default").Create(ctx, crOf(gvk1, "v1-string", map[string]any{"credits": map[string]any{"trialUsd": "7.5"}}), metav1.CreateOptions{}); err != nil {
		t.Errorf("served v1 no longer admits the string it admitted: %v", err)
	}

	// The next chart version: a new CRD version with the number and its default.
	g2, _, err := generatedFromChart(spec, gvk2)
	if err != nil {
		t.Fatal(err)
	}
	gvr2, err := crdtools.ApplyOrUpdateCRD(ctx, cl, dyn, g2.CRD.DeepCopy())
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"trialUsd", "standardMonthlyUsd"} {
		if ty, hasDef := servedType("v2-0-0", f); ty != "number" || !hasDef {
			t.Errorf("v2 %s: type %q default=%v, want number with a default", f, ty, hasDef)
		}
		if ty, _ := servedType("v1-0-0", f); ty != "string" {
			t.Errorf("adding v2 changed v1 %s to %q", f, ty)
		}
	}
	waitServed(t, dyn, gvr2)
	got, err := dyn.Resource(gvr2).Namespace("default").Create(ctx, crOf(gvk2, "v2-omitted", map[string]any{"credits": map[string]any{}}), metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if v, _, _ := unstructured.NestedFieldNoCopy(got.Object, "spec", "credits", "trialUsd"); fmt.Sprint(v) != "7.5" {
		t.Errorf("v2 omitted trialUsd reads %v, want 7.5", v)
	}
	if _, err := dyn.Resource(gvr2).Namespace("default").Create(ctx, crOf(gvk2, "v2-string", map[string]any{"credits": map[string]any{"trialUsd": "7.5"}}), metav1.CreateOptions{}); err == nil {
		t.Error("v2 admitted the string \"7.5\" on a number")
	}
}
