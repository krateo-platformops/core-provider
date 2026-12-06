package composition

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/conditionreason"
	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	"github.com/krateo-platformops/plumbing/conditions"
	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"

	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// #843: status.observedAnnotationsDigest. One test per place the cdc sets Ready, through the real write
// functions and the one chokepoint (updateStatus), against a fake API server that stores what is sent.

const (
	digestKey843   = "observedAnnotationsDigest"
	policyKey843   = "krateo.io/management-policy"
	staleDigest843 = "sha256:stale"
)

// stamped843 is a stored composition whose Ready was stamped by an earlier pass: Ready=True/Available, a stale
// digest, and the judged annotation policyKey set to policy.
func stamped843(policy string) *unstructured.Unstructured {
	u := srPortal("1", "x")
	u.SetAnnotations(map[string]string{policyKey843: policy})
	if err := unstructuredtools.SetConditions(u, conditionreason.Available.WithMessage("Composition is up-to-date")); err != nil {
		panic(err)
	}
	_ = unstructured.SetNestedField(u.Object, staleDigest843, "status", digestKey843)
	return u
}

func digestOf843(t *testing.T, dyn *dynamicfake.FakeDynamicClient) (string, bool) {
	t.Helper()
	got, err := dyn.Resource(srGVR).Namespace("krateo-system").Get(context.Background(), "portal", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	d, found, _ := unstructured.NestedString(got.Object, "status", digestKey843)
	return d, found
}

func want843(policy string) string {
	return conditions.JudgedAnnotationsDigest(map[string]string{policyKey843: policy})
}

func quietHandler843() *handler {
	return &handler{eventRecorder: *event.NewAPIRecorder(events.NewFakeRecorder(10)), kubeconfig: &rest.Config{Host: "https://x.invalid"}}
}

func mustRemoved843(t *testing.T, dyn *dynamicfake.FakeDynamicClient, site string) {
	t.Helper()
	if d, found := digestOf843(t, dyn); found {
		t.Errorf("%s: sets Ready without a verdict, so status.observedAnnotationsDigest must be removed; it is %q", site, d)
	}
}

// The rollup (setStatus, Observe/Create/Update's verdict): stamps the digest of the annotations the pass was handed.
func TestDigest843_Site_Rollup_SetStatusStamps(t *testing.T) {
	stored := stamped843("*")
	dyn := srFakeDyn(stored)
	mg := stored.DeepCopy()
	// The pass judged policy "*"; the stored Ready is still the old one, so the write sets a NEW Ready.
	_ = unstructuredtools.SetConditions(mg, conditionreason.Unavailable.WithMessage("old"))
	ctx := withPassDigest(context.Background(), mg)
	if err := quietHandler843().setStatus(ctx, mg, &statusManagerOpts{chartURL: "u", chartVersion: "v", conditionType: ConditionTypeAvailable}); err != nil {
		t.Fatal(err)
	}
	if _, err := updateStatus(ctx, mg, srOpts(dyn)); err != nil {
		t.Fatal(err)
	}
	if d, found := digestOf843(t, dyn); !found || d != want843("*") {
		t.Errorf("stamp = %q (found %v), want %q", d, found, want843("*"))
	}
}

// A verdict whose Ready is UNCHANGED still stamps: an annotation edit that changed the digest and not the
// verdict must not leave the reader waiting on a stamp that never matches (plumbing judged.go, rule 2d).
func TestDigest843_Site_Rollup_UnchangedReadyStillRestamps(t *testing.T) {
	stored := stamped843("changed-by-a-person")
	dyn := srFakeDyn(stored)
	mg := stored.DeepCopy()
	ctx := withPassDigest(context.Background(), mg)
	// setStatus's last act on the Ready it just decided (here byte-identical to the stored one), then the write.
	markVerdict(ctx, mg)
	if readyKey(mg) != readyKey(stored) {
		t.Fatal("premise: the verdict's Ready must be the one the pass read")
	}
	if _, err := updateStatus(ctx, mg, srOpts(dyn)); err != nil {
		t.Fatal(err)
	}
	if d, _ := digestOf843(t, dyn); d != want843("changed-by-a-person") {
		t.Errorf("stamp = %q, want the digest of the annotations the pass judged %q", d, want843("changed-by-a-person"))
	}
}

// The pause behind a pending spec change (recordPausePending): a verdict, stamped.
func TestDigest843_Site_PausePending_Stamps(t *testing.T) {
	stored := stamped843("p")
	_ = unstructured.SetNestedField(stored.Object, int64(1), "status", "observedGeneration")
	stored.SetGeneration(2)
	// A pause in effect: without the annotation the resume reset (#842) would retract the pause Ready.
	ann := stored.GetAnnotations()
	ann[compositionMeta.AnnotationKeyReconciliationGracefullyPaused] = "true"
	stored.SetAnnotations(ann)
	dyn := srFakeDyn(stored)
	mg := stored.DeepCopy()
	ctx := withPassDigest(context.Background(), mg)
	if err := recordPausePending(ctx, mg, srOpts(dyn)); err != nil {
		t.Fatal(err)
	}
	want := conditions.JudgedAnnotationsDigest(ann)
	if d, found := digestOf843(t, dyn); !found || d != want {
		t.Errorf("stamp = %q (found %v), want %q", d, found, want)
	}
}

// A failure recorded on Ready (failObserveWithCondition): no verdict, removed.
func TestDigest843_Site_FailObserveWithCondition_Removes(t *testing.T) {
	for _, judged := range []bool{false, true} {
		stored := stamped843("p")
		dyn := srFakeDyn(stored)
		mg := stored.DeepCopy()
		ctx := withPassDigest(context.Background(), mg)
		_ = failObserveWithCondition(ctx, mg, conditionreason.Unavailable.WithMessage("boom"), errors.New("boom"), judged, srOpts(dyn))
		mustRemoved843(t, dyn, "failObserveWithCondition")
	}
}

// Ready kept as last assessed (failObserveKeepingReady): Ready is not set, the stamp stays.
func TestDigest843_Site_KeepingReady_Leaves(t *testing.T) {
	stored := stamped843("p")
	dyn := srFakeDyn(stored)
	mg := stored.DeepCopy()
	ctx := withPassDigest(context.Background(), mg)
	_ = unstructuredtools.SetConditions(mg, conditionreason.ChartInspectorUnavailable.WithMessage("no answer"))
	if err := failObserveKeepingReady(ctx, mg, errors.New("x"), time.Now().Add(time.Minute), srOpts(dyn)); err == nil {
		t.Fatal("want the assessed cause back")
	}
	if d, found := digestOf843(t, dyn); !found || d != staleDigest843 {
		t.Errorf("a write that sets no Ready changed the stamp: %q (found %v)", d, found)
	}
}

// The in-flight helm operation (recordHelmOperation): Ready=False/..., no verdict, removed.
func TestDigest843_Site_HelmOperation_Removes(t *testing.T) {
	stored := stamped843("p")
	dyn := srFakeDyn(stored)
	mg := stored.DeepCopy()
	ctx := withPassDigest(context.Background(), mg)
	if _, err := recordHelmOperation(ctx, mg, "install", time.Now(), srOpts(dyn), logging.NewNopLogger()); err != nil {
		t.Fatal(err)
	}
	mustRemoved843(t, dyn, "recordHelmOperation")
}

// A failed install attempt (recordInstallFailure): Ready=Creating, removed.
func TestDigest843_Site_InstallFailure_Removes(t *testing.T) {
	stored := stamped843("p")
	dyn := srFakeDyn(stored)
	mg := stored.DeepCopy()
	ctx := withPassDigest(context.Background(), mg)
	if _, err := recordInstallFailure(ctx, mg, errors.New("render failed"), time.Now(), srOpts(dyn), logging.NewNopLogger()); err == nil {
		t.Log("returned the failure, as expected")
	}
	mustRemoved843(t, dyn, "recordInstallFailure")
}

// An automatic install retry (recordInstallRecovery) while InstallFailing: Ready=InstallFailing, removed.
func TestDigest843_Site_InstallRecovery_Removes(t *testing.T) {
	stored := stamped843("p")
	_ = unstructured.SetNestedField(stored.Object, int64(installFailingAfter), "status", "installFailures", "count")
	_ = unstructured.SetNestedField(stored.Object, "e", "status", "installFailures", "lastError")
	dyn := srFakeDyn(stored)
	mg := stored.DeepCopy()
	ctx := withPassDigest(context.Background(), mg)
	if _, err := recordInstallRecovery(ctx, mg, 1, "r", "m", time.Now(), srOpts(dyn), logging.NewNopLogger()); err != nil {
		t.Fatal(err)
	}
	mustRemoved843(t, dyn, "recordInstallRecovery")
}

// A failed Create's conditions (recordJudgedGeneration): a Ready without a verdict, removed.
func TestDigest843_Site_FailedCreate_Removes(t *testing.T) {
	stored := stamped843("p")
	dyn := srFakeDyn(stored)
	mg := stored.DeepCopy()
	ctx := withPassDigest(context.Background(), mg)
	recordJudgedGeneration(ctx, mg, []metav1.Condition{conditionreason.Unavailable.WithMessage("refused")}, srOpts(dyn))
	mustRemoved843(t, dyn, "recordJudgedGeneration")
}

// The resume reset (#842): Ready=Unknown/NotObserved is not a verdict. It removes the stamp through the chokepoint.
func TestDigest843_Site_ResumeReset_Removes(t *testing.T) {
	stored := stamped843("p")
	_ = unstructuredtools.SetConditions(stored, conditionreason.ReconcileGracefullyPaused.Condition())
	dyn := srFakeDyn(stored)
	mg := stored.DeepCopy()
	ctx := withPassDigest(context.Background(), mg)
	if _, err := updateStatus(ctx, mg, srOpts(dyn)); err != nil {
		t.Fatal(err)
	}
	mustRemoved843(t, dyn, "the resume reset")
}

// The pause Ready returned to the runtime (Observe's paused branch) carries the digest the runtime writes with it.
func TestDigest843_Site_PausedObserveReturnsTheDigest(t *testing.T) {
	mg := pausedObj(t, "fireworks-sample", metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Available", Message: "m"})
	obs, err := quietHandler843().Observe(context.Background(), mg)
	if err != nil {
		t.Fatal(err)
	}
	if want := conditions.JudgedAnnotationsDigest(mg.GetAnnotations()); obs.ObservedAnnotationsDigest != want {
		t.Errorf("ObservedAnnotationsDigest = %q, want %q (the digest of the annotations the pause judged)", obs.ObservedAnnotationsDigest, want)
	}
}

// Stamped, then a write that sets no Ready (Synced only): the stamp is unchanged.
func TestDigest843_NonReadyWriteLeavesTheStamp(t *testing.T) {
	stored := stamped843("p")
	dyn := srFakeDyn(stored)
	mg := stored.DeepCopy()
	ctx := withPassDigest(context.Background(), mg)
	_ = unstructuredtools.SetConditions(mg, conditionreason.SyncedGracefullyPaused.Condition())
	if _, err := updateStatus(ctx, mg, srOpts(dyn)); err != nil {
		t.Fatal(err)
	}
	if d, found := digestOf843(t, dyn); !found || d != staleDigest843 {
		t.Errorf("a Synced-only write changed the stamp: %q (found %v)", d, found)
	}
}

// The digest is of the annotations the pass was handed plus its OWN writes, never of what a write returned.
func TestDigest843_OwnWritesCountAndAPersonsLaterEditDoesNot(t *testing.T) {
	stored := stamped843("p")
	dyn := srFakeDyn(stored)
	mg := stored.DeepCopy()
	ctx := withPassDigest(context.Background(), mg)

	// The pass's own write of a listed key.
	v := "since"
	notePassAnnotationValue(ctx, compositionMeta.AnnotationKeyHooksUnverified, &v)
	// A person edits the policy after the pass read it: the stored object carries it, the pass never judged it.
	stored.SetAnnotations(map[string]string{policyKey843: "edited-later"})

	_ = unstructuredtools.SetConditions(mg, conditionreason.Unavailable.WithMessage("old"))
	if err := quietHandler843().setStatus(ctx, mg, &statusManagerOpts{chartURL: "u", chartVersion: "v", conditionType: ConditionTypeAvailable}); err != nil {
		t.Fatal(err)
	}
	if _, err := updateStatus(ctx, mg, srOpts(dyn)); err != nil {
		t.Fatal(err)
	}
	want := conditions.JudgedAnnotationsDigest(map[string]string{policyKey843: "p", compositionMeta.AnnotationKeyHooksUnverified: "since"})
	if d, _ := digestOf843(t, dyn); d != want {
		t.Errorf("stamp = %q, want %q", d, want)
	}
}

// A later write of the same pass that sets no Ready must not undo the pass's decision through a stale in-memory copy.
func TestDigest843_ALaterNonReadyWriteInThePassKeepsTheDecision(t *testing.T) {
	stored := stamped843("p")
	dyn := srFakeDyn(stored)
	mg := stored.DeepCopy()
	ctx := withPassDigest(context.Background(), mg)
	_ = unstructuredtools.SetConditions(mg, conditionreason.Unavailable.WithMessage("boom"))
	if _, err := updateStatus(ctx, mg, srOpts(dyn)); err != nil { // sets a Ready without a verdict: removed
		t.Fatal(err)
	}
	stale := stored.DeepCopy() // a copy that still carries the old stamp, re-sent by a later write of the pass
	_ = unstructuredtools.SetConditions(stale, conditionreason.Unavailable.WithMessage("boom"))
	_ = unstructured.SetNestedField(stale.Object, staleDigest843, "status", digestKey843)
	stale.SetResourceVersion("")
	if _, err := updateStatus(ctx, stale, srOpts(dyn)); err != nil {
		t.Fatal(err)
	}
	mustRemoved843(t, dyn, "a later write of the pass")
}
