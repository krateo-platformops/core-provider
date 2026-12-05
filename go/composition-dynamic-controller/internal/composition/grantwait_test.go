package composition

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/conditionreason"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/rbacgrant"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/archive"
	"github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

// The wait-for-grant decision, wired: what checkGrant reads, how many GETs it makes, and which conditions
// each marker and heartbeat state ends in. The reasons are read from the code's constants, never retyped.

type grantPluralizer struct{}

func (grantPluralizer) GVKtoGVR(gvk schema.GroupVersionKind) (schema.GroupVersionResource, error) {
	return schema.GroupVersionResource{Group: gvk.Group, Version: gvk.Version, Resource: "fireworks"}, nil
}

const grantRelease = "fw-abc123"

var grantNow = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

func grantComposition(conds ...metav1.Condition) *unstructured.Unstructured {
	mg := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "composition.krateo.io/v0-1-0", "kind": "Firework",
		"metadata": map[string]any{"name": "fw", "namespace": "ns1", "uid": "uid-1"},
		"spec":     map[string]any{"k": "v1"},
	}}
	if len(conds) > 0 {
		if err := unstructuredtools.SetConditions(mg, conds...); err != nil {
			panic(err)
		}
	}
	return mg
}

func grantHandler(t *testing.T) *handler {
	t.Helper()
	h := &handler{pluralizer: grantPluralizer{}, saName: "cdc", saNamespace: "ns1", chartInspectorUrl: "http://inspector"}
	h.grant = &grantGate{now: func() time.Time { return grantNow }, leaseNamespace: "krateo-system"}
	return h
}

func grantPkg() *archive.Info {
	return &archive.Info{URL: "http://chart/x.tgz", Version: "0.1.0", Repo: "r",
		CompositionDefinitionInfo: &archive.CompositionDefinitionInfo{Name: "fw", Namespace: "krateo-system", Generation: 3}}
}

func expectedDigest(t *testing.T, h *handler, mg *unstructured.Unstructured) string {
	t.Helper()
	return rbacgrant.Digest(h.grantInputs(mg, grantPkg(), grantRelease))
}

func markerObject(state, digest, message string) *unstructured.Unstructured {
	ann := map[string]any{}
	if state != "" {
		ann[rbacgrant.AnnotationGrantState] = state
	}
	if digest != "" {
		ann[rbacgrant.AnnotationGrantDigest] = digest
	}
	if message != "" {
		ann[rbacgrant.AnnotationGrantMessage] = message
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "ClusterRole",
		"metadata": map[string]any{"name": grantRelease + rbacgrant.MarkerClusterRoleSuffix, "annotations": ann},
	}}
}

func leaseObject(renewed time.Time, seconds int64) *unstructured.Unstructured {
	spec := map[string]any{"renewTime": renewed.Format("2006-01-02T15:04:05.000000Z07:00")}
	if seconds > 0 {
		spec["leaseDurationSeconds"] = seconds
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "coordination.k8s.io/v1", "kind": "Lease",
		"metadata": map[string]any{"name": rbacgrant.HeartbeatLeaseName, "namespace": "krateo-system"},
		"spec":     spec,
	}}
}

func fakeCluster(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		grantClusterRoleGVR: "ClusterRoleList", grantLeaseGVR: "LeaseList",
	}, objs...)
}

func gets(c *dynamicfake.FakeDynamicClient, resource string) int {
	n := 0
	for _, a := range c.Actions() {
		if a.GetVerb() == "get" && a.GetResource().Resource == resource {
			n++
		}
	}
	return n
}

func findCond(conds []metav1.Condition, typ string) *metav1.Condition {
	for i := range conds {
		if conds[i].Type == typ {
			return &conds[i]
		}
	}
	return nil
}

