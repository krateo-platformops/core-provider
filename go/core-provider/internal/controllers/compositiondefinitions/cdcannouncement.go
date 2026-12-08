package compositiondefinitions

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/core-provider/internal/tools/clusterkube"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/core-provider/internal/tools/objects/templates"
)

// THE CONTROLLER ANNOUNCES WHAT IT CAN DO (#846). A definition that pins its chart by digest
// (spec.chart.digest) is only as pinned as the controller that renders its compositions. A cdc that
// predates the pin reads spec.chart.version and renders by tag without a word, so core-provider must
// not call such a definition Ready. The cdc cannot refuse for itself (the old one does not know the
// field), so each cdc says, on the ownership Lease it already holds for its Kind x version
// (templates.ControllerLeaseName, in the controller's namespace on the cluster it runs), which IMAGE it
// runs and that the image fetches a pinned chart by digest. The keys are a CONTRACT WITH the cdc
// (internal/announce): the modules cannot share a declaration, so each pins the literals in a test.
//
// IT DESCRIBES THE IMAGE, NOT LIVENESS. Nothing in it expires: a controller scaled to zero keeps its
// announcement and its state, and core-provider never reads the Lease's renewTime for this. What it
// compares is the announced image with the image of the controller Deployment's CURRENT template, so an
// announcement left behind by an earlier image is recognised as not being this one's.
//
// THE STOP (Diego, 2026-12-07: fail closed). A cdc that does not announce the capability would go on
// installing by version, so a Ready condition alone is not enough: core-provider holds that version's
// controller at 0 replicas, and holds it there until the Deployment's template carries an image that
// announces chart-digest. Observe only reads; Update writes (reconcileDigestHold, before anything that can
// fail on the chart), through the Deployment client of the cluster the controller runs on, so a remote
// target's Deployment is held on the spoke. The hold is recorded on the Deployment itself
// (deploy.DigestHoldAnnotation = the image it was decided for), so it survives a restart of core-provider
// and a re-apply (deploy.keepDigestHold keeps replicas 0 for that image).
//
// NO DEADLOCK, NO FLAP. The judgement is made only on a Deployment that is rolled out for its CURRENT
// template and past a grace after that (the later of Progressing and Available last changing), so a capable
// image always gets to start, take the Lease and announce before anything is judged. A held Deployment is
// released when its template changes (the apply that rolls a new image renders the chart's replicas and drops
// the annotation) or when the pin is removed. Each image is judged once: held for image X means only X; the
// next image restarts at "rolling out". Nothing in the hold depends on time, so a held controller stays held
// across restarts and idle time, and a pass that finds the hold in place writes nothing.
//
// The states, for a definition with spec.chart.digest set, per served version's controller (replicas in
// brackets):
//
//	no Deployment                                   Creating (unchanged: the existing path)
//	rolling out                                     Creating (unchanged) [chart]
//	rollout failed / lost availability              ControllerRolloutFailed / Unavailable (unchanged)
//	scaled to zero by scale-to-zero (no hold)       Ready=True/ScaledToZero, KEPT: not judged [0]
//	rolled out, announcement for this image, with   Available [chart]
//	  the capability
//	rolled out, not announced, inside the grace     Creating until the grace ends [chart]
//	rolled out, not announced / another image /     ChartDigestNotEnforceable, then Update holds it [chart -> 0]
//	  lacks the capability, past the grace
//	held for this image                             ChartDigestNotEnforceable "stopped" [0]
//	held, the template carries another image,       Creating "releasing", Update restores the chart's
//	  or the pin was removed, or it announced         replicas, then the rollout reads as any other [0 -> chart]
//	Lease or Deployment read fails                  an error: Ready=Unknown/NotObserved, never "absent"
//
// A pool never serves a pinned definition (poolOf): the stop would stop the others. A definition WITHOUT
// spec.chart.digest never reads a Lease.
const (
	// announcementImageKey etc. are the keys internal/announce writes.
	announcementImageKey        = "core.krateo.io/cdc-image"
	announcementBuildKey        = "core.krateo.io/cdc-build"
	announcementCapabilitiesKey = "core.krateo.io/cdc-capabilities"

	// capabilityChartDigest: the announcing image fetches a chart pinned by spec.chart.digest by digest
	// only, and renders nothing from a digest it cannot honour.
	capabilityChartDigest = "chart-digest"

	// announcementGrace is how long after a rollout completes the announcement may still be missing
	// before it is a refusal. The new pod must take the Lease from the old one (a lease duration, 15s by
	// default, longer with cdc.ownershipLease) and announces on its next tick (10s).
	announcementGrace = 3 * time.Minute

	// the announcement's causes, as the message says them.
	causeAbsent       = "absent"
	causeAnotherImage = "another image"
	causeNoCapability = "lacks the chart-digest capability"
)

