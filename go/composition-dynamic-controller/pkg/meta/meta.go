package meta

import (
	"fmt"
	"time"

	"github.com/krateo-platformops/plumbing/labels"
	"github.com/krateo-platformops/unstructured-runtime/pkg/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/rand"
)

const (
	// Composition label keys re-exported from plumbing/labels — the single shared source of truth with
	// core-provider (compile-time identical, no cross-repo drift). If they disagreed, owner-scoped
	// version migration would silently select nothing and orphan composition instances.
	CompositionDefinitionNameLabel      = labels.CompositionDefinitionNameLabel
	CompositionDefinitionNamespaceLabel = labels.CompositionDefinitionNamespaceLabel
	CompositionDefinitionGroupLabel     = labels.CompositionDefinitionGroupLabel
	CompositionDefinitionVersionLabel   = labels.CompositionDefinitionVersionLabel
	CompositionDefinitionResourceLabel  = labels.CompositionDefinitionResourceLabel
	CompositionVersionLabel             = labels.CompositionVersionLabel

	// ReleaseNameLabel is the label used to identify the release name of a Helm chart that can be different from the name of the resource.
	ReleaseNameLabel = "krateo.io/release-name"

	// AnnotationKeyReconciliationGracefullyPaused is the key in the annotations map
	// that indicates whether the reconciliation of the resource is gracefully paused.
	AnnotationKeyReconciliationGracefullyPaused = "krateo.io/gracefully-paused"

	// AnnotationKeyReconciliationGracefullyPausedTime is the key in the annotations map
	// that indicates the time when the reconciliation was gracefully paused.
	// This is used to track how long the resource has been paused.
	AnnotationKeyReconciliationGracefullyPausedTime = "krateo.io/gracefully-paused-time"

	// AnnotationKeyReconcileRequestedAt on a composition asks its controller to reconcile now (#964). Set it
	// to a NEW value: an opaque token, an RFC3339 timestamp recommended; an unchanged value requests nothing.
	// The pass that handles it echoes the token it READ, from the object that pass fetched and never a
	// re-read, in status.lastReconcileRequest, and that pass's write time in status.lastReconcileRequestTime,
	// both inside the pass's own status write (so the request adds no write). The echo says "a pass ran with
	// this request", not "the pass succeeded": the outcome is in Ready and Synced. A paused or deleting
	// composition runs no such pass and echoes nothing. The edit is watched (manager.watchedAnnotations), so
	// it reaches the reconciler at once rather than at the next resync.
	AnnotationKeyReconcileRequestedAt = "krateo.io/reconcile-requested-at"

	// AnnotationKeyOriginVersion records the served version this composition was FIRST
	// reconciled at, in the CR's own version form ("v1-8-70").
	//
	// It exists because nothing else on the object survives a chart-version bump to say where
	// the object came from (#168). The apiVersion is whatever the CRD serves NOW — core-provider
	// re-points the composition CRD to a single served version, so a CR written at v1-8-70 reads
	// back as v1-8-71 after the bump — and krateo.io/composition-version is deliberately
	// re-stamped on every write by the version MutatingAdmissionPolicy, which is what makes it
	// useless as an origin.
	//
	// Written ONCE and never updated (see SetOriginVersion): its whole value is that it does not
	// move when everything else does. An annotation rather than a label because nothing selects
	// on it and it must not widen any informer's selector.
	AnnotationKeyOriginVersion = "krateo.io/composition-origin-version"

	// AnnotationKeyTeardown on a composition's managed CHILD changes when it is deleted at teardown
	// (core-provider#482). Set to TeardownWithRelease, the child is not pre-deleted before helm
	// uninstall (#108's drain): helm deletes it with the release, AFTER the release's pre-delete
	// hooks. For a child the hooks still need, such as an ExternalSecret whose target Secret a
	// pre-delete Job reads. Any other value is ignored.
	AnnotationKeyTeardown = "krateo.io/teardown"
	// AnnotationKeyProgressDeadlineSeconds on a managed StatefulSet, DaemonSet or ReplicaSet sets how long
	// its rollout may make NO progress before the composition reads it as failed (core-provider#498),
	// mirroring a Deployment's spec.progressDeadlineSeconds. A positive integer; anything else is ignored
	// and the default (600s) applies. It has no effect on a Deployment, which has its own field.
	AnnotationKeyProgressDeadlineSeconds = "krateo.io/progress-deadline-seconds"
	// AnnotationKeyHooksUnverified on a composition says the hooks of an interrupted or failed helm
	// operation may not have run (core-provider#563): a release stuck pending with no deployed revision
	// before it (a first install, rev 1) was rolled back to itself, which clears the lock and keeps what
	// the operation created, but runs only rollback hooks; or (#636) a first install that failed was
	// upgraded instead of installed again, because AnnotationKeyInterruptedInstallRecovery is set or the
	// management policy withholds create. The value is when it was set (RFC 3339).
	// While present, Ready reads False/HooksMayNotHaveRun. Cleared by a human who has verified the
	// hooks' effects, or by the next successful helm upgrade, which runs its hooks; not by the upgrade
	// it was set for.
	AnnotationKeyHooksUnverified = "krateo.io/hooks-unverified"
	// AnnotationKeyInterruptedInstallRecovery is the kill switch for the automatic retry of an interrupted
	// (core-provider#629) or failed (#636) FIRST install. Set on the CompositionDefinition (it applies to all
	// its compositions) or on one composition, with the value InterruptedInstallRecoveryManual, it keeps the
	// human gate (Ready=False/HooksMayNotHaveRun) for a chart whose install hooks are not safe to run twice.
	// ANY value keeps the gate: an unrecognised value is read as manual, never as permission.
	AnnotationKeyInterruptedInstallRecovery = "krateo.io/interrupted-install-recovery"
	// InterruptedInstallRecoveryManual is AnnotationKeyInterruptedInstallRecovery's documented value.
	InterruptedInstallRecoveryManual = "manual"
	// AnnotationKeyInterruptedInstallReinstalls counts the automatic retries of an INTERRUPTED first install
	// (core-provider#629; the name is from when they were reinstalls), so a release interrupted again and
	// again falls back to the human gate after a few attempts instead of looping. Written before each
	// attempt; removed once the release reaches a deployed revision.
	AnnotationKeyInterruptedInstallReinstalls = "krateo.io/interrupted-install-reinstalls"
	// AnnotationKeyReleaseNeverDeployed on a composition vouches for the revisions of its helm release
	// up to the one it names: none was ever deployed (core-provider#636). Written by this controller while
	// the release history proved it, before a retry that can prune that history; removed once a revision
	// is deployed. The value is JSON (composition UID, release, revision); anything else vouches for nothing.
	AnnotationKeyReleaseNeverDeployed = "krateo.io/release-never-deployed"
	// TeardownWithRelease is AnnotationKeyTeardown's one recognised value.
	TeardownWithRelease = "with-release"

	// AnnotationKeyHelmReleaseName is helm's own ownership annotation, present on any object helm
	// created or adopted. On a composition it means the composition was rendered as a child of
	// ANOTHER release — the umbrella or a parent composition — rather than created directly.
	AnnotationKeyHelmReleaseName = "meta.helm.sh/release-name"
	// AnnotationKeyHelmReleaseNamespace is the namespace of that release.
	AnnotationKeyHelmReleaseNamespace = "meta.helm.sh/release-namespace"

	// ParentCompositionNameLabel names the composition that RENDERED this one, stamped by the helm
	// post-renderer on every child manifest (plumbing/helm/utils, LabelsPostRender.Run). Its
	// presence means this object has a parent composition; its absence means nothing renders it.
	//
	// Distinct from CompositionDefinitionNameLabel, which names the owning CompositionDefinition
	// and is present on EVERY composition. This one is about having a parent, not a definition.
	ParentCompositionNameLabel = "krateo.io/composition-name"
)

