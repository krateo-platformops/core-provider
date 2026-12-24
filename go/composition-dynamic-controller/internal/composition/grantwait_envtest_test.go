//go:build envtest

package composition

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/conditionreason"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/rbacgrant"
	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// core-provider#812 stage 2, PR 4: the wait-for-grant path against a real apiserver and real helm storage,
// through the handler's own Create, Observe and Update. The witness that helm was not called is the release
// history, which is empty (or unchanged) while the controller waits.

// grantClock is the gate's clock: real time plus an offset the test advances.
type grantClock struct{ offset atomic.Int64 }

func (c *grantClock) now() time.Time          { return time.Now().Add(time.Duration(c.offset.Load())) }
func (c *grantClock) advance(d time.Duration) { c.offset.Add(int64(d)) }

type grantArm struct {
	*arm636
	clock *grantClock
}

// startGrant is an arm with the wait path ON (flag off: pass wait=false).
func startGrant(t *testing.T, wait bool) *grantArm {
	t.Helper()
	e := start636(t)
	if _, err := e.kube.CoreV1().Namespaces().Create(e.ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: krateoNamespace}}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	g := &grantArm{arm636: e.arm(t, "grant", getter636{ann: map[string]string{}}), clock: &grantClock{}}
	if wait {
		g.wait()
	}
	return g
}

func (g *grantArm) wait() {
	g.h.grant = &grantGate{now: g.clock.now, leaseNamespace: krateoNamespace}
}

// release is the name the composition installs under here: not safe-named, so the CR's own name.
func (g *grantArm) release(u *unstructured.Unstructured) string {
	return compositionMeta.CalculateReleaseName(u, g.h.safeReleaseName)
}

// digest is what the controller computes for the stored composition now.
func (g *grantArm) digest(rel string) string {
	g.t.Helper()
	mg := g.get()
	pkg, err := g.h.packageInfoGetter.Get(mg)
	if err != nil {
		g.t.Fatal(err)
	}
	return rbacgrant.Digest(g.h.grantInputs(mg, pkg, rel))
}

// mark writes the marker core-provider's granter would: on ClusterRole <rel>-krateo-rbac, last.
func (g *grantArm) mark(rel, state, digest, message string) {
	g.t.Helper()
	cr := g.e.kube.RbacV1().ClusterRoles()
	name := rel + rbacgrant.MarkerClusterRoleSuffix
	cur, err := cr.Get(g.e.ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		cur, err = cr.Create(g.e.ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{})
	}
	if err != nil {
		g.t.Fatal(err)
	}
	if cur.Annotations == nil {
		cur.Annotations = map[string]string{}
	}
	cur.Annotations[rbacgrant.AnnotationGrantState] = state
	cur.Annotations[rbacgrant.AnnotationGrantDigest] = digest
	cur.Annotations[rbacgrant.AnnotationGrantMessage] = message
	if _, err := cr.Update(g.e.ctx, cur, metav1.UpdateOptions{}); err != nil {
		g.t.Fatal(err)
	}
}

// heartbeat renews the granter's Lease as of the gate's clock minus age.
func (g *grantArm) heartbeat(age time.Duration, seconds int32) {
	g.t.Helper()
	leases := g.e.kube.CoordinationV1().Leases(krateoNamespace)
	renew := metav1.NewMicroTime(g.clock.now().Add(-age))
	spec := coordinationv1.LeaseSpec{RenewTime: &renew, LeaseDurationSeconds: &seconds}
	cur, err := leases.Get(g.e.ctx, rbacgrant.HeartbeatLeaseName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if _, err := leases.Create(g.e.ctx, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: rbacgrant.HeartbeatLeaseName}, Spec: spec}, metav1.CreateOptions{}); err != nil {
			g.t.Fatal(err)
		}
		return
	}
	if err != nil {
		g.t.Fatal(err)
	}
	cur.Spec = spec
	if _, err := leases.Update(g.e.ctx, cur, metav1.UpdateOptions{}); err != nil {
		g.t.Fatal(err)
	}
}

