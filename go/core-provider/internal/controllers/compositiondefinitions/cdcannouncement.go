package compositiondefinitions

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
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
// The states, for a definition with spec.chart.digest set, per served version's controller:
//
//	no Deployment                                   Creating (unchanged: the existing path)
//	rolling out                                     Creating (unchanged)
//	rollout failed / lost availability              ControllerRolloutFailed / Unavailable (unchanged)
//	scaled to zero (opted in)                       Ready=True/ScaledToZero, KEPT: the gate is not applied
//	rolled out, announcement for this image, with   Available (unchanged)
//	  the capability
//	rolled out, no announcement / another image /   Creating until the grace after the rollout ends
//	  lacks the capability, within the grace        (the cdc announces within seconds of taking the Lease)
//	  ... past the grace                            ChartDigestNotEnforceable (failed)
//	Lease or Deployment read fails                  an error: Ready=Unknown/NotObserved, never "absent"
//
// A definition WITHOUT spec.chart.digest never reads a Lease.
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

// announcementState is the verdict of one served version's controller.
type announcementState struct {
	version string
	cause   string // "": the controller announced the capability for its current image
	message string
}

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

// chartDigestGate is run when the definition would otherwise read Available. It returns the condition
// that replaces it, or nil: the controllers of every served version that renders a pinned chart have
// announced the capability, or nothing about them is judged here (see the states above).
//
// A read that fails is an error, never "absent": the caller returns it and the runtime reports
// Ready=Unknown/NotObserved with the error on Synced, the same as an unreadable controller Deployment.
func (e *external) chartDigestGate(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition,
	gvr schema.GroupVersionResource, placement compositiondefinitionsv1alpha1.ControllerStatus) (*rtv1.Condition, error) {
	if cr.Spec.Chart == nil || cr.Spec.Chart.Digest == "" {
		return nil, nil // no pin, no Lease read
	}
	versions := []string{gvr.Version}
	for _, vi := range cr.Status.Managed.VersionInfo {
		if vi.Version != gvr.Version && vi.Chart != nil && vi.Chart.Digest != "" && !slices.Contains(versions, vi.Version) {
			versions = append(versions, vi.Version) // an older version's controller that renders a pinned chart
		}
	}

	var converging *announcementState
	for _, v := range versions {
		vgvr := gvr
		vgvr.Version = v
		depKey := types.NamespacedName{Namespace: placement.Namespace, Name: placement.Deployment}
		if v != gvr.Version {
			depKey = deploy.ControllerDeploymentKey(placement.Namespace, vgvr)
		}
		var dep appsv1.Deployment
		if err := e.kube.Get(ctx, depKey, &dep); err != nil {
			if apierrors.IsNotFound(err) && v != gvr.Version {
				continue // an older version's controller already retired: nothing renders its chart
			}
			return nil, fmt.Errorf("reading the controller Deployment %s to check its chart-digest announcement: %w", depKey, err)
		}
		replicas := int32(1)
		if dep.Spec.Replicas != nil {
			replicas = *dep.Spec.Replicas
		}
		if replicas == 0 {
			continue // scaled to zero: no controller runs, and its state is kept
		}
		if state, _ := controllerRollout(&dep, replicas); state != rolloutDone {
			continue // the rollout's own reasons speak
		}
		depImage := ""
		if cs := dep.Spec.Template.Spec.Containers; len(cs) > 0 {
			depImage = cs[0].Image
		}

		leaseKey := types.NamespacedName{Namespace: dep.Namespace, Name: templates.ControllerLeaseName(vgvr.Group, vgvr.Version, vgvr.Resource)}
		var got announced
		found := true
		l, err := e.dynamic.Resource(coordinationLeases).Namespace(leaseKey.Namespace).Get(ctx, leaseKey.Name, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			found = false
		case err != nil:
			// A 403 included: the credential that reads the target cannot see the Lease, which says nothing
			// about the controller. Never absent.
			return nil, fmt.Errorf("reading the ownership Lease %s to check the controller's chart-digest announcement: %w", leaseKey, err)
		default:
			got = announcementOf(l)
		}

		cause := judgeAnnouncement(found, got, depImage)
		if cause == "" {
			continue
		}
		msg := announcementMessage(v, leaseKey.String(), depKey.String(), depImage, found, got, cause)
		if !announcementGraceOver(&dep, e.now()) {
			if converging == nil {
				converging = &announcementState{version: v, cause: cause, message: msg}
			}
			continue
		}
		c := cdreason.ChartDigestNotEnforceable.WithMessage(msg)
		return &c, nil
	}
	if converging != nil {
		c := cdreason.Creating.WithMessage("the controller of version " + converging.version + " has rolled out; waiting for it to announce that it enforces spec.chart.digest (" + converging.cause + "): " + converging.message)
		return &c, nil
	}
	return nil, nil
}

// announcementGraceOver: the Deployment's rollout completed longer than announcementGrace ago. Its own
// Progressing condition says when it last changed (LastUpdateTime moves when the rollout completes); a
// Deployment that says nothing is past its grace, so the refusal is never held back by a missing time.
func announcementGraceOver(dep *appsv1.Deployment, now time.Time) bool {
	for _, c := range dep.Status.Conditions {
		if c.Type == appsv1.DeploymentProgressing && !c.LastUpdateTime.IsZero() {
			return now.Sub(c.LastUpdateTime.Time) >= announcementGrace
		}
	}
	return true
}

// applyControllerVerdict sets Ready and ControllerActive from the controller Deployment (the verdict
// Observe has always written), then, for a definition that pins its chart by digest, replaces an
// Available verdict with the gate's refusal (#846). Only Available is replaced: the rollout's reasons
// (Creating, ControllerRolloutFailed, Unavailable) and the scale-to-zero ones are unchanged. A failed
// read of the Deployment or of the Lease is returned, so the runtime reports NotObserved, and is never
// read as "no announcement".
func (e *external) applyControllerVerdict(ctx context.Context, cr *compositiondefinitionsv1alpha1.CompositionDefinition,
	gvr schema.GroupVersionResource, placement compositiondefinitionsv1alpha1.ControllerStatus) error {
	ready, active, ok, readErr := e.controllerConditions(ctx, cr, placement, gvr)
	var refusal *rtv1.Condition
	if readErr == nil && (!ok || ready.Reason == cdreason.Available.Condition().Reason) {
		var err error
		if refusal, err = e.chartDigestGate(ctx, cr, gvr, placement); err != nil {
			return err
		}
	}
	fallback := cdreason.Available.Condition()
	if refusal != nil {
		fallback = *refusal
	}
	return applyControllerConditions(cr, ready, active, ok, readErr, replaceAvailable(refusal), fallback)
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