func TestCheckGrant_EachMarkerState(t *testing.T) {
	h := grantHandler(t)
	mg := grantComposition()
	good := expectedDigest(t, h, mg)
	other := strings.Repeat("ab", 32)
	fresh := leaseObject(grantNow.Add(-5*time.Second), 30)
	stale := leaseObject(grantNow.Add(-5*time.Minute), 30)

	tests := []struct {
		name string
		objs []runtime.Object
		// outcome and the reasons it must carry, from the code's constants
		outcome   rbacgrant.Outcome
		rbac      string
		rbacState metav1.ConditionStatus
		ready     string // "" : no Ready returned
		leaseGets int
		message   string
	}{
		{"granted with the matching digest proceeds, on the existing reason", []runtime.Object{markerObject(rbacgrant.GrantStateGranted, good, "")},
			rbacgrant.Proceed, conditionreason.ReasonRBACApplied, metav1.ConditionTrue, "", 0, ""},
		{"marker absent, heartbeat fresh: pending", []runtime.Object{fresh},
			rbacgrant.Pending, conditionreason.ReasonRBACGrantPending, metav1.ConditionUnknown, conditionreason.Creating.String(), 1, ""},
		{"stale digest, heartbeat fresh: pending, not granted", []runtime.Object{markerObject(rbacgrant.GrantStateGranted, other, ""), fresh},
			rbacgrant.Pending, conditionreason.ReasonRBACGrantPending, metav1.ConditionUnknown, conditionreason.Creating.String(), 1, ""},
		{"a marker with no state, heartbeat fresh: pending", []runtime.Object{markerObject("", good, ""), fresh},
			rbacgrant.Pending, conditionreason.ReasonRBACGrantPending, metav1.ConditionUnknown, conditionreason.Creating.String(), 1, ""},
		{"refused for these inputs: GrantRefused, Ready Unavailable, the marker's message", []runtime.Object{markerObject(rbacgrant.GrantStateRefused, good, "rule * on rbac.authorization.k8s.io is wider than policy")},
			rbacgrant.Refused, conditionreason.ReasonRBACGrantRefused, metav1.ConditionFalse, conditionreason.Unavailable.String(), 0, "wider than policy"},
		{"refused for other inputs is stale: pending", []runtime.Object{markerObject(rbacgrant.GrantStateRefused, other, "old refusal"), fresh},
			rbacgrant.Pending, conditionreason.ReasonRBACGrantPending, metav1.ConditionUnknown, conditionreason.Creating.String(), 1, ""},
		{"marker absent, heartbeat stale: GrantorUnavailable", []runtime.Object{stale},
			rbacgrant.Unavailable, conditionreason.ReasonRBACGrantorUnavailable, metav1.ConditionUnknown, conditionreason.Creating.String(), 1, "stale"},
		{"marker absent, no heartbeat Lease: GrantorUnavailable", nil,
			rbacgrant.Unavailable, conditionreason.ReasonRBACGrantorUnavailable, metav1.ConditionUnknown, conditionreason.Creating.String(), 1, "no heartbeat"},
		{"stale digest, heartbeat stale: GrantorUnavailable", []runtime.Object{markerObject(rbacgrant.GrantStateGranted, other, ""), stale},
			rbacgrant.Unavailable, conditionreason.ReasonRBACGrantorUnavailable, metav1.ConditionUnknown, conditionreason.Creating.String(), 1, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := fakeCluster(tc.objs...)
			v, err := h.checkGrant(context.Background(), mg, grantPkg(), c, grantRelease)
			if err != nil {
				t.Fatal(err)
			}
			if v.outcome != tc.outcome {
				t.Fatalf("outcome %s, want %s (%s)", v.outcome, tc.outcome, v.message)
			}
			if v.rbac.Type != ConditionTypeRBACComplete || v.rbac.Reason != tc.rbac || v.rbac.Status != tc.rbacState {
				t.Errorf("RBACComplete = %s/%s/%s, want %s/%s", v.rbac.Type, v.rbac.Status, v.rbac.Reason, tc.rbacState, tc.rbac)
			}
			switch {
			case tc.ready == "" && v.ready != nil:
				t.Errorf("Ready %+v returned, want none", *v.ready)
			case tc.ready != "" && (v.ready == nil || v.ready.Reason != tc.ready || v.ready.Type != "Ready"):
				t.Errorf("Ready = %+v, want reason %s", v.ready, tc.ready)
			}
			if !strings.Contains(v.rbac.Message, tc.message) {
				t.Errorf("message %q does not contain %q", v.rbac.Message, tc.message)
			}
			if got := gets(c, "clusterroles"); got != 1 {
				t.Errorf("%d GETs of the ClusterRole, want exactly 1 per pass", got)
			}
			if got := gets(c, "leases"); got != tc.leaseGets {
				t.Errorf("%d GETs of the Lease, want %d", got, tc.leaseGets)
			}
			for _, a := range c.Actions() {
				if a.GetVerb() != "get" {
					t.Errorf("the wait path made a %s on %s: it may only read", a.GetVerb(), a.GetResource().Resource)
				}
			}
		})
	}
}

