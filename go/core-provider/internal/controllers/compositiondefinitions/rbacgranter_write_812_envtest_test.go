//go:build envtest

// The RBAC granter in WRITE mode (#812 stage 2, PR 3) against a real apiserver and a fake chart-inspector.
//
// What each test proves, and what it does not:
//
//   - WriteCreatesAdoptsClampsAndSkips: the role, binding, owner label and marker of a composition; a cdc-written
//     object adopted by UNION (a rule only the cdc holds survives); a `*` on the rbac group refused unless that
//     exact object is excepted; a remote definition skipped; a Role into a missing namespace gets no marker.
//
//   - RevokesByOwnerLabel: only objects that carry the deleted composition's key AND a platform name go;
//     another owner's key keeps a shared object; nothing is revoked while the composition exists.
//
//   - FailedReadsWriteNothing: a failed LIST or GET is an error, never "zero objects".
//
//   - NoPersistingWriteInOffAndShadow: the same scenario in all three modes, counted on the wire (rec642's rule:
//     persisting writes, dry runs excluded). The write mode is the control that the scenario writes at all.
//
//   - InformerSharing and the two-subject test in deploy: the design's section 10 assumptions 1 and 4.
//
//     Run: KUBEBUILDER_ASSETS=$(setup-envtest use 1.36.0 -p path -i) \
//     go test -tags envtest ./internal/controllers/compositiondefinitions/ -run RBACGranter812Write -v
package compositiondefinitions

