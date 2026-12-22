package composition

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
)

// #964. The pass that handles krateo.io/reconcile-requested-at echoes the token it READ in its own status
// write. These tests run updateStatus, the funnel every status write goes through, against a fake API server
// that stores what is sent, with the ctx the entry points build.

const (
	echoKey964 = "lastReconcileRequest"
	timeKey964 = "lastReconcileRequestTime"
	oldTime964 = "2026-01-02T03:04:05Z"
)

func requested964(token string) *unstructured.Unstructured {
	u := srPortal("1", "x")
	if token != "" {
		u.SetAnnotations(map[string]string{compositionMeta.AnnotationKeyReconcileRequestedAt: token})
	}
	return u
}

func withEcho964(u *unstructured.Unstructured, token string) *unstructured.Unstructured {
	_ = unstructured.SetNestedField(u.Object, token, "status", echoKey964)
	_ = unstructured.SetNestedField(u.Object, oldTime964, "status", timeKey964)
	return u
}

// writePass964 runs ONE status write as a pass does: the entry point captures the token from the object it
// was handed (mg), then writes. It returns the status the server stores afterwards.
func writePass964(t *testing.T, stored, handed *unstructured.Unstructured, capture bool) map[string]any {
	t.Helper()
	dyn := srFakeDyn(stored)
	ctx := context.Background()
	if capture {
		ctx = withReconcileRequest(ctx, handed)
	}
	if _, err := updateStatus(ctx, stored.DeepCopy(), srOpts(dyn)); err != nil {
		t.Fatal(err)
	}
	got, err := dyn.Resource(srGVR).Namespace("krateo-system").Get(context.Background(), "portal", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	st, _, _ := unstructured.NestedMap(got.Object, "status")
	return st
}

// The pass echoes the token it read, and the time of its write.
func TestReconcileRequest964_PassEchoesTheTokenItRead(t *testing.T) {
	t.Attr("okf-feature", "reconcile-on-demand")
	before := time.Now().UTC().Add(-time.Second)
	st := writePass964(t, requested964("T1"), requested964("T1"), true)
	if st[echoKey964] != "T1" {
		t.Fatalf("status.lastReconcileRequest = %v, want T1", st[echoKey964])
	}
	at, err := time.Parse(time.RFC3339, st[timeKey964].(string))
	if err != nil || at.Before(before) {
		t.Errorf("status.lastReconcileRequestTime = %v (%v), want the time of this write", st[timeKey964], err)
	}
}

// An unchanged token causes no churn: the body sent carries the stored echo AND its stored time, so the
// apiserver records nothing for it.
func TestReconcileRequest964_UnchangedTokenSendsTheStoredEchoAndTime(t *testing.T) {
	stored := withEcho964(requested964("T1"), "T1")
	st := writePass964(t, stored, requested964("T1"), true)
	if st[echoKey964] != "T1" || st[timeKey964] != oldTime964 {
		t.Errorf("an unchanged token rewrote the echo: %v / %v, want T1 / %s", st[echoKey964], st[timeKey964], oldTime964)
	}
}

// A new token is echoed, and the time moves with it.
func TestReconcileRequest964_NewTokenReplacesTheEcho(t *testing.T) {
	t.Attr("okf-feature", "reconcile-on-demand")
	stored := withEcho964(requested964("T1"), "T1")
	st := writePass964(t, stored, requested964("T2"), true)
	if st[echoKey964] != "T2" {
		t.Fatalf("status.lastReconcileRequest = %v, want T2", st[echoKey964])
	}
	if st[timeKey964] == oldTime964 {
		t.Errorf("the time did not move with the token: %v", st[timeKey964])
	}
}

// The token is the one the pass READ at its start. A newer token on the object the write holds (a
// main-resource update replaces mg with the stored object mid-pass) is not echoed: that pass never ran for it.
func TestReconcileRequest964_EchoIsTheTokenReadAtTheStartNotAtTheWrite(t *testing.T) {
	st := writePass964(t, requested964("T2-written-mid-pass"), requested964("T1"), true)
	if st[echoKey964] != "T1" {
		t.Errorf("status.lastReconcileRequest = %v, want T1 (the token the pass fetched)", st[echoKey964])
	}
}

// No annotation on the pass's object: a stored echo is cleared with its time; nothing stored stays nothing.
func TestReconcileRequest964_AbsentAnnotationClearsTheEcho(t *testing.T) {
	t.Attr("okf-feature", "reconcile-on-demand")
	st := writePass964(t, withEcho964(requested964(""), "T1"), requested964(""), true)
	if _, ok := st[echoKey964]; ok {
		t.Errorf("status.lastReconcileRequest = %v, want it cleared", st[echoKey964])
	}
	if _, ok := st[timeKey964]; ok {
		t.Errorf("status.lastReconcileRequestTime = %v, want it cleared with the echo", st[timeKey964])
	}
	st = writePass964(t, requested964(""), requested964(""), true)
	if _, ok := st[echoKey964]; ok {
		t.Errorf("a pass with no request and no echo wrote status.lastReconcileRequest = %v", st[echoKey964])
	}
}

// An entry point that captured nothing (Delete) leaves the fields as they are, whatever the annotation says:
// a deleting composition echoes nothing.
func TestReconcileRequest964_NoCapturedTokenLeavesTheFieldsAlone(t *testing.T) {
	st := writePass964(t, withEcho964(requested964("T2"), "T1"), requested964("T2"), false)
	if st[echoKey964] != "T1" || st[timeKey964] != oldTime964 {
		t.Errorf("a pass that captured no token changed the echo: %v / %v", st[echoKey964], st[timeKey964])
	}
}

// putRecorder is an API server that stores nothing and records every status body PUT to it, answering with
// the body so the client reads a success.
type putRecorder struct {
	mu     sync.Mutex
	bodies []map[string]any
}

func (p *putRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	if r.Method == http.MethodPut {
		var o map[string]any
		_ = json.Unmarshal(b, &o)
		p.mu.Lock()
		p.bodies = append(p.bodies, o)
		p.mu.Unlock()
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b)
}

func (p *putRecorder) echoed() (writes int, echoes int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, o := range p.bodies {
		writes++
		if _, ok, _ := unstructured.NestedString(o, "status", echoKey964); ok {
			echoes++
		}
	}
	return
}

func handlerAgainst964(srv *httptest.Server) *handler {
	return &handler{
		eventRecorder: *event.NewAPIRecorder(events.NewFakeRecorder(10)),
		kubeconfig:    &rest.Config{Host: srv.URL},
		pluralizer:    statusRetryPluralizer{},
	}
}

// A gracefully paused composition runs no reconcile: even the pending-change status write it makes behind the
// pause carries no echo. The control is the same write with the token captured, which does echo, so a silent
// recorder cannot read as "no echo".
func TestReconcileRequest964_GracefullyPausedObserveEchoesNothing(t *testing.T) {
	t.Attr("okf-feature", "reconcile-on-demand")
	rec := &putRecorder{}
	srv := httptest.NewServer(rec)
	defer srv.Close()

	mg := pausedObj(t, "fw", metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Available", Message: "m"})
	mg.SetGeneration(2) // a spec change waits behind the pause, so the pass writes status (recordPausePending)
	mg.SetAnnotations(map[string]string{
		compositionMeta.AnnotationKeyReconciliationGracefullyPaused:     "true",
		compositionMeta.AnnotationKeyReconciliationGracefullyPausedTime: "2026-10-29T23:08:23Z",
		compositionMeta.AnnotationKeyReconcileRequestedAt:               "T1",
	})
	if _, err := handlerAgainst964(srv).Observe(context.Background(), mg); err != nil {
		t.Fatal(err)
	}
	writes, echoes := rec.echoed()
	if writes == 0 {
		t.Fatal("premise: the paused pass made no status write, so this asserts nothing")
	}
	if echoes != 0 {
		t.Errorf("a gracefully paused pass echoed the request in %d of %d status writes", echoes, writes)
	}

	// Control: the same write, made under a ctx that captured the token, echoes.
	ctl := &putRecorder{}
	csrv := httptest.NewServer(ctl)
	defer csrv.Close()
	ctx := withReconcileRequest(context.Background(), mg)
	if err := recordPausePending(ctx, mg.DeepCopy(), tools964(csrv)); err != nil {
		t.Fatal(err)
	}
	if _, echoes := ctl.echoed(); echoes != 1 {
		t.Fatalf("control: the write under a captured token echoed %d times, want 1: the recorder cannot see an echo", echoes)
	}
}

// A deleting composition makes no status write at all in Observe.
func TestReconcileRequest964_DeletingObserveWritesNothing(t *testing.T) {
	rec := &putRecorder{}
	srv := httptest.NewServer(rec)
	defer srv.Close()
	mg := requested964("T1")
	now := metav1.Now()
	mg.SetDeletionTimestamp(&now)
	if _, err := handlerAgainst964(srv).Observe(context.Background(), mg); err != nil {
		t.Fatal(err)
	}
	if writes, _ := rec.echoed(); writes != 0 {
		t.Errorf("Observe on a deleting composition made %d status writes", writes)
	}
}

// WIRING. The entry points that reconcile capture the token; Delete does not. A source check, so it pins the
// call sites, and the behaviour above pins what a capture (or its absence) does.
func TestReconcileRequest964_OnlyReconcilingEntryPointsCaptureTheToken(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "composition.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string]bool{}
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Recv == nil || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok {
				if id, ok := c.Fun.(*ast.Ident); ok && id.Name == "withReconcileRequest" {
					calls[fn.Name.Name] = true
				}
			}
			return true
		})
	}
	for _, name := range []string{"Observe", "Create", "Update"} {
		if !calls[name] {
			t.Errorf("%s does not capture the request token: its status writes would never echo", name)
		}
	}
	if calls["Delete"] {
		t.Error("Delete captures the request token: a deleting composition would echo")
	}
}

