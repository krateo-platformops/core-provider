//go:build envtest

// #885 d against a real apiserver and the real manager cache: three subscribers ride one metadata
// informer per GVK, retiring v1 must stop v1's informer without touching v2's, and a re-serve of v1
// must bring all three back. The subscribers here are test controllers, one per real subscriber name,
// each with its own source.Kind on the SAME cache exactly as the three reconcilers do.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use 1.36.0 -p path) \
//	go test -tags envtest ./internal/controllers/compositiondefinitions/ -run CompositionWatchesEnvtest -v
package compositiondefinitions

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/krateo-platformops/core-provider/internal/envtestreap"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

func cw885CRD() *apiextensionsv1.CustomResourceDefinition {
	ver := func(name string, storage bool) apiextensionsv1.CustomResourceDefinitionVersion {
		return apiextensionsv1.CustomResourceDefinitionVersion{Name: name, Served: true, Storage: storage,
			Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
				Type: "object", XPreserveUnknownFields: ptr.To(true)}}}
	}
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "fireworksapps." + cw885Group},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: cw885Group, Scope: apiextensionsv1.NamespaceScoped,
			Names:    apiextensionsv1.CustomResourceDefinitionNames{Plural: "fireworksapps", Singular: "fireworksapp", Kind: "FireworksApp", ListKind: "FireworksAppList"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{ver(cw885V1.Version, false), ver(cw885V2.Version, true)},
		},
	}
}

type cw885Seen struct {
	mu   sync.Mutex
	seen map[string]map[string]bool // subscriber -> instance name
}

func (s *cw885Seen) add(sub, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen[sub] == nil {
		s.seen[sub] = map[string]bool{}
	}
	s.seen[sub][name] = true
}

func (s *cw885Seen) has(sub, name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seen[sub][name]
}

func TestCompositionWatchesEnvtest_RetireV1KeepsV2AndReserveReregisters(t *testing.T) {
	env := &envtest.Environment{CRDs: []*apiextensionsv1.CustomResourceDefinition{cw885CRD()}}
	cfg, err := envtestreap.Start(env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = envtestreap.Stop(env) })

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{Metrics: metricsserver.Options{BindAddress: "0"}})
	if err != nil {
		t.Fatal(err)
	}
	seen := &cw885Seen{seen: map[string]map[string]bool{}}
	w := watchesFor(mgr.GetCache())

	// One controller per subscriber, as the three reconcilers each own one. Each registers through the
	// shared owner, with its own source.Kind on the shared cache.
	ctrls := map[string]controller.Controller{}
	for _, name := range allSubscribers885 {
		c, err := controller.New("cw885-"+name, mgr, controller.Options{
			SkipNameValidation: ptr.To(true),
			Reconciler:         reconcile.Func(func(context.Context, reconcile.Request) (reconcile.Result, error) { return reconcile.Result{}, nil }),
		})
		if err != nil {
			t.Fatal(err)
		}
		ctrls[name] = c
	}
	watch := func(gvk schema.GroupVersionKind) {
		t.Helper()
		for _, name := range allSubscribers885 {
			name := name
			err := w.Ensure(gvk, name, func() error {
				obj := &metav1.PartialObjectMetadata{}
				obj.SetGroupVersionKind(gvk)
				return ctrls[name].Watch(source.Kind[client.Object](mgr.GetCache(), obj, handler.Funcs{
					CreateFunc: func(_ context.Context, e event.CreateEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
						seen.add(name, gvk.Version+"/"+e.Object.GetName()) // keyed by the informer that saw it: an instance made at v1 is also served at v2
					},
				}))
			})
			if err != nil {
				t.Fatal(err)
			}
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = mgr.Start(ctx) }()
	if !mgr.GetCache().WaitForCacheSync(ctx) {
		t.Fatal("cache did not start")
	}

	kube, err := client.New(cfg, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := kube.Create(ctx, &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]interface{}{"name": "cw885"}}}); err != nil {
		t.Fatal(err)
	}
	instance := func(gvk schema.GroupVersionKind, name string) {
		t.Helper()
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(gvk)
		u.SetNamespace("cw885")
		u.SetName(name)
		if err := kube.Create(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	waitAll := func(gvk schema.GroupVersionKind, name, why string) {
		name = gvk.Version + "/" + name
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			ok := true
			for _, s := range allSubscribers885 {
				ok = ok && seen.has(s, name)
			}
			if ok {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: instance %q not seen by every subscriber within 30s (apirefroles=%v scaletozero=%v rbacgranter=%v)", why, name,
					seen.has(watchSubscriberApiRefRoles, name), seen.has(watchSubscriberScaleToZero, name), seen.has(watchSubscriberRBACGranter, name))
			}
			time.Sleep(100 * time.Millisecond)
		}
	}

	// v1 and v2 served and watched: every subscriber sees an instance of each.
	watch(cw885V1)
	watch(cw885V2)
	instance(cw885V1, "v1-before")
	instance(cw885V2, "v2-before")
	waitAll(cw885V1, "v1-before", "control, v1 watched")
	waitAll(cw885V2, "v2-before", "control, v2 watched")

	// RETIRE v1. The CRD still serves it, so a v1 instance created now would reach a live watch if the
	// informer were still there: its absence of events is the informer being gone.
	if err := w.Retire(ctx, cw885V1); err != nil {
		t.Fatal(err)
	}
	for _, s := range allSubscribers885 {
		if w.Registered(cw885V1, s) {
			t.Errorf("%s still registered on v1 after Retire", s)
		}
		if !w.Registered(cw885V2, s) {
			t.Errorf("%s lost its v2 registration", s)
		}
	}
	time.Sleep(2 * time.Second) // the informer winds down asynchronously after its stop channel closes
	instance(cw885V1, "v1-after-retire")
	instance(cw885V2, "v2-after-retire")
	// v2 still fires for all three: removing v1's informer did not touch v2's.
	waitAll(cw885V2, "v2-after-retire", "v2 after v1 retired")
	time.Sleep(2 * time.Second) // v2, created after v1, was seen: v1 had every chance too
	for _, s := range allSubscribers885 {
		if seen.has(s, cw885V1.Version+"/v1-after-retire") {
			t.Errorf("%s saw a v1 instance created after v1 was retired: its watch is still live", s)
		}
	}

	// RE-SERVE v1: Ensure registers all three again, and an instance made after it is seen by all.
	watch(cw885V1)
	instance(cw885V1, "v1-after-reserve")
	waitAll(cw885V1, "v1-after-reserve", "v1 re-served")
}
