package composition

// core-provider#697 step (c): the health rollup reuses the objects Reconcile already confirmed in a
// steady pass (plumbing v1.114.0, ReconcileResult.Reads) instead of GETting each child again.

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	xcontext "github.com/krateo-platformops/unstructured-runtime/pkg/context"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/processor"
)

var (
	gvrDeploy = chGVR("apps", "v1", "deployments")
	gvrCM     = chGVR("", "v1", "configmaps")
	gvrCR     = chGVR("example.org", "v1", "widgets")
	gvrCRole  = chGVR("rbac.authorization.k8s.io", "v1", "clusterroles")
	gvrSecret = chGVR("", "v1", "secrets")
)

func objOf(apiVersion, kind, ns, name string, extra map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": apiVersion, "kind": kind,
		"metadata": map[string]any{"name": name},
	}}
	if ns != "" {
		u.SetNamespace(ns)
	}
	for k, v := range extra {
		u.Object[k] = v
	}
	return u
}

func deployObj(name string, ready int64) *unstructured.Unstructured {
	return objOf("apps/v1", "Deployment", "ns", name, map[string]any{
		"spec":   map[string]any{"replicas": int64(1)},
		"status": map[string]any{"replicas": int64(1), "updatedReplicas": int64(1), "availableReplicas": ready, "readyReplicas": ready, "conditions": availableIf(ready)},
	})
}
func cmObj(name string) *unstructured.Unstructured { return objOf("v1", "ConfigMap", "ns", name, nil) }
func crObj(name string) *unstructured.Unstructured {
	return objOf("example.org/v1", "Widget", "ns", name, nil)
}
func clusterRoleObj(name string) *unstructured.Unstructured {
	return objOf("rbac.authorization.k8s.io/v1", "ClusterRole", "", name, nil)
}

func readOf(gvr schema.GroupVersionResource, ns string, o *unstructured.Unstructured) helmconfig.ChildRead {
	return helmconfig.ChildRead{GVR: gvr, Namespace: ns, Name: o.GetName(), Object: o}
}

// managedFor builds status.managed through populateManagedResources itself, so the keys under test
// are the ones the production inventory has: plural resource from apiVersion+kind, the release
// namespace defaulted for a namespaced child that rendered none, "" for a cluster-scoped one.
func managedFor(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Group: "example.org", Version: "v1", Kind: "Widget"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRole"}, meta.RESTScopeRoot)
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Secret"}, meta.RESTScopeNamespace)
	h := &handler{mapper: mapper, pluralizer: &mockPluralizer{
		gvrMap: map[schema.GroupVersionKind]schema.GroupVersionResource{
			{Group: "apps", Version: "v1", Kind: "Deployment"}:                       gvrDeploy,
			{Version: "v1", Kind: "ConfigMap"}:                                       gvrCM,
			{Group: "example.org", Version: "v1", Kind: "Widget"}:                    gvrCR,
			{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRole"}: gvrCRole,
			{Version: "v1", Kind: "Secret"}:                                          gvrSecret,
		},
		errMap: map[schema.GroupVersionKind]error{},
	}}
	// No namespace on any of them: the defaulting is part of what the keys must match.
	md := func(av, kind, name string) processor.MinimalMetadata {
		return processor.MinimalMetadata{APIVersion: av, Kind: kind, Metadata: processor.Metadata{Name: name}}
	}
	managed, err := h.populateManagedResources([]processor.MinimalMetadata{
		md("apps/v1", "Deployment", "web"),
		md("v1", "ConfigMap", "cfg"),
		md("example.org/v1", "Widget", "w1"),
		md("rbac.authorization.k8s.io/v1", "ClusterRole", "cr1"),
	}, "ns")
	if err != nil {
		t.Fatal(err)
	}
	mg := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "composition.krateo.io/v1-0-0", "kind": "Fireworks",
		"metadata": map[string]any{"name": "f", "namespace": "ns"},
	}}
	if err := unstructured.SetNestedSlice(mg.Object, managed, "status", "managed"); err != nil {
		t.Fatal(err)
	}
	return mg
}

// steadyReads is Reads for the managedFor fixture, every child healthy.
func steadyReads() []helmconfig.ChildRead {
	return []helmconfig.ChildRead{
		readOf(gvrDeploy, "ns", deployObj("web", 1)),
		readOf(gvrCM, "ns", cmObj("cfg")),
		readOf(gvrCR, "ns", crObj("w1")),
		readOf(gvrCRole, "", clusterRoleObj("cr1")),
	}
}

