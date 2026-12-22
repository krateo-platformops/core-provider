//go:build envtest

package policy

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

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

// #784 on a REAL apiserver: a values.schema.json `type` that is a JSON array. crdgen kept the first
// member (["string","number"] became `type: string`), so the CRD refused the number and the boolean
// helm accepts. The leaf is now untyped and the generated ValidatingAdmissionPolicy admits exactly the
// authored kinds. The shapes are controller-render-service 0.98.0's (resources.*, env.*).
const schema784 = `{
  "type": "object",
  "properties": {
    "cpu": {"type": ["string", "number"]},
    "env": {"type": "object", "additionalProperties": {"type": ["string", "number", "boolean"]}, "default": {}},
    "port": {"type": ["string", "integer"]},
    "port2": {"type": ["integer", "string"]},
    "flag": {"type": ["boolean", "null"]},
    "maybe": {"type": ["number", "string", "null"]}
  }
}`

func TestTypeArrayUnionOnARealApiserverEnvtest(t *testing.T) {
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

	gvk := schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v1", Kind: "Tarr"}
	g, err := crdutils.GenerateCRDWithWarnings([]byte(schema784), gvk)
	if err != nil {
		t.Fatal(err)
	}
	crd := g.CRD
	// The generation no longer narrows any of the leaves.
	for _, w := range g.Warnings {
		if w.Kind == "AcceptanceNarrowed" {
			t.Errorf("crdgen still narrows a leaf: %s", w)
		}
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
	create := func(spec map[string]any) (*unstructured.Unstructured, error) {
		n++
		return res.Create(ctx, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": gvk.GroupVersion().String(), "kind": gvk.Kind,
			"metadata": map[string]any{"name": fmt.Sprintf("c%d", n), "namespace": "default"},
			"spec":     spec,
		}}, metav1.CreateOptions{})
	}
	env1 := func(v any) map[string]any { return map[string]any{"env": map[string]any{"X": v}} }

	// CONTROL: before the policy the untyped fields admit a bool and an object, so the refusals below
	// are the policy's.
	if u, err := create(map[string]any{"cpu": true}); err != nil {
		t.Fatalf("control: the untyped CRD alone must admit a bool: %v", err)
	} else {
		_ = res.Delete(ctx, u.GetName(), metav1.DeleteOptions{})
	}

	paths, skipped := crdutils.NumberOrStringPaths([]byte(schema784))
	if len(skipped) != 0 {
		t.Fatalf("skipped = %v", skipped)
	}
	var got []string
	for _, p := range paths {
		got = append(got, p.Display()+"="+strings.Join(p.Types, ","))
	}
	// integer|string and boolean|null are not policed: crdgen carries them natively.
	if want := "spec.cpu=number,string spec.env.*=number,string,boolean spec.maybe=number,string,null"; strings.Join(got, " ") != want {
		t.Fatalf("paths\n got %s\nwant %s", strings.Join(got, " "), want)
	}
	spec := NumberOrStringSpec{CRDName: crd.Name, Group: gvk.Group, Version: gvk.Version, Resource: crd.Spec.Names.Plural, Paths: paths}
	if err := EnsureNumberOrString(ctx, cl, spec); err != nil {
		t.Fatalf("the apiserver refused the generated policy: %v", err)
	}
	waitFor(t, "the policy to be enforced", func() bool {
		u, err := create(map[string]any{"cpu": true})
		if err == nil {
			_ = res.Delete(ctx, u.GetName(), metav1.DeleteOptions{})
		}
		return err != nil
	})

	const numStr = " must be a number or a string"
	const numStrBool = " must be a number, a string or a boolean"
	type tc struct {
		name   string
		spec   map[string]any
		accept bool
		want   string // the policy message the refusal must contain
	}
	cases := []tc{
		{"[string,number] 2", map[string]any{"cpu": int64(2)}, true, ""},
		{"[string,number] 0.5", map[string]any{"cpu": 0.5}, true, ""},
		{`[string,number] "500m"`, map[string]any{"cpu": "500m"}, true, ""},
		{"[string,number] true", map[string]any{"cpu": true}, false, "spec.cpu" + numStr},
		{"[string,number] {}", map[string]any{"cpu": map[string]any{}}, false, "spec.cpu" + numStr},
		{"[string,number] []", map[string]any{"cpu": []any{}}, false, "spec.cpu" + numStr},
		{"[string,number,boolean] env 8080", env1(int64(8080)), true, ""},
		{`[string,number,boolean] env "x"`, env1("x"), true, ""},
		{"[string,number,boolean] env true", env1(true), true, ""},
		{"[string,number,boolean] env 0.5", env1(0.5), true, ""},
		{"[string,number,boolean] env {}", env1(map[string]any{}), false, "spec.env.*" + numStrBool},
		{"[string,number,boolean] env []", env1([]any{}), false, "spec.env.*" + numStrBool},
		// MEASURED: the apiserver prunes a null on a field that is not `nullable` before admission, so the
		// policy never sees it and the field is simply absent (checked below). null is not a value here.
		{"[string,number] null is pruned, not refused", map[string]any{"cpu": nil}, true, ""},
		{"[string,number,null] 3", map[string]any{"maybe": int64(3)}, true, ""},
		{"[string,number,null] null", map[string]any{"maybe": nil}, true, ""},
		{"[string,number,null] true", map[string]any{"maybe": true}, false, "spec.maybe must be a number, a string or null"},
		// Native int-or-string: the CRD's own rule, no policy.
		{"[string,integer] 8080", map[string]any{"port": int64(8080)}, true, ""},
		{`[string,integer] "80"`, map[string]any{"port": "80"}, true, ""},
		{"[string,integer] 1.5 refused by the CRD", map[string]any{"port": 1.5}, false, ""},
		{"[string,integer] true refused by the CRD", map[string]any{"port": true}, false, ""},
		{"[integer,string] 8080", map[string]any{"port2": int64(8080)}, true, ""},
		{"[integer,string] true refused by the CRD", map[string]any{"port2": true}, false, ""},
		// Unchanged: boolean plus nullable.
		{"[boolean,null] true", map[string]any{"flag": true}, true, ""},
		{"[boolean,null] null", map[string]any{"flag": nil}, true, ""},
		{"[boolean,null] 3 refused by the CRD", map[string]any{"flag": int64(3)}, false, ""},
	}
	accepted, byPolicy := 0, 0
	for _, c := range cases {
		out, err := create(c.spec)
		if err == nil && strings.Contains(c.name, "is pruned") {
			if _, found, _ := unstructured.NestedFieldNoCopy(out.Object, "spec", "cpu"); found {
				t.Errorf("%s: the null was stored, want it pruned", c.name)
			}
		}
		switch {
		case c.accept && err != nil:
			t.Errorf("%s: want admitted, got %v", c.name, err)
		case !c.accept && err == nil:
			t.Errorf("%s: want refused, it was admitted", c.name)
		case !c.accept && !apierrors.IsInvalid(err):
			t.Errorf("%s: want an Invalid refusal, got %v", c.name, err)
		case !c.accept && c.want != "":
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s: refused, but not by the policy (%q): %v", c.name, c.want, err)
			} else {
				byPolicy++
			}
		case !c.accept && c.want == "" && strings.Contains(err.Error(), "must be a"):
			t.Errorf("%s: a natively typed leaf must be refused by the CRD, not by a policy: %v", c.name, err)
		}
		if err == nil {
			accepted++
		}
		t.Logf("%-44s admitted=%-5v want=%v", c.name, err == nil, c.accept)
	}
	if accepted == 0 || byPolicy == 0 {
		t.Fatalf("the matrix proved nothing: %d admitted, %d refused by the policy", accepted, byPolicy)
	}
}
