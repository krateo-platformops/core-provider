// Package cdreason is the closed set of reasons a CompositionDefinition's Ready and Synced
// conditions can carry, and the only place in core-provider that constructs a CompositionDefinition's
// Ready condition. It is the CompositionDefinition's counterpart of the cdc's internal/conditionreason
// (core-provider#515), for the same reason: consumers gate on Ready's reason, and until this package
// the set existed only as whatever the code happened to write.
//
// A CompositionDefinition IS read by a parent rollup. installer's umbrella composition renders most
// of a cluster's definitions (on krateo-057, 69 of 76), and the cdc's child rollup reads every
// *.krateo.io child's Ready (composition-dynamic-controller internal/composition/childhealth.go,
// krateoEval). So every reason here declares the parent verdict that rollup gives it, and the cdc's
// TestCompositionDefinitionReasonsRollUpAsDeclared reads the rendered docs/cd-ready-reasons.md and
// fails when krateoEval disagrees with a row. A new reason without a rollup arm falls to krateoEval's
// default, converging, and would hold the umbrella at Creating for as long as it lasts.
//
// Enforced by construction, as in the cdc:
//
//   - Reason has unexported fields, so code outside this package cannot make one.
//   - TestNoReadyConditionBuiltOutsideCdreason refuses any other construction of a Ready condition
//     in the compositiondefinitions controller, which the type alone cannot stop.
//   - TestCDReadyReasonTableIsCurrent renders Table into docs/cd-ready-reasons.md and
//     docs/cd-ready-reasons.json, and fails while either file is stale (core-provider#667: the JSON
//     adds each reason's expected clearance, since-version, the action a person takes and the status
//     fields carrying its detail).
//   - TestReleasedReasonsAreStillListed fails when a reason a release carried
//     (testdata/released-reasons.txt) is no longer in Table and Deprecated does not name it: a
//     consumer keys on the reason string, so a rename or a removal is breaking.
//
// The set also lists the reasons provider-runtime's managed reconciler writes on the same objects.
// core-provider cannot construct those through this package (their values are unexported); they are
// listed because a consumer reading a definition sees them all the same.
package cdreason

