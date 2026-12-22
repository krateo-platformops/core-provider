//go:build envtest

package policy

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/core-provider/internal/envtestreap"
	crdutils "github.com/krateo-platformops/core-provider/internal/tools/crd/generation"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// #776 on a REAL apiserver. A values.schema.json number|string union is an untyped CRD field (the
// apiserver refuses a CEL rule on it, which this PR measured first), and the generated
// ValidatingAdmissionPolicy narrows it to a number or a string. This test proves, with the
// apiserver's own admission, that:
//   - the untyped CRD alone admits a bool (the control: the refusal below is the policy's);
//   - 3, 0.001 and "128Mi" are admitted and true, {} and [] are refused AT ADMISSION with the path in
//     the message, on a plain field and inside an array item (defaultAlerts.alerts[].threshold);
//   - an UPDATE is judged too, and a write to the status subresource is not;
//   - the binding's actions change what happens (Warn admits, Deny refuses);
//   - a changed path set updates the policy, and deleting the CRD's policies lifts the refusal.
const schema776 = `{
  "type": "object",
  "properties": {
    "threshold": {"anyOf": [{"type": "number"}, {"type": "string"}], "default": 1},
    "resources": {"type": "object", "properties": {"requests": {"type": "object", "properties": {
      "cpu": {"oneOf": [{"type": "number"}, {"type": "string"}]}
    }}}},
    "defaultAlerts": {"type": "object", "properties": {"alerts": {"type": "array", "items": {"type": "object", "properties": {
      "name": {"type": "string"},
      "threshold": {"anyOf": [{"type": "number"}, {"type": "string"}]}
    }}}}},
    "limits": {"type": "object", "additionalProperties": {"anyOf": [{"type": "number"}, {"type": "string"}]}},
    "port": {"oneOf": [{"type": "integer"}, {"type": "string"}]},
    "plain": {"type": "string"},
    "my-key": {"anyOf": [{"type": "number"}, {"type": "string"}]},
    "a__b": {"anyOf": [{"type": "number"}, {"type": "string"}]},
    "in": {"anyOf": [{"type": "number"}, {"type": "string"}]},
    "x.y": {"anyOf": [{"type": "number"}, {"type": "string"}]},
    "9lead": {"anyOf": [{"type": "number"}, {"type": "string"}]},
    "nested": {"type": "object", "properties": {"my-key": {"anyOf": [{"type": "number"}, {"type": "string"}]}}}
  }
}`

// schema776Wider adds one more union, to prove a changed path set updates the policy.
const schema776Wider = `{
  "type": "object",
  "properties": {
    "threshold": {"anyOf": [{"type": "number"}, {"type": "string"}], "default": 1},
    "extra": {"anyOf": [{"type": "number"}, {"type": "string"}]}
  }
}`

