// Package conditionreason is the closed set of reasons a composition's conditions can carry
// (core-provider#515), and the only place in the composition-dynamic-controller that constructs a
// Ready condition.
//
// Consumers gate on Ready's reason with no else-arm: installer's dependency gate and verifier refuse a
// reason they do not know, by design. Until this package the set existed only as whatever the code
// happened to write, and consumers learned it one incident at a time (InventoryNotRecorded,
// HelmOperationInProgress). Here it is declared, and enforced by construction:
//
//   - Reason has unexported fields, so code outside this package cannot make one. A cdc Ready write
//     must name one of the values below, and a reason outside the set does not compile.
//
//   - TestNoReadyConditionBuiltOutsideReadyreason (internal/composition) refuses any other
//     construction of a Ready condition in the module, which the type alone cannot stop.
//
//   - TestReadyReasonTableIsCurrent renders Table, with each reason's verdict as the cdc's own child
//     rollup computes it, into docs/ready-reasons.md and docs/ready-reasons.json, and fails while
//     either file is stale. Those files, at a tag, are what a consumer diffs its classifier against
//     (core-provider#667: the JSON adds each reason's since-version, the action a person takes and
//     the status fields carrying its detail).
//
//   - TestReleasedReasonsAreStillListed fails when a reason a release carried
//     (testdata/released-reasons.txt) is no longer in Table and Deprecated does not name it: a
//     consumer keys on the reason string, so a rename or a removal is breaking.
//
//   - TestReleasedClassesAreUnchanged (internal/composition, where the class is computed) fails when a
//     released reason's class (testdata/released-classes.txt) changes without Doc.Reclassified naming
//     the change: consumers vendor the class, and released-reasons.txt does not see it.
//
// The set also lists the reasons unstructured-runtime writes on these same compositions. The cdc
// cannot construct those (their values are unexported); they are listed because a consumer reading a
// composition sees them all the same.
package conditionreason

import (
	"errors"
	"sort"
	"strings"

	compositioncondition "github.com/krateo-platformops/composition-dynamic-controller/internal/condition"
	cdcmeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	plumbingconditions "github.com/krateo-platformops/plumbing/conditions"
	"github.com/krateo-platformops/plumbing/managementpolicy"
	urmeta "github.com/krateo-platformops/unstructured-runtime/pkg/meta"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"time"
)

// The reason literals this module owns. The runtime's are its own constants.
const (
	// AvailablePartialCoverage: available, and the rollup assessed a MINORITY of the children the
	// composition names (#297).
	ReasonAvailablePartialCoverage = "AvailablePartialCoverage"
	// ChildrenForbidden: not one child could be assessed, and at least one read was refused by RBAC
	// (#318). Matched exactly by installer's dependency gate: never rename it alone.
	ReasonChildrenForbidden = "ChildrenForbidden"
	// ChildrenNotObserved: not one child could be assessed, none was refused by RBAC, and at least one was
	// unassessable because its own controller reports it could not observe it (ObserveFailed;
	// a child at NotObserved is converging since 2026-12-06 and never reaches this). Split out of ZeroEvidence (Diego, 2026-12-05).
	ReasonChildrenNotObserved = "ChildrenNotObserved"
	// InventoryNotRecorded: the composition's managed-children inventory has never been recorded,
	// so there is nothing to assess.
	ReasonInventoryNotRecorded = "InventoryNotRecorded"
	// Degraded: a composition that was Ready, whose chart projects status.health {ready: false, reason: Degraded}.
	// The cdc enforces "was Ready before" through status.firstReadyTime; a composition without it reads Creating instead.
	ReasonDegraded = "Degraded"
	// HelmOperationInProgress: written before an install or uninstall starts (#410).
	ReasonHelmOperationInProgress = "HelmOperationInProgress"
	// InstallFailing (core-provider#636, Diego 2026-11-23): a first install has failed three times or more
	// in a row. Retried after growing pauses.
	ReasonInstallFailing = "InstallFailing"
	// PendingHelmOperation: an earlier helm operation's lock is still within its grace period.
	ReasonPendingHelmOperation = "PendingHelmOperation"
	// HooksMayNotHaveRun: krateo.io/hooks-unverified is set; an interrupted or failed helm operation's
	// hooks may not have run (core-provider#563, #636).
	ReasonHooksMayNotHaveRun = "HooksMayNotHaveRun"
	// CreateWithheldByPolicy and UpdateWithheldByPolicy (unstructured-runtime#110 D4, core-provider#597):
	// krateo.io/management-policy withholds the verb. The literals are plumbing managementpolicy's, the
	// one definition both runtimes report.
	ReasonCreateWithheldByPolicy = managementpolicy.ReasonCreateWithheld
	ReasonUpdateWithheldByPolicy = managementpolicy.ReasonUpdateWithheld
	// RecoveryWithheldByPolicy (core-provider#597, Diego 2026-11-21): this controller's own. A release
	// stuck in a helm operation is not rolled back, because the rollback is a write that
	// krateo.io/management-policy withholds.
	ReasonRecoveryWithheldByPolicy = "RecoveryWithheldByPolicy"
)

// Writer is who writes a reason on a composition.
type Writer string

const (
	WriterCDC     Writer = "composition-dynamic-controller"
	WriterRuntime Writer = "unstructured-runtime"
)

// Reason is one reason Ready can carry, with the status it is always written with.
type Reason struct {
	// condType is the condition this reason is written on: Ready, Synced, ChartRenderable,
	// RBACComplete or ApiResolved (core-provider#528).
	condType string
	reason   string
	status   metav1.ConditionStatus
	writer   Writer
	meaning  string
	clears   Clearance
	doc      *Doc // a pointer, so Reason stays comparable (a switch on it compiles)
}

// Unreleased is the Since of a reason no release carries yet; write it as `Since: Unreleased`. The
// release that ships it replaces it with its own tag and appends the reason to
// testdata/released-reasons.txt, both done by RELEASE_TAG=X.Y.Z UPDATE_READY_REASONS=1 go test -tags releasegate
// ./internal/conditionreason/ -run '^TestReasonTablesAreReleaseReady$' (docs/release.md); release-tag.yaml
// runs the same test without UPDATE and refuses a tag that still has one.
const Unreleased = "unreleased"

// Display is how a page that lists a composition's conditions shows a condition other than Ready (#996), as for a
// definition's: error means something does not work for people now, warning that somebody should do something, info
// that it is good to know, none otherwise. Ready's own answer is its verdict, so a Ready row has none.
type Display string

const (
	DisplayNone    Display = "none"
	DisplayInfo    Display = "info"
	DisplayWarning Display = "warning"
	DisplayError   Display = "error"
)

// Displays is every value a Display may take.
var Displays = []Display{DisplayNone, DisplayInfo, DisplayWarning, DisplayError}

// Doc is what docs/ready-reasons.json publishes about a reason beyond its condition (core-provider#667).
type Doc struct {
	// Display is how a page shows this reason (#996): required on every row whose condition is not Ready,
	// refused on a Ready row (its verdict is the answer).
	Display Display
	// Since is the first core-provider release tag whose released source contains the reason: the
	// module's own non-test source plus the unstructured-runtime and plumbing versions its go.mod pins
	// (a runtime-written reason's literal lives in the runtime), and, on a type other than Ready and
	// Synced, the type's literal too. Backfilled once from `git tag -l '2.*'`; for a literal that
	// another type also used first, it is a lower bound. 2.12.0 is the floor: the cdc joined the
	// monorepo there. Unreleased until a release ships it.
	Since string
	// Action is what a PERSON does on seeing the reason: short, plain, never a command line. The
	// portal shows it as is, so changing it is a UI change. Required unless the reason is healthy or
	// steady.
	Action string
	// Actors is who must act (#667): set on every action that is not a wait, and on a wait whose step
	// is a portal control; empty otherwise. The action's words need not name them.
	Actors []Actor
	// Control is the portal control the person uses, by its on-screen label, when one exists: one of
	// ControlResume and ControlClearCreatePending. agentiko's runAction reads it.
	Control string
	// Annotation is the annotation the person's step sets or removes, when it is one. The action never
	// names it: the portal shows it under Details. Built from the constant the code reads it by.
	Annotation *Annotation
	// DetailFields are JSON paths of the status fields this controller writes with the reason, beyond
	// the condition's own message. Each must be declared in core-provider's status.schema.json.
	DetailFields []string
	// Reclassified is set on a row whose class (its parent verdict, docs/ready-reasons.md's `parent
	// verdict` column) changed after a release carried it. TestReleasedClassesAreUnchanged
	// (internal/composition, which computes the verdict) fails a released row whose class differs from
	// testdata/released-classes.txt unless this names the change, so a reclassification is visible and
	// deliberate: consumers vendor the class and a silent change breaks their gates. The same
	// mechanism, with the same names, as core-provider's internal/cdreason.
	Reclassified *Reclassified
	// ClearsBy is who clears a not-True Ready row of this writer, DECLARED here and never derived from the
	// row's class or clearance (core-provider#852): clearance says how long, ClearsBy says who. It is
	// published in the registry-schema-v1 file and is required on every row whose status is not True; a True
	// row has none. See ClearsBy for the vocabulary.
	ClearsBy ClearsBy
	// Undetermined is set exactly when ClearsBy is ClearsByUndetermined: the candidate routes and why the
	// writer cannot tell which applies.
	Undetermined *Undetermined
	// Rerouted is set on a row whose route (Route: its ClearsBy, and for an undetermined one its candidate
	// routes) changed after a release carried it. A released row's route changes only with it: consumers
	// derive alerts from the route, so a change must be visible in the diff and named in the tag message
	// (testdata/released-clearsby.txt, releasedclearsby_test.go).
	Rerouted *Rerouted
}

