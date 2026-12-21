//go:build envtest

package composition

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	xcontext "github.com/krateo-platformops/unstructured-runtime/pkg/context"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/watch"
)

// core-provider#826, against a real apiserver and real helm storage, through the handler's own Create,
// Observe and Update: a composition must not write observedGeneration == generation with Ready=True
// while a child Deployment's controller has not yet observed the spec the reconcile just applied.
// envtest runs no deployment controller, so the test plays the child's status.

type tl826 struct {
	mu   sync.Mutex
	rows []string
	n    int
}

func (l *tl826) add(kind, s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.n++
	l.rows = append(l.rows, fmt.Sprintf("%03d %-4s %s", l.n, kind, s))
}

type log826 struct{ l *tl826 }

func (c log826) add(level, msg string, kv ...any) {
	parts := []string{level, msg}
	for i := 0; i+1 < len(kv); i += 2 {
		parts = append(parts, fmt.Sprintf("%v=%v", kv[i], kv[i+1]))
	}
	s := strings.Join(parts, " ")
	if len(s) > 230 {
		s = s[:230] + "..."
	}
	c.l.add("LOG", s)
}
func (c log826) Info(msg string, kv ...any) { c.add("INFO", msg, kv...) }
func (c log826) Warn(msg string, kv ...any) { c.add("WARN", msg, kv...) }
func (c log826) Debug(string, ...any)       {}
func (c log826) Error(err error, msg string, kv ...any) {
	c.add("ERROR", msg, append(kv, "err", err)...)
}
func (c log826) WithValues(...any) logging.Logger { return c }
func (c log826) WithName(string) logging.Logger   { return c }