// A refusal is a verdict, so the existing Ready=Unavailable row carries it; the others wait on Creating. The
// requeue is the pass's own RecheckAfter: RequeueAfter would write no condition at all.
func TestCheckGrant_RecheckAndReadyByOutcome(t *testing.T) {
	h := grantHandler(t)
	mg := grantComposition()
	good := expectedDigest(t, h, mg)
	cases := []struct {
		objs    []runtime.Object
		recheck time.Duration
	}{
		{[]runtime.Object{leaseObject(grantNow, 30)}, grantPendingRecheck},
		{nil, grantUnavailableRecheck},
		{[]runtime.Object{markerObject(rbacgrant.GrantStateGranted, good, "")}, 0},
		{[]runtime.Object{markerObject(rbacgrant.GrantStateRefused, good, "no")}, 0},
	}
	for _, tc := range cases {
		v, err := h.checkGrant(context.Background(), mg, grantPkg(), fakeCluster(tc.objs...), grantRelease)
		if err != nil {
			t.Fatal(err)
		}
		if v.recheck != tc.recheck {
			t.Errorf("%s: recheck %s, want %s", v.outcome, v.recheck, tc.recheck)
		}
	}
}

// The two-minute window: the anchor is the stored RBACComplete=Unknown transition, so a restarted controller
// does not restart it; fresh heartbeat throughout.
func TestCheckGrant_PendingWindow(t *testing.T) {
	h := grantHandler(t)
	fresh := leaseObject(grantNow.Add(-time.Second), 30)
	for _, tc := range []struct {
		name   string
		since  time.Duration // how long the stored condition has said GrantPending
		reason string
		want   rbacgrant.Outcome
	}{
		{"just under two minutes", 2*time.Minute - time.Second, conditionreason.ReasonRBACGrantPending, rbacgrant.Pending},
		{"over two minutes", 2*time.Minute + time.Second, conditionreason.ReasonRBACGrantPending, rbacgrant.Unavailable},
		{"over two minutes, already GrantorUnavailable: stays so", 10 * time.Minute, conditionreason.ReasonRBACGrantorUnavailable, rbacgrant.Unavailable},
		{"a stored NotEvaluated is no anchor", 10 * time.Minute, conditionreason.ReasonRBACNotEvaluated, rbacgrant.Pending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mg := grantComposition(metav1.Condition{Type: ConditionTypeRBACComplete, Status: metav1.ConditionUnknown, Reason: tc.reason,
				LastTransitionTime: metav1.NewTime(grantNow.Add(-tc.since))})
			v, err := h.checkGrant(context.Background(), mg, grantPkg(), fakeCluster(fresh), grantRelease)
			if err != nil {
				t.Fatal(err)
			}
			if v.outcome != tc.want {
				t.Errorf("outcome %s, want %s", v.outcome, tc.want)
			}
		})
	}
}