// IsParentRendered reports whether this composition is rendered by something else — a parent helm
// release (the umbrella) or a parent composition — as opposed to standing alone.
//
// It matters at teardown (#199). A parent-rendered composition is DELETED AND RECREATED when its
// chart version is bumped: the parent re-renders its children at the new GVK, so helm removes the
// old-GVK object and creates a new one. That delete is a handover, not a teardown. A standalone
// composition has nothing to re-render it, so a chart bump re-points its CRD underneath the object
// it already has (verified on krateo-057: the Installer composition created 2026-08-24, generation
// 374, same uid across many versions). It is therefore never deleted by a bump, and every delete it
// does receive — a user removing it, or core-provider tearing down its CompositionDefinition —
// genuinely wants the release uninstalled.
//
// Two independent signals, and EITHER one being present means parent-rendered. Measured on all 83
// compositions of krateo-057 they agree exactly (59 parent-rendered, 24 standalone, empty symmetric
// difference, confirmed in both directions by a second session).
//
// The disjunction is LOAD-BEARING, not belt-and-braces, and each half covers a real shape:
//
//   - helm annotation present, label absent: a plain Helm chart that itself declares a Composition
//     CR, installed as a component rather than rendered by a parent composition. Helm stamps
//     release-name on everything it renders; nothing stamps the parent-composition label, because
//     there is no parent composition. True is CORRECT here — that chart does re-render it on a
//     bump. An AND would call this standalone and uninstall it mid-bump, which is #168's
//     destruction recreated somewhere new.
//
//   - label present, helm annotation absent: a composition child that was hand-applied, re-applied
//     from a dumped manifest, or restored from a backup that dropped Helm's ownership metadata.
//     The label lives in the object's own metadata and survives; the annotation does not. True is
//     WRONG here — nothing will recreate it, so its delete really is a teardown — but it is wrong
//     in the chosen direction: the release is ORPHANED rather than DESTROYED. An orphan can be
//     adopted or cleaned up by hand; a destroyed release and its children cannot. Recorded as a
//     deliberate trade rather than left to be discovered as a gap, and note that hand-applying a
//     chart's CRs is a known way to strip exactly that annotation.
//
// One precision note. This reads ParentCompositionNameLabel as a LABEL only, which is where the
// post-renderer writes it. A census that accepts it as a label OR an annotation selects the same
// objects today (nothing carries it as an annotation), so the two agree — but they would diverge if
// anything ever wrote it as an annotation, and the symptom would be a surprise uninstall. The
// measured 24 should therefore not be treated as re-derivable from a looser check.
func IsParentRendered(o metav1.Object) bool {
	if o.GetAnnotations()[AnnotationKeyHelmReleaseName] != "" {
		return true
	}
	return o.GetLabels()[ParentCompositionNameLabel] != ""
}

