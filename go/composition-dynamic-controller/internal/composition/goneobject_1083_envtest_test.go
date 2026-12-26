//go:build envtest

package composition

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The chart renders an object only while another one exists (as for a person who leaves), and both are deleted from
// outside. The composition forgets the object with one revision and is Ready again.
func TestEnvtest_1083_AnObjectThatIsGoneAndNoLongerRendered(t *testing.T) {
	const ns = "gone-object"
	e := start636(t)
	a := e.arm(t, ns, getter636{ann: map[string]string{}, url: serveChart636(t, "0.1.0", map[string]string{
		"member.yaml": "{{- if lookup \"v1\" \"ConfigMap\" .Release.Namespace \"person\" }}\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: member\n  namespace: {{ .Release.Namespace }}\n{{- end }}\n"})})
	cms := e.kube.CoreV1().ConfigMaps(ns)
	if _, err := cms.Create(e.ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "person"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	a.firstInstall(false)

	lists := func() bool {
		managed, _, _ := unstructured.NestedSlice(a.get().Object, "status", "managed")
		for _, m := range managed {
			if m.(map[string]any)["name"] == "member" {
				return true
			}
		}
		return false
	}
	pass := func(what string, revisions int, listed bool) {
		t.Helper()
		if err := a.observe(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if got := len(strings.Fields(a.history())); got != revisions || lists() != listed || a.ready() != "True/Available" {
			t.Errorf("%s: %d revisions, listed %v, Ready %s; want %d, %v, True/Available", what, got, lists(), a.ready(), revisions, listed)
		}
	}
	remove := func(names ...string) {
		t.Helper()
		for _, n := range names {
			if err := cms.Delete(e.ctx, n, metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	pass("control: nothing happened", 1, true)
	remove("member")
	pass("still rendered: it comes back", 2, true)
	if !a.cm("member") {
		t.Error("an object that is still rendered was not created again")
	}
	remove("person", "member")
	pass("gone and no longer rendered", 3, false)
	for range 3 {
		pass("a pass after", 3, false)
	}
}
