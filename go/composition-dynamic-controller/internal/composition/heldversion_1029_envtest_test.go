//go:build envtest

package composition

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// #1029 against a real apiserver, through the handler's own Observe: the definition is on another chart
// version than the controller that has the composition. While the definition switches its compositions over,
// a changed value waits for the other version's controller (#519, the control). While it holds them
// (upgradePolicy Manual without an approval, or Paused), nobody else will apply it, so this one does.
func TestEnvtest_HeldVersionGetsItsChanges_1029(t *testing.T) {
	t.Attr("okf-feature", "upgrade-policy")
	e := start636(t)
	for _, tc := range []struct{ ns, definition string }{{"held-behind", "0.2.0"}, {"held-ahead", "0.0.9"}} {
		t.Run(tc.ns, func(t *testing.T) {
			a := e.arm(t, tc.ns, getter636{})
			a.firstInstall(false)
			if err := a.observe(); err != nil {
				t.Fatal(err)
			}
			value := func() string { return a.cmGet("app").Data["k"] }
			if value() != "v1" {
				t.Fatalf("control: installed with %q", value())
			}
			a.getter(func(g *getter636) { g.definitionVersion = tc.definition })
			a.edit(func(u *unstructured.Unstructured) { _ = unstructured.SetNestedField(u.Object, "v2", "spec", "k") })
			before := a.history()
			if err := a.observe(); err != nil {
				t.Fatal(err)
			}
			if value() != "v1" || a.history() != before {
				t.Fatalf("control: a retiring controller applied the change: %q, history %s", value(), a.history())
			}
			a.getter(func(g *getter636) { g.holds = true })
			if err := a.observe(); err != nil {
				t.Fatal(err)
			}
			if value() != "v2" || a.history() == before {
				t.Errorf("held on its version: the change was not applied: %q, history %s", value(), a.history())
			}
			if got := a.ready(); got != "True/Available" {
				t.Errorf("Ready %s", got)
			}
		})
	}
}