// selfGranted says whether this controller wrote any RBAC object for rel.
func (g *grantArm) selfGranted(rel string) string {
	g.t.Helper()
	name := rel + rbacgrant.MarkerClusterRoleSuffix
	var found []string
	rb := g.e.kube.RbacV1()
	if _, err := rb.ClusterRoles().Get(g.e.ctx, name, metav1.GetOptions{}); err == nil {
		found = append(found, "ClusterRole")
	}
	if _, err := rb.ClusterRoleBindings().Get(g.e.ctx, name, metav1.GetOptions{}); err == nil {
		found = append(found, "ClusterRoleBinding")
	}
	roles, _ := rb.Roles(metav1.NamespaceAll).List(g.e.ctx, metav1.ListOptions{})
	for _, r := range roles.Items {
		if r.Name == name {
			found = append(found, "Role/"+r.Namespace)
		}
	}
	bindings, _ := rb.RoleBindings(metav1.NamespaceAll).List(g.e.ctx, metav1.ListOptions{})
	for _, r := range bindings.Items {
		if r.Name == name {
			found = append(found, "RoleBinding/"+r.Namespace)
		}
	}
	return strings.Join(found, ",")
}

func (g *grantArm) clusterRole(rel string) *rbacv1.ClusterRole {
	g.t.Helper()
	cr, err := g.e.kube.RbacV1().ClusterRoles().Get(g.e.ctx, rel+rbacgrant.MarkerClusterRoleSuffix, metav1.GetOptions{})
	if err != nil {
		g.t.Fatal(err)
	}
	return cr
}

func (g *grantArm) noRelease() {
	g.t.Helper()
	if h := g.history(); h != "" {
		g.t.Fatalf("a release was stored while waiting: %q", h)
	}
	if g.cm("app") {
		g.t.Fatal("the chart's objects exist while waiting")
	}
}

func condsOf(cs []metav1.Condition, typ string) *metav1.Condition {
	for i := range cs {
		if cs[i].Type == typ {
			return &cs[i]
		}
	}
	return nil
}

func wantCond(t *testing.T, when string, cs []metav1.Condition, typ string, status metav1.ConditionStatus, reason string) *metav1.Condition {
	t.Helper()
	c := condsOf(cs, typ)
	if c == nil || c.Status != status || c.Reason != reason {
		t.Errorf("%s: %s = %+v, want %s/%s", when, typ, c, status, reason)
	}
	return c
}

// FLAG OFF. The controller self-grants exactly as before: the derived ClusterRole and bindings exist after the
// install, carrying no marker, and it reads no heartbeat (there is none in this cluster).
func TestEnvtest_812_FlagOffSelfGrants(t *testing.T) {
	g := startGrant(t, false)
	if g.h.grant != nil {
		t.Fatal("control: the gate is on")
	}
	g.firstInstall(false)
	rel := g.relName()
	if got := g.selfGranted(rel); !strings.Contains(got, "ClusterRole") || !strings.Contains(got, "ClusterRoleBinding") {
		t.Errorf("flag off: the controller wrote %q, want its own ClusterRole, ClusterRoleBinding", got)
	}
	for k := range g.clusterRole(rel).Annotations {
		if strings.HasPrefix(k, "rbac.krateo.io/") {
			t.Errorf("flag off: the controller wrote the marker annotation %s: only core-provider writes it", k)
		}
	}
	if got := g.history(); got != "1:deployed" {
		t.Errorf("history %q", got)
	}
}