// ClearsBy is the route by which a not-True Ready reason is cleared (plumbing's registry schema v1):
//
//   - controller: the writer EXPECTS a later pass to clear it with nothing else changing. An incidental
//     clear (a resync that promises nothing) does not count.
//   - deliberate: the reason is a deliberate resting state, cleared by neither a pass nor a fix.
//   - metadata: a person edits an annotation or label.
//   - spec: a person (or a definition) changes a spec.
//   - outside: something outside the object and its controller changes (RBAC, a registry, a cluster).
//   - undetermined: the writer cannot tell which of two or more routes applies; Undetermined names them.
type ClearsBy string

const (
	ClearsByController   ClearsBy = "controller"
	ClearsByDeliberate   ClearsBy = "deliberate"
	ClearsByMetadata     ClearsBy = "metadata"
	ClearsBySpec         ClearsBy = "spec"
	ClearsByOutside      ClearsBy = "outside"
	ClearsByUndetermined ClearsBy = "undetermined"
)

// Undetermined is the entry of a registry's `_undetermined` map: at least two distinct routes, from
// controller, spec, metadata and outside, sorted, and a sentence on why the writer cannot choose.
type Undetermined struct {
	Routes []ClearsBy
	Why    string
}

// ClearsBy is the declared route, empty on a True row.
func (r Reason) ClearsBy() ClearsBy { return r.docOf().ClearsBy }

// Undetermined is the candidate routes of an undetermined row, or nil.
func (r Reason) Undetermined() *Undetermined {
	if u := r.docOf().Undetermined; u != nil {
		return &Undetermined{Routes: append([]ClearsBy(nil), u.Routes...), Why: u.Why}
	}
	return nil
}

// Verdict is a reason's class: how a parent composition's rollup reads a child carrying it, the text of
// docs/ready-reasons.md's `parent verdict` column. The verdict itself is computed by the rollup
// (internal/composition krateoReady); these are the words, for Reclassified and the recorded classes.
type Verdict string

const (
	Healthy     Verdict = "healthy"
	Converging  Verdict = "converging"
	Failed      Verdict = "failed"
	Unevaluated Verdict = "unevaluated (rolls up as healthy)"
)

// Reclassified records that a released row's class changed: In is the release that ships the new
// class (or Unreleased), From the class the last release recorded.
type Reclassified struct {
	In   string
	From Verdict
}

// Reclassified is how the row's class changed after a release carried it, or nil.
func (r Reason) Reclassified() *Reclassified {
	if c := r.docOf().Reclassified; c != nil {
		cp := *c
		return &cp
	}
	return nil
}

// Rerouted records that a released row's route changed: In is the release that ships the new route
// (or Unreleased), From the route the last release recorded (see Route).
type Rerouted struct {
	In   string
	From string
}

// Rerouted is how the row's route changed after a release carried it, or nil.
func (r Reason) Rerouted() *Rerouted {
	if c := r.docOf().Rerouted; c != nil {
		cp := *c
		return &cp
	}
	return nil
}

// Route is the row's clearsBy as testdata/released-clearsby.txt records it: the ClearsBy, with an
// undetermined row's candidate routes (sorted) after a colon, joined by +, or "none" when it has none.
func (r Reason) Route() string {
	d := r.docOf()
	switch {
	case d.ClearsBy == "":
		return "none"
	case d.ClearsBy != ClearsByUndetermined || d.Undetermined == nil:
		return string(d.ClearsBy)
	}
	routes := make([]string, 0, len(d.Undetermined.Routes))
	for _, c := range d.Undetermined.Routes {
		routes = append(routes, string(c))
	}
	sort.Strings(routes)
	return string(d.ClearsBy) + ":" + strings.Join(routes, "+")
}

// Since is the first release carrying the reason, or Unreleased.
func (r Reason) Since() string { return r.docOf().Since }

// Display is how a page shows the reason (#996); empty on a Ready row.
func (r Reason) Display() Display { return r.docOf().Display }

// Action is what a person does on seeing it.
func (r Reason) Action() string { return r.docOf().Action }

// DetailFields are the status fields carrying its detail.
func (r Reason) DetailFields() []string { return append([]string(nil), r.docOf().DetailFields...) }

// Annotation is the annotation a person's step changes (#667), and how.
type Annotation struct {
	Name string
	Op   AnnotationOp
	// Value is the value to set, for AnnotationSet only.
	Value *string
}

// AnnotationOp is what the person's step does to the annotation. A machine consumer (agentiko's
// runAction) acts on it, so the three are told apart rather than inferred from a missing value.
type AnnotationOp string

const (
	// AnnotationRemove: the step removes the annotation. No value.
	AnnotationRemove AnnotationOp = "remove"
	// AnnotationSet: the step sets the annotation to Value, which is required.
	AnnotationSet AnnotationOp = "set"
	// AnnotationEdit: the person chooses the value, and the action's words say what to allow. No value.
	AnnotationEdit AnnotationOp = "edit"
)

// removeAnnotation is a step that removes name.
func removeAnnotation(name string) *Annotation { return &Annotation{Name: name, Op: AnnotationRemove} }

// setAnnotation is a step that sets name to value.
func setAnnotation(name, value string) *Annotation {
	return &Annotation{Name: name, Op: AnnotationSet, Value: &value}
}

// editAnnotation is a step whose value the person chooses.
func editAnnotation(name string) *Annotation { return &Annotation{Name: name, Op: AnnotationEdit} }

// The portal's controls an action may name, by their on-screen label (portal main, 2026-11-25): the
// composition page's Pause/Resume, which toggles krateo.io/paused, and the resource page's "Clear
// create-pending annotation", which removes krateo.io/external-create-pending. The composition page's
// Sync button only re-reads data and is never an action.
const (
	ControlResume             = "Resume"
	ControlClearCreatePending = "Clear create-pending annotation"
)

// Actor is who must act on a reason (#667).
type Actor string

const (
	// ActorYou: the person reading the portal, who owns the composition or its values.
	ActorYou Actor = "you"
	// ActorAdmin: an admin of the cluster (RBAC, policies, installed components).
	ActorAdmin Actor = "admin"
	// ActorMaintainers: the blueprint's maintainers (its chart, schema and data sources).
	ActorMaintainers Actor = "maintainers"
)

// Actors is who must act, or none for a wait.
func (r Reason) Actors() []Actor { return append([]Actor(nil), r.docOf().Actors...) }

// Control is the portal control the person uses, or "".
func (r Reason) Control() string { return r.docOf().Control }

// Annotation is the annotation the person's step sets or removes, or nil.
func (r Reason) Annotation() *Annotation {
	if a := r.docOf().Annotation; a != nil {
		c := *a
		return &c
	}
	return nil
}

// docOf is r's Doc, empty for the zero Reason.
func (r Reason) docOf() Doc {
	if r.doc == nil {
		return Doc{}
	}
	return *r.doc
}

// Removed is a reason a release carried and this registry no longer lists (core-provider#667).
type Removed struct {
	Condition string
	Reason    string
	Status    metav1.ConditionStatus
	Writer    Writer
	// RemovedIn is the first release without it, or Unreleased.
	RemovedIn string
	// Note says what a consumer reads instead.
	Note string
}

// deprecated is every released reason removed from Table, oldest first. A rename is a removal here
// plus an addition to Table. Empty: no released reason has been removed since the list began.
var deprecated = []Removed{}

// Deprecated is every released reason removed from Table.
func Deprecated() []Removed { return append([]Removed(nil), deprecated...) }

// ClearKind is how long a reason is expected to last (core-provider#522): what a consumer should do
// on seeing it, re-read soon, wait for a timer, or treat it as a state.
type ClearKind string

const (
	// Steady: the healthy end state, not expected to clear.
	Steady ClearKind = "steady"
	// Timer: clears when an operation returns, bounded by a named timer.
	Timer ClearKind = "timer"
	// NextPass: clears on the next reconcile, normally within the resync interval or the retry backoff.
	NextPass ClearKind = "next pass"
	// Indefinite: lasts until something outside this controller changes (a child, a permission).
	Indefinite ClearKind = "indefinite"
)

