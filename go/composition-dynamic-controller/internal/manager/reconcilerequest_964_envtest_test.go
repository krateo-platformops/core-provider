//go:build envtest

// #964, against a real apiserver and the real unstructured-runtime controller Build returns; only the
// handler is a stub.
//
//   - A request written WHILE a pass is in flight is handled by a later pass, not dropped. The runtime
//     parks an event that arrives for an object whose pass is running (objectGate.begin, worker.go
//     processNext: `c.objects.begin`), and requeues it when that pass ends (`c.objects.end`, after
//     `c.items.Delete(dig)`). The annotation watch queues its event WITHOUT the `items` digest dedup
//     (controller.go UpdateFunc: queue.AddWithOpts, no LoadOrStore), which is what would otherwise drop
//     it, since the in-flight pass's digest stays stored until processItem returns.
//   - A paused composition runs no pass: the runtime answers it before any handler call.
//
// WHY THE ASSERTION IS A TIMING ONE. Under envtest the runtime has no in-cluster config, so every pass
// ends in a failed status write and is requeued with a backoff that starts at 1s (see
// watchannotations_envtest_test.go). A second Observe that starts within a fraction of a second of the
// first pass ending is therefore the parked request, not a retry; the test also records the token each
// Observe read, so it says what the later pass saw.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use -p path 1.36.0) \
//	go test -tags envtest ./internal/manager/ -run Envtest_964 -v
package manager

import (
	"context"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/envtestreap"
	cdcmeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	"github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	urlogging "github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	urmeta "github.com/krateo-platformops/unstructured-runtime/pkg/meta"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// tokenStub records the request token each Observe read from the object it was handed, and holds the
// FIRST Observe open until release is closed.
type tokenStub struct {
	mu      sync.Mutex
	seen    []string
	at      []time.Time
	started chan struct{}
	release chan struct{}
}

func (s *tokenStub) Observe(_ context.Context, mg *unstructured.Unstructured) (controller.ExternalObservation, error) {
	s.mu.Lock()
	s.seen = append(s.seen, mg.GetAnnotations()[cdcmeta.AnnotationKeyReconcileRequestedAt])
	s.at = append(s.at, time.Now())
	first := len(s.seen) == 1
	s.mu.Unlock()
	if first && s.started != nil {
		close(s.started)
		<-s.release
	}
	return controller.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
}
func (*tokenStub) Create(context.Context, *unstructured.Unstructured) error { return nil }
func (*tokenStub) Update(context.Context, *unstructured.Unstructured) error { return nil }
func (*tokenStub) Delete(context.Context, *unstructured.Unstructured) error { return nil }

func (s *tokenStub) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.seen)
}

type env964 struct {
	dyn   dynamic.Interface
	q     *queuedLog
	stub  *tokenStub
	stop  func()
	patch func(name, key string, value *string)
}

// start964 runs a controller for one FireworksApp CRD with a resync far past the test, so that only an
// event can queue a pass, and creates the composition `name` with the given extra annotations.
func start964(t *testing.T, stub *tokenStub, name string, annotations map[string]any) *env964 {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS unset")
	}
	env := &envtest.Environment{}
	cfg, err := envtestreap.Start(env)
	if err != nil {
		t.Fatalf("start envtest apiserver: %v", err)
	}
	ctx := context.Background()
	if _, err := apiextclient.NewForConfigOrDie(cfg).ApiextensionsV1().CustomResourceDefinitions().Create(ctx, compositionCRD(fireworks, "FireworksApp"), metav1.CreateOptions{}); err != nil {
		_ = envtestreap.Stop(env)
		t.Fatal(err)
	}
	dyn := dynamic.NewForConfigOrDie(cfg)
	eventually(t, "CRD served", func() bool { _, err := dyn.Resource(fireworks).List(ctx, metav1.ListOptions{}); return err == nil })

	p := testProcess()
	p.Config = cfg
	p.ResyncInterval = time.Hour
	q := &queuedLog{}
	p.Log = urlogging.NewSlogLogger(slog.New(q))
	built, err := Build(ctx, p, []Member{{GVR: fireworks}})
	if err != nil {
		_ = envtestreap.Stop(env)
		t.Fatal(err)
	}
	built[0].Controller.SetExternalClient(stub)
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- Run(runCtx, p, built) }()
	e := &env964{dyn: dyn, q: q, stub: stub}
	e.stop = func() { cancel(); <-done; _ = envtestreap.Stop(env) }
	eventually(t, "the controller listed", func() bool { return built[0].Controller.ReadyzCheck(nil) == nil })
	time.Sleep(time.Second) // past informer startup, as watchannotations_envtest_test.go explains

	e.patch = func(name, key string, value *string) {
		t.Helper()
		body := `{"metadata":{"annotations":{"` + key + `":null}}}`
		if value != nil {
			body = `{"metadata":{"annotations":{"` + key + `":"` + *value + `"}}}`
		}
		if _, err := dyn.Resource(fireworks).Namespace("default").Patch(ctx, name, types.MergePatchType, []byte(body), metav1.PatchOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	meta := map[string]any{"name": name, "namespace": "default",
		"finalizers": []any{"composition.krateo.io/finalizer"}, /* the runtime adds it through an in-cluster client */
		"labels":     map[string]any{cdcmeta.CompositionVersionLabel: fireworks.Version}}
	if annotations != nil {
		meta["annotations"] = annotations
	}
	cr := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": fireworks.GroupVersion().String(), "kind": "FireworksApp",
		"metadata": meta, "spec": map[string]any{"x": "1"},
	}}
	if _, err := dyn.Resource(fireworks).Namespace("default").Create(ctx, cr, metav1.CreateOptions{}); err != nil {
		e.stop()
		t.Fatal(err)
	}
	return e
}