func TestNumberOrStringPolicyOnARealApiserverEnvtest(t *testing.T) {
	t.Attr("okf-feature", "number-or-string-policy")
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("KUBEBUILDER_ASSETS is not set: this test exists to run against a real apiserver, and a skip would read as a pass")
	}
	env := &envtest.Environment{}
	cfg, err := envtestreap.Start(env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = envtestreap.Stop(env) })
	sc := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(sc)
	_ = apiextensionsv1.AddToScheme(sc)
	cl, err := client.New(cfg, client.Options{Scheme: sc})
	if err != nil {
		t.Fatal(err)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	gvk := schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v1", Kind: "Nsq"}
	crd, err := crdutils.GenerateCRD([]byte(schema776), gvk)
	if err != nil {
		t.Fatal(err)
	}
	var values map[string]any
	dec := json.NewDecoder(strings.NewReader(`{"threshold": 1}`))
	dec.UseNumber()
	_ = dec.Decode(&values)
	if inv := crdutils.ApplyValuesDefaults(crd, values, []byte(schema776)); len(inv) != 0 {
		t.Fatalf("values.yaml number refused: %+v", inv)
	}
	if err := cl.Create(ctx, crd); err != nil {
		t.Fatalf("the apiserver refused the generated CRD: %v", err)
	}
	gvr := schema.GroupVersionResource{Group: gvk.Group, Version: gvk.Version, Resource: crd.Spec.Names.Plural}
	res := dyn.Resource(gvr).Namespace("default")
	waitFor(t, "the CRD to become servable", func() bool {
		_, err := res.List(ctx, metav1.ListOptions{})
		return err == nil
	})

	n := 0
	obj := func(spec map[string]any) *unstructured.Unstructured {
		n++
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": gvk.GroupVersion().String(), "kind": gvk.Kind,
			"metadata": map[string]any{"name": fmt.Sprintf("c%d", n), "namespace": "default"},
			"spec":     spec,
		}}
	}
	create := func(spec map[string]any) (*unstructured.Unstructured, error) {
		return res.Create(ctx, obj(spec), metav1.CreateOptions{})
	}
	alert := func(v any) map[string]any {
		return map[string]any{"defaultAlerts": map[string]any{"alerts": []any{
			map[string]any{"name": "ok", "threshold": int64(1)},
			map[string]any{"name": "x", "threshold": v},
		}}}
	}
	cpu := func(v any) map[string]any {
		return map[string]any{"resources": map[string]any{"requests": map[string]any{"cpu": v}}}
	}

	// CONTROL: before the policy the untyped field admits a bool, so the refusals below are the
	// policy's and not the CRD's.
	if u, err := create(map[string]any{"threshold": true}); err != nil {
		t.Fatalf("control: the untyped CRD alone must admit a bool (that is why the policy exists): %v", err)
	} else {
		_ = res.Delete(ctx, u.GetName(), metav1.DeleteOptions{})
	}

	// The policy, from the same schema.
	paths, skipped := crdutils.NumberOrStringPaths([]byte(schema776))
	if len(skipped) != 0 {
		t.Fatalf("skipped = %v: every property name is addressed by index, nothing here is unpoliced", skipped)
	}
	spec := NumberOrStringSpec{CRDName: crd.Name, Group: gvk.Group, Version: gvk.Version, Resource: crd.Spec.Names.Plural, Paths: paths}
	if err := EnsureNumberOrString(ctx, cl, spec); err != nil {
		t.Fatalf("the apiserver refused the generated policy: %v", err)
	}
	waitFor(t, "the policy to be enforced", func() bool {
		u, err := create(map[string]any{"threshold": true})
		if err == nil {
			_ = res.Delete(ctx, u.GetName(), metav1.DeleteOptions{})
		}
		return err != nil
	})
	if w, err := TypeCheckWarnings(ctx, cl, crd.Name, gvk.Version); err != nil {
		t.Errorf("reading the type-check status: %v", err)
	} else {
		// Always empty here: envtest runs no type-checking controller, so this proves nothing. The
		// type check is asserted in TestNumberOrStringTypeChecksCleanOnAStructuralSchemaEnvtest.
		t.Logf("type-check warnings (VACUOUS in envtest, see the comment): %v", w)
	}

	type tc struct {
		name   string
		spec   map[string]any
		accept bool
		path   string // the path the refusal must name
	}
	cases := []tc{
		{"threshold 3", map[string]any{"threshold": int64(3)}, true, ""},
		{"threshold 0.001", map[string]any{"threshold": 0.001}, true, ""},
		{`threshold "128Mi"`, map[string]any{"threshold": "128Mi"}, true, ""},
		{`threshold ""`, map[string]any{"threshold": ""}, true, ""},
		{"threshold true", map[string]any{"threshold": true}, false, "spec.threshold"},
		{"threshold {}", map[string]any{"threshold": map[string]any{}}, false, "spec.threshold"},
		{"threshold []", map[string]any{"threshold": []any{}}, false, "spec.threshold"},
		{"cpu string (ACK ec2-chart)", cpu("128Mi"), true, ""},
		{"cpu number", cpu(int64(1)), true, ""},
		{"cpu true", cpu(true), false, "spec.resources.requests.cpu"},
		{"alert threshold 3", alert(int64(3)), true, ""},
		{"alert threshold 0.001", alert(0.001), true, ""},
		{`alert threshold "128Mi"`, alert("128Mi"), true, ""},
		{"alert threshold true", alert(true), false, "spec.defaultAlerts.alerts[].threshold"},
		{"alert threshold {}", alert(map[string]any{}), false, "spec.defaultAlerts.alerts[].threshold"},
		{"alert threshold []", alert([]any{}), false, "spec.defaultAlerts.alerts[].threshold"},
		{"map value 0.5 and string", map[string]any{"limits": map[string]any{"a": 0.5, "b": "1Gi"}}, true, ""},
		{"map value true", map[string]any{"limits": map[string]any{"a": 1, "b": true}}, false, "spec.limits.*"},
		// Names that are not CEL identifiers are checked by index syntax (see celPath). MEASURED first:
		// a policy that selected the escaped name (my__dash__key, __in__) was accepted and never fired.
		{"my-key 0.5", map[string]any{"my-key": 0.5}, true, ""},
		{`my-key "1Gi"`, map[string]any{"my-key": "1Gi"}, true, ""},
		{"my-key true", map[string]any{"my-key": true}, false, "spec.my-key"},
		{"a__b 3", map[string]any{"a__b": int64(3)}, true, ""},
		{"a__b true", map[string]any{"a__b": true}, false, "spec.a__b"},
		{"in (reserved word) 3", map[string]any{"in": int64(3)}, true, ""},
		{"in (reserved word) true", map[string]any{"in": true}, false, "spec.in"},
		{"x.y (dot) 0.001", map[string]any{"x.y": 0.001}, true, ""},
		{"x.y (dot) true", map[string]any{"x.y": true}, false, "spec.x.y"},
		{"9lead (leading digit) \"a\"", map[string]any{"9lead": "a"}, true, ""},
		{"9lead (leading digit) true", map[string]any{"9lead": true}, false, "spec.9lead"},
		{"nested my-key 2", map[string]any{"nested": map[string]any{"my-key": int64(2)}}, true, ""},
		{"nested my-key []", map[string]any{"nested": map[string]any{"my-key": []any{}}}, false, "spec.nested.my-key"},
		{"integer|string control: 8080", map[string]any{"port": int64(8080)}, true, ""},
		{"integer|string control: 1.5 refused by the CRD", map[string]any{"port": 1.5}, false, ""},
		{"plain string control: number refused by the CRD", map[string]any{"plain": int64(3)}, false, ""},
		{"no spec fields at all", map[string]any{}, true, ""},
	}
	accepted, refusedByPolicy := 0, 0
	for _, c := range cases {
		_, err := create(c.spec)
		switch {
		case c.accept && err != nil:
			t.Errorf("%s: want admitted, got %v", c.name, err)
		case !c.accept && err == nil:
			t.Errorf("%s: want refused, it was admitted", c.name)
		case !c.accept && !apierrors.IsInvalid(err):
			t.Errorf("%s: want an Invalid refusal, got %v", c.name, err)
		case !c.accept && c.path != "":
			want := c.path + " must be a number or a string"
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: refused, but not by the policy naming the path (%q): %v", c.name, want, err)
			} else {
				refusedByPolicy++
			}
		}
		if err == nil {
			accepted++
		}
		t.Logf("%-52s admitted=%-5v want=%v", c.name, err == nil, c.accept)
	}
	if accepted == 0 || refusedByPolicy == 0 {
		t.Fatalf("the matrix proved nothing: %d admitted, %d refused by the policy", accepted, refusedByPolicy)
	}

	// The default: omitted threshold is the number values.yaml gave.
	got, err := create(map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if v, _, _ := unstructured.NestedFieldNoCopy(got.Object, "spec", "threshold"); fmt.Sprintf("%v/%T", v, v) != "1/int64" {
		t.Errorf("the number default came back as %v (%T), want the number 1", v, v)
	}

	// UPDATE is judged, and the status subresource is not.
	live, err := create(map[string]any{"threshold": int64(5)})
	if err != nil {
		t.Fatal(err)
	}
	bad := live.DeepCopy()
	_ = unstructured.SetNestedField(bad.Object, true, "spec", "threshold")
	if _, err := res.Update(ctx, bad, metav1.UpdateOptions{}); err == nil || !strings.Contains(err.Error(), "spec.threshold must be a number or a string") {
		t.Errorf("an UPDATE of the spec to a bool: want refused by the policy, got %v", err)
	}
	st := live.DeepCopy()
	_ = unstructured.SetNestedField(st.Object, true, "spec", "threshold") // a bool at a checked path
	_ = unstructured.SetNestedField(st.Object, int64(1), "status", "observedGeneration")
	if out, err := res.UpdateStatus(ctx, st, metav1.UpdateOptions{}); err != nil {
		t.Errorf("a status write must not be refused by the spec policy: %v", err)
	} else if v, _, _ := unstructured.NestedFieldNoCopy(out.Object, "spec", "threshold"); fmt.Sprint(v) != "5" {
		t.Errorf("the status write changed the spec: threshold = %v", v)
	}

	// The binding's actions are what is enforced: Warn admits a bool, Deny refuses it again.
	warn := spec
	warn.Actions = []string{"Warn"}
	if err := EnsureNumberOrString(ctx, cl, warn); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "Warn to admit a bool", func() bool {
		u, err := create(map[string]any{"threshold": true})
		if err == nil {
			_ = res.Delete(ctx, u.GetName(), metav1.DeleteOptions{})
		}
		return err == nil
	})
	if err := EnsureNumberOrString(ctx, cl, spec); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "Deny to refuse a bool again", func() bool {
		u, err := create(map[string]any{"threshold": true})
		if err == nil {
			_ = res.Delete(ctx, u.GetName(), metav1.DeleteOptions{})
		}
		return err != nil
	})

	// A changed path set updates the policy: `extra` is checked once the schema declares it. The CRD
	// here is the first one, so `extra` is pruned by it; the policy's own text is what is asserted.
	widerPaths, _ := crdutils.NumberOrStringPaths([]byte(schema776Wider))
	wider := NumberOrStringSpec{CRDName: crd.Name, Group: gvk.Group, Version: gvk.Version, Resource: crd.Spec.Names.Plural, Paths: widerPaths}
	if in, _ := NumberOrStringInSync(ctx, cl, wider); in {
		t.Fatal("a changed path set must read as out of sync")
	}
	if err := EnsureNumberOrString(ctx, cl, wider); err != nil {
		t.Fatal(err)
	}
	p := emptyOf(policyKind)
	if err := cl.Get(ctx, client.ObjectKey{Name: NumberOrStringPolicyName(crd.Name, gvk.Version)}, p); err != nil {
		t.Fatal(err)
	}
	vals, _, _ := unstructured.NestedSlice(p.Object, "spec", "validations")
	if len(vals) != 2 || !strings.Contains(fmt.Sprint(vals), "spec.extra must be a number or a string") {
		t.Errorf("the policy was not updated to the new path set: %v", vals)
	}
	waitFor(t, "the old path to stop being checked", func() bool {
		// spec.limits.* is no longer in the policy, so a bool there is admitted by the policy (the
		// first CRD still declares it as a number-or-string, untyped, field).
		u, err := create(map[string]any{"limits": map[string]any{"a": true}})
		if err == nil {
			_ = res.Delete(ctx, u.GetName(), metav1.DeleteOptions{})
		}
		return err == nil
	})

	// Deleting the CRD's policies lifts the refusal, and takes the binding with it.
	if err := DeleteNumberOrStringCRD(ctx, cl, crd.Name); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{policyKind, bindingKind} {
		if err := cl.Get(ctx, client.ObjectKey{Name: NumberOrStringPolicyName(crd.Name, gvk.Version)}, emptyOf(kind)); !apierrors.IsNotFound(err) {
			t.Errorf("%s survived the delete: %v", kind, err)
		}
	}
	waitFor(t, "the refusal to lift", func() bool {
		u, err := create(map[string]any{"threshold": true})
		if err == nil {
			_ = res.Delete(ctx, u.GetName(), metav1.DeleteOptions{})
		}
		return err == nil
	})
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(300 * time.Millisecond)
	}
}