// Clearance is a reason's expected lifetime. Note names the controller's timers by key in braces,
// {helmOperationTimeout}, {pendingOperationGrace} or {childTeardownGrace}: the rendering in
// internal/composition substitutes their values and the variables that set them, so a changed
// timeout changes docs/ready-reasons.md.
type Clearance struct {
	Kind ClearKind
	Note string
}

// String is the reason as written on the condition.
func (r Reason) String() string { return r.reason }

// Status is the status the reason is always written with.
func (r Reason) Status() metav1.ConditionStatus { return r.status }

// Writer is who writes it.
func (r Reason) Writer() Writer { return r.writer }

// Meaning is one line on when it is written.
func (r Reason) Meaning() string { return r.meaning }

// Clears is how long the reason is expected to last.
func (r Reason) Clears() Clearance { return r.clears }

// Condition is the Ready condition carrying r, with no message.
func (r Reason) Condition() metav1.Condition {
	return metav1.Condition{
		Type:               r.condType,
		Status:             r.status,
		LastTransitionTime: metav1.Now(),
		Reason:             r.reason,
	}
}

// WithMessage is r's Ready condition with message.
func (r Reason) WithMessage(message string) metav1.Condition {
	c := r.Condition()
	c.Message = message
	return c
}

// The reasons the composition-dynamic-controller writes.
var (
	Available = ready(condition.ReasonAvailable, metav1.ConditionTrue, WriterCDC,
		"stampReady: the health verdict is healthy, over most of the children it names", Clearance{Steady, "the healthy end state"},
		Doc{Since: "2.12.0", Action: "Nothing to do: the composition's health verdict is healthy over most of its resources."})
	AvailablePartialCoverage = ready(ReasonAvailablePartialCoverage, metav1.ConditionTrue, WriterCDC,
		"stampReady: healthy, but the rollup assessed a minority of the children it names (#297)", Clearance{Steady, "the healthy end state, over a minority of the children named"},
		Doc{Since: "2.13.54", Action: "Nothing to do: the composition is healthy, but most of its resources could not be health-evaluated; the message names which.", DetailFields: []string{"status.healthEvaluatedChildren", "status.managedChildrenCount"}})
	ReconcileGracefullyPaused = ready(compositioncondition.ReasonReconcileGracefullyPaused, metav1.ConditionTrue, WriterCDC,
		"Observe, and setGracefullyPausedCondition: krateo.io/gracefully-paused is in effect (Synced=False is the liveness half)", Clearance{Steady, "until krateo.io/gracefully-paused is removed; paired with Synced=False/ReconcileGracefullyPaused"},
		Doc{Since: "2.12.0", Action: "An admin resumes it by removing the graceful pause.", Actors: []Actor{ActorAdmin}, Annotation: removeAnnotation(cdcmeta.AnnotationKeyReconciliationGracefullyPaused)})
	// ReconcileGracefullyPausedPending is the SAME reason as ReconcileGracefullyPaused under Unknown: the pause is in
	// effect AND a spec change (metadata.generation ahead of status.observedGeneration) waits behind it (#831).
	// True would read "as it should be" while the change is not applied. A row's identity is (condition, status,
	// reason), so the two coexist.
	ReconcileGracefullyPausedPending = ready(compositioncondition.ReasonReconcileGracefullyPaused, metav1.ConditionUnknown, WriterCDC,
		"Observe: krateo.io/gracefully-paused is in effect and the composition's generation is ahead of status.observedGeneration, so a spec change is pending behind the pause (status.observedGeneration is stamped in the same write; message: the pause and the pending change). Once written it stays until the pause is removed",
		Clearance{Indefinite, "until the composition is resumed: the pause annotation is removed and the pending change is applied"},
		Doc{Since: "2.13.162", Action: "Resume the composition (remove the pause annotation) to apply the pending change.", Actors: []Actor{ActorAdmin}, Annotation: removeAnnotation(cdcmeta.AnnotationKeyReconciliationGracefullyPaused), ClearsBy: ClearsByDeliberate})
	// ReadyNotObserved is what a cdc pause reason (ReconcileGracefullyPaused, either status) becomes on the first pass
	// that is not gracefully paused (#842): the pause is gone, and nothing has judged the composition since. It
	// carries no status.observedGeneration stamp, because it is not a verdict.
	ReadyNotObserved = ready(plumbingconditions.ReasonNotObserved, metav1.ConditionUnknown, WriterCDC,
		"resumeReset: the composition was gracefully paused and krateo.io/gracefully-paused is gone, so the pause Ready (ReconcileGracefullyPaused, True or Unknown) was retracted in the first pass that is not paused, and that pass has not stamped a verdict yet (#842); written together with Synced=Unknown/NotObserved, with no status.observedGeneration stamp; a pass that stamps a real Ready never writes it",
		Clearance{NextPass, "the next pass that observes the composition stamps Ready"},
		Doc{Since: "2.13.162", Action: "Wait: the composition was resumed and has not been assessed since; the next successful pass records its health. If this lasts, the controller's events say why the pass fails.", ClearsBy: ClearsByController})
	Creating = ready(condition.ReasonCreating, metav1.ConditionFalse, WriterCDC,
		"stampReady: a child is converging; also stamped after Create's install (ConditionTypeCreating)", Clearance{Indefinite, "until the converging child converges; no deadline (core-provider#498 adds one)"},
		Doc{Since: "2.12.0", Action: "Wait: it clears when the composition's resources are ready. If it lasts, the message says what is still converging.", DetailFields: []string{"status.installFailures.count", "status.installFailures.lastError"}, ClearsBy: ClearsByController})
	Unavailable = ready(condition.ReasonUnavailable, metav1.ConditionFalse, WriterCDC,
		"stampReady: the health verdict is failing, which includes a StatefulSet, DaemonSet or ReplicaSet child whose rollout made no progress for its deadline (#498); failObserveWithFinding: Observe failed, the message is the error; createFailedOnDerivedRBAC: a first render the chart or the values refuse, or RBAC the API server refuses, the message is the error (#646); any other failure there stays Creating", Clearance{Indefinite, "until the failing child, or the observation, recovers"},
		Doc{Since: "2.12.0", Action: "Fix what the message names: a failing resource, values the chart refuses, or a missing permission.", Actors: []Actor{ActorYou, ActorAdmin}, ClearsBy: ClearsByController})
	Degraded = ready(ReasonDegraded, metav1.ConditionFalse, WriterCDC,
		"stampReady: the chart projects status.health {ready: false, reason: Degraded} (case-insensitive) and the composition was Ready before, which the cdc enforces: honoured only when status.firstReadyTime is set (the cdc writes it once, with the first Ready=True, and never clears it; a composition not Ready at the upgrade to the release that adds it gets it when it next becomes Ready); a composition without it gets Creating with the chart's message instead; a child the rollup observed as failed still wins, as Unavailable; the message is the chart's",
		Clearance{Indefinite, "as long as the chart projects it; it clears when the chart projects ready or withdraws the projection (an empty object), and the rollup decides again"},
		Doc{Since: "2.13.161", Action: "Wait: the chart reports some of its parts not ready; its message names which. It usually clears as they recover.", ClearsBy: ClearsByController})
	HelmOperationInProgress = ready(ReasonHelmOperationInProgress, metav1.ConditionFalse, WriterCDC,
		"recordHelmOperation, before an install or uninstall (#410); the message names the start time and the per-hook bound", Clearance{Timer, "until the install or uninstall returns; each hook and each wait must finish within {helmOperationTimeout}, and the message carries the start time"},
		Doc{Since: "2.13.81", Action: "Wait: it clears when the install or uninstall returns.", DetailFields: []string{"status.helmOperation.phase", "status.helmOperation.startedAt", "status.helmOperation.startedBy"}, ClearsBy: ClearsByController})
	InstallFailing = ready(ReasonInstallFailing, metav1.ConditionFalse, WriterCDC,
		"recordInstallFailure, from the 3rd consecutive failed attempt of a first install (the first two are Creating); kept, with what is running in its message, while a retry is in flight (#636); the message names the failed attempts (status.installFailures.count), the automatic retries (status.installRecovery.count) and the last error. A retried interruption is not a failed attempt",
		Clearance{Indefinite, "until an attempt succeeds; retried after growing pauses, with no cap"},
		Doc{Since: "2.13.129", Action: "Fix the error the message names, often in the composition's values; the install is retried automatically.", Actors: []Actor{ActorYou, ActorMaintainers}, DetailFields: []string{"status.installFailures.count", "status.installFailures.lastError", "status.installFailures.lastAt", "status.installRecovery.count"}, ClearsBy: ClearsByUndetermined, Undetermined: &Undetermined{Routes: []ClearsBy{ClearsByOutside, ClearsBySpec}, Why: "the install is retried after growing pauses with no cap, but a first install that has failed three times does not clear without a changed cause, and the writer records only the error text, not its class: composition values the chart refuses (spec), or something the chart or a hook depends on that lives outside the object (a registry, a hook's target, a permission)"}})
	PendingHelmOperation = ready(ReasonPendingHelmOperation, metav1.ConditionFalse, WriterCDC,
		"Observe: a release is pending within its grace period, so this reconcile stands down", Clearance{Timer, "until the pending operation settles; otherwise rolled back once pending longer than {pendingOperationGrace} (at once when the pod that started it is gone); the message says how long it has been pending"},
		Doc{Since: "2.12.0", Action: "Wait: it clears when the pending helm operation settles, or when it is rolled back automatically after the grace period.", ClearsBy: ClearsByController})
	HooksMayNotHaveRun = ready(ReasonHooksMayNotHaveRun, metav1.ConditionFalse, WriterCDC,
		"stampReady: krateo.io/hooks-unverified is set: a release stuck pending with no deployed revision before it was rolled back to itself, so the interrupted operation's hooks may not have run (#563); outranks the rollup, whose reason the message keeps. A FIRST install of this controller's that was interrupted or failed, and never deployed, is instead installed again with every install hook (#629, #636), so this reason then means it was not: krateo.io/interrupted-install-recovery is set, an interrupted one reached its cap, or the management policy withholds create (it was rolled back to itself or upgraded, and the upgrade's hooks are not the install's); or the policy withholds update, so nothing is written to the release (no annotation in that case); or the release was live once or is not this controller's",
		Clearance{Indefinite, "until a human who has verified the hooks' effects removes krateo.io/hooks-unverified, or the next successful helm install or upgrade after the recovery runs its hooks and removes it"},
		Doc{Since: "2.13.108", Action: "An admin checks that the chart's install hooks did their work, then marks them as verified.", Actors: []Actor{ActorAdmin}, Annotation: removeAnnotation(cdcmeta.AnnotationKeyHooksUnverified), ClearsBy: ClearsByMetadata})
	ZeroEvidence = ready(condition.ReasonZeroEvidence, metav1.ConditionUnknown, WriterCDC,
		"stampReady: no child could be assessed, because the children read fine and expose no readiness signal this controller can read: nothing to judge (#165). The other two causes of \"nothing assessed\" have their own reasons and outrank it: ChildrenForbidden (a read refused by RBAC) and ChildrenNotObserved (a child's own controller reports ObserveFailed)", Clearance{Indefinite, "until at least one child can be assessed"},
		Doc{Since: "2.13.36", Action: "None of its resources could be checked yet. Check that they exist and report their state; it clears once one can be checked.", Actors: []Actor{ActorYou}, DetailFields: []string{"status.managedChildrenCount", "status.healthEvaluatedChildren", "status.unevaluatedChildren"}, ClearsBy: ClearsByDeliberate})
	// GrantNotSettled: an already-Ready composition whose RBAC grant (COMPOSITION_CONTROLLER_RBAC_GRANT=wait) is
	// pending or the granter away, past the 5-minute grace (#577). Unknown, not Creating: the release is live
	// and untouched, and Creating would read "setting up" and hide its address.
	GrantNotSettled = ready(ReasonGrantNotSettled, metav1.ConditionUnknown, WriterCDC,
		"Observe, with COMPOSITION_CONTROLLER_RBAC_GRANT=wait: the composition was Ready, core-provider's RBAC grant has been pending or its granter away for longer than the 5-minute grace, and the running release is left as it is (message: the grant state and since when)",
		Clearance{Indefinite, "until core-provider records the grant (Ready is then stamped again from the children)"},
		Doc{Since: "2.13.161", Action: "Read why core-provider's RBAC grant is not in place: the composition's RBAC status says. The running release is untouched.", Actors: []Actor{ActorAdmin}, ClearsBy: ClearsByController})
	ChildrenForbidden = ready(ReasonChildrenForbidden, metav1.ConditionUnknown, WriterCDC,
		"stampReady: no child could be assessed, and at least one read was refused by RBAC (#318)", Clearance{Indefinite, "until the controller may read its children (an RBAC change)"},
		Doc{Since: "2.13.61", Reclassified: &Reclassified{In: "2.13.162", From: Converging}, Action: "An admin lets the composition's controller read its resources.", Actors: []Actor{ActorAdmin}, DetailFields: []string{"status.managedChildrenCount", "status.unreadableChildrenCount"}, ClearsBy: ClearsByOutside})
	ChildrenNotObserved = ready(ReasonChildrenNotObserved, metav1.ConditionUnknown, WriterCDC,
		"stampReady: no child could be assessed, and at least one was unassessable because its own controller reports it could not observe it (ObserveFailed, #574; reachable ONLY via ObserveFailed since 2026-12-06, when a child at NotObserved became converging and so holds the parent at Creating instead); none was refused by RBAC, which would be ChildrenForbidden; the message names those children",
		Clearance{Indefinite, "until the children's own controllers observe them again"},
		Doc{Since: "2.13.162", Action: "Look at the controllers of the resources the message names; they cannot currently observe them.", Actors: []Actor{ActorAdmin}, DetailFields: []string{"status.managedChildrenCount", "status.healthEvaluatedChildren", "status.unevaluatedChildren"}, ClearsBy: ClearsByController})
	InventoryNotRecorded = ready(ReasonInventoryNotRecorded, metav1.ConditionUnknown, WriterCDC,
		"stampReady: the managed-children inventory was never recorded", Clearance{NextPass, "the next Update records the inventory (core-provider#326)"},
		Doc{Since: "2.13.61", Action: "Wait: the next reconcile records the composition's resources, and it clears.", ClearsBy: ClearsByController})
	CreateWithheldByPolicy = ready(ReasonCreateWithheldByPolicy, metav1.ConditionFalse, WriterCDC,
		"Observe: the release is not installed and krateo.io/management-policy withholds create, so nothing is installed (#110 D4, #597); the message names the policy value and how to allow create",
		Clearance{Indefinite, "until a human changes krateo.io/management-policy to allow create, or installs the release by other means"},
		Doc{Since: "2.13.118", Action: "An admin changes its management policy to allow create.", Actors: []Actor{ActorAdmin}, Annotation: editAnnotation(managementpolicy.AnnotationKey), ClearsBy: ClearsByUndetermined, Undetermined: &Undetermined{Routes: []ClearsBy{ClearsByMetadata, ClearsByOutside}, Why: "two routes clear it and the writer cannot tell which applies: edit krateo.io/management-policy to allow create (metadata), or have the release installed outside Krateo under the composition's release name and namespace, which Observe then finds by name and stamps Ready from (outside; a release whose recorded identity is another composition's is refused, one with no recorded identity is not)"}, Rerouted: &Rerouted{In: "2.13.164", From: "metadata"}})
	UpdateWithheldByPolicy = ready(ReasonUpdateWithheldByPolicy, metav1.ConditionTrue, WriterCDC,
		"stampReady: healthy, and krateo.io/management-policy withholds update, so the INSTALLED chart is FROZEN: a changed chart version or values, or drift, is reported and not applied, so the release may not be at the definition's chart version or values (#110 D4/D7, #597); the message names the installed and wanted versions, the drifted children, or why drift could not be assessed. Replaces only Available: a failing rollup keeps its own reason, and its message notes the withheld update",
		Clearance{Indefinite, "until krateo.io/management-policy allows update, or the definition's chart and the composition's values return to what is installed"},
		Doc{Since: "2.13.118", Action: "Its management policy doesn't allow updates. An admin can allow them; the edit then applies.", Actors: []Actor{ActorAdmin}, Annotation: editAnnotation(managementpolicy.AnnotationKey)})
	RecoveryWithheldByPolicy = ready(ReasonRecoveryWithheldByPolicy, metav1.ConditionFalse, WriterCDC,
		"Observe: the release is stuck in a helm operation past its grace period (or its controller is gone), and the recovery, a helm rollback, is a write krateo.io/management-policy withholds (it withholds update), so the release is not rolled back (#597); the message names the helm status, how long it has been pending, and what would recover it",
		Clearance{Indefinite, "until a human recovers the release (for example a helm rollback), or krateo.io/management-policy allows update and the next reconcile recovers it"},
		Doc{Since: "2.13.118", Action: "An admin recovers the failed release, or allows updates in its management policy so it recovers automatically.", Actors: []Actor{ActorAdmin}, Annotation: editAnnotation(managementpolicy.AnnotationKey), ClearsBy: ClearsByUndetermined, Undetermined: &Undetermined{Routes: []ClearsBy{ClearsByMetadata, ClearsByOutside}, Why: "two different human steps clear it and the writer recommends both: recover the stuck release itself (a helm rollback, outside the object), or edit krateo.io/management-policy to allow update so the next reconcile recovers it (metadata)"}})
)

