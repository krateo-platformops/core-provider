package composition

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/conditionreason"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/dynamic"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/processor"
	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/plumbing/maps"

	xcontext "github.com/krateo-platformops/unstructured-runtime/pkg/context"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/statusprojection"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicclient "k8s.io/client-go/dynamic"
)

type ManagedResource struct {
	APIVersion string `json:"apiVersion"`
	Resource   string `json:"resource"`
	Name       string `json:"name"`
	Namespace  string `json:"namespace"`
	Path       string `json:"path"`
}

// setReadyCondition writes cond unless an EQUIVALENT one is already stored, where equivalence
// includes Status (krateo-core-provider#119).
//
// The subtlety that caused the bug: unstructuredtools.GetCondition matches on Type + Reason ONLY.
// So looking up (Ready, Available) returns a condition that carries reason=Available regardless of
// whether its stored status is True or False. The old checks then compared just the Message, which
// means a Ready condition stored as
//
//	{status: False, reason: Available, message: "Composition is up-to-date"}
//
// looked "already current" to setAvaibleStatus and was never rewritten. The contradiction was then
// self-perpetuating: every later reconcile short-circuited on the same comparison, so Ready froze
// while Synced kept advancing. Observed on krateo-057's Mongodb/sample-mongodb, stuck for 2+ hours
// across many reconciles.
//
// Comparing Status closes that: a stored condition that disagrees with the one being written is
// always repaired. Message is still compared so a genuinely unchanged condition is not rewritten
// every reconcile (which would churn lastTransitionTime and the resourceVersion).
func setReadyCondition(mg *unstructured.Unstructured, reason conditionreason.Reason, message string, force bool) error {
	cond := reason.WithMessage(message)
	if !force {
		if cur := unstructuredtools.GetCondition(mg, cond.Type, cond.Reason); cur != nil &&
			cur.Message == message && cur.Status == cond.Status {
			return nil
		}
	}
	if err := unstructuredtools.SetConditions(mg, cond); err != nil {
		return fmt.Errorf("setting condition: %w", err)
	}
	return nil
}

func setAvaibleStatus(mg *unstructured.Unstructured, message string, force bool) error {
	return setReadyCondition(mg, conditionreason.Available, message, force)
}

// setAvailablePartialCoverageStatus stamps Ready=TRUE with reason AvailablePartialCoverage: the
// composition is available, and the rollup assessed a MINORITY of the children it names.
//
// Status stays True for the same reason childUnevaluated rolls up as healthy — those children are
// unevaluated, not unhealthy, and flipping the verdict would hold a working composition back for as
// long as its widgets publish no conditions, which is indefinitely (#72). Only the reason moves, so
// a gate or dashboard can distinguish the two without parsing the message's prose.
func setAvailablePartialCoverageStatus(mg *unstructured.Unstructured, message string, force bool) error {
	return setReadyCondition(mg, conditionreason.AvailablePartialCoverage, message, force)
}

// Also Type=Ready (reason ReconcileGracefullyPaused), so it could hold the same contradiction.
func setGracefullyPausedCondition(mg *unstructured.Unstructured, force bool) error {
	return setReadyCondition(mg, conditionreason.ReconcileGracefullyPaused, "Composition is gracefully paused.", force)
}

// Creating and Unavailable carried the identical defect — #119 names only setAvaibleStatus, but all
// three shared the same Type+Reason+Message comparison, so any of them could leave a contradictory
// status in place. Routed through the same helper rather than fixing one and leaving two.
func setCreatingStatus(mg *unstructured.Unstructured, message string, force bool) error {
	return setReadyCondition(mg, conditionreason.Creating, message, force)
}

func setUnavailableStatus(mg *unstructured.Unstructured, message string, force bool) error {
	return setReadyCondition(mg, conditionreason.Unavailable, message, force)
}

// setHooksMayNotHaveRunStatus stamps Ready=False/HooksMayNotHaveRun (#563).
func setHooksMayNotHaveRunStatus(mg *unstructured.Unstructured, message string, force bool) error {
	return setReadyCondition(mg, conditionreason.HooksMayNotHaveRun, message, force)
}

// setZeroEvidenceStatus stamps Ready=Unknown/ZeroEvidence: the composition's health could not be
// assessed at all (#165). Routed through the same helper as the other three so it cannot reintroduce
// #119's contradictory-status comparison.
func setZeroEvidenceStatus(mg *unstructured.Unstructured, message string, force bool) error {
	return setReadyCondition(mg, conditionreason.ZeroEvidence, message, force)
}

// setChildrenForbiddenStatus stamps Ready=Unknown/ChildrenForbidden (#318, #430). Built here for the
// same reason as setInventoryNotRecordedStatus: only this rollup can produce it.
func setChildrenForbiddenStatus(mg *unstructured.Unstructured, message string, force bool) error {
	return setReadyCondition(mg, conditionreason.ChildrenForbidden, message, force)
}

// setChildrenNotObservedStatus stamps Ready=Unknown/ChildrenNotObserved: no child could be assessed and at
// least one could not be observed by its own controller. Built here for the same reason as
// setChildrenForbiddenStatus: only this rollup can produce it.
func setChildrenNotObservedStatus(mg *unstructured.Unstructured, message string, force bool) error {
	return setReadyCondition(mg, conditionreason.ChildrenNotObserved, message, force)
}