import (
	"context"
	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/audit/audittest"
	"github.com/krateo-platformops/core-provider/internal/tools/auditrec"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/core-provider/internal/tools/rbacgrant"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

var verbsGLW = []string{"get", "list", "watch"}

func (h *granterHarness) clusterRole(t *testing.T, name string) (*rbacv1.ClusterRole, bool) {
	t.Helper()
	cr := &rbacv1.ClusterRole{}
	err := h.e.kube.Get(context.Background(), types.NamespacedName{Name: name}, cr)
	if apierrors.IsNotFound(err) {
		return nil, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return cr, true
}

func (h *granterHarness) hasObject(t *testing.T, obj client.Object, key types.NamespacedName) bool {
	t.Helper()
	err := h.e.kube.Get(context.Background(), key, obj)
	if apierrors.IsNotFound(err) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return true
}

func (h *granterHarness) markerState(t *testing.T, name string) string {
	t.Helper()
	cr, ok := h.clusterRole(t, name)
	if !ok {
		return ""
	}
	return cr.Annotations[rbacgrant.AnnotationGrantState]
}

// composition returns the live composition (uid, generation) the granter computes its digest from.
func (h *granterHarness) liveComposition(t *testing.T, name string) *unstructured.Unstructured {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(stzGVK)
	if err := h.e.kube.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, u); err != nil {
		t.Fatal(err)
	}
	return u
}

func ruleSet(rules []rbacv1.PolicyRule) map[string]bool {
	out := map[string]bool{}
	for _, r := range rules {
		out[strings.Join(r.APIGroups, ",")+"/"+strings.Join(r.Resources, ",")+":"+strings.Join(r.Verbs, ",")] = true
	}
	return out
}

func TestRBACGranter812WriteCreatesAdoptsClampsAndSkips(t *testing.T) {
	e := startStzEnv(t)
	ctx := context.Background()
	if err := e.kube.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team"}}); err != nil {
		t.Fatal(err)
	}
	h := startGranter(t, e, rbacgrant.ModeWrite, `["Role/team/`+granterRelease+`excepted-krateo-rbac/`+granterRelease+`excepted"]`)

	star := []rbacgrant.Resource{{Group: rbacgrant.GroupRBAC, Resource: "roles", Namespace: "team", Verbs: []string{"*"}}}
	h.insp.answers = map[string][]rbacgrant.Resource{
		"fresh": {{Group: "", Resource: "nodes", Verbs: verbsGLW}, {Group: "", Resource: "configmaps", Namespace: "team", Verbs: verbsGLW}},
		"adopt": {{Group: "", Resource: "nodes", Verbs: verbsGLW}, {Group: "", Resource: "configmaps", Namespace: "team", Verbs: verbsGLW}},
		// star: the clamp refuses. A non-wildcard rule beside it must not be written either: the grant is whole or refused.
		"star":     append([]rbacgrant.Resource{{Group: "", Resource: "nodes", Verbs: verbsGLW}}, star...),
		"excepted": star,
		"remote":   {{Group: "", Resource: "configmaps", Namespace: "team", Verbs: verbsGLW}},
		"ghost":    {{Group: "", Resource: "configmaps", Namespace: "ghostns", Verbs: verbsGLW}},
	}
	cd := h.definition(t, "local", false)
	h.definition(t, "remote-cd", true)

	// The cdc's objects for "adopt", as it wrote them (plain Update, its own owner key), plus a rule and a
	// subject and a label only the cdc holds. They are created by the test's UNRECORDED client.
	adoptName := granterRelease + "adopt" + rbacgrant.MarkerClusterRoleSuffix
	otherOwner := rbacgrant.OwnerLabelKey("some-other-composition")
	extraRule := rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get"}}
	mustCreate := func(o client.Object) {
		t.Helper()
		if err := e.kube.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	mustCreate(&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: adoptName, Labels: map[string]string{otherOwner: "true", "cdc-only": "label"}},
		Rules: []rbacv1.PolicyRule{extraRule, {APIGroups: []string{""}, Resources: []string{"nodes"}, Verbs: verbsGLW}}})
	oldSub := rbacv1.Subject{Kind: "ServiceAccount", Name: "fireworksapps-v0-9-0", Namespace: stzNS}
	mustCreate(&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: adoptName},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: adoptName},
		Subjects: []rbacv1.Subject{oldSub}})
	mustCreate(&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: adoptName},
		Rules: []rbacv1.PolicyRule{{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"get"}}}})

	for _, n := range []string{"fresh", "adopt", "star", "excepted", "ghost"} {
		h.composition(t, n, "")
	}
	h.composition(t, "remote", "remote-cd")

	name := func(n string) string { return granterRelease + n + rbacgrant.MarkerClusterRoleSuffix }
	t.Cleanup(func() {
		if t.Failed() {
			h.insp.mu.Lock()
			t.Logf("inspector calls: %v", h.insp.calls)
			h.insp.mu.Unlock()
			for _, r := range []string{"granted", "refused", "namespace_pending", "error"} {
				t.Logf("write %-18s = %d", r, counterValue(t, h.rd, MetricRBACGranterWrite, "result", r))
			}
			t.Logf("rbac writes on the wire: %v", h.wire.rbacWrites())
		}
	})
	waitFor(t, "the markers", func() bool {
		return h.markerState(t, name("fresh")) == rbacgrant.GrantStateGranted &&
			h.markerState(t, name("adopt")) == rbacgrant.GrantStateGranted &&
			h.markerState(t, name("excepted")) == rbacgrant.GrantStateGranted &&
			h.markerState(t, name("star")) == rbacgrant.GrantStateRefused &&
			counterValue(t, h.rd, MetricRBACGranterWrite, "result", "namespace_pending") >= 1
	})

	// ---- fresh: everything created, labelled, committed last.
	comp := h.liveComposition(t, "fresh")
	wantDigest := rbacgrant.Digest(rbacgrant.DigestInputs{
		CompositionUID: string(comp.GetUID()), CompositionGeneration: comp.GetGeneration(), ReleaseName: granterRelease + "fresh",
		DefinitionUID: string(cd.UID), DefinitionGeneration: cd.Generation,
		ChartURL: "oci://example/charts/fireworks", ChartVersion: "1.0.0"})
	cr, _ := h.clusterRole(t, name("fresh"))
	if got := cr.Annotations[rbacgrant.AnnotationGrantDigest]; got != wantDigest {
		t.Errorf("marker digest = %q, want %q", got, wantDigest)
	}
	if _, has := cr.Annotations[rbacgrant.AnnotationGrantMessage]; has {
		t.Errorf("a Granted marker carries a message: %v", cr.Annotations)
	}
	if cr.Labels[rbacgrant.OwnerLabelKey(comp.GetUID())] != "true" {
		t.Errorf("ClusterRole is not labelled with the composition's owner key: %v", cr.Labels)
	}
	if !ruleSet(cr.Rules)["/nodes:get,list,watch"] || len(cr.Rules) != 1 {
		t.Errorf("ClusterRole rules = %v", cr.Rules)
	}
	managed := false
	for _, mf := range cr.ManagedFields {
		managed = managed || mf.Manager == rbacgrant.FieldManager
	}
	if !managed {
		t.Errorf("no managedFields entry for the field manager %q: %v", rbacgrant.FieldManager, cr.ManagedFields)
	}
	wantSub := rbacv1.Subject{Kind: "ServiceAccount", Name: "fireworksapps-v1-0-0", Namespace: stzNS}
	crb := &rbacv1.ClusterRoleBinding{}
	if err := e.kube.Get(ctx, types.NamespacedName{Name: name("fresh")}, crb); err != nil {
		t.Fatal(err)
	}
	if len(crb.Subjects) != 1 || crb.Subjects[0] != wantSub || crb.RoleRef.Name != name("fresh") || crb.Labels[rbacgrant.OwnerLabelKey(comp.GetUID())] != "true" {
		t.Errorf("ClusterRoleBinding = subjects %v roleRef %v labels %v, want subject %v", crb.Subjects, crb.RoleRef, crb.Labels, wantSub)
	}
	role, rb := &rbacv1.Role{}, &rbacv1.RoleBinding{}
	if err := e.kube.Get(ctx, types.NamespacedName{Namespace: "team", Name: name("fresh")}, role); err != nil {
		t.Fatal(err)
	}
	if err := e.kube.Get(ctx, types.NamespacedName{Namespace: "team", Name: name("fresh")}, rb); err != nil {
		t.Fatal(err)
	}
	if !ruleSet(role.Rules)["/configmaps:get,list,watch"] || len(rb.Subjects) != 1 || rb.Subjects[0] != wantSub || rb.RoleRef.Kind != "Role" {
		t.Errorf("Role %v / RoleBinding subjects %v roleRef %v", role.Rules, rb.Subjects, rb.RoleRef)
	}
	if role.Labels[rbacgrant.OwnerLabelKey(comp.GetUID())] != "true" || rb.Labels[rbacgrant.OwnerLabelKey(comp.GetUID())] != "true" {
		t.Errorf("Role/RoleBinding lack the owner key: %v %v", role.Labels, rb.Labels)
	}
	// The heartbeat Lease the cdc's wait path reads.
	var lease coordinationv1.Lease
	if err := e.kube.Get(ctx, types.NamespacedName{Namespace: stzNS, Name: rbacgrant.HeartbeatLeaseName}, &lease); err != nil {
		t.Fatalf("write mode did not publish the heartbeat Lease: %v", err)
	}
	if lease.Spec.RenewTime == nil || time.Since(lease.Spec.RenewTime.Time) > time.Minute {
		t.Errorf("the heartbeat is not fresh: %v", lease.Spec.RenewTime)
	}

	// ---- adopt: UNION. Nothing the cdc wrote is gone; what was missing is there; both owners' keys.
	acr, _ := h.clusterRole(t, adoptName)
	rs := ruleSet(acr.Rules)
	if !rs["/secrets:get"] || !rs["/nodes:get,list,watch"] || len(acr.Rules) != 2 {
		t.Errorf("adopted ClusterRole rules = %v: the cdc's extra rule must survive and the equal rule must not be duplicated", acr.Rules)
	}
	acomp := h.liveComposition(t, "adopt")
	if acr.Labels["cdc-only"] != "label" || acr.Labels[otherOwner] != "true" || acr.Labels[rbacgrant.OwnerLabelKey(acomp.GetUID())] != "true" {
		t.Errorf("adopted ClusterRole labels = %v: a label must be added, never removed", acr.Labels)
	}
	acrb := &rbacv1.ClusterRoleBinding{}
	if err := e.kube.Get(ctx, types.NamespacedName{Name: adoptName}, acrb); err != nil {
		t.Fatal(err)
	}
	if len(acrb.Subjects) != 2 || acrb.Subjects[0] != oldSub || acrb.Subjects[1] != wantSub {
		t.Errorf("adopted binding subjects = %v, want the older controller's ServiceAccount kept and the current one added", acrb.Subjects)
	}
	arole := &rbacv1.Role{}
	if err := e.kube.Get(ctx, types.NamespacedName{Namespace: "team", Name: adoptName}, arole); err != nil {
		t.Fatal(err)
	}
	if rs := ruleSet(arole.Rules); !rs["apps/deployments:get"] || !rs["/configmaps:get,list,watch"] {
		t.Errorf("adopted Role rules = %v", arole.Rules)
	}

	// ---- star: refused, and NOTHING of the grant written: an empty ClusterRole that carries the marker.
	scr, _ := h.clusterRole(t, name("star"))
	if len(scr.Rules) != 0 || !strings.Contains(scr.Annotations[rbacgrant.AnnotationGrantMessage], "wildcard") {
		t.Errorf("refused ClusterRole = rules %v annotations %v", scr.Rules, scr.Annotations)
	}
	if h.hasObject(t, &rbacv1.ClusterRoleBinding{}, types.NamespacedName{Name: name("star")}) ||
		h.hasObject(t, &rbacv1.Role{}, types.NamespacedName{Namespace: "team", Name: name("star")}) ||
		h.hasObject(t, &rbacv1.RoleBinding{}, types.NamespacedName{Namespace: "team", Name: name("star")}) {
		t.Error("a refused grant wrote a binding or a Role")
	}
	// ---- excepted: the same wildcard, with the exact object of the exact release on the list, is written.
	erole := &rbacv1.Role{}
	if err := e.kube.Get(ctx, types.NamespacedName{Namespace: "team", Name: name("excepted")}, erole); err != nil {
		t.Fatalf("an excepted wildcard was not written: %v", err)
	}
	if !ruleSet(erole.Rules)["rbac.authorization.k8s.io/roles:*"] {
		t.Errorf("excepted Role rules = %v", erole.Rules)
	}

	// ---- remote: skipped before anything, no chart-inspector call, nothing written.
	if h.insp.callsFor("remote") != 0 {
		t.Errorf("chart-inspector was asked %d times about a remote definition's composition", h.insp.callsFor("remote"))
	}
	if _, ok := h.clusterRole(t, name("remote")); ok {
		t.Error("the granter wrote for a remote definition")
	}

	// ---- ghost: the Role's namespace does not exist, so the grant is not committed: no marker. The cdc
	// creates namespaces; the granter does not.
	gcr, ok := h.clusterRole(t, name("ghost"))
	if !ok {
		t.Fatal("ghost: the ClusterRole should exist (it is written before the namespaced Roles)")
	}
	if st := gcr.Annotations[rbacgrant.AnnotationGrantState]; st != "" {
		t.Errorf("ghost: a marker (%q) was written while a Role could not be created", st)
	}
	if err := e.kube.Get(ctx, types.NamespacedName{Name: "ghostns"}, &corev1.Namespace{}); !apierrors.IsNotFound(err) {
		t.Errorf("the granter created or saw a namespace: %v", err)
	}
	// Once the namespace exists the next pass commits.
	if err := e.kube.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ghostns"}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "ghost committed after its namespace appeared", func() bool { return h.markerState(t, name("ghost")) == rbacgrant.GrantStateGranted })
}