// The reasons unstructured-runtime writes on the same compositions. Unexported: the cdc must not
// write them itself.
var (
	runtimeReadyPaused = ready(condition.ReasonReconcilePausedReady, metav1.ConditionTrue, WriterRuntime,
		"krateo.io/paused is set (Synced=False/ReconcilePaused is the liveness half)", Clearance{Steady, "until krateo.io/paused is removed; paired with Synced=False/ReconcilePaused"},
		Doc{Since: "2.12.0", Action: "To resume, select Resume.", Actors: []Actor{ActorYou}, Control: ControlResume, Annotation: removeAnnotation(urmeta.AnnotationKeyReconciliationPaused)})
	runtimeCreating = ready(condition.ReasonCreating, metav1.ConditionFalse, WriterRuntime,
		"worker: a Create failed or was incomplete, or writing the resource or its annotations failed (message: the error)", Clearance{Indefinite, "retried with backoff until the write succeeds"},
		Doc{Since: "2.12.0", Action: "Wait: the write is retried. If it lasts, the message names the error."})
	runtimeObserveFailed = ready(condition.ReasonObserveFailed, metav1.ConditionUnknown, WriterRuntime,
		"Observe failed and the handler did not wrap its error with ReadyAssessed", Clearance{NextPass, "the next observation, after the retry backoff"},
		Doc{Since: "2.13.60", Action: "Wait: it clears on the next observation. If it lasts, the message names the error."})
	runtimeCreateOutcomeUnknown = ready(condition.ReasonCreateOutcomeUnknown, metav1.ConditionFalse, WriterRuntime,
		"worker: a create whose outcome cannot be determined is not repeated (krateo.io/external-create-pending set, the existence check failed); reconciliation and deletion both wait on it; message: the cause, that it clears by itself once the check answers, and the remediation (unstructured-runtime#93, #107). Since unstructured-runtime v1.40.0 (#154) it means ONLY this incomplete state, checked again on every resync: a check the handler declared can never answer has its own reason, CreateOutcomeUnanswerable. Bounded since unstructured-runtime v1.37.0 (#140): once the marker is older than the escalation bound it is CreateOutcomeUnresolved instead. A parent composition reads it as converging (it was failed until the 2026-12-05 decision, because the wait is bounded by that escalation to CreateOutcomeUnresolved, which is failed)",
		Clearance{Indefinite, "until an existence check succeeds (retried every resync; a transient cause clears by itself) or a human, having verified the external state, removes krateo.io/external-create-pending; not forever as this reason: once the marker is older than the runtime's escalation bound (15m by default; this controller does not set it) it is reported as CreateOutcomeUnresolved instead"},
		Doc{Since: "2.13.103", Reclassified: &Reclassified{In: "2.13.162", From: Failed}, Action: "Wait: it clears once the existence check answers. If it lasts, an admin checks the external system, then selects Clear create-pending annotation on the resource's page; left alone it escalates to CreateOutcomeUnresolved after the runtime's bound.", Actors: []Actor{ActorAdmin}, Control: ControlClearCreatePending, Annotation: removeAnnotation(urmeta.AnnotationKeyExternalCreatePending)})
	runtimeCreateOutcomeUnanswerable = ready(condition.ReasonCreateOutcomeUnanswerable, metav1.ConditionFalse, WriterRuntime,
		"worker: a create was started (krateo.io/external-create-pending set) and the handler declared, with controller.ExistenceUnanswerable, that its existence check can NEVER answer for this object (the read needs a server-assigned id that was never recorded and the kind declares no lookup); reconciliation waits; message (unchanged from when this state reported CreateOutcomeUnknown): the cause and both ways out (unstructured-runtime#119, #154). It does not escalate to CreateOutcomeUnresolved: it is already the terminal, human-needed state. On deletion the finalizer is released without calling the handler's Delete, so it never reports DeletionWaitsOnCreateOutcome; read as failed",
		Clearance{Indefinite, "does not clear by itself: re-running the check cannot help, so a human must act, either having verified by hand that the external resource is absent removes krateo.io/external-create-pending, or deletes the object (the external resource is then kept, not deleted)"},
		Doc{Since: "2.13.151", Action: "An admin checks the external system by hand, because the runtime cannot. If the resource does not exist, select Clear create-pending annotation on the resource's page, which enqueues a create. If it exists, do not clear it. Deleting the object also works: the finalizer is released without calling Delete, so an external resource, if one was created, is kept.", Actors: []Actor{ActorAdmin}, Control: ControlClearCreatePending, Annotation: removeAnnotation(urmeta.AnnotationKeyExternalCreatePending)})
	runtimeCreateOutcomeUnresolved = ready(condition.ReasonCreateOutcomeUnresolved, metav1.ConditionFalse, WriterRuntime,
		"worker: CreateOutcomeUnknown that outlasted the escalation bound, measured from krateo.io/external-create-pending's own timestamp (unstructured-runtime#140, escalateCreateOutcome); the message states the marker's age, that a \"no match\" is not proof of absence, and both ways out; read as failed",
		Clearance{Indefinite, "until an existence check answers (checks continue on every resync), or a human corrects the object's identifier, or having verified the external state removes krateo.io/external-create-pending"},
		Doc{Since: "2.13.148", Action: "An admin checks the external system. If the resource exists under another form, correct the object's identifier; if it does not exist, select Clear create-pending annotation on the resource's page, which enqueues a create.", Actors: []Actor{ActorAdmin}, Control: ControlClearCreatePending, Annotation: removeAnnotation(urmeta.AnnotationKeyExternalCreatePending)})
	runtimeDeletionWaitsOnCreateOutcome = ready(condition.ReasonDeletionWaitsOnCreateOutcome, metav1.ConditionFalse, WriterRuntime,
		"worker: the object is being deleted (deletionTimestamp set) while krateo.io/external-create-pending is still unanswered, so the finalizer is held; set on the first pass that sees both, with no bound; the runtime never releases the finalizer because of this report (unstructured-runtime#140, escalateCreateOutcome); read as failed",
		Clearance{Indefinite, "until an existence check answers, or a human, having verified the external state, removes krateo.io/external-create-pending, after which deletion proceeds"},
		Doc{Since: "2.13.148", Action: "An admin checks the external system: the resource may exist and would be left behind. If it does not exist, select Clear create-pending annotation on the resource's page, after which the deletion proceeds.", Actors: []Actor{ActorAdmin}, Control: ControlClearCreatePending, Annotation: removeAnnotation(urmeta.AnnotationKeyExternalCreatePending)})
	runtimeDeleting = ready(condition.ReasonDeleting, metav1.ConditionFalse, WriterRuntime,
		"Delete is in progress or failed (message: the error, on failure)", Clearance{Timer, "until deletion completes: finalizer-bearing children get {childTeardownGrace}, then the release is uninstalled with each hook and wait within {helmOperationTimeout}"},
		Doc{Since: "2.12.0", Action: "Wait: it clears when the deletion completes."})
)

