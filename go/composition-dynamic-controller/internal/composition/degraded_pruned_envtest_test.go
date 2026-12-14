//go:build envtest

// status.firstReadyTime when the served CRD does not carry the field yet (057: 163 of 163 served
// versions have a status without x-kubernetes-preserve-unknown-fields, so the apiserver PRUNES an
// undeclared status field). During an upgrade the new cdc can write it before core-provider has
// regenerated the CRD. The write must be keyed on state (the field is absent and Ready is True), not on
// the False->True transition: a transition-keyed write is pruned once and never repeated.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use -p path 1.36.0) \
//	go test -tags envtest ./internal/composition/ -run Envtest_FirstReadyTime_Pruned -v
package composition

import (
	"testing"
	"time"

	apixv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// strictStatus sets the served version's status schema to one WITHOUT x-kubernetes-preserve-unknown-fields,
// declaring what the cdc writes except (unless withFirst) status.firstReadyTime.
func strictStatus(t *testing.T, e *env636, withFirst bool) {
	t.Helper()
	preserve := true
	obj := apixv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: &preserve}
	arr := apixv1.JSONSchemaProps{Type: "array", Items: &apixv1.JSONSchemaPropsOrArray{Schema: &obj}}
	str := apixv1.JSONSchemaProps{Type: "string"}
	num := apixv1.JSONSchemaProps{Type: "integer"}
	props := map[string]apixv1.JSONSchemaProps{
		"conditions": arr, "managed": arr, "health": obj, "unevaluatedChildren": obj, "writtenBy": obj,
		"installFailures": obj, "installRecovery": obj, "helmOperation": obj,
		"unrefreshedFields": {Type: "array", Items: &apixv1.JSONSchemaPropsOrArray{Schema: &str}},
		"failedFields":      {Type: "array", Items: &apixv1.JSONSchemaPropsOrArray{Schema: &str}},
		"digest":            {Type: "string", Default: &apixv1.JSON{Raw: []byte(`""`)}},
		"previousDigest":    str, "managedDigest": str, "helmChartUrl": str, "helmChartVersion": str, "releaseName": str,
		"observedGeneration": num, "previousManagedCount": num, "managedChildrenCount": num,
		"healthEvaluatedChildren": num, "healthyChildrenCount": num, "unreadableChildrenCount": num,
		"zzprobe": str,
	}
	if withFirst {
		props["firstReadyTime"] = apixv1.JSONSchemaProps{Type: "string", Format: "date-time"}
	}
	cli := apiextclient.NewForConfigOrDie(e.cfg).ApiextensionsV1().CustomResourceDefinitions()
	name := gvr636.Resource + "." + gvr636.Group
	crd, err := cli.Get(e.ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"] = apixv1.JSONSchemaProps{Type: "object", Properties: props}
	if _, err := cli.Update(e.ctx, crd, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestEnvtest_FirstReadyTime_PrunedUntilTheCRDGainsIt(t *testing.T) {
	e := start636(t)
	strictStatus(t, e, false)
	a := e.arm(t, "nspruned", getter636{url: valuesChart(t), version: "1.0.0"})
	first := func() string {
		v, _, _ := unstructured.NestedString(a.get().Object, "status", statusFirstReadyTime)
		return v
	}

	_, err := e.dyn.Resource(gvr636).Namespace(a.ns).Create(e.ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gvr636.GroupVersion().String(), "kind": "Firework",
		"metadata": map[string]any{"name": "fw", "namespace": a.ns}, "spec": map[string]any{"k": "v1"},
	}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Control: the schema prunes what it does not declare. Waits for the apiserver to serve the new schema.
	waitUntil(t, "the strict status schema to be served", 30*time.Second, func() bool {
		pu := a.get()
		_ = unstructured.SetNestedField(pu.Object, "x", "status", "undeclared")
		_ = unstructured.SetNestedField(pu.Object, "x", "status", "zzprobe")
		got, err := e.dyn.Resource(gvr636).Namespace(a.ns).UpdateStatus(e.ctx, pu, metav1.UpdateOptions{})
		if err != nil {
			return false
		}
		_, kept, _ := unstructured.NestedString(got.Object, "status", "undeclared")
		_, probe, _ := unstructured.NestedString(got.Object, "status", "zzprobe")
		return !kept && probe
	})
	if err := a.h.Create(e.ctx, a.get()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6 && a.ready() != "True/Available"; i++ {
		if err := a.observe(); err != nil {
			t.Fatal(err)
		}
	}
	if a.ready() != "True/Available" {
		t.Fatalf("control: Ready %s, want True/Available", a.ready())
	}
	if got := first(); got != "" {
		t.Fatalf("control: status.firstReadyTime %q survived a CRD that does not declare it, so nothing here was pruned", got)
	}

	// The CRD gains the field. Ready is already True and stays True: no transition happens, so only a
	// write keyed on state persists it.
	strictStatus(t, e, true)
	waitUntil(t, "status.firstReadyTime to be persisted by a pass with Ready=True", 60*time.Second, func() bool {
		if err := a.observe(); err != nil {
			t.Fatal(err)
		}
		return first() != ""
	})
	if a.ready() != "True/Available" {
		t.Errorf("Ready %s, want True/Available", a.ready())
	}
	if want := condOf(a.get(), "Ready").LastTransitionTime.UTC().Format(time.RFC3339); first() != want {
		t.Errorf("firstReadyTime %q, want Ready's lastTransitionTime %q", first(), want)
	}
}