// getCounter counts the GETs a fake dynamic client is asked for, by child name.
type getCounter struct {
	mu   sync.Mutex
	gets map[string]int
}

func (c *getCounter) total() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, v := range c.gets {
		n += v
	}
	return n
}

// countingDyn is a fake dynamic client over objs that counts the GETs it is asked for.
func countingDyn(objs ...runtime.Object) (*dynamicfake.FakeDynamicClient, *getCounter) {
	d := fakeDynWith(objs...)
	c := &getCounter{gets: map[string]int{}}
	d.PrependReactor("get", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if g, ok := a.(k8stesting.GetAction); ok {
			c.mu.Lock()
			c.gets[g.GetName()]++
			c.mu.Unlock()
		}
		return false, nil, nil
	})
	return d, c
}

// liveHealthy is every fixture child, healthy, as the apiserver would serve it.
func liveHealthy() []runtime.Object {
	return []runtime.Object{deployObj("web", 1), cmObj("cfg"), crObj("w1"), clusterRoleObj("cr1")}
}

func TestReconcileReadsOf_TheRule(t *testing.T) {
	reads := steadyReads()
	boom := fmt.Errorf("boom")
	cases := []struct {
		name  string
		res   *helmconfig.ReconcileResult
		err   error
		reuse bool
	}{
		{"steady pass with reads", &helmconfig.ReconcileResult{Reads: reads}, nil, true},
		{"a Changed pass reached step 7: Reads predates the Upgrade", &helmconfig.ReconcileResult{Changed: true, Reads: reads}, nil, false},
		{"a Reconcile error", &helmconfig.ReconcileResult{Reads: reads}, boom, false},
		{"a partial apply: result and error", &helmconfig.ReconcileResult{AppliedPartially: true, Reads: reads}, boom, false},
		{"nil result", nil, nil, false},
		{"nil Reads (helm upgrade, retry and install paths, CollectReads off)", &helmconfig.ReconcileResult{}, nil, false},
		{"WriteNothing: Reads is empty, never collected", &helmconfig.ReconcileResult{WriteWithheld: true}, nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := reconcileReadsOf(c.res, c.err)
			if (got != nil) != c.reuse {
				t.Fatalf("reconcileReadsOf reusable=%v, want %v", got != nil, c.reuse)
			}
			if got != nil && len(got.objs) != len(reads) {
				t.Fatalf("keyed %d reads, want %d", len(got.objs), len(reads))
			}
		})
	}
}

// 1 per child at steady state is Reconcile's own read; the rollup adds none. Namespaced (with the
// release namespace defaulted) and cluster-scoped children both match their key.
func TestRollupReads_SteadyPassReusesEveryChildAndMakesNoGET(t *testing.T) {
	mg := managedFor(t)
	// The apiserver holds NONE of them: a GET would read each as absent and the verdict would be Creating.
	dyn, gets := countingDyn()
	reads := reconcileReadsOf(&helmconfig.ReconcileResult{Reads: steadyReads()}, nil)

	v := (&handler{}).rollupManagedChildrenFrom(context.Background(), dyn, mg, reads)

	if !v.ready || len(v.absent) != 0 {
		t.Fatalf("verdict ready=%v absent=%v converging=%v, want ready from the reads alone", v.ready, v.absent, v.converging)
	}
	if n := gets.total(); n != 0 {
		t.Fatalf("the rollup made %d GETs on a steady pass, want 0 (%v)", n, gets.gets)
	}
	if reads.reused != 4 || reads.gotten != 0 {
		t.Fatalf("tally reused=%d get=%d, want 4 and 0", reads.reused, reads.gotten)
	}
}

