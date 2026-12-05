//go:build envtest

// An annotation-only edit (same spec, new resourceVersion) reaches the reconciler at once for every
// annotation the controller watches, and an annotation nobody watches does not. The controller is the
// one Build returns, run by Run against a real apiserver; only its handler is replaced by a recorder.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use -p path 1.36.0) \
//	go test -tags envtest ./internal/manager/ -run AnnotationOnlyEdits -v
package manager

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	cdcmeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	"github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	urmeta "github.com/krateo-platformops/unstructured-runtime/pkg/meta"
)

// recorder is the handler: it counts the calls the runtime makes, and answers "exists, up to date" so
// that nothing but an event makes it be called again.
type recorder struct {
	mu    sync.Mutex
	calls int
}

func (r *recorder) hit() { r.mu.Lock(); r.calls++; r.mu.Unlock() }
func (r *recorder) n() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}
func (r *recorder) Observe(context.Context, *unstructured.Unstructured) (controller.ExternalObservation, error) {
	r.hit()
	return controller.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
}
func (r *recorder) Create(context.Context, *unstructured.Unstructured) error { r.hit(); return nil }
func (r *recorder) Update(context.Context, *unstructured.Unstructured) error { r.hit(); return nil }
func (r *recorder) Delete(context.Context, *unstructured.Unstructured) error { r.hit(); return nil }

func TestEnvtest_AnnotationOnlyEditsReachTheReconciler(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS unset")
	}
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest apiserver: %v", err)
	}
	defer func() { _ = env.Stop() }()
	ctx := context.Background()
	if _, err := apiextclient.NewForConfigOrDie(cfg).ApiextensionsV1().CustomResourceDefinitions().Create(ctx, compositionCRD(fireworks, "FireworksApp"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	dyn := dynamic.NewForConfigOrDie(cfg)
	eventually(t, "CRD served", func() bool { _, err := dyn.Resource(fireworks).List(ctx, metav1.ListOptions{}); return err == nil })

	// A resync far past the test, so that nothing but an event can make the handler run again.
	p := testProcess()
	p.Config = cfg
	p.ResyncInterval = time.Hour
	built, err := Build(ctx, p, []Member{{GVR: fireworks}})
	if err != nil {
		t.Fatal(err)
	}
	rec := &recorder{}
	built[0].Controller.SetExternalClient(rec)
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- Run(runCtx, p, built) }()
	defer func() { stop(); <-done }()
	eventually(t, "the controller listed", func() bool { return built[0].Controller.ReadyzCheck(nil) == nil })
	time.Sleep(time.Second) // past informer startup, as TestEnvtest_TwoMembersInOneProcess explains

	cr := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": fireworks.GroupVersion().String(), "kind": "FireworksApp",
		"metadata": map[string]any{"name": "a", "finalizers": []any{"composition.krateo.io/finalizer"} /* the runtime adds it through an in-cluster client */, "namespace": "default", "labels": map[string]any{cdcmeta.CompositionVersionLabel: fireworks.Version}},
		"spec":     map[string]any{"x": "1"},
	}}
	if _, err := dyn.Resource(fireworks).Namespace("default").Create(ctx, cr, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	// settle waits until the handler has been quiet for 8s: the creation and whatever it queued (the
	// runtime's post-write confirmation comes 5s after a write, so a shorter quiet reads it as an event).
	settle := func() {
		t.Helper()
		last, since := rec.n(), time.Now()
		for time.Since(since) < 8*time.Second {
			time.Sleep(100 * time.Millisecond)
			if n := rec.n(); n != last {
				last, since = n, time.Now()
			}
		}
	}
	// patch sets the annotation, or removes it when value is nil: an annotation-only update, the spec
	// untouched, so the runtime sees a new resourceVersion and the same spec.
	patch := func(key string, value *string) {
		t.Helper()
		body := `{"metadata":{"annotations":{"` + key + `":null}}}`
		if value != nil {
			body = `{"metadata":{"annotations":{"` + key + `":"` + *value + `"}}}`
		}
		if _, err := dyn.Resource(fireworks).Namespace("default").Patch(ctx, "a", types.MergePatchType, []byte(body), metav1.PatchOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	settle()
	if rec.n() == 0 {
		t.Fatal("control: the creation itself never reached the handler, so this instrument sees nothing")
	}

	// The control: an annotation nobody watches, set and removed, queues nothing.
	one := "1"
	before := rec.n()
	patch("example.com/x", &one)
	patch("example.com/x", nil)
	time.Sleep(3 * time.Second)
	if got := rec.n(); got != before {
		t.Fatalf("an unwatched annotation reached the handler (%d -> %d): the instrument cannot tell watched from unwatched", before, got)
	}

	// The ones this controller adds, then the runtime's management-policy and deletion-policy ones, which must still fire.
	// krateo.io/paused is the runtime's too but cannot be read through this handler: a paused object
	// is answered by the runtime before the handler is called, so a count of handler calls is blind to it.
	for _, c := range []struct{ key, value string }{
		{cdcmeta.AnnotationKeyReconciliationGracefullyPaused, "2026-12-05T00:00:00Z"},
		{cdcmeta.AnnotationKeyHooksUnverified, "2026-12-05T00:00:00Z"},
		{cdcmeta.AnnotationKeyInterruptedInstallRecovery, cdcmeta.InterruptedInstallRecoveryManual},
		{urmeta.AnnotationKeyManagementPolicy, urmeta.ManagementPolicyObserve},
		{urmeta.AnnotationKeyDeletionPolicy, string(urmeta.DeletionPolicyDelete)},
	} {
		val := c.value
		for _, step := range []struct {
			what string
			v    *string
		}{{"set", &val}, {"removal", nil}} {
			settle()
			before := rec.n()
			patch(c.key, step.v)
			eventually(t, c.key+" "+step.what+" reached the handler without waiting for a resync", func() bool { return rec.n() > before })
		}
	}
}