// GetOriginVersion returns the served version this composition was first reconciled at, or ""
// when the object predates the stamp.
func GetOriginVersion(o metav1.Object) string {
	return o.GetAnnotations()[AnnotationKeyOriginVersion]
}

// SetOriginVersion stamps version as this composition's origin, and is a NO-OP when the stamp is
// already present. Write-once is the entire point: a value that can be rewritten tells you only
// what the CRD serves today, which is the bug it exists to fix. Mirrors SetReleaseName.
//
// It reports whether it changed the object, so the caller can skip a needless write.
func SetOriginVersion(o metav1.Object, version string) bool {
	if version == "" {
		return false
	}
	ann := o.GetAnnotations()
	if _, ok := ann[AnnotationKeyOriginVersion]; ok {
		return false
	}
	if ann == nil {
		ann = make(map[string]string)
	}
	ann[AnnotationKeyOriginVersion] = version
	o.SetAnnotations(ann)
	return true
}

// releaseNameSuffixLen is how many characters of the UID the release-name suffix is built from, and
// therefore how long that suffix is.
//
// rand.SafeEncodeString is length-preserving (it allocates len(input) bytes and writes one per
// rune), so the suffix is exactly this many characters.
//
// THERE USED TO BE A MATCHER SHARING THIS CONSTANT. ReleaseNameCouldBelongTo recognised a name this
// function had produced, by prefix plus suffix length, and #322 used it to decide which existing
// release a recreated composition should adopt. Diego refuted the identity: two compositions can
// share a name in one namespace (different CompositionDefinitions are different CRDs), so the shape
// test cannot tell their releases apart — and the release name can be overridden outright, in which
// case it need not begin with the CR name at all. Adoption now matches the composition identity
// RECORDED in the release's manifest instead; see internal/composition/releaseidentity.go. The
// matcher is deleted rather than left unused, because a name-shaped matcher in this package is an
// invitation to decide something with it.
const releaseNameSuffixLen = 8