// setInventoryNotRecordedStatus stamps Ready=Unknown/InventoryNotRecorded.
//
// Built here rather than taken from unstructured-runtime's condition package, deliberately: this
// reason is produced ONLY by this rollup and nothing outside it can emit it, which is the same
// reason ReasonAvailablePartialCoverage lives in this repo. A constant in the runtime would invite
// another component to report a missing composition inventory, which only this code can know about.
func setInventoryNotRecordedStatus(mg *unstructured.Unstructured, message string, force bool) error {
	return setReadyCondition(mg, conditionreason.InventoryNotRecorded, message, force)
}

type ConditionType string

const (
	ConditionTypeAvailable                 ConditionType = "Available"
	ConditionTypeCreating                  ConditionType = "Creating"
	ConditionTypeUnavailable               ConditionType = "Unavailable"
	ConditionTypeReconcileGracefullyPaused ConditionType = "ReconcileGracefullyPaused"
)

// convergedConditionType picks the conditionType for a reconcile that has just converged, from
// whether the composition is gracefully paused.
//
// Extracted as a named function rather than written inline in Update for one reason: Update drives
// helm and a live dynamic client and cannot be unit-tested, so an inline conditional there is only
// reachable by a source-level guard — and a guard of that kind asserts that the paused constant is
// MENTIONED, not that it can be produced. Proven, not assumed: an earlier version of this change
// kept the conditional inline and a mutation that made it `if paused && false` SURVIVED the guard,
// because the identifier was still sitting there in dead code. This function is the smallest unit
// that makes the decision itself falsifiable.
//
// Both effects of a pause hang off this return value: setStatus routes
// ConditionTypeReconcileGracefullyPaused to setGracefullyPausedCondition AND uses it to skip the
// statusDataTemplate projection. Before #232 nothing ever passed it, so neither happened.
func convergedConditionType(paused bool) ConditionType {
	if paused {
		return ConditionTypeReconcileGracefullyPaused
	}
	return ConditionTypeAvailable
}

type statusManagerOpts struct {
	force           bool
	chartURL        string
	chartVersion    string
	releaseStatus   string
	releaseRevision int
	releaseName     string
	resources       []processor.MinimalMetadata
	previousDigest  string
	digest          string
	message         string
	conditionType   ConditionType
	// absentChildren, when non-nil, receives the names of managed children that were RECORDED but
	// not found in the cluster. An out-parameter, which is unusual in this file and deliberate: the
	// rollup runs inside setStatus, and Observe needs its result to decide up-to-dateness (#261)
	// without paying for a second pass of child GETs — the alternative was changing setStatus's
	// signature at every caller to return a verdict only one of them wants.
	absentChildren *[]string

	// judged, when non-nil, are the children Ready is judged by instead of the recorded ones: those of the
	// release this pass has just upgraded, which Update records next. Set only by Observe.
	judged []any

	// reads, when non-nil, is what Reconcile confirmed in this pass and the rollup may use instead of
	// a GET (#697 step c). Set only by Observe, from reconcileReadsOf. Holds Secret data: never log it.
	reads *childReads

	// installHooksNotRun, when set, says the first install failed and nothing is written to the release
	// (#636, planReport): Ready reads HooksMayNotHaveRun instead of the rollup's verdict.
	installHooksNotRun string

	// updateWithheld, when set, is what a withheld update would have applied (#597): it replaces an
	// Available verdict with UpdateWithheldByPolicy, and is appended to any other verdict's message.
	updateWithheld string

	// rbacDeployedDigest, when set, is the grant digest of the release this pass leaves DEPLOYED (#814): it
	// becomes status.rbacDeployedDigest, which core-provider's granter compares with its marker's digest
	// before it removes a stale rule. Set only where the release is deployed and nothing is withheld; an
	// empty value writes nothing, so a failed or withheld pass keeps the digest of the last deployment.
	rbacDeployedDigest string

	// recordManaged says this reconcile DECODED a release and may therefore write
	// status.managed -- including writing `[]` when the render produced nothing. Observe leaves it
	// false: it passes resources: nil on the assumption that Create/Update already recorded them,
	// so it must not overwrite the list with an empty one (#248).
	recordManaged bool
}

