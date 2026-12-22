package compositiondefinitions

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// #846, the stop (Diego, 2026-12-07: fail closed). A pinned definition whose controller cannot enforce the
// pin is held at 0 replicas, and released when its template carries another image. These tests drive the
// real Observe-side verdict (applyControllerVerdict), the real Update-side write (reconcileDigestHold) and
// the scale-to-zero reconciler's refusal to wake a held controller, over fake Deployments and Leases.

const (
	chartReplicasForTest = int32(2)
	capableImage         = "ghcr.io/krateo-platformops/composition-dynamic-controller:2.13.171"
)

// cycleRig keeps ONE cluster across steps, so a stop and its recovery are one history.
type cycleRig struct {
	t    *testing.T
	kc   client.Client
	dyn  *dynamicfake.FakeDynamicClient
	e    *external
	cd   *compositiondefinitionsv1alpha1.CompositionDefinition
	now  time.Time
	pcmt compositiondefinitionsv1alpha1.ControllerStatus
}

func newCycleRig(t *testing.T, image string, mutateKube ...func(*interceptor.Funcs)) *cycleRig {
	t.Helper()
	g := newGateRig(t) // a pinned definition and a Deployment rolled out 10 minutes ago, running gateNewImage
	g.dep.Spec.Template.Spec.Containers[0].Image = image
	g.dep.Spec.Replicas = ptr.To(chartReplicasForTest)
	g.dep.Status.Replicas, g.dep.Status.UpdatedReplicas, g.dep.Status.AvailableReplicas, g.dep.Status.ReadyReplicas = chartReplicasForTest, chartReplicasForTest, chartReplicasForTest, chartReplicasForTest
	sc := scheme(t)
	_ = appsv1.AddToScheme(sc)
	_ = corev1.AddToScheme(sc)
	funcs := interceptor.Funcs{}
	for _, m := range mutateKube {
		m(&funcs)
	}
	kc := clientfake.NewClientBuilder().WithScheme(sc).WithObjects(g.dep).WithInterceptorFuncs(funcs).Build()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{coordinationLeases: "LeaseList"})
	r := &cycleRig{t: t, kc: kc, dyn: dyn, cd: g.cd, now: g.now}
	r.pcmt = compositiondefinitionsv1alpha1.ControllerStatus{
		Mode: compositiondefinitionsv1alpha1.ControllerModeDedicated, Namespace: g.dep.Namespace, Deployment: g.dep.Name,
	}
	r.e = &external{kube: kc, dynamic: dyn, requeue: &memberRequeue{}, clock: func() time.Time { return r.now },
		chartReplicas: func(schema.GroupVersionResource) (int32, error) { return chartReplicasForTest, nil }}
	return r
}

func (r *cycleRig) announce(image, build, caps string) {
	r.t.Helper()
	l := leaseFor("v1-0-0", announcementAnnotations(image, build, caps))
	_, err := r.dyn.Resource(coordinationLeases).Namespace("krateo-system").Create(context.Background(), l, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		_, err = r.dyn.Resource(coordinationLeases).Namespace("krateo-system").Update(context.Background(), l, metav1.UpdateOptions{})
	}
	if err != nil {
		r.t.Fatal(err)
	}
}

func (r *cycleRig) deployment() appsv1.Deployment {
	r.t.Helper()
	var d appsv1.Deployment
	if err := r.kc.Get(context.Background(), types.NamespacedName{Namespace: r.pcmt.Namespace, Name: r.pcmt.Deployment}, &d); err != nil {
		r.t.Fatal(err)
	}
	return d
}

// observe is what Observe does at its end: the verdict, and whether Update has a write to make.
func (r *cycleRig) observe() (ready, msg string, write bool) {
	r.t.Helper()
	w, err := r.e.applyControllerVerdict(context.Background(), r.cd, gateGVR, r.pcmt)
	if err != nil {
		r.t.Fatal(err)
	}
	c := r.cd.GetCondition("Ready")
	return string(c.Status) + "/" + string(c.Reason), c.Message, w
}

func (r *cycleRig) update() {
	r.t.Helper()
	if err := r.e.reconcileDigestHold(context.Background(), r.cd, gateGVR, r.pcmt); err != nil {
		r.t.Fatal(err)
	}
}