// CalculateReleaseName generates a release name for the Helm chart based on the name and UID of the resource.
// If safeReleaseName is false, it will not append a random suffix to the release name, which can lead to collisions but is necessary for certain complex charts that have issues with long release names.
func CalculateReleaseName(o runtime.Object, safeReleaseName bool) string {
	obj := o.(metav1.Object)
	if safeReleaseName {
		uid := obj.GetUID()
		if uid == "" {
			// Generate random string if UID is not set
			return fmt.Sprintf("%s-%s", obj.GetName(), rand.SafeEncodeString(rand.String(releaseNameSuffixLen)))
		}
		hashstr := rand.SafeEncodeString(string(obj.GetUID())[:releaseNameSuffixLen])
		return fmt.Sprintf("%s-%s", obj.GetName(), hashstr)
	}
	return obj.GetName()
}

func GetReleaseName(o metav1.Object) string {
	return o.GetLabels()[ReleaseNameLabel]
}

// Set the release name as a label on the Composition resource.
// Release name will be "name" if the annotation has not been already populated.
func SetReleaseName(o metav1.Object, name string) {
	mglabels := o.GetLabels()
	if mglabels == nil {
		mglabels = make(map[string]string)
	}

	if _, ok := mglabels[ReleaseNameLabel]; !ok {
		mglabels[ReleaseNameLabel] = name
	}
	o.SetLabels(mglabels)
}

type CompositionDefinitionInfo struct {
	Namespace string
	Name      string
	GVR       schema.GroupVersionResource
}

// SetCompositionDefinitionLabels sets the labels for the Composition Definition on the given object.
// It sets the labels for the composition definition name, namespace, group, version, and resource.
// If the labels already exist, they will be updated.
// If the labels do not exist, they will be created.
func SetCompositionDefinitionLabels(o metav1.Object, cdInfo CompositionDefinitionInfo) {
	labels := o.GetLabels()
	if labels == nil {
		labels = make(map[string]string)
	}

	labels[CompositionDefinitionNameLabel] = cdInfo.Name
	labels[CompositionDefinitionNamespaceLabel] = cdInfo.Namespace
	labels[CompositionDefinitionGroupLabel] = cdInfo.GVR.Group
	labels[CompositionDefinitionVersionLabel] = cdInfo.GVR.Version
	labels[CompositionDefinitionResourceLabel] = cdInfo.GVR.Resource

	o.SetLabels(labels)
}

// IsGracefullyPaused returns true if the object has the AnnotationKeyGracefullyPaused
// annotation set to `true`.
func IsGracefullyPaused(o metav1.Object) bool {
	return o.GetAnnotations()[AnnotationKeyReconciliationGracefullyPaused] == "true"
}

func SetGracefullyPausedTime(o metav1.Object, t time.Time) {
	meta.AddAnnotations(o, map[string]string{AnnotationKeyReconciliationGracefullyPausedTime: t.Format(time.RFC3339)})
}

func GetGracefullyPausedTime(o metav1.Object) (time.Time, bool) {
	t, ok := o.GetAnnotations()[AnnotationKeyReconciliationGracefullyPausedTime]
	if !ok {
		return time.Time{}, false
	}
	pausedTime, err := time.Parse(time.RFC3339, t)
	if err != nil {
		return time.Time{}, false
	}
	return pausedTime, true
}