func (h *handler) setStatus(ctx context.Context, mg *unstructured.Unstructured, opts *statusManagerOpts) error {
	if opts == nil {
		return fmt.Errorf("status manager options are nil")
	}

	// Keyed on recordManaged, NOT on len(opts.resources) > 0 (#248). Those differ in exactly one
	// case and it is the case that matters: a reconcile that DID render and found nothing must
	// record `managed: []`, because "evaluated, found nothing" and "never evaluated" are different
	// states and the rollup now treats them differently. Under the old length test an empty render
	// left the key ABSENT, indistinguishable from never having been recorded.
	//
	// It cannot be inferred from nil-versus-empty either: processor.DecodeMinRelease returns a nil
	// slice for an empty render, so the Create/Update paths and Observe would both arrive as nil.
	// Hence an explicit flag — the phases that decode a release set it, Observe does not.
	if opts.recordManaged {
		managed, err := h.populateManagedResources(opts.resources, mg.GetNamespace())
		if err != nil {
			return fmt.Errorf("populating managed resources: %w", err)
		}

		// #268. Read the previous inventory BEFORE overwriting it, so the change can be named.
		previous, _, _ := unstructured.NestedSlice(mg.Object, "status", "managed")
		setManagedResources(mg, managed)
		logManagedSetChange(ctx, previous, mg)

		// #230. Persist what the count WAS, because the Ready message has to keep saying so after the
		// reconcile that noticed. This is history, not a consistency check — #273's digest stamp
		// cannot help here, since during a legitimate mid-bump shrink `managed` accurately describes
		// the current release and nothing is inconsistent.
		//
		// It MUST be stored rather than computed. Observe stamps the Ready message on every reconcile
		// and passes recordManaged: false, so it has no `previous` of its own: a caveat composed only
		// here would survive exactly one reconcile and then be overwritten by the next Observe. That
		// is precisely how #121's coverage caveat shipped unreachable — computed every time and
		// discarded every time.
		//
		// Needs no reset, unlike a high-water mark: it is overwritten by the next Update, so a chart
		// that legitimately renders fewer children forever stops carrying the caveat as soon as one
		// render agrees with the one before it.
		if err := maps.SetNestedField(mg.Object, int64(len(previous)), "status", "previousManagedCount"); err != nil {
			return fmt.Errorf("setting previous managed count in status: %w", err)
		}

		// #273. Stamp the inventory with the digest of the release it was decoded from. Both callers
		// that set recordManaged take `resources` and `digest` from the SAME DecodeMinRelease call
		// (composition.go:809 in Create, :1013 in Update), so this is that release's digest and not
		// merely a contemporaneous one.
		//
		// Observe compares it against the current release's digest to answer the question nothing
		// else could: is this inventory still the inventory of what is rendered? status.digest tracks
		// the CURRENT release because Observe rewrites it every reconcile; status.managed tracks
		// whatever Create/Update last decoded. Nothing tied the two together, so a render that grew
		// left `managed` a strict subset of reality with every other field agreeing it was fine.
		if err := maps.SetNestedField(mg.Object, opts.digest, "status", "managedDigest"); err != nil {
			return fmt.Errorf("setting managed digest in status: %w", err)
		}
	}

	err := maps.SetNestedField(mg.Object, opts.previousDigest, "status", "previousDigest")
	if err != nil {
		return fmt.Errorf("setting previous digest in status: %w", err)
	}

	err = maps.SetNestedField(mg.Object, opts.digest, "status", "digest")
	if err != nil {
		return fmt.Errorf("setting digest in status: %w", err)
	}

	err = maps.SetNestedField(mg.Object, opts.chartURL, "status", "helmChartUrl")
	if err != nil {
		return fmt.Errorf("setting chart URL in status: %w", err)
	}

	err = maps.SetNestedField(mg.Object, opts.chartVersion, "status", "helmChartVersion")
	if err != nil {
		return fmt.Errorf("setting chart version in status: %w", err)
	}

	// The resolved helm release name, so that RESOLUTION and PERSISTENCE can be told apart from the
	// object alone.
	//
	// WHY A STATUS FIELD WHEN THE LABEL EXISTS. The krateo.io/release-name label is write-once
	// (meta.SetReleaseName), which is deliberate: an established composition's label names the
	// release it has been upgrading all along, and consulting helm for it again would be a chance
	// to change the answer. The consequence is that the label tells you nothing about a composition
	// that has no label yet -- a new or recreated one -- and "resolved and persisted" was
	// indistinguishable from "resolved in memory and lost", which is the 2.13.61 defect (#335).
	//
	// The only instrument that could separate them was a LOG COUNT: the ironic session read 11
	// "Adopting the existing helm release" lines on its probe against 0 in production, because
	// managedFields is stripped on these objects -- zero entries on the probe AND zero on a
	// production object that demonstrably carries the label, so ownership was silent in both
	// directions. An inference from log volume breaks the moment the log line is reworded.
	//
	// GUARDED ON NON-EMPTY, and the guard is the feature rather than defensiveness. Absence is a
	// meaningful third state (resolved but never persisted), so writing "" on a path that happens
	// to have no release name would manufacture the key and erase precisely the distinction this
	// field exists to expose -- the same reason it is declared in status.schema.json with no
	// `default`. A field that is always present cannot report that something is missing.
	if opts.releaseName != "" {
		err = maps.SetNestedField(mg.Object, opts.releaseName, "status", "releaseName")
		if err != nil {
			return fmt.Errorf("setting release name in status: %w", err)
		}
	}

	if opts.rbacDeployedDigest != "" {
		if err := maps.SetNestedField(mg.Object, opts.rbacDeployedDigest, "status", "rbacDeployedDigest"); err != nil {
			return fmt.Errorf("setting the deployed RBAC digest in status: %w", err)
		}
	}

	// NO PER-RECONCILE TIMESTAMP HERE, deliberately (#439). status.lastReconcileTime used to be
	// written on every reconcile as a liveness signal (#298). It cost a real status write per
	// reconcile (~1.4/s on 057 at idle), and every one of those woke every watcher of the object for
	// nothing. No code read it. Without it, an idle reconcile's unconditional updateStatus carries
	// a byte-identical status, and the apiserver writes nothing: resourceVersion stays put. The
	// integration suite's "Idle" assessment proves that.
	//
	// Liveness lives in traces: every reconcile is a `reconcile` span carrying k8s.object.namespace
	// and k8s.object.name, so "when was this composition last reconciled" is a max(Timestamp) query
	// (see #439 for it). Do not add a field here that changes on every pass. It brings the write
	// back, and it turns every content comparison of this status into a permanent false positive.

	if h.apiResolver == nil {
		if err := removeApiResolvedCondition(mg); err != nil {
			return fmt.Errorf("removing the ApiResolved condition: %w", err)
		}
	}

	// Project the declarative status fields (statusDataTemplate) and observedGeneration.
	// Built-in sources self/spec/status come from mg; helm is built here. Projection is
	// degrade-only: a bad mapping affects just its field, never the baseline status.
	if len(h.statusDataTemplate) > 0 && opts.conditionType != ConditionTypeReconcileGracefullyPaused {
		resolved := map[string]any{
			"helm": map[string]any{
				"url":      opts.chartURL,
				"version":  opts.chartVersion,
				"status":   opts.releaseStatus,
				"revision": int64(opts.releaseRevision),
				"name":     opts.releaseName,
			},
		}
		// Resolve the apiRef (RESTAction via snowplow) into the ".api" source. Degrade-only:
		// a resolution failure leaves ".api" absent so api-dependent mappings skip, while
		// built-in and helm-sourced fields still project.
		//
		// The degrade is deliberate — a resolver failure must not regress a working composition —
		// but it used to be SILENT: logged at Info, no condition, no event. So "authn was never
		// installed in this target" presented as a composition whose projected status fields were
		// quietly missing, which is indistinguishable from a template that never set them (#251).
		//
		// h.apiResolver is nil exactly when no apiRef is declared, so its non-nilness is the
		// "declared" test. ApiResolved is therefore present whenever an apiRef exists, True or
		// False — never absent-on-success, so a consumer can tell "resolved" from "nobody looked".
		if h.apiResolver != nil {
			res, aerr := h.apiResolver.Resolve(ctx, mg)
			api := res.API
			switch {
			case aerr != nil:
				failed := apiResolvedFailure(aerr)
				reason := failed.Reason
				if cerr := setApiResolvedCondition(mg, failed); cerr != nil {
					xcontext.Logger(ctx).Info("setting ApiResolved condition", "error", cerr.Error())
				}
				h.eventRecorder.Event(mg, event.Warning(reasonApiRefUnresolved, "Observe", aerr))
				xcontext.Logger(ctx).Info("status projection: apiRef resolution failed; .api source unavailable",
					"reason", reason, "error", aerr.Error())
			case api == nil:
				// The resolver answered without error and without data. Reported rather than
				// treated as success, because an empty .api and a resolved .api project
				// identically — the projection just skips — and that is the ambiguity #251 exists
				// to remove.
				if cerr := setApiResolvedCondition(mg, conditionreason.ApiEmpty.WithMessage(
					"apiRef resolved without error but returned no data; .api source is unavailable")); cerr != nil {
					xcontext.Logger(ctx).Info("setting ApiResolved condition", "error", cerr.Error())
				}
			default:
				// What resolved is projected whatever the stages said; the condition says how much
				// of it there is.
				resolved["api"] = api
				cond := apiResolvedFromOutcomes(res.Outcomes)
				if cerr := setApiResolvedCondition(mg, cond); cerr != nil {
					xcontext.Logger(ctx).Info("setting ApiResolved condition", "error", cerr.Error())
				}
				if cond.Reason == conditionreason.ReasonApiPartiallyResolved {
					h.eventRecorder.Event(mg, event.Warning(reasonApiRefPartiallyResolved, "Observe", errors.New(cond.Message)))
					xcontext.Logger(ctx).Info("status projection: apiRef resolved partially", "stages", res.Outcomes.Summary())
				}
			}
		}
		report, perr := statusprojection.ProjectReport(ctx, mg, resolved, h.statusDataTemplate)
		if perr != nil {
			xcontext.Logger(ctx).Info("status projection: some fields could not be set", "error", perr.Error())
		}
		// Diego, 2026-11-16: the status fields holding a value this pass did NOT write, so a reader
		// can tell a stale value from a fresh one. A mapping that yields no output (`// empty`) or
		// fails keeps whatever an earlier pass wrote, which no status read can tell apart from a
		// fresh value; the portal's Access card keys on it. Written on every projection, `[]`
		// included, so absent means not measured.
		if err := unstructured.SetNestedStringSlice(mg.Object, report.Unrefreshed(mg), "status", "unrefreshedFields"); err != nil {
			return fmt.Errorf("setting status.unrefreshedFields: %w", err)
		}
		// unstructured-runtime#188: the forPaths whose mapping FAILED this pass (evaluation or write
		// error; jq `empty` is NoOutput and is not listed). unrefreshedFields cannot show a mapping
		// that has never written a value, so a source that is missing or misconfigured is otherwise
		// invisible; a path with an older value that now fails is in both lists. Written on every
		// projection, `[]` included, so absent means not measured.
		if err := unstructured.SetNestedStringSlice(mg.Object, report.Failed(), "status", "failedFields"); err != nil {
			return fmt.Errorf("setting status.failedFields: %w", err)
		}
	} else {
		// No projection ran (paused, or no statusDataTemplate): a list from an earlier pass would
		// describe a pass that is not this one.
		unstructured.RemoveNestedField(mg.Object, "status", "unrefreshedFields")
		unstructured.RemoveNestedField(mg.Object, "status", "failedFields")
	}
	// #831: this write's Ready is the verdict of a pass that read this spec (the rollup, a withheld
	// update, a pause applied by the Update that just ran), so it carries the generation the pass read.
	// A pause already in effect never reaches here: Observe returns it as conditions and writes nothing.
	if gerr := stampJudged(ctx, mg); gerr != nil {
		return fmt.Errorf("setting observedGeneration: %w", gerr)
	}

	var serr error
	switch opts.conditionType {
	case ConditionTypeReconcileGracefullyPaused:
		serr = setGracefullyPausedCondition(mg, opts.force)
	case ConditionTypeAvailable:
		serr = h.deriveReadyFromHealth(ctx, mg, opts)
	case ConditionTypeCreating:
		serr = setCreatingStatus(mg, opts.message, opts.force)
	case ConditionTypeUnavailable:
		serr = setUnavailableStatus(mg, opts.message, opts.force)
	default:
		return fmt.Errorf("unknown condition type: %s", opts.conditionType)
	}
	if serr != nil {
		return serr
	}
	// #843: the Ready just set is a verdict the pass reached with its annotations in view (an unchanged one included).
	markVerdict(ctx, mg)
	// In the same status write that stores Ready=True for the first time.
	stampFirstReadyTime(mg)
	return nil
}