const reqLine964 = "annotation change annotation=" + cdcmeta.AnnotationKeyReconcileRequestedAt

func TestEnvtest_964_ARequestWrittenDuringAPassIsHandledByALaterPass(t *testing.T) {
	t.Attr("okf-feature", "reconcile-on-demand")
	stub := &tokenStub{started: make(chan struct{}), release: make(chan struct{})}
	e := start964(t, stub, "a", nil)
	defer e.stop()
	select {
	case <-stub.started:
	case <-time.After(30 * time.Second):
		t.Fatal("the first Observe never started")
	}
	// The pass is in flight and read no request. A person now asks for a reconcile.
	token := "2026-12-19T10:00:00Z"
	e.patch("a", cdcmeta.AnnotationKeyReconcileRequestedAt, &token)
	eventually(t, "the request was queued while the pass was in flight", func() bool { return e.q.count(reqLine964) == 1 })

	// One pass per object: the request is PARKED, not run beside the in-flight pass.
	time.Sleep(300 * time.Millisecond)
	if n := stub.calls(); n != 1 {
		t.Fatalf("%d Observes ran while the first was in flight, want 1 (the request must be parked behind it)", n)
	}
	released := time.Now()
	close(stub.release)

	eventually(t, "a later pass ran", func() bool { return stub.calls() >= 2 })
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if stub.seen[0] != "" {
		t.Fatalf("premise: the first pass read %q, want no request", stub.seen[0])
	}
	if stub.seen[1] != token {
		t.Errorf("the later pass read %q, want %q", stub.seen[1], token)
	}
	// Faster than the failure backoff (1s): the parked event, not a retry of the first pass.
	if d := stub.at[1].Sub(released); d > 900*time.Millisecond {
		t.Errorf("the later pass started %v after the first ended: that is a retry's timing, not the parked request's", d)
	}
}

func TestEnvtest_964_APausedCompositionRunsNoPass(t *testing.T) {
	t.Attr("okf-feature", "pause-composition")
	t.Attr("okf-feature", "reconcile-on-demand")
	stub := &tokenStub{}
	e := start964(t, stub, "p", map[string]any{urmeta.AnnotationKeyReconciliationPaused: "true"})
	defer e.stop()
	token := "2026-12-19T11:00:00Z"
	e.patch("p", cdcmeta.AnnotationKeyReconcileRequestedAt, &token)
	// The request is queued (the control: the event reached the runtime) and still no handler call happens.
	eventually(t, "the request was queued", func() bool { return e.q.count(reqLine964) == 1 })
	time.Sleep(3 * time.Second)
	if n := stub.calls(); n != 0 {
		t.Fatalf("a paused composition ran %d handler passes", n)
	}
	got, err := e.dyn.Resource(fireworks).Namespace("default").Get(context.Background(), "p", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if v, ok, _ := unstructured.NestedString(got.Object, "status", "lastReconcileRequest"); ok {
		t.Errorf("a paused composition echoed the request: status.lastReconcileRequest = %q", v)
	}
	// Control: resumed, the same object runs a pass and reads the token, so a silent stub is not "never wired".
	e.patch("p", urmeta.AnnotationKeyReconciliationPaused, nil)
	eventually(t, "the resumed composition ran a pass", func() bool { return stub.calls() >= 1 })
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if stub.seen[0] != token {
		t.Errorf("the resumed pass read %q, want %q", stub.seen[0], token)
	}
}