func tools964(srv *httptest.Server) tools.UpdateOptions {
	cfg := &rest.Config{Host: srv.URL}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		panic(err)
	}
	return tools.UpdateOptions{Pluralizer: statusRetryPluralizer{}, DynamicClient: dyn}
}

// storedStatus964 reads back the status the fake server holds.
func storedStatus964(t *testing.T, dyn interface {
	Resource(schema.GroupVersionResource) dynamic.NamespaceableResourceInterface
}) (*unstructured.Unstructured, map[string]any) {
	t.Helper()
	got, err := dyn.Resource(srGVR).Namespace("krateo-system").Get(context.Background(), "portal", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	st, _, _ := unstructured.NestedMap(got.Object, "status")
	return got, st
}

// THE ECHO IS THE WRITE THAT ENDS THE PASS. Observe reports drift and the runtime queues an Update: Observe's
// write carries no echo, and the Update's write, made on the object it fetches afterwards, echoes with its own
// time. An echo in Observe's write would be read as stored by the Update and skipped, so the request would read
// as handled before the repair ran.
func TestReconcileRequest964_ObserveHandingOverToUpdateDoesNotEcho(t *testing.T) {
	dyn := srFakeDyn(requested964("T1"))
	observeCtx := withReconcileRequest(context.Background(), requested964("T1"))
	if err := observeStatusWrite(observeCtx, requested964("T1"), srOpts(dyn), true, false); err != nil {
		t.Fatal(err)
	}
	fetched, st := storedStatus964(t, dyn)
	if _, ok := st[echoKey964]; ok {
		t.Fatalf("Observe echoed %v while handing over to Update", st[echoKey964])
	}
	// The Update pass: a new dispatch, the object fetched again, its own capture.
	time.Sleep(1100 * time.Millisecond) // RFC3339 has second resolution: a later write must read as later
	updateStart := time.Now().UTC().Truncate(time.Second)
	if _, err := updateStatus(withReconcileRequest(context.Background(), fetched), fetched.DeepCopy(), srOpts(dyn)); err != nil {
		t.Fatal(err)
	}
	_, st = storedStatus964(t, dyn)
	if st[echoKey964] != "T1" {
		t.Fatalf("the Update's write echoed %v, want T1", st[echoKey964])
	}
	at, err := time.Parse(time.RFC3339, st[timeKey964].(string))
	if err != nil || at.Before(updateStart) {
		t.Errorf("echo time %v (%v) is not the Update's own write time (>= %v)", st[timeKey964], err, updateStart)
	}
}

// A policy that withholds update ends the pass in Observe even when it reports drift: the runtime dispatches
// no Update, so Observe's write is the one that ends the pass and must echo, or an observe-only composition
// would never echo.
func TestReconcileRequest964_ObserveUnderWithheldUpdateEchoes(t *testing.T) {
	dyn := srFakeDyn(requested964("T1"))
	ctx := withReconcileRequest(context.Background(), requested964("T1"))
	if err := observeStatusWrite(ctx, requested964("T1"), srOpts(dyn), true, true); err != nil {
		t.Fatal(err)
	}
	if _, st := storedStatus964(t, dyn); st[echoKey964] != "T1" {
		t.Errorf("Observe under a withheld update (drift reported) echoed %v, want T1", st[echoKey964])
	}
}

// Up to date ends the pass in Observe: it echoes.
func TestReconcileRequest964_ObserveUpToDateEchoes(t *testing.T) {
	dyn := srFakeDyn(requested964("T1"))
	ctx := withReconcileRequest(context.Background(), requested964("T1"))
	if err := observeStatusWrite(ctx, requested964("T1"), srOpts(dyn), false, false); err != nil {
		t.Fatal(err)
	}
	if _, st := storedStatus964(t, dyn); st[echoKey964] != "T1" {
		t.Errorf("an up-to-date Observe echoed %v, want T1", st[echoKey964])
	}
}

// What Observe reports as drift: any one of the four conditions of its ResourceUpToDate:false returns.
func TestReconcileRequest964_ObserveDriftedIsAnyOfTheFourReturns(t *testing.T) {
	if observeDrifted(false, false, false, false) {
		t.Error("nothing drifted, reported as drifted")
	}
	for i := 0; i < 4; i++ {
		f := [4]bool{}
		f[i] = true
		if !observeDrifted(f[0], f[1], f[2], f[3]) {
			t.Errorf("condition %d did not count as drift", i)
		}
	}
}

// A write made before the operation runs (the helm-operation start record) is never the write that ends the
// pass, in any entry point: it does not echo, so the echo is not written before the work it describes.
func TestReconcileRequest964_PreOperationRecordDoesNotEcho(t *testing.T) {
	dyn := srFakeDyn(requested964("T1"))
	ctx := withReconcileRequest(context.Background(), requested964("T1"))
	if _, err := recordHelmOperation(ctx, requested964("T1"), "reconcile", time.Now(), srOpts(dyn), logging.NewNopLogger()); err != nil {
		t.Fatal(err)
	}
	if _, st := storedStatus964(t, dyn); st[echoKey964] != nil {
		t.Errorf("the helm-operation start record echoed %v", st[echoKey964])
	}
}

// The install-recovery record is written before the install runs again: not the write that ends the pass.
func TestReconcileRequest964_InstallRecoveryRecordDoesNotEcho(t *testing.T) {
	dyn := srFakeDyn(requested964("T1"))
	ctx := withReconcileRequest(context.Background(), requested964("T1"))
	if _, err := recordInstallRecovery(ctx, requested964("T1"), 1, installRecoveryFailed, "m", time.Now(), srOpts(dyn), logging.NewNopLogger()); err != nil {
		t.Fatal(err)
	}
	if _, st := storedStatus964(t, dyn); st[echoKey964] != nil {
		t.Errorf("the install-recovery record echoed %v", st[echoKey964])
	}
}