func (e *env636) arm826(t *testing.T, ns string, tl *tl826) (*arm636, context.Context) {
	t.Helper()
	over := map[string]string{
		"hook1.yaml": "", "hook2.yaml": "", "hook3.yaml": "", "upg.yaml": "", "pre.yaml": "", "pvc.yaml": "", "extra.yaml": "",
		"dep.yaml": "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\n  namespace: {{ .Release.Namespace }}\nspec:\n  replicas: {{ .Values.replicas }}\n" +
			"  selector:\n    matchLabels: {app: web}\n  template:\n    metadata:\n      labels: {app: web}\n    spec:\n      containers:\n      - name: c\n        image: {{ .Values.image | quote }}\n",
	}
	a := e.arm(t, ns, getter636{url: serveChart636(t, "0.1.0", over), ann: map[string]string{}})
	insp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"group":"","version":"v1","resource":"configmaps","verbs":["*"]},{"group":"apps","version":"v1","resource":"deployments","verbs":["*"]}]`))
	}))
	t.Cleanup(insp.Close)
	a.h.chartInspectorUrl = insp.URL
	ctx := xcontext.BuildContext(e.ctx, xcontext.WithLogger(log826{tl}))
	return a, ctx
}

func (a *arm636) setDepStatus826(ready bool) {
	a.t.Helper()
	d, err := a.e.kube.AppsV1().Deployments(a.ns).Get(a.e.ctx, "web", metav1.GetOptions{})
	if err != nil {
		a.t.Fatal(err)
	}
	a.e.depWrites.mark(fmt.Sprintf("setDepStatus826(ready=%v) at generation %d", ready, d.Generation))
	d.Status.ObservedGeneration = d.Generation
	if ready {
		d.Status.Replicas, d.Status.ReadyReplicas, d.Status.AvailableReplicas, d.Status.UpdatedReplicas, d.Status.UnavailableReplicas = 1, 1, 1, 1, 0
		// The Deployment controller publishes Available beside the counts; kstatus reads it.
		// The apiserver defaults spec.progressDeadlineSeconds, so kstatus also wants the rollout complete.
		d.Status.Conditions = []appsv1.DeploymentCondition{
			{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue},
			{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "NewReplicaSetAvailable"},
		}
	} else {
		d.Status.Replicas, d.Status.ReadyReplicas, d.Status.AvailableReplicas, d.Status.UpdatedReplicas, d.Status.UnavailableReplicas = 1, 0, 0, 1, 1
		d.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionFalse}}
	}
	if _, err := a.e.kube.AppsV1().Deployments(a.ns).UpdateStatus(a.e.ctx, d, metav1.UpdateOptions{}); err != nil {
		a.t.Fatal(err)
	}
}

func (a *arm636) install826(ctx context.Context, tl *tl826) {
	a.t.Helper()
	u, err := a.e.dyn.Resource(gvr636).Namespace(a.ns).Create(a.e.ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gvr636.GroupVersion().String(), "kind": "Firework",
		"metadata": map[string]any{"name": "fw", "namespace": a.ns, "finalizers": []any{"test.krateo.io/hold"}},
		"spec":     map[string]any{"k": "v1", "image": "web:1", "replicas": int64(1)},
	}}, metav1.CreateOptions{})
	if err != nil {
		a.t.Fatal(err)
	}
	a.e.depWrites.mark("install826: Create")
	tl.add("STEP", "Create()")
	if err := a.h.Create(ctx, u); err != nil {
		a.t.Fatalf("create: %v", err)
	}
	tl.add("STEP", "Create() returned nil")
}

func (a *arm636) pass826(ctx context.Context, tl *tl826, label string) {
	a.t.Helper()
	a.e.depWrites.mark(label)
	tl.add("STEP", label+": Observe()")
	obs, err := a.h.Observe(ctx, a.get())
	tl.add("STEP", fmt.Sprintf("%s: Observe returned exists=%v upToDate=%v err=%v", label, obs.ResourceExists, obs.ResourceUpToDate, err))
	if err != nil {
		return
	}
	if !obs.ResourceUpToDate {
		tl.add("STEP", label+": Update() (what the runtime dispatches on !ResourceUpToDate)")
		err = a.h.Update(ctx, a.get())
		tl.add("STEP", fmt.Sprintf("%s: Update returned err=%v", label, err))
	}
}

func (a *arm636) setSpec826(tl *tl826, image string) {
	a.t.Helper()
	a.e.depWrites.mark("setSpec826 " + image)
	a.edit(func(u *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(u.Object, image, "spec", "image")
	})
	tl.add("STEP", "spec.image -> "+image+" (composition generation bumps)")
}

func dump826(t *testing.T, tl *tl826) {
	time.Sleep(700 * time.Millisecond) // let the watches drain
	tl.mu.Lock()
	defer tl.mu.Unlock()
	t.Log("\n" + strings.Join(tl.rows, "\n"))
}

// write826 is one write to the composition, with the child Deployment read live just after it.
type write826 struct {
	gen, obsGen int64
	ready       string // "True/Available", "False/Creating", ...
	depGen      int64
	depObsGen   int64
}

func (w write826) String() string {
	return fmt.Sprintf("composition gen=%d obsGen=%d Ready=%s | Deployment gen=%d status.observedGen=%d", w.gen, w.obsGen, w.ready, w.depGen, w.depObsGen)
}

// premature is the defect: the composition claims convergence on its generation (observedGeneration ==
// generation, Ready=True) while the Deployment's own controller has not observed the Deployment's spec.
func (w write826) premature() bool {
	return w.gen == w.obsGen && strings.HasPrefix(w.ready, "True/") && w.depObsGen < w.depGen
}

// writes826 watches the composition and records, for every event, the composition's gen/obsGen/Ready and
// the Deployment read live right after. Nothing in these tests advances the Deployment's status except
// the test itself, so the read is the state the write was computed from or a later one: it can hide the
// defect, never invent it.
type writes826 struct {
	mu sync.Mutex
	w  []write826
}

func (r *writes826) snapshot() []write826 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]write826(nil), r.w...)
}

func (a *arm636) watchWrites826(ctx context.Context) *writes826 {
	a.t.Helper()
	cw, err := a.e.dyn.Resource(gvr636).Namespace(a.ns).Watch(ctx, metav1.ListOptions{})
	if err != nil {
		a.t.Fatal(err)
	}
	r := &writes826{}
	go func() {
		for ev := range cw.ResultChan() {
			u, ok := ev.Object.(*unstructured.Unstructured)
			if !ok || ev.Type == watch.Error {
				continue
			}
			og, _, _ := unstructured.NestedInt64(u.Object, "status", "observedGeneration")
			w := write826{gen: u.GetGeneration(), obsGen: og, ready: "<absent>"}
			conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
			for _, c := range conds {
				if m := c.(map[string]any); m["type"] == "Ready" {
					w.ready = fmt.Sprintf("%v/%v", m["status"], m["reason"])
				}
			}
			if d, err := a.e.kube.AppsV1().Deployments(a.ns).Get(ctx, "web", metav1.GetOptions{}); err == nil {
				w.depGen, w.depObsGen = d.Generation, d.Status.ObservedGeneration
			}
			r.mu.Lock()
			r.w = append(r.w, w)
			r.mu.Unlock()
		}
	}()
	return r
}

// depHistory826 records every event of the child Deployment (generation, observedGeneration,
// resourceVersion and who last wrote what), so a control that finds the Deployment in a state the test
// did not put it in (core-provider#858: generation 2 before the test's own spec change) can name the
// writer. It is read only when a control fails.
type depHistory826 struct {
	mu   sync.Mutex
	rows []string
}

func (a *arm636) watchDeployment826(ctx context.Context) *depHistory826 {
	a.t.Helper()
	w, err := a.e.kube.AppsV1().Deployments(a.ns).Watch(ctx, metav1.ListOptions{})
	if err != nil {
		a.t.Fatal(err)
	}
	h := &depHistory826{}
	go func() {
		for ev := range w.ResultChan() {
			d, ok := ev.Object.(*appsv1.Deployment)
			if !ok {
				continue
			}
			var mf []string
			for _, m := range d.ManagedFields {
				mf = append(mf, fmt.Sprintf("%s/%s/%s@%s", m.Manager, m.Operation, m.Subresource, m.Time.Format("15:04:05.000")))
			}
			h.mu.Lock()
			h.rows = append(h.rows, fmt.Sprintf("%s rv=%s gen=%d observedGen=%d managedFields=%v", ev.Type, d.ResourceVersion, d.Generation, d.Status.ObservedGeneration, mf))
			h.mu.Unlock()
		}
	}()
	return h
}

func (h *depHistory826) String() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return "Deployment history:\n  " + strings.Join(h.rows, "\n  ")
}

func settle826() { time.Sleep(700 * time.Millisecond) } // let the watch drain

func assertNoPremature826(t *testing.T, r *writes826, tl *tl826) {
	t.Helper()
	settle826()
	ws := r.snapshot()
	var lines []string
	bad := 0
	for i, w := range ws {
		mark := ""
		if w.premature() {
			mark = "   <== PREMATURE: observedGeneration == generation, Ready=True, child not yet observed"
			bad++
		}
		lines = append(lines, fmt.Sprintf("  %2d  %s%s", i+1, w, mark))
	}
	t.Logf("composition writes:\n%s", strings.Join(lines, "\n"))
	if bad > 0 {
		dump826(t, tl)
		t.Errorf("%d write(s) claim observedGeneration == generation with Ready=True while the child Deployment's controller has not observed its spec (#826)", bad)
	}
}

func lastReady826(r *writes826) write826 {
	settle826()
	ws := r.snapshot()
	return ws[len(ws)-1]
}

// Scenario A: a values change that changes the Deployment spec, taken the runtime's way (Observe, then
// the Update it dispatches on !ResourceUpToDate). The Deployment's own controller never reacts (envtest
// runs none), so its status stays that of the previous generation, as it does in the instant after the
// patch on a real cluster.
func TestEnvtest_826_ValuesChangeDoesNotStampReadyBeforeTheChildObservesIt(t *testing.T) {
	t.Attr("okf-feature", "composition-helm-release")
	t.Attr("okf-feature", "composition-ready")
	e := start636(t)
	tl := &tl826{}
	a, ctx := e.arm826(t, "wg826a", tl)
	rctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	r := a.watchWrites826(rctx)
	dh := a.watchDeployment826(rctx)

	a.install826(ctx, tl)
	// Create writes Creating while the Deployment is not ready (the control that the recorder sees writes).
	settle826()
	if w := lastReady826(r); w.ready != "False/Creating" || w.obsGen != 1 {
		dump826(t, tl)
		t.Fatalf("control: after Create the last write is %s, want Ready=False/Creating obsGen=1\n%s\n%s", w, dh, a.e.depWrites)
	}
	a.setDepStatus826(true)
	a.pass826(ctx, tl, "steady")
	if w := lastReady826(r); w.ready != "True/Available" || w.gen != 1 || w.obsGen != 1 {
		dump826(t, tl)
		t.Fatalf("control: once the child is ready the last write is %s, want True/Available gen=1 obsGen=1\n%s\n%s", w, dh, a.e.depWrites)
	}

	a.setSpec826(tl, "web:2")
	a.pass826(ctx, tl, "change")
	assertNoPremature826(t, r, tl)

	// The child catches up; the composition then reports Available at the new generation.
	a.setDepStatus826(true)
	a.pass826(ctx, tl, "caught-up")
	if w := lastReady826(r); w.ready != "True/Available" || w.gen != 2 || w.obsGen != 2 || w.depObsGen != 2 {
		t.Errorf("after the child observed generation 2 the last write is %s, want True/Available gen=2 obsGen=2", w)
	}
}

// Scenario B: the spec change reaches Update directly (Observe not consulted first).
func TestEnvtest_826_UpdateDirectDoesNotStampReadyBeforeTheChildObservesIt(t *testing.T) {
	e := start636(t)
	tl := &tl826{}
	a, ctx := e.arm826(t, "wg826b", tl)
	rctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	r := a.watchWrites826(rctx)
	dh := a.watchDeployment826(rctx)

	a.install826(ctx, tl)
	a.setDepStatus826(true)
	a.pass826(ctx, tl, "steady")
	if w := lastReady826(r); w.ready != "True/Available" {
		dump826(t, tl)
		t.Fatalf("control: once the child is ready the last write is %s, want True/Available\n%s\n%s", w, dh, a.e.depWrites)
	}
	a.setSpec826(tl, "web:2")
	if err := a.h.Update(ctx, a.get()); err != nil {
		t.Fatalf("update: %v", err)
	}
	assertNoPremature826(t, r, tl)
}

// The control for the predicate itself: the recorder must be able to see a premature write, or a clean
// result above means nothing. A hand-made write of the shape the defect produced is premature, a
// converged one is not.
func TestEnvtest_826_PredicateSeesThePrematureShape(t *testing.T) {
	if !(write826{gen: 2, obsGen: 2, ready: "True/Available", depGen: 2, depObsGen: 1}).premature() {
		t.Error("the defect's shape is not recognised as premature")
	}
	if (write826{gen: 2, obsGen: 2, ready: "True/Available", depGen: 2, depObsGen: 2}).premature() {
		t.Error("a converged write is read as premature")
	}
}
