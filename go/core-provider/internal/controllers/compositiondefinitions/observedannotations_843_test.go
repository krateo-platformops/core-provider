package compositiondefinitions

import (
	"errors"
	"os"
	"strings"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/plumbing/conditions"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/reconciler"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// core-provider#843: status.observedAnnotationsDigest on a CompositionDefinition. provider-runtime writes the
// status, so the rules are applied at the four ExternalClient methods (see observedannotations.go).

const staleDigestCD843 = "sha256:stale"

func stampedCD843(policy string) *compositiondefinitionsv1alpha1.CompositionDefinition {
	cr := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	cr.SetName("cd")
	cr.SetNamespace("ns")
	cr.SetGeneration(3)
	cr.SetAnnotations(map[string]string{"krateo.io/management-policy": policy})
	cr.SetConditions(rtv1.Available())
	cr.Status.ObservedAnnotationsDigest = staleDigestCD843
	return cr
}

func wantCD843(policy string) string {
	return conditions.JudgedAnnotationsDigest(map[string]string{"krateo.io/management-policy": policy})
}

// runObserveCD843 is Observe's digest bracket around body: the deferred finish registered at the top, the pass
// begun after the live re-read.
func runObserveCD843(e *external, cr *compositiondefinitionsv1alpha1.CompositionDefinition, body func() error) (obsErr error) {
	e.digest = nil
	defer func() { e.digest.finishObserve(cr, obsErr) }()
	e.digest = beginDigestPass(cr)
	return body()
}

func observeCD843(e *external, cr *compositiondefinitionsv1alpha1.CompositionDefinition, fn func()) error {
	return runObserveCD843(e, cr, func() error { fn(); return nil })
}

// A site where Observe decides Ready (they all call recordObservedGeneration): stamped with the digest of the
// annotations Observe was handed, whether Ready changed or not.
func TestCDDigest843_Observe_DecidedReadyStamps(t *testing.T) {
	for _, changed := range []bool{true, false} {
		cr := stampedCD843("*")
		e := &external{}
		_ = observeCD843(e, cr, func() {
			if changed {
				cr.SetConditions(rtv1.Creating())
			}
			e.recordObservedGeneration(cr)
		})
		if got := cr.Status.ObservedAnnotationsDigest; got != wantCD843("*") {
			t.Errorf("Ready changed=%v: stamp = %q, want %q", changed, got, wantCD843("*"))
		}
	}
}

// The digest is of what Observe was handed, not of annotations a later step put on the object.
func TestCDDigest843_Observe_DigestIsOfTheAnnotationsHandedIn(t *testing.T) {
	cr := stampedCD843("handed-in")
	e := &external{}
	_ = observeCD843(e, cr, func() {
		cr.SetAnnotations(map[string]string{"krateo.io/management-policy": "edited-meanwhile"})
		e.recordObservedGeneration(cr)
	})
	if got := cr.Status.ObservedAnnotationsDigest; got != wantCD843("handed-in") {
		t.Errorf("stamp = %q, want the digest of the handed-in annotations %q", got, wantCD843("handed-in"))
	}
}

// An Observe error the runtime answers with Ready=NotObserved is a Ready without a verdict: removed. A
// ReadyAssessed one is the pass's own verdict: stamped.
func TestCDDigest843_Observe_ErrorRemoves_AssessedErrorStamps(t *testing.T) {
	cr := stampedCD843("*")
	e := &external{}
	err := runObserveCD843(e, cr, func() error { return errors.New("could not tell") })
	if err == nil || cr.Status.ObservedAnnotationsDigest != "" {
		t.Errorf("plain error: stamp = %q, want removed", cr.Status.ObservedAnnotationsDigest)
	}

	cr = stampedCD843("*")
	err = runObserveCD843(e, cr, func() error {
		cr.SetConditions(rtv1.Unavailable())
		e.recordObservedGeneration(cr)
		return reconciler.ReadyAssessed(errors.New("chart could not be read"))
	})
	if err == nil || cr.Status.ObservedAnnotationsDigest != wantCD843("*") {
		t.Errorf("assessed error: stamp = %q, want %q", cr.Status.ObservedAnnotationsDigest, wantCD843("*"))
	}
}

// A Ready changed without a verdict (no recordObservedGeneration) removes; Ready untouched leaves.
func TestCDDigest843_Observe_ReadyChangedWithoutVerdictRemoves_UntouchedLeaves(t *testing.T) {
	e := &external{}
	cr := stampedCD843("*")
	_ = observeCD843(e, cr, func() { cr.SetConditions(rtv1.Creating()) })
	if cr.Status.ObservedAnnotationsDigest != "" {
		t.Errorf("Ready changed without a verdict: stamp = %q, want removed", cr.Status.ObservedAnnotationsDigest)
	}

	cr = stampedCD843("*")
	_ = observeCD843(e, cr, func() { cr.SetConditions(rtv1.ReconcileSuccess()) }) // Synced only
	if cr.Status.ObservedAnnotationsDigest != staleDigestCD843 {
		t.Errorf("a pass that sets no Ready changed the stamp: %q", cr.Status.ObservedAnnotationsDigest)
	}
}

// Create and Delete: the runtime sets Creating / Deleting after them, so the stamp goes whether the method failed or
// not (their deferred removal runs on every return).
func TestCDDigest843_CreateAndDeleteRemove(t *testing.T) {
	cr := stampedCD843("*")
	func() {
		defer removeObservedAnnotationsDigest(cr)
	}()
	if cr.Status.ObservedAnnotationsDigest != "" {
		t.Errorf("stamp = %q, want removed", cr.Status.ObservedAnnotationsDigest)
	}
}

// Update decides no verdict: a Ready it leaves keeps the stamp, one it changes loses it.
func TestCDDigest843_Update(t *testing.T) {
	e := &external{}
	cr := stampedCD843("*")
	func() { defer e.beginUpdateDigest(cr)() }()
	if cr.Status.ObservedAnnotationsDigest != staleDigestCD843 {
		t.Errorf("Ready untouched: stamp = %q, want unchanged", cr.Status.ObservedAnnotationsDigest)
	}
	cr = stampedCD843("*")
	func() {
		defer e.beginUpdateDigest(cr)()
		cr.SetConditions(rtv1.Creating())
	}()
	if cr.Status.ObservedAnnotationsDigest != "" {
		t.Errorf("Ready changed: stamp = %q, want removed", cr.Status.ObservedAnnotationsDigest)
	}
}

// Wiring. A source guard: it can only show the four methods MENTION the bracket (it cannot show the bracket runs on
// every return); the behaviour above is tested through the same functions, and the envtest of the real controller
// is where a mis-wired method would show.
func TestCDDigest843_ExternalClientMethodsAreBracketed(t *testing.T) {
	raw, err := os.ReadFile("compositiondefinitions.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	for method, want := range map[string]string{
		"Observe": "e.digest.finishObserve(cr, obsErr)",
		"Create":  "defer removeObservedAnnotationsDigest(cr)",
		"Update":  "defer e.beginUpdateDigest(cr)()",
		"Delete":  "defer removeObservedAnnotationsDigest(cr)",
	} {
		start := strings.Index(src, "func (e *external) "+method+"(")
		if start < 0 {
			t.Fatalf("%s not found", method)
		}
		end := start + strings.Index(src[start:], "\n}\n")
		if !strings.Contains(src[start:end], want) {
			t.Errorf("external.%s does not contain %q: the stamp is not applied on its return", method, want)
		}
	}
}

// recordObservedGeneration records nothing on a definition being deleted (its teardown determines Deleting, not
// whether the spec works), so it is no verdict either: the Ready a deletion pass sets does not stamp.
func TestCDDigest843_DeletedDefinitionIsNoVerdict(t *testing.T) {
	cr := stampedCD843("*")
	now := metav1.Now()
	cr.SetDeletionTimestamp(&now)
	e := &external{}
	_ = observeCD843(e, cr, func() {
		cr.SetConditions(rtv1.Deleting())
		e.recordObservedGeneration(cr)
	})
	if cr.Status.ObservedAnnotationsDigest != "" {
		t.Errorf("stamp = %q on a definition being deleted, want removed (Ready changed without a verdict)", cr.Status.ObservedAnnotationsDigest)
	}
}