// A composition's delete revokes by owner label, and only that.
func TestRBACGranter812WriteRevokesByOwnerLabel(t *testing.T) {
	e := startStzEnv(t)
	ctx := context.Background()
	if err := e.kube.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team"}}); err != nil {
		t.Fatal(err)
	}
	h := startGranter(t, e, rbacgrant.ModeWrite, "")
	ans := []rbacgrant.Resource{{Group: "", Resource: "nodes", Verbs: verbsGLW}, {Group: "", Resource: "configmaps", Namespace: "team", Verbs: verbsGLW}}
	h.insp.answers = map[string][]rbacgrant.Resource{"a": ans, "b": ans, "c": ans}
	h.definition(t, "local", false)
	for _, n := range []string{"a", "b", "c"} {
		h.composition(t, n, "")
	}
	name := func(n string) string { return granterRelease + n + rbacgrant.MarkerClusterRoleSuffix }
	waitFor(t, "a, b and c granted", func() bool {
		return h.markerState(t, name("a")) == rbacgrant.GrantStateGranted && h.markerState(t, name("b")) == rbacgrant.GrantStateGranted &&
			h.markerState(t, name("c")) == rbacgrant.GrantStateGranted
	})
	a, b := h.liveComposition(t, "a"), h.liveComposition(t, "b")
	keyA, keyB := rbacgrant.OwnerLabelKey(a.GetUID()), rbacgrant.OwnerLabelKey(b.GetUID())

	// A shared object (two owners), a foreign one that carries a's key under a name the platform does not
	// generate, and one with the platform name and no key at all.
	shared, foreign, nokey := granterRelease+"shared"+rbacgrant.MarkerClusterRoleSuffix, "not-ours", granterRelease+"nokey"+rbacgrant.MarkerClusterRoleSuffix
	for _, o := range []*rbacv1.ClusterRole{
		{ObjectMeta: metav1.ObjectMeta{Name: shared, Labels: map[string]string{keyA: "true", keyB: "true"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: foreign, Labels: map[string]string{keyA: "true"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: nokey}},
	} {
		if err := e.kube.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}

	// c is TERMINATING (a finalizer holds it): the object exists, so nothing is revoked.
	cu := h.liveComposition(t, "c")
	cu.SetFinalizers([]string{"test.krateo.io/hold"})
	if err := e.kube.Update(ctx, cu); err != nil {
		t.Fatal(err)
	}
	if err := e.kube.Delete(ctx, cu); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second)
	if _, ok := h.clusterRole(t, name("c")); !ok {
		t.Fatal("the granter revoked a composition that still exists (deletionTimestamp set, finalizer held)")
	}

	// a is gone for real.
	if err := e.kube.Delete(ctx, a); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a's RBAC revoked", func() bool {
		_, ok := h.clusterRole(t, name("a"))
		return !ok
	})
	// The rest of a's objects, and a's key released from the shared object.
	waitFor(t, "the shared object released", func() bool {
		cr, ok := h.clusterRole(t, shared)
		return ok && cr.Labels[keyA] == "" && cr.Labels[keyB] == "true"
	})
	for _, o := range []struct {
		o   client.Object
		key types.NamespacedName
	}{
		{&rbacv1.ClusterRoleBinding{}, types.NamespacedName{Name: name("a")}},
		{&rbacv1.Role{}, types.NamespacedName{Namespace: "team", Name: name("a")}},
		{&rbacv1.RoleBinding{}, types.NamespacedName{Namespace: "team", Name: name("a")}},
	} {
		if h.hasObject(t, o.o, o.key) {
			t.Errorf("%T %v survived the composition's deletion", o.o, o.key)
		}
	}
	// What must NOT have been touched.
	if cr, ok := h.clusterRole(t, foreign); !ok || cr.Labels[keyA] != "true" {
		t.Errorf("an object without a platform name was touched: %v %v", ok, cr)
	}
	if _, ok := h.clusterRole(t, nokey); !ok {
		t.Error("an object carrying no owner key was deleted")
	}
	for _, n := range []string{"b", "c"} {
		if h.markerState(t, name(n)) != rbacgrant.GrantStateGranted {
			t.Errorf("composition %s lost its grant when a was deleted", n)
		}
		if !h.hasObject(t, &rbacv1.RoleBinding{}, types.NamespacedName{Namespace: "team", Name: name(n)}) {
			t.Errorf("composition %s lost its RoleBinding when a was deleted", n)
		}
	}
	if got := counterValue(t, h.rd, MetricRBACGranterRevoke, "result", "skipped_foreign"); got < 1 {
		t.Errorf("skipped_foreign = %d, want the foreign object counted", got)
	}

	// c finishes: its finalizer goes, the object is gone, and now it is revoked.
	cu = h.liveComposition(t, "c")
	cu.SetFinalizers(nil)
	if err := e.kube.Update(ctx, cu); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "c's RBAC revoked once the composition is gone", func() bool {
		_, ok := h.clusterRole(t, name("c"))
		return !ok
	})
	if _, ok := h.clusterRole(t, name("b")); !ok {
		t.Error("b's ClusterRole was revoked")
	}
	h.auditAccountsForEveryWrite(t, a.GetUID())
}

