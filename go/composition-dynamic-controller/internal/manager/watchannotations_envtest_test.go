//go:build envtest

// An annotation-only edit (same spec, new resourceVersion) reaches the reconciler at once for every
// annotation the controller watches, and an annotation nobody watches does not. The controller is the
// one Build returns, run by Run against a real apiserver; only its handler is replaced by a stub.
//
// WHAT IS ASSERTED is the runtime's own "Adding ... event to queue" log line (queuedLog), which names
// the event the informer queued and the annotation that caused it. It is NOT a count of handler calls.
// That was the first instrument, and it was wrong in both directions: under envtest the runtime has no
// in-cluster config, so every pass fails ("Cannot update status") and is requeued with the rate-limited
// backoff 1s, 2s, 4s, 8s, 16s. That chain outlives any settle window shorter than 16s, so a retry of an
// EARLIER event landed inside the next step's window and read as the edit under test: a mutant that
// dropped hooks-unverified (or interrupted-install-recovery) from watchedAnnotations() still passed its
// SET step, and failed only the removal. The unwatched control passed by timing luck, the tail call
// falling outside its 3s window. A queue line is attributable to one edit; a handler call is not.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use -p path 1.36.0) \
//	go test -tags envtest ./internal/manager/ -run AnnotationOnlyEdits -v
package manager

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/envtestreap"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	cdcmeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	"github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	urlogging "github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	urmeta "github.com/krateo-platformops/unstructured-runtime/pkg/meta"
)

// stub is the handler: it answers "exists, up to date" and counts nothing (see the header).
type stub struct{}

func (stub) Observe(context.Context, *unstructured.Unstructured) (controller.ExternalObservation, error) {
	return controller.ExternalObservation{ResourceExists: true, ResourceUpToDate: true}, nil
}
func (stub) Create(context.Context, *unstructured.Unstructured) error { return nil }
func (stub) Update(context.Context, *unstructured.Unstructured) error { return nil }
func (stub) Delete(context.Context, *unstructured.Unstructured) error { return nil }

// queuedLog records the runtime's own "Adding ... event to queue" lines, the one place the runtime says
// which event the informer queued and why. A handler call is NOT that evidence: the handler fails here
// (the runtime has no in-cluster config under envtest), and a failed pass is requeued with backoff
// 1s, 2s, 4s, 8s, 16s, so a call can land seconds to half a minute after the edit that is under test,
// from an earlier event, and no quiet window shorter than the longest gap can tell it from a new event.
type queuedLog struct {
	mu    sync.Mutex
	lines []string // "<message> annotation=<key>" for each queued event
}

func (q *queuedLog) Enabled(context.Context, slog.Level) bool { return true }
func (q *queuedLog) WithAttrs([]slog.Attr) slog.Handler       { return q }
func (q *queuedLog) WithGroup(string) slog.Handler            { return q }
func (q *queuedLog) Handle(_ context.Context, r slog.Record) error {
	if !strings.HasPrefix(r.Message, "Adding ") {
		return nil
	}
	line := r.Message
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "annotation" {
			line += " annotation=" + a.Value.String()
		}
		return true
	})
	q.mu.Lock()
	q.lines = append(q.lines, line)
	q.mu.Unlock()
	return nil
}

// count is the number of queued events whose line contains sub ("" counts every one).
func (q *queuedLog) count(sub string) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := 0
	for _, l := range q.lines {
		if strings.Contains(l, sub) {
			n++
		}
	}
	return n
}

func TestEnvtest_AnnotationOnlyEditsReachTheReconciler(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS unset")
	}
	env := &envtest.Environment{}
	cfg, err := envtestreap.Start(env)
	if err != nil {
		t.Fatalf("start envtest apiserver: %v", err)
	}
	defer func() { _ = envtestreap.Stop(env) }()
	ctx := context.Background()
	if _, err := apiextclient.NewForConfigOrDie(cfg).ApiextensionsV1().CustomResourceDefinitions().Create(ctx, compositionCRD(fireworks, "FireworksApp"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	dyn := dynamic.NewForConfigOrDie(cfg)
	eventually(t, "CRD served", func() bool { _, err := dyn.Resource(fireworks).List(ctx, metav1.ListOptions{}); return err == nil })

	// A resync far past the test, so that nothing but an event can queue one.
	p := testProcess()
	p.Config = cfg
	p.ResyncInterval = time.Hour
	q := &queuedLog{}
	p.Log = urlogging.NewSlogLogger(slog.New(q))
	built, err := Build(ctx, p, []Member{{GVR: fireworks}})
	if err != nil {
		t.Fatal(err)
	}
	built[0].Controller.SetExternalClient(stub{})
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
	// Control: the creation itself is logged as a queued event, so this instrument sees queue lines at all.
	eventually(t, "the creation was queued", func() bool { return q.count("Adding Observe event to queue") > 0 })

	// The control: an annotation nobody watches, set and removed, queues nothing.
	one := "1"
	before := q.count("")
	patch("example.com/x", &one)
	patch("example.com/x", nil)
	time.Sleep(3 * time.Second)
	if got := q.count(""); got != before {
		t.Fatalf("an unwatched annotation queued an event (%d -> %d): the instrument cannot tell watched from unwatched", before, got)
	}

	// The ones this controller adds, then the runtime's management-policy and deletion-policy ones, which must still fire.
	// krateo.io/paused is the runtime's too but is not covered: a paused object is
	// answered by the runtime before the handler is called, and this stub cannot show that.
	for _, c := range []struct{ key, value string }{
		{cdcmeta.AnnotationKeyReconciliationGracefullyPaused, "2026-12-05T00:00:00Z"},
		{cdcmeta.AnnotationKeyHooksUnverified, "2026-12-05T00:00:00Z"},
		{cdcmeta.AnnotationKeyInterruptedInstallRecovery, cdcmeta.InterruptedInstallRecoveryManual},
		{cdcmeta.AnnotationKeyReconcileRequestedAt, "2026-12-19T00:00:00Z"}, // #964
		{urmeta.AnnotationKeyManagementPolicy, urmeta.ManagementPolicyObserve},
		{urmeta.AnnotationKeyDeletionPolicy, string(urmeta.DeletionPolicyDelete)},
	} {
		val := c.value
		for _, step := range []struct {
			what string
			v    *string
		}{{"set", &val}, {"removal", nil}} {
			// The queued event is asserted, not a handler call: see queuedLog.
			before := q.count("annotation change annotation=" + c.key)
			patch(c.key, step.v)
			eventually(t, c.key+" "+step.what+" queued an event without waiting for a resync", func() bool { return q.count("annotation change annotation="+c.key) > before })
		}
	}
}
