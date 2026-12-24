//go:build envtest

// The scale-to-zero reconciler (#393) against a real apiserver: the helper's scale subresource GET
// and PATCH and its metadata-only, paginated LIST are apiserver behaviour, and a fake client would
// verify only that the fake agrees with this code.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use 1.36.0 -p path) \
//	go test -tags envtest ./internal/controllers/compositiondefinitions/ -run ScaleToZeroEnvtest -v
package compositiondefinitions

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/krateo-platformops/core-provider/apis"
	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/envtestreap"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/plumbing/labels"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	stzNS      = "krateo-system"
	stzVersion = "v1-0-0"
)

var stzGVR = schema.GroupVersionResource{Group: "composition.krateo.io", Version: stzVersion, Resource: "fireworksapps"}
var stzGVK = schema.GroupVersionKind{Group: "composition.krateo.io", Version: stzVersion, Kind: "FireworksApp"}

func stzCompositionCRD() *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "fireworksapps.composition.krateo.io"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "composition.krateo.io", Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "fireworksapps", Singular: "fireworksapp", Kind: "FireworksApp", ListKind: "FireworksAppList"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: stzVersion, Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", XPreserveUnknownFields: ptr.To(true)}}}},
		},
	}
}

type stzEnv struct {
	cfg  *envtest.Environment
	kube client.Client
	r    *scaleToZeroReconciler
}

func startStzEnv(t *testing.T) *stzEnv {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("KUBEBUILDER_ASSETS is not set: this suite exists to run against a real apiserver, and a skip would read as a pass")
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "..", "crds")},
		CRDs:                  []*apiextensionsv1.CustomResourceDefinition{stzCompositionCRD()},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := envtestreap.Start(env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = envtestreap.Stop(env) })
	sc := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(sc)
	_ = apis.AddToScheme(sc)
	kube, err := client.New(cfg, client.Options{Scheme: sc})
	if err != nil {
		t.Fatal(err)
	}
	if err := kube.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: stzNS}}); err != nil {
		t.Fatal(err)
	}
	ManagementNamespace = stzNS
	return &stzEnv{cfg: env, kube: kube, r: &scaleToZeroReconciler{
		kube: kube, live: kube, log: logging.NewNopLogger(), now: time.Now,
		active: func(schema.GroupVersionResource) (int32, error) { return 1, nil },
	}}
}

// controllerDeployment creates the definition's controller Deployment at the given replicas.
func (e *stzEnv) controllerDeployment(t *testing.T, replicas int32) types.NamespacedName {
	t.Helper()
	key := deploy.ControllerDeploymentKey(stzNS, stzGVR)
	sel := map[string]string{"app": key.Name}
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
		Spec: appsv1.DeploymentSpec{Replicas: &replicas, Selector: &metav1.LabelSelector{MatchLabels: sel},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: sel},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}}}}}
	if err := e.kube.Create(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	return key
}

func (e *stzEnv) replicas(t *testing.T, key types.NamespacedName) int32 {
	t.Helper()
	s := &autoscalingv1.Scale{}
	if err := e.kube.SubResource("scale").Get(context.Background(), &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}, s); err != nil {
		t.Fatal(err)
	}
	return s.Spec.Replicas
}

// definition creates a deployed (Ready, GVK recorded) definition. created orders siblings: the
// oldest owns the shared controller.
func (e *stzEnv) definition(t *testing.T, name string, optIn *bool, holdDown string, lastSeen *time.Time) *compositiondefinitionsv1alpha1.CompositionDefinition {
	t.Helper()
	ctx := context.Background()
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name}}
	cd.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: "oci://example/charts/fireworks", Version: "1.0.0"}
	if optIn != nil {
		cd.Spec.Controller = &compositiondefinitionsv1alpha1.ControllerConfig{ScaleToZero: optIn}
		if holdDown != "" {
			cd.Spec.Controller.ScaleToZeroHoldDown = &holdDown
		}
	}
	if err := e.kube.Create(ctx, cd); err != nil {
		t.Fatal(err)
	}
	cd.Status.ApiVersion, cd.Status.Kind, cd.Status.Resource = stzGVK.GroupVersion().String(), stzGVK.Kind, stzGVR.Resource
	cd.SetConditions(rtv1.Available())
	if lastSeen != nil {
		ls := metav1.NewTime(*lastSeen)
		cd.Status.ScaleToZero = &compositiondefinitionsv1alpha1.ScaleToZeroStatus{LastSeen: &ls}
	}
	if err := e.kube.Status().Update(ctx, cd); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond) // creationTimestamp has one-second resolution: order siblings
	return cd
}