// rollTo is what an apply of a new template does (Deploy): the new image at the chart's replicas, the hold
// annotation dropped, and the rollout starting now. deploy.keepDigestHold is what keeps a hold for the SAME
// image; it is tested in the deploy package.
func (r *cycleRig) rollTo(image string) {
	r.t.Helper()
	d := r.deployment()
	d.Spec.Template.Spec.Containers[0].Image = image
	d.Spec.Replicas = ptr.To(chartReplicasForTest)
	delete(d.Annotations, deploy.DigestHoldAnnotation)
	if err := r.kc.Update(context.Background(), &d); err != nil {
		r.t.Fatal(err)
	}
	// the fake keeps status apart from spec (Deployment has a status subresource): the rollout completed now.
	d = r.deployment()
	n := chartReplicasForTest
	d.Status.ObservedGeneration = d.Generation
	d.Status.Replicas, d.Status.UpdatedReplicas, d.Status.AvailableReplicas, d.Status.ReadyReplicas = n, n, n, n
	for i := range d.Status.Conditions {
		d.Status.Conditions[i].LastUpdateTime = metav1.NewTime(r.now)
		d.Status.Conditions[i].LastTransitionTime = metav1.NewTime(r.now)
	}
	if err := r.kc.Status().Update(context.Background(), &d); err != nil {
		r.t.Fatal(err)
	}
}

func replicasOf(d appsv1.Deployment) int32 {
	if d.Spec.Replicas == nil {
		return 1
	}
	return *d.Spec.Replicas
}

// The whole history: an incapable controller is stopped after its grace, stays stopped, and a capable image
// rolled later starts, announces and is released to Available. Every step names the replicas.
func TestChartDigestStop_IncapableThenCapableImage(t *testing.T) {
	t.Attr("okf-feature", "chart-digest-pin")
	r := newCycleRig(t, gateOldImage)

	// 1. Rolled out 10 minutes ago on an image that never announced: refused, and Update has a stop to make.
	ready, msg, write := r.observe()
	if ready != "False/ChartDigestNotEnforceable" || !write || !strings.Contains(msg, "being stopped") {
		t.Fatalf("step 1: %s (%s) write=%v", ready, msg, write)
	}
	if n := replicasOf(r.deployment()); n != chartReplicasForTest {
		t.Fatalf("Observe wrote replicas %d: Observe only reads", n)
	}

	// 2. Update holds it at zero for exactly that image.
	r.update()
	d := r.deployment()
	if replicasOf(d) != 0 || d.Annotations[deploy.DigestHoldAnnotation] != gateOldImage {
		t.Fatalf("step 2: replicas %d, annotation %q", replicasOf(d), d.Annotations[deploy.DigestHoldAnnotation])
	}

	// 3. Held: Ready says stopped, with the version, the cause and the image; nothing more to write; a second
	// Update changes nothing (no flap).
	ready, msg, write = r.observe()
	if ready != "False/ChartDigestNotEnforceable" || write {
		t.Fatalf("step 3: %s write=%v", ready, write)
	}
	for _, h := range []string{"stopped", "0 replicas", "v1-0-0", "absent", gateOldImage} {
		if !strings.Contains(msg, h) {
			t.Errorf("step 3 message %q lacks %q", msg, h)
		}
	}
	rv := d.ResourceVersion
	r.update()
	if d2 := r.deployment(); d2.ResourceVersion != rv {
		t.Error("a second Update rewrote a Deployment that is already held")
	}
	// ...and it stays held a day later: nothing in the hold depends on time.
	r.now = r.now.Add(24 * time.Hour)
	if ready, _, write = r.observe(); ready != "False/ChartDigestNotEnforceable" || write {
		t.Fatalf("a day later: %s write=%v", ready, write)
	}

	// 4. A capable image is rolled (Deploy renders the new template at the chart's replicas and drops the
	// hold): rolling out is converging, and nothing is stopped inside the grace although no announcement exists.
	r.rollTo(capableImage)
	r.deleteLease()
	ready, _, write = r.observe()
	if ready != "False/Creating" || write {
		t.Fatalf("step 4, new image inside the grace: %s write=%v", ready, write)
	}
	r.update()
	if n := replicasOf(r.deployment()); n != chartReplicasForTest {
		t.Fatalf("step 4: Update scaled a controller down inside its grace (replicas %d)", n)
	}

	// 5. The new pod announces; the definition is Available, and nothing is held.
	r.announce(capableImage, "2.13.171", "chart-digest")
	ready, msg, write = r.observe()
	if ready != "True/Available" || write {
		t.Fatalf("step 5: %s (%s) write=%v", ready, msg, write)
	}
	if d := r.deployment(); replicasOf(d) != chartReplicasForTest || d.Annotations[deploy.DigestHoldAnnotation] != "" {
		t.Errorf("step 5: replicas %d annotation %q", replicasOf(d), d.Annotations[deploy.DigestHoldAnnotation])
	}
}