// The #577 grace, reused: a composition already Ready keeps it for inspectorUnreachableGrace from when the grant
// first went missing, and is not told Creating; past it, or when never Ready, Ready reads Creating.
func TestCheckGrant_AlreadyReadyKeepsItForTheGrace(t *testing.T) {
	h := grantHandler(t)
	stale := leaseObject(grantNow.Add(-time.Hour), 30)
	for _, tc := range []struct {
		name      string
		ready     metav1.ConditionStatus // "": no Ready stored
		away      time.Duration
		wantReady bool
	}{
		{"Ready, away 4m59s: kept", metav1.ConditionTrue, inspectorUnreachableGrace - time.Second, false},
		{"Ready, away 5m01s: reported", metav1.ConditionTrue, inspectorUnreachableGrace + time.Second, true},
		{"never Ready: Creating at once", "", time.Second, true},
		{"Ready=False stored: Creating", metav1.ConditionFalse, time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conds := []metav1.Condition{{Type: ConditionTypeRBACComplete, Status: metav1.ConditionUnknown, Reason: conditionreason.ReasonRBACGrantorUnavailable,
				LastTransitionTime: metav1.NewTime(grantNow.Add(-tc.away))}}
			if tc.ready != "" {
				conds = append(conds, metav1.Condition{Type: "Ready", Status: tc.ready, Reason: "Available", LastTransitionTime: metav1.NewTime(grantNow.Add(-time.Hour))})
			}
			v, err := h.checkGrant(context.Background(), grantComposition(conds...), grantPkg(), fakeCluster(stale), grantRelease)
			if err != nil {
				t.Fatal(err)
			}
			if v.outcome != rbacgrant.Unavailable {
				t.Fatalf("outcome %s", v.outcome)
			}
			if got := v.ready != nil; got != tc.wantReady {
				t.Errorf("Ready returned = %v, want %v", got, tc.wantReady)
			}
			if tc.wantReady {
				// An already-Ready composition past the grace is Unknown/GrantNotSettled (it is running, not
				// "setting up"); one that never was Ready, or whose Ready is False, stays False/Creating.
				wantR, wantS := conditionreason.ReasonGrantNotSettled, metav1.ConditionUnknown
				if tc.ready != metav1.ConditionTrue {
					wantR, wantS = conditionreason.Creating.String(), metav1.ConditionFalse
				}
				if v.ready.Reason != wantR || v.ready.Status != wantS {
					t.Errorf("Ready = %s/%s, want %s/%s", v.ready.Status, v.ready.Reason, wantS, wantR)
				}
				if tc.ready == metav1.ConditionTrue && !strings.Contains(v.ready.Message, "not settled since") {
					t.Errorf("message %q does not say since when", v.ready.Message)
				}
			}
			if v.rbac.Reason != conditionreason.ReasonRBACGrantorUnavailable {
				t.Errorf("RBACComplete reason %s, want %s: the grace is Ready's, RBACComplete always says so", v.rbac.Reason, conditionreason.ReasonRBACGrantorUnavailable)
			}
		})
	}
}

// A marker or a heartbeat that cannot be READ is an error: never a missing grant, never a proceed.
func TestCheckGrant_UnreadableIsAnError(t *testing.T) {
	h := grantHandler(t)
	mg := grantComposition()
	forbid := func(c *dynamicfake.FakeDynamicClient, resource string) {
		c.PrependReactor("get", resource, func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: resource}, "x", errors.New("no"))
		})
	}
	c := fakeCluster()
	forbid(c, "clusterroles")
	if v, err := h.checkGrant(context.Background(), mg, grantPkg(), c, grantRelease); err == nil || v != nil {
		t.Errorf("an unreadable marker gave %+v, %v; want an error", v, err)
	}
	c = fakeCluster()
	forbid(c, "leases")
	if v, err := h.checkGrant(context.Background(), mg, grantPkg(), c, grantRelease); err == nil || v != nil {
		t.Errorf("an unreadable heartbeat gave %+v, %v; want an error", v, err)
	}
	// ...but a decisive marker never reads the heartbeat, so an unreadable one does not matter.
	good := expectedDigest(t, h, mg)
	c = fakeCluster(markerObject(rbacgrant.GrantStateGranted, good, ""))
	forbid(c, "leases")
	if v, err := h.checkGrant(context.Background(), mg, grantPkg(), c, grantRelease); err != nil || v.outcome != rbacgrant.Proceed {
		t.Errorf("a granted marker with an unreadable heartbeat gave %+v, %v; want Proceed", v, err)
	}
}