// FLAG ON, Create. Marker absent and a live granter: nothing is installed and nothing is granted by this
// controller, the pass says GrantPending/Creating and asks to be looked at again; a stale digest is the same.
func TestEnvtest_812_CreateWaitsWithoutAMarkerAndWithAStaleOne(t *testing.T) {
	g := startGrant(t, true)
	g.heartbeat(time.Second, 30)
	u := g.create646(nil)
	rel := g.release(u)

	res, err := g.h.CreateWithResult(g.e.ctx, u)
	if err != nil {
		t.Fatalf("a waiting create is not a failure: %v", err)
	}
	if res.Requested {
		t.Error("a waiting create reported that it requested a create")
	}
	if res.RecheckAfter != grantPendingRecheck {
		t.Errorf("RecheckAfter %s, want %s", res.RecheckAfter, grantPendingRecheck)
	}
	wantCond(t, "no marker", res.Conditions, ConditionTypeRBACComplete, metav1.ConditionUnknown, conditionreason.ReasonRBACGrantPending)
	wantCond(t, "no marker", res.Conditions, "Ready", metav1.ConditionFalse, conditionreason.Creating.String())
	g.noRelease()
	if got := g.selfGranted(rel); got != "" {
		t.Errorf("the controller wrote RBAC while waiting: %s", got)
	}
	if g.relName() != rel {
		t.Errorf("the release-name label is %s, want %s: the granter could not compute the name", g.relName(), rel)
	}

	// A Granted marker for OTHER inputs is not a grant.
	g.mark(rel, rbacgrant.GrantStateGranted, strings.Repeat("ab", 32), "")
	before := g.clusterRole(rel).ResourceVersion
	res, err = g.h.CreateWithResult(g.e.ctx, g.get())
	if err != nil {
		t.Fatal(err)
	}
	wantCond(t, "stale digest", res.Conditions, ConditionTypeRBACComplete, metav1.ConditionUnknown, conditionreason.ReasonRBACGrantPending)
	g.noRelease()
	if after := g.clusterRole(rel).ResourceVersion; after != before {
		t.Errorf("the controller wrote the marker's ClusterRole (resourceVersion %s -> %s)", before, after)
	}
}

// FLAG ON, Create, refused: Ready=Unavailable with the marker's message, RBACComplete=False/GrantRefused, an
// error (a verdict, not a wait), and no install.
func TestEnvtest_812_CreateRefused(t *testing.T) {
	g := startGrant(t, true)
	g.heartbeat(time.Second, 30)
	u := g.create646(nil)
	rel := g.release(u)
	if _, err := g.h.CreateWithResult(g.e.ctx, u); err != nil { // the pass that stamps the label
		t.Fatal(err)
	}
	const why = "the chart renders * on rbac.authorization.k8s.io: wider than policy"
	g.mark(rel, rbacgrant.GrantStateRefused, g.digest(rel), why)

	res, err := g.h.CreateWithResult(g.e.ctx, g.get())
	if err == nil {
		t.Fatal("a refusal must fail the create")
	}
	if !res.Requested || res.RecheckAfter != 0 {
		t.Errorf("a refused create is not a wait: %+v", res)
	}
	conds := failedCreateConditions(err)
	if c := wantCond(t, "refused", conds, ConditionTypeRBACComplete, metav1.ConditionFalse, conditionreason.ReasonRBACGrantRefused); c != nil && !strings.Contains(c.Message, why) {
		t.Errorf("RBACComplete message %q does not carry the refusal", c.Message)
	}
	if c := wantCond(t, "refused", conds, "Ready", metav1.ConditionFalse, conditionreason.Unavailable.String()); c != nil && !strings.Contains(c.Message, why) {
		t.Errorf("Ready message %q does not carry the refusal", c.Message)
	}
	g.noRelease()
}

// FLAG ON, Create, granted: the install runs, the controller wrote no RBAC object, and the marker's
// ClusterRole is exactly as the granter left it.
func TestEnvtest_812_CreateProceedsOnTheMatchingGrant(t *testing.T) {
	g := startGrant(t, true)
	u := g.create646(nil)
	rel := g.release(u)
	if _, err := g.h.CreateWithResult(g.e.ctx, u); err != nil { // stamps the label; no heartbeat, no marker
		t.Fatal(err)
	}
	g.noRelease()
	g.mark(rel, rbacgrant.GrantStateGranted, g.digest(rel), "")
	before := g.clusterRole(rel)

	res, err := g.h.CreateWithResult(g.e.ctx, g.get())
	if err != nil || !res.Requested {
		t.Fatalf("granted: %+v, %v", res, err)
	}
	if got := g.history(); got != "1:deployed" {
		t.Errorf("history %q, want the install", got)
	}
	// #730: nobody has looked at a child yet, so the message says that and not "up-to-date".
	conds, _, _ := unstructured.NestedSlice(g.get().Object, "status", "conditions")
	said := ""
	for _, c := range conds {
		if m, _ := c.(map[string]any); m["type"] == "Ready" {
			said = fmt.Sprintf("%v/%v: %v", m["status"], m["reason"], m["message"])
		}
	}
	if want := "False/Creating: the release is installed; its children are checked next"; said != want {
		t.Errorf("Ready after the install is %q, want %q", said, want)
	}
	if got := g.selfGranted(rel); got != "ClusterRole" {
		t.Errorf("the controller wrote RBAC objects: %q, want only the granter's ClusterRole", got)
	}
	after := g.clusterRole(rel)
	if after.ResourceVersion != before.ResourceVersion || len(after.Rules) != 0 {
		t.Errorf("the marker's ClusterRole was written by the controller: %s -> %s, rules %v", before.ResourceVersion, after.ResourceVersion, after.Rules)
	}
}

