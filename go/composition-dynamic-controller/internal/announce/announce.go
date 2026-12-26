// Package announce is the cdc's half of core-provider#846: it says, on the controller's own ownership
// Lease, which IMAGE this controller runs and what that image can do, so core-provider can refuse a
// CompositionDefinition that pins its chart by digest (spec.chart.digest) while the controller serving
// it cannot honour the pin. An older cdc renders by version and silently ignores the digest; it cannot
// refuse, so the refusal has to come from core-provider, and it needs a fact only the controller has.
//
// The announcement describes the deployed IMAGE, never liveness: it is three annotations that stay on
// the Lease whether or not the controller is running (a scaled-to-zero controller keeps its
// announcement, and nothing about it expires). core-provider compares Image with the image of the
// controller Deployment's CURRENT template, so an announcement left by an earlier image is recognised
// as not being this one's.
//
// The writer is the holder only: a pod waiting for the Lease (the next pod of a rolling update) must
// not annotate the previous holder's Lease. The write needs the verbs the Lease Role already grants for
// holding it (get and update on this one name, assets/cdc/rbac/lease-role.yaml), so announcing adds no
// RBAC: a controller that may hold its Lease may announce on it, and one that cannot is not
// reconciling at all.
//
// The same write names the owner of the Lease (core-provider#1076): the Role that lets this controller hold it
// (RoleName). core-provider deletes that Role once the controller has stopped, and Kubernetes then removes the
// Lease. The Deployment would be the wrong owner: it is deleted while its pod still finishes its work.
package announce

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// The annotation keys and the capability are a CONTRACT WITH core-provider
// (internal/controllers/compositiondefinitions/cdcannouncement.go): the two modules cannot share a
// declaration, so each pins the literals in a test.
const (
	// AnnotationImage is the controller container image the announcing pod runs, as core-provider
	// rendered it into COMPOSITION_CONTROLLER_IMAGE.
	AnnotationImage = "core.krateo.io/cdc-image"
	// AnnotationBuild is the binary's build version (the one status.writtenBy.version carries).
	AnnotationBuild = "core.krateo.io/cdc-build"
	// AnnotationCapabilities is a comma separated list of what this build can do.
	AnnotationCapabilities = "core.krateo.io/cdc-capabilities"

	// CapabilityChartDigest: this build fetches a chart pinned by spec.chart.digest by digest only, and
	// renders nothing from a digest it cannot honour.
	CapabilityChartDigest = "chart-digest"

	// DefaultInterval is how often the holder re-checks its announcement.
	DefaultInterval = 10 * time.Second
)

// RoleName is the Role that grants a controller its Lease, as core-provider renders it (a CONTRACT with
// assets/cdc/rbac/lease-role.yaml, which also lets the controller read that one Role).
func RoleName(gvr schema.GroupVersionResource) string {
	return gvr.Resource + "-" + gvr.Version + "-lease"
}

var roleGVR = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"}

var leaseGVR = schema.GroupVersionResource{Group: "coordination.k8s.io", Version: "v1", Resource: "leases"}

// Announcement is what one pod announces.
type Announcement struct {
	Image        string
	Build        string
	Capabilities []string
	// Role is the Lease's owner, RoleName; empty sets none.
	Role string
}

// Annotations is the announcement as Lease annotations.
func (a Announcement) Annotations() map[string]string {
	return map[string]string{
		AnnotationImage:        a.Image,
		AnnotationBuild:        a.Build,
		AnnotationCapabilities: strings.Join(a.Capabilities, ","),
	}
}

// Current is the announcement of this binary: image is the image the pod runs, build its version.
func Current(image, build string) Announcement {
	return Announcement{Image: image, Build: build, Capabilities: []string{CapabilityChartDigest}}
}

// Run keeps the announcement on the Lease (namespace, name) while this pod (holder) holds it, until ctx
// ends. A Lease this pod does not hold, or does not exist yet, is waited for. A failed read or write is
// logged and retried at the next tick: announcing is never a reason to stop the controller, and the
// absence of an announcement is what core-provider reports. An empty image announces nothing (a pod
// core-provider did not render cannot say which image it runs), and says so once.
func Run(ctx context.Context, dyn dynamic.Interface, namespace, name, holder string, a Announcement, interval time.Duration, log logging.Logger) {
	if a.Image == "" {
		log.Info("Not announcing the controller image on the ownership Lease: COMPOSITION_CONTROLLER_IMAGE is empty, so a digest-pinned definition will be refused for this controller", "lease", namespace+"/"+name)
		return
	}
	if interval <= 0 {
		interval = DefaultInterval
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := Once(ctx, dyn, namespace, name, holder, a); err != nil {
			log.Info("Cannot announce the controller image on the ownership Lease; retrying", "lease", namespace+"/"+name, "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Once makes one attempt: it reads the Lease and, when this pod holds it and the announcement differs,
// writes it. It returns nil when there is nothing to do (the Lease is absent or held by another pod, or
// already carries the announcement).
func Once(ctx context.Context, dyn dynamic.Interface, namespace, name, holder string, a Announcement) error {
	l, err := dyn.Resource(leaseGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading the Lease: %w", err)
	}
	if h, _, _ := unstructured.NestedString(l.Object, "spec", "holderIdentity"); h != holder {
		return nil
	}
	want := a.Annotations()
	have := l.GetAnnotations()
	same := true
	for k, v := range want {
		if have[k] != v {
			same = false
		}
	}
	// Without the owner the announcement is still made: what cannot be read is reported at the end.
	owners, owned, ownerErr := withOwner(ctx, dyn, l, a.Role)
	if same && owned {
		return ownerErr
	}
	if have == nil {
		have = map[string]string{}
	}
	for k, v := range want {
		have[k] = v
	}
	l.SetAnnotations(have)
	l.SetOwnerReferences(owners)
	if _, err := dyn.Resource(leaseGVR).Namespace(namespace).Update(ctx, l, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("writing the announcement: %w", err)
	}
	return ownerErr
}

// withOwner returns the Lease's owners with the Role named role among them, and whether l has them already. Other
// owners stay. The Role is read only while the Lease does not name it, so at rest this costs no request. If the
// Role is replaced by a new one of that name, Kubernetes removes the Lease, the controller takes it again at its
// next renewal, and the new Lease gets the new owner. A Role that does not exist or cannot be read changes nothing.
func withOwner(ctx context.Context, dyn dynamic.Interface, l *unstructured.Unstructured, role string) ([]metav1.OwnerReference, bool, error) {
	have, want := l.GetOwnerReferences(), roleGVR.GroupVersion().String()
	if role == "" || slices.ContainsFunc(have, func(o metav1.OwnerReference) bool {
		return o.APIVersion == want && o.Kind == "Role" && o.Name == role
	}) {
		return have, true, nil
	}
	r, err := dyn.Resource(roleGVR).Namespace(l.GetNamespace()).Get(ctx, role, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return have, true, nil
	}
	if err != nil {
		return have, true, fmt.Errorf("reading the Role %s, the Lease's owner: %w", role, err)
	}
	return append(have, metav1.OwnerReference{APIVersion: want, Kind: "Role", Name: role, UID: r.GetUID()}), false, nil
}
