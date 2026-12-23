//go:build envtest

package composition

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	"helm.sh/helm/v3/pkg/release"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
)

type roundTripper1029 func(*http.Request) (*http.Response, error)

func (f roundTripper1029) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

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

// The approval arrives in the middle of a held pass: the composition moves, and the other version's controller
// has the release from then on. This pass must not write any more. The same pass without the move writes: the
// control. Two reasons to write: a changed value, whose revision the status conflict stops as well (#526), and
// drift, which is repaired before anything could conflict.
func TestEnvtest_HeldPassStopsWhenTheCompositionMoved_1029(t *testing.T) {
	t.Attr("okf-feature", "upgrade-policy")
	e := start636(t)
	for _, phase := range []string{"observe", "update"} {
		for _, reason := range []string{"value", "drift"} {
			for _, moves := range []bool{false, true} {
				name := map[bool]string{false: "stays", true: "moves"}[moves] + "-" + phase + "-" + reason
				t.Run(name, func(t *testing.T) {
					a := e.arm(t, name, getter636{})
					a.firstInstall(false)
					if err := a.observe(); err != nil {
						t.Fatal(err)
					}
					wants := "v2"
					if reason == "value" {
						a.edit(func(u *unstructured.Unstructured) { _ = unstructured.SetNestedField(u.Object, "v2", "spec", "k") })
					} else {
						wants = "v1"
						if _, err := e.kube.CoreV1().ConfigMaps(name).Patch(e.ctx, "app", types.MergePatchType, []byte(`{"data":{"k":"by-hand"}}`), metav1.PatchOptions{}); err != nil {
							t.Fatal(err)
						}
					}
					before, start := a.history(), a.cmGet("app").Data["k"]
					a.getter(func(g *getter636) { g.definitionVersion, g.holds = "0.2.0", true })
					// Both phases write the composition's labels first and read the release after that. The move
					// comes with that read: late enough for this pass's own write to have gone through.
					var moved atomic.Bool
					a.h.kubeconfig = rest.CopyConfig(e.cfg)
					a.h.kubeconfig.Wrap(func(next http.RoundTripper) http.RoundTripper {
						return roundTripper1029(func(r *http.Request) (*http.Response, error) {
							if moves && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/secrets") && moved.CompareAndSwap(false, true) {
								a.moveTo("v0-2-0")
							}
							return next.RoundTrip(r)
						})
					})
					var err error
					if phase == "observe" {
						err = a.observe()
					} else {
						err = a.h.Update(e.ctx, a.get())
					}
					if err != nil || moved.Load() != moves {
						t.Errorf("control: moved %v, want %v; the pass returned %v", moved.Load(), moves, err)
					}
					value := a.cmGet("app").Data["k"]
					if moves && (value != start || a.history() != before) {
						t.Errorf("the composition moved during the pass, and it wrote: value %q -> %q, history %s", start, value, a.history())
					}
					if !moves && value != wants {
						t.Errorf("control: the pass did not write: value %q, want %q", value, wants)
					}
				})
			}
		}
	}
}

// A stuck operation is recovered by the controller that has the composition, and only by it.
func TestEnvtest_StuckOperationLeftAfterTheMove_1029(t *testing.T) {
	t.Attr("okf-feature", "upgrade-policy")
	e := start636(t)
	for _, moved := range []bool{false, true} {
		name := map[bool]string{false: "stuck-stays", true: "stuck-moved"}[moved]
		t.Run(name, func(t *testing.T) {
			a := e.arm(t, name, getter636{})
			a.firstInstall(false)
			if err := a.observe(); err != nil {
				t.Fatal(err)
			}
			a.rewriteHistory(map[int]release.Status{1: release.StatusDeployed, 2: release.StatusPendingUpgrade})
			a.getter(func(g *getter636) { g.definitionVersion, g.holds = "0.2.0", true })
			if moved {
				a.moveTo("v0-2-0")
			}
			before := a.history()
			if err := a.observe(); err != nil {
				t.Fatal(err)
			}
			if wrote := a.history() != before; wrote == moved {
				t.Errorf("moved %v, recovered %v: history %s -> %s", moved, wrote, before, a.history())
			}
		})
	}
}

// moveTo plays the migration: the version label of the composition names another version.
func (a *arm636) moveTo(version string) {
	a.edit(func(u *unstructured.Unstructured) {
		l := u.GetLabels()
		if l == nil {
			l = map[string]string{}
		}
		l[compositionMeta.CompositionVersionLabel] = version
		u.SetLabels(l)
	})
}