// A Changed pass: Reads holds the merge's state from BEFORE the real Upgrade. The rollup must GET
// every child and roll up the healed state, not the stale one.
func TestRollupReads_ChangedPassGETsEveryChildAndRollsUpTheHealedState(t *testing.T) {
	mg := managedFor(t)
	stale := steadyReads()
	stale[0] = readOf(gvrDeploy, "ns", deployObj("web", 0)) // the merge's state: not ready yet
	res := &helmconfig.ReconcileResult{Changed: true, Reads: stale}
	dyn, gets := countingDyn(liveHealthy()...) // healed by the Upgrade

	reads := reconcileReadsOf(res, nil)
	v := (&handler{}).rollupManagedChildrenFrom(context.Background(), dyn, mg, reads)

	if n := gets.total(); n != 4 {
		t.Fatalf("a Changed pass made %d GETs, want one per child (4): %v", n, gets.gets)
	}
	if !v.ready {
		t.Fatalf("the rollup read the pre-Upgrade state (ready=%v converging=%v), want the healed one", v.ready, v.converging)
	}
	if reads != nil {
		t.Fatalf("a Changed pass produced reusable reads: %+v", reads)
	}
}

// A managed entry Reconcile did not confirm is GOTTEN: never assumed healthy, never assumed absent.
func TestRollupReads_AChildAbsentFromReadsIsGOTTEN(t *testing.T) {
	t.Run("present live and sick: its own state decides", func(t *testing.T) {
		mg := managedFor(t)
		partial := steadyReads()[1:] // no Deployment in Reads
		dyn, gets := countingDyn(deployObj("web", 0), cmObj("cfg"), crObj("w1"), clusterRoleObj("cr1"))
		reads := reconcileReadsOf(&helmconfig.ReconcileResult{Reads: partial}, nil)

		v := (&handler{}).rollupManagedChildrenFrom(context.Background(), dyn, mg, reads)

		if gets.gets["web"] != 1 || gets.total() != 1 {
			t.Fatalf("GETs = %v, want exactly one, for the child absent from Reads", gets.gets)
		}
		if v.ready {
			t.Fatal("an unready Deployment absent from Reads was read as healthy")
		}
		if reads.reused != 3 || reads.gotten != 1 {
			t.Fatalf("tally reused=%d get=%d, want 3 and 1", reads.reused, reads.gotten)
		}
	})
	t.Run("absent from Reads and from the cluster: absent, not healthy", func(t *testing.T) {
		mg := managedFor(t)
		dyn, _ := countingDyn(cmObj("cfg"), crObj("w1"), clusterRoleObj("cr1"))
		reads := reconcileReadsOf(&helmconfig.ReconcileResult{Reads: steadyReads()[1:]}, nil)
		v := (&handler{}).rollupManagedChildrenFrom(context.Background(), dyn, mg, reads)
		if v.ready || len(v.absent) != 1 {
			t.Fatalf("ready=%v absent=%v, want the missing Deployment named absent", v.ready, v.absent)
		}
	})
	t.Run("a read under another namespace is not this child", func(t *testing.T) {
		mg := managedFor(t)
		wrong := steadyReads()
		wrong[1] = readOf(gvrCM, "other", cmObj("cfg"))
		dyn, gets := countingDyn(liveHealthy()...)
		reads := reconcileReadsOf(&helmconfig.ReconcileResult{Reads: wrong}, nil)
		_ = (&handler{}).rollupManagedChildrenFrom(context.Background(), dyn, mg, reads)
		if gets.gets["cfg"] != 1 || gets.total() != 1 {
			t.Fatalf("GETs = %v, want one, for the child whose key did not match", gets.gets)
		}
	})
	t.Run("a cluster-scoped read keyed with a namespace is not this child", func(t *testing.T) {
		mg := managedFor(t)
		wrong := steadyReads()
		wrong[3] = readOf(gvrCRole, "ns", clusterRoleObj("cr1"))
		dyn, gets := countingDyn(liveHealthy()...)
		reads := reconcileReadsOf(&helmconfig.ReconcileResult{Reads: wrong}, nil)
		_ = (&handler{}).rollupManagedChildrenFrom(context.Background(), dyn, mg, reads)
		if gets.gets["cr1"] != 1 || gets.total() != 1 {
			t.Fatalf("GETs = %v, want one, for the cluster-scoped child", gets.gets)
		}
	})
}