// A failed LIST or GET is an error, never "zero objects": nothing is written, however often it retries.
func TestRBACGranter812WriteFailedReadsWriteNothing(t *testing.T) {
	e := startStzEnv(t)
	h := startGranter(t, e, rbacgrant.ModeWrite, "")
	h.insp.answers = map[string][]rbacgrant.Resource{"x": {{Group: "", Resource: "nodes", Verbs: verbsGLW}}}
	name := granterRelease + "x" + rbacgrant.MarkerClusterRoleSuffix

	isRBACRead := func(r *http.Request, last string) bool {
		return r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/rbac.authorization.k8s.io/") && strings.HasSuffix(r.URL.Path, last)
	}
	phase := func(what string, fail func(r *http.Request) bool) {
		t.Helper()
		h.wire.setFail(fail)
		before := h.insp.callsFor("x")
		waitFor(t, what+": the granter retrying", func() bool { return h.insp.callsFor("x") >= before+3 })
		if w := h.wire.rbacWrites(); len(w) != 0 {
			t.Fatalf("%s: wrote to RBAC objects: %v", what, w)
		}
		if _, ok := h.clusterRole(t, name); ok {
			t.Fatalf("%s: the ClusterRole exists", what)
		}
	}
	h.definition(t, "local", false)
	// Phase 1: the cluster-wide LIST of Roles fails (the ClusterRole read passes), so the live state is unknown.
	h.wire.setFail(func(r *http.Request) bool { return isRBACRead(r, "/roles") })
	h.composition(t, "x", "")
	phase("LIST of roles fails", func(r *http.Request) bool { return isRBACRead(r, "/roles") })
	// Phase 2: the read of the ClusterRole itself fails.
	phase("GET of the ClusterRole fails", func(r *http.Request) bool { return isRBACRead(r, "/clusterroles/"+name) })

	// Control: with the reads restored the same pass writes, so the silence above was the failed reads and
	// not a granter that never got that far.
	h.wire.setFail(nil)
	waitFor(t, "the grant once reads work", func() bool { return h.markerState(t, name) == rbacgrant.GrantStateGranted })
	if len(h.wire.rbacWrites()) == 0 {
		t.Fatal("control: no RBAC write was recorded for a granted composition, so the recorder is not on the path")
	}
}

