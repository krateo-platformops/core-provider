package composition

import (
	"context"
	"fmt"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

// ---- pure classifier tests (no client) --------------------------------------------------------

func krateoCR(readyStatus, reason string, hasConds bool) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "composition.krateo.io/v0-1-0", "kind": "Portal",
		"metadata": map[string]any{"name": "p", "namespace": "ns"},
	}}
	if hasConds {
		_ = unstructured.SetNestedSlice(u.Object, []any{
			map[string]any{"type": "Ready", "status": readyStatus, "reason": reason},
		}, "status", "conditions")
	}
	return u
}

func TestClassifyChild_Krateo(t *testing.T) {
	cases := []struct {
		name   string
		obj    *unstructured.Unstructured
		expect childState
	}{
		{"ready-true", krateoCR("True", "Available", true), childHealthy},
		{"ready-false-unavailable", krateoCR("False", "Unavailable", true), childFailed},
		{"ready-false-creating", krateoCR("False", "Creating", true), childConverging},
		// A leaf krateo.io CR with no conditions (e.g. authn's ServiceAccount) is healthy by
		// existence — the absence of a Ready condition is not evidence of trouble. Treating it as
		// converging permanently wedged the parent Ready=False (snowplow-seed).
		// #121: a leaf CR with no conditions is UNEVALUATED, not assessed-healthy. It still must not
		// affect Ready (that was the #72 snowplow wedge) — it is now merely counted and reported.
		{"no-conditions", krateoCR("", "", false), childUnevaluated},
	}
	for _, c := range cases {
		if got := classifyChild("composition.krateo.io", c.obj); got != c.expect {
			t.Errorf("%s: got %d want %d", c.name, got, c.expect)
		}
	}
}

func TestClassifyChild_KrateoConditionsWithoutReady(t *testing.T) {
	// A krateo.io CR that carries conditions but none of type Ready is not a Ready-bearing
	// resource; it is healthy by existence, not converging.
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "serviceaccount.authn.krateo.io/v1alpha1", "kind": "ServiceAccount",
		"metadata": map[string]any{"name": "snowplow-seed", "namespace": "ns"},
	}}
	_ = unstructured.SetNestedSlice(u.Object, []any{
		map[string]any{"type": "Synced", "status": "True"},
	}, "status", "conditions")
	// Unevaluated, not healthy: there is no Ready condition to read, so we assessed nothing. This is
	// publish-pet's shape — github.krateo.io/repositories carries only Synced=False (#121).
	if got := classifyChild("serviceaccount.authn.krateo.io", u); got != childUnevaluated {
		t.Errorf("krateo CR with non-Ready conditions: got %d want childUnevaluated", got)
	}
}