// FLAG ON, Observe of an installed composition whose values changed: while the grant is pending (no marker on
// the self-granted ClusterRole) or stale, no upgrade runs and Update is not asked for; on the matching grant
// the drift is seen and the upgrade runs.
func TestEnvtest_812_ObserveWaitsThenUpgrades(t *testing.T) {
	g := startGrant(t, false)
	g.firstInstall(false) // flag off: self-grant, a ClusterRole with no marker
	rel := g.relName()
	oldDigest := g.digest(rel)
	g.wait()
	g.heartbeat(time.Second, 30)
	g.edit(func(u *unstructured.Unstructured) {
		u.Object["spec"] = map[string]any{"k": "v2", "hookns": g.ns, "both": true}
	})

	for _, tc := range []struct {
		name  string
		setup func()
	}{
		{"an unmarked ClusterRole", func() {}},
		{"a marker for the old values", func() { g.mark(rel, rbacgrant.GrantStateGranted, oldDigest, "") }},
	} {
		tc.setup()
		obs, err := g.h.Observe(g.e.ctx, g.get())
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !obs.ResourceExists || !obs.ResourceUpToDate {
			t.Errorf("%s: %+v: a waiting pass must read as existing and up to date, so the runtime calls no Update", tc.name, obs)
		}
		if obs.RecheckAfter != grantPendingRecheck {
			t.Errorf("%s: RecheckAfter %s", tc.name, obs.RecheckAfter)
		}
		wantCond(t, tc.name, obs.Conditions, ConditionTypeRBACComplete, metav1.ConditionUnknown, conditionreason.ReasonRBACGrantPending)
		if got := g.history(); got != "1:deployed" || g.cm("upgrade-ran") {
			t.Errorf("%s: history %q, upgrade-ran %v: helm ran while waiting", tc.name, got, g.cm("upgrade-ran"))
		}
	}

	g.mark(rel, rbacgrant.GrantStateGranted, g.digest(rel), "")
	if err := g.observe(); err != nil { // sees the drift and runs Update, as the runtime does
		t.Fatal(err)
	}
	if got := g.history(); got != "1:superseded 2:deployed" || !g.cm("upgrade-ran") {
		t.Errorf("after the grant: history %q, upgrade-ran %v, want the upgrade", got, g.cm("upgrade-ran"))
	}
}