// ready is a Reason written on the Ready condition.
func ready(reason string, status metav1.ConditionStatus, writer Writer, meaning string, clears Clearance, doc Doc) Reason {
	return Reason{condType: condition.TypeReady, reason: reason, status: status, writer: writer, meaning: meaning, clears: clears, doc: &doc}
}

// on is a Reason written on condType.
func on(condType, reason string, status metav1.ConditionStatus, writer Writer, meaning string, clears Clearance, doc Doc) Reason {
	return Reason{condType: condType, reason: reason, status: status, writer: writer, meaning: meaning, clears: clears, doc: &doc}
}

// Type is the condition a reason is written on.
func (r Reason) Type() string { return r.condType }

// The condition types the composition-dynamic-controller writes besides Ready and Synced
// (core-provider#528).
const (
	// TypeChartRenderable: whether chart-inspector could render the blueprint against its values.
	TypeChartRenderable = "ChartRenderable"
	// TypeRBACComplete: whether the RBAC derived from the chart was applied.
	TypeRBACComplete = "RBACComplete"
	// TypeApiResolved: whether the CompositionDefinition's apiRef resolved, for status projection.
	TypeApiResolved = "ApiResolved"
	// TypeFieldsDeclared: whether every field the chart's objects set is one their kind declares.
	TypeFieldsDeclared = "FieldsDeclared"
)

