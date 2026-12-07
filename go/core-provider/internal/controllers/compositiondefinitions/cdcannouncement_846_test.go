package compositiondefinitions

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/core-provider/internal/tools/objects/templates"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// #846: a definition that pins its chart by digest is Available only when the controller has announced,
// on its ownership Lease, that the image the Deployment currently runs enforces the pin. These tests
// drive the real applyControllerVerdict over a fake Deployment and a fake Lease.

const (
	gateDigest   = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	gateNewImage = "ghcr.io/krateo-platformops/composition-dynamic-controller:2.13.170"
	gateOldImage = "ghcr.io/krateo-platformops/composition-dynamic-controller:2.13.100"
)

var gateGVR = schema.GroupVersionResource{Group: "composition.krateo.io", Version: "v1-0-0", Resource: "fireworksapps"}

type gateRig struct {
	t      *testing.T
	cd     *compositiondefinitionsv1alpha1.CompositionDefinition
	dep    *appsv1.Deployment
	lease  *unstructured.Unstructured
	extra  []*appsv1.Deployment
	leases []*unstructured.Unstructured
	now    time.Time
	// write is what the last run said an Update has to do (stop or release).
	write bool
	// leaseErr, when set, is what every Lease read returns.
	leaseErr error
}

func newGateRig(t *testing.T) *gateRig {
	cd := cdWithStatusGVK("composition.krateo.io/v1-0-0", "FireworksApp", "fireworksapps")
	cd.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: "oci://x/demo", Version: "1.0.0", Digest: gateDigest}
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	dep := rolledOut(1)
	dep.Spec.Template.Spec.Containers = []corev1.Container{{Name: "c", Image: gateNewImage}}
	// The rollout completed 10 minutes ago: past the grace unless a test says otherwise.
	dep.Status.Conditions[0].LastUpdateTime = metav1.NewTime(now.Add(-10 * time.Minute))
	return &gateRig{t: t, cd: cd, dep: dep, now: now}
}

func leaseFor(version string, annotations map[string]string) *unstructured.Unstructured {
	l := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "coordination.k8s.io/v1", "kind": "Lease",
		"metadata": map[string]any{"name": templates.ControllerLeaseName("composition.krateo.io", version, "fireworksapps"), "namespace": "krateo-system"},
		"spec":     map[string]any{"holderIdentity": "pod-1"},
	}}
	if annotations != nil {
		l.SetAnnotations(annotations)
	}
	return l
}

func announcementAnnotations(image, build, caps string) map[string]string {
	return map[string]string{announcementImageKey: image, announcementBuildKey: build, announcementCapabilitiesKey: caps}
}

// run is one Observe's controller verdict. It returns Ready as status/reason, the message, the error,
// and how many Lease reads were made.
func (r *gateRig) run() (ready, msg string, err error, leaseGets int) {
	r.t.Helper()
	sc := scheme(r.t)
	_ = appsv1.AddToScheme(sc)
	_ = corev1.AddToScheme(sc)
	objs := []client.Object{r.dep}
	for _, d := range r.extra {
		objs = append(objs, d)
	}
	kc := clientfake.NewClientBuilder().WithScheme(sc).WithObjects(objs...).Build()
	var seed []runtime.Object
	if r.lease != nil {
		seed = append(seed, r.lease)
	}
	for _, l := range r.leases {
		seed = append(seed, l)
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{coordinationLeases: "LeaseList"}, seed...)
	dyn.PrependReactor("get", "leases", func(clienttesting.Action) (bool, runtime.Object, error) {
		leaseGets++
		if r.leaseErr != nil {
			return true, nil, r.leaseErr
		}
		return false, nil, nil
	})
	e := &external{kube: kc, dynamic: dyn, requeue: &memberRequeue{}, clock: func() time.Time { return r.now }}
	placement := compositiondefinitionsv1alpha1.ControllerStatus{
		Mode: compositiondefinitionsv1alpha1.ControllerModeDedicated, Namespace: r.dep.Namespace, Deployment: r.dep.Name,
	}
	r.write, err = e.applyControllerVerdict(context.Background(), r.cd, gateGVR, placement)
	c := r.cd.GetCondition("Ready")
	return string(c.Status) + "/" + string(c.Reason), c.Message, err, leaseGets
}