func (r *cycleRig) deleteLease() {
	r.t.Helper()
	l := leaseFor("v1-0-0", nil)
	err := r.dyn.Resource(coordinationLeases).Namespace("krateo-system").Delete(context.Background(), l.GetName(), metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		r.t.Fatal(err)
	}
}

// A capable image that is slow to announce is never stopped inside the grace, and is stopped once the grace
// is over without an announcement: the same Deployment, only the clock moves.
func TestChartDigestStop_GraceBeforeStop(t *testing.T) {
	t.Attr("okf-feature", "chart-digest-pin")
	r := newCycleRig(t, capableImage)
	r.rollTo(capableImage) // the rollout completed "now"
	base := r.now
	for _, c := range []struct {
		after time.Duration
		want  string
		write bool
	}{
		{0, "False/Creating", false},
		{announcementGrace - time.Second, "False/Creating", false},
		{announcementGrace, "False/ChartDigestNotEnforceable", true},
	} {
		r.now = base.Add(c.after)
		ready, _, write := r.observe()
		if ready != c.want || write != c.write {
			t.Errorf("after %s: %s write=%v, want %s write=%v", c.after, ready, write, c.want, c.write)
		}
	}
	// Inside the grace Update does not stop it either.
	r.now = base.Add(time.Minute)
	r.update()
	if n := replicasOf(r.deployment()); n != chartReplicasForTest {
		t.Errorf("Update stopped a controller inside the grace: replicas %d", n)
	}
}

// An announcement for the current image with the capability is never stopped, however old the rollout.
func TestChartDigestStop_CapableIsNeverStopped(t *testing.T) {
	r := newCycleRig(t, capableImage)
	r.announce(capableImage, "2.13.171", "chart-digest")
	r.now = r.now.Add(72 * time.Hour)
	if ready, _, write := r.observe(); ready != "True/Available" || write {
		t.Fatalf("%s write=%v", ready, write)
	}
	r.update()
	if n := replicasOf(r.deployment()); n != chartReplicasForTest {
		t.Errorf("replicas %d", n)
	}
}

// The causes each stop: announcement for another image, and an image without the capability.
func TestChartDigestStop_EveryCauseStops(t *testing.T) {
	for name, announce := range map[string]func(*cycleRig){
		"absent":              func(r *cycleRig) {},
		"another image":       func(r *cycleRig) { r.announce(gateOldImage, "2.13.100", "chart-digest") },
		"without the feature": func(r *cycleRig) { r.announce(capableImage, "2.13.171", "something-else") },
	} {
		t.Run(name, func(t *testing.T) {
			r := newCycleRig(t, capableImage)
			announce(r)
			r.update()
			d := r.deployment()
			if replicasOf(d) != 0 || d.Annotations[deploy.DigestHoldAnnotation] != capableImage {
				t.Errorf("replicas %d, annotation %q", replicasOf(d), d.Annotations[deploy.DigestHoldAnnotation])
			}
			if ready, msg, _ := r.observe(); ready != "False/ChartDigestNotEnforceable" || !strings.Contains(msg, "stopped") {
				t.Errorf("%s (%s)", ready, msg)
			}
		})
	}
}

// A hold names an image. When the template carries another image the hold is stale: Ready says the
// controller is being released, and Update restores the chart's replicas and drops the annotation, even when
// no apply of the Deployment has happened (an older version's controller is only ever changed this way).
func TestChartDigestStop_StaleHoldIsReleased(t *testing.T) {
	r := newCycleRig(t, gateOldImage)
	r.update()
	if replicasOf(r.deployment()) != 0 {
		t.Fatal("not held")
	}
	d := r.deployment()
	d.Spec.Template.Spec.Containers[0].Image = capableImage // someone re-templated it; replicas still 0
	if err := r.kc.Update(context.Background(), &d); err != nil {
		t.Fatal(err)
	}
	ready, msg, write := r.observe()
	if ready != "False/Creating" || !write || !strings.Contains(msg, "releasing") {
		t.Fatalf("%s (%s) write=%v", ready, msg, write)
	}
	r.update()
	d = r.deployment()
	if replicasOf(d) != chartReplicasForTest || d.Annotations[deploy.DigestHoldAnnotation] != "" {
		t.Errorf("replicas %d annotation %q", replicasOf(d), d.Annotations[deploy.DigestHoldAnnotation])
	}
}

