//go:build envtest

package composition

import (
	"net/http"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
)

// A pass that upgrades the release judges Ready by what the release holds now. The recorded children are
// still those of the revision before, all of them ready, until Update records the new ones.
func TestEnvtest_ReadyCountsTheChildrenThatThisPassCreated(t *testing.T) {
	e := start636(t)
	a := e.arm(t, "nsnewchildren", getter636{version: "1.0.0", url: chartOf(t, map[string]string{
		// No controller runs in envtest, so the Deployment stays unready.
		"templates/d.yaml": "{{ if eq .Values.k \"v2\" }}\napiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: late\nspec:\n" +
			"  selector: {matchLabels: {a: b}}\n  template:\n    metadata: {labels: {a: b}}\n    spec:\n      containers: [{name: c, image: i}]\n{{ end }}\n",
		"templates/m.yaml": "{{ if eq .Values.k \"v3\" }}\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: marker\ndata: {}\n{{ end }}\n",
	})})
	rec := &readyWrites{}
	cfg := rest.CopyConfig(e.cfg)
	cfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper { rec.next = rt; return rec }
	a.h.kubeconfig = cfg
	u, err := e.dyn.Resource(gvr636).Namespace(a.ns).Create(e.ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gvr636.GroupVersion().String(), "kind": "Firework",
		"metadata": map[string]any{"name": "fw", "namespace": a.ns}, "spec": map[string]any{"k": "v1"},
	}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.h.Create(e.ctx, u); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6 && a.ready() != "True/Available"; i++ {
		if err := a.observe(); err != nil {
			t.Fatal(err)
		}
	}
	if a.ready() != "True/Available" {
		t.Fatalf("control: Ready %s before the change, want True/Available", a.ready())
	}

	rec.reset()
	a.edit(func(u *unstructured.Unstructured) { _ = unstructured.SetNestedField(u.Object, "v2", "spec", "k") })
	obs, err := a.h.Observe(e.ctx, a.get())
	if err != nil {
		t.Fatal(err)
	}
	if obs.ResourceUpToDate {
		t.Error("Observe must still hand over to Update, which records the children")
	}
	got := a.get()
	if n := managedNames(got); strings.Contains(n, "late") {
		t.Errorf("recorded children = %s: recording them is Update's", n)
	}
	if ready := condOf(got, "Ready"); ready.Status != metav1.ConditionFalse || !strings.Contains(ready.Message, "late") {
		t.Errorf("Ready after Observe = %s/%s %q, want False with the new Deployment named", ready.Status, ready.Reason, ready.Message)
	}
	if err := a.h.Update(e.ctx, a.get()); err != nil {
		t.Fatal(err)
	}
	if n := managedNames(a.get()); !strings.Contains(n, "late") {
		t.Errorf("recorded children after Update = %s, want the Deployment in it", n)
	}
	if strings.Contains(rec.String(), "True/") {
		t.Errorf("a status write said Ready while the Deployment was not: %s", rec)
	}

	// A child without a status is ready as soon as it exists, so it holds nothing up.
	a.edit(func(u *unstructured.Unstructured) { _ = unstructured.SetNestedField(u.Object, "v3", "spec", "k") })
	if _, err := a.h.Observe(e.ctx, a.get()); err != nil {
		t.Fatal(err)
	}
	got = a.get()
	if a.ready() != "True/Available" {
		t.Errorf("Ready with a new ConfigMap = %s, want True/Available", a.ready())
	}
	total, _, _ := unstructured.NestedInt64(got.Object, "status", "managedChildrenCount")
	evaluated, _, _ := unstructured.NestedInt64(got.Object, "status", "healthEvaluatedChildren")
	if total != 2 || evaluated != 2 {
		t.Errorf("children = %d, evaluated = %d, want 2 and 2", total, evaluated)
	}
}

func managedNames(u *unstructured.Unstructured) string {
	l, _, _ := unstructured.NestedSlice(u.Object, "status", "managed")
	var names []string
	for _, m := range l {
		n, _, _ := unstructured.NestedString(m.(map[string]any), "name")
		names = append(names, n)
	}
	return strings.Join(names, ",")
}