import (
	"errors"
	"sort"
	"strings"

	"github.com/krateo-platformops/core-provider/internal/tools/chart"
	"github.com/krateo-platformops/core-provider/internal/tools/restactionrbac"
	"github.com/krateo-platformops/plumbing/conditions"
	"github.com/krateo-platformops/plumbing/managementpolicy"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	prmeta "github.com/krateo-platformops/provider-runtime/pkg/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The reason literals core-provider owns. The runtime's are its own constants.
const (
	// RemoteChartUnreachable: a remote definition's chart is cluster-local to the management
	// cluster, so the spoke cannot fetch it.
	ReasonRemoteChartUnreachable = "RemoteChartUnreachable"
	// SchemaDefaultContradiction: the chart's values.schema.json has a `default` that crdgen would
	// carry into the CRD and that does not satisfy the subschema it is written in, so no CRD can be
	// generated (plumbing#205, *crdgen.DefaultContradictionError). A config error in the chart.
	ReasonSchemaDefaultContradiction = "SchemaDefaultContradiction"
	// ValuesSchemaMissing: the chart has no root values.schema.json, so no typed CRD can be generated
	// (#566). core-provider requires one; a wrapper chart can add it.
	ReasonValuesSchemaMissing = "ValuesSchemaMissing"
	// DerivedNameTooLong: a name core-provider derives from the chart's name and Chart.yaml version
	// (the CRD version, the controller Deployment and its selector label, the controller Service)
	// would be refused by the API server or silently truncated (#588). A config error in the chart.
	ReasonDerivedNameTooLong = "DerivedNameTooLong"
	// SecretReferenceRefused: a Secret the definition or its KubernetesTarget names may not be used for
	// this (pkg/pullsecret/reference.go). Only with secretReferences.namespace or secretReferences.server on.
	ReasonSecretReferenceRefused = "SecretReferenceRefused"
	// ChartDigestMismatch: the definition names its chart by digest (spec.chart.digest) and the
	// registry answered with a manifest whose digest is not that one, so the content is not what the
	// approval bound. A refusal of the fetch; nothing is generated or applied.
	ReasonChartDigestMismatch = "ChartDigestMismatch"
	// ChartVersionMismatch: the chart fetched by spec.chart.digest says, in its Chart.yaml, a version
	// other than spec.chart.version. The digest is right, the declared version is not that build's.
	ReasonChartVersionMismatch = "ChartVersionMismatch"
	// ChartDigestNotEnforceable: the definition pins its chart by digest (spec.chart.digest) and the
	// controller that renders its compositions has not announced that it fetches a pinned chart by
	// digest, so the pin would be ignored and the chart read by version. The controller's rollout is
	// complete and past its grace, and the controller is STOPPED (held at 0 replicas) until an image
	// that announces the capability is rolled, or the pin is removed.
	ReasonChartDigestNotEnforceable = "ChartDigestNotEnforceable"
	// ChartUnreadable: the chart cannot be read and a retry will not cure it: an HTTP 401, 403 or 404,
	// an invalid chart, or an error nobody classified. Before the Unavailable split these read
	// Ready=False/Unavailable, which now means transient.
	ReasonChartUnreadable = "ChartUnreadable"
	// ScaledToZeroUndeclared: the controller has 0 replicas and the definition did not opt into
	// scale-to-zero, so nothing reconciles its Kind.
	ReasonScaledToZeroUndeclared = "ScaledToZeroUndeclared"
	// ControllerRolloutFailed: the controller Deployment gave up its rollout
	// (Progressing=False/ProgressDeadlineExceeded).
	ReasonControllerRolloutFailed = "ControllerRolloutFailed"
	// ControllerNotRunning: the controller stayed unavailable after a completed rollout for 3
	// consecutive passes over at least 2 minutes (status.controllerAvailability). The Ready reason
	// string; the ControllerActive constant with the identifier ControllerUnavailable is another row.
	ReasonControllerNotRunning = "ControllerNotRunning"
	// ServedVersionRefused: adding the new API version is refused, because the older versions that
	// must stay served would make the CRD too large for the cluster's store.
	ReasonServedVersionRefused = "ServedVersionRefused"
	// CompositionCRDTooLarge: the generated composition CRD write would exceed the budget below the
	// store's request limit even with every held version released: the new version alone is too large, or the
	// transitional write (the current version beside the new one) is. Nothing is written (#880).
	ReasonCompositionCRDTooLarge = "CompositionCRDTooLarge"
	// TeardownAwaitingDecision: a remote definition is being deleted and its target cannot be reached
	// or identified, so the teardown cannot tell what is safe to delete there (#779).
	ReasonTeardownAwaitingDecision = "TeardownAwaitingDecision"

	// AbandonRemoteSeedAnnotation on a remote CompositionDefinition being deleted releases its
	// finalizer without reaching the target; the value is the operator's reason, required and
	// non-empty (#779). Nothing is deleted on the target.
	AbandonRemoteSeedAnnotation = "core.krateo.io/abandon-remote-seed"
)

// AbandonRemoteSeedReason is the reason on core.krateo.io/abandon-remote-seed, trimmed. present says
// the annotation is there at all: a present annotation with an empty reason does not count (#779).
// Two controllers hold a finalizer on a remote definition and both read the annotation here (#1077).
func AbandonRemoteSeedReason(annotations map[string]string) (reason string, present bool) {
	v, present := annotations[AbandonRemoteSeedAnnotation]
	return strings.TrimSpace(v), present
}

// Writer is who writes a reason on a CompositionDefinition.
type Writer string

const (
	WriterCoreProvider Writer = "core-provider"
	WriterRuntime      Writer = "provider-runtime"
)

// Verdict is how a parent composition's rollup reads a CompositionDefinition child carrying a Ready
// reason. The strings are the cdc's, as docs/ready-reasons.md prints them.
type Verdict string

const (
	Healthy     Verdict = "healthy"
	Converging  Verdict = "converging"
	Failed      Verdict = "failed"
	Unevaluated Verdict = "unevaluated (rolls up as healthy)"
	// NotRead is the verdict column of a condition the rollup does not read (Synced).
	NotRead Verdict = "—"
)

// Reason is one reason a CompositionDefinition's condition can carry, with the status it is always
// written with.
type Reason struct {
	condType rtv1.ConditionType
	reason   rtv1.ConditionReason
	status   metav1.ConditionStatus
	writer   Writer
	verdict  Verdict
	meaning  string
	clears   Clearance
	doc      *Doc // a pointer, so Reason stays comparable (a switch on it compiles)
}

// ClearKind is how long a reason is expected to last, in the words the cdc's docs/ready-reasons.md
// uses: steady (an end state), next pass (re-read after the next reconcile) or indefinite (lasts until
// something outside the controller changes). core-provider names no timer, so it has no "timer" kind.
type ClearKind string

const (
	Steady     ClearKind = "steady"
	NextPass   ClearKind = "next pass"
	Indefinite ClearKind = "indefinite"
)

// Clearance is a reason's expected lifetime (core-provider#667). Published in
// docs/cd-ready-reasons.json only: the markdown table has no column for it.
type Clearance struct {
	Kind ClearKind
	Note string
}

// Unreleased is the Since of a reason no release carries yet; write it as `Since: Unreleased`. The
// release that ships it replaces it with its own tag and appends the reason to
// testdata/released-reasons.txt, both done by RELEASE_TAG=X.Y.Z UPDATE_READY_REASONS=1 go test -tags releasegate
// ./internal/cdreason/ -run '^TestReasonTablesAreReleaseReady$' (docs/release.md); release-tag.yaml
// runs the same test without UPDATE and refuses a tag that still has one.
const Unreleased = "unreleased"

// Display is how a page that lists a definition's conditions shows a condition other than Ready (#996): the
// rule is that error means something does not work for people now, warning that somebody should do
// something, info that it is good to know, and none otherwise. Ready's own answer is its verdict, so a
// Ready row has no Display. The value belongs to the reason, not to the condition's type.
type Display string

const (
	DisplayNone    Display = "none"
	DisplayInfo    Display = "info"
	DisplayWarning Display = "warning"
	DisplayError   Display = "error"
)

// Displays is every value a Display may take.
var Displays = []Display{DisplayNone, DisplayInfo, DisplayWarning, DisplayError}

// Doc is what docs/cd-ready-reasons.json publishes about a reason beyond its condition (#667).
type Doc struct {
	// Display is how a page shows this reason (#996): required on every row whose condition is not Ready,
	// refused on a Ready row (its verdict is the answer).
	Display Display
	// Since is the first core-provider release tag whose released source contains the reason: the
	// module's own non-test source plus the provider-runtime and plumbing versions its go.mod pins (a
	// runtime-written reason's literal lives in the runtime), and, on a type other than Ready and
	// Synced, the type's literal too. Backfilled once from `git tag -l '2.*'`; for a literal another
	// type also used first, it is a lower bound. Unreleased until a release ships it.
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
	// DetailFields are JSON paths of the CompositionDefinition status fields written with the reason,
	// beyond the condition's own message. Each must be a field of CompositionDefinitionStatus.
	DetailFields []string
	// Reclassified is set on a row whose class (its parent verdict) changed after a release carried it.
	// TestReleasedClassesAreUnchanged fails a released row whose class differs from
	// testdata/released-classes.txt unless this names the change, so a reclassification is visible
	// and deliberate: consumers vendor the class and a silent change breaks their gates.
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

// Reclassified records that a released row's class changed: In is the release that ships the new
// class (or Unreleased), From the class the last release recorded.
type Reclassified struct {
	In   string
	From Verdict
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

// Clears is how long the reason is expected to last.
func (r Reason) Clears() Clearance { return r.clears }

// Since is the first release carrying the reason, or Unreleased.
func (r Reason) Since() string { return r.docOf().Since }

// Reclassified is how the row's class changed after a release carried it, or nil.
func (r Reason) Reclassified() *Reclassified {
	if c := r.docOf().Reclassified; c != nil {
		cp := *c
		return &cp
	}
	return nil
}

// Action is what a person does on seeing it.
func (r Reason) Action() string { return r.docOf().Action }

// Display is how a page shows the reason (#996); empty on a Ready row.
func (r Reason) Display() Display { return r.docOf().Display }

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

// Removed is a reason a release carried and this registry no longer lists (#667).
type Removed struct {
	Condition rtv1.ConditionType
	Reason    rtv1.ConditionReason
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

// String is the reason as written on the condition.
func (r Reason) String() string { return string(r.reason) }

// Type is the condition the reason is written on.
func (r Reason) Type() rtv1.ConditionType { return r.condType }

// Status is the status the reason is always written with.
func (r Reason) Status() metav1.ConditionStatus { return r.status }

// Writer is who writes it.
func (r Reason) Writer() Writer { return r.writer }

// ParentVerdict is how a parent composition's rollup reads a definition carrying it.
func (r Reason) ParentVerdict() Verdict { return r.verdict }

// Meaning is one line on when it is written.
func (r Reason) Meaning() string { return r.meaning }

// Condition is the condition carrying r, with no message.
func (r Reason) Condition() rtv1.Condition {
	return rtv1.Condition{
		Type:               r.condType,
		Status:             r.status,
		LastTransitionTime: metav1.Now(),
		Reason:             r.reason,
	}
}

// WithMessage is r's condition with message.
func (r Reason) WithMessage(message string) rtv1.Condition {
	c := r.Condition()
	c.Message = message
	return c
}

// Is reports whether c carries r: the same type, reason and status.
func (r Reason) Is(c rtv1.Condition) bool {
	return c.Type == r.condType && c.Reason == r.reason && c.Status == r.status
}

// The Ready reasons core-provider writes.
var (
	Available = ready(rtv1.ReasonAvailable, metav1.ConditionTrue, WriterCoreProvider, Healthy,
		"Observe: the CRD serves the version and is Established, and the controller Deployment has rolled out and is available for its current generation (Diego, 2026-11-16); on a follower, the shared controller, and the message names the definition that owns it",
		Clearance{Steady, "the healthy end state"},
		Doc{Since: "2.0.0", Action: "Nothing to do: the blueprint's CRD is served and its controller is running.", DetailFields: []string{"status.owner"}})
	ScaledToZero = ready(conditions.ReasonScaledToZero, metav1.ConditionTrue, WriterCoreProvider, Healthy,
		"Observe: the controller is at 0 replicas and the definition opted into scale-to-zero (#393); it wakes on the first instance",
		Clearance{Steady, "idle until the first instance, which wakes the controller"},
		Doc{Since: "2.13.84", Action: "Nothing to do: the controller is scaled to zero because no instance exists; it scales up when one is created.", DetailFields: []string{"status.scaleToZero.replicas", "status.scaleToZero.lastSeen"}})
	Creating = ready(rtv1.ReasonCreating, metav1.ConditionFalse, WriterCoreProvider, Converging,
		"Observe: a first pass (seeded before any work), the CRD does not exist yet or is not yet Established, the controller Deployment is absent or rolling out, an update pending with no earlier verdict to keep (#395), or the definition has just become the controller's owner (#387); for a pool member whose pool runs, its controller is starting there, its ownership Lease not yet held by the pool for less than G (42.5s at the default timings, cdc.ownershipLease), or is taking over from the Lease's current holder (#653). Update: the pass that switches status to a new version, until Observe looks at its controller",
		Clearance{Indefinite, "until the CRD is Established and the controller Deployment has rolled out; no deadline of its own"},
		Doc{Since: "2.0.0", Action: "Wait: it clears when the CRD is established and the controller has rolled out.", ClearsBy: ClearsByController})
	Unavailable = ready(rtv1.ReasonUnavailable, metav1.ConditionFalse, WriterCoreProvider, Failed,
		"Observe: a transient cause: a retryable chart-fetch failure (a timeout, connection reset or refused, DNS temporary failure, registry or plain-https chart repo 5xx or 429) that has lasted past its grace of 3 in a row or 2 minutes since the first (while Ready keeps its value, #773); a pool member's controller not running in its pool (its ownership Lease not held by the pool for G or more, #653); or the controller Deployment having just lost availability after a completed rollout, for the first passes of the run in status.controllerAvailability, ending with the first not-ready pod's cause, e.g. \"; pod <name>: restarting (last exit: Error)\" (#559). "+
			"The permanent causes it used to carry have their own reasons: ChartUnreadable, ScaledToZeroUndeclared, ControllerRolloutFailed, ControllerNotRunning and ServedVersionRefused. "+
			"Its class is still failed in this release; it is reclassified converging in a later one (the Unavailable split, step 3). "+
			"From core-provider 2.13.162 a CompositionDefinition's Unavailable is written only for those transient causes; before 2.13.162 it also meant the permanent ones. "+
			"Readers tell the two meanings apart by the object's own status.writtenBy.version, not by the cluster's core-provider version: an object keeps an OLDER writtenBy, and so its older, possibly permanent, Unavailable, when it is never written by this release. "+
			"That happens for a blueprint whose management policy withholds updates (its controller never gets the new image), for a remote target that cannot pull the new image, and for a paused blueprint (a paused definition is not reconciled, so its Ready and its writtenBy stay as they were). "+
			"A reader that used only the cluster version would read such a real FAILURE as transient, which is the unsafe direction. "+
			"The rule applies to group `composition.krateo.io` (any kind) and `core.krateo.io/CompositionDefinition`; objects of every other group (provider-runtime, oasgen-provider, identity-lifecycle and other writers) never carry writtenBy, so it does not apply to them, and their Unavailable becomes converging at step 3, with no field to key on",
		Clearance{Indefinite, "until the transient cause passes; a chart fetch that keeps failing past its grace, a pool member's Lease the pool does not hold, or a controller that stays unavailable (which becomes ControllerNotRunning)"},
		Doc{Since: "2.0.0", Action: "Fix what the message names: the chart's registry, the pool or the controller's pods. A transient cause often passes on its own.", Actors: []Actor{ActorAdmin, ActorMaintainers}, ClearsBy: ClearsByController})
	ChartUnreadable = ready(ReasonChartUnreadable, metav1.ConditionFalse, WriterCoreProvider, Failed,
		"Observe: the chart cannot be read: 401, 403, 404, an invalid chart, or an unclassified error; the message names the cause. A retryable fetch failure is Unavailable until it passes its grace (#773)",
		Clearance{Indefinite, "until the chart can be read: the registry credentials or the chart's URL are fixed"},
		Doc{Since: "2.13.162", Action: "Give the chart's registry credentials or fix its URL.", Actors: []Actor{ActorAdmin, ActorMaintainers}, ClearsBy: ClearsByUndetermined, Undetermined: &Undetermined{Routes: []ClearsBy{ClearsByOutside, ClearsBySpec}, Why: "the cause is one of 401, 403, 404, an invalid chart or an unclassified error, and the writer records it only in the message: registry credentials or registry content (outside), or the chart reference the definition carries (spec)"}})
	ScaledToZeroUndeclared = ready(ReasonScaledToZeroUndeclared, metav1.ConditionFalse, WriterCoreProvider, Failed,
		"Observe: the controller has 0 replicas and the definition did not opt into scale-to-zero, so nothing reconciles its Kind (ControllerActive=False/Unavailable on the same pass)",
		Clearance{Indefinite, "until the controller has replicas or the definition opts into scale-to-zero"},
		Doc{Since: "2.13.162", Action: "Scale the controller up, or opt the blueprint into idle scaling.", Actors: []Actor{ActorAdmin}, ClearsBy: ClearsByUndetermined, Undetermined: &Undetermined{Routes: []ClearsBy{ClearsByOutside, ClearsBySpec}, Why: "a person scales the controller Deployment up (outside the definition), or the definition opts into scale-to-zero with spec.controller.scaleToZero (spec); the writer recommends both"}})
	ControllerRolloutFailed = ready(ReasonControllerRolloutFailed, metav1.ConditionFalse, WriterCoreProvider, Failed,
		"Observe: the controller Deployment gave up its rollout (Progressing=False/ProgressDeadlineExceeded); the message names the Deployment's reason",
		Clearance{Indefinite, "until the rollout the message names is fixed"},
		Doc{Since: "2.13.162", Action: "Fix what the rollout message names.", Actors: []Actor{ActorAdmin}, ClearsBy: ClearsByOutside})
	ReadyControllerNotRunning = ready(ReasonControllerNotRunning, metav1.ConditionFalse, WriterCoreProvider, Failed,
		"Observe: the controller has stayed unavailable for 3 consecutive passes over at least 2 minutes after a completed rollout (status.controllerAvailability: count and firstAt, kept on status so a restart does not restart the count); the message ends with the first not-ready pod's cause. Before that the definition reads Unavailable",
		Clearance{Indefinite, "until the controller Deployment is available again"},
		Doc{Since: "2.13.162", Action: "Fix what keeps the controller from running; its pods' events name it.", Actors: []Actor{ActorAdmin}, DetailFields: []string{"status.controllerAvailability.count", "status.controllerAvailability.firstAt"}, ClearsBy: ClearsByOutside})
	ServedVersionRefused = ready(ReasonServedVersionRefused, metav1.ConditionFalse, WriterCoreProvider, Failed,
		"Observe: adding the new API version is refused because older versions that must stay served would make the definition too large for the cluster's store. A version is held while something still uses it (a parent composition's release, existing instances, another definition); the message names each held version and what holds it (#494). The definition's own instances that were last written through an older version don't refuse the add when the upgrade policy lets them move: they are moved to the version served now first, and Ready reads Creating while no other real verdict stands",
		Clearance{Indefinite, "until the held versions are released, which nothing clears on its own"},
		Doc{Since: "2.13.162", Action: "Release the held versions (for example re-render the parent composition), then retry.", Actors: []Actor{ActorAdmin, ActorMaintainers}, DetailFields: []string{"status.servedVersionsHeld"}, ClearsBy: ClearsByOutside})
	CompositionCRDTooLarge = ready(ReasonCompositionCRDTooLarge, metav1.ConditionFalse, WriterCoreProvider, Failed,
		"Observe: the write that creates or extends the composition CRD would exceed the budget below the cluster store's request limit, even with every held version released, so it is refused before anything is written and no release can make the add proceed: the CRD for a first create, or the new version alone, is over the budget, or the transitional write (the current version beside the new one) is. The current version is never dropped early. The message gives the projected bytes, the budget and which versions the write would carry; it also covers a write the API server refused as too large (#880)",
		Clearance{Indefinite, "until the chart's values.schema.json is smaller, or the definition is deleted"},
		Doc{Since: "2.13.178", Action: "Shrink the chart's values.schema.json (the generated CRD carries it in full) so the CRD write stays under the 1,400,000-byte budget below the store's 1.5 MiB request limit, publish that chart version and point the blueprint at it, or delete the blueprint.", Actors: []Actor{ActorMaintainers, ActorAdmin}, ClearsBy: ClearsByUndetermined, Undetermined: &Undetermined{Routes: []ClearsBy{ClearsByOutside, ClearsBySpec}, Why: "an unpinned definition reads the chart by version, so republishing a smaller chart under the same version clears it (outside); one that pins spec.chart.digest or moves to a new chart version needs the spec to name it (spec); the writer cannot tell from the reason alone which applies"}})
	RemoteChartUnreachable = ready(ReasonRemoteChartUnreachable, metav1.ConditionFalse, WriterCoreProvider, Failed,
		"remote seed: the chart's URL is cluster-local to the management cluster, so the remote target cannot fetch it",
		Clearance{Indefinite, "until the chart's URL is one the remote target can fetch"},
		Doc{Since: "2.6.0", Action: "An admin points the blueprint at a chart URL the remote cluster can reach.", Actors: []Actor{ActorAdmin}, ClearsBy: ClearsBySpec})
	SchemaDefaultContradiction = ready(ReasonSchemaDefaultContradiction, metav1.ConditionFalse, WriterCoreProvider, Failed,
		"Observe: a `default` in the chart's values.schema.json that crdgen carries into the CRD fails its own subschema, so no CRD is generated; the message names each JSON pointer (plumbing#205). Nothing is applied, and a definition that worked before keeps serving its last CRD",
		Clearance{Indefinite, "until the chart's values.schema.json is fixed"},
		Doc{Since: "2.13.108", Action: "Fix each default the message names in the chart's values.schema.json, then publish that chart version. If the blueprint pins the chart to one build, point it at the new build.", Actors: []Actor{ActorMaintainers}, ClearsBy: ClearsByUndetermined, Undetermined: &Undetermined{Routes: []ClearsBy{ClearsByOutside, ClearsBySpec}, Why: "an unpinned definition reads the chart by version, so republishing the fixed chart under the same version clears it (outside); one that pins spec.chart.digest keeps reading the pinned build, so only a new digest in the spec clears it (spec); the writer cannot tell from the reason alone which applies"}, Rerouted: &Rerouted{In: "2.13.164", From: "outside"}})
	ValuesSchemaMissing = ready(ReasonValuesSchemaMissing, metav1.ConditionFalse, WriterCoreProvider, Failed,
		"Observe: the chart has no values.schema.json at its root, so no typed CRD can be generated and nothing is applied; the message names the chart (#566)",
		Clearance{Indefinite, "until the chart ships a root values.schema.json, or the definition opts into an inferred schema"},
		Doc{Since: "2.13.108", Action: "Add a values.schema.json at the chart's root, or let the blueprint infer one from the chart's default values.", Actors: []Actor{ActorMaintainers, ActorAdmin}, Annotation: setAnnotation(chart.ValuesSchemaAnnotation, chart.ValuesSchemaInfer), ClearsBy: ClearsByUndetermined, Undetermined: &Undetermined{Routes: []ClearsBy{ClearsByMetadata, ClearsByOutside, ClearsBySpec}, Why: "the writer recommends two steps: add a values.schema.json at the chart's root (outside the definition, which clears a definition that reads the chart by version), or annotate the definition to infer a schema from values.yaml (metadata); a definition that pins spec.chart.digest keeps reading the pinned build, so a chart published again clears it only with a new digest in the spec (spec)"}, Rerouted: &Rerouted{In: "2.13.164", From: "undetermined:metadata+outside"}})
	DerivedNameTooLong = ready(ReasonDerivedNameTooLong, metav1.ConditionFalse, WriterCoreProvider, Failed,
		"Observe: a name derived from the chart's name and Chart.yaml version does not fit Kubernetes' limits: the CRD version is not a DNS-1035 label, the controller Deployment's name (also its selector label) is over 63 characters, or, with cdc.metrics.enabled, the controller Service's is; the message names each name, its length and the problem. Nothing is applied, and a definition that worked before keeps what it has (#588)",
		Clearance{Indefinite, "until the chart's name and Chart.yaml version yield names that fit"},
		Doc{Since: "2.13.114", Action: "Shorten the chart's name or its version, then publish it again.", Actors: []Actor{ActorMaintainers}, ClearsBy: ClearsByUndetermined, Undetermined: &Undetermined{Routes: []ClearsBy{ClearsByOutside, ClearsBySpec}, Why: "the names derive from the chart's name and its Chart.yaml version: a shorter chart name is a change to the published chart (outside, and for a definition that pins spec.chart.digest also a new digest in the spec), a shorter version also changes the version the definition points at (spec)"}})
	SecretReferenceRefused = ready(ReasonSecretReferenceRefused, metav1.ConditionFalse, WriterCoreProvider, Failed,
		"Observe, only with secretReferences.namespace or secretReferences.server on: a Secret that the definition or its KubernetesTarget names may not be used for this. With secretReferences.namespace on, spec.chart.credentials.passwordRef, spec.chart.credentials.pullSecretRef and the KubernetesTarget's spec.kubeconfigRef need a Secret in the own namespace. With secretReferences.server on, passwordRef needs a Secret whose annotation core.krateo.io/chart-registry is the host of the chart's url, a url that starts with oci:// or https://, and insecureSkipVerifyTLS false. The Secret is then not used, nothing is generated or applied, and a definition that worked before keeps what it has. With a spec.authnUrl of the KubernetesTarget that secretReferences.server refuses the definition is deployed as usual, only without that URL. The message names the setting, the reference and the conditions that do not hold, never a value. Never written while the definition is being deleted",
		Clearance{Indefinite, "until the reference the message names meets every condition, or the setting is turned off"},
		Doc{Since: "2.13.201", Action: "Correct the Secret reference that the message names, as it says.", Actors: []Actor{ActorAdmin}, ClearsBy: ClearsByUndetermined, Undetermined: &Undetermined{Routes: []ClearsBy{ClearsByOutside, ClearsBySpec}, Why: "the Secret gets its annotation, or the KubernetesTarget is corrected (outside the definition), or the definition names another Secret or another chart url (spec); the writer cannot tell which the owner prefers"}})
	ChartDigestMismatch = ready(ReasonChartDigestMismatch, metav1.ConditionFalse, WriterCoreProvider, Failed,
		"Observe: the definition names its chart by digest (spec.chart.digest) and what the registry returned for it is not what that digest names: the manifest does not hash to the digest, or the chart layer the manifest names does not hash to its descriptor, so the content is not what was asked for; nothing is generated or applied, and a definition that worked before keeps what it has. The message names the digest that was asked for and what did not match it",
		Clearance{Indefinite, "until the registry serves the manifest the digest names, or the digest is corrected"},
		Doc{Since: "2.13.161", Action: "The registry did not return the chart the digest names, so nothing was installed. Check the registry and the digest the blueprint carries.", Actors: []Actor{ActorAdmin, ActorMaintainers}, ClearsBy: ClearsByUndetermined, Undetermined: &Undetermined{Routes: []ClearsBy{ClearsByOutside, ClearsBySpec}, Why: "what the registry returned (the manifest, or the chart layer it names) does not hash to what spec.chart.digest names: either the registry's content is wrong (outside) or the digest the definition carries is (spec); the writer cannot tell which side is wrong"}})
	ChartVersionMismatch = ready(ReasonChartVersionMismatch, metav1.ConditionFalse, WriterCoreProvider, Failed,
		"Observe: the chart fetched by spec.chart.digest has a Chart.yaml version other than spec.chart.version, so the declared version names a different build than the digest; nothing is generated or applied, and a definition that worked before keeps what it has. The message names both versions",
		Clearance{Indefinite, "until spec.chart.version and spec.chart.digest name the same build"},
		Doc{Since: "2.13.161", Action: "The blueprint's version is not the version of the chart its digest points to. Make the two name the same build.", Actors: []Actor{ActorMaintainers}, ClearsBy: ClearsBySpec})
	ChartDigestNotEnforceable = ready(ReasonChartDigestNotEnforceable, metav1.ConditionFalse, WriterCoreProvider, Failed,
		"Observe: the definition pins its chart by digest (spec.chart.digest), the controller Deployment has rolled out on its current template and stayed past a short grace, and the controller has not announced, on its ownership Lease, that this image fetches a pinned chart by digest: the Lease carries no announcement (an image that predates the pin, or one that is not core-provider's), or it names an image other than the Deployment's current one, or it lacks the chart-digest capability. Such a controller would render the chart by version and ignore the pin, so it is STOPPED: Update holds that version's controller at 0 replicas (a hold recorded on the Deployment for that image) and keeps it there until the Deployment's template carries an image that announces the capability, or the pin is removed; the definition reads this reason while it is held at 0 replicas. Not written, and nothing is stopped, while the Deployment is rolling out or for the grace after it completes (that reads Creating), nor on a controller scaled to zero by scale-to-zero, which keeps its state. A pinned definition runs a dedicated controller, never a pool's (its Ready message says so when it names a pool). A FOLLOWER (a definition sharing an older owner's controller) that pins a digest different from the owner's, or pins one while the owner pins none, reads this reason too, without stopping the shared controller: the message names the owner and what the shared controller enforces; a follower whose digest equals the owner's reports the owner's verdict. The message names the version, the cause (absent, another image, lacks the capability), the controller build and image seen, and that the controller is stopped",
		Clearance{Indefinite, "until the controller runs an image that announces chart-digest, spec.chart.digest is removed, or (a follower) its digest equals the owner's"},
		Doc{Since: "2.13.164", Action: "The composition controller is stopped, so no composition of this blueprint is changed, until it runs an image that supports pinning a chart to one build: roll such an image (a held back image, or a target that cannot pull the new one, is the usual cause), or remove the pin from the blueprint. A blueprint that shares its controller with an older one must pin the same build as that one, or none.", Actors: []Actor{ActorAdmin, ActorMaintainers}, ClearsBy: ClearsByUndetermined, Undetermined: &Undetermined{Routes: []ClearsBy{ClearsByOutside, ClearsBySpec}, Why: "the controller image is rolled to one that announces chart-digest (outside the definition: the cdc image, a held-back tag, a target's pull access), or the definition drops spec.chart.digest, or a follower's digest is aligned with its owner's (spec); the writer recommends the first and cannot tell which the owner prefers. The owner being deleted so that the follower becomes the owner is outside"}})
	Deleting = ready(rtv1.ReasonDeleting, metav1.ConditionFalse, WriterCoreProvider, Converging,
		"Delete: the definition is being deleted",
		Clearance{Indefinite, "until the deletion completes"},
		Doc{Since: "2.0.0", Action: "Wait: it clears when the deletion completes.", ClearsBy: ClearsByController})
	TeardownAwaitingDecision = ready(ReasonTeardownAwaitingDecision, metav1.ConditionFalse, WriterCoreProvider, Failed,
		"Observe, only on a definition being deleted (metadata.deletionTimestamp set): its remote target cannot be reached, identified, or its credentials read (the KubernetesTarget or its kubeconfig Secret is gone or unreadable, or the read of the target's kube-system Namespace failed), so the teardown cannot tell what on the target is safe to delete and deletes nothing; the finalizer is held and the message names the cause. Terminal until a human acts: it clears by itself only if the target becomes reachable, and otherwise only when the definition is annotated core.krateo.io/abandon-remote-seed with a non-empty reason, which releases the finalizer and deletes nothing on the target (an empty value does not count; if the target is reachable the annotation has no effect and the ownership-checked teardown runs) (#779)",
		Clearance{Indefinite, "until the target is reachable again, or an admin annotates the definition core.krateo.io/abandon-remote-seed with a reason"},
		Doc{Since: "2.13.158", Action: "Bring the target back. If it is gone for good, an admin can release the blueprint by recording a reason for leaving the target as it is: nothing on it is deleted. The message says how.", Actors: []Actor{ActorAdmin}, ClearsBy: ClearsByUndetermined, Undetermined: &Undetermined{Routes: []ClearsBy{ClearsByMetadata, ClearsByOutside}, Why: "the writer recommends two steps: bring the remote target back so the ownership-checked teardown can run (outside), or annotate the definition core.krateo.io/abandon-remote-seed with a reason to release the finalizer (metadata)"}})
)

// The condition types a CompositionDefinition carries besides Ready and Synced (#568 child 5). The
// rollup reads none of them (verdict NotRead), but consumers gate on them (installer reads
// SchemaFullyEnforced), so their reasons are a closed, documented set like Ready's: every row below
// is the only way core-provider builds that condition (TestNoRegisteredConditionBuiltOutsideCdreason).
const (
	// TypeControllerActive: replicas are declared for the definition's controller (scale-to-zero
	// reports on it). Defined in plumbing/conditions, shared with the cdc.
	TypeControllerActive rtv1.ConditionType = conditions.TypeControllerActive
	// TypeSchemaFullyEnforced: the generated CRD enforces everything the chart's values.schema.json
	// states (#362).
	TypeSchemaFullyEnforced rtv1.ConditionType = "SchemaFullyEnforced"
	// TypeSpecSchemaCurrent: the served CRD version carries the spec schema the generator produces
	// today (#534).
	TypeSpecSchemaCurrent rtv1.ConditionType = "SpecSchemaCurrent"
	// TypeApiRefRBACComplete: the apiRef's RESTAction read-set was resolved into RBAC. Present only
	// while the definition declares an apiRef.
	TypeApiRefRBACComplete rtv1.ConditionType = "ApiRefRBACComplete"
	// TypeAuthnDelegation: a declared spec.apiRef.delegation reaches the controller's authn mapping
	// (#405). Present only while delegation is declared.
	TypeAuthnDelegation rtv1.ConditionType = "AuthnDelegation"
	// TypeAuthnMappingApplied: the authn mappings the definition needs are in place, the controller's
	// where the controller runs (#251) and core-provider's own on the management cluster (#642), as read
	// on the pass that wrote the condition. Present only while the definition has an apiRef.
	TypeAuthnMappingApplied rtv1.ConditionType = "AuthnMappingApplied"
	// TypeValuesSchemaAuthored: whether the CRD's spec schema is the chart's own values.schema.json or
	// was inferred from its values.yaml files (#568 D6; inference is opt-in, krateo.io/values-schema:
	// infer). Ready is unaffected: an inferred definition reads Available.
	TypeValuesSchemaAuthored rtv1.ConditionType = "ValuesSchemaAuthored"
	// TypeSchemaDefaultsMatchValues: whether the chart's values.schema.json declares defaults that
	// disagree with its values.yaml (#686). The generated CRD defaults from values.yaml, what helm
	// uses, so this says where the schema's own defaults are NOT what a composition gets. Ready is
	// unaffected.
	TypeSchemaDefaultsMatchValues rtv1.ConditionType = "SchemaDefaultsMatchValues"
	// TypeMigratedValuesValid: whether every instance on the served version still satisfies that
	// version's schema after a version migration moved instances onto it (#614). The apiserver
	// ratchets validation on update, so a migration can carry a value the new version refuses; this
	// reports it. Absent until a migration has moved at least one instance. Ready is unaffected: the
	// migration is not blocked or undone.
	TypeMigratedValuesValid rtv1.ConditionType = "MigratedValuesValid"
	// TypeNumberOrStringPolicyChecked: whether the ValidatingAdmissionPolicy that makes the chart's
	// number|string fields accept only a number or a string (#776) exists, is current, and passed the
	// apiserver's type check. Present only while the definition's schema has such a field (or had).
	// With failurePolicy Fail a policy that does not type-check can refuse every write of the kind,
	// which is why this is reported. Ready is unaffected.
	TypeNumberOrStringPolicyChecked rtv1.ConditionType = "NumberOrStringPolicyChecked"
	// TypeChartImagesRecorded: whether status.chartImages, the images the chart renders at its default
	// values (the input to a host-side billing map from a running pod's imageID to the approved chart,
	// Diego 2026-12-05), is recorded. Present once the chart has been rendered. Ready is unaffected: an
	// unrecorded image list never stops a definition from serving.
	TypeChartImagesRecorded rtv1.ConditionType = "ChartImagesRecorded"
	// TypeControllerProfileResolved: whether the ControllerProfile that spec.controller.profile names
	// was read, valid and applied to this definition's controller (#901). Absent ONLY while the
	// definition references no profile: a reference to one that does not exist is False/NotFound, never
	// absent. Recomputed on every pass. Ready is unaffected: the running controller keeps working, with
	// the settings it was last rendered with.
	TypeControllerProfileResolved rtv1.ConditionType = "ControllerProfileResolved"
	// TypeKindFromOneChart: whether the Kind this definition generates comes from one chart, or another
	// CompositionDefinition (an older one, by creation time) generates the same Kind from a chart that is
	// not provably the same (#984). The Kind comes from the chart's Chart.yaml name alone, so two charts
	// from different sources with one name share one Kind and one CRD. Present on every definition that
	// has read its chart. Compared only with OLDER definitions of the Kind, so the oldest always reads
	// True. Ready is unaffected and nothing is refused: this only says what is there.
	TypeKindFromOneChart rtv1.ConditionType = "KindFromOneChart"
)

// The reasons of those types, each with the one status it is written with.
var (
	ControllerRunning = on(TypeControllerActive, conditions.ReasonRunning, metav1.ConditionTrue, WriterCoreProvider,
		"the controller Deployment has replicas declared; the message says whether scale-to-zero applies and when; for a pool member, its pool runs, and its controller holds its ownership Lease, is starting or is taking over (#653)",
		Clearance{Steady, "the healthy end state"},
		Doc{Display: DisplayNone, Since: "2.13.84", Action: "Nothing to do: the controller is running; for a pool member, its pool runs and the member holds, or is taking, its ownership Lease."})
	ControllerScaledToZero = on(TypeControllerActive, conditions.ReasonScaledToZero, metav1.ConditionFalse, WriterCoreProvider,
		"0 replicas, and the definition opted into scale-to-zero: idle, wakes on the first instance (#393)",
		Clearance{Steady, "idle until the first instance, which wakes the controller"},
		Doc{Display: DisplayNone, Since: "2.13.84", Action: "Nothing to do: the controller is scaled to zero because no instance exists; it scales up when one is created.", DetailFields: []string{"status.scaleToZero.replicas", "status.scaleToZero.lastSeen"}})
	ControllerUnavailable = on(TypeControllerActive, rtv1.ReasonUnavailable, metav1.ConditionFalse, WriterCoreProvider,
		"0 replicas, and the definition did NOT opt into scale-to-zero, or, for a pool member, its ownership Lease has not been held by the pool for G or more (#653): nothing reconciles the Kind",
		Clearance{Indefinite, "until the controller has replicas, the definition opts into scale-to-zero, or the pool holds the member's Lease"},
		Doc{Display: DisplayError, Since: "2.13.84", Action: "Give the controller replicas, or let the blueprint scale to zero; for a shared pool, an admin checks the pool.", Actors: []Actor{ActorAdmin}})
	ControllerChartDigestNotEnforceable = on(TypeControllerActive, ReasonChartDigestNotEnforceable, metav1.ConditionFalse, WriterCoreProvider,
		"core-provider holds the controller at 0 replicas (the hold recorded on the Deployment) because its image has not announced that it fetches a pinned chart by digest, so it would ignore spec.chart.digest (#846); also when the definition opted into scale-to-zero, which never wakes a held controller. The one cause is Ready's ChartDigestNotEnforceable, with the same reason word so the two conditions join. The release itself (the hold ended, replicas not yet declared again) reads Unavailable, for the pass that writes the replicas",
		Clearance{Indefinite, "until the controller runs an image that announces chart-digest, or spec.chart.digest is removed"},
		Doc{Display: DisplayError, Since: "2.13.164", Action: "The cause is the same as the blueprint's readiness reason: roll an image that supports pinning a chart to one build, or remove the pin from the blueprint.", Actors: []Actor{ActorAdmin, ActorMaintainers}, ClearsBy: ClearsByUndetermined, Undetermined: &Undetermined{Routes: []ClearsBy{ClearsByOutside, ClearsBySpec}, Why: "the same as Ready's ChartDigestNotEnforceable: the controller image is rolled to one that announces chart-digest (outside), or the definition drops spec.chart.digest (spec)"}})
	ControllerNotObserved = on(TypeControllerActive, rtv1.ReasonNotObserved, metav1.ConditionUnknown, WriterCoreProvider,
		"the controller Deployment was not found or could not be read, or, for a pool member, core-provider has not listed the ownership Leases yet (#653)",
		Clearance{NextPass, "the next Observe that can read the controller Deployment (or list the pool's Leases)"},
		Doc{Display: DisplayInfo, Since: "2.13.84", Action: "Wait: it is retried. If it lasts, an admin checks that the controller Deployment exists."})

	SchemaFullyEnforced = on(TypeSchemaFullyEnforced, "FullyEnforced", metav1.ConditionTrue, WriterCoreProvider,
		"the generated CRD enforces every constraint in the chart's values schema",
		Clearance{Steady, "the healthy end state"},
		Doc{Display: DisplayNone, Since: "2.13.68", Action: "Nothing to do: the generated CRD enforces every constraint in the chart's values schema."})
	SchemaConstraintsNotEnforced = on(TypeSchemaFullyEnforced, "ConstraintsNotEnforced", metav1.ConditionFalse, WriterCoreProvider,
		"crdgen could not express some constraints, so the cluster accepts values the schema rejects; the message names them (recomputed on every Observe)",
		Clearance{Indefinite, "until the chart's schema or crdgen changes; recomputed on every Observe"},
		Doc{Display: DisplayInfo, Since: "2.13.68", Action: "Review the constraints the message names: the cluster does not enforce them, so values that break them are accepted.", Actors: []Actor{ActorMaintainers}})
	SchemaEnforcedOwnedElsewhere = on(TypeSchemaFullyEnforced, "OwnedByAnotherDefinition", metav1.ConditionUnknown, WriterCoreProvider,
		"a follower: another definition generates the CRD; the message names it",
		Clearance{Steady, "while another definition generates the CRD"},
		Doc{Display: DisplayNone, Since: "2.13.68", Action: "See the blueprint the message names: its schema is the one in use.", Actors: []Actor{ActorYou}, DetailFields: []string{"status.owner"}})
	SchemaInferred = on(TypeSchemaFullyEnforced, "SchemaInferred", metav1.ConditionUnknown, WriterCoreProvider,
		"the spec schema was inferred (ValuesSchemaAuthored=False): it has no authored constraints, so True, which means authored constraints all enforced, cannot be claimed (#568 D6)",
		Clearance{Steady, "while the spec schema is inferred (ValuesSchemaAuthored=False)"},
		Doc{Display: DisplayNone, Since: "2.13.117", Action: "To have constraints enforced, ship a values.schema.json at the chart's root.", Actors: []Actor{ActorMaintainers}})

	SpecSchemaCurrent = on(TypeSpecSchemaCurrent, "Current", metav1.ConditionTrue, WriterCoreProvider,
		"the served and generated spec schemas are identical",
		Clearance{Steady, "the healthy end state"},
		Doc{Display: DisplayNone, Since: "2.13.104", Action: "Nothing to do: the served spec schema is the one generated from the chart."})
	SpecSchemaLooserPending = on(TypeSpecSchemaCurrent, "LooserSchemaPending", metav1.ConditionFalse, WriterCoreProvider,
		"transient: the generated schema is provably looser, or differs from the served one only in its defaults, or in its defaults and provable loosenings (#686), and the next Update writes it",
		Clearance{NextPass, "the next Update writes the generated schema"},
		Doc{Display: DisplayInfo, Since: "2.13.104", Action: "Wait: the next update writes the new schema."})
	SpecSchemaNotLooser = on(TypeSpecSchemaCurrent, "GeneratedSchemaNotLooser", metav1.ConditionFalse, WriterCoreProvider,
		"until the chart version changes: the generated schema differs in a way not provably looser, so the served one is kept rather than risk refusing stored values",
		Clearance{Indefinite, "until the chart version changes"},
		Doc{Display: DisplayWarning, Since: "2.13.104", Action: "Publish the schema change under a new chart version: the served schema is kept until the version changes.", Actors: []Actor{ActorMaintainers}})
	SpecSchemaOwnedElsewhere = on(TypeSpecSchemaCurrent, "OwnedByAnotherDefinition", metav1.ConditionUnknown, WriterCoreProvider,
		"a follower: another definition generates the CRD",
		Clearance{Steady, "while another definition generates the CRD"},
		Doc{Display: DisplayNone, Since: "2.13.104", Action: "See the blueprint the message names: its schema is the one in use.", Actors: []Actor{ActorYou}, DetailFields: []string{"status.owner"}})

	ApiRefReadSetResolved = on(TypeApiRefRBACComplete, "ReadSetResolved", metav1.ConditionTrue, WriterCoreProvider,
		"the apiRef's RESTAction read-set was resolved and its RBAC rendered",
		Clearance{Steady, "the healthy end state"},
		Doc{Display: DisplayNone, Since: "2.13.72", Action: "Nothing to do: the data source's read-set was resolved and its RBAC rendered."})

	// ApiRefClusterWide: the read-set is resolved and granted, with the rows whose namespace no composition
	// can resolve kept cluster-wide and named in status.apiRefRBAC.clusterWide (#691). It stays True: the
	// grant is complete, and wider than namespaced only for those rows.
	ApiRefClusterWide = on(TypeApiRefRBACComplete, "ClusterWideRows", metav1.ConditionTrue, WriterCoreProvider,
		"the apiRef's read-set was resolved and its RBAC rendered, but some namespaced reads take their namespace from a prior stage's output, which no composition can resolve before the RESTAction runs: they stay in the definition's ClusterRole, named in status.apiRefRBAC.clusterWide; every other read is a Role in the namespace the compositions' reads land in",
		Clearance{Steady, "while the RESTAction has such reads"},
		Doc{Display: DisplayInfo, Since: "2.13.138", Action: "To scope these reads to a namespace, derive the stage's namespace from the composition (its name, namespace or id) rather than from an earlier stage's output.", Actors: []Actor{ActorMaintainers}, DetailFields: []string{"status.apiRefRBAC.clusterWide"}})
	ApiRefRolesNotDetermined = on(TypeApiRefRBACComplete, "RolesNotDetermined", metav1.ConditionUnknown, WriterCoreProvider,
		"snowplow could not be asked, or failed, while resolving a composition's reads, so which namespaces need a Role is not known, or the Roles and RoleBindings that exist could not be read; the Roles that exist are left exactly as they are (not knowing is not the same as needing none) and the pass is retried",
		Clearance{NextPass, "retried until snowplow answers"},
		Doc{Display: DisplayInfo, Since: "2.13.138", Action: "Wait: it is retried. If it lasts, an admin checks that snowplow is running."})
	// ApiRefRolesPending: the read-set is resolved, but the Roles and RoleBindings that grant it do not
	// all exist yet with the current plan's digest (#885 b). The condition reports what EXISTS, read from
	// the cluster, not what this process applied.
	ApiRefRolesPending = on(TypeApiRefRBACComplete, "RolesPending", metav1.ConditionUnknown, WriterCoreProvider,
		"the apiRef's read-set was resolved, but the Roles and RoleBindings that grant it are not yet all present with the current plan's digest (core.krateo.io/apiref-rbac-digest) in every namespace the plan needs; the message gives how many namespaces lack them and names the first. Read from the cluster on every pass; the Roles reconciler is asked to write them",
		Clearance{NextPass, "written by the apiRef Roles reconciler; re-checked every pass"},
		Doc{Display: DisplayInfo, Since: "2.13.169", Action: "Wait: the Roles are being written. If it lasts, an admin checks core-provider's log for errors writing them."})

	AuthnDelegationRendered = on(TypeAuthnDelegation, "Rendered", metav1.ConditionTrue, WriterCoreProvider,
		"the authn mapping CRD serves spec.delegation and it is rendered onto the mapping",
		Clearance{Steady, "the healthy end state"},
		Doc{Display: DisplayNone, Since: "2.13.79", Action: "Nothing to do: the authn mapping serves delegation and it is rendered onto the mapping."})
	AuthnDelegationUnsupported = on(TypeAuthnDelegation, "DelegationUnsupported", metav1.ConditionFalse, WriterCoreProvider,
		"the installed authn mapping CRD does not serve spec.delegation (authn-crds < 0.37.0), so it is not rendered rather than pruned",
		Clearance{Indefinite, "until authn-crds 0.37.0 or later is installed"},
		Doc{Display: DisplayInfo, Since: "2.13.79", Action: "An admin upgrades authn's CRDs to 0.37.0 or later.", Actors: []Actor{ActorAdmin}})

	AuthnMappingApplied = on(TypeAuthnMappingApplied, "Applied", metav1.ConditionTrue, WriterCoreProvider,
		"read live on this pass, both authorize: the controller's mapping, where the controller runs, and core-provider's own, on the management cluster (#642)",
		Clearance{Steady, "the healthy end state"},
		Doc{Display: DisplayNone, Since: "2.13.97", Action: "Nothing to do: the controller's authn mapping and core-provider's own are both applied."})
	AuthnNotInstalled = on(TypeAuthnMappingApplied, "AuthnNotInstalled", metav1.ConditionFalse, WriterCoreProvider,
		"the cluster the controller runs in, or the management cluster (for core-provider's own mapping, #642), serves no serviceaccounts.serviceaccount.authn.krateo.io, so the mapping that belongs there is not written; the message names the cluster and what waits on it, and every pass looks again",
		Clearance{Indefinite, "until authn is installed on that cluster; every pass looks again"},
		Doc{Display: DisplayInfo, Since: "2.13.97", Action: "An admin installs authn on the cluster the message names.", Actors: []Actor{ActorAdmin}})
	AuthnMappingMissing = on(TypeAuthnMappingApplied, "MappingMissing", metav1.ConditionFalse, WriterCoreProvider,
		"read live on this pass: the cluster serves the mapping kind, and the controller's mapping or core-provider's own is absent or does not authorize its ServiceAccount; the message names which. Written again by the next pass that may write; it stays only while a policy withholds update (#642)",
		Clearance{NextPass, "written again by the next pass that may write; stays only while a policy withholds update"},
		Doc{Display: DisplayInfo, Since: "2.13.129", Action: "Wait: the next pass writes the mapping. If it stays, an admin allows updates in the blueprint's management policy.", Annotation: editAnnotation(managementpolicy.AnnotationKey)})
	AuthnMappingNotObserved = on(TypeAuthnMappingApplied, "NotObserved", metav1.ConditionUnknown, WriterCoreProvider,
		"a mapping could not be read on this pass, so it is not known to be there or to be missing; the message names which and the error, which is on Synced too, and the pass is retried (#642)",
		Clearance{NextPass, "the pass is retried"},
		Doc{Display: DisplayInfo, Since: "2.13.97", Action: "Wait: it is retried. If it lasts, the message names the error."})

	ValuesSchemaAuthored = on(TypeValuesSchemaAuthored, "Authored", metav1.ConditionTrue, WriterCoreProvider,
		"the chart ships values.schema.json at its root, and the CRD is generated from it",
		Clearance{Steady, "the healthy end state"},
		Doc{Display: DisplayNone, Since: "2.13.117", Action: "Nothing to do: the chart ships a values.schema.json and the CRD is generated from it."})
	ValuesSchemaInferred = on(TypeValuesSchemaAuthored, "InferredFromValues", metav1.ConditionFalse, WriterCoreProvider,
		"the chart ships no values.schema.json and the definition opted in (krateo.io/values-schema: infer): the schema is inferred from values.yaml, typed-open, with no authored constraints; the message gives the rules version and the untyped paths",
		Clearance{Steady, "while the chart ships no values.schema.json and the definition opts into inference"},
		Doc{Display: DisplayInfo, Since: "2.13.117", Action: "To have an authored schema, ship a values.schema.json at the chart's root.", Actors: []Actor{ActorMaintainers}})
	ValuesSchemaOwnedElsewhere = on(TypeValuesSchemaAuthored, "OwnedByAnotherDefinition", metav1.ConditionUnknown, WriterCoreProvider,
		"a follower: another definition generates the CRD; the message names it",
		Clearance{Steady, "while another definition generates the CRD"},
		Doc{Display: DisplayNone, Since: "2.13.117", Action: "See the blueprint the message names: its schema is the one in use.", Actors: []Actor{ActorYou}, DetailFields: []string{"status.owner"}})

	SchemaDefaultsAligned = on(TypeSchemaDefaultsMatchValues, "Aligned", metav1.ConditionTrue, WriterCoreProvider,
		"every default in the chart's values.schema.json equals the value at the same path in values.yaml, or the schema declares none",
		Clearance{Steady, "the healthy end state"},
		Doc{Display: DisplayNone, Since: "2.13.137", Action: "Nothing to do: every default in the chart's values.schema.json equals its value in values.yaml."})
	SchemaDefaultsDiffer = on(TypeSchemaDefaultsMatchValues, "SchemaDefaultsDiffer", metav1.ConditionFalse, WriterCoreProvider,
		"the schema declares a default that values.yaml does not agree with: a different value, or no key at that path; the generated CRD defaults from values.yaml, what helm uses, so a composition and a helm install of the chart agree; the message names each path (capped), and any values.yaml value the schema refuses as a default (recomputed on every Observe)",
		Clearance{Indefinite, "until the chart's values.schema.json and values.yaml agree; recomputed on every Observe"},
		Doc{Display: DisplayInfo, Since: "2.13.137", Action: "Align values.schema.json's defaults with values.yaml; new compositions use values.yaml's.", Actors: []Actor{ActorMaintainers}})
	SchemaDefaultsOwnedElsewhere = on(TypeSchemaDefaultsMatchValues, "OwnedByAnotherDefinition", metav1.ConditionUnknown, WriterCoreProvider,
		"a follower: another definition generates the CRD; the message names it",
		Clearance{Steady, "while another definition generates the CRD"},
		Doc{Display: DisplayNone, Since: "2.13.137", Action: "See the blueprint the message names: its schema is the one in use.", Actors: []Actor{ActorYou}, DetailFields: []string{"status.owner"}})

	NumberOrStringPolicyChecked = on(TypeNumberOrStringPolicyChecked, "Checked", metav1.ConditionTrue, WriterCoreProvider,
		"the admission policy for the schema's number|string fields exists, is current, and the apiserver's type check reported nothing; or the schema has none now",
		Clearance{Steady, "the healthy end state"},
		Doc{Display: DisplayNone, Since: "2.13.157", Action: "Nothing to do: the admission policy for the schema's number|string fields is current, or the schema has none."})
	NumberOrStringPolicyTypeCheckFailed = on(TypeNumberOrStringPolicyChecked, "TypeCheckFailed", metav1.ConditionFalse, WriterCoreProvider,
		"the apiserver's type checker reported a problem in the number|string admission policy (the message gives the policy and the warnings, recomputed on every Observe). On apiserver 1.36 admission still evaluates correctly on the unstructured object; a future apiserver that enforces type checking at admission could refuse writes of the kind",
		Clearance{Indefinite, "until the policy type-checks; recomputed on every Observe"},
		Doc{Display: DisplayInfo, Since: "2.13.157", Action: "No action needed for admission: writes are still checked correctly on apiserver 1.36. Upgrade core-provider to the release containing the type-check fix (core-provider #796) to clear this condition; if a future apiserver enforces type checking at admission, upgrade before moving to it.", Actors: []Actor{ActorAdmin, ActorMaintainers}})
	NumberOrStringPolicyNotChecked = on(TypeNumberOrStringPolicyChecked, "NotChecked", metav1.ConditionUnknown, WriterCoreProvider,
		"the schema has number|string fields and the policy is missing or stale, or the apiserver has not type-checked it yet; it is written on the next Update",
		Clearance{NextPass, "the next pass writes the policy; the apiserver type-checks it shortly after"},
		Doc{Display: DisplayInfo, Since: "2.13.157", Action: "Wait: it clears on the next pass. If it lasts, the sync error says why."})

	ChartImagesRecordedOK = on(TypeChartImagesRecorded, "Recorded", metav1.ConditionTrue, WriterCoreProvider,
		"status.chartImages lists every distinct image the chart renders at its default values (plus the render values its Chart.yaml names in krateo.io/render-values, when it names one) and with the API versions the cluster serves (status.chartImages.capabilities says which, and which groups failed discovery, so an object gated on one of them may be missing), and the digest of the chart manifest it was read from when the chart comes from an OCI registry; recorded when the chart (url, version or digest) or the cluster's served APIs change, not on every pass; the message says what the images were rendered with",
		Clearance{Steady, "the healthy end state, until the chart changes"},
		Doc{Display: DisplayNone, Since: "2.13.161", Action: "Nothing to do: the images the chart renders are recorded; they are refreshed when the chart or the cluster's served APIs change.", DetailFields: []string{"status.chartImages"}})
	ChartImagesTooMany = on(TypeChartImagesRecorded, "TooManyImages", metav1.ConditionFalse, WriterCoreProvider,
		"the chart renders, at its default values (plus the render values its Chart.yaml names in krateo.io/render-values, when it names one) and with the cluster's API versions, more distinct images than the fixed cap (256, a constant) allows; NOTHING is recorded: status.chartImages is absent (a list from an earlier chart version is cleared), never a truncated list, and the message names the count and the cap",
		Clearance{Indefinite, "until the chart renders no more than 256 distinct images"},
		Doc{Display: DisplayWarning, Since: "2.13.161", Action: "The chart renders more distinct images than core-provider records, so none are recorded. Reduce the chart's images, or split the chart.", Actors: []Actor{ActorMaintainers}})
	ChartImagesNotRendered = on(TypeChartImagesRecorded, "NotRendered", metav1.ConditionUnknown, WriterCoreProvider,
		"the chart does not render at its default values, nor with the render values its Chart.yaml names in krateo.io/render-values when it names one (a value it requires, a values.schema.json the values violate, a missing dependency, a render values file that is missing or not a YAML map) or an image reference in it cannot be recorded; NOTHING is recorded: status.chartImages is absent (a list from an earlier chart version is cleared), and the message says why",
		Clearance{Indefinite, "until the chart renders at its default values, or at them with the render values it names"},
		Doc{Display: DisplayInfo, Since: "2.13.161", Action: "Make the chart render at its default values, or, for an input with no sensible default, name render values in the chart's Chart.yaml (the chart author ships them with the chart, core-provider#906); until then its images are not recorded.", Actors: []Actor{ActorMaintainers}})

	ControllerProfileResolved = on(TypeControllerProfileResolved, "Resolved", metav1.ConditionTrue, WriterCoreProvider,
		"the ControllerProfile spec.controller.profile names exists and is valid, and its settings are rendered into this definition's controller (a field set on the definition itself beats the profile's); the message names the profile",
		Clearance{Steady, "until the profile or the definition changes"},
		Doc{Display: DisplayNone, Since: "2.13.171", Action: "Nothing to do: the profile the blueprint names is valid and rendered into its controller."})
	ControllerProfileNotFound = on(TypeControllerProfileResolved, "NotFound", metav1.ConditionFalse, WriterCoreProvider,
		"no ControllerProfile has the name spec.controller.profile gives (never created, or deleted): the controller is NOT re-rendered, it keeps the settings it was last rendered with, or the chart's values when none were applied yet. Never absent: the condition is absent only when no profile is referenced",
		Clearance{Indefinite, "until the profile or the definition changes: creating the profile clears it with no edit of the definition"},
		Doc{Display: DisplayWarning, Since: "2.13.171", Action: "An admin creates the controller profile the blueprint names, or corrects the name; the controller keeps its last settings meanwhile.", Actors: []Actor{ActorAdmin}})
	ControllerProfileInvalid = on(TypeControllerProfileResolved, "Invalid", metav1.ConditionFalse, WriterCoreProvider,
		"the ControllerProfile exists but fails core-provider's render-time validation (a duration that is not a positive Go duration, a maxHistory below 2, a goMemLimit that sets both or neither of from and size or a size that is not Go syntax such as a Kubernetes quantity); the message names the field. The controller is NOT re-rendered: it keeps its last settings",
		Clearance{Indefinite, "until the profile or the definition changes"},
		Doc{Display: DisplayWarning, Since: "2.13.171", Action: "An admin fixes the controller profile as the message says; the controller keeps its last settings meanwhile.", Actors: []Actor{ActorAdmin}})
	ControllerProfileNotApplicableInPool = on(TypeControllerProfileResolved, "NotApplicableInPool", metav1.ConditionFalse, WriterCoreProvider,
		"the definition's controller runs in a pool (spec.controller.pool) and the profile sets fields that are process-wide there (helm.timeout, helm.maxHistory, runtime.goMemLimit): they are NOT applied, and the message names them. reconcile.resyncInterval, a per-member field, is applied",
		Clearance{Indefinite, "until the profile or the definition changes"},
		Doc{Display: DisplayWarning, Since: "2.13.171", Action: "An admin removes the fields the message names from the profile, or takes the blueprint out of its pool; a pool is sized in the chart, not by a profile.", Actors: []Actor{ActorAdmin}})

	KindNoEarlierDefinition = on(TypeKindFromOneChart, "NoEarlierDefinition", metav1.ConditionTrue, WriterCoreProvider,
		"no older CompositionDefinition produces the Kind this definition's chart generates, so nothing else's chart came first: the oldest definition of a Kind always reads this, however many follow it",
		Clearance{Steady, "the healthy end state"},
		Doc{Display: DisplayNone, Since: "2.13.185", Action: "Nothing to do: no older blueprint produces this Kind."})
	KindSameChart = on(TypeKindFromOneChart, "SameChart", metav1.ConditionTrue, WriterCoreProvider,
		"an older definition produces the same Kind from the same chart: at the same chart version the chart files are identical (the message says so), at another version both read the same source; a mirror, a re-packaged archive or a definition being moved is this. The message names the older definition",
		Clearance{Steady, "while the two definitions read the same chart"},
		Doc{Display: DisplayNone, Since: "2.13.185", Action: "Nothing to do: the older blueprint the message names produces this Kind from the same chart.", DetailFields: []string{"status.owner", "status.chart.contentDigest", "status.chart.sourceDigest"}})
	KindDifferentChart = on(TypeKindFromOneChart, "DifferentChart", metav1.ConditionFalse, WriterCoreProvider,
		"an older definition produces the same Kind at the same chart version, from chart files that differ: the two share one CRD version, so the API server checks the compositions of both against one schema, which may not be this chart's (a served version keeps its schema). The message names the older definition, the version and both sources when the two definitions share a namespace (otherwise only this definition's). Ready is not changed and nothing is refused",
		Clearance{Indefinite, "until the two definitions read the same chart files, one of them is deleted, or one of them reads a chart with another name"},
		Doc{Display: DisplayWarning, Since: "2.13.185", Action: "Two different charts share one Kind: give one of them another chart name, or point both blueprints at the same chart. The message names the other blueprint.", Actors: []Actor{ActorAdmin, ActorMaintainers}, DetailFields: []string{"status.owner", "status.chart.contentDigest", "status.chart.sourceDigest"}})
	KindSourcesDiffer = on(TypeKindFromOneChart, "SourcesDiffer", metav1.ConditionUnknown, WriterCoreProvider,
		"an older definition produces the same Kind at another chart version, from a different source: the two versions are served from one CRD, each from its own chart, so their contents cannot be compared and only the sources are; they may be different charts that share a name, or one chart served from a mirror. The message names the older definition, its version and both sources when the two definitions share a namespace (otherwise only this definition's)",
		Clearance{Indefinite, "while the two sources differ; recomputed on every Observe"},
		Doc{Display: DisplayInfo, Since: "2.13.185", Action: "Check that the two sources are the same chart (a mirror) and not two different charts that share a name.", Actors: []Actor{ActorAdmin, ActorMaintainers}})
	KindChartsNotComparable = on(TypeKindFromOneChart, "ChartsNotComparable", metav1.ConditionUnknown, WriterCoreProvider,
		"an older definition produces the same Kind but the charts cannot be compared: one of the two has not recorded the digests of the chart it read (not read yet by this core-provider version, or its files could not be hashed), or the older one has changed its chart since it recorded it. Never read as the same chart or as a different one. The message says which",
		Clearance{NextPass, "when the definition that has not recorded its chart reads it again"},
		Doc{Display: DisplayNone, Since: "2.13.185", Action: "Wait: it is retried when the other blueprint has read its chart. If it lasts, the message names which blueprint has no recorded chart."})

	MigratedValuesAllValid = on(TypeMigratedValuesValid, "AllValid", metav1.ConditionTrue, WriterCoreProvider,
		"every instance on the served version satisfies its schema and CEL rules, judged as an update that keeps its values without ratcheting, after the last migration; nothing reopens this until the next migration",
		Clearance{Steady, "until the next migration"},
		Doc{Display: DisplayNone, Since: "2.13.125", Action: "Nothing to do: every instance satisfies the schema after the last migration; it is checked again after the next migration."})
	MigratedValuesRefused = on(TypeMigratedValuesValid, "ValuesRefusedByNewVersion", metav1.ConditionFalse, WriterCoreProvider,
		"some instances hold values the served version refuses (validation ratcheting let the migration through); the message names them and the fields, and a write that changes those fields will be refused until they satisfy the new schema; rechecked on every Observe until all pass",
		Clearance{Indefinite, "until the named instances satisfy the served version's schema; rechecked on every Observe"},
		Doc{Display: DisplayWarning, Since: "2.13.125", Action: "Edit the named compositions' values so they satisfy the new version's schema.", Actors: []Actor{ActorYou}, DetailFields: []string{"status.migratedValues.version", "status.migratedValues.refusedCount", "status.migratedValues.refused"}})
	MigratedValuesUnchecked = on(TypeMigratedValuesValid, "ValidationIncomplete", metav1.ConditionUnknown, WriterCoreProvider,
		"no instance was refused, but some could not be judged (the served version's schema or CEL rules could not be evaluated for them: the CRD is unreadable or not structural, a rule does not compile, or the cost budget ran out); the message names them; rechecked on every Observe",
		Clearance{NextPass, "rechecked on every Observe"},
		Doc{Display: DisplayInfo, Since: "2.13.125", Action: "Wait: it is rechecked on every pass. If it lasts, the message names the compositions that could not be checked.", DetailFields: []string{"status.migratedValues.uncheckedCount", "status.migratedValues.unchecked"}})
)

// apiRefRBACFailures are ApiRefRBACComplete=False, one per restactionrbac.Cause: each sends an
// operator somewhere different, which is why they are told apart.
var apiRefRBACFailures = map[restactionrbac.Cause]Reason{
	restactionrbac.CauseRESTActionNotFound: on(TypeApiRefRBACComplete, rtv1.ConditionReason(restactionrbac.CauseRESTActionNotFound), metav1.ConditionFalse, WriterCoreProvider,
		"snowplow says the RESTAction does not exist",
		Clearance{Indefinite, "until the RESTAction exists; retried on every pass"},
		Doc{Display: DisplayWarning, Since: "2.13.72", Action: "The data source this blueprint reads its details from doesn't exist. An admin creates it, or the blueprint stops referring to it.", Actors: []Actor{ActorAdmin, ActorMaintainers}}),
	restactionrbac.CauseRESTActionForbidden: on(TypeApiRefRBACComplete, rtv1.ConditionReason(restactionrbac.CauseRESTActionForbidden), metav1.ConditionFalse, WriterCoreProvider,
		"the caller may not read the RESTAction; it MAY ALSO NOT EXIST, so this never means missing",
		Clearance{Indefinite, "until the caller may read the RESTAction (it may also not exist); retried on every pass"},
		Doc{Display: DisplayWarning, Since: "2.13.72", Action: "An admin lets the blueprint read the data source, and checks that it exists.", Actors: []Actor{ActorAdmin}}),
	restactionrbac.CauseStageUnresolvable: on(TypeApiRefRBACComplete, rtv1.ConditionReason(restactionrbac.CauseStageUnresolvable), metav1.ConditionFalse, WriterCoreProvider,
		"a stage cannot be enumerated without dispatching it; from snowplow 1.12.81 the rows of the stages that could be enumerated are granted, add-only (nothing is narrowed or pruned), and the message and status.apiRefRBAC.unresolvedStages name each stage that could not by its reason token",
		Clearance{Indefinite, "until the RESTAction changes; retried on every pass"},
		Doc{Display: DisplayWarning, Since: "2.13.72", Action: "Change the data source step the message names so it can be resolved without running it.", Actors: []Actor{ActorMaintainers}, DetailFields: []string{"status.apiRefRBAC.unresolvedStages", "status.apiRefRBAC.unresolvedStagesDropped"}}),
	restactionrbac.CauseInvalidApiRef: on(TypeApiRefRBACComplete, rtv1.ConditionReason(restactionrbac.CauseInvalidApiRef), metav1.ConditionFalse, WriterCoreProvider,
		"snowplow refused the request itself, such as extras naming a reserved key",
		Clearance{Indefinite, "until the request snowplow refused is fixed; retried on every pass"},
		Doc{Display: DisplayWarning, Since: "2.13.72", Action: "Fix the blueprint's API reference: the message says what was refused.", Actors: []Actor{ActorMaintainers}}),
	restactionrbac.CauseUnauthorized: on(TypeApiRefRBACComplete, rtv1.ConditionReason(restactionrbac.CauseUnauthorized), metav1.ConditionFalse, WriterCoreProvider,
		"no usable identity reached snowplow",
		Clearance{Indefinite, "until a usable identity reaches snowplow; retried on every pass"},
		Doc{Display: DisplayWarning, Since: "2.13.72", Action: "An admin checks the identity core-provider uses to call snowplow.", Actors: []Actor{ActorAdmin}}),
	restactionrbac.CauseSnowplowUnavailable: on(TypeApiRefRBACComplete, rtv1.ConditionReason(restactionrbac.CauseSnowplowUnavailable), metav1.ConditionFalse, WriterCoreProvider,
		"snowplow could not be reached, or ran out of time",
		Clearance{NextPass, "retried on every pass; persists while snowplow cannot be reached"},
		Doc{Display: DisplayInfo, Since: "2.13.72", Action: "Wait: it is retried. If it lasts, an admin checks that snowplow is running."}),
	restactionrbac.CauseSnowplowError: on(TypeApiRefRBACComplete, rtv1.ConditionReason(restactionrbac.CauseSnowplowError), metav1.ConditionFalse, WriterCoreProvider,
		"snowplow, or something in front of it, answered in a way nothing here recognises (including cyclic stages)",
		Clearance{Indefinite, "until snowplow, or what is in front of it, answers as expected; retried on every pass"},
		Doc{Display: DisplayWarning, Since: "2.13.72", Action: "An admin checks snowplow and anything in front of it: the message names the answer.", Actors: []Actor{ActorAdmin}}),
	restactionrbac.CauseExtrasTooLarge: on(TypeApiRefRBACComplete, rtv1.ConditionReason(restactionrbac.CauseExtrasTooLarge), metav1.ConditionFalse, WriterCoreProvider,
		"a composition's extras are too large for snowplow's /rbac request (HTTP 431: the request's headers, the path and the bearer included, exceed a limit; on the default direct path, core-provider calling the snowplow Service, it is snowplow's Go default of about 1 MiB, and through a gateway (apiRefRBAC.snowplowUrl pointing at one) it is the gateway's header budget, about 16 KiB with the bearer and path included; if extras ever legitimately exceed it, the fix is a request-body transport for /rbac in snowplow, not a wider limit); that composition's reads are not granted and its existing Roles are kept (never narrowed), nothing is granted cluster-wide in their place, and every other composition is resolved as usual, so the definition is not held; the message and status.apiRefRBAC.unresolvedCompositions name them (namespace/name)",
		Clearance{Indefinite, "until the composition's extras fit, or the limit is raised; retried on every pass"},
		Doc{Display: DisplayWarning, Since: "2.13.138", Action: "Shrink the blueprint's API reference extras.", Actors: []Actor{ActorMaintainers}, DetailFields: []string{"status.apiRefRBAC.unresolvedCompositions"}}),
	restactionrbac.CauseNotConfigured: on(TypeApiRefRBACComplete, rtv1.ConditionReason(restactionrbac.CauseNotConfigured), metav1.ConditionFalse, WriterCoreProvider,
		"core-provider has no snowplow URL (apiRef RBAC is off in the chart) while the definition declares an apiRef",
		Clearance{Indefinite, "until core-provider has a snowplow URL, or the apiRef is removed"},
		Doc{Display: DisplayWarning, Since: "2.13.72", Action: "An admin sets snowplow's address in core-provider's chart, or the blueprint stops referring to a data source.", Actors: []Actor{ActorAdmin, ActorMaintainers}}),
}

// ApiRefRBACFailure is the ApiRefRBACComplete=False reason for cause, and false for a cause this
// registry does not list (TestEveryRESTActionCauseIsRegistered keeps that from happening silently).
func ApiRefRBACFailure(cause restactionrbac.Cause) (Reason, bool) {
	r, ok := apiRefRBACFailures[cause]
	return r, ok
}

// nonReady is every non-Ready, non-Synced row, in a fixed order: by type, then True, False, Unknown.
func nonReady() []Reason {
	out := []Reason{
		ControllerRunning, ControllerScaledToZero, ControllerUnavailable, ControllerChartDigestNotEnforceable, ControllerNotObserved,
		SchemaFullyEnforced, SchemaConstraintsNotEnforced, SchemaEnforcedOwnedElsewhere, SchemaInferred,
		SpecSchemaCurrent, SpecSchemaLooserPending, SpecSchemaNotLooser, SpecSchemaOwnedElsewhere,
		ApiRefReadSetResolved, ApiRefClusterWide, ApiRefRolesNotDetermined, ApiRefRolesPending,
	}
	for _, c := range []restactionrbac.Cause{
		restactionrbac.CauseRESTActionNotFound, restactionrbac.CauseRESTActionForbidden, restactionrbac.CauseStageUnresolvable,
		restactionrbac.CauseInvalidApiRef, restactionrbac.CauseUnauthorized, restactionrbac.CauseSnowplowUnavailable,
		restactionrbac.CauseSnowplowError, restactionrbac.CauseExtrasTooLarge, restactionrbac.CauseNotConfigured,
	} {
		out = append(out, apiRefRBACFailures[c])
	}
	return append(out, AuthnDelegationRendered, AuthnDelegationUnsupported, AuthnMappingApplied, AuthnNotInstalled, AuthnMappingMissing, AuthnMappingNotObserved,
		ValuesSchemaAuthored, ValuesSchemaInferred, ValuesSchemaOwnedElsewhere,
		SchemaDefaultsAligned, SchemaDefaultsDiffer, SchemaDefaultsOwnedElsewhere,
		MigratedValuesAllValid, MigratedValuesRefused, MigratedValuesUnchecked,
		NumberOrStringPolicyChecked, NumberOrStringPolicyTypeCheckFailed, NumberOrStringPolicyNotChecked,
		ChartImagesRecordedOK, ChartImagesTooMany, ChartImagesNotRendered,
		ControllerProfileResolved, ControllerProfileNotFound, ControllerProfileInvalid, ControllerProfileNotApplicableInPool,
		KindNoEarlierDefinition, KindSameChart, KindDifferentChart, KindSourcesDiffer, KindChartsNotComparable)
}

// The reasons provider-runtime's managed reconciler writes on the same objects. Unexported: core-provider
// must not write them itself.
var (
	runtimeNotObserved = ready(rtv1.ReasonNotObserved, metav1.ConditionUnknown, WriterRuntime, Converging,
		"Connect or Observe returned an error not marked ReadyAssessed (for example, the controller Deployment could not be read); the error is on Synced",
		Clearance{NextPass, "the next pass, after the retry backoff; persists while the error does"},
		Doc{Since: "2.13.82", Action: "Wait: it is retried. If it lasts, the sync error says why.",
			// Owner decision 2026-12-06: no current verdict is not settled, whoever wrote it; the composition-side rollup reads it converging.
			Reclassified: &Reclassified{In: "2.13.162", From: Unevaluated}})
	runtimeCreating = ready(rtv1.ReasonCreating, metav1.ConditionFalse, WriterRuntime, Converging,
		"the create path: written with every Create outcome, success or failure (the error, if any, is on Synced)",
		Clearance{NextPass, "the next Observe reports the outcome; the error, if any, is on Synced"},
		Doc{Since: "2.0.0", Action: "Wait: it clears on the next pass. If it lasts, the sync error says why."})
	runtimeDeleting = ready(rtv1.ReasonDeleting, metav1.ConditionFalse, WriterRuntime, Converging,
		"the delete path, and an Observe error on a definition being deleted",
		Clearance{Indefinite, "until the deletion completes"},
		Doc{Since: "2.0.0", Action: "Wait: it clears when the deletion completes."})

	runtimeSyncedSuccess = on(rtv1.TypeSynced, rtv1.ReasonReconcileSuccess, metav1.ConditionTrue, WriterRuntime,
		"the pass completed",
		Clearance{Steady, "the healthy end state"},
		Doc{Display: DisplayNone, Since: "2.0.0", Action: "Nothing to do: the reconcile pass completed."})
	runtimeSyncedError = on(rtv1.TypeSynced, rtv1.ReasonReconcileError, metav1.ConditionFalse, WriterRuntime,
		"the pass failed (message: the error); with Ready=False/SchemaDefaultContradiction it reads \"observe failed: \" followed by Ready's message",
		Clearance{NextPass, "retried with backoff; persists while the cause does"},
		Doc{Display: DisplayWarning, Since: "2.0.0", Action: "Wait: the change is retried automatically. If it keeps failing, an administrator fixes the error the message names."})
	runtimeSyncedPaused = on(rtv1.TypeSynced, rtv1.ReasonReconcilePaused, metav1.ConditionFalse, WriterRuntime,
		"krateo.io/paused is set; Ready is left as it was",
		Clearance{Steady, "until krateo.io/paused is removed"},
		Doc{Display: DisplayInfo, Since: "2.0.0", Action: "An admin resumes the blueprint by removing its pause.", Actors: []Actor{ActorAdmin}, Annotation: removeAnnotation(prmeta.AnnotationKeyReconciliationPaused)})

	// provider-runtime v1.21.0 (unstructured-runtime#110): the management policy reported on a
	// CompositionDefinition that carries krateo.io/management-policy or krateo.io/deletion-policy. The
	// reconciler writes them after core-provider's Observe in the same pass, and writes status once,
	// so there is no second writer: core-provider writes a CompositionDefinition's conditions only
	// through the reconciler's single status write.
	runtimeCreateWithheld = ready(rtv1.ReasonCreateWithheldByPolicy, metav1.ConditionFalse, WriterRuntime, Failed,
		"the external resource (the CRD) is absent and krateo.io/management-policy withholds create, observe-only included; nothing is created until a human changes the policy (#110 D4)",
		Clearance{Indefinite, "until a human changes krateo.io/management-policy to allow create"},
		Doc{Since: "2.13.120", Action: "An admin changes its management policy to allow create.", Actors: []Actor{ActorAdmin}, Annotation: editAnnotation(managementpolicy.AnnotationKey)})
	runtimeUpdateWithheld = ready(rtv1.ReasonUpdateWithheldByPolicy, metav1.ConditionTrue, WriterRuntime, Healthy,
		"core-provider's Observe found drift and krateo.io/management-policy withholds update: replaces a healthy Ready only, so the definition works but is NOT brought to its desired state; an unhealthy Ready keeps its own reason, with \"updates are withheld by policy\" appended (#110 D4)",
		Clearance{Indefinite, "until krateo.io/management-policy allows update"},
		Doc{Since: "2.13.120", Action: "Its management policy doesn't allow updates. An admin can allow them; the edit then applies.", Actors: []Actor{ActorAdmin}, Annotation: editAnnotation(managementpolicy.AnnotationKey)})
	// #855 (provider-runtime v1.31.0, opted in by implementing resource.AnnotationsDigestObserver): the
	// Ready forms the runtime writes on a CompositionDefinition. Classes decided by plumbing's tables
	// (conditions.DeliberateReadyReasons: ReconcilePaused at Unknown; conditions terminal table:
	// ManagementPolicyInvalid and DeletionPolicyInvalid) and by the runtime's own roll gate, which names
	// Unknown/ReconcilePaused as healthy and the two policy reasons at False as failed.
	runtimeReadyPausedPending = ready(rtv1.ReasonReconcilePaused, metav1.ConditionUnknown, WriterRuntime, Healthy,
		"krateo.io/paused is set and the spec changed after the Ready it kept was decided (metadata.generation is above status.observedGeneration): that Ready describes an EARLIER spec, so the pause says so; with no spec change pending Ready is left as it was",
		Clearance{Steady, "until krateo.io/paused is removed; the next pass then judges the new spec"},
		Doc{Since: "2.13.164", Action: "An admin resumes the blueprint by removing its pause: its latest edit is not applied while it is paused.", Actors: []Actor{ActorAdmin}, Annotation: removeAnnotation(prmeta.AnnotationKeyReconciliationPaused)})
	runtimeReadyPolicyInvalid = ready(rtv1.ReasonManagementPolicyInvalid, metav1.ConditionFalse, WriterRuntime, Failed,
		"krateo.io/management-policy does not parse: the reconciler acts on nothing (observe only), and Ready says so with the reason Synced carries; the message names the value",
		Clearance{Indefinite, "until a human fixes krateo.io/management-policy"},
		Doc{Since: "2.13.164", Action: "An admin fixes its management policy: the message names the value that can't be read.", Actors: []Actor{ActorAdmin}, Annotation: editAnnotation(managementpolicy.AnnotationKey)})
	runtimeReadyDeletionPolicyInvalid = ready(rtv1.ReasonDeletionPolicyInvalid, metav1.ConditionFalse, WriterRuntime, Failed,
		"krateo.io/deletion-policy is neither delete nor orphan, so the external resource would be KEPT on delete; Ready fails on every pass while it is set, a live healthy definition included, and over Deleting on one being deleted (decided 2026-12-06: the only cheap moment to fix it is before the delete)",
		Clearance{Indefinite, "until a human fixes krateo.io/deletion-policy"},
		Doc{Since: "2.13.164", Action: "An admin sets its deletion policy to delete or orphan.", Actors: []Actor{ActorAdmin}, Annotation: editAnnotation(managementpolicy.DeletionAnnotationKey)})
	runtimeSyncedPolicyInvalid = on(rtv1.TypeSynced, rtv1.ReasonManagementPolicyInvalid, metav1.ConditionFalse, WriterRuntime,
		"krateo.io/management-policy does not parse: the reconciler acts on nothing (observe only); wins over the pass's own Synced outcome; paused and deferred passes keep theirs",
		Clearance{Indefinite, "until a human fixes krateo.io/management-policy"},
		Doc{Display: DisplayWarning, Since: "2.13.120", Action: "An admin fixes its management policy: the message names the value that can't be read.", Actors: []Actor{ActorAdmin}, Annotation: editAnnotation(managementpolicy.AnnotationKey)})
	runtimeSyncedDeletionPolicyInvalid = on(rtv1.TypeSynced, rtv1.ReasonDeletionPolicyInvalid, metav1.ConditionFalse, WriterRuntime,
		"krateo.io/deletion-policy is neither delete nor orphan, so the external resource is KEPT on delete; reported on every pass while set",
		Clearance{Indefinite, "until a human fixes krateo.io/deletion-policy"},
		Doc{Display: DisplayWarning, Since: "2.13.120", Action: "An admin sets its deletion policy to delete or orphan.", Actors: []Actor{ActorAdmin}, Annotation: editAnnotation(managementpolicy.DeletionAnnotationKey)})
)

func ready(reason rtv1.ConditionReason, status metav1.ConditionStatus, writer Writer, verdict Verdict, meaning string, clears Clearance, doc Doc) Reason {
	return Reason{condType: rtv1.TypeReady, reason: reason, status: status, writer: writer, verdict: verdict, meaning: meaning, clears: clears, doc: &doc}
}

func on(condType rtv1.ConditionType, reason rtv1.ConditionReason, status metav1.ConditionStatus, writer Writer, meaning string, clears Clearance, doc Doc) Reason {
	return Reason{condType: condType, reason: reason, status: status, writer: writer, verdict: NotRead, meaning: meaning, clears: clears, doc: &doc}
}

// Table is every reason a CompositionDefinition's Ready and Synced can carry, core-provider first, in
// a fixed order.
func Table() []Reason {
	return append([]Reason{
		Available, ScaledToZero, Creating, Unavailable, ChartUnreadable, ScaledToZeroUndeclared, ControllerRolloutFailed, ReadyControllerNotRunning, ServedVersionRefused, CompositionCRDTooLarge, RemoteChartUnreachable, SchemaDefaultContradiction, ValuesSchemaMissing, DerivedNameTooLong, SecretReferenceRefused, ChartDigestMismatch, ChartVersionMismatch, ChartDigestNotEnforceable, Deleting, TeardownAwaitingDecision,
		runtimeNotObserved, runtimeCreating, runtimeDeleting, runtimeCreateWithheld, runtimeUpdateWithheld, runtimeReadyPausedPending, runtimeReadyPolicyInvalid, runtimeReadyDeletionPolicyInvalid,
		runtimeSyncedSuccess, runtimeSyncedError, runtimeSyncedPaused, runtimeSyncedPolicyInvalid, runtimeSyncedDeletionPolicyInvalid,
	}, nonReady()...)
}

// ReadyVerdict is the verdict (docs/cd-ready-reasons.json's `verdict`, the class a reason is read as)
// of the Ready reason named reason, and false for a string the registry does not list as a Ready
// reason, or lists with two verdicts (none does today: TestReadyReasonVerdictIsUnambiguous). A
// reason string can appear under two writers (Creating, Deleting): they agree, so the answer is one.
func ReadyVerdict(reason string) (Verdict, bool) {
	var (
		v     Verdict
		found bool
	)
	for _, r := range Table() {
		if r.condType != rtv1.TypeReady || string(r.reason) != reason {
			continue
		}
		if found && r.verdict != v {
			return "", false
		}
		v, found = r.verdict, true
	}
	return v, found
}

// RuntimeConstructors are provider-runtime's own constructors for the reasons it writes, so a test can
// assert each listed status against what the runtime actually builds.
func RuntimeConstructors() []rtv1.Condition {
	return []rtv1.Condition{
		rtv1.NotObserved(), rtv1.Creating(), rtv1.Deleting(),
		rtv1.ReconcileSuccess(), rtv1.ReconcileError(errors.New("e")), rtv1.ReconcilePaused(),
		rtv1.CreateWithheldByPolicy("m"), rtv1.UpdateWithheldByPolicy("m"),
		rtv1.ManagementPolicyInvalid("m"), rtv1.DeletionPolicyInvalid("m"),
		rtv1.ReadyPaused(), rtv1.ReadyManagementPolicyInvalid("m"), rtv1.ReadyDeletionPolicyInvalid("m"),
	}
}
