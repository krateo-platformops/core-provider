//go:build envtest

package compositiondefinitions

import (
	"context"
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// core-provider#1035 on a real apiserver: definition A is deleted while B, whose chart generates the same
// Kind from another address, exists and has not had its first pass. A pass runs only when the test asks for
// it, so B's missing status is the state under test and not a race the test may lose.

const sibling1035 = "/elsewhere/foo-2.0.0.tgz"

// deleteA deletes A and runs its passes until it is gone, at most max.
func (d *cd644) deleteA1035(max int) (gone bool) {
	d.t.Helper()
	if err := d.e.c.cl.Delete(context.Background(), d.cd()); err != nil {
		d.t.Fatal(err)
	}
	return d.passes1035(max)
}

func (d *cd644) passes1035(max int) (gone bool) {
	d.t.Helper()
	for i := 0; i < max && !d.gone719(); i++ {
		_, _ = d.pass()
	}
	return d.gone719()
}

// instance1035 is the composition, nil when it is gone; a replaced one fails the test.
func instance1035(t *testing.T, e *env644, want deployed) *unstructured.Unstructured {
	t.Helper()
	u, err := e.c.raw.Resource(want.gvr).Namespace(self642CDNS).Get(context.Background(), "one", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	if u.GetUID() != want.inst {
		t.Fatalf("the composition was replaced: uid %s, was %s", u.GetUID(), want.inst)
	}
	return u
}

func wantKept1035(t *testing.T, e *env644, want deployed, when string) *unstructured.Unstructured {
	t.Helper()
	u := instance1035(t, e, want)
	if u == nil || u.GetDeletionTimestamp() != nil {
		t.Fatalf("%s: the composition is uninstalled", when)
	}
	return u
}

func TestEnvtest_1035_ASiblingWithoutStatusTakesTheCompositionsOver(t *testing.T) {
	t.Attr("okf-feature", "definition-delete")
	e := start644(t)
	a, want := orphanDeployed(t, e, "foo", false)
	e.charts.addAt(t, sibling1035, "foo", "2.0.0", `{"type":"object"}`)
	b := e.defineAt984(t, "foo", "foo-b", sibling1035, "2.0.0")
	if s := b.cd().Status; s.Kind != "" || s.ApiVersion != "" {
		t.Fatalf("premise: B has a status already: %+v", s)
	}

	if !a.deleteA1035(8) {
		t.Fatalf("A is still there: Synced=%s %q", a.cond("Synced"), a.message("Synced"))
	}
	wantKept1035(t, e, want, "A is gone, B has had no pass")

	b.rest(12)
	u := wantKept1035(t, e, want, "B has reconciled")
	if got := u.GetLabels()[deploy.CompositionDefinitionNameLabel]; got != "foo-b" {
		t.Errorf("the composition names definition %q, want B: nobody looks after it", got)
	}
}

func TestEnvtest_1035_AnUnreadableSiblingIsWaitedFor(t *testing.T) {
	t.Attr("okf-feature", "definition-delete")
	for _, c := range []struct {
		name string
		end  func(t *testing.T, e *env644, b *cd644)
		kept bool
	}{
		{"until its chart can be read", func(t *testing.T, e *env644, _ *cd644) {
			e.charts.addAt(t, sibling1035, "foo", "2.0.0", `{"type":"object"}`)
		}, true},
		{"until it is deleted", func(t *testing.T, e *env644, b *cd644) {
			if err := e.c.cl.Delete(context.Background(), b.cd()); err != nil {
				t.Fatal(err)
			}
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := start644(t)
			a, want := orphanDeployed(t, e, "foo", false)
			b := e.defineAt984(t, "foo", "foo-b", sibling1035, "2.0.0") // nothing is served there

			if a.deleteA1035(4) {
				t.Fatal("A is gone although B's chart cannot be read")
			}
			wantKept1035(t, e, want, "B's chart cannot be read")
			if m := a.message("Synced"); a.cond("Synced") != "False/ReconcileError" || !strings.Contains(m, b.key.String()) || strings.Contains(m, sibling1035) {
				t.Errorf("Synced=%s %q: it must name B, and not where B's chart comes from", a.cond("Synced"), m)
			}

			c.end(t, e, b)
			if !a.passes1035(8) {
				t.Fatalf("A is still there: Synced=%s %q", a.cond("Synced"), a.message("Synced"))
			}
			if c.kept {
				wantKept1035(t, e, want, "B's chart can be read again")
			} else if instance1035(t, e, want) != nil {
				t.Error("nobody has the Kind any more, and the composition is still there")
			}
		})
	}
}

// The control: with no other definition the last one still uninstalls, and one of another Kind changes nothing.
func TestEnvtest_1035_TheLastDefinitionStillUninstalls(t *testing.T) {
	t.Attr("okf-feature", "definition-delete")
	e := start644(t)
	a, want := orphanDeployed(t, e, "foo", false)
	e.charts.addAt(t, "/elsewhere/bar-2.0.0.tgz", "bar", "2.0.0", `{"type":"object"}`)
	e.defineAt984(t, "bar", "bar", "/elsewhere/bar-2.0.0.tgz", "2.0.0")
	if !a.deleteA1035(8) {
		t.Fatalf("A is still there: Synced=%s %q", a.cond("Synced"), a.message("Synced"))
	}
	if instance1035(t, e, want) != nil {
		t.Error("the composition outlived the only definition of its Kind")
	}
}