// announcedBy reads what the Lease carries.
type announced struct {
	image, build string
	capabilities []string
	any          bool
}

func announcementOf(l metav1.Object) announced {
	a := l.GetAnnotations()
	out := announced{image: a[announcementImageKey], build: a[announcementBuildKey]}
	for _, c := range strings.Split(a[announcementCapabilitiesKey], ",") {
		if c = strings.TrimSpace(c); c != "" {
			out.capabilities = append(out.capabilities, c)
		}
	}
	out.any = out.image != "" || out.build != "" || len(out.capabilities) > 0
	return out
}

// judgeAnnouncement says whether the controller whose Deployment runs depImage has announced the
// capability, and if not why. found is whether the Lease exists.
func judgeAnnouncement(found bool, got announced, depImage string) (cause string) {
	switch {
	case !found || !got.any:
		return causeAbsent
	case got.image != depImage:
		return causeAnotherImage
	case !slices.Contains(got.capabilities, capabilityChartDigest):
		return causeNoCapability
	}
	return ""
}

// announcementMessage names the version, the cause and the controller build and image seen, so the
// condition alone explains the refusal. It holds nothing that changes while the state does (no time).
func announcementMessage(version, leaseKey, depKey, depImage string, found bool, got announced, cause string) string {
	seen := "no announcement"
	if found && got.any {
		seen = fmt.Sprintf("announced build %q on image %q with capabilities [%s]", got.build, got.image, strings.Join(got.capabilities, ","))
	} else if !found {
		seen = "no Lease"
	}
	return fmt.Sprintf("spec.chart.digest cannot be enforced by the controller of version %s (Deployment %s, image %q): %s: the ownership Lease %s has %s. "+
		"A controller that does not announce %q would render the chart by version and ignore the digest",
		version, depKey, depImage, cause, leaseKey, seen, capabilityChartDigest)
}

// pinsChartDigest: the definition pins its chart by digest.
func pinsChartDigest(cr *compositiondefinitionsv1alpha1.CompositionDefinition) bool {
	return cr.Spec.Chart != nil && cr.Spec.Chart.Digest != ""
}

// digestState is what one served version's controller needs, judged from its Deployment and its Lease.
type digestState int

const (
	// digestConverging: rolled out, not announced yet, inside the grace. Creating; nothing is written.
	digestConverging digestState = iota + 1
	// digestRefused: running, past the grace, and the announcement is absent / for another image / without the
	// capability. The controller is stopped (Update holds it at zero).
	digestRefused
	// digestHeld: stopped for this image (0 replicas and the hold annotation for the template's image).
	digestHeld
	// digestStale: at zero with a hold that no longer applies: the template carries another image, the pin is
	// gone, or the image announced after all. The controller is released (scaled back to the chart's replicas).
	digestStale
)

// digestVerdict is the verdict of one served version's controller.
type digestVerdict struct {
	version string
	gvr     schema.GroupVersionResource
	depKey  types.NamespacedName
	image   string
	state   digestState
	cause   string
	message string
}

