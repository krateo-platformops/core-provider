package composition

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// core-provider#498: a StatefulSet, DaemonSet or ReplicaSet with no progress for longer than its
// deadline reads failed (NoProgress); a slow but steady rollout never does.

var t0 = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

func stsObj(name string, status map[string]any, spec map[string]any, annotations map[string]any) *unstructured.Unstructured {
	sp := map[string]any{"replicas": int64(3)}
	for k, v := range spec {
		sp[k] = v
	}
	st := map[string]any{
		"observedGeneration": int64(1), "replicas": int64(3), "readyReplicas": int64(1), "availableReplicas": int64(1),
		"currentReplicas": int64(1), "updatedReplicas": int64(1), "currentRevision": "a", "updateRevision": "b",
	}
	for k, v := range status {
		st[k] = v
	}
	md := map[string]any{"name": name, "namespace": "ns", "generation": int64(1)}
	if annotations != nil {
		md["annotations"] = annotations
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "StatefulSet", "metadata": md, "spec": sp, "status": st,
	}}
}

func dsObj(status, spec map[string]any) *unstructured.Unstructured {
	st := map[string]any{
		"observedGeneration": int64(1), "desiredNumberScheduled": int64(3), "currentNumberScheduled": int64(3),
		"updatedNumberScheduled": int64(1), "numberReady": int64(1), "numberAvailable": int64(1),
	}
	for k, v := range status {
		st[k] = v
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "DaemonSet",
		"metadata": map[string]any{"name": "ds", "namespace": "ns", "generation": int64(1)},
		"spec":     spec, "status": st,
	}}
}

func rsObj(status map[string]any) *unstructured.Unstructured {
	st := map[string]any{"replicas": int64(3), "readyReplicas": int64(1), "availableReplicas": int64(1), "fullyLabeledReplicas": int64(3)}
	for k, v := range status {
		st[k] = v
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "ReplicaSet",
		"metadata": map[string]any{"name": "rs", "namespace": "ns", "generation": int64(1)},
		"spec":     map[string]any{"replicas": int64(3)}, "status": st,
	}}
}

func TestProgressVerdict(t *testing.T) {
	dl := 600 * time.Second
	obj := stsObj("db", nil, nil, nil)
	first, failed, _ := progressVerdict(obj, "c", nil, t0, dl)
	if failed || !first.progressedAt.Equal(t0) {
		t.Fatalf("first sight must start the clock and not fail: %+v failed=%v", first, failed)
	}
	t.Run("stalled past the deadline fails, at it does not", func(t *testing.T) {
		if _, f, _ := progressVerdict(obj, "c", &first, t0.Add(dl), dl); f {
			t.Error("failed at exactly the deadline")
		}
		_, f, detail := progressVerdict(obj, "c", &first, t0.Add(dl+time.Second), dl)
		if !f || !strings.HasPrefix(detail, "NoProgress: 1/3 ready, 1/3 updated, no change for 10m1s, deadline 10m0s") {
			t.Errorf("failed=%v detail=%q", f, detail)
		}
	})
	t.Run("a ready count that toggles does not reset the clock (crash loop)", func(t *testing.T) {
		rec := first
		for i, ready := range []int64{0, 1, 0, 1, 0, 1} {
			o := stsObj("db", map[string]any{"readyReplicas": ready, "availableReplicas": ready}, nil, nil)
			// best starts at 1 from `first`; a toggle never rises above it.
			next, _, _ := progressVerdict(o, "c", &rec, t0.Add(time.Duration(i+1)*100*time.Second), dl)
			rec = next
		}
		if !rec.progressedAt.Equal(t0) {
			t.Fatalf("progressedAt moved to %v", rec.progressedAt)
		}
		if _, f, _ := progressVerdict(obj, "c", &rec, t0.Add(dl+time.Second), dl); !f {
			t.Error("a toggling ready count held a stalled rollout off its deadline")
		}
	})
	t.Run("a ready count above the best is progress", func(t *testing.T) {
		o := stsObj("db", map[string]any{"readyReplicas": int64(2)}, nil, nil)
		next, f, _ := progressVerdict(o, "c", &first, t0.Add(500*time.Second), dl)
		if f || !next.progressedAt.Equal(t0.Add(500*time.Second)) || next.best != 2 {
			t.Fatalf("%+v failed=%v", next, f)
		}
	})
	t.Run("a stored time in the future reads as now", func(t *testing.T) {
		future := first
		future.progressedAt = t0.Add(time.Hour)
		next, f, _ := progressVerdict(obj, "c", &future, t0, dl)
		if f || !next.progressedAt.Equal(t0) {
			t.Fatalf("%+v failed=%v", next, f)
		}
	})
}

