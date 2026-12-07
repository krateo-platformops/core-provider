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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// #776 on a REAL apiserver, the type checker: a policy whose expressions do not type-check against the
// CRD's schema carries status.typeChecking.expressionWarnings, which core-provider reports as
// NumberOrStringPolicyChecked=False/TypeCheckFailed. MEASURED on 057 (2.13.157, apiserver 1.36): the
// expressions indexed `object.spec`, which the checker types as an OBJECT when the CRD declares
// properties, where `"k" in obj` and `obj["k"]` are not defined (they are for maps). Writes were not
// refused (evaluation works on the unstructured object), so this is a defect in the report and a
// hazard for an apiserver that turns the error into a refusal.
//
// Every shape here must (1) type-check clean and (2) admit and deny the right values, reaching each
// term of the expression: a value at the leaf, and every container on the way present but empty.
const typecheckShapes776 = `{"type":"object","properties":{
  "other":{"type":"string"},
  "root":{"oneOf":[{"type":"number"},{"type":"string"}]},
  "nested":{"type":"object","properties":{"deeper":{"type":"object","properties":{"leaf":{"oneOf":[{"type":"number"},{"type":"string"}]}}}}},
  "alerts":{"type":"array","items":{"type":"object","properties":{"name":{"type":"string"},"threshold":{"oneOf":[{"type":"number"},{"type":"string"}]}}}},
  "env":{"type":"object","additionalProperties":{"oneOf":[{"type":"number"},{"type":"string"}]}},
  "groups":{"type":"object","additionalProperties":{"type":"object","properties":{"limit":{"oneOf":[{"type":"number"},{"type":"string"}]}}}},
  "my-key":{"oneOf":[{"type":"number"},{"type":"string"}]},
  "a.b":{"oneOf":[{"type":"number"},{"type":"string"}]},
  "a__b":{"oneOf":[{"type":"number"},{"type":"string"}]},
  "in":{"oneOf":[{"type":"number"},{"type":"string"}]},
  "cont.ainer":{"type":"object","properties":{"in":{"type":"object","properties":{"x-y":{"oneOf":[{"type":"number"},{"type":"string"}]}}}}},
  "9digit":{"type":"object","properties":{"leaf":{"oneOf":[{"type":"number"},{"type":"string"}]},"deeper":{"type":"array","items":{"type":"object","properties":{"v":{"oneOf":[{"type":"number"},{"type":"string"}]}}}}}},
  "sp ace":{"oneOf":[{"type":"number"},{"type":"string"}]},
  "dashed":{"type":"object","properties":{"in-side":{"type":"array","items":{"type":"object","properties":{"x.y":{"oneOf":[{"type":"number"},{"type":"string"}]}}}}}}
}}`

func startTypeCheckEnv(t *testing.T) (*envtestHandle, context.Context) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("KUBEBUILDER_ASSETS is not set: this test exists to run against a real apiserver, and a skip would read as a pass")
	}
	env := &envtest.Environment{}
	cfg, err := envtestreap.Start(env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = envtestreap.Stop(env) })
	if dc, err := discovery.NewDiscoveryClientForConfig(cfg); err == nil {
		if v, err := dc.ServerVersion(); err == nil {
			t.Logf("apiserver %s", v.GitVersion)
		}
	}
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
	return &envtestHandle{cfg: cfg, cl: cl, dyn: dyn}, context.Background()
}

type envtestHandle struct {
	cfg *rest.Config
	cl  client.Client
	dyn dynamic.Interface
}

