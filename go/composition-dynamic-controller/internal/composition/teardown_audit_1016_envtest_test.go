//go:build envtest

package composition

import (
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// #1016 against a real apiserver, through the handler's own Delete: a child whose finalizer stands for
// work outside the cluster is recorded once, when its DELETE is sent, and not again by the uninstall that
// finds it gone; a plain child's record carries the uid of the live object.
func TestEnvtest_DeletionRecords_1016(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	e := start636(t)
	a := e.arm(t, "audit1016", getter636{url: serveChart636(t, "0.1.0", map[string]string{
		"ext.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: ext\n  namespace: {{ .Release.Namespace }}\n  finalizers: [example.io/external]\ndata:\n  k: v\n",
	})})
	a.firstInstall(false)
	for i := 0; i < 2; i++ { // status.managed, which the deletion reads
		if err := a.observe(); err != nil {
			t.Fatal(err)
		}
	}
	uid := func(name string) string {
		cm, err := e.kube.CoreV1().ConfigMaps(a.ns).Get(e.ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return string(cm.UID)
	}
	ext, app := uid("ext"), uid("app")
	h := newAuditHarness(t)
	a.h.audit = h.r

	if err := e.dyn.Resource(gvr636).Namespace(a.ns).Delete(e.ctx, "fw", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	mg := a.get()
	err := a.h.Delete(e.ctx, mg)
	if err == nil || !strings.Contains(err.Error(), "to finalize before uninstalling") {
		t.Fatalf("first pass: %v, want it to wait for the child", err)
	}
	drained := "configmaps/ext " + ext + " success"
	if got := h.deletions(); len(got) != 1 || !strings.HasPrefix(got[0], drained) {
		t.Fatalf("after the request and before the child is gone: %q, want one record %q", got, drained)
	}
	if err := a.h.Delete(e.ctx, a.get()); err == nil {
		t.Fatal("second pass: the child still holds its finalizer, the uninstall must wait")
	}
	if got := h.deletions(); len(got) != 1 {
		t.Fatalf("a pass that only waits recorded again: %q", got)
	}

	// The provider is done.
	if _, err := e.kube.CoreV1().ConfigMaps(a.ns).Patch(e.ctx, "ext", types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`), metav1.PatchOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := a.h.Delete(e.ctx, a.get()); err != nil {
		t.Fatalf("third pass: %v", err)
	}
	got := h.deletions()
	count := func(prefix string) (n int) {
		for _, r := range got {
			if strings.HasPrefix(r, prefix) {
				n++
			}
		}
		return
	}
	if count("configmaps/ext ") != 1 {
		t.Errorf("the drained child must have exactly one record: %q", got)
	}
	if count("configmaps/app "+app+" success") != 1 {
		t.Errorf("the plain child's record must carry its uid %s: %q", app, got)
	}
	if i := slices.IndexFunc(got, func(r string) bool { return strings.HasPrefix(r, "configmaps/app ") }); i < 1 {
		t.Errorf("the drained child comes first: %q", got)
	}
	// Every record names the composition whose deletion caused it, by uid and generation: that joins it to
	// the request a person sent.
	for _, r := range got {
		if !strings.Contains(r, " cause="+string(mg.GetUID())+"@") || strings.HasSuffix(r, "@") || strings.HasSuffix(r, "@0") {
			t.Errorf("the record does not name its cause by uid %s and generation: %q", mg.GetUID(), r)
		}
	}
	if n := h.excluded(t, "already_gone"); n != 1 {
		t.Errorf("already_gone %d, want 1", n)
	}
}