// Each fingerprint field moves the clock; one that does not is a field the rollout can progress
// through unseen.
func TestProgressFingerprintFields(t *testing.T) {
	base := func(kind string) *unstructured.Unstructured {
		switch kind {
		case "DaemonSet":
			return dsObj(nil, map[string]any{})
		case "ReplicaSet":
			return rsObj(nil)
		}
		return stsObj("db", nil, nil, nil)
	}
	cases := []struct {
		kind, field string
		val         any
		top         string // "" status, "meta" generation
	}{
		{"StatefulSet", "updateRevision", "c", ""}, {"StatefulSet", "currentRevision", "z", ""},
		{"StatefulSet", "updatedReplicas", int64(2), ""}, {"StatefulSet", "currentReplicas", int64(2), ""},
		{"StatefulSet", "observedGeneration", int64(2), ""}, {"StatefulSet", "generation", int64(2), "meta"},
		{"DaemonSet", "desiredNumberScheduled", int64(4), ""}, {"DaemonSet", "currentNumberScheduled", int64(2), ""},
		{"DaemonSet", "updatedNumberScheduled", int64(2), ""}, {"DaemonSet", "observedGeneration", int64(2), ""},
		{"ReplicaSet", "fullyLabeledReplicas", int64(2), ""}, {"ReplicaSet", "generation", int64(2), "meta"},
	}
	for _, c := range cases {
		t.Run(c.kind+"/"+c.field, func(t *testing.T) {
			a, b := base(c.kind), base(c.kind)
			if c.top == "meta" {
				b.SetGeneration(2)
			} else {
				_ = unstructured.SetNestedField(b.Object, c.val, "status", c.field)
			}
			fa, _ := progressFingerprint(a)
			fb, _ := progressFingerprint(b)
			if fa == fb {
				t.Fatalf("%s did not change the fingerprint", c.field)
			}
		})
	}
	t.Run("ready and available are a rise over best, not part of the hash", func(t *testing.T) {
		a := stsObj("db", nil, nil, nil)
		b := stsObj("db", map[string]any{"readyReplicas": int64(0), "availableReplicas": int64(0)}, nil, nil)
		fa, ba := progressFingerprint(a)
		fb, bb := progressFingerprint(b)
		if fa != fb || ba != 1 || bb != 0 {
			t.Fatalf("fp %s/%s best %d/%d", fa, fb, ba, bb)
		}
	})
}

func TestProgressDeadlineOf(t *testing.T) {
	cases := []struct {
		ann  map[string]any
		want time.Duration
		bad  string
	}{
		{nil, defaultProgressDeadline, ""},
		{map[string]any{"krateo.io/progress-deadline-seconds": "30"}, 30 * time.Second, ""},
		{map[string]any{"krateo.io/progress-deadline-seconds": "0"}, defaultProgressDeadline, "0"},
		{map[string]any{"krateo.io/progress-deadline-seconds": "-5"}, defaultProgressDeadline, "-5"},
		{map[string]any{"krateo.io/progress-deadline-seconds": "soon"}, defaultProgressDeadline, "soon"},
	}
	for _, c := range cases {
		got, bad := progressDeadlineOf(stsObj("db", nil, nil, c.ann))
		if got != c.want || bad != c.bad {
			t.Errorf("%v: got %v/%q, want %v/%q", c.ann, got, bad, c.want, c.bad)
		}
	}
	if defaultProgressDeadline != 600*time.Second {
		t.Errorf("default deadline %v, want 600s", defaultProgressDeadline)
	}
}