// digestVerdicts judges the controllers of the definition's versions that render a pinned chart: the
// current version's (always read, so a hold left behind by a pin that was removed is found and released)
// and every older served version recorded with a digest, current pin set or not. A Lease is read iff some
// version the definition serves carries a digest (spec.chart.digest or a versionInfo[].chart.digest); a
// definition with none anywhere reads only Deployments.
//
// A read that fails is an error, never "absent": the caller returns it and the runtime reports
// Ready=Unknown/NotObserved with the error on Synced, the same as an unreadable controller Deployment.
func (e *external) digestVerdicts(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition,
	gvr schema.GroupVersionResource, placement compositiondefinitionsv1alpha1.ControllerStatus) ([]digestVerdict, error) {
	type target struct {
		version string
		pinned  bool
	}
	targets := []target{{gvr.Version, pinsChartDigest(cr)}}
	// Every older served version recorded with a digest is judged whether or not the current pin is still set:
	// removing the current pin does not unpin the older versions, whose controllers still render them.
	for _, vi := range cr.Status.Managed.VersionInfo {
		if vi.Version != gvr.Version && vi.Chart != nil && vi.Chart.Digest != "" && !slices.ContainsFunc(targets, func(t target) bool { return t.version == vi.Version }) {
			targets = append(targets, target{vi.Version, true}) // an older version's controller that renders a pinned chart
		}
	}

	var out []digestVerdict
	for _, t := range targets {
		vgvr := gvr
		vgvr.Version = t.version
		depKey := types.NamespacedName{Namespace: placement.Namespace, Name: placement.Deployment}
		if t.version != gvr.Version {
			depKey = deploy.ControllerDeploymentKey(placement.Namespace, vgvr)
		}
		var dep appsv1.Deployment
		if err := e.kube.Get(ctx, depKey, &dep); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("reading the controller Deployment %s to check its chart-digest announcement: %w", depKey, err)
		}
		replicas := int32(1)
		if dep.Spec.Replicas != nil {
			replicas = *dep.Spec.Replicas
		}
		depImage := ""
		if cs := dep.Spec.Template.Spec.Containers; len(cs) > 0 {
			depImage = cs[0].Image
		}
		held := dep.GetAnnotations()[deploy.DigestHoldAnnotation]
		v := digestVerdict{version: t.version, gvr: vgvr, depKey: depKey, image: depImage}

		if replicas == 0 {
			switch {
			case held == "":
				continue // scaled to zero by its owner (scale-to-zero): its state is kept, no controller runs
			case !t.pinned || held != depImage:
				v.state = digestStale
				out = append(out, v)
				continue
			}
			// Held for this image: read the Lease only to say why, and release if it announced after all.
			cause, msg, err := e.judgeLease(ctx, t.version, depKey, dep.Namespace, depImage, vgvr, "the controller is stopped (0 replicas) until the Deployment runs an image that announces it")
			if err != nil {
				return nil, err
			}
			if cause == "" {
				v.state = digestStale
			} else {
				v.state, v.cause, v.message = digestHeld, cause, msg
			}
			out = append(out, v)
			continue
		}
		if !t.pinned {
			continue
		}
		if state, _ := controllerRollout(&dep, replicas); state != rolloutDone {
			continue // the rollout's own reasons speak
		}
		cause, msg, err := e.judgeLease(ctx, t.version, depKey, dep.Namespace, depImage, vgvr, "the controller is being stopped (held at 0 replicas)")
		if err != nil {
			return nil, err
		}
		if cause == "" {
			continue
		}
		v.cause = cause
		if announcementGraceOver(&dep, e.now()) {
			v.state, v.message = digestRefused, msg
		} else {
			v.state = digestConverging
			v.message = "the controller of version " + t.version + " has rolled out; waiting for it to announce that it enforces spec.chart.digest (" + cause + "): " + msg
		}
		out = append(out, v)
	}
	return out, nil
}

// judgeLease reads the ownership Lease of a version's controller and judges its announcement against the
// image the Deployment runs. A failed read, a 403 included, is an error: it says nothing about the controller.
func (e *external) judgeLease(ctx context.Context, version string, depKey types.NamespacedName, namespace, depImage string,
	vgvr schema.GroupVersionResource, stop string) (cause, message string, err error) {
	leaseKey := types.NamespacedName{Namespace: namespace, Name: templates.ControllerLeaseName(vgvr.Group, vgvr.Version, vgvr.Resource)}
	var got announced
	found := true
	l, gerr := e.dynamic.Resource(coordinationLeases).Namespace(leaseKey.Namespace).Get(ctx, leaseKey.Name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(gerr):
		found = false
	case gerr != nil:
		return "", "", fmt.Errorf("reading the ownership Lease %s to check the controller's chart-digest announcement: %w", leaseKey, gerr)
	default:
		got = announcementOf(l)
	}
	cause = judgeAnnouncement(found, got, depImage)
	if cause == "" {
		return "", "", nil
	}
	return cause, announcementMessage(version, leaseKey.String(), depKey.String(), depImage, found, got, cause) + "; " + stop, nil
}

