//go:build envtest

package policy

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/core-provider/internal/envtestreap"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// The composition-version MutatingAdmissionPolicy on Kubernetes 1.36 and 1.37.
//
// A peer found that 1.37.0's apiserver refuses a MAP JSONPatch whose `value` carries a TYPED object
// ("type conversion error from struct type v1.NodeSelector to *structpb.Value"). Our policy's value is
// a string, or a map literal holding a string, so it is expected to be unaffected. This test measures
// that: the policy is installed through EnsureCompositionVersionPolicy (never hand-copied) and both
// arms of its expression are exercised on a real apiserver.
//
// POSITIVE CONTROL, in the same run: a test-only policy on Pods whose JSONPatch value is a typed
// object (a NodeSelector). It shows the instrument can see the regression: on 1.37 the control must
// be refused with the structpb conversion error, and on 1.36 it must be admitted. If the control were
// admitted on 1.37, a pass of the version policy would say nothing, so that case fails the test.
func TestCompositionVersionPolicyOnK8s136And137Envtest(t *testing.T) {
	t.Attr("okf-feature", "composition-version-label")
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
	disc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	sv, err := disc.ServerVersion()
	if err != nil {
		t.Fatal(err)
	}
	ver, err := version.ParseGeneric(sv.GitVersion)
	if err != nil {
		t.Fatal(err)
	}
	is137 := ver.AtLeast(version.MustParseGeneric("1.37.0"))
	t.Logf("apiserver %s (>=1.37: %v)", sv.GitVersion, is137)
	ctx := context.Background()

	// The binding matches group composition.krateo.io, every version, every resource.
	const crdVersion = "v1-8-70"
	gvr := schema.GroupVersionResource{Group: compositionGroup, Version: crdVersion, Resource: "widgets"}
	preserve := true
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "widgets." + compositionGroup},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: compositionGroup,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Kind: "Widget", ListKind: "WidgetList", Plural: "widgets", Singular: "widget"},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: crdVersion, Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", XPreserveUnknownFields: &preserve,
				}},
			}},
		},
	}
	if err := cl.Create(ctx, crd); err != nil {
		t.Fatalf("the apiserver refused the test CRD: %v", err)
	}
	res := dyn.Resource(gvr).Namespace("default")
	waitFor(t, "the CRD to become servable", func() bool {
		_, err := res.List(ctx, metav1.ListOptions{})
		return err == nil
	})

	widget := func(name string, labels map[string]any) *unstructured.Unstructured {
		md := map[string]any{"name": name, "namespace": "default"}
		if labels != nil {
			md["labels"] = labels
		}
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": compositionGroup + "/" + crdVersion, "kind": "Widget",
			"metadata": md, "spec": map[string]any{"a": "b"},
		}}
	}

	// Production's own installer. Create-if-absent, then the legacy upgrade check.
	if err := EnsureCompositionVersionPolicy(ctx, cl); err != nil {
		t.Fatalf("EnsureCompositionVersionPolicy: %v", err)
	}

	// The policy takes effect asynchronously (informer). Probe until a created object is stamped; a
	// probe that never stamps is the failure to report, with the last answer.
	var last string
	deadline := time.Now().Add(60 * time.Second)
	for {
		u, err := res.Create(ctx, widget("probe", nil), metav1.CreateOptions{})
		// While the policy's type checker has not yet learned the new CRD, the apiserver refuses
		// ("Resource kind ... not found. There can be a delay ..."); that is the warm-up, not the
		// result, so it is retried until the deadline.
		if err != nil && !strings.Contains(err.Error(), "There can be a delay") {
			t.Fatalf("OUTCOME version-MAP create (probe) REFUSED on %s: %v", sv.GitVersion, err)
		}
		if err == nil {
			last = u.GetLabels()[versionLabel]
			_ = res.Delete(ctx, "probe", metav1.DeleteOptions{})
		} else {
			last = "warm-up: " + err.Error()
		}
		if err == nil && last != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the version MAP never stamped a label within 60s on %s (last label %q)", sv.GitVersion, last)
		}
		time.Sleep(500 * time.Millisecond)
	}

	// Arm 1: no labels at all -> `add /metadata/labels` with a map literal.
	noLabels, err := res.Create(ctx, widget("no-labels", nil), metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("OUTCOME no-labels create REFUSED on %s: %v", sv.GitVersion, err)
	}
	if got := noLabels.GetLabels()[versionLabel]; got != crdVersion {
		t.Errorf("no-labels CR: label %q = %q, want %q (labels %v)", versionLabel, got, crdVersion, noLabels.GetLabels())
	}
	t.Logf("OUTCOME %s no-labels create: admitted, labels=%v", sv.GitVersion, noLabels.GetLabels())

	// Arm 2: an unrelated label -> `add /metadata/labels/<escaped key>` with a string value.
	other, err := res.Create(ctx, widget("other-label", map[string]any{"unrelated": "keep"}), metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("OUTCOME other-label create REFUSED on %s: %v", sv.GitVersion, err)
	}
	if got := other.GetLabels()[versionLabel]; got != crdVersion {
		t.Errorf("other-label CR: label %q = %q, want %q (labels %v)", versionLabel, got, crdVersion, other.GetLabels())
	}
	if other.GetLabels()["unrelated"] != "keep" {
		t.Errorf("other-label CR lost its own label: %v", other.GetLabels())
	}
	t.Logf("OUTCOME %s other-label create: admitted, labels=%v", sv.GitVersion, other.GetLabels())

	// UPDATE is matched too (the label is re-stamped on every write). Strip the label and write
	// again: it must come back. Then a write that strips ALL labels exercises the map-literal arm
	// on the update path.
	for _, tc := range []struct {
		name   string
		obj    *unstructured.Unstructured
		labels map[string]any
	}{
		{"update other-label (label stripped, unrelated kept)", other, map[string]any{"unrelated": "keep"}},
		{"update no-labels (all labels stripped)", noLabels, nil},
	} {
		cur, err := res.Get(ctx, tc.obj.GetName(), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if tc.labels == nil {
			unstructured.RemoveNestedField(cur.Object, "metadata", "labels")
		} else {
			cur.SetLabels(map[string]string{"unrelated": "keep"})
		}
		cur.Object["spec"] = map[string]any{"a": "c"}
		upd, err := res.Update(ctx, cur, metav1.UpdateOptions{})
		if err != nil {
			t.Fatalf("OUTCOME %s on %s REFUSED: %v", tc.name, sv.GitVersion, err)
		}
		if got := upd.GetLabels()[versionLabel]; got != crdVersion {
			t.Errorf("%s: label = %q, want %q (labels %v)", tc.name, got, crdVersion, upd.GetLabels())
		}
		t.Logf("OUTCOME %s %s: admitted, labels=%v", sv.GitVersion, tc.name, upd.GetLabels())
	}

	// OBSERVATION (never fails the test): the pre-#66 ApplyConfiguration mutation, on its own CRD in
	// another group so the production policy does not also match it.
	observeLegacyApplyConfiguration(ctx, t, cl, dyn, sv.GitVersion)

	// POSITIVE CONTROL (acmp's reproducer): a typed value (v1.NodeSelector) read from the incoming
	// object, nested inside an untyped CEL map literal used as the JSONPatch value. 1.37.0 is
	// expected to refuse it with "type conversion error ... to *structpb.Value"; 1.36 to admit it.
	ctlB := observeTypedValueRead(ctx, t, cl, dyn, sv.GitVersion)
	switch {
	case is137 && ctlB == nil:
		t.Errorf("control B was ADMITTED on %s: the instrument cannot see the 1.37 typed-value regression, so the version MAP result above proves nothing", sv.GitVersion)
	case is137 && !strings.Contains(ctlB.Error(), "structpb.Value"):
		t.Errorf("control B was refused on %s but not with the structpb conversion error: %v", sv.GitVersion, ctlB)
	case !is137 && ctlB != nil && strings.Contains(ctlB.Error(), "structpb.Value"):
		t.Errorf("control B hit the structpb conversion error on %s, which should not have it: %v", sv.GitVersion, ctlB)
	}
}