// FLAG ON, Observe, timings with the injected clock, from the stored RBACComplete transition: pending for
// 2 minutes with a live granter, then GrantorUnavailable; a Ready composition keeps its Ready for 5 minutes from
// the same start and is told Creating after; nothing is upgraded throughout.
func TestEnvtest_812_ObserveTimings(t *testing.T) {
	g := startGrant(t, false)
	g.firstInstall(false)
	g.wait()
	g.heartbeat(0, 3600) // a long lease: the heartbeat stays fresh as the clock moves
	g.edit(func(u *unstructured.Unstructured) {
		u.Object["spec"] = map[string]any{"k": "v2", "hookns": g.ns, "both": true}
	})
	start := g.clock.now()
	u := g.get()
	if err := unstructuredtools.SetConditions(u,
		metav1.Condition{Type: ConditionTypeRBACComplete, Status: metav1.ConditionUnknown, Reason: conditionreason.ReasonRBACGrantPending, LastTransitionTime: metav1.NewTime(start)},
		metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Available", LastTransitionTime: metav1.NewTime(start.Add(-time.Hour))}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.e.dyn.Resource(gvr636).Namespace(g.ns).UpdateStatus(g.e.ctx, u, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	observe := func(when string) []metav1.Condition {
		t.Helper()
		obs, err := g.h.Observe(g.e.ctx, g.get())
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if got := g.history(); got != "1:deployed" || g.cm("upgrade-ran") {
			t.Fatalf("%s: helm ran while waiting (history %q)", when, got)
		}
		return obs.Conditions
	}

	cs := observe("start")
	wantCond(t, "start", cs, ConditionTypeRBACComplete, metav1.ConditionUnknown, conditionreason.ReasonRBACGrantPending)
	if condsOf(cs, "Ready") != nil {
		t.Error("start: an already-Ready composition was told its Ready changed")
	}
	g.clock.advance(2*time.Minute - 5*time.Second)
	wantCond(t, "1m55s", observe("1m55s"), ConditionTypeRBACComplete, metav1.ConditionUnknown, conditionreason.ReasonRBACGrantPending)
	g.clock.advance(10 * time.Second)
	cs = observe("2m05s")
	wantCond(t, "2m05s", cs, ConditionTypeRBACComplete, metav1.ConditionUnknown, conditionreason.ReasonRBACGrantorUnavailable)
	if condsOf(cs, "Ready") != nil {
		t.Error("2m05s: Ready was reported inside the grace")
	}
	g.clock.advance(inspectorUnreachableGrace - 2*time.Minute - 10*time.Second) // 4m55s from the start
	if condsOf(observe("4m55s"), "Ready") != nil {
		t.Error("4m55s: Ready was reported inside the grace")
	}
	g.clock.advance(10 * time.Second)
	cs = observe("5m05s")
	wantCond(t, "5m05s", cs, ConditionTypeRBACComplete, metav1.ConditionUnknown, conditionreason.ReasonRBACGrantorUnavailable)
	wantCond(t, "5m05s", cs, "Ready", metav1.ConditionUnknown, conditionreason.ReasonGrantNotSettled)

	// A stale heartbeat reads GrantorUnavailable at once, whatever the window.
	g.heartbeat(time.Hour, 30)
	g.clock.advance(-inspectorUnreachableGrace) // back inside both windows
	u = g.get()
	_ = unstructuredtools.SetConditions(u, metav1.Condition{Type: ConditionTypeRBACComplete, Status: metav1.ConditionUnknown, Reason: conditionreason.ReasonRBACGrantPending, LastTransitionTime: metav1.NewTime(g.clock.now())})
	if _, err := g.e.dyn.Resource(gvr636).Namespace(g.ns).UpdateStatus(g.e.ctx, u, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	wantCond(t, "stale heartbeat", observe("stale heartbeat"), ConditionTypeRBACComplete, metav1.ConditionUnknown, conditionreason.ReasonRBACGrantorUnavailable)
}

// FLAG ON, Observe, refused: Ready=False/Unavailable with the marker's message, persisted, RBACComplete
// False/GrantRefused; no upgrade.
func TestEnvtest_812_ObserveRefused(t *testing.T) {
	g := startGrant(t, false)
	g.firstInstall(false)
	rel := g.relName()
	g.wait()
	g.edit(func(u *unstructured.Unstructured) {
		u.Object["spec"] = map[string]any{"k": "v2", "hookns": g.ns, "both": true}
	})
	const why = "rule * on rbac.authorization.k8s.io is wider than policy"
	g.mark(rel, rbacgrant.GrantStateRefused, g.digest(rel), why)

	_, err := g.h.Observe(g.e.ctx, g.get())
	if err == nil {
		t.Fatal("a refusal must fail the observation")
	}
	stored := unstructuredtools.GetConditions(g.get())
	if c := wantCond(t, "refused", stored, ConditionTypeRBACComplete, metav1.ConditionFalse, conditionreason.ReasonRBACGrantRefused); c != nil && !strings.Contains(c.Message, why) {
		t.Errorf("RBACComplete message %q", c.Message)
	}
	if c := wantCond(t, "refused", stored, "Ready", metav1.ConditionFalse, conditionreason.Unavailable.String()); c != nil && !strings.Contains(c.Message, why) {
		t.Errorf("Ready message %q", c.Message)
	}
	if got := g.history(); got != "1:deployed" || g.cm("upgrade-ran") {
		t.Errorf("helm ran on a refused grant: %q", got)
	}
}

// THE ADOPTION PATH (#303). A composition whose release exists but whose CR has no release-name label (a
// recreated CR): with the flag off Observe stays a pure read and writes no label; with it on the label is
// persisted before the controller waits, so the granter can compute the name.
func TestEnvtest_812_AdoptionPathPersistsTheLabelOnlyWhenWaiting(t *testing.T) {
	g := startGrant(t, false)
	g.firstInstall(false)
	rel := g.relName()
	g.edit(func(u *unstructured.Unstructured) {
		l := u.GetLabels()
		delete(l, compositionMeta.ReleaseNameLabel)
		u.SetLabels(l)
	})
	if got := g.get().GetLabels()[compositionMeta.ReleaseNameLabel]; got != "" {
		t.Fatalf("control: the label is still %q", got)
	}

	if _, err := g.h.Observe(g.e.ctx, g.get()); err != nil { // flag off
		t.Fatal(err)
	}
	if got := g.get().GetLabels()[compositionMeta.ReleaseNameLabel]; got != "" {
		t.Errorf("flag off: Observe persisted the label %q: it must stay a pure read", got)
	}

	g.wait()
	g.heartbeat(time.Second, 30)
	obs, err := g.h.Observe(g.e.ctx, g.get())
	if err != nil {
		t.Fatal(err)
	}
	if got := g.get().GetLabels()[compositionMeta.ReleaseNameLabel]; got != rel {
		t.Errorf("flag on: the label is %q, want the adopted release %q", got, rel)
	}
	wantCond(t, "adopted, no marker", obs.Conditions, ConditionTypeRBACComplete, metav1.ConditionUnknown, conditionreason.ReasonRBACGrantPending)
	// And a labelled composition is not written to by Observe.
	rv := g.get().GetResourceVersion()
	if _, err := g.h.Observe(g.e.ctx, g.get()); err != nil {
		t.Fatal(err)
	}
	if got := g.get().GetResourceVersion(); got != rv {
		t.Errorf("a labelled composition's Observe wrote it (%s -> %s)", rv, got)
	}
}

// THROUGH THE REAL RUNTIME: a first create waits (Ready=False/Creating, RBACComplete=Unknown/GrantPending, both
// persisted, nothing installed) with the runtime honouring RecheckAfter on its own, and installs within seconds of
// the grant, with no RBAC written by the controller.
func TestEnvtest_812_RuntimeWaitsAndThenInstalls(t *testing.T) {
	g := startGrant(t, true)
	g.heartbeat(0, 3600)
	u := g.create646(nil)
	rel := g.release(u)
	stop := g.run636()
	defer stop()

	waitUntil(t, "the pending conditions", 60*time.Second, func() bool {
		return g.has646("RBACComplete", "Unknown/"+conditionreason.ReasonRBACGrantPending) && g.has646("Ready", "False/"+conditionreason.Creating.String())
	})
	g.noRelease()
	t.Logf("SAMPLE pending: %s", g.conds646())
	time.Sleep(2 * grantPendingRecheck) // it keeps looking, and keeps not installing
	g.noRelease()
	if got := g.selfGranted(rel); got != "" {
		t.Errorf("the controller wrote RBAC while waiting: %s", got)
	}

	g.mark(rel, rbacgrant.GrantStateGranted, g.digest(rel), "")
	waitUntil(t, "the install after the grant", 120*time.Second, func() bool { return g.history() == "1:deployed" })
	waitUntil(t, "Available", 120*time.Second, func() bool { return g.ready() == "True/Available" })
	t.Logf("SAMPLE granted: %s", g.conds646())
	if !g.has646("RBACComplete", "True/"+conditionreason.ReasonRBACApplied) {
		t.Errorf("RBACComplete after the grant: %s", g.conds646())
	}
	if got := g.selfGranted(rel); got != "ClusterRole" {
		t.Errorf("the controller wrote RBAC objects: %q", got)
	}
}

// A ChartRenderable=True stored by the self-grant path must not survive a refused grant: it must be STORED as
// Unknown/GrantNotSettled by the real reconcile (failObserveWithCondition's status write), not just changed on
// the in-memory object. The control proves the True is stored first.
func TestEnvtest_812_RefusedGrantStoresChartRenderableUnknown(t *testing.T) {
	g := startGrant(t, false)
	g.firstInstall(false) // flag off: the self-grant path stores ChartRenderable=True
	rel := g.relName()
	storedChart := func() *metav1.Condition {
		return condsOf(unstructuredtools.GetConditions(g.get()), ConditionTypeChartRenderable)
	}
	if c := storedChart(); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("control: ChartRenderable stored as %+v, want True", c)
	}
	g.wait()
	g.edit(func(u *unstructured.Unstructured) {
		u.Object["spec"] = map[string]any{"k": "v2", "hookns": g.ns, "both": true}
	})
	const why = "the chart no longer renders"
	g.mark(rel, rbacgrant.GrantStateRefused, g.digest(rel), why)

	if _, err := g.h.Observe(g.e.ctx, g.get()); err == nil {
		t.Fatal("a refusal must fail the observation")
	}
	wantCond(t, "refused", unstructuredtools.GetConditions(g.get()), ConditionTypeRBACComplete, metav1.ConditionFalse, conditionreason.ReasonRBACGrantRefused)
	c := storedChart()
	if c == nil || c.Status != metav1.ConditionUnknown || c.Reason != conditionreason.ReasonGrantNotSettled {
		t.Fatalf("stored ChartRenderable %+v, want Unknown/%s", c, conditionreason.ReasonGrantNotSettled)
	}
	if !strings.Contains(c.Message, why) {
		t.Errorf("ChartRenderable message %q does not carry the grantor's message", c.Message)
	}
}