func TestClassifyChild_Workloads(t *testing.T) {
	dep := func(ready, desired int64) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apps/v1", "kind": "Deployment"}}
		_ = unstructured.SetNestedField(u.Object, desired, "spec", "replicas")
		_ = unstructured.SetNestedField(u.Object, ready, "status", "readyReplicas")
		// A settled Deployment publishes these too; kstatus reads them (#826).
		_ = unstructured.SetNestedField(u.Object, desired, "status", "replicas")
		_ = unstructured.SetNestedField(u.Object, desired, "status", "updatedReplicas")
		_ = unstructured.SetNestedField(u.Object, ready, "status", "availableReplicas")
		_ = unstructured.SetNestedSlice(u.Object, availableIf(ready), "status", "conditions")
		return u
	}
	if got := classifyChild("apps", dep(3, 3)); got != childHealthy {
		t.Errorf("deployment 3/3: got %d want healthy", got)
	}
	if got := classifyChild("apps", dep(1, 3)); got != childConverging {
		t.Errorf("deployment 1/3: got %d want converging", got)
	}
	// #96: a CrashLoopBackOff Deployment holds readyReplicas at 0 -> converging, NOT healthy.
	if got := classifyChild("apps", dep(0, 1)); got != childConverging {
		t.Errorf("deployment 0/1 (CrashLoopBackOff): got %d want converging", got)
	}
	// #96: spec.replicas unset defaults to 1 (Kubernetes' default) — a 0-ready workload with an
	// omitted replicas must NOT read as desired=0/healthy.
	depNoReplicas := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apps/v1", "kind": "Deployment"}}
	_ = unstructured.SetNestedField(depNoReplicas.Object, int64(0), "status", "readyReplicas")
	if got := classifyChild("apps", depNoReplicas); got != childConverging {
		t.Errorf("deployment 0-ready, replicas unset: got %d want converging", got)
	}
	// #96: replicas met but some replica unavailable (mid-rollout / a pod flapping) -> converging.
	depUnavail := dep(3, 3)
	_ = unstructured.SetNestedField(depUnavail.Object, int64(1), "status", "unavailableReplicas")
	_ = unstructured.SetNestedField(depUnavail.Object, int64(2), "status", "availableReplicas")
	if got := classifyChild("apps", depUnavail); got != childConverging {
		t.Errorf("deployment 3/3 with 1 unavailable: got %d want converging", got)
	}
	// StatefulSet uses the same spec.replicas path.
	sts := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apps/v1", "kind": "StatefulSet"}}
	_ = unstructured.SetNestedField(sts.Object, int64(1), "spec", "replicas")
	_ = unstructured.SetNestedField(sts.Object, int64(0), "status", "readyReplicas")
	if got := classifyChild("apps", sts); got != childConverging {
		t.Errorf("statefulset 0/1: got %d want converging", got)
	}
	// DaemonSet path
	ds := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apps/v1", "kind": "DaemonSet",
		"metadata": map[string]any{"generation": int64(1)}, "status": map[string]any{"observedGeneration": int64(1)}}}
	_ = unstructured.SetNestedField(ds.Object, int64(2), "status", "desiredNumberScheduled")
	_ = unstructured.SetNestedField(ds.Object, int64(2), "status", "numberReady")
	for _, f := range []string{"currentNumberScheduled", "updatedNumberScheduled", "numberAvailable"} {
		_ = unstructured.SetNestedField(ds.Object, int64(2), "status", f)
	}
	if got := classifyChild("apps", ds); got != childHealthy {
		t.Errorf("daemonset 2/2: got %d want healthy", got)
	}
	// #96: DaemonSet with an unavailable node pod -> converging.
	_ = unstructured.SetNestedField(ds.Object, int64(1), "status", "numberUnavailable")
	_ = unstructured.SetNestedField(ds.Object, int64(1), "status", "numberAvailable")
	if got := classifyChild("apps", ds); got != childConverging {
		t.Errorf("daemonset 2/2 with 1 unavailable: got %d want converging", got)
	}
}

// TestResolveReady covers the #96 combine: a projected ready=true must not override an observed sick
// workload, while a projected ready=false is still honored and a no-projection case is the plain
// rollup.
func TestResolveReady(t *testing.T) {
	t.Attr("okf-feature", "composition-ready")
	unavail := healthVerdict{ready: false, reason: "Unavailable", message: "managed children not healthy: Deployment/ns/x"}
	creating := healthVerdict{ready: false, reason: "Creating", message: "1 of 2 managed children are not ready"}
	available := healthVerdict{ready: true, reason: "Available", message: "Composition is up-to-date"}

	cases := []struct {
		name       string
		p          projectedHealth
		v          healthVerdict
		wantReason string
		wantMsg    string
	}{
		{
			name: "projected ready=true but workload Unavailable -> Unavailable (the #96 fix)",
			p:    projectedHealth{present: true, ready: true, message: "all good"},
			v:    unavail, wantReason: "Unavailable", wantMsg: unavail.message,
		},
		{
			name: "projected ready=true but workload Creating -> Creating",
			p:    projectedHealth{present: true, ready: true, message: "all good"},
			v:    creating, wantReason: "Creating", wantMsg: creating.message,
		},
		{
			name: "projected ready=true and rollup healthy -> Available with projected message",
			p:    projectedHealth{present: true, ready: true, message: "all good"},
			v:    available, wantReason: "Available", wantMsg: "all good",
		},
		{
			name: "projected ready=false -> Unavailable (author veto) even when rollup healthy",
			p:    projectedHealth{present: true, ready: false, message: "app says no"},
			v:    available, wantReason: "Unavailable", wantMsg: "app says no",
		},
		{
			name: "no projection, rollup Creating -> Creating",
			p:    projectedHealth{},
			v:    creating, wantReason: "Creating", wantMsg: creating.message,
		},
		{
			name: "no projection, rollup Available -> Available with default message",
			p:    projectedHealth{},
			v:    available, wantReason: "Available", wantMsg: "default-msg",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := resolveReady(c.p, "default-msg", c.v)
			if out.reason != c.wantReason {
				t.Errorf("reason = %q, want %q", out.reason, c.wantReason)
			}
			if out.message != c.wantMsg {
				t.Errorf("message = %q, want %q", out.message, c.wantMsg)
			}
		})
	}
}