// The reason literals of those types. ChartRenderable's are an OPEN set to a consumer (frontend and
// portal treat an unknown one as "not renderable, cause unrecognised"); the cdc writes these.
const (
	ReasonChartRenderable          = "Renderable"
	ReasonUnservedKind             = "UnservedKind"
	ReasonValuesSchemaViolation    = "ValuesSchemaViolation"
	ReasonInspectorRejected        = "InspectorRejected"
	ReasonTemplateRefused          = "TemplateRefused"
	ReasonInspectorUnavailable     = "InspectorUnavailable"
	ReasonRBACApplied              = "Applied"
	ReasonRBACNamespaceTerminating = "NamespaceTerminating"
	ReasonRBACApplyFailed          = "ApplyFailed"
	ReasonRBACNotEvaluated         = "NotEvaluated"
	// GrantPending, GrantRefused and GrantorUnavailable (core-provider#812 stage 2, approved by Diego
	// 2026-12-05). Written ONLY by the cdc's wait-for-grant path (internal/composition/grantwait.go,
	// #812 PR 4), which runs only with COMPOSITION_CONTROLLER_RBAC_GRANT=wait (default off), so a release
	// emits them only where that is set; TestGrantReasonsAreEmittedOnlyFromTheWaitPath pins it. The rows
	// shipped first so installer and frontend hear of the values before any release writes one.
	ReasonRBACGrantPending       = "GrantPending"
	ReasonRBACGrantRefused       = "GrantRefused"
	ReasonRBACGrantorUnavailable = "GrantorUnavailable"
	// ReasonGrantNotSettled is on two types: ChartRenderable (the wait path did not render the chart, and
	// no matching grant says it was rendered) and Ready (an already-Ready composition whose grant is not
	// in place past the #577 grace).
	ReasonGrantNotSettled      = "GrantNotSettled"
	ReasonApiResolved          = "Resolved"
	ReasonApiEmpty             = "ApiEmpty"
	ReasonAuthnUnreachable     = "AuthnUnreachable"
	ReasonAuthnError           = "AuthnError"
	ReasonAuthnRejected        = "AuthnRejected"
	ReasonResolveFailed        = "ResolveFailed"
	ReasonApiPartiallyResolved = "ApiPartiallyResolved"
	ReasonStageOutcomesUnknown = "StageOutcomesUnknown"
	ReasonAllDeclared          = "AllDeclared"
	ReasonUndeclaredFields     = "UndeclaredFields"
	ReasonNotChecked           = "NotChecked"
)

// Synced, written by the cdc (the graceful pause) and by unstructured-runtime.
var (
	SyncedGracefullyPaused = on(condition.TypeSynced, compositioncondition.ReasonReconcileGracefullyPaused, metav1.ConditionFalse, WriterCDC,
		"Observe: krateo.io/gracefully-paused is in effect; nothing is converging this (paired with Ready=True/ReconcileGracefullyPaused)",
		Clearance{Steady, "until krateo.io/gracefully-paused is removed"},
		Doc{Display: DisplayInfo, Since: "2.12.0", Action: "An admin resumes it by removing the graceful pause.", Actors: []Actor{ActorAdmin}, Annotation: removeAnnotation(cdcmeta.AnnotationKeyReconciliationGracefullyPaused)})
	// SyncedNotObserved replaces Synced=False/ReconcileGracefullyPaused in the write of ReadyNotObserved (#842): the
	// pause is gone, so "nothing is converging this" no longer holds, and no pass has said otherwise yet.
	SyncedNotObserved = on(condition.TypeSynced, plumbingconditions.ReasonNotObserved, metav1.ConditionUnknown, WriterCDC,
		"resumeReset: written with Ready=Unknown/NotObserved, in place of Synced=False/ReconcileGracefullyPaused (#842)",
		Clearance{NextPass, "the runtime writes Synced when the pass completes or fails"},
		Doc{Display: DisplayInfo, Since: "2.13.162", Action: "Wait: the composition was resumed and its next pass reports whether it is in sync."})
	SyncedGracefulPausePending = on(condition.TypeSynced, compositioncondition.ReasonGracefulPausePending, metav1.ConditionFalse, WriterCDC,
		"Observe: krateo.io/gracefully-paused is set but not yet in effect; the next applied change still goes through (#381)",
		Clearance{NextPass, "takes effect after the next change to the composition is applied"},
		Doc{Display: DisplayInfo, Since: "2.13.75", Action: "Wait: the pause takes effect after the next change to the composition is applied."})
	runtimeSyncedSuccess = on(condition.TypeSynced, condition.ReasonReconcileSuccess, metav1.ConditionTrue, WriterRuntime,
		"worker: the pass completed", Clearance{Steady, "the healthy end state"},
		Doc{Display: DisplayNone, Since: "2.12.0", Action: "Nothing to do: the reconcile pass completed."})
	// SyncedReconcileError is the runtime's, which a handler may also hand to it for a pass that ends without an error.
	SyncedReconcileError = on(condition.TypeSynced, condition.ReasonReconcileError, metav1.ConditionFalse, WriterRuntime,
		"worker: the pass failed (message: the error)", Clearance{NextPass, "retried with backoff; persists while the cause does"},
		Doc{Display: DisplayWarning, Since: "2.12.0", Action: "Wait: the change is retried automatically. If it keeps failing, fix the error the message names."})
	runtimeSyncedPaused = on(condition.TypeSynced, condition.ReasonReconcilePaused, metav1.ConditionFalse, WriterRuntime,
		"worker: krateo.io/paused is set (paired with Ready=True/ReconcilePaused)", Clearance{Steady, "until krateo.io/paused is removed"},
		Doc{Display: DisplayInfo, Since: "2.12.0", Action: "To resume, select Resume.", Actors: []Actor{ActorYou}, Control: ControlResume, Annotation: removeAnnotation(urmeta.AnnotationKeyReconciliationPaused)})
	runtimeSyncedDeferred = on(condition.TypeSynced, condition.ReasonReconcileDeferred, metav1.ConditionFalse, WriterRuntime,
		"worker: the runtime chose not to call the handler this pass, an endpoint's rate limit or its own concurrency limit; Ready is not touched",
		Clearance{NextPass, "the message names the next attempt when the server gave one"},
		Doc{Display: DisplayInfo, Since: "2.13.65", Action: "Wait: the change is retried automatically. The message says when the next attempt is, if it's known."})
	// unstructured-runtime v1.31.0 (#110, #117). krateo.io/management-policy is an annotation, so
	// nothing validates it at admission: these two are the only detector of a bad value.
	runtimeSyncedPolicyInvalid = on(condition.TypeSynced, managementpolicy.ReasonInvalid, metav1.ConditionFalse, WriterRuntime,
		"worker: krateo.io/management-policy does not parse (an unknown verb, or a stray separator), so the runtime acts on nothing, as observe; it wins over every other pass outcome on Synced (the pass's own events and errors still occur); the message names the annotation and the bad token",
		Clearance{Indefinite, "until a human fixes krateo.io/management-policy"},
		Doc{Display: DisplayWarning, Since: "2.13.118", Action: "An admin fixes its management policy: the message names the value that can't be read.", Actors: []Actor{ActorAdmin}, Annotation: editAnnotation(managementpolicy.AnnotationKey)})
	runtimeSyncedDeletionPolicyInvalid = on(condition.TypeSynced, managementpolicy.ReasonDeletionPolicyInvalid, metav1.ConditionFalse, WriterRuntime,
		"worker: krateo.io/deletion-policy is neither delete nor orphan, so the external resource will be KEPT on delete; reported on every pass while set, not only while deleting; the message names the value",
		Clearance{Indefinite, "until a human fixes krateo.io/deletion-policy"},
		Doc{Display: DisplayWarning, Since: "2.13.118", Action: "An admin sets its deletion policy to delete or orphan.", Actors: []Actor{ActorAdmin}, Annotation: editAnnotation(managementpolicy.DeletionAnnotationKey)})
)

// ChartRenderable, written by the cdc from chart-inspector's answer (chartresolved.go).
var (
	ChartRenderable = on(TypeChartRenderable, ReasonChartRenderable, metav1.ConditionTrue, WriterCDC,
		"chart-inspector rendered the blueprint", Clearance{Steady, "the healthy end state"},
		Doc{Display: DisplayNone, Since: "2.13.47", Action: "Nothing to do: the chart rendered."})
	ChartUnservedKind = on(TypeChartRenderable, ReasonUnservedKind, metav1.ConditionFalse, WriterCDC,
		"chart-inspector answered 422: the blueprint references a kind this cluster does not serve",
		Clearance{Indefinite, "until the kind is served (it resolves itself once its CRD exists)"},
		Doc{Display: DisplayWarning, Since: "2.13.47", Action: "An admin installs the CRD of the kind the chart uses; it clears once the kind is served.", Actors: []Actor{ActorAdmin}})
	ChartValuesSchemaViolation = on(TypeChartRenderable, ReasonValuesSchemaViolation, metav1.ConditionFalse, WriterCDC,
		"chart-inspector answered 400: the values do not satisfy the chart's values.schema.json",
		Clearance{Indefinite, "until the author fixes the values or the schema (#325)"},
		Doc{Display: DisplayWarning, Since: "2.13.64", Action: "Edit the composition's values so they satisfy the chart's values schema, or fix the schema.", Actors: []Actor{ActorYou, ActorMaintainers}, DetailFields: []string{"status.refusedValues.fields", "status.refusedValues.total"}})
	ChartTemplateRefused = on(TypeChartRenderable, ReasonTemplateRefused, metav1.ConditionFalse, WriterCDC,
		"chart-inspector answered 400 TemplateRefused: the chart's own templates refused these values (a fail/required in the chart, or a template error)",
		Clearance{Indefinite, "until the author changes the values or the chart, or a `lookup` the chart makes succeeds (#583, #1005)"},
		Doc{Display: DisplayWarning, Since: "2.13.112", Action: "Edit its values, or ask the blueprint's owner if they look right.", Actors: []Actor{ActorYou}})
	ChartInspectorRejected = on(TypeChartRenderable, ReasonInspectorRejected, metav1.ConditionFalse, WriterCDC,
		"chart-inspector refused the request with another 4xx: the cdc and chart-inspector disagree about the request",
		Clearance{Indefinite, "until the version skew or defect is fixed"},
		Doc{Display: DisplayWarning, Since: "2.13.64", Action: "An admin upgrades core-provider's components to matching versions, or reports the defect.", Actors: []Actor{ActorAdmin}})
	ChartInspectorUnavailable = on(TypeChartRenderable, ReasonInspectorUnavailable, metav1.ConditionFalse, WriterCDC,
		"chart-inspector itself failed (5xx, transport); not the blueprint's fault",
		Clearance{NextPass, "retried on the next reconcile; persists while chart-inspector is down"},
		Doc{Display: DisplayInfo, Since: "2.13.47", Action: "Wait: it is retried. If it lasts, an admin checks that chart-inspector is running."})
)