// chartDigestGate is the condition the verdicts put on Ready, or nil when they say nothing. overrides is
// true when the condition replaces ANY controller verdict (a held controller has 0 replicas, which the
// replica logic alone would call ScaledToZeroUndeclared); otherwise it replaces only Available.
// write says an Update has a stop or a release to perform. active, when set, is the ControllerActive the
// stopped or releasing controller reads (stoppedActive): the replica logic alone would say "not opted into
// scale-to-zero" (or "idle, wakes on the first"), a second and false cause beside the one on Ready.
func (e *external) chartDigestGate(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition,
	gvr schema.GroupVersionResource, placement compositiondefinitionsv1alpha1.ControllerStatus) (cond *rtv1.Condition, overrides, write bool, active *rtv1.Condition, err error) {
	vs, err := e.digestVerdicts(ctx, cr, gvr, placement)
	if err != nil {
		return nil, false, false, nil, err
	}
	var converging, stale *digestVerdict
	for i := range vs {
		v := &vs[i]
		switch v.state {
		case digestRefused, digestHeld:
			c := cdreason.ChartDigestNotEnforceable.WithMessage(v.message)
			if v.state == digestHeld {
				a := stoppedActive(false)
				return &c, true, anyNeedsWrite(vs), &a, nil
			}
			return &c, true, anyNeedsWrite(vs), nil, nil
		case digestStale:
			if stale == nil {
				stale = v
			}
		case digestConverging:
			if converging == nil {
				converging = v
			}
		}
	}
	write = anyNeedsWrite(vs)
	switch {
	case stale != nil:
		c := cdreason.Creating.WithMessage("the controller of version " + stale.version + " was held at 0 replicas because its image could not enforce spec.chart.digest; releasing it")
		a := stoppedActive(true)
		return &c, true, write, &a, nil
	case converging != nil:
		c := cdreason.Creating.WithMessage(converging.message)
		return &c, false, write, nil, nil
	}
	return nil, false, write, nil, nil
}

// stoppedActive is ControllerActive for a controller core-provider holds at 0 replicas (or is releasing from
// that hold). Held: ControllerActive=False/ChartDigestNotEnforceable, the reason word Ready carries, so a
// consumer joins the two conditions on it (a held controller that opted into scale-to-zero reads the same:
// the replica logic would say "idle"). Releasing keeps False/Unavailable, for the one pass in which the
// hold is gone and the replicas are not yet declared (the next pass reads True/Running). The message
// points at Ready for the one cause.
func stoppedActive(releasing bool) rtv1.Condition {
	if releasing {
		return cdreason.ControllerUnavailable.WithMessage("the controller is at 0 replicas and is being released by core-provider after it was held for spec.chart.digest; it restarts on the chart's replicas (the one cause is on Ready)")
	}
	return cdreason.ControllerChartDigestNotEnforceable.WithMessage("the controller is stopped by core-provider (0 replicas) because its image cannot enforce spec.chart.digest; the one cause is on Ready: ChartDigestNotEnforceable")
}

func anyNeedsWrite(vs []digestVerdict) bool {
	for _, v := range vs {
		if v.state == digestRefused || v.state == digestStale {
			return true
		}
	}
	return false
}