// off and shadow persist nothing, counted on the wire; write is the control that the scenario writes at all.
func TestRBACGranter812WriteNoPersistingWriteInOffAndShadow(t *testing.T) {
	run := func(t *testing.T, mode rbacgrant.Mode) (all, rbac []string) {
		e := startStzEnv(t)
		if err := e.kube.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team"}}); err != nil {
			t.Fatal(err)
		}
		h := startGranter(t, e, mode, "")
		h.insp.answers = map[string][]rbacgrant.Resource{"m": {{Group: "", Resource: "nodes", Verbs: verbsGLW}, {Group: "", Resource: "configmaps", Namespace: "team", Verbs: verbsGLW}}}
		h.definition(t, "local", false)
		h.composition(t, "m", "")
		switch mode {
		case rbacgrant.ModeWrite:
			waitFor(t, "write", func() bool {
				return h.markerState(t, granterRelease+"m"+rbacgrant.MarkerClusterRoleSuffix) == rbacgrant.GrantStateGranted
			})
		case rbacgrant.ModeShadow:
			waitFor(t, "a shadow pass", func() bool { return h.insp.callsFor("m") >= 1 && h.result(t, granterResultMissing) >= 1 })
			time.Sleep(3 * time.Second) // let a second pass, a resync or a retry, happen if there is one
		default:
			time.Sleep(6 * time.Second)
			if h.insp.total() != 0 {
				t.Fatalf("off asked chart-inspector %d times", h.insp.total())
			}
		}
		return h.wire.snapshot(), h.wire.rbacWrites()
	}
	t.Run("off", func(t *testing.T) {
		if all, _ := run(t, rbacgrant.ModeOff); len(all) != 0 {
			t.Errorf("mode off persisted writes: %v", all)
		}
	})
	t.Run("shadow", func(t *testing.T) {
		if all, _ := run(t, rbacgrant.ModeShadow); len(all) != 0 {
			t.Errorf("mode shadow persisted writes: %v", all)
		}
	})
	t.Run("write is the control", func(t *testing.T) {
		all, rbac := run(t, rbacgrant.ModeWrite)
		if len(rbac) < 4 {
			t.Errorf("control: write mode recorded %d RBAC writes (%v), want the ClusterRole, binding, Role, RoleBinding and the marker", len(rbac), all)
		}
		sawLease := false
		for _, w := range all {
			sawLease = sawLease || strings.Contains(w, "/leases")
		}
		if !sawLease {
			t.Errorf("control: no heartbeat Lease write was recorded: %v", all)
		}
	})
}