func TestChartDigestGate_StateTable(t *testing.T) {
	notEnforceable := "False/" + cdreason.ReasonChartDigestNotEnforceable
	cases := []struct {
		name      string
		mutate    func(*gateRig)
		want      string
		msgHas    []string
		wantErr   bool
		wantGets  int
		forbidden bool
	}{
		{name: "rolled out, announced for this image with the capability",
			mutate: func(r *gateRig) {
				r.lease = leaseFor("v1-0-0", announcementAnnotations(gateNewImage, "2.13.170", "chart-digest"))
			},
			want: "True/Available", wantGets: 1},
		{name: "rolled out, no Lease at all, past the grace",
			mutate: func(r *gateRig) {}, want: notEnforceable, wantGets: 1,
			msgHas: []string{"v1-0-0", "absent", "no Lease", gateNewImage}},
		{name: "rolled out, Lease with no announcement (an image that predates the pin), past the grace",
			mutate: func(r *gateRig) { r.lease = leaseFor("v1-0-0", nil) }, want: notEnforceable, wantGets: 1,
			msgHas: []string{"v1-0-0", "absent", "no announcement"}},
		{name: "rolled out, announcement for an older image, past the grace",
			mutate: func(r *gateRig) {
				r.lease = leaseFor("v1-0-0", announcementAnnotations(gateOldImage, "2.13.100", "chart-digest"))
			},
			want: notEnforceable, wantGets: 1,
			msgHas: []string{"v1-0-0", "another image", gateOldImage, gateNewImage, "2.13.100"}},
		{name: "rolled out, announcement for this image without the capability",
			mutate: func(r *gateRig) {
				r.lease = leaseFor("v1-0-0", announcementAnnotations(gateNewImage, "2.13.170", "something-else"))
			},
			want: notEnforceable, wantGets: 1,
			msgHas: []string{"v1-0-0", "lacks the chart-digest capability", "2.13.170", "something-else"}},
		{name: "rolled out, no announcement yet, inside the grace after the rollout: converging, not failed",
			mutate: func(r *gateRig) {
				r.dep.Status.Conditions[0].LastUpdateTime = metav1.NewTime(r.now.Add(-30 * time.Second))
			},
			want: "False/Creating", wantGets: 1, msgHas: []string{"v1-0-0", "waiting", "absent"}},
		{name: "rolled out, announcement for an older image, inside the grace: converging",
			mutate: func(r *gateRig) {
				r.dep.Status.Conditions[0].LastUpdateTime = metav1.NewTime(r.now.Add(-30 * time.Second))
				r.lease = leaseFor("v1-0-0", announcementAnnotations(gateOldImage, "2.13.100", "chart-digest"))
			},
			want: "False/Creating", wantGets: 1},
		{name: "a Deployment that reports no rollout time is past its grace (never held back by a missing time)",
			mutate: func(r *gateRig) { r.dep.Status.Conditions[0].LastUpdateTime = metav1.Time{} },
			want:   notEnforceable, wantGets: 1},
		{name: "scaled to zero keeps its state and reads no Lease",
			mutate: func(r *gateRig) {
				zero := int32(0)
				r.dep.Spec.Replicas = &zero
				r.dep.Status.Replicas, r.dep.Status.UpdatedReplicas, r.dep.Status.AvailableReplicas, r.dep.Status.ReadyReplicas = 0, 0, 0, 0
				on := true
				r.cd.Spec.Controller = &compositiondefinitionsv1alpha1.ControllerConfig{ScaleToZero: &on}
			},
			want: "True/ScaledToZero", wantGets: 0},
		{name: "rolling out is the existing converging path and reads no Lease",
			mutate: func(r *gateRig) { r.dep.Status.UpdatedReplicas = 0; r.dep.Status.Replicas = 2 },
			want:   "False/Creating", wantGets: 0, msgHas: []string{"rolling out"}},
		{name: "a definition without a digest is unaffected and never reads the Lease",
			mutate: func(r *gateRig) { r.cd.Spec.Chart.Digest = "" }, want: "True/Available", wantGets: 0},
		{name: "a Lease read that fails is an error, never an absent announcement",
			mutate: func(r *gateRig) {
				r.leaseErr = apierrors.NewForbidden(schema.GroupResource{Resource: "leases"}, "x", errors.New("no"))
			},
			wantErr: true, wantGets: 1},
		{name: "an older served version that renders a pinned chart and has not announced refuses, naming it",
			mutate: func(r *gateRig) {
				r.lease = leaseFor("v1-0-0", announcementAnnotations(gateNewImage, "2.13.170", "chart-digest"))
				r.cd.Status.Managed.VersionInfo = []compositiondefinitionsv1alpha1.VersionDetail{
					{Version: "v1-0-0"},
					{Version: "v0-9-0", Chart: &compositiondefinitionsv1alpha1.ChartInfoProps{Digest: gateDigest}},
				}
				old := rolledOut(1)
				old.Name = "fireworksapps-v0-9-0-controller"
				old.Spec.Template.Spec.Containers = []corev1.Container{{Name: "c", Image: gateOldImage}}
				r.extra = []*appsv1.Deployment{old}
			},
			want: notEnforceable, wantGets: 2, msgHas: []string{"v0-9-0", "absent"}},
		{name: "an older served version whose controller is scaled to zero keeps its state and is not judged",
			mutate: func(r *gateRig) {
				r.lease = leaseFor("v1-0-0", announcementAnnotations(gateNewImage, "2.13.170", "chart-digest"))
				r.cd.Status.Managed.VersionInfo = []compositiondefinitionsv1alpha1.VersionDetail{
					{Version: "v0-9-0", Chart: &compositiondefinitionsv1alpha1.ChartInfoProps{Digest: gateDigest}},
				}
				old := rolledOut(1)
				old.Name = "fireworksapps-v0-9-0-controller"
				zero := int32(0)
				old.Spec.Replicas = &zero
				old.Status.Replicas, old.Status.UpdatedReplicas, old.Status.AvailableReplicas, old.Status.ReadyReplicas = 0, 0, 0, 0
				r.extra = []*appsv1.Deployment{old}
			},
			want: "True/Available", wantGets: 1},
		{name: "an older served version whose controller is already gone is skipped",
			mutate: func(r *gateRig) {
				r.lease = leaseFor("v1-0-0", announcementAnnotations(gateNewImage, "2.13.170", "chart-digest"))
				r.cd.Status.Managed.VersionInfo = []compositiondefinitionsv1alpha1.VersionDetail{
					{Version: "v0-9-0", Chart: &compositiondefinitionsv1alpha1.ChartInfoProps{Digest: gateDigest}},
				}
			},
			want: "True/Available", wantGets: 1},
		{name: "an older version recorded without a digest is not judged",
			mutate: func(r *gateRig) {
				r.lease = leaseFor("v1-0-0", announcementAnnotations(gateNewImage, "2.13.170", "chart-digest"))
				r.cd.Status.Managed.VersionInfo = []compositiondefinitionsv1alpha1.VersionDetail{
					{Version: "v0-9-0", Chart: &compositiondefinitionsv1alpha1.ChartInfoProps{}},
				}
				old := rolledOut(1)
				old.Name = "fireworksapps-v0-9-0-controller"
				r.extra = []*appsv1.Deployment{old}
			},
			want: "True/Available", wantGets: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newGateRig(t)
			c.mutate(r)
			ready, msg, err, gets := r.run()
			if c.wantErr {
				if err == nil {
					t.Fatalf("no error, Ready = %s: a failed Lease read was read as a verdict", ready)
				}
				if !apierrors.IsForbidden(errors.Unwrap(err)) && !strings.Contains(err.Error(), "ownership Lease") {
					t.Errorf("error %v does not name the Lease read", err)
				}
				if ready == "True/Available" {
					t.Errorf("Ready = %s after a failed read", ready)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if !c.wantErr && ready != c.want {
				t.Errorf("Ready = %s (%s), want %s", ready, msg, c.want)
			}
			if gets != c.wantGets {
				t.Errorf("%d Lease reads, want %d", gets, c.wantGets)
			}
			for _, h := range c.msgHas {
				if !strings.Contains(msg, h) {
					t.Errorf("message %q lacks %q", msg, h)
				}
			}
		})
	}
}

// The announcement is judged by its image, never by liveness: nothing in a Lease's spec (renewTime,
// leaseDurationSeconds, holderIdentity) changes the verdict.
func TestChartDigestGate_IgnoresLiveness(t *testing.T) {
	r := newGateRig(t)
	r.lease = leaseFor("v1-0-0", announcementAnnotations(gateNewImage, "2.13.170", "chart-digest"))
	_ = unstructured.SetNestedField(r.lease.Object, "", "spec", "holderIdentity")
	_ = unstructured.SetNestedField(r.lease.Object, "2020-01-01T00:00:00.000000Z", "spec", "renewTime")
	_ = unstructured.SetNestedField(r.lease.Object, int64(1), "spec", "leaseDurationSeconds")
	if ready, msg, err, _ := r.run(); err != nil || ready != "True/Available" {
		t.Errorf("a released, long-expired Lease that carries the announcement changed the verdict: %s (%s) %v", ready, msg, err)
	}
}

// The cdc writes these keys (go/composition-dynamic-controller/internal/announce); the literals are a
// contract between the two modules and are pinned on both sides.
func TestAnnouncementContractLiterals(t *testing.T) {
	for got, want := range map[string]string{
		announcementImageKey:        "core.krateo.io/cdc-image",
		announcementBuildKey:        "core.krateo.io/cdc-build",
		announcementCapabilitiesKey: "core.krateo.io/cdc-capabilities",
		capabilityChartDigest:       "chart-digest",
	} {
		if got != want {
			t.Errorf("contract literal %q, want %q", got, want)
		}
	}
}

func TestPinRefusal_MapsEachRefusalToItsReason(t *testing.T) {
	pinned := func() *compositiondefinitionsv1alpha1.CompositionDefinition {
		cd := cdWithStatusGVK("composition.krateo.io/v1-0-0", "FireworksApp", "fireworksapps")
		cd.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: "oci://x/demo", Version: "1.0.0", Digest: gateDigest}
		return cd
	}
	cd := pinned()
	_, err, handled := pinRefusal(cd, chartDigestMismatchForTest())
	if !handled || err == nil || cd.GetCondition("Ready").Reason != cdreason.ReasonChartDigestMismatch || !strings.Contains(cd.GetCondition("Ready").Message, gateDigest) {
		t.Errorf("digest mismatch: handled=%v err=%v ready=%+v", handled, err, cd.GetCondition("Ready"))
	}
	cd = pinned()
	_, err, handled = pinRefusal(cd, chartVersionMismatchForTest())
	if !handled || err == nil || cd.GetCondition("Ready").Reason != cdreason.ReasonChartVersionMismatch || !strings.Contains(cd.GetCondition("Ready").Message, "1.0.1") {
		t.Errorf("version mismatch: handled=%v err=%v ready=%+v", handled, err, cd.GetCondition("Ready"))
	}
	// Controls: any other error, and an unpinned definition, are not this path's.
	cd = pinned()
	if _, _, handled := pinRefusal(cd, errors.New("boom")); handled {
		t.Error("an unrelated error was handled as a pin refusal")
	}
	cd = pinned()
	cd.Spec.Chart.Digest = ""
	if _, _, handled := pinRefusal(cd, chartDigestMismatchForTest()); handled {
		t.Error("an unpinned definition was refused as a digest mismatch")
	}
}
