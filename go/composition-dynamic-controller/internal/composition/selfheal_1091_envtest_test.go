//go:build envtest

package composition

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/watch"
)

// Another program sets a field back each time: the repair works, Ready stays True on every write (#1091), and after the
// fifth one an event says so (#1092). A new generation still says that an operation runs.
func TestEnvtest_1091_1092_SelfHeal(t *testing.T) {
	e := start636(t)
	a := e.arm(t, "selfheal", getter636{ann: map[string]string{}, url: serveChart636(t, "0.1.0", map[string]string{
		"cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: contested\n  namespace: {{ .Release.Namespace }}\ndata:\n  k: {{ .Values.k }}\n"})})
	a.firstInstall(false)
	if err := a.observe(); err != nil || a.ready() != "True/Available" {
		t.Fatalf("control: %v, Ready %s", err, a.ready())
	}
	a.drainEvents()

	seen := func(do func()) (readys []string) {
		t.Helper()
		w, err := e.dyn.Resource(gvr636).Namespace(a.ns).Watch(e.ctx, metav1.ListOptions{ResourceVersion: a.get().GetResourceVersion()})
		if err != nil {
			t.Fatal(err)
		}
		defer w.Stop()
		do()
		last := a.get().GetResourceVersion()
		for ev := range w.ResultChan() {
			if ev.Type != watch.Modified {
				t.Fatalf("watch: %v", ev)
			}
			u := ev.Object.(*unstructured.Unstructured)
			if c := condOf(u, "Ready"); c != nil {
				readys = append(readys, string(c.Status)+"/"+c.Reason)
			}
			if u.GetResourceVersion() == last {
				return readys
			}
		}
		return readys
	}

	cms := e.kube.CoreV1().ConfigMaps(a.ns)
	for i := 1; i <= repeatedRepairs; i++ {
		cm := a.cmGet("contested")
		cm.Data["k"] = "SENTINEL"
		if _, err := cms.Update(e.ctx, cm, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		readys := seen(func() {
			if err := a.observe(); err != nil {
				t.Fatal(err)
			}
		})
		if a.cmGet("contested").Data["k"] == "SENTINEL" {
			t.Fatal("not repaired")
		}
		if len(readys) == 0 {
			t.Fatal("VACUOUS: the repair wrote no status")
		}
		for _, r := range readys {
			if r != "True/Available" {
				t.Errorf("repair %d: Ready was %v", i, readys)
			}
		}
		said := strings.Contains(a.drainEvents(), reasonRepairedAgain)
		if said != (i == repeatedRepairs) {
			t.Errorf("repair %d: said=%v", i, said)
		}
	}

	a.edit(func(u *unstructured.Unstructured) { _ = unstructured.SetNestedField(u.Object, "v2", "spec", "k") })
	readys := seen(func() {
		if err := a.observe(); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(strings.Join(readys, " "), "False/HelmOperationInProgress") {
		t.Errorf("a new generation: Ready was %v", readys)
	}
}