// FieldsDeclared, written by the cdc after a pass that leaves the chart applied (fieldsdeclared.go). A report:
// Ready does not depend on it.
var (
	FieldsAllDeclared = on(TypeFieldsDeclared, ReasonAllDeclared, metav1.ConditionTrue, WriterCDC,
		"every field the chart's objects set is declared by their kinds in this cluster", Clearance{Steady, "the healthy end state"},
		Doc{Display: DisplayNone, Since: "2.13.189", Action: "Nothing to do: every field the chart sets is declared."})
	FieldsUndeclared = on(TypeFieldsDeclared, ReasonUndeclaredFields, metav1.ConditionFalse, WriterCDC,
		"the chart sets fields that their kinds do not declare in this cluster; the API server drops them, so they have no effect, and a platform version with Helm 4 refuses the chart for them (message: the objects and the fields)",
		Clearance{Indefinite, "until the chart no longer sets the fields, or a newer CRD declares them; looked at again every 10 minutes"},
		Doc{Display: DisplayWarning, Since: "2.13.189", Action: "The composition works, without the fields the message names. The chart's maintainers correct them, or an admin installs a version of the kind's CRD that has them.", Actors: []Actor{ActorMaintainers, ActorAdmin}})
	FieldsNotChecked = on(TypeFieldsDeclared, ReasonNotChecked, metav1.ConditionUnknown, WriterCDC,
		"no undeclared field was found, but some of the chart's objects could not be checked (message: which, and why), for example because their API version is not served, or a list has two entries with the same key",
		Clearance{NextPass, "looked at again every 10 minutes; persists while the cause does"},
		Doc{Display: DisplayInfo, Since: "2.13.189", Action: "An admin checks the objects the message names before the platform moves to Helm 4. The composition itself works.", Actors: []Actor{ActorAdmin}})
)

// RBACComplete, written by the cdc after applying the chart's derived RBAC (rbaccomplete.go).
var (
	RBACApplied = on(TypeRBACComplete, ReasonRBACApplied, metav1.ConditionTrue, WriterCDC,
		"every RBAC object derived from the chart was applied", Clearance{Steady, "the healthy end state"},
		Doc{Display: DisplayNone, Since: "2.13.67", Action: "Nothing to do: every RBAC object derived from the chart was applied."})
	RBACApplyFailed = on(TypeRBACComplete, ReasonRBACApplyFailed, metav1.ConditionFalse, WriterCDC,
		"applying the derived RBAC failed (message: the error)", Clearance{NextPass, "retried on the next reconcile; persists while the cause does"},
		Doc{Display: DisplayWarning, Since: "2.13.67", Action: "Wait: it is retried. If it lasts, an admin fixes the error the message names."})
	RBACNamespaceTerminating = on(TypeRBACComplete, ReasonRBACNamespaceTerminating, metav1.ConditionFalse, WriterCDC,
		"objects for a terminating namespace were skipped (message: which)", Clearance{Indefinite, "until the namespace finishes terminating"},
		Doc{Display: DisplayInfo, Since: "2.13.67", Action: "Wait: it clears when the namespace finishes terminating."})
	RBACNotEvaluated = on(TypeRBACComplete, ReasonRBACNotEvaluated, metav1.ConditionUnknown, WriterCDC,
		"RBAC was not applied this reconcile: the chart could not be rendered (see ChartRenderable)",
		Clearance{Indefinite, "follows ChartRenderable: clears once the chart renders"},
		Doc{Display: DisplayInfo, Since: "2.13.67", Action: "Fix the chart problem first: this check waits for it.", Actors: []Actor{ActorYou, ActorMaintainers}})
	// The three grant reasons (core-provider#812, docs/design/rbac-grant-contract.md). They are read
	// off core-provider's grant marker on the <release>-krateo-rbac ClusterRole. RBACComplete is not
	// read by the health rollup, so none of them changes a parent's Ready: the composition's own Ready
	// carries the consequence, and it reuses existing rows (converging Creating while pending, Unavailable
	// when refused), except an already-Ready composition past the grace, which reads Unknown/GrantNotSettled
	// (below: a running release is not "setting up").
	RBACGrantPending = on(TypeRBACComplete, ReasonRBACGrantPending, metav1.ConditionUnknown, WriterCDC,
		"core-provider has not yet granted the RBAC the chart needs, so no release is installed or upgraded until it does (message: what is awaited, and for how long; the reason is the contract, the message wording is not stable and must not be matched on)",
		Clearance{NextPass, "rechecked every few seconds; clears when core-provider records the grant, or becomes GrantorUnavailable after two minutes without a live granter"},
		Doc{Display: DisplayInfo, Since: "2.13.161", Action: "Usually nothing: it is transient and clears once core-provider has granted the access. If it lasts past 2 minutes, an admin checks that the core-provider pod is running and reads its logs.", Actors: []Actor{ActorAdmin}})
	RBACGrantRefused = on(TypeRBACComplete, ReasonRBACGrantRefused, metav1.ConditionFalse, WriterCDC,
		"core-provider refused to grant the RBAC the chart needs (message: why: a chart or values it will not render, a kind it does not serve, or a rule wider than policy allows; the message names the refused rules and the chart or release, but the reason is the contract: the message wording and layout are not stable and must not be matched on)",
		Clearance{Indefinite, "until the values or the chart change, or an admin approves the rule as an exception"},
		Doc{Display: DisplayWarning, Since: "2.13.161", Action: "The chart asks for permissions outside core-provider's policy. Change the values or the chart; or, if the permission is needed, an admin decides whether to approve it by adding it to cdcRBACPolicy.exceptions in core-provider's values (an approval decision, not a routine fix).", Actors: []Actor{ActorYou, ActorMaintainers, ActorAdmin}})
	RBACGrantorUnavailable = on(TypeRBACComplete, ReasonRBACGrantorUnavailable, metav1.ConditionUnknown, WriterCDC,
		"core-provider's RBAC granter is not running or not answering: its heartbeat is stale, or the grant stayed pending past two minutes (message: how stale; the reason is the contract, the message wording is not stable and must not be matched on); grants already in place keep working",
		Clearance{Indefinite, "until core-provider's granter is running again and records the grant"},
		Doc{Display: DisplayWarning, Since: "2.13.161", Action: "An admin checks core-provider's pod and reads its logs; grants already in place keep working meanwhile.", Actors: []Actor{ActorAdmin}})
	// ChartGrantNotSettled: with COMPOSITION_CONTROLLER_RBAC_GRANT=wait the chart is rendered by core-provider's
	// granter, not by this controller, so a ChartRenderable stored earlier is not re-confirmed while the grant
	// is pending, refused or the granter is away. A False (a finding about the chart) is kept.
	ChartGrantNotSettled = on(TypeChartRenderable, ReasonGrantNotSettled, metav1.ConditionUnknown, WriterCDC,
		"the chart's render is core-provider's granter's to do (COMPOSITION_CONTROLLER_RBAC_GRANT=wait) and no matching grant exists, so this controller cannot say whether the chart renders (message: the grant state, and for a refusal the grantor's message; the reason is the contract, the message wording is not stable and must not be matched on)",
		Clearance{Indefinite, "until a matching grant is in place, when it becomes Renderable; a False already stored is kept"},
		Doc{Display: DisplayInfo, Since: "2.13.161", Action: "The composition's RBAC status says why the grant is not in place. Nothing to fix in the chart unless the message says the grant was refused for the chart's RBAC.", Actors: []Actor{ActorAdmin}})
)