// judgedBy is mg for the rollup, with children in place of the recorded ones. nil children: mg as it is.
func judgedBy(mg *unstructured.Unstructured, children []any) *unstructured.Unstructured {
	if children == nil {
		return mg
	}
	view := mg.DeepCopy()
	setManagedResources(view, children)
	return view
}

// deriveReadyFromHealth stamps the Ready condition from managed-child health (krateo-core-provider#72,
// #96). It folds two signals via resolveReady:
//  1. A blueprint's statusDataTemplate projection .status.health.ready (a health RESTAction verdict),
//     when present — the author's own view of health.
//  2. The generic rollup over .status.managed (child workload/Job/nested-composition readiness).
//
// A projected ready=false is honored, but a projected ready=true can NOT override a positively-
// observed sick managed workload: a Deployment/StatefulSet/DaemonSet with unready replicas keeps the
// composition Ready=False so `deps:` ordering waits for it to actually serve, not just be applied
// (#96). It is fail-safe: if children cannot be read (client build fails, a child GET is Forbidden,
// etc.) the rollup degrades to Available, so it can only surface positively-observed failures.
func (h *handler) deriveReadyFromHealth(ctx context.Context, mg *unstructured.Unstructured, opts *statusManagerOpts) error {
	// A composition that was Ready before this field existed has none: take it from the Ready=True stored
	// at the start of this pass, before anything below rewrites Ready.
	stampFirstReadyTime(mg)
	// Default the rollup to healthy so a missing/unusable client never regresses a working
	// composition (fail-safe toward Available).
	//
	// THE MESSAGE IS THE CONSTANT, NOT opts.message, AND THAT IS STRUCTURAL (#298). The Available
	// state's message is a property of the state, so it is fixed here at the single funnel every
	// phase passes through — rather than supplied by each caller, which is how Observe, Create and
	// Update came to send three different strings for one state and defeat setReadyCondition's
	// message guard on every reconcile.
	//
	// opts.message is still honoured for ConditionTypeCreating and ConditionTypeUnavailable
	// (support.go switch, above), where a phase-specific message is genuinely informative. Deleting
	// the field outright would have conflated those paths with this one.
	//
	// The point of putting it here rather than at the three call sites: a call site can drift back
	// and no unit test would see it, because the testable seam is below this line. Now there is
	// nothing to drift.
	v := healthVerdict{ready: true, reason: "Available", message: readyMessageAvailable}
	// TRACKED, because the two ways of not running the rollup both leave `v` looking like a
	// rollup over zero children — and writing `managedChildrenCount: 0` for a composition whose
	// inventory was never consulted would be a measurement reported as a property. That is the
	// defect this whole file keeps finding (#248, #261, #269, #273): a number that describes the
	// instrument presented as a number about the world. No kubeconfig and a failed client are both
	// "no reading", and no reading must write no fields.
	rollupRan := false
	if h.kubeconfig != nil {
		if dyn, err := dynamicclient.NewForConfig(h.kubeconfig); err == nil {
			v = h.rollupManagedChildrenFrom(ctx, dyn, judgedBy(mg, opts.judged), opts.reads)
			rollupRan = true
		}
	}

	// #318. The coverage scalars, so a consumer gets a DENOMINATOR instead of an inference.
	//
	// Set once here rather than on each of the rollup's return paths, for the reason #230 already
	// established below for previousManagedCount: the paths differ in which children they NAME,
	// not in how many there were, and a field that has to be remembered at five sites is a field
	// that will be missed at one.
	//
	// ALWAYS WRITTEN WHEN THE ROLLUP RAN, including when nothing is unreadable and nothing is
	// unevaluated. An absent field and a zero are indistinguishable in jq after `// 0`, so full
	// coverage has to be readable as healthEvaluatedChildren == managedChildrenCount rather than
	// as a missing key — otherwise every consumer re-derives the same wrong inference I shipped in
	// #248, that an absent number means nothing to count.
	//
	// THE COUNT IS THE INTERFACE AND THE NAMES ARE NOT. The unreadable children's names are in the
	// Ready message, because a count an operator cannot act on is the #289 defect; but the message
	// is a format string I rewrite whenever the wording improves, and a jq path over prose gets no
	// warning when I do. Prose is not an interface.
	//
	// These three MUST also be declared in core-provider's statics/status.schema.json, and are
	// (TestBaselineStatusWritesAreAllReserved asserts the agreement in all three directions). A
	// status field the generated CRD does not declare is pruned by the apiserver with no error at
	// any layer a consumer can see — which is the trap that makes this a two-repo change rather
	// than a one-file one.
	if rollupRan {
		for field, n := range coverageScalars(v) {
			if err := maps.SetNestedField(mg.Object, int64(n), "status", field); err != nil {
				return fmt.Errorf("setting status.%s: %w", field, err)
			}
		}
		// Diego, 2026-11-16: WHY the unevaluated children are unevaluated, as numbers rather than
		// prose (the same rule as the counts above). Every cause is written, zero included.
		if err := maps.SetNestedField(mg.Object, unevaluatedChildren(v), "status", "unevaluatedChildren"); err != nil {
			return fmt.Errorf("setting status.unevaluatedChildren: %w", err)
		}
	}

	if rollupRan && v.childProgressTracked {
		if err := writeChildProgress(mg, v.childProgress); err != nil {
			return fmt.Errorf("setting status.childProgress: %w", err)
		}
	}

	if opts.absentChildren != nil {
		*opts.absentChildren = v.absent
	}

	// #230. Set once here rather than on each of the rollup's four return paths: those differ in
	// which children they name, not in how many the inventory used to list, and a field that has to
	// be remembered at four sites is a field that will be missed at one.
	//
	// Read AFTER the recordManaged branch above, which is what wrote it — so on a recording reconcile
	// this is the count before the render that just replaced it, and on an Observe (recordManaged
	// false) it is whatever the last Update stored. Both are the comparison the caveat wants.
	if prev, found, err := unstructured.NestedInt64(mg.Object, "status", "previousManagedCount"); err == nil && found {
		v.previousTotal = int(prev)
	}
	if opts.judged != nil {
		recorded, _, _ := unstructured.NestedSlice(mg.Object, "status", "managed")
		v.previousTotal = len(recorded) // what Update is about to record as the previous count
	}

	// readyMessageAvailable, not opts.message — same reason as the verdict above. This is the
	// defaultMsg resolveReady falls back to for the Available arm, so a per-phase string here would
	// reach the condition even with the verdict fixed.
	proj := readProjectedHealth(mg)
	proj.readyBefore = hasFirstReadyTime(mg)
	if err := stampReady(mg, withUpdateWithheld(withInstallHooksNotRun(withHooksUnverified(resolveReady(proj, readyMessageAvailable, v), mg), opts.installHooksNotRun), opts.updateWithheld), opts.force); err != nil {
		return err
	}
	// In the same status write that stores Ready=True for the first time.
	stampFirstReadyTime(mg)
	return nil
}