func (e *stzEnv) instance(t *testing.T, name string) {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(stzGVK)
	u.SetNamespace("default")
	u.SetName(name)
	u.SetLabels(map[string]string{labels.CompositionVersionLabel: stzVersion})
	if err := e.kube.Create(context.Background(), u); err != nil {
		t.Fatal(err)
	}
}

func (e *stzEnv) reconcile(t *testing.T, cd *compositiondefinitionsv1alpha1.CompositionDefinition) (reconcile.Result, *compositiondefinitionsv1alpha1.ScaleToZeroStatus) {
	t.Helper()
	// The wake watch needs a running manager; it is covered by the manager test below.
	_ = watchesFor(e.r.cache).Ensure(stzGVK, watchSubscriberScaleToZero, func() error { return nil })
	res, err := e.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: cd.Namespace, Name: cd.Name}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	got := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	if err := e.kube.Get(context.Background(), client.ObjectKeyFromObject(cd), got); err != nil {
		t.Fatal(err)
	}
	return res, got.Status.ScaleToZero
}

// Each case runs in its own apiserver: the controller Deployment name is derived from the GVR, so
// cases sharing one would see each other's Deployment.
func TestScaleToZeroEnvtest(t *testing.T) {
	t.Attr("okf-feature", "scale-to-zero")
	yes, no := true, false
	ago := func(d time.Duration) *time.Time { x := time.Now().Add(-d); return &x }

	t.Run("an empty Kind seen for the first time starts the hold-down and keeps the controller up", func(t *testing.T) {
		e := startStzEnv(t)
		key := e.controllerDeployment(t, 1)
		cd := e.definition(t, "a", &yes, "10m", nil)
		res, st := e.reconcile(t, cd)
		if r := e.replicas(t, key); r != 1 || st == nil || st.Reason != "IdleHoldDown" || st.LastSeen == nil {
			t.Fatalf("replicas=%d status=%+v; want 1, IdleHoldDown, lastSeen set", r, st)
		}
		if res.RequeueAfter <= 9*time.Minute || res.RequeueAfter > 10*time.Minute {
			t.Errorf("RequeueAfter=%s, want the rest of a 10m hold-down", res.RequeueAfter)
		}
	})

	t.Run("an empty Kind past its hold-down is scaled to zero", func(t *testing.T) {
		e := startStzEnv(t)
		key := e.controllerDeployment(t, 1)
		cd := e.definition(t, "a", &yes, "10m", ago(20*time.Minute))
		_, st := e.reconcile(t, cd)
		if r := e.replicas(t, key); r != 0 || st == nil || st.Reason != "Idle" || st.Replicas == nil || *st.Replicas != 0 || st.LastSeen == nil {
			t.Fatalf("replicas=%d status=%+v; want 0, Idle, replicas 0, lastSeen kept", r, st)
		}
	})

	t.Run("an instance wakes a zeroed controller, and lastSeen is NOT stored while instances exist", func(t *testing.T) {
		e := startStzEnv(t)
		key := e.controllerDeployment(t, 0)
		cd := e.definition(t, "a", &yes, "10m", ago(20*time.Minute))
		e.instance(t, "one")
		_, st := e.reconcile(t, cd)
		if r := e.replicas(t, key); r != 1 || st == nil || st.Reason != "Active" {
			t.Fatalf("replicas=%d status=%+v; want woken to 1, Active", r, st)
		}
		// The hazard this rule closes: a stored "now" ages while no event comes, and the delete of
		// the last instance would then scale down AT ONCE, skipping the hold-down.
		if st.LastSeen != nil {
			t.Errorf("lastSeen=%v stored while instances exist; want none, so the first empty pass starts a full hold-down", st.LastSeen)
		}
	})

	t.Run("the last instance's deletion starts a FULL hold-down, not an immediate scale-down", func(t *testing.T) {
		e := startStzEnv(t)
		key := e.controllerDeployment(t, 1)
		cd := e.definition(t, "a", &yes, "10m", nil)
		e.instance(t, "one")
		if _, st := e.reconcile(t, cd); st == nil || st.Reason != "Active" {
			t.Fatalf("premise: Active, got %+v", st)
		}
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(stzGVK)
		u.SetNamespace("default")
		u.SetName("one")
		if err := e.kube.Delete(context.Background(), u); err != nil {
			t.Fatal(err)
		}
		res, st := e.reconcile(t, cd)
		if r := e.replicas(t, key); r != 1 || st == nil || st.Reason != "IdleHoldDown" {
			t.Fatalf("replicas=%d status=%+v; want still 1 in a fresh hold-down", r, st)
		}
		if res.RequeueAfter <= 9*time.Minute {
			t.Errorf("RequeueAfter=%s, want close to the full 10m: the hold-down must start at the deletion", res.RequeueAfter)
		}
	})

	t.Run("a sibling that has not opted in keeps the shared controller up", func(t *testing.T) {
		e := startStzEnv(t)
		key := e.controllerDeployment(t, 1)
		owner := e.definition(t, "a-owner", &yes, "10m", ago(20*time.Minute))
		e.definition(t, "b-sibling", &no, "", nil)
		_, st := e.reconcile(t, owner)
		if r := e.replicas(t, key); r != 1 {
			t.Fatalf("replicas=%d, want the shared controller kept at 1", r)
		}
		if st == nil || len(st.HeldBy) != 1 || st.HeldBy[0] != "default/b-sibling" || st.LastSeen != nil {
			t.Errorf("status=%+v; want heldBy [default/b-sibling] and no stored lastSeen", st)
		}
	})

	t.Run("a held controller found at zero is woken", func(t *testing.T) {
		e := startStzEnv(t)
		key := e.controllerDeployment(t, 0)
		owner := e.definition(t, "a-owner", &yes, "10m", ago(20*time.Minute))
		e.definition(t, "b-sibling", nil, "", nil)
		e.reconcile(t, owner)
		if r := e.replicas(t, key); r != 1 {
			t.Errorf("replicas=%d, want woken to 1: a sibling that never opted in was added after the scale-down", r)
		}
	})

	t.Run("a follower writes no scale-to-zero state", func(t *testing.T) {
		e := startStzEnv(t)
		key := e.controllerDeployment(t, 1)
		e.definition(t, "a-owner", &yes, "10m", ago(20*time.Minute))
		follower := e.definition(t, "b-follower", &yes, "10m", nil)
		_, st := e.reconcile(t, follower)
		if st != nil {
			t.Errorf("follower status.scaleToZero=%+v, want none: the owner decides for the shared controller", st)
		}
		if r := e.replicas(t, key); r != 1 {
			t.Errorf("replicas=%d after a follower pass, want untouched 1", r)
		}
	})

	t.Run("opting out drops the state and does not touch replicas", func(t *testing.T) {
		e := startStzEnv(t)
		key := e.controllerDeployment(t, 0)
		cd := e.definition(t, "a", &no, "", ago(20*time.Minute))
		_, st := e.reconcile(t, cd)
		if st != nil {
			t.Errorf("status.scaleToZero=%+v after opting out, want removed", st)
		}
		// Waking on opt-out is the definition's own re-apply (KeepLiveReplicas false renders the
		// chart value), not this reconciler: it must not become a second writer of replicas.
		if r := e.replicas(t, key); r != 0 {
			t.Errorf("replicas=%d, want untouched 0", r)
		}
	})
}