func TestClassifyChild_Job(t *testing.T) {
	job := func(succeeded, failed, backoff int64) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "batch/v1", "kind": "Job"}}
		_ = unstructured.SetNestedField(u.Object, backoff, "spec", "backoffLimit")
		_ = unstructured.SetNestedField(u.Object, succeeded, "status", "succeeded")
		_ = unstructured.SetNestedField(u.Object, failed, "status", "failed")
		return u
	}
	if got := classifyChild("batch", job(1, 0, 3)); got != childHealthy {
		t.Errorf("job succeeded: got %d want healthy", got)
	}
	if got := classifyChild("batch", job(0, 5, 3)); got != childFailed {
		t.Errorf("job failed>backoff: got %d want failed", got)
	}
	if got := classifyChild("batch", job(0, 0, 3)); got != childConverging {
		t.Errorf("job pending: got %d want converging", got)
	}
}

func TestClassifyChild_DefaultExistenceOnly(t *testing.T) {
	cm := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap"}}
	if got := classifyChild("", cm); got != childHealthy {
		t.Errorf("configmap present: got %d want healthy", got)
	}
}

// ---- childHealth GET paths (fake client) — fail-safe is load-bearing --------------------------

func chGVR(g, v, r string) schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: g, Version: v, Resource: r}
}

func fakeDynWith(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	scheme := runtime.NewScheme()
	gvrToListKind := map[schema.GroupVersionResource]string{
		chGVR("apps", "v1", "deployments"):                  "DeploymentList",
		chGVR("composition.krateo.io", "v0-1-0", "portals"): "PortalList",
		chGVR("", "v1", "configmaps"):                       "ConfigMapList",
	}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, gvrToListKind, objs...)
}

func TestChildHealth_NotFoundIsAbsentAndRollsUpAsConverging(t *testing.T) {
	h := &handler{}
	ref := map[string]any{"apiVersion": "apps/v1", "resource": "deployments", "name": "absent", "namespace": "ns"}

	// NotFound now returns childAbsent rather than childConverging (#261): the two are
	// indistinguishable from the child alone — "just applied, self-heals" and "recorded but no
	// longer rendered" look identical — so they are separated at the source and reunited by the
	// rollup. The invariant this test has always protected is that NotFound is NEITHER healthy nor
	// terminal, and that is asserted below rather than the enum value.
	got := h.childHealth(context.Background(), fakeDynWith(), ref)
	if got != childAbsent {
		t.Errorf("NotFound: got %d, want childAbsent", got)
	}
	if got == childHealthy {
		t.Error("NotFound must never count as healthy — that was the #72/#73 defect")
	}
	if got == childFailed {
		t.Error("NotFound must never be terminal — a just-applied child self-heals")
	}
}

// The readiness treatment must be IDENTICAL to before: absent children are named in the same
// converging list, with the same reason and the same message. #261 changes what Observe does with
// that information, not what an operator reads.
func TestRollup_AbsentChildIsNamedAsConvergingAndRecordedSeparately(t *testing.T) {
	h := &handler{}
	mg := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "composition.krateo.io/v0-1-0", "kind": "Portal",
		"metadata": map[string]any{"name": "p", "namespace": "ns"},
		"status": map[string]any{"managed": []any{
			map[string]any{"apiVersion": "apps/v1", "resource": "deployments", "name": "absent", "namespace": "ns"},
		}},
	}}

	v := h.rollupManagedChildren(context.Background(), fakeDynWith(), mg)

	if v.ready {
		t.Error("an absent managed child must not be ready")
	}
	if v.reason != "Creating" {
		t.Errorf("reason = %q, want Creating — unchanged from before #261", v.reason)
	}
	if len(v.converging) != 1 {
		t.Errorf("converging names %d children, want 1 — absent children must still be NAMED "+
			"in the operator-facing list, not moved out of it", len(v.converging))
	}
	if len(v.absent) != 1 {
		t.Fatalf("absent names %d children, want 1 — Observe cannot report drift without it", len(v.absent))
	}
	if v.absent[0] != v.converging[0] {
		t.Errorf("absent %q and converging %q disagree; absent must be a SUBSET of converging",
			v.absent[0], v.converging[0])
	}
}