// Each digest input, changed alone, makes the marker stale. The composition's values are not an input of their
// own: a change of them bumps metadata.generation, which is.
func TestGrantInputs_EachChangeMakesTheMarkerStale(t *testing.T) {
	h := grantHandler(t)
	mg := grantComposition()
	mg.SetGeneration(4)
	pkg := grantPkg()
	pkg.CompositionDefinitionInfo.UID = "def-uid"
	base := rbacgrant.Digest(h.grantInputs(mg, pkg, grantRelease))
	for name, change := range map[string]func(*unstructured.Unstructured, *archive.Info, *string){
		"composition generation (a values change)": func(m *unstructured.Unstructured, _ *archive.Info, _ *string) { m.SetGeneration(5) },
		"composition uid":                          func(m *unstructured.Unstructured, _ *archive.Info, _ *string) { m.SetUID("uid-2") },
		"release":                                  func(_ *unstructured.Unstructured, _ *archive.Info, r *string) { *r = "other" },
		"definition uid": func(_ *unstructured.Unstructured, p *archive.Info, _ *string) {
			p.CompositionDefinitionInfo.UID = "def-2"
		},
		"definition generation": func(_ *unstructured.Unstructured, p *archive.Info, _ *string) {
			p.CompositionDefinitionInfo.Generation++
		},
		"chart url":     func(_ *unstructured.Unstructured, p *archive.Info, _ *string) { p.URL += "x" },
		"chart version": func(_ *unstructured.Unstructured, p *archive.Info, _ *string) { p.Version = "0.2.0" },
		"chart digest":  func(_ *unstructured.Unstructured, p *archive.Info, _ *string) { p.ChartDigest = "sha256:abc" },
	} {
		m, p, rel := mg.DeepCopy(), *pkg, grantRelease
		cd := *pkg.CompositionDefinitionInfo
		p.CompositionDefinitionInfo = &cd
		change(m, &p, &rel)
		if rbacgrant.Digest(h.grantInputs(m, &p, rel)) == base {
			t.Errorf("%s: the digest did not move", name)
		}
	}
	// What is not an input does not move it: the service account, the chart repo.
	h2, p2 := grantHandler(t), *pkg
	h2.saName = "cdc-2"
	p2.Repo = "other"
	if rbacgrant.Digest(h2.grantInputs(mg, &p2, grantRelease)) != base {
		t.Error("an input the contract does not name moved the digest")
	}
}

// The flag is off unless the environment says wait.
func TestGrantGateFor(t *testing.T) {
	if grantGateFor(false) != nil {
		t.Error("the gate exists with the flag off: the controller would wait for a grant nobody asked for")
	}
	if g := grantGateFor(true); g == nil || g.now == nil {
		t.Error("no gate with the flag on")
	}
	if NewHandler(&HandlerOptions{}).(*handler).grant != nil {
		t.Error("a handler built with default options waits for grants")
	}
	if NewHandler(&HandlerOptions{RBACGrantWait: true}).(*handler).grant == nil {
		t.Error("a handler built with RBACGrantWait does not wait for grants")
	}
}

func TestWaitingCreateResult(t *testing.T) {
	v := &grantVerdict{outcome: rbacgrant.Pending, rbac: conditionreason.RBACGrantPending.WithMessage("m"), recheck: grantPendingRecheck}
	res, ok := waitingCreateResult(controller.CreateNotCommitted(&grantWaiting{verdict: v}))
	if !ok || res.Requested || res.RecheckAfter != grantPendingRecheck || len(res.Conditions) != 1 {
		t.Errorf("a waiting create gave %+v ok=%v: it must request nothing, recheck, and carry the condition", res, ok)
	}
	if _, ok := waitingCreateResult(errors.New("boom")); ok {
		t.Error("an ordinary failure was read as a wait")
	}
	if c := findCond(res.Conditions, ConditionTypeRBACComplete); c == nil || c.Reason != conditionreason.ReasonRBACGrantPending {
		t.Errorf("conditions %+v", res.Conditions)
	}
}

// ChartRenderable is written where chart-inspector is asked, and with the flag on the grantor asks, not the
// controller. A matching grant must therefore still leave the condition True on the composition; a grant that
// is not in place must not claim a render. This fails if the wait path never writes the condition.
func TestSettleOnGrant_WritesChartRenderableOnTheGrantedPath(t *testing.T) {
	h := grantHandler(t)
	good := expectedDigest(t, h, grantComposition())
	fresh := leaseObject(grantNow.Add(-5*time.Second), 30)
	for _, tc := range []struct {
		name string
		objs []runtime.Object
		want bool
	}{
		{"granted", []runtime.Object{markerObject(rbacgrant.GrantStateGranted, good, "")}, true},
		{"pending", []runtime.Object{fresh}, false},
		{"refused", []runtime.Object{markerObject(rbacgrant.GrantStateRefused, good, "no")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mg := grantComposition()
			if _, err := h.settleOnGrant(context.Background(), mg, grantPkg(), fakeCluster(tc.objs...), grantRelease); err != nil {
				t.Fatal(err)
			}
			conds, _, _ := unstructured.NestedSlice(mg.Object, "status", "conditions")
			var found map[string]any
			for _, c := range conds {
				if m, ok := c.(map[string]any); ok && m["type"] == ConditionTypeChartRenderable {
					found = m
				}
			}
			if !tc.want {
				// Not granted: ChartRenderable is not claimed True; it reads Unknown/GrantNotSettled.
				if found == nil || found["status"] != string(metav1.ConditionUnknown) || found["reason"] != conditionreason.ReasonGrantNotSettled {
					t.Fatalf("ChartRenderable = %v, want Unknown/%s", found, conditionreason.ReasonGrantNotSettled)
				}
				return
			}
			if found == nil || found["status"] != string(metav1.ConditionTrue) || found["reason"] != conditionreason.ReasonChartRenderable {
				t.Fatalf("ChartRenderable = %v, want True/%s", found, conditionreason.ReasonChartRenderable)
			}
		})
	}
}