func TestNumberOrStringTypeChecksCleanOnAStructuralSchemaEnvtest(t *testing.T) {
	h, ctx := startTypeCheckEnv(t)
	gvk := schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v0-1-75", Kind: "Shapes"}
	g, err := crdutils.GenerateCRDWithWarnings([]byte(typecheckShapes776), gvk)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.cl.Create(ctx, g.CRD); err != nil {
		t.Fatalf("the apiserver refused the generated CRD: %v", err)
	}
	gvr := schema.GroupVersionResource{Group: gvk.Group, Version: gvk.Version, Resource: g.CRD.Spec.Names.Plural}
	res := h.dyn.Resource(gvr).Namespace("default")
	waitFor(t, "the CRD to become servable", func() bool { _, err := res.List(ctx, metav1.ListOptions{}); return err == nil })

	paths, skipped := crdutils.NumberOrStringPaths([]byte(typecheckShapes776))
	if len(skipped) != 0 {
		t.Fatalf("skipped = %v", skipped)
	}
	if len(paths) != 14 {
		t.Fatalf("%d paths, want 14 (a shape was dropped): %v", len(paths), paths)
	}
	spec := NumberOrStringSpec{CRDName: g.CRD.Name, Group: gvk.Group, Version: gvk.Version, Resource: g.CRD.Spec.Names.Plural, Paths: paths}
	if err := EnsureNumberOrString(ctx, h.cl, spec); err != nil {
		t.Fatalf("the apiserver refused the generated policy: %v", err)
	}

	n := 0
	create := func(spec any) error {
		n++
		obj := map[string]any{
			"apiVersion": gvk.GroupVersion().String(), "kind": gvk.Kind,
			"metadata": map[string]any{"name": fmt.Sprintf("o%d", n), "namespace": "default"},
		}
		if spec != nil {
			obj["spec"] = spec
		}
		u, err := res.Create(ctx, &unstructured.Unstructured{Object: obj}, metav1.CreateOptions{})
		if err == nil {
			_ = res.Delete(ctx, u.GetName(), metav1.DeleteOptions{})
		}
		return err
	}
	// Readiness probe: a known-bad write is refused once the binding is observed.
	waitFor(t, "the policy to be enforced", func() bool {
		return create(map[string]any{"root": true}) != nil
	})

	// 1. The type checker is clean, and the checker is not blind: it flags the pre-fix expression.
	if w := typeCheckWarnings(ctx, t, h.cfg, h.cl, NumberOrStringPolicyName(g.CRD.Name, gvk.Version)); len(w) != 0 {
		t.Errorf("the generated policy has type-check warnings:\n%s", strings.Join(w, "\n"))
	}
	t.Run("control: the pre-fix indexing form IS flagged by the same checker", func(t *testing.T) {
		name := "krateo-nos-control-indexing"
		p := &unstructured.Unstructured{}
		p.SetAPIVersion(policyAPIVersion)
		p.SetKind(policyKind)
		p.SetName(name)
		p.Object["spec"] = map[string]any{
			"failurePolicy": "Fail",
			"matchConstraints": map[string]any{"resourceRules": []any{map[string]any{
				"apiGroups": []any{gvk.Group}, "apiVersions": []any{gvk.Version}, "operations": []any{"CREATE"}, "resources": []any{g.CRD.Spec.Names.Plural}}}},
			"validations": []any{map[string]any{"expression": `!has(object.spec) || !("root" in object.spec) || type(object.spec["root"]) == string`}},
		}
		if err := h.cl.Create(ctx, p); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = h.cl.Delete(ctx, p) })
		w := typeCheckWarnings(ctx, t, h.cfg, h.cl, name)
		if len(w) == 0 || !strings.Contains(strings.Join(w, "\n"), "found no matching overload") {
			t.Fatalf("the checker did not flag the indexing form (%v): the clean result above proves nothing", w)
		}
	})

	// 2. The admit/deny matrix, per path.
	for _, p := range paths {
		p := p
		t.Run(p.Display(), func(t *testing.T) {
			segs := p.Segs[1:] // below spec
			want := p.Display() + " must be a number or a string"
			admit := func(name string, spec any) {
				t.Helper()
				if err := create(spec); err != nil {
					t.Errorf("%s: want admitted, got %v", name, err)
				}
			}
			deny := func(name string, spec any) {
				t.Helper()
				err := create(spec)
				if err == nil {
					t.Errorf("%s: want denied, it was admitted", name)
				} else if !strings.Contains(err.Error(), want) {
					t.Errorf("%s: denied, but not with the policy's message %q: %v", name, want, err)
				}
			}
			// (e) no spec, and a spec without the path.
			admit("(e) no spec", nil)
			admit("(a) spec without the path", map[string]any{"other": "x"})
			// every container on the way present but empty: each reaches the next term.
			for i := range segs {
				admit(fmt.Sprintf("container %d empty", i), buildNOS(segs[:i], emptyNOS(segs[i]), emptyNOS(segs[i])))
			}
			admit("(b) number", buildNOS(segs, int64(5), int64(1)))
			admit("(b) double", buildNOS(segs, 0.5, int64(1)))
			admit("(c) numeric string", buildNOS(segs, "5", int64(1)))
			deny("(d) boolean", buildNOS(segs, true, int64(1)))
			deny("object", buildNOS(segs, map[string]any{}, int64(1)))
			deny("array", buildNOS(segs, []any{}, int64(1)))
		})
	}
}

// emptyNOS is the container a segment indexes into, present and empty.
func emptyNOS(s crdutils.PathSeg) any {
	if s.Kind == crdutils.SegItems {
		return []any{}
	}
	return map[string]any{}
}

// buildNOS nests leaf under segs. An array holds a good element before the leaf and a map holds a good
// entry beside it, so a policy that looks only at the first element or key does not pass.
func buildNOS(segs []crdutils.PathSeg, leaf, good any) any {
	if len(segs) == 0 {
		return leaf
	}
	rest := buildNOS(segs[1:], leaf, good)
	switch s := segs[0]; s.Kind {
	case crdutils.SegProp:
		return map[string]any{s.Name: rest}
	case crdutils.SegItems:
		return []any{buildNOS(segs[1:], good, good), rest}
	default:
		return map[string]any{"a": buildNOS(segs[1:], good, good), "b": rest}
	}
}