// THE WAKE WATCH, through a running manager: the reconciler as main starts it (SetupScaleToZero),
// a controller held at 0 for an idle Kind, and one instance created. The helper watches nothing, so
// without the watch nothing would ever wake it.
func TestScaleToZeroEnvtestWakeWatch(t *testing.T) {
	t.Attr("okf-feature", "scale-to-zero")
	yes := true
	e := startStzEnv(t)
	key := e.controllerDeployment(t, 0)
	old := time.Now().Add(-time.Hour)
	e.definition(t, "a", &yes, "10m", &old)

	cfg := e.cfg.Config
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: e.kube.Scheme(), Metrics: metricsserver.Options{BindAddress: "0"}})
	if err != nil {
		t.Fatal(err)
	}
	live, err := client.New(cfg, client.Options{Scheme: mgr.GetScheme(), Mapper: mgr.GetRESTMapper()})
	if err != nil {
		t.Fatal(err)
	}
	// The real template path is not mounted in a test; active=1 is what the shipped chart renders
	// (TestChartControllerReplicasReadsTheShippedTemplate).
	if err := setupScaleToZero(mgr, live, logging.NewNopLogger(), func(schema.GroupVersionResource) (int32, error) { return 1, nil }, compositiondefinitionsv1alpha1.WrittenBy{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = mgr.Start(ctx) }()

	// CONTROL: idle and past its hold-down, it stays at 0 while there is no instance. A wake below
	// is then the watch's doing, not something the first pass would have done anyway.
	time.Sleep(5 * time.Second)
	if r := e.replicas(t, key); r != 0 {
		t.Fatalf("control: replicas=%d with no instance, want 0", r)
	}

	created := time.Now()
	e.instance(t, "first")
	deadline := created.Add(30 * time.Second)
	for e.replicas(t, key) != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("an instance was created and the controller was not woken within 30s (replicas=%d)", e.replicas(t, key))
		}
		time.Sleep(100 * time.Millisecond)
	}
	// Measured, not asserted beyond the 30s bound: create -> scale patched, polled every 100ms. It
	// excludes pod scheduling and start, which envtest does not run.
	t.Logf("wake latency (instance create -> controller scale 1): %s", time.Since(created).Truncate(10*time.Millisecond))
}