// A ChartRenderable=True written earlier (self-grant path, or a previous grant) must not outlive the grant:
// while the grant is pending, refused or the grantor is away nothing re-renders the chart, and a True beside
// GrantRefused is a stale claim. A False is a finding about the chart and stays.
func TestSettleOnGrant_StaleChartRenderableTrueBecomesUnknown(t *testing.T) {
	h := grantHandler(t)
	good := expectedDigest(t, h, grantComposition())
	fresh := leaseObject(grantNow.Add(-5*time.Second), 30)
	stale := leaseObject(grantNow.Add(-5*time.Minute), 30)
	status := func(mg *unstructured.Unstructured) string {
		conds, _, _ := unstructured.NestedSlice(mg.Object, "status", "conditions")
		for _, c := range conds {
			if m, ok := c.(map[string]any); ok && m["type"] == ConditionTypeChartRenderable {
				return m["status"].(string)
			}
		}
		return ""
	}
	cr := func(s metav1.ConditionStatus) metav1.Condition {
		return metav1.Condition{Type: ConditionTypeChartRenderable, Status: s, Reason: conditionreason.ReasonChartRenderable, LastTransitionTime: metav1.NewTime(grantNow)}
	}
	for _, tc := range []struct {
		name string
		objs []runtime.Object
	}{
		{"refused", []runtime.Object{markerObject(rbacgrant.GrantStateRefused, good, "the chart no longer renders")}},
		{"pending", []runtime.Object{fresh}},
		{"grantor away", []runtime.Object{stale}},
	} {
		t.Run(tc.name+" replaces a True", func(t *testing.T) {
			mg := grantComposition(cr(metav1.ConditionTrue))
			if got := status(mg); got != "True" {
				t.Fatalf("setup: ChartRenderable %q", got)
			}
			if _, err := h.settleOnGrant(context.Background(), mg, grantPkg(), fakeCluster(tc.objs...), grantRelease); err != nil {
				t.Fatal(err)
			}
			if got := status(mg); got != "Unknown" {
				t.Fatalf("ChartRenderable %q after a %s grant, want Unknown (GrantNotSettled)", got, tc.name)
			}
		})
		t.Run(tc.name+" keeps a False", func(t *testing.T) {
			mg := grantComposition(cr(metav1.ConditionFalse))
			if _, err := h.settleOnGrant(context.Background(), mg, grantPkg(), fakeCluster(tc.objs...), grantRelease); err != nil {
				t.Fatal(err)
			}
			if got := status(mg); got != "False" {
				t.Fatalf("ChartRenderable %q, want the False kept", got)
			}
		})
	}
}

// The cdc's own child rollup must read a child composition at Ready=Unknown/GrantNotSettled as UNEVALUATED
// (rolls up as healthy), the verdict docs/ready-reasons.md declares for the row: not converging (the default
// arm, which would hold this parent at Creating for as long as the granter is away) and not failed.
func TestKrateoEval_GrantNotSettledChildIsUnevaluated(t *testing.T) {
	child := func(status, reason string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"conditions": []any{
			map[string]any{"type": "Ready", "status": status, "reason": reason},
		}}}}
	}
	if ev := krateoEval(child("Unknown", conditionreason.ReasonGrantNotSettled)); ev.state != childUnevaluated {
		t.Fatalf("Ready=Unknown/GrantNotSettled rolls up as %v, want unevaluated", ev.state)
	}
	// control: the same reason on a False is not this row, and an unmapped Unknown reason is converging.
	if ev := krateoEval(child("Unknown", "SomethingUnmapped")); ev.state != childConverging {
		t.Fatalf("control: an unmapped Unknown rolled up as %v, want converging (the default)", ev.state)
	}
}