// observeLegacyApplyConfiguration installs the legacy pre-#66 mutation (patchType ApplyConfiguration,
// legacyApplyConfigurationExpression) as a test-only policy on a third CRD, creates a CR without
// labels, and LOGS whether the label was applied or the request refused. It asserts nothing.
func observeLegacyApplyConfiguration(ctx context.Context, t *testing.T, cl client.Client, dyn dynamic.Interface, sv string) {
	t.Helper()
	const grp, ver = "legacy.krateo.io", "v1-8-70"
	preserve := true
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "gadgets." + grp},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: grp,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Kind: "Gadget", ListKind: "GadgetList", Plural: "gadgets", Singular: "gadget"},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: ver, Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", XPreserveUnknownFields: &preserve,
				}},
			}},
		},
	}
	if err := cl.Create(ctx, crd); err != nil {
		t.Logf("OBSERVATION %s legacy ApplyConfiguration: the apiserver refused the test CRD: %v", sv, err)
		return
	}
	res := dyn.Resource(schema.GroupVersionResource{Group: grp, Version: ver, Resource: "gadgets"}).Namespace("default")
	waitFor(t, "the legacy CRD to become servable", func() bool {
		_, err := res.List(ctx, metav1.ListOptions{})
		return err == nil
	})
	pol := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": policyAPIVersion, "kind": "MutatingAdmissionPolicy",
		"metadata": map[string]any{"name": "test-legacy-apply"},
		"spec": map[string]any{
			"failurePolicy": "Fail", "reinvocationPolicy": "Never",
			"matchConstraints": map[string]any{
				"matchPolicy": "Exact",
				"resourceRules": []any{map[string]any{
					"apiGroups": []any{grp}, "apiVersions": []any{"*"},
					"operations": []any{"CREATE", "UPDATE"}, "resources": []any{"*"},
				}},
			},
			"mutations": []any{map[string]any{
				"patchType":          "ApplyConfiguration",
				"applyConfiguration": map[string]any{"expression": legacyApplyConfigurationExpression()},
			}},
		},
	}}
	bind := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": policyAPIVersion, "kind": "MutatingAdmissionPolicyBinding",
		"metadata": map[string]any{"name": "test-legacy-apply"},
		"spec":     map[string]any{"policyName": "test-legacy-apply"},
	}}
	for _, o := range []*unstructured.Unstructured{pol, bind} {
		if err := cl.Create(ctx, o); err != nil {
			t.Logf("OBSERVATION %s legacy ApplyConfiguration: the apiserver refused the %s at install: %v", sv, o.GetKind(), err)
			return
		}
	}
	deadline := time.Now().Add(60 * time.Second)
	for i := 0; ; i++ {
		name := "g" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		u, err := res.Create(ctx, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": grp + "/" + ver, "kind": "Gadget",
			"metadata": map[string]any{"name": name, "namespace": "default"},
			"spec":     map[string]any{"a": "b"},
		}}, metav1.CreateOptions{})
		if err != nil && !strings.Contains(err.Error(), "There can be a delay") {
			t.Logf("OBSERVATION %s legacy ApplyConfiguration create (no labels): REFUSED: %v", sv, err)
			return
		}
		if err != nil {
			if time.Now().After(deadline) {
				t.Logf("OBSERVATION %s legacy ApplyConfiguration create (no labels): still warming up after 60s: %v", sv, err)
				return
			}
			time.Sleep(500 * time.Millisecond)
			continue
		}
		if l := u.GetLabels()[versionLabel]; l != "" {
			t.Logf("OBSERVATION %s legacy ApplyConfiguration create (no labels): admitted, label %s=%q", sv, versionLabel, l)
			return
		}
		_ = res.Delete(ctx, name, metav1.DeleteOptions{})
		if time.Now().After(deadline) {
			t.Logf("OBSERVATION %s legacy ApplyConfiguration create (no labels): admitted but NEVER labelled within 60s (labels %v)", sv, u.GetLabels())
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// observeTypedValueRead installs acmp's reproducer on Pods and returns the apiserver's answer to a
// Pod that triggers it (nil when admitted). It also asserts the negative controls: a Pod with no
// affinity and a Pod with only preferred node affinity are admitted untouched on every version.
func observeTypedValueRead(ctx context.Context, t *testing.T, cl client.Client, dyn dynamic.Interface, sv string) error {
	t.Helper()
	const req = `object.spec.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution`
	pol := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": policyAPIVersion, "kind": "MutatingAdmissionPolicy",
		"metadata": map[string]any{"name": "test-typed-read"},
		"spec": map[string]any{
			"failurePolicy": "Fail", "reinvocationPolicy": "IfNeeded",
			"matchConstraints": map[string]any{
				"matchPolicy": "Exact",
				"resourceRules": []any{map[string]any{
					"apiGroups": []any{""}, "apiVersions": []any{"v1"},
					"operations": []any{"CREATE"}, "resources": []any{"pods"},
				}},
			},
			"matchConditions": []any{map[string]any{
				"name":       "has-required-node-affinity",
				"expression": `has(object.spec.affinity) && has(object.spec.affinity.nodeAffinity) && has(` + req + `)`,
			}},
			"mutations": []any{map[string]any{
				"patchType": "JSONPatch",
				"jsonPatch": map[string]any{
					"expression": `[JSONPatch{op: "replace", path: "/spec/affinity", value: {"nodeAffinity": {"requiredDuringSchedulingIgnoredDuringExecution": ` + req + `}}}]`,
				},
			}},
		},
	}}
	bind := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": policyAPIVersion, "kind": "MutatingAdmissionPolicyBinding",
		"metadata": map[string]any{"name": "test-typed-read"},
		"spec":     map[string]any{"policyName": "test-typed-read"},
	}}
	for _, o := range []*unstructured.Unstructured{pol, bind} {
		if err := cl.Create(ctx, o); err != nil {
			t.Fatalf("the apiserver refused the control %s at install: %v", o.GetKind(), err)
		}
	}
	pods := dyn.Resource(schema.GroupVersionResource{Version: "v1", Resource: "pods"}).Namespace("default")
	required := map[string]any{"nodeSelectorTerms": []any{map[string]any{"matchExpressions": []any{
		map[string]any{"key": "kubernetes.io/os", "operator": "In", "values": []any{"linux"}},
	}}}}
	preferred := []any{map[string]any{"weight": int64(1), "preference": map[string]any{"matchExpressions": []any{
		map[string]any{"key": "kubernetes.io/os", "operator": "In", "values": []any{"linux"}},
	}}}}
	mk := func(name string, aff map[string]any) *unstructured.Unstructured {
		spec := map[string]any{"containers": []any{map[string]any{"name": "c", "image": "x"}}}
		if aff != nil {
			spec["affinity"] = map[string]any{"nodeAffinity": aff}
		}
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "Pod",
			"metadata": map[string]any{"name": name, "namespace": "default"}, "spec": spec,
		}}
	}
	hasPreferred := func(u *unstructured.Unstructured) bool {
		_, f, _ := unstructured.NestedSlice(u.Object, "spec", "affinity", "nodeAffinity", "preferredDuringSchedulingIgnoredDuringExecution")
		return f
	}
	// The trigger carries required AND preferred; a replace that keeps only `required` drops the
	// preferred half, so on a version that admits it the mutation is visible.
	deadline := time.Now().Add(60 * time.Second)
	var trigErr error
	for i := 0; ; i++ {
		name := "trig-" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		u, err := pods.Create(ctx, mk(name, map[string]any{
			"requiredDuringSchedulingIgnoredDuringExecution":  required,
			"preferredDuringSchedulingIgnoredDuringExecution": preferred,
		}), metav1.CreateOptions{})
		if err != nil {
			trigErr = err
			t.Logf("OUTCOME %s CONTROL typed-value-in-map-literal JSONPatch: REFUSED: %v", sv, err)
			break
		}
		if !hasPreferred(u) {
			t.Logf("OUTCOME %s CONTROL typed-value-in-map-literal JSONPatch: ADMITTED and mutated (preferred dropped)", sv)
			break
		}
		_ = pods.Delete(ctx, name, metav1.DeleteOptions{})
		if time.Now().After(deadline) {
			t.Fatalf("the control policy never took effect within 60s on %s", sv)
		}
		time.Sleep(500 * time.Millisecond)
	}
	// Negative controls, after the policy is known to be live.
	if u, err := pods.Create(ctx, mk("neg-none", nil), metav1.CreateOptions{}); err != nil {
		t.Errorf("negative control (no affinity) refused on %s: %v", sv, err)
	} else if _, f, _ := unstructured.NestedMap(u.Object, "spec", "affinity"); f {
		t.Errorf("negative control (no affinity) was mutated on %s", sv)
	}
	if u, err := pods.Create(ctx, mk("neg-pref", map[string]any{"preferredDuringSchedulingIgnoredDuringExecution": preferred}), metav1.CreateOptions{}); err != nil {
		t.Errorf("negative control (preferred only) refused on %s: %v", sv, err)
	} else if !hasPreferred(u) {
		t.Errorf("negative control (preferred only) was mutated on %s", sv)
	}
	return trigErr
}