// #1063: a definition whose controller rests moves to another version. The version arrives in the status, after
// the spec, and only that write says that the controller of the new version is the one to look after now.
func TestScaleToZeroEnvtestFollowsTheVersion(t *testing.T) {
	t.Attr("okf-feature", "scale-to-zero")
	yes := true
	e := startStzEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const next = "v2-0-0"
	crd := &apiextensionsv1.CustomResourceDefinition{}
	crdClient, err := client.New(e.cfg.Config, client.Options{Scheme: func() *runtime.Scheme {
		sc := runtime.NewScheme()
		_ = apiextensionsv1.AddToScheme(sc)
		return sc
	}()})
	if err != nil {
		t.Fatal(err)
	}
	if err := crdClient.Get(ctx, types.NamespacedName{Name: stzCompositionCRD().Name}, crd); err != nil {
		t.Fatal(err)
	}
	v2 := *crd.Spec.Versions[0].DeepCopy()
	v2.Name, v2.Storage = next, false
	crd.Spec.Versions = append(crd.Spec.Versions, v2)
	if err := crdClient.Update(ctx, crd); err != nil {
		t.Fatal(err)
	}

	first := e.controllerDeployment(t, 0)
	old := time.Now().Add(-time.Hour)
	cd := e.definition(t, "a", &yes, "2s", &old)
	mgr, err := ctrl.NewManager(e.cfg.Config, ctrl.Options{Scheme: e.kube.Scheme(), Metrics: metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: ptr.To(true)}})
	if err != nil {
		t.Fatal(err)
	}
	live, err := client.New(e.cfg.Config, client.Options{Scheme: mgr.GetScheme(), Mapper: mgr.GetRESTMapper()})
	if err != nil {
		t.Fatal(err)
	}
	if err := setupScaleToZero(mgr, live, logging.NewNopLogger(), func(schema.GroupVersionResource) (int32, error) { return 1, nil }, compositiondefinitionsv1alpha1.WrittenBy{}); err != nil {
		t.Fatal(err)
	}
	go func() { _ = mgr.Start(ctx) }()
	time.Sleep(3 * time.Second) // the passes of the start are over
	if r := e.replicas(t, first); r != 0 {
		t.Fatalf("control: replicas=%d with no instance, want 0", r)
	}

	// The new version's controller is there and runs; then the status names the version.
	gvr := stzGVR
	gvr.Version = next
	key := deploy.ControllerDeploymentKey(stzNS, gvr)
	d := &appsv1.Deployment{}
	if err := e.kube.Get(ctx, first, d); err != nil {
		t.Fatal(err)
	}
	d = &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}, Spec: *d.Spec.DeepCopy()}
	d.Spec.Replicas = ptr.To(int32(1))
	if err := e.kube.Create(ctx, d); err != nil {
		t.Fatal(err)
	}
	if err := e.kube.Get(ctx, client.ObjectKeyFromObject(cd), cd); err != nil {
		t.Fatal(err)
	}
	cd.Status.ApiVersion = stzGVK.Group + "/" + next
	if err := e.kube.Status().Update(ctx, cd); err != nil {
		t.Fatal(err)
	}
	until := func(want int32, what string) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); e.replicas(t, key) != want; time.Sleep(100 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: replicas=%d, want %d", what, e.replicas(t, key), want)
			}
		}
	}
	until(0, "the new version's controller has nothing to do")

	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: stzGVK.Group, Version: next, Kind: stzGVK.Kind})
	u.SetNamespace("default")
	u.SetName("first")
	u.SetLabels(map[string]string{labels.CompositionVersionLabel: next})
	if err := e.kube.Create(ctx, u); err != nil {
		t.Fatal(err)
	}
	until(1, "the first instance of the new version")
}