// A Reconcile error, or a nil Reads: every child is GOTTEN, as before this change.
func TestRollupReads_AnErrorOrNilReadsGETsEveryChild(t *testing.T) {
	for _, c := range []struct {
		name string
		res  *helmconfig.ReconcileResult
		err  error
	}{
		{"error", &helmconfig.ReconcileResult{Reads: steadyReads()}, fmt.Errorf("reconcile failed")},
		{"nil result", nil, nil},
		{"nil Reads", &helmconfig.ReconcileResult{}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			dyn, gets := countingDyn(liveHealthy()...)
			reads := reconcileReadsOf(c.res, c.err)
			v := (&handler{}).rollupManagedChildrenFrom(context.Background(), dyn, managedFor(t), reads)
			if n := gets.total(); n != 4 {
				t.Fatalf("%d GETs, want 4: %v", n, gets.gets)
			}
			if !v.ready {
				t.Fatalf("verdict not ready: %v", v.converging)
			}
		})
	}
}

// allLevelsLogger records every level with its values, which is what an operator's log sink gets.
type allLevelsLogger struct {
	mu    *sync.Mutex
	lines *[]string
}

func (l allLevelsLogger) add(level, msg string, kv ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	*l.lines = append(*l.lines, level+" "+msg+" "+fmt.Sprint(kv...))
}
func (l allLevelsLogger) Info(msg string, kv ...any)  { l.add("info", msg, kv...) }
func (l allLevelsLogger) Debug(msg string, kv ...any) { l.add("debug", msg, kv...) }
func (l allLevelsLogger) Warn(msg string, kv ...any)  { l.add("warn", msg, kv...) }
func (l allLevelsLogger) Error(err error, msg string, kv ...any) {
	l.add("error", msg, append([]any{err}, kv...)...)
}
func (l allLevelsLogger) WithValues(kv ...any) logging.Logger { return l }
func (l allLevelsLogger) WithName(string) logging.Logger      { return l }

// Reads carries Secret data. Nothing the cdc logs, at any level, may contain it.
func TestRollupReads_NeverLogsAReadObject(t *testing.T) {
	const fixtureValue = "never-log-this-697-fixture"
	fixtureB64 := base64.StdEncoding.EncodeToString([]byte(fixtureValue))
	secret := objOf("v1", "Secret", "ns", "creds", map[string]any{
		"data":       map[string]any{"password": fixtureB64},
		"stringData": map[string]any{"password": fixtureValue},
	})
	mg := managedFor(t)
	managed, _, _ := unstructured.NestedSlice(mg.Object, "status", "managed")
	managed = append(managed, map[string]any{"apiVersion": "v1", "resource": "secrets", "name": "creds", "namespace": "ns"})
	_ = unstructured.SetNestedSlice(mg.Object, managed, "status", "managed")
	rs := append(steadyReads(), readOf(gvrSecret, "ns", secret))

	lines := &[]string{}
	ctx := xcontext.BuildContext(context.Background(), xcontext.WithLogger(allLevelsLogger{mu: &sync.Mutex{}, lines: lines}))
	dyn, _ := countingDyn()
	res := &helmconfig.ReconcileResult{Reads: rs}
	reads := reconcileReadsOf(res, nil)
	v := (&handler{}).rollupManagedChildrenFrom(ctx, dyn, mg, reads)
	if !v.ready {
		t.Fatalf("setup: rollup not ready: %v", v.converging)
	}
	// The error path as well: a Forbidden GET for the same child logs its error text.
	_ = (&handler{}).rollupManagedChildrenFrom(ctx, fakeDynForbidding([]string{"creds"}), mg, nil)

	// CALIBRATION, both ways: the capture reaches this code (the rollup's own Debug line is there),
	// and the detector fires on a line that does carry the value.
	leaks := func(text string) bool {
		for _, needle := range []string{fixtureValue, fixtureB64, fmt.Sprint(secret.Object)} {
			if strings.Contains(text, needle) {
				return true
			}
		}
		return false
	}
	joined := strings.Join(*lines, "\n")
	if !strings.Contains(joined, "rollup reads") {
		t.Fatalf("the capture saw no rollup line (%d lines): a silence below would be vacuous", len(*lines))
	}
	if !leaks("debug probe " + fmt.Sprint("password", fixtureValue)) {
		t.Fatal("the detector cannot see the value it looks for")
	}
	if leaks(joined) {
		t.Fatalf("a log line carries the Secret's content:\n%s", joined)
	}
}

// availableIf is the Available condition a settled Deployment carries (kstatus reads it, #826).
func availableIf(ready int64) []any {
	if ready < 1 {
		return []any{}
	}
	return []any{map[string]any{"type": "Available", "status": "True"}}
}