// stampReady writes the Ready condition a readyOutcome calls for.
//
// Named and tested rather than inlined in deriveReadyFromHealth, because that function needs a
// kubeconfig to reach the rollup and so could not be exercised in a unit test — which meant the
// ROUTING was untested while every setter it routes to was tested individually. Dropping the
// ZeroEvidence arm failed nothing (found by mutation while shipping #165).
//
// That gap is dangerous here specifically because the default arm stamps AVAILABLE. A reason added
// to resolveReady without a case here does not fail loudly or stamp nothing; it reports healthy.
// Which is the exact failure #165 is about, arriving in the fix for it.
func stampReady(mg *unstructured.Unstructured, out readyOutcome, force bool) error {
	switch out.reason {
	case "Unavailable":
		return setUnavailableStatus(mg, out.message, force)
	case "Creating":
		return setCreatingStatus(mg, out.message, force)
	case "Degraded":
		// A literal, as for the other arms, so stampready_exhaustive_test can walk it. Ready=False/Degraded: only reachable for a composition that was Ready before (notReadyReason).
		return setReadyCondition(mg, conditionreason.Degraded, out.message, force)
	case condition.ReasonZeroEvidence:
		return setZeroEvidenceStatus(mg, out.message, force)
	case ReasonChildrenForbidden:
		// Unknown, like ZeroEvidence, with its own reason: nothing was assessed AND at least one read
		// was refused, a gap in the RBAC this controller generates (#318). installer allowlisted it
		// (their #646). Unreachable before #430: resolveReady dropped the rollup's reason.
		return setChildrenForbiddenStatus(mg, out.message, force)
	case ReasonChildrenNotObserved:
		// Unknown, like ZeroEvidence, with its own reason: nothing was assessed AND at least one child is
		// unassessable because its own controller reports it could not observe it (NotObserved,
		// ObserveFailed; #574). Split out of ZeroEvidence, which now means only "nothing to judge".
		return setChildrenNotObservedStatus(mg, out.message, force)
	case ReasonInventoryNotRecorded:
		// Unknown, like ZeroEvidence, and with a DIFFERENT reason so a consumer can tell "nothing
		// is readable" from "nothing was recorded". See ReasonInventoryNotRecorded for why those
		// must not share a word: installer's gate allowlists ZeroEvidence as ready, and seven
		// compositions on krateo-057 were passing it on the strength of this defect.
		return setInventoryNotRecordedStatus(mg, out.message, force)
	case conditionreason.ReasonHooksMayNotHaveRun:
		return setHooksMayNotHaveRunStatus(mg, out.message, force)
	case "Available":
		return setAvaibleStatus(mg, out.message, force)
	case conditionreason.ReasonUpdateWithheldByPolicy:
		return setReadyCondition(mg, conditionreason.UpdateWithheldByPolicy, out.message, force)
	case ReasonAvailablePartialCoverage:
		// Available with a different REASON, so a machine can tell Ready=True-over-most from
		// Ready=True-over-a-minority. Same Status=True and the same stamping call: the unevaluated
		// children are not unhealthy, and reporting them not-ready would hold a working composition
		// back for as long as its widgets publish no conditions, which is indefinitely (#72).
		//
		// This case EXISTS because the error arm below caught its absence. I added the reason in
		// resolveReady and my tests passed — they exercise availableReason and resolveReady and stop
		// one function short of here, so every composition with majority-unevaluated children would
		// have failed its status write with "unknown ready reason" and wedged. The guard is doing
		// precisely the job its comment claims, on the next person to add a reason, who was me.
		return setAvailablePartialCoverageStatus(mg, out.message, force)
	}
	// Available is an EXPLICIT case above and this is an error, not a fallback. The arm used to be
	// `default: setAvaibleStatus`, which meant a reason added to resolveReady without a case here
	// reported the composition HEALTHY — silently, and in the one direction nobody audits. That is
	// the failure #165 exists to fix, reachable through the routing that implements it.
	//
	// "Not in a recognised bad branch" is not evidence of good. Erroring matches this file's own
	// sibling, setStatus, which ends `return fmt.Errorf("unknown condition type: %s", ...)` rather
	// than assuming. The cost of being wrong here is asymmetric: a loud error on an unknown reason
	// is a bug report, a quiet Available is an outage nobody is told about.
	return fmt.Errorf("unknown ready reason: %q", out.reason)
}