// This asserted `childHealthy` until #318, and the PROPERTY it was protecting is still true: a
// missing grant must never regress a working composition. What changed is where that property is
// enforced. It used to be enforced by the classifier, by calling the child healthy — which bought
// the fail-safe by making a claim about a child nobody had read, and made the gap uncountable,
// because only childUnevaluated incremented anything.
//
// It is now enforced by the VERDICT: childUnreadable enters neither `failing` nor `converging`, so
// it cannot fail or hold back a parent, and the only verdict it participates in is the case where
// NOTHING was assessed. See childrenforbidden_test.go for that arm.
//
// Rewritten rather than deleted, because the fail-safe is the thing most likely to be lost by a
// later change and this is the test that notices.
func TestChildHealth_ForbiddenDoesNotRegressAWorkingComposition(t *testing.T) {
	h := &handler{}
	dyn := fakeDynWith()
	dyn.PrependReactor("get", "deployments", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, "x", fmt.Errorf("no access"))
	})
	ref := map[string]any{"apiVersion": "apps/v1", "resource": "deployments", "name": "x", "namespace": "ns"}

	got := h.childHealth(context.Background(), dyn, ref)
	if got == childFailed || got == childConverging || got == childAbsent {
		t.Fatalf("Forbidden maps to %d, which is a state that fails or holds back its parent. A "+
			"controller SA missing ONE grant would then turn every composition using that kind "+
			"not-ready at once, converting an RBAC gap into a fleet-wide outage", got)
	}
	if got != childUnreadable {
		t.Errorf("Forbidden maps to %d, want childUnreadable (%d). childHealthy was the old "+
			"answer and it is the one #318 removed: it is not an assertion about the child, it is "+
			"the absence of one, and it was counted nowhere", got, childUnreadable)
	}
}

// ---- rollupManagedChildren aggregation --------------------------------------------------------

func setManaged(mg *unstructured.Unstructured, refs ...map[string]any) {
	items := make([]any, len(refs))
	for i, r := range refs {
		items[i] = r
	}
	_ = unstructured.SetNestedSlice(mg.Object, items, "status", "managed")
}

func TestRollup_AllHealthy(t *testing.T) {
	h := &handler{}
	cm := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "c", "namespace": "ns"}}}
	mg := &unstructured.Unstructured{Object: map[string]any{}}
	setManaged(mg, map[string]any{"apiVersion": "v1", "resource": "configmaps", "name": "c", "namespace": "ns"})
	v := h.rollupManagedChildren(context.Background(), fakeDynWith(cm), mg)
	if !v.ready || v.reason != "Available" {
		t.Fatalf("all-healthy: got ready=%v reason=%s", v.ready, v.reason)
	}
}

func TestRollup_OneFailed(t *testing.T) {
	h := &handler{}
	bad := krateoCR("False", "Unavailable", true)
	bad.SetName("db")
	_ = unstructured.SetNestedField(bad.Object, "db", "metadata", "name")
	_ = unstructured.SetNestedField(bad.Object, "ns", "metadata", "namespace")
	mg := &unstructured.Unstructured{Object: map[string]any{}}
	setManaged(mg, map[string]any{"apiVersion": "composition.krateo.io/v0-1-0", "resource": "portals", "name": "db", "namespace": "ns"})
	v := h.rollupManagedChildren(context.Background(), fakeDynWith(bad), mg)
	if v.ready || v.reason != "Unavailable" || len(v.failing) != 1 {
		t.Fatalf("one-failed: got ready=%v reason=%s failing=%v", v.ready, v.reason, v.failing)
	}
}

func TestRollup_Converging(t *testing.T) {
	h := &handler{}
	mg := &unstructured.Unstructured{Object: map[string]any{}}
	// child not seeded => NotFound => converging (no failures)
	setManaged(mg, map[string]any{"apiVersion": "apps/v1", "resource": "deployments", "name": "web", "namespace": "ns"})
	v := h.rollupManagedChildren(context.Background(), fakeDynWith(), mg)
	if v.ready || v.reason != "Creating" {
		t.Fatalf("converging: got ready=%v reason=%s", v.ready, v.reason)
	}
}

// EMPTY means present-and-empty: a reconcile decoded the release, rendered nothing, and recorded
// that. Still Available -- there are no children, so nothing can be unhealthy.
//
// This used to construct a composition with no status at all, i.e. managed ABSENT, because an
// empty render could not be written. #248 separated the two: absent now means "never recorded"
// and is ZeroEvidence (see absentmanaged_test.go). The intent of this test is unchanged; only the
// shape it had to use has.
func TestRollup_Empty(t *testing.T) {
	h := &handler{}
	mg := &unstructured.Unstructured{Object: map[string]any{
		"status": map[string]any{"managed": []any{}},
	}}
	v := h.rollupManagedChildren(context.Background(), fakeDynWith(), mg)
	if !v.ready || v.reason != "Available" {
		t.Fatalf("empty managed: got ready=%v reason=%s, want Available", v.ready, v.reason)
	}
}