// stuckScale refuses to change a Deployment's scale, or to list, as long as it is told to.
type stuckScale struct {
	client.Client
	scale, list *bool
}

func (s stuckScale) List(ctx context.Context, l client.ObjectList, opts ...client.ListOption) error {
	if *s.list {
		return errRefused
	}
	return s.Client.List(ctx, l, opts...)
}

func (s stuckScale) SubResource(name string) client.SubResourceClient {
	return stuckScaleWriter{s.Client.SubResource(name), s.scale}
}

type stuckScaleWriter struct {
	client.SubResourceClient
	stuck *bool
}

func (s stuckScaleWriter) Patch(ctx context.Context, o client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
	if *s.stuck {
		return errRefused
	}
	return s.SubResourceClient.Patch(ctx, o, p, opts...)
}

// #1064: the definition says since when compositions wait for a controller that does not run, and nothing but
// an available pod, the last composition's end or opting out takes that back.
func TestScaleToZeroEnvtestSaysSinceWhenCompositionsWait(t *testing.T) {
	t.Attr("okf-feature", "scale-to-zero")
	yes := true
	old := time.Now().Add(-time.Hour)
	ctx := context.Background()
	available := func(t *testing.T, e *stzEnv, key types.NamespacedName, n int32) {
		t.Helper()
		d := &appsv1.Deployment{}
		if err := e.kube.Get(ctx, key, d); err != nil {
			t.Fatal(err)
		}
		d.Status.Replicas, d.Status.ReadyReplicas, d.Status.AvailableReplicas = n, n, n
		if err := e.kube.Status().Update(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	// The main reconciler says so of a controller that does not run.
	notReady := func(t *testing.T, e *stzEnv, cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
		t.Helper()
		if err := e.kube.Get(ctx, client.ObjectKeyFromObject(cd), cd); err != nil {
			t.Fatal(err)
		}
		cd.SetConditions(rtv1.Creating())
		if err := e.kube.Status().Update(ctx, cd); err != nil {
			t.Fatal(err)
		}
	}
	remove := func(t *testing.T, e *stzEnv, name string) {
		t.Helper()
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(stzGVK)
		u.SetNamespace("default")
		u.SetName(name)
		if err := e.kube.Delete(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	begin := time.Date(2026, 12, 24, 18, 0, 0, 0, time.UTC)

	t.Run("the controller cannot be scaled", func(t *testing.T) {
		e := startStzEnv(t)
		scale, list := true, false
		clock := begin
		e.r.now = func() time.Time { return clock }
		e.r.live = stuckScale{e.kube, &scale, &list}
		key := e.controllerDeployment(t, 0)
		cd := e.definition(t, "a", &yes, "10m", &old)

		// Nobody waits. No event is needed to look again.
		scale = false
		if res, st := e.reconcile(t, cd); st == nil || st.WaitingSince != nil || res.RequeueAfter != restingRecheck {
			t.Fatalf("at rest: status %+v, again after %s, want no waitingSince and %s", st, res.RequeueAfter, restingRecheck)
		}
		scale = true

		since := func(what string, want time.Time) {
			t.Helper()
			res, st := e.reconcile(t, cd)
			if st == nil || st.WaitingSince == nil || !st.WaitingSince.Time.Equal(want) || res.RequeueAfter != waitingRecheck {
				t.Fatalf("%s: status %+v, again after %s, want waitingSince %s and %s", what, st, res.RequeueAfter, want, waitingRecheck)
			}
		}
		e.instance(t, "one")
		since("the first look", begin)
		if r := e.replicas(t, key); r != 0 {
			t.Fatalf("premise: the controller was scaled to %d", r)
		}
		notReady(t, e, cd)
		clock = begin.Add(time.Minute)
		since("a minute later, and the definition is not Ready", begin)
		// core-provider restarts, and cannot even list for a while.
		e.r = &scaleToZeroReconciler{kube: e.r.kube, live: e.r.live, log: e.r.log, now: e.r.now, active: e.r.active}
		list = true
		since("after a restart, without an answer", begin)
		list = false
		since("after a restart", begin)

		scale = false
		clock = begin.Add(2 * time.Minute)
		since("scaled, without a pod", begin)
		if r := e.replicas(t, key); r != 1 {
			t.Fatalf("replicas = %d, want 1", r)
		}
		available(t, e, key, 1)
		if res, st := e.reconcile(t, cd); st == nil || st.WaitingSince != nil || res.RequeueAfter != 0 {
			t.Errorf("with a pod: status %+v, again after %s, want no waitingSince", st, res.RequeueAfter)
		}
	})

	t.Run("the last composition goes while it waits", func(t *testing.T) {
		e := startStzEnv(t)
		scale, list := true, false
		e.r.live = stuckScale{e.kube, &scale, &list}
		e.controllerDeployment(t, 0)
		cd := e.definition(t, "a", &yes, "10m", &old)
		e.instance(t, "one")
		e.instance(t, "two")
		if _, st := e.reconcile(t, cd); st == nil || st.WaitingSince == nil {
			t.Fatalf("premise: status %+v, want waitingSince", st)
		}
		notReady(t, e, cd)
		remove(t, e, "one")
		if _, st := e.reconcile(t, cd); st == nil || st.WaitingSince == nil {
			t.Fatalf("one is left: status %+v, want waitingSince", st)
		}
		remove(t, e, "two")
		if _, st := e.reconcile(t, cd); st == nil || st.WaitingSince != nil {
			t.Errorf("none is left: status %+v, want no waitingSince", st)
		}
	})
}