// THROUGH THE REAL RUNTIME, an already-Ready composition whose grant has been pending past the 5-minute grace:
// the STORED Ready is Unknown/GrantNotSettled (not False/Creating), ChartRenderable is Unknown/GrantNotSettled,
// RBACComplete is GrantorUnavailable, and the release is untouched. The clock is the injected one the grace tests
// use: the pending anchor is seeded ten minutes behind it.
func TestEnvtest_812_AlreadyReadyPastTheGraceStoresReadyUnknown(t *testing.T) {
	g := startGrant(t, false)
	g.firstInstall(false)
	g.wait()
	g.heartbeat(0, 3600)
	start := g.clock.now()
	u := g.get()
	if err := unstructuredtools.SetConditions(u,
		metav1.Condition{Type: ConditionTypeRBACComplete, Status: metav1.ConditionUnknown, Reason: conditionreason.ReasonRBACGrantPending, LastTransitionTime: metav1.NewTime(start.Add(-10 * time.Minute))},
		metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Available", LastTransitionTime: metav1.NewTime(start.Add(-time.Hour))}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.e.dyn.Resource(gvr636).Namespace(g.ns).UpdateStatus(g.e.ctx, u, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	stop := g.run636()
	defer stop()
	waitUntil(t, "Ready=Unknown/GrantNotSettled stored", 90*time.Second, func() bool {
		return g.has646("Ready", "Unknown/"+conditionreason.ReasonGrantNotSettled)
	})
	t.Logf("SAMPLE already-Ready past the grace: %s", g.conds646())
	if !g.has646("ChartRenderable", "Unknown/"+conditionreason.ReasonGrantNotSettled) {
		t.Errorf("ChartRenderable: %s", g.conds646())
	}
	if !g.has646("RBACComplete", "Unknown/"+conditionreason.ReasonRBACGrantorUnavailable) {
		t.Errorf("RBACComplete: %s", g.conds646())
	}
	if got := g.history(); got != "1:deployed" || g.cm("upgrade-ran") {
		t.Errorf("the running release was touched: %q", got)
	}
}