// rollupOver runs the real rollup over objs as the children of mg, at now, against a fresh client: only
// mg's status carries state from one call to the next, as across a restart.
func rollupOver(t *testing.T, mg *unstructured.Unstructured, now time.Time, objs ...*unstructured.Unstructured) healthVerdict {
	t.Helper()
	progressClock = func() time.Time { return now }
	t.Cleanup(func() { progressClock = time.Now })
	gvrs := map[schema.GroupVersionResource]string{}
	rtobjs := make([]runtime.Object, 0, len(objs))
	managed := make([]any, 0, len(objs))
	for _, o := range objs {
		res := map[string]string{"StatefulSet": "statefulsets", "DaemonSet": "daemonsets", "ReplicaSet": "replicasets", "Deployment": "deployments"}[o.GetKind()]
		gvrs[schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: res}] = o.GetKind() + "List"
		rtobjs = append(rtobjs, o)
		managed = append(managed, map[string]any{"apiVersion": "apps/v1", "resource": res, "name": o.GetName(), "namespace": "ns"})
	}
	if err := unstructured.SetNestedSlice(mg.Object, managed, "status", "managed"); err != nil {
		t.Fatal(err)
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrs, rtobjs...)
	h := &handler{crds: crdIndexOf(nil)}
	v := h.rollupManagedChildrenFrom(context.Background(), dyn, mg, nil)
	if v.childProgressTracked {
		if err := writeChildProgress(mg, v.childProgress); err != nil {
			t.Fatal(err)
		}
	}
	return v
}

func newMG() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{}}}
}

func TestRollup_StalledStatefulSetFailsAtTheDeadline(t *testing.T) {
	t.Attr("okf-feature", "child-progress-deadline")
	mg := newMG()
	sts := stsObj("db", nil, nil, nil)
	if v := rollupOver(t, mg, t0, sts); v.reason != "Creating" {
		t.Fatalf("first sight: reason %q, want Creating", v.reason)
	}
	if v := rollupOver(t, mg, t0.Add(599*time.Second), sts); v.reason != "Creating" {
		t.Fatalf("inside the deadline: reason %q, want Creating", v.reason)
	}
	v := rollupOver(t, mg, t0.Add(601*time.Second), sts)
	if v.reason != "Unavailable" {
		t.Fatalf("past the deadline: reason %q, want Unavailable", v.reason)
	}
	want := "managed children not healthy: statefulsets/ns/db (NoProgress: 1/3 ready, 1/3 updated, no change for 10m1s, deadline 10m0s)"
	if !strings.Contains(v.message, "NoProgress: 1/3 ready, 1/3 updated, no change for 10m1s, deadline 10m0s") ||
		!strings.HasPrefix(v.message, "managed children not healthy: ") {
		t.Fatalf("message %q, want like %q", v.message, want)
	}
	// It recovers: the rollout moves (updatedReplicas), the clock restarts and the child reads converging.
	moved := stsObj("db", map[string]any{"updatedReplicas": int64(2)}, nil, nil)
	if v := rollupOver(t, mg, t0.Add(602*time.Second), moved); v.reason != "Creating" {
		t.Fatalf("after progress: reason %q, want Creating", v.reason)
	}
}

func TestRollup_SlowSteadyRolloutNeverFails(t *testing.T) {
	t.Attr("okf-feature", "child-progress-deadline")
	mg := newMG()
	for i := int64(0); i < 30; i++ { // 30 steps, one every 9 minutes: 4.5 hours
		o := stsObj("db", map[string]any{"updatedReplicas": i, "currentReplicas": i}, nil, nil)
		if v := rollupOver(t, mg, t0.Add(time.Duration(i)*9*time.Minute), o); v.reason != "Creating" {
			t.Fatalf("step %d: reason %q, want Creating", i, v.reason)
		}
	}
}