// Design section 10, assumption 1: a third source on a PartialObjectMetadata Kind adds no apiserver watch.
// The granter's composition watch and a second metadata source on the same Kind share one informer; the
// control (a source on the typed-as-unstructured object of the same Kind) is a different informer and is
// counted as a second watch, so the count of 1 is not a recorder that sees nothing.
func TestRBACGranter812WriteInformerSharing(t *testing.T) {
	e := startStzEnv(t)
	meta := &metav1.PartialObjectMetadata{}
	meta.SetGroupVersionKind(stzGVK)
	second := func(mgr ctrl.Manager, name string, obj client.Object) {
		t.Helper()
		c, err := controller.NewTyped[reconcile.Request](name, mgr, controller.TypedOptions[reconcile.Request]{
			Reconciler:         reconcile.Func(func(context.Context, reconcile.Request) (reconcile.Result, error) { return reconcile.Result{}, nil }),
			SkipNameValidation: ptr.To(true)})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Watch(source.Kind(mgr.GetCache(), obj, &handler.EnqueueRequestForObject{})); err != nil {
			t.Fatal(err)
		}
	}
	h := startGranterWith(t, e, rbacgrant.ModeShadow, "", func(mgr ctrl.Manager) { second(mgr, "second-metadata-source", meta) })
	h.insp.answers = map[string][]rbacgrant.Resource{"s": {{Group: "", Resource: "nodes", Verbs: verbsGLW}}}
	h.definition(t, "local", false)
	h.composition(t, "s", "")
	waitFor(t, "a shadow pass", func() bool { return h.insp.callsFor("s") >= 1 })
	time.Sleep(3 * time.Second)
	// The wire count is NOT an assertion: an informer that reconnects (under load, one watch ends and is
	// re-established on its own) shows up as one more watch, and in repeated runs the Kind's and the
	// definitions' counts differed by one in either direction with the same code. It is logged. The assertion
	// is the library's own property, which is what the watch count stands for: the informer the manager's
	// cache hands out for a PartialObjectMetadata of the Kind is ONE object, however many sources ask for it,
	// and a full-object informer for the same Kind is another.
	count := func(needle string) (n int) {
		h.wire.mu.Lock()
		defer h.wire.mu.Unlock()
		for _, w := range h.wire.watches {
			if strings.Contains(w, needle) {
				n++
			}
		}
		return n
	}
	t.Logf("watches on the Kind: %d, on the definitions: %d (informational)", count("/fireworksapps?"), count("/compositiondefinitions?"))
	ctx := context.Background()
	metaA, metaB := &metav1.PartialObjectMetadata{}, &metav1.PartialObjectMetadata{}
	metaA.SetGroupVersionKind(stzGVK)
	metaB.SetGroupVersionKind(stzGVK)
	infA, err := h.mgr.GetCache().GetInformer(ctx, metaA)
	if err != nil {
		t.Fatal(err)
	}
	infB, err := h.mgr.GetCache().GetInformer(ctx, metaB)
	if err != nil {
		t.Fatal(err)
	}
	if infA != infB {
		t.Fatal("two PartialObjectMetadata sources of one Kind got two informers: a third source WOULD add a watch")
	}
	fullObj := &unstructured.Unstructured{}
	fullObj.SetGroupVersionKind(stzGVK)
	infFull, err := h.mgr.GetCache().GetInformer(ctx, fullObj)
	if err != nil {
		t.Fatal(err)
	}
	if infFull == infA {
		t.Fatal("control: a full-object informer is the metadata one, so the comparison above proves nothing")
	}
}