// readProjectedHealth reads a blueprint's own declared health out of .status.health. Only a
// blueprint's health RESTAction projection writes there (the generic rollup does not persist it),
// so presence unambiguously means "author-defined health".
//
// `ready` accepts bool or string so the statusDataTemplate expression is free to produce either —
// a jq projection naturally yields a string.
//
// `reason` and `message` are read unconditionally and are free-form here; resolveReady decides
// what, if anything, they mean. An absent reason is the pre-#234 world and must stay inert.
func readProjectedHealth(mg *unstructured.Unstructured) projectedHealth {
	var p projectedHealth
	if b, found, _ := unstructured.NestedBool(mg.Object, "status", "health", "ready"); found {
		p.ready, p.present = b, true
	} else if s, found, _ := unstructured.NestedString(mg.Object, "status", "health", "ready"); found {
		p.ready, p.present = strings.EqualFold(s, "true"), true
	}
	p.reason, _, _ = unstructured.NestedString(mg.Object, "status", "health", "reason")
	p.message, _, _ = unstructured.NestedString(mg.Object, "status", "health", "message")
	return p
}

func setManagedResources(mg *unstructured.Unstructured, managed []any) {
	status := mg.Object["status"]
	if status == nil {
		status = map[string]interface{}{}
	}
	mapstatus := status.(map[string]interface{})

	mapstatus["managed"] = managed
	mg.Object["status"] = mapstatus
}