func TestRollup_RestartMidStallKeepsTheClock(t *testing.T) {
	mg := newMG()
	sts := stsObj("db", nil, nil, nil)
	rollupOver(t, mg, t0, sts)
	// "Restart": nothing but mg survives (rollupOver builds the handler and client afresh). A restart
	// mid-stall must not reset the clock...
	if v := rollupOver(t, mg, t0.Add(400*time.Second), sts); v.reason != "Creating" {
		t.Fatalf("reason %q", v.reason)
	}
	if v := rollupOver(t, mg, t0.Add(601*time.Second), sts); v.reason != "Unavailable" {
		t.Fatalf("a restart reset the clock: reason %q, want Unavailable", v.reason)
	}
	// ...and a controller that first sees the same stalled child with NO record starts the clock then.
	fresh := newMG()
	if v := rollupOver(t, fresh, t0.Add(10*time.Hour), sts); v.reason != "Creating" {
		t.Fatalf("first sight failed: reason %q", v.reason)
	}
}

// A status write the apiserver pruned (the CRD schema does not declare childProgress yet) reads as no
// record: first sight, converging, never failed.
func TestRollup_PrunedWriteReadsAsFirstSight(t *testing.T) {
	mg := newMG()
	sts := stsObj("db", nil, nil, nil)
	rollupOver(t, mg, t0, sts)
	unstructured.RemoveNestedField(mg.Object, "status", "childProgress") // what pruning does
	if v := rollupOver(t, mg, t0.Add(2*time.Hour), sts); v.reason != "Creating" {
		t.Fatalf("a pruned record read as a failure: reason %q", v.reason)
	}
	// A record the apiserver mangled (no time) is the same.
	_ = unstructured.SetNestedSlice(mg.Object, []any{map[string]any{"child": "statefulsets/ns/db", "fp": "x"}}, "status", "childProgress")
	if v := rollupOver(t, mg, t0.Add(4*time.Hour), sts); v.reason != "Creating" {
		t.Fatalf("an unreadable record read as a failure: reason %q", v.reason)
	}
}

func TestRollup_AnnotationOverride(t *testing.T) {
	t.Attr("okf-feature", "child-progress-deadline")
	mg := newMG()
	short := stsObj("db", nil, nil, map[string]any{"krateo.io/progress-deadline-seconds": "30"})
	rollupOver(t, mg, t0, short)
	if v := rollupOver(t, mg, t0.Add(31*time.Second), short); v.reason != "Unavailable" || !strings.Contains(v.message, "deadline 30s") {
		t.Fatalf("reason %q message %q", v.reason, v.message)
	}
	mg = newMG()
	long := stsObj("db", nil, nil, map[string]any{"krateo.io/progress-deadline-seconds": "7200"})
	rollupOver(t, mg, t0, long)
	if v := rollupOver(t, mg, t0.Add(time.Hour), long); v.reason != "Creating" {
		t.Fatalf("a 2h deadline failed at 1h: reason %q", v.reason)
	}
	mg = newMG()
	bad := stsObj("db", nil, nil, map[string]any{"krateo.io/progress-deadline-seconds": "soon"})
	rollupOver(t, mg, t0, bad)
	if v := rollupOver(t, mg, t0.Add(601*time.Second), bad); v.reason != "Unavailable" {
		t.Fatalf("an unusable annotation must fall back to the default: reason %q", v.reason)
	}
}

func TestRollup_OnDeleteIsExempt(t *testing.T) {
	t.Attr("okf-feature", "child-progress-deadline")
	onDelete := map[string]any{"updateStrategy": map[string]any{"type": "OnDelete"}}
	t.Run("StatefulSet not ready never fails", func(t *testing.T) {
		mg := newMG()
		sts := stsObj("db", nil, onDelete, nil)
		rollupOver(t, mg, t0, sts)
		if v := rollupOver(t, mg, t0.Add(24*time.Hour), sts); v.reason == "Unavailable" {
			t.Fatal("an OnDelete StatefulSet was failed by the bound")
		}
		if len(readChildProgress(mg)) != 0 {
			t.Fatal("an OnDelete child kept a clock")
		}
	})
	t.Run("DaemonSet not ready never fails", func(t *testing.T) {
		mg := newMG()
		ds := dsObj(nil, onDelete)
		rollupOver(t, mg, t0, ds)
		if v := rollupOver(t, mg, t0.Add(24*time.Hour), ds); v.reason != "Creating" {
			t.Fatalf("reason %q, want Creating", v.reason)
		}
	})
	t.Run("DaemonSet ready is healthy though not updated", func(t *testing.T) {
		ds := dsObj(map[string]any{"numberReady": int64(3), "numberAvailable": int64(3)}, onDelete) // updatedNumberScheduled stays 1
		if got := workloadEval(ds); got.state != childHealthy {
			t.Fatalf("state %d, want healthy", got.state)
		}
		// The same DaemonSet on a RollingUpdate strategy is still converging, through kstatus.
		if got := workloadEval(dsObj(map[string]any{"numberReady": int64(3), "numberAvailable": int64(3)}, map[string]any{})); got.state != childConverging {
			t.Fatalf("RollingUpdate state %d, want converging", got.state)
		}
	})
	t.Run("DaemonSet that has not observed its generation is converging", func(t *testing.T) {
		ds := dsObj(map[string]any{"numberReady": int64(3), "observedGeneration": int64(0)}, onDelete)
		ds.SetGeneration(2)
		if got := workloadEval(ds); got.state != childConverging {
			t.Fatalf("state %d, want converging", got.state)
		}
	})
}