// Removing the pin releases a held controller, and a definition that never pinned is untouched.
func TestChartDigestStop_RemovingThePinReleases(t *testing.T) {
	r := newCycleRig(t, gateOldImage)
	r.update()
	r.cd.Spec.Chart.Digest = ""
	ready, _, write := r.observe()
	if ready != "False/Creating" || !write {
		t.Fatalf("%s write=%v", ready, write)
	}
	r.update()
	if d := r.deployment(); replicasOf(d) != chartReplicasForTest || d.Annotations[deploy.DigestHoldAnnotation] != "" {
		t.Errorf("replicas %d annotation %q", replicasOf(d), d.Annotations[deploy.DigestHoldAnnotation])
	}
	// Control: an unpinned definition with no hold, whatever the image, is not touched and reads no Lease.
	r2 := newCycleRig(t, gateOldImage)
	r2.cd.Spec.Chart.Digest = ""
	if ready, _, write := r2.observe(); ready != "True/Available" || write {
		t.Errorf("unpinned: %s write=%v", ready, write)
	}
	r2.update()
	if n := replicasOf(r2.deployment()); n != chartReplicasForTest {
		t.Errorf("an unpinned definition's controller was scaled to %d", n)
	}
}

// A scale-to-zero controller that is idle (0 replicas, no hold) keeps its state: the stop never judges it,
// and never writes it.
func TestChartDigestStop_ScaleToZeroIdleIsNotStopped(t *testing.T) {
	r := newCycleRig(t, gateOldImage)
	d := r.deployment()
	d.Spec.Replicas = ptr.To(int32(0))
	d.Status.Replicas, d.Status.UpdatedReplicas, d.Status.AvailableReplicas, d.Status.ReadyReplicas = 0, 0, 0, 0
	if err := r.kc.Update(context.Background(), &d); err != nil {
		t.Fatal(err)
	}
	r.cd.Spec.Controller = &compositiondefinitionsv1alpha1.ControllerConfig{ScaleToZero: ptr.To(true)}
	ready, _, write := r.observe()
	if ready != "True/ScaledToZero" || write {
		t.Fatalf("%s write=%v", ready, write)
	}
	r.update()
	if d := r.deployment(); replicasOf(d) != 0 || d.Annotations[deploy.DigestHoldAnnotation] != "" {
		t.Errorf("an idle controller was annotated: %v", d.Annotations)
	}
}

// The scale-to-zero reconciler must not wake a controller held for its current image: the helper would start
// an image that renders by version. Not held (or held for another image), it is the helper's again.
func TestChartDigestStop_ScaleToZeroDoesNotWakeAHeldController(t *testing.T) {
	prev := ManagementNamespace
	ManagementNamespace = "krateo-system"
	t.Cleanup(func() { ManagementNamespace = prev })
	r := newCycleRig(t, gateOldImage)
	r.update()
	s := &scaleToZeroReconciler{live: r.kc, now: func() time.Time { return r.now }}
	held, err := s.heldByChartDigest(context.Background(), r.cd, gateGVR)
	if err != nil || !held {
		t.Fatalf("held = %v, %v", held, err)
	}
	// decide returns without calling the helper (which would need the scale subresource)
	r.cd.Spec.Controller = &compositiondefinitionsv1alpha1.ControllerConfig{ScaleToZero: ptr.To(true)}
	s.active = func(schema.GroupVersionResource) (int32, error) { return chartReplicasForTest, nil }
	dec, err := s.decide(context.Background(), r.cd, gateGVR, schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v1-0-0", Kind: "FireworksApp"}, nil)
	if err != nil || dec.requeueAfter != chartDigestHoldRecheck {
		t.Fatalf("decide = %+v, %v: a held controller must be left alone and looked at again", dec, err)
	}
	if n := replicasOf(r.deployment()); n != 0 {
		t.Errorf("replicas %d: the reconciler woke a held controller", n)
	}
	// controls: another image, and an unpinned definition, are not held
	d := r.deployment()
	d.Spec.Template.Spec.Containers[0].Image = capableImage
	_ = r.kc.Update(context.Background(), &d)
	if held, _ := s.heldByChartDigest(context.Background(), r.cd, gateGVR); held {
		t.Error("a hold for another image still holds")
	}
	r.cd.Spec.Chart.Digest = ""
	d = r.deployment()
	d.Spec.Template.Spec.Containers[0].Image = gateOldImage
	_ = r.kc.Update(context.Background(), &d)
	if held, _ := s.heldByChartDigest(context.Background(), r.cd, gateGVR); held {
		t.Error("an unpinned definition is held")
	}
}

// Errors are errors: a Deployment write that fails is returned (never read as stopped), and a failed Lease
// read stops nothing.
func TestChartDigestStop_FailuresAreReturned(t *testing.T) {
	boom := errors.New("denied")
	r := newCycleRig(t, gateOldImage, func(f *interceptor.Funcs) {
		f.Update = func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*appsv1.Deployment); ok {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "deployments"}, "x", boom)
			}
			return c.Update(ctx, obj, opts...)
		}
	})
	if err := r.e.reconcileDigestHold(context.Background(), r.cd, gateGVR, r.pcmt); err == nil || !apierrors.IsForbidden(err) {
		t.Fatalf("a denied Deployment write returned %v", err)
	}
	if n := replicasOf(r.deployment()); n != chartReplicasForTest {
		t.Errorf("replicas %d after a failed write", n)
	}

	r = newCycleRig(t, gateOldImage)
	r.dyn.PrependReactor("get", "leases", func(a clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "leases"}, "x", boom)
	})
	if err := r.e.reconcileDigestHold(context.Background(), r.cd, gateGVR, r.pcmt); err == nil {
		t.Fatal("a denied Lease read was read as an absent announcement and stopped the controller")
	}
	if n := replicasOf(r.deployment()); n != chartReplicasForTest {
		t.Errorf("replicas %d after a failed Lease read", n)
	}
}