// auditAccountsForEveryWrite: every write to a role or a binding that went over the wire is one audit record, or is
// counted as one that gets none; and the grant and the revocation of the composition uid are recorded as its own, with
// the permissions they gave and took.
func (h *granterHarness) auditAccountsForEveryWrite(t *testing.T, uid types.UID) {
	t.Helper()
	var sent, records int
	var excluded int64
	waitFor(t, "every write on the wire accounted for", func() bool {
		sent, records, excluded = len(h.wire.rbacWrites()), 0, 0
		for _, r := range h.records.Records() {
			for _, kv := range audittest.Attributes(r) {
				if string(kv.Key) == "krateo.action" && strings.HasPrefix(kv.Value.AsString(), "rbac.") {
					records++
				}
			}
		}
		for _, reason := range []string{auditrec.ExcludedUnchanged, auditrec.ExcludedMetadataOnly, auditrec.ExcludedConflictRetried, auditrec.ExcludedGone} {
			excluded += counterValue(t, h.rd, auditrec.MetricExcluded, "reason", reason)
		}
		return sent > 0 && sent == records+int(excluded)
	})
	t.Logf("sent %d, recorded %d, counted %d", sent, records, excluded)
	seen := map[string]bool{}
	for _, r := range h.records.Records() {
		at := map[string]string{}
		for _, kv := range audittest.Attributes(r) {
			at[string(kv.Key)] = kv.Value.Emit()
		}
		if at["krateo.audit.cause_ref.uid"] == string(uid) && at["krateo.audit.cause_ref.resource"] == stzGVR.Resource && at["krateo.audit.object_ref.resource"] == "roles" {
			seen[at["krateo.action"]+" +"+at[audit.KeyAccessRulesAdded]+" -"+at[audit.KeyAccessRulesRemoved]] = true
		}
	}
	const all = `["get /configmaps","list /configmaps","watch /configmaps"]`
	for _, want := range []string{"rbac.apply +" + all + " -[]", "rbac.delete +[] -" + all} {
		if !seen[want] {
			t.Errorf("no record %q for the composition; there are %v", want, seen)
		}
	}
}