func (h *handler) populateManagedResources(resources []processor.MinimalMetadata, defaultNamespace string) ([]any, error) {
	// Non-nil by construction, so an empty render serialises as `managed: []` rather than
	// `managed: null` (#248). A nil slice would land as null, which reads back through
	// NestedSlice as found=false — collapsing "evaluated, found nothing" into "never recorded"
	// again, one layer further down than the bug this change fixes.
	managed := []interface{}{}
	for _, ref := range resources {
		gvr, err := h.pluralizer.GVKtoGVR(schema.FromAPIVersionAndKind(ref.GetAPIVersion(), ref.GetKind()))
		if err != nil {
			return nil, fmt.Errorf("getting GVR for %s/%s with name %s and namespace %s: %w", ref.GetAPIVersion(), ref.GetKind(), ref.GetName(), ref.GetNamespace(), err)
		}

		gvk := schema.FromAPIVersionAndKind(ref.GetAPIVersion(), ref.GetKind())
		isNamespaced, err := dynamic.IsNamespaced(h.mapper, gvk)
		if err != nil {
			return nil, fmt.Errorf("getting REST mapping for %s: %w", gvk.String(), err)
		}
		if !isNamespaced {
			ref.SetNamespace("")
		} else if ref.GetNamespace() == "" {
			// A namespaced child rendered without an explicit metadata.namespace inherits the
			// composition's (helm release) namespace. Persist that here so the #74 child-health
			// rollup can GET it namespaced: childHealth (childhealth.go) issues a CLUSTER-SCOPED
			// GET when the stored namespace is empty, which 404s for a namespaced resource -> the
			// child is counted childConverging -> the parent wedges Ready=False forever even though
			// the child is healthy. Observed on krateo-observability, whose chart omits
			// metadata.namespace on its secrets/configmaps/services/deployment, so it never went
			// Ready and its dependent (clickhouse-mcp-server) was never emitted by the umbrella.
			ref.SetNamespace(defaultNamespace)
		}

		// Store the managed ref as a JSON-native map, NOT the typed ManagedResource struct.
		// mg.Object["status"] is deep-copied by runtime.DeepCopyJSONValue on other reconcile
		// paths (e.g. the observe/converter path), which panics on any non-JSON type with
		// "cannot deep copy composition.ManagedResource". ToUnstructured honours the struct's
		// json tags, so the serialized status shape is identical. (status_update.go worked
		// around the symptom on the update path only; this fixes the source.)
		u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&ManagedResource{
			APIVersion: ref.GetAPIVersion(),
			Resource:   gvr.Resource,
			Name:       ref.GetName(),
			Namespace:  ref.GetNamespace(),
			Path:       managedPath(gvr, isNamespaced, ref.GetNamespace(), ref.GetName()),
		})
		if err != nil {
			return nil, fmt.Errorf("converting managed resource %s to unstructured: %w", ref.GetName(), err)
		}
		managed = append(managed, u)
	}

	return managed, nil
}