// An older served version whose recorded chart is pinned is judged and stopped on its own Deployment, and
// the current version's controller keeps running.
func TestChartDigestStop_OlderVersionIsStoppedAlone(t *testing.T) {
	r := newCycleRig(t, capableImage)
	r.announce(capableImage, "2.13.171", "chart-digest")
	r.cd.Status.Managed.VersionInfo = []compositiondefinitionsv1alpha1.VersionDetail{
		{Version: "v0-9-0", Chart: &compositiondefinitionsv1alpha1.ChartInfoProps{Digest: gateDigest}},
	}
	old := rolledOut(1)
	old.Name = "fireworksapps-v0-9-0-controller"
	old.Spec.Template.Spec.Containers = []corev1.Container{{Name: "c", Image: gateOldImage}}
	old.Status.Conditions[0].LastUpdateTime = metav1.NewTime(r.now.Add(-time.Hour))
	if err := r.kc.Create(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	r.update()
	var od appsv1.Deployment
	_ = r.kc.Get(context.Background(), client.ObjectKeyFromObject(old), &od)
	if replicasOf(od) != 0 || od.Annotations[deploy.DigestHoldAnnotation] != gateOldImage {
		t.Errorf("the older version's controller: replicas %d annotation %q", replicasOf(od), od.Annotations[deploy.DigestHoldAnnotation])
	}
	if n := replicasOf(r.deployment()); n != chartReplicasForTest {
		t.Errorf("the current version's controller was stopped too (replicas %d)", n)
	}
	if ready, msg, _ := r.observe(); ready != "False/ChartDigestNotEnforceable" || !strings.Contains(msg, "v0-9-0") {
		t.Errorf("%s (%s)", ready, msg)
	}
}

// The reason's registry text says the controller is stopped.
func TestChartDigestStop_ReasonSaysItStops(t *testing.T) {
	r := cdreason.ChartDigestNotEnforceable
	if !strings.Contains(r.Action(), "stopped") || !strings.Contains(r.Meaning(), "held at 0 replicas") {
		t.Errorf("action %q / meaning %q do not say the controller is stopped", r.Action(), r.Meaning())
	}
}

// A pinned definition never runs in a pool: a pool Deployment serves other definitions, and the stop would stop
// them too. Unpinned, the pool is honoured as before; remote has none.
func TestPinTakesADefinitionOutOfItsPool(t *testing.T) {
	cd := cdWithStatusGVK("composition.krateo.io/v1-0-0", "FireworksApp", "fireworksapps")
	cd.Spec.Controller = &compositiondefinitionsv1alpha1.ControllerConfig{Pool: ptr.To("frontend")}
	if poolOf(cd) != "frontend" {
		t.Fatal("control: an unpinned definition lost its pool")
	}
	if p := controllerPlacement(cd, gateGVR); p.Mode != compositiondefinitionsv1alpha1.ControllerModePool {
		t.Fatalf("control: unpinned placement %+v", p)
	}
	cd.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: "oci://x/demo", Version: "1.0.0", Digest: gateDigest}
	if poolOf(cd) != "" {
		t.Errorf("a pinned definition still names the pool %q", poolOf(cd))
	}
	p := controllerPlacement(cd, gateGVR)
	if p.Mode != compositiondefinitionsv1alpha1.ControllerModeDedicated || p.Pool != "" || p.Deployment != deploy.ControllerDeploymentKey(p.Namespace, gateGVR).Name {
		t.Errorf("placement %+v, want the dedicated controller", p)
	}
	cd.Spec.Chart.Digest = ""
	if poolOf(cd) != "frontend" {
		t.Error("removing the pin did not put the definition back in its pool")
	}
}