// ---- readProjectedHealth ----------------------------------------------------------------------

func TestReadProjectedHealth(t *testing.T) {
	mkBool := func(b bool) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{}}
		_ = unstructured.SetNestedField(u.Object, b, "status", "health", "ready")
		return u
	}
	mkStr := func(s string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{}}
		_ = unstructured.SetNestedField(u.Object, s, "status", "health", "ready")
		return u
	}
	for _, c := range []struct {
		name           string
		mg             *unstructured.Unstructured
		ready, present bool
	}{
		{"bool-true", mkBool(true), true, true},
		{"bool-false", mkBool(false), false, true},
		{"str-true", mkStr("true"), true, true},
		{"str-false", mkStr("no"), false, true},
		{"absent", &unstructured.Unstructured{Object: map[string]any{}}, false, false},
	} {
		got := readProjectedHealth(c.mg)
		if got.ready != c.ready || got.present != c.present {
			t.Errorf("%s: got (ready=%v present=%v) want (%v %v)", c.name, got.ready, got.present, c.ready, c.present)
		}
	}
}

// A CronJob is a schedule, not a unit of work. It used to be dispatched to jobReady purely because
// it is batch/v1, where BOTH branches are unreachable against its schema — CronJobStatus has no
// `succeeded`, and backoffLimit lives under spec.jobTemplate.spec — so every CronJob returned
// childConverging forever and pinned its parent composition Ready=False with it.
func TestClassifyChild_CronJob(t *testing.T) {
	cron := func(mutate func(map[string]any)) *unstructured.Unstructured {
		obj := map[string]any{
			"apiVersion": "batch/v1",
			"kind":       "CronJob",
			"spec":       map[string]any{"schedule": "0 * * * *"},
			"status":     map[string]any{},
		}
		if mutate != nil {
			mutate(obj)
		}
		return &unstructured.Unstructured{Object: obj}
	}

	// The regression itself: a CronJob that has never fired is healthy. This is the exact shape of
	// krateo-057's preview-sandbox janitor at the moment frontend 1.6.18 added it.
	if got := classifyChild("batch", cron(nil)); got != childHealthy {
		t.Fatalf("never-fired CronJob: got %v, want childHealthy", got)
	}

	// And it stays healthy once it HAS fired — which is worth its own case, because "it will go
	// ready when the schedule first fires" was the wrong prediction that hid this for hours. The
	// fields it sets are ones jobReady never reads.
	fired := cron(func(o map[string]any) {
		o["status"] = map[string]any{
			"lastScheduleTime":   "2026-09-16T19:00:00Z",
			"lastSuccessfulTime": "2026-09-16T19:00:12Z",
		}
	})
	if got := classifyChild("batch", fired); got != childHealthy {
		t.Fatalf("fired CronJob: got %v, want childHealthy", got)
	}

	// Suspension is the one genuine not-ready state a CronJob has.
	suspended := cron(func(o map[string]any) {
		o["spec"] = map[string]any{"schedule": "0 * * * *", "suspend": true}
	})
	// A suspended CronJob is HEALTHY. childConverging would mean "not ready yet, keep waiting", but
	// suspension never lifts on its own — a chart shipping `suspend: true` would pin its composition
	// Ready=False forever, which is the same permanent-wait trap the unreachable jobReady branches
	// caused. It also matches its declared spec, which is what Ready means for a child.
	if got := classifyChild("batch", suspended); got != childHealthy {
		t.Fatalf("suspended CronJob: got %v, want childHealthy (suspension never self-resolves)", got)
	}

	// suspend:false is explicit health, not a missing field.
	notSuspended := cron(func(o map[string]any) {
		o["spec"] = map[string]any{"schedule": "0 * * * *", "suspend": false}
	})
	if got := classifyChild("batch", notSuspended); got != childHealthy {
		t.Fatalf("suspend=false CronJob: got %v, want childHealthy", got)
	}

	// Jobs must be UNAFFECTED — the new case is kind-discriminated, not a blanket batch change.
	job := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "batch/v1", "kind": "Job",
		"spec": map[string]any{"backoffLimit": int64(3)}, "status": map[string]any{"succeeded": int64(0), "failed": int64(0)},
	}}
	if got := classifyChild("batch", job); got != childConverging {
		t.Fatalf("in-flight Job: got %v, want childConverging", got)
	}
}