// logManagedSetChange emits one Info line when status.managed actually changed, naming what was
// added and removed.
//
// #268. Nothing at default verbosity recorded that the inventory was rewritten. The only line
// near this write is `log.Debug("Composition values updated.")` at composition.go:992, and the cdc
// runs at Info unless --debug is passed — so it is never emitted in production. That cost a real
// misdiagnosis: a peer investigating #261 was told to grep the cdc logs for that string to
// establish whether Update had run, and their counter returned 0 on a composition that had
// demonstrably just healed via Update. They caught it only because the arithmetic contradicted the
// instrument. Their framing: "a blind instrument reporting zero churn is indistinguishable from
// genuinely zero churn."
//
// The event is deliberately narrower than "Update finished", which unstructured-runtime already
// logs as "Successfully requested update of external resource". What nothing reported is that the
// RECORDED SET CHANGED — which is the first question asked about every defect in the
// reports-what-it-recorded-rather-than-what-exists family (#248, #261, #269, #273).
//
// SILENT WHEN UNCHANGED, which is what makes it affordable. Info-level logging on a per-reconcile
// path across 68 controllers is exactly what was trimmed for cost in #175; this fires on a rename,
// a chart bump or a two-phase render catching up, and on nothing else. A composition whose render
// is stable never emits it, however often it reconciles.
func logManagedSetChange(ctx context.Context, previous []any, mg *unstructured.Unstructured) {
	current, _, _ := unstructured.NestedSlice(mg.Object, "status", "managed")

	ids := func(entries []any) map[string]bool {
		out := make(map[string]bool, len(entries))
		for _, e := range entries {
			if ref, ok := e.(map[string]any); ok {
				out[childID(ref)] = true
			}
		}
		return out
	}
	before, after := ids(previous), ids(current)

	var added, removed []string
	for id := range after {
		if !before[id] {
			added = append(added, id)
		}
	}
	for id := range before {
		if !after[id] {
			removed = append(removed, id)
		}
	}
	if len(added) == 0 && len(removed) == 0 {
		return
	}
	// Sorted so two runs over the same change produce the same line: map iteration order would
	// otherwise make an unchanged situation look like it varied, and a log nobody can diff is
	// nearly as useless as no log.
	sort.Strings(added)
	sort.Strings(removed)

	xcontext.Logger(ctx).Info("Composition managed set changed",
		"added", added, "removed", removed, "total", len(current), "previousTotal", len(previous))
}

// managedPath builds the API path published as status.managed[].path.
//
// KEYED ON isNamespaced, NOT on whether the namespace happens to be non-empty. The normalisation in
// populateManagedResources makes those two equivalent today — it forces the namespace empty for a
// cluster-scoped kind and defaults it for a namespaced one — but only as an invariant established
// twenty lines away and not restated at the point of use. Branching on scope keeps the path correct
// by construction if that normalisation is ever moved, reordered or made conditional, which is how
// the namespaced-child-with-no-namespace bug reached status.managed in the first place (#79).
//
// Designed by the marketing session, which traced the same defect in the 1.x line
// (krateoplatformops/composition-dynamic-controller#189, fixed upstream as #188) and found that
// neither line's fix touched this function — both carried the correct-at-a-distance invariant.
//
// EXTRACTED FROM A CLOSURE so the discriminating case is reachable. As a closure inside
// populateManagedResources it could only be exercised through the normalisation, and no input
// distinguished the old branch from the new one: a cluster-scoped ref has its namespace stripped
// before the path is built, so both agreed everywhere. As a function it can be called with
// isNamespaced=false AND a non-empty namespace — the state the old code got wrong and nothing could
// previously test.
func managedPath(gvr schema.GroupVersionResource, isNamespaced bool, namespace, name string) string {
	prefix := "/apis/" + gvr.Group + "/" + gvr.Version
	if len(gvr.Group) == 0 {
		// Core group resources live under /api, not /apis.
		prefix = "/api/" + gvr.Version
	}
	if !isNamespaced {
		return prefix + "/" + gvr.Resource + "/" + name
	}
	return prefix + "/namespaces/" + namespace + "/" + gvr.Resource + "/" + name
}