func TestRollup_DaemonSetAndReplicaSetAreBounded(t *testing.T) {
	for name, obj := range map[string]*unstructured.Unstructured{"DaemonSet": dsObj(nil, map[string]any{}), "ReplicaSet": rsObj(nil)} {
		t.Run(name, func(t *testing.T) {
			mg := newMG()
			rollupOver(t, mg, t0, obj)
			if v := rollupOver(t, mg, t0.Add(601*time.Second), obj); v.reason != "Unavailable" || !strings.Contains(v.message, "NoProgress: 1/3 ready") {
				t.Fatalf("reason %q message %q", v.reason, v.message)
			}
		})
	}
}

func TestRollup_DeploymentIsUnchanged(t *testing.T) {
	mg := newMG()
	d := workloadObj("Deployment", 0, map[string]any{"replicas": int64(3)})
	rollupOver(t, mg, t0, d)
	if v := rollupOver(t, mg, t0.Add(24*time.Hour), d); v.reason != "Creating" {
		t.Fatalf("a Deployment is judged by its own condition only: reason %q", v.reason)
	}
	if len(readChildProgress(mg)) != 0 {
		t.Fatal("a Deployment kept a clock")
	}
}

// Past maxChildProgress a child has no clock: it stays converging and is never failed falsely.
func TestRollup_PastTheCapHasNoClock(t *testing.T) {
	mg := newMG()
	var objs []*unstructured.Unstructured
	for i := 0; i < maxChildProgress+1; i++ {
		objs = append(objs, stsObj(fmt.Sprintf("db-%02d", i), nil, nil, nil))
	}
	rollupOver(t, mg, t0, objs...)
	if n := len(readChildProgress(mg)); n != maxChildProgress {
		t.Fatalf("%d records, want %d", n, maxChildProgress)
	}
	v := rollupOver(t, mg, t0.Add(time.Hour), objs...)
	if len(v.failing) != maxChildProgress || v.total != maxChildProgress+1 {
		t.Fatalf("failing %d of %d, want %d of %d", len(v.failing), v.total, maxChildProgress, maxChildProgress+1)
	}
	for _, f := range v.failing {
		if strings.Contains(f, "db-64") {
			t.Fatalf("the child past the cap was failed: %v", f)
		}
	}
}

// A record is dropped once its child is ready, so the field stays small and a later stall starts afresh.
func TestRollup_ReadyChildDropsItsRecord(t *testing.T) {
	mg := newMG()
	rollupOver(t, mg, t0, stsObj("db", nil, nil, nil))
	ready := stsObj("db", map[string]any{"readyReplicas": int64(3), "availableReplicas": int64(3), "currentReplicas": int64(3),
		"updatedReplicas": int64(3), "currentRevision": "b"}, nil, nil)
	if v := rollupOver(t, mg, t0.Add(time.Minute), ready); !v.ready {
		t.Fatalf("ready child: %+v", v)
	}
	if _, found, _ := unstructured.NestedSlice(mg.Object, "status", "childProgress"); found {
		t.Fatal("status.childProgress kept an entry for a ready child")
	}
}