// reconcileDigestHold is Update's stop and release (Observe only reads): every controller judged refused is
// held at 0 replicas with the hold annotation naming its image, and every stale hold is released to the
// chart's replicas. It runs BEFORE anything in Update that could fail on the chart, so a pin that cannot be
// fetched never keeps a controller that cannot enforce it running. The write names the image it judged and is
// skipped when the Deployment's template moved on meanwhile: the new image gets its own judgement.
func (e *external) reconcileDigestHold(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition,
	gvr schema.GroupVersionResource, placement compositiondefinitionsv1alpha1.ControllerStatus) error {
	vs, err := e.digestVerdicts(ctx, cr, gvr, placement)
	if err != nil {
		return err
	}
	for _, v := range vs {
		switch v.state {
		case digestRefused:
			if err := e.setDigestHold(ctx, v, true); err != nil {
				return err
			}
		case digestStale:
			if err := e.setDigestHold(ctx, v, false); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *external) setDigestHold(ctx context.Context, v digestVerdict, hold bool) error {
	var dep appsv1.Deployment
	if err := e.kube.Get(ctx, v.depKey, &dep); err != nil {
		return client.IgnoreNotFound(err)
	}
	image := ""
	if cs := dep.Spec.Template.Spec.Containers; len(cs) > 0 {
		image = cs[0].Image
	}
	if image != v.image {
		return nil
	}
	if hold {
		zero := int32(0)
		dep.Spec.Replicas = &zero
		if dep.Annotations == nil {
			dep.Annotations = map[string]string{}
		}
		dep.Annotations[deploy.DigestHoldAnnotation] = image
		return e.kube.Update(ctx, &dep)
	}
	n, err := e.wakeReplicas(v.gvr)
	if err != nil {
		return err
	}
	dep.Spec.Replicas = &n
	delete(dep.Annotations, deploy.DigestHoldAnnotation)
	return e.kube.Update(ctx, &dep)
}

// announcementGraceOver: the controller has been up longer than announcementGrace. The Deployment's own
// Progressing condition says when a rollout last changed (LastUpdateTime moves when it completes) and its
// Available condition when it last became available (which a controller woken from zero also moves), so the
// grace runs from the later of the two. A Deployment that says neither is past its grace, so the stop is
// never held back by a missing time.
func announcementGraceOver(dep *appsv1.Deployment, now time.Time) bool {
	var since time.Time
	for _, c := range dep.Status.Conditions {
		switch {
		case c.Type == appsv1.DeploymentProgressing && !c.LastUpdateTime.IsZero() && c.LastUpdateTime.Time.After(since):
			since = c.LastUpdateTime.Time
		case c.Type == appsv1.DeploymentAvailable && c.Status == corev1.ConditionTrue && !c.LastTransitionTime.IsZero() && c.LastTransitionTime.Time.After(since):
			since = c.LastTransitionTime.Time
		}
	}
	return since.IsZero() || now.Sub(since) >= announcementGrace
}

// applyControllerVerdict sets Ready and ControllerActive from the controller Deployment (the verdict
// Observe has always written), then applies the chart-digest gate (#846): a stopped or being-stopped
// controller replaces whatever the replicas said, and a rolled-out one that has not announced replaces
// Available only. A failed read of the Deployment or of the Lease is returned, so the runtime reports
// NotObserved, and is never read as "no announcement". write is true when Update has a stop or a release
// to perform, which Observe reports as drift.
func (e *external) applyControllerVerdict(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition,
	gvr schema.GroupVersionResource, placement compositiondefinitionsv1alpha1.ControllerStatus) (write bool, err error) {
	ready, active, ok, readErr := e.controllerConditions(ctx, cr, placement, gvr)
	var refusal, stopped *rtv1.Condition
	var overrides bool
	if readErr == nil {
		if refusal, overrides, write, stopped, err = e.chartDigestGate(ctx, cr, gvr, placement); err != nil {
			return false, err
		}
		if stopped != nil && ok {
			active = *stopped
		}
	}
	fallback := cdreason.Available.Condition()
	if refusal != nil {
		fallback = *refusal
	}
	asReady := replaceAvailable(refusal)
	if overrides && refusal != nil {
		asReady = func(rtv1.Condition) rtv1.Condition { return *refusal }
	}
	if err := applyControllerConditions(cr, ready, active, ok, readErr, asReady, fallback); err != nil {
		return false, err
	}
	notePoolIgnored(cr)
	return write, nil
}

var coordinationLeases = schema.GroupVersionResource{Group: "coordination.k8s.io", Version: "v1", Resource: "leases"}

// replaceAvailable is the asReady function for applyControllerConditions: it swaps an Available
// verdict for the gate's refusal, and leaves every other verdict (Creating, ScaledToZero, failed ones)
// as it is.
func replaceAvailable(refusal *rtv1.Condition) func(rtv1.Condition) rtv1.Condition {
	return func(c rtv1.Condition) rtv1.Condition {
		if refusal != nil && c.Reason == cdreason.Available.Condition().Reason {
			return *refusal
		}
		return c
	}
}

// wakeReplicas is the replica count a released controller is restored to: the injected chartReplicas, or the
// chart cdc.replicaCount as the shipped Deployment template renders it (the source scale-to-zero wakes to).
func (e *external) wakeReplicas(gvr schema.GroupVersionResource) (int32, error) {
	if e.chartReplicas != nil {
		return e.chartReplicas(gvr)
	}
	return deploy.ChartControllerReplicas(CDCtemplateDeploymentPath, gvr)
}

// FOLLOWERS (Diego, 2026-12-07: refuse, do not stop). A follower (controllerowner.go) shares the controller
// its older owner runs, and that controller renders EACH composition from the definition the composition names,
// so a follower's pin is enforced by a controller whose stop is decided on the OWNER's pin. Hence:
//
//	follower not pinned                          unaffected: its Ready is the shared controller's, as before
//	follower pinned, owner not pinned            Ready=False/ChartDigestNotEnforceable, naming the owner and "no digest"
//	follower pinned, owner pinned, digests differ  the same, naming the owner's digest
//	follower pinned, owner pinned, digests equal   the OWNER's verdict, reported on the follower (same reason, cause, hold)
//
// The shared controller is never stopped on a follower's account: only the owner's own Update holds it, and only
// for the owner's pin. When the owner is deleted and the follower becomes the owner, it is judged as an owner.
func (e *external) followerDigestGate(ctx context.Context, cr, owner *compositiondefinitionsv1alpha1.CompositionDefinition,
	gvr schema.GroupVersionResource, placement compositiondefinitionsv1alpha1.ControllerStatus) (cond *rtv1.Condition, overrides bool, active *rtv1.Condition, err error) {
	if !pinsChartDigest(cr) {
		return nil, false, nil, nil
	}
	if cr.Spec.Chart.Digest != ownerDigest(owner) {
		// the shared controller keeps running for its owner: ControllerActive is the controller's, unchanged
		c := cdreason.ChartDigestNotEnforceable.WithMessage(followerDigestMessage(cr, owner))
		return &c, true, nil, nil
	}
	cond, overrides, _, active, err = e.chartDigestGate(ctx, owner, gvr, placement)
	return cond, overrides, active, err
}

func ownerDigest(owner *compositiondefinitionsv1alpha1.CompositionDefinition) string {
	if owner.Spec.Chart == nil {
		return ""
	}
	return owner.Spec.Chart.Digest
}

func followerDigestMessage(cr, owner *compositiondefinitionsv1alpha1.CompositionDefinition) string {
	enforces := "no digest"
	if d := ownerDigest(owner); d != "" {
		enforces = "digest " + d
	}
	return fmt.Sprintf("spec.chart.digest %s cannot be enforced: this definition shares its composition controller with %s/%s, which pins %s, "+
		"and the shared controller is stopped only for its owner's pin, never on a follower's account. Make the two digests equal, or remove this one",
		cr.Spec.Chart.Digest, owner.Namespace, owner.Name, enforces)
}

// poolIgnoredNote is what a pinned definition's Ready says when it names a pool: the pin takes it out of the pool
// (poolOf), and this says so on its status instead of leaving the setting silently unused. "" when there is
// nothing to say.
func poolIgnoredNote(cr *compositiondefinitionsv1alpha1.CompositionDefinition) string {
	if !pinsChartDigest(cr) || cr.Spec.Controller == nil || cr.Spec.Controller.Pool == nil || clusterkube.IsRemote(cr.Spec.Deploy) {
		return ""
	}
	return fmt.Sprintf("spec.controller.pool %q is ignored while spec.chart.digest is set: this definition runs a dedicated controller, not the pool's", *cr.Spec.Controller.Pool)
}

// notePoolIgnored appends poolIgnoredNote to Ready's message, once.
func notePoolIgnored(cr *compositiondefinitionsv1alpha1.CompositionDefinition) {
	note := poolIgnoredNote(cr)
	if note == "" {
		return
	}
	c := cr.GetCondition(rtv1.TypeReady)
	if c.Type == "" || strings.Contains(c.Message, note) {
		return
	}
	if c.Message == "" {
		c.Message = note
	} else {
		c.Message += "; " + note
	}
	cr.SetConditions(c)
}