// ApiResolved, written by the cdc when the CompositionDefinition has an apiRef (apiresolved.go).
var (
	ApiResolved = on(TypeApiResolved, ReasonApiResolved, metav1.ConditionTrue, WriterCDC,
		"the apiRef resolved and snowplow confirmed every RESTAction stage succeeded (X-Snowplow-Stage-Outcomes: [])", Clearance{Steady, "the healthy end state"},
		Doc{Display: DisplayNone, Since: "2.13.44", Action: "Nothing to do: the data source resolved and every one of its stages succeeded."})
	ApiPartiallyResolved = on(TypeApiResolved, ReasonApiPartiallyResolved, metav1.ConditionFalse, WriterCDC,
		"some RESTAction stages did not succeed (message: each stage and snowplow's code); the resolved data IS projected, the only False with data, status.unrefreshedFields names fields left holding a value from an earlier pass and status.failedFields names mappings that failed; a field whose mapping produced no output and that has never held a value appears in neither",
		Clearance{Indefinite, "until the stages succeed; Forbidden, NotFound, Aborted and NotRun do not heal on a retry, a transient code clears on the next reconcile"},
		Doc{Display: DisplayWarning, Since: "2.13.106", Action: "Fix the data source steps the message names; until then those details show their last known value.", Actors: []Actor{ActorMaintainers, ActorAdmin}, DetailFields: []string{"status.unrefreshedFields"}})
	ApiStageOutcomesUnknown = on(TypeApiResolved, ReasonStageOutcomesUnknown, metav1.ConditionUnknown, WriterCDC,
		"snowplow answered but did not say whether every stage succeeded (no readable X-Snowplow-Stage-Outcomes; snowplow older than 1.12.57); the data IS projected",
		Clearance{Indefinite, "until snowplow sends the header"},
		Doc{Display: DisplayInfo, Since: "2.13.106", Action: "An admin upgrades snowplow to 1.12.57 or later.", Actors: []Actor{ActorAdmin}})
	ApiEmpty = on(TypeApiResolved, ReasonApiEmpty, metav1.ConditionFalse, WriterCDC,
		"the apiRef resolved without error but returned no data", Clearance{Indefinite, "until the RESTAction returns data"},
		Doc{Display: DisplayWarning, Since: "2.13.44", Action: "Check that the data source returns data for this composition.", Actors: []Actor{ActorMaintainers}})
	ApiAuthnUnreachable = on(TypeApiResolved, ReasonAuthnUnreachable, metav1.ConditionFalse, WriterCDC,
		"authn is unreachable, so no service token; on a remote target usually authn is not installed there",
		Clearance{Indefinite, "until authn is reachable (installed on the target)"},
		Doc{Display: DisplayWarning, Since: "2.13.44", Action: "An admin installs authn on the cluster the controller runs in, or makes it reachable.", Actors: []Actor{ActorAdmin}})
	ApiAuthnError = on(TypeApiResolved, ReasonAuthnError, metav1.ConditionFalse, WriterCDC,
		"authn failed on its own account (5xx)", Clearance{NextPass, "retried on the next reconcile; persists while authn fails"},
		Doc{Display: DisplayInfo, Since: "2.13.44", Action: "Wait: it is retried. If it lasts, an admin checks authn."})
	ApiAuthnRejected = on(TypeApiResolved, ReasonAuthnRejected, metav1.ConditionFalse, WriterCDC,
		"authn refused the service token and its answer carried no machine-readable cause",
		Clearance{Indefinite, "until the refusal's cause (mapping, audience, credentials) is fixed"},
		Doc{Display: DisplayWarning, Since: "2.13.44", Action: "An admin fixes the cause of the refusal: the authn mapping, the audience or the credentials.", Actors: []Actor{ActorAdmin}})
	ApiResolveFailed = on(TypeApiResolved, ReasonResolveFailed, metav1.ConditionFalse, WriterCDC,
		"anything that is not an authn problem: snowplow unreachable, a RESTAction that does not resolve, a malformed apiRef",
		Clearance{Indefinite, "until the cause is fixed; a transient one clears on the next reconcile"},
		Doc{Display: DisplayWarning, Since: "2.13.44", Action: "Fix the cause the message names: snowplow unreachable, a data source that doesn't resolve, or a malformed API reference.", Actors: []Actor{ActorAdmin, ActorMaintainers}})
)

// ApiAuthnRefusedWith is ApiResolved=False carrying authn's OWN refusal reason, passed through as
// authn sent it (its Status causes[0].reason, else its top-level reason): NoMapping,
// AudienceMismatch, MissingBearer and whatever authn adds. This is the one OPEN reason the cdc
// writes: its strings are authn's, not this module's, so it is listed once as a family.
func ApiAuthnRefusedWith(authnReason, message string) metav1.Condition {
	return metav1.Condition{
		Type:               TypeApiResolved,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             authnReason,
		Message:            message,
	}
}

// apiAuthnPassthrough is the table row for ApiAuthnRefusedWith's family.
var apiAuthnPassthrough = on(TypeApiResolved, "(authn's reason)", metav1.ConditionFalse, WriterCDC,
	"authn refused the service token and named why; the reason is authn's own (e.g. NoMapping, AudienceMismatch, MissingBearer): an OPEN set",
	Clearance{Indefinite, "until the refusal's cause is fixed"},
	Doc{Display: DisplayWarning, Since: "2.13.44", Action: "An admin fixes the cause authn names in the reason, for example a missing mapping.", Actors: []Actor{ActorAdmin}})

// ReasonFrom is, for the one row that stands for a family of reasons passed through from another
// component (ApiAuthnRefusedWith), that component, "authn"; empty for every listed reason.
// docs/ready-reasons.json prints that row with a null reason and this as reasonFrom.
func (r Reason) ReasonFrom() string {
	if r == apiAuthnPassthrough {
		return "authn"
	}
	return ""
}

// Table is every reason a composition's Ready can carry, cdc first, in a fixed order.
func Table() []Reason {
	return []Reason{
		Available, AvailablePartialCoverage, ReconcileGracefullyPaused, ReconcileGracefullyPausedPending, ReadyNotObserved,
		Creating, Unavailable, Degraded, HelmOperationInProgress, InstallFailing, PendingHelmOperation, HooksMayNotHaveRun,
		ZeroEvidence, GrantNotSettled, ChildrenForbidden, ChildrenNotObserved, InventoryNotRecorded, CreateWithheldByPolicy, UpdateWithheldByPolicy, RecoveryWithheldByPolicy,
		runtimeReadyPaused, runtimeCreating, runtimeObserveFailed, runtimeCreateOutcomeUnknown, runtimeCreateOutcomeUnanswerable, runtimeCreateOutcomeUnresolved, runtimeDeletionWaitsOnCreateOutcome, runtimeDeleting,
		SyncedGracefullyPaused, SyncedGracefulPausePending, SyncedNotObserved,
		runtimeSyncedSuccess, SyncedReconcileError, runtimeSyncedPaused, runtimeSyncedDeferred,
		runtimeSyncedPolicyInvalid, runtimeSyncedDeletionPolicyInvalid,
		ChartRenderable, ChartUnservedKind, ChartValuesSchemaViolation, ChartTemplateRefused, ChartInspectorRejected, ChartInspectorUnavailable, ChartGrantNotSettled,
		RBACApplied, RBACApplyFailed, RBACNamespaceTerminating, RBACNotEvaluated, RBACGrantPending, RBACGrantRefused, RBACGrantorUnavailable,
		ApiResolved, ApiPartiallyResolved, ApiStageOutcomesUnknown, ApiEmpty, ApiAuthnUnreachable, ApiAuthnError, ApiAuthnRejected, ApiResolveFailed, apiAuthnPassthrough,
		FieldsAllDeclared, FieldsUndeclared, FieldsNotChecked,
	}
}

// RuntimeConstructors are unstructured-runtime's own constructors for the reasons it writes, so a
// test can assert each listed status against what the runtime actually builds.
func RuntimeConstructors() []metav1.Condition {
	return []metav1.Condition{
		condition.ReadyPaused(),
		condition.Creating(),
		condition.ObserveFailed(""),
		condition.Deleting(),
		condition.Unavailable(),
		condition.Available(),
		condition.ZeroEvidence(),
		condition.CreateOutcomeUnknown(""),
		condition.CreateOutcomeUnanswerable(""),
		condition.CreateOutcomeUnresolved(""),
		condition.DeletionWaitsOnCreateOutcome(""),
		// Synced, written by the runtime (#528). ReconcilePaused shares its string with Ready's
		// ReadyPaused, which is why this is a list keyed by type and reason, not a map by reason.
		condition.ReconcileSuccess(),
		condition.ReconcileError(errors.New("e")),
		condition.ReconcilePaused(),
		condition.ReconcileDeferred("k", time.Time{}),
		condition.ManagementPolicyInvalid("m"),
		condition.DeletionPolicyInvalid("m"),
	}
}
