//go:build envtest

// core-provider#885 (b): the definition's controller is woken by the Roles it reports on. The sources are
// the real ones (definitionControllerBuilder, which Setup builds the controller from) against a
// recording reconciler, so the only thing that can wake the definition here is a watch; a poll is not
// running.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use 1.36.0 -p path) \
//	go test -tags envtest ./internal/controllers/compositiondefinitions/ -run ApiRefRoleWake885b -v
package compositiondefinitions

import (
	"context"
	"sync"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/core-provider/internal/tools/restactionrbac"
	"github.com/krateo-platformops/plumbing/labels"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// wakeBound is how long after the Roles reconciler applies the definition must be enqueued. A watch
// delivers in milliseconds; the production poll is 3 minutes (main.go --poll) and the recording
// reconciler here does not poll at all, so a definition enqueued within this bound was woken by the
// Roles, and 10s is two orders of magnitude under the poll it replaces yet far above watch latency on
// a loaded machine.
const wakeBound = 10 * time.Second

func TestApiRefRoleWake885bEnvtest(t *testing.T) {
	oldNS := ManagementNamespace
	t.Cleanup(func() { ManagementNamespace = oldNS })
	e := startStzEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sp := newRBAC691Snowplow(t)
	oldURL := SnowplowURL
	SnowplowURL = sp.srv.URL
	t.Cleanup(func() { SnowplowURL = oldURL })
	dyn := dynamic.NewForConfigOrDie(e.cfg.Config)

	raCRD := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "restactions.templates.krateo.io"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "templates.krateo.io", Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "restactions", Singular: "restaction", Kind: "RESTAction", ListKind: "RESTActionList"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: ptr.To(true)}}}},
		},
	}
	if _, err := envtest.InstallCRDs(e.cfg.Config, envtest.CRDInstallOptions{CRDs: []*apiextensionsv1.CustomResourceDefinition{raCRD}}); err != nil {
		t.Fatal(err)
	}
	if err := e.kube.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-a"}}); err != nil {
		t.Fatal(err)
	}
	eventually691(t, "the RESTAction CRD is served", func() bool {
		ra := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "templates.krateo.io/v1", "kind": "RESTAction",
			"metadata": map[string]any{"name": "ra", "namespace": "krateo-system"}, "spec": map[string]any{}}}
		err := e.kube.Create(ctx, ra)
		return err == nil || apierrors.IsAlreadyExists(err)
	})
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "d"}}
	cd.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: "oci://example/charts/fireworks", Version: "1.0.0"}
	cd.Spec.ApiRef = &compositiondefinitionsv1alpha1.ApiReference{Name: "ra", Namespace: "krateo-system"}
	if err := e.kube.Create(ctx, cd); err != nil {
		t.Fatal(err)
	}
	cd.Status.ApiVersion, cd.Status.Kind, cd.Status.Resource = stzGVK.GroupVersion().String(), stzGVK.Kind, stzGVR.Resource
	if err := e.kube.Status().Update(ctx, cd); err != nil {
		t.Fatal(err)
	}
	name := deploy.ApiRefRBACName(stzGVR)
	crb := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name},
		Subjects: []rbacv1.Subject{{Kind: rbacv1.GroupKind, Name: "krateo:cdc:fireworksapps", APIGroup: rbacv1.GroupName}},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name}}
	if err := e.kube.Create(ctx, crb); err != nil {
		t.Fatal(err)
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(stzGVK)
	u.SetNamespace("team-a")
	u.SetName("c1")
	u.SetLabels(map[string]string{labels.CompositionVersionLabel: stzVersion})
	if err := e.kube.Create(ctx, u); err != nil {
		t.Fatal(err)
	}

	// A manager whose cache holds only the apiRef-labelled Roles and RoleBindings, as main.go's does.
	req, err := k8slabels.NewRequirement(deploy.ApiRefRBACLabel, selection.Exists, nil)
	if err != nil {
		t.Fatal(err)
	}
	sel := k8slabels.NewSelector().Add(*req)
	mgr, err := ctrl.NewManager(e.cfg.Config, ctrl.Options{Scheme: scheme885b(t), Metrics: metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
			&rbacv1.Role{}: {Label: sel}, &rbacv1.RoleBinding{}: {Label: sel}}}})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var woken []time.Time
	rec := reconcile.Func(func(_ context.Context, r reconcile.Request) (reconcile.Result, error) {
		if r.NamespacedName == (types.NamespacedName{Namespace: "default", Name: "d"}) {
			mu.Lock()
			woken = append(woken, time.Now())
			mu.Unlock()
		}
		return reconcile.Result{}, nil
	})
	leases := newLeaseClock(nil, deploy.OwnershipLeaseTimings{Duration: 30 * time.Second, RenewDeadline: 20 * time.Second, RetryPeriod: 5 * time.Second})
	if err := definitionControllerBuilder(mgr, "cd-wake-885b", Options{}, mgr.GetClient(), leases).Complete(rec); err != nil {
		t.Fatal(err)
	}
	go func() { _ = mgr.Start(ctx) }()
	if !mgr.GetCache().WaitForCacheSync(ctx) {
		t.Fatal("cache did not sync")
	}
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(woken) }
	// The initial reconcile of the definition, then quiet: nothing else wakes it.
	eventually691(t, "the definition's initial reconcile", func() bool { return count() >= 1 })
	time.Sleep(2 * time.Second)
	before := count()

	// The Roles reconciler applies the plan's Roles.
	r := &apiRefRolesReconciler{kube: mgr.GetClient(), dyn: dyn, cache: mgr.GetCache(), log: logging.NewNopLogger(),
		planner: newAPIRefPlanner(dyn, func() *restactionrbac.Client { return restactionrbac.New(sp.srv.URL) })}
	_ = watchesFor(r.cache).Ensure(stzGVK, watchSubscriberApiRefRoles, func() error { return nil })
	applied := time.Now()
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "d"}}); err != nil {
		t.Fatal(err)
	}
	deadline := applied.Add(wakeBound)
	for count() == before {
		if time.Now().After(deadline) {
			t.Fatalf("the definition was not enqueued within %s of the Roles reconciler applying its Roles: ApiRefRBACComplete would wait for the next poll (3m in production)", wakeBound)
		}
		time.Sleep(50 * time.Millisecond)
	}
	mu.Lock()
	latency := woken[before].Sub(applied)
	mu.Unlock()
	// What the woken definition then reads, through the label-restricted cache, is the True reason.
	live := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	if err := e.kube.Get(ctx, types.NamespacedName{Namespace: "default", Name: "d"}, live); err != nil {
		t.Fatal(err)
	}
	ext := &external{planner: r.planner, kube: mgr.GetClient()}
	if err := ext.planApiRef(ctx, live, stzGVR, &deploy.DeployOptions{}); err != nil {
		t.Fatal(err)
	}
	ext.recordApiRef(live, nil)
	if c := live.GetCondition(conditionTypeApiRefRBACComplete); c.Reason != "ReadSetResolved" || string(c.Status) != "True" {
		t.Fatalf("after the wake the definition reads %s/%s (%s), want True/ReadSetResolved", c.Status, c.Reason, c.Message)
	}
	t.Logf("the definition was enqueued %s after the Roles were applied (bound %s)", latency, wakeBound)
}
