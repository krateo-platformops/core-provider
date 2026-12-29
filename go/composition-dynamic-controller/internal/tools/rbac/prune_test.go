package rbac

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clienttesting "k8s.io/client-go/testing"
)

var (
	ruleOld  = rbacv1.PolicyRule{APIGroups: []string{"admissionregistration.k8s.io"}, Resources: []string{"validatingadmissionpolicies"}, Verbs: []string{"*"}}
	ruleWeb  = rbacv1.PolicyRule{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, ResourceNames: []string{"web"}, Verbs: []string{"get", "patch"}}
	ruleCM   = rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get", "list", "watch"}}
	ruleSec  = rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{"s"}, Verbs: []string{"get"}}
	ruleJobs = rbacv1.PolicyRule{APIGroups: []string{"batch"}, Resources: []string{"jobs"}, Verbs: []string{"create"}}
	ruleSvc  = rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"services"}, Verbs: []string{"get"}}
)

const (
	refA = "g/widgets/ns/a"
	refB = "g/widgets/ns/b"
)

func mkRole(kind, ns, name string, labels, ann map[string]string, rules ...rbacv1.PolicyRule) *unstructured.Unstructured {
	u := rbacObj(kind, ns, name, labels)
	u.SetUID(types.UID("uid-" + kind + "-" + ns + "-" + name))
	if ann != nil {
		u.SetAnnotations(ann)
	}
	if err := setRules(u, rules); err != nil {
		panic(err)
	}
	return u
}

func provAnn(uid types.UID, ref, settled string, rules ...rbacv1.PolicyRule) map[string]string {
	return map[string]string{ProvenanceKey(string(uid)): Provenance{C: ref, Rules: RuleSet(rules), Settled: settled}.Marshal()}
}

func mergeAnn(ms ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, m := range ms {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

// computedFor is the set chart-inspector's answer becomes: a ClusterRole and a Role in ns, with the same rules.
func computedFor(uid types.UID, ns string, rules ...rbacv1.PolicyRule) *RBAC {
	r := &RBAC{
		ClusterRole:        &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "rel-krateo-rbac"}, Rules: rules},
		ClusterRoleBinding: &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "rel-krateo-rbac"}},
		Namespaced: map[string]Namespaced{ns: {
			Role:        &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "rel-krateo-rbac", Namespace: ns}, Rules: rules},
			RoleBinding: &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "rel-krateo-rbac", Namespace: ns}},
		}},
	}
	r.SetOwner(uid)
	return r
}

type outcomes struct {
	mu  sync.Mutex
	got []string
}

func (o *outcomes) tell(result, reason string, n int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.got = append(o.got, fmt.Sprintf("%s/%s/%d", result, reason, n))
}

func (o *outcomes) has(prefix string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, g := range o.got {
		if strings.HasPrefix(g, prefix) {
			return true
		}
	}
	return false
}

// writes records every create, update, patch and delete of a fake client.
type writes struct {
	mu   sync.Mutex
	list []clienttesting.Action
}

func (w *writes) add(a clienttesting.Action) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.list = append(w.list, a)
}

func (w *writes) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.list)
}

func recordWrites(c interface {
	PrependReactor(verb, resource string, reaction clienttesting.ReactionFunc)
}) *writes {
	w := &writes{}
	for _, v := range []string{"create", "update", "patch", "delete"} {
		c.PrependReactor(v, "*", func(a clienttesting.Action) (bool, runtime.Object, error) {
			w.add(a)
			return false, nil, nil
		})
	}
	return w
}

func getRules(t *testing.T, i *RBACInstaller, gvr schema.GroupVersionResource, ns, name string) ([]rbacv1.PolicyRule, *unstructured.Unstructured) {
	t.Helper()
	u, err := i.client(gvr, ns).Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	r, err := rulesOf(u)
	require.NoError(t, err)
	return r, u
}

func hashes(rs ...rbacv1.PolicyRule) []string { return RuleSet(rs) }

func pcfg(mode PruneMode, uid types.UID, ref string, live Liveness, out *outcomes) *PruneConfig {
	return &PruneConfig{Mode: mode, Owner: uid, Ref: ref, Digest: "digest-1", Liveness: live, Outcome: out.tell}
}

func TestApplyWritesProvenanceOnlyInModeOn(t *testing.T) {
	for mode, wantProv := range map[PruneMode]bool{PruneOff: false, PruneReport: false, PruneOn: true} {
		t.Run(string(mode), func(t *testing.T) {
			dyn := fakeRBACClient()
			i := NewRBACInstaller(dyn)
			i.Prune = pcfg(mode, ownerA, refA, nil, &outcomes{})
			c := computedFor(ownerA, "app-ns", ruleWeb, ruleCM)
			_, err := i.ApplyRBAC(context.Background(), c.DeepCopy()) // created
			require.NoError(t, err)
			_, u := getRules(t, i, gvrRoles, "app-ns", "rel-krateo-rbac")
			_, has := u.GetAnnotations()[ProvenanceKey(string(ownerA))]
			assert.Equal(t, wantProv, has, "create path")

			// an existing object without provenance gets it on the update path (mode on only)
			dyn2 := fakeRBACClient(mkRole("Role", "app-ns", "rel-krateo-rbac", owned(ownerA), nil, ruleOld))
			i2 := NewRBACInstaller(dyn2)
			i2.Prune = pcfg(mode, ownerA, refA, nil, &outcomes{})
			_, err = i2.ApplyRBAC(context.Background(), c.DeepCopy())
			require.NoError(t, err)
			rules, u2 := getRules(t, i2, gvrRoles, "app-ns", "rel-krateo-rbac")
			assert.Equal(t, []rbacv1.PolicyRule{ruleOld, ruleWeb, ruleCM}, rules, "the apply path is union-only in every mode")
			p, perr := ParseProvenance(u2.GetAnnotations()[ProvenanceKey(string(ownerA))])
			require.NoError(t, perr)
			if wantProv {
				require.NotNil(t, p)
				assert.Equal(t, hashes(ruleWeb, ruleCM), p.Rules, "the claim is the computed set, not what the object held")
				assert.Equal(t, refA, p.C)
			} else {
				assert.Nil(t, p)
			}
		})
	}
}

func TestApplyIsMonotoneUntilSettledThenExact(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac-prune")
	dyn := fakeRBACClient()
	i := NewRBACInstaller(dyn)
	i.Prune = pcfg(PruneOn, ownerA, refA, nil, &outcomes{})
	ctx := context.Background()
	_, err := i.ApplyRBAC(context.Background(), computedFor(ownerA, "ns", ruleWeb))
	require.NoError(t, err)
	// the upgrade swaps ruleWeb for ruleCM: the pre-helm apply adds, never removes
	_, err = i.ApplyRBAC(context.Background(), computedFor(ownerA, "ns", ruleCM))
	require.NoError(t, err)
	rules, u := getRules(t, i, gvrRoles, "ns", "rel-krateo-rbac")
	assert.Equal(t, []rbacv1.PolicyRule{ruleWeb, ruleCM}, rules)
	p, _ := ParseProvenance(u.GetAnnotations()[ProvenanceKey(string(ownerA))])
	assert.Equal(t, hashes(ruleWeb, ruleCM), p.Rules, "the claim is previous union new")
	assert.Equal(t, "", p.Settled)

	require.NoError(t, i.Settle(ctx, computedFor(ownerA, "ns", ruleCM)))
	rules, u = getRules(t, i, gvrRoles, "ns", "rel-krateo-rbac")
	assert.Equal(t, []rbacv1.PolicyRule{ruleCM}, rules, "exact after settle")
	p, _ = ParseProvenance(u.GetAnnotations()[ProvenanceKey(string(ownerA))])
	assert.Equal(t, hashes(ruleCM), p.Rules)
	assert.Equal(t, "digest-1", p.Settled)
	crRules, _ := getRules(t, i, pruneGVRClusterRoles, "", "rel-krateo-rbac")
	assert.Equal(t, []rbacv1.PolicyRule{ruleCM}, crRules, "the ClusterRole settles the same way")
}

func TestSettleOnAPreSeededObjectWithoutProvenanceConvergesToTheComputedSet(t *testing.T) {
	dyn := fakeRBACClient(
		mkRole("ClusterRole", "", "rel-krateo-rbac", owned(ownerA), nil, ruleOld, ruleWeb),
		mkRole("Role", "ns", "rel-krateo-rbac", owned(ownerA), nil, ruleOld, ruleWeb),
	)
	i := NewRBACInstaller(dyn)
	i.Prune = pcfg(PruneOn, ownerA, refA, nil, &outcomes{})
	require.NoError(t, i.Settle(context.Background(), computedFor(ownerA, "ns", ruleWeb, ruleJobs)))
	for _, c := range []struct {
		gvr schema.GroupVersionResource
		ns  string
	}{{pruneGVRRoles, "ns"}, {pruneGVRClusterRoles, ""}} {
		rules, _ := getRules(t, i, c.gvr, c.ns, "rel-krateo-rbac")
		assert.Equal(t, []rbacv1.PolicyRule{ruleWeb, ruleJobs}, rules, c.gvr.Resource)
	}
}

func TestSettleSharedObjectKeepsTheOtherOwnersRules(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac-prune")
	ann := mergeAnn(provAnn(ownerA, refA, "", ruleOld, ruleWeb), provAnn(ownerB, refB, "x", ruleSec))
	dyn := fakeRBACClient(
		mkRole("Role", "ns", "rel-krateo-rbac", owned(ownerA, ownerB), ann, ruleOld, ruleWeb, ruleSec),
	)
	i := NewRBACInstaller(dyn)
	live := func(_ context.Context, ref, uid string) (bool, error) { return true, nil }
	i.Prune = pcfg(PruneOn, ownerA, refA, live, &outcomes{})
	c := computedFor(ownerA, "ns", ruleWeb)
	c.ClusterRole = nil // only the Role exists in this fixture
	require.NoError(t, i.Settle(context.Background(), c))
	rules, u := getRules(t, i, pruneGVRRoles, "ns", "rel-krateo-rbac")
	assert.Equal(t, []rbacv1.PolicyRule{ruleWeb, ruleSec}, rules, "ruleOld goes, the other owner's secret rule stays")
	assert.Contains(t, u.GetAnnotations(), ProvenanceKey(string(ownerB)), "the other owner's annotation is kept")
	assert.Contains(t, u.GetLabels(), OwnerLabelKey(ownerB))
}

func TestSettleReapsADeadOwnerAndOnlyThen(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac-prune")
	ann := mergeAnn(provAnn(ownerA, refA, "", ruleWeb), provAnn(ownerB, refB, "", ruleSec))
	seed := func() *RBACInstaller {
		i := NewRBACInstaller(fakeRBACClient(mkRole("Role", "ns", "rel-krateo-rbac", owned(ownerA, ownerB), ann, ruleWeb, ruleSec)))
		return i
	}
	c := computedFor(ownerA, "ns", ruleWeb)
	c.ClusterRole = nil

	i := seed()
	i.Prune = pcfg(PruneOn, ownerA, refA, func(_ context.Context, ref, uid string) (bool, error) {
		require.Equal(t, refB, ref, "the liveness read is of the OTHER owner's recorded composition")
		return false, nil
	}, &outcomes{})
	require.NoError(t, i.Settle(context.Background(), c))
	rules, u := getRules(t, i, pruneGVRRoles, "ns", "rel-krateo-rbac")
	assert.Equal(t, []rbacv1.PolicyRule{ruleWeb}, rules)
	assert.NotContains(t, u.GetLabels(), OwnerLabelKey(ownerB))
	assert.NotContains(t, u.GetAnnotations(), ProvenanceKey(string(ownerB)))

	// a liveness read that FAILS is not a death
	out := &outcomes{}
	i = seed()
	i.Prune = pcfg(PruneOn, ownerA, refA, func(context.Context, string, string) (bool, error) { return false, errors.New("apiserver unreachable") }, out)
	require.NoError(t, i.Settle(context.Background(), c))
	rules, _ = getRules(t, i, pruneGVRRoles, "ns", "rel-krateo-rbac")
	assert.Equal(t, []rbacv1.PolicyRule{ruleWeb, ruleSec}, rules)
	assert.True(t, out.has("held/liveness_error"), "%v", out.got)
}

func TestSettleReportWritesNothingAndSaysWhatItWouldRemove(t *testing.T) {
	dyn := fakeRBACClient(mkRole("Role", "ns", "rel-krateo-rbac", owned(ownerA), nil, ruleOld, ruleWeb))
	w := recordWrites(dyn)
	out := &outcomes{}
	i := NewRBACInstaller(dyn)
	i.Prune = pcfg(PruneReport, ownerA, refA, nil, out)
	c := computedFor(ownerA, "ns", ruleWeb)
	c.ClusterRole = nil
	require.NoError(t, i.Settle(context.Background(), c))
	assert.Zero(t, w.count(), "report mode writes nothing")
	assert.True(t, out.has("would_remove//1"), "%v", out.got)
	assert.False(t, out.has("removed"), "%v", out.got)
	rules, _ := getRules(t, i, pruneGVRRoles, "ns", "rel-krateo-rbac")
	assert.Equal(t, []rbacv1.PolicyRule{ruleOld, ruleWeb}, rules)
}

func TestSettleOffDoesNothingAtAll(t *testing.T) {
	dyn := fakeRBACClient(mkRole("Role", "ns", "rel-krateo-rbac", owned(ownerA), nil, ruleOld))
	w := recordWrites(dyn)
	i := NewRBACInstaller(dyn)
	i.Prune = pcfg(PruneOff, ownerA, refA, nil, &outcomes{})
	require.NoError(t, i.Settle(context.Background(), computedFor(ownerA, "ns", ruleWeb)))
	assert.Zero(t, w.count())
	assert.Empty(t, dyn.Actions(), "off does not even read")
}

func TestSettleErrorPathsHoldAndRemoveNothing(t *testing.T) {
	cases := map[string]struct {
		verb, resource string
		err            error
		reason         string
	}{
		"get":      {"get", "roles", errors.New("boom"), "read_error"},
		"list":     {"list", "roles", errors.New("boom"), "list_error"},
		"conflict": {"update", "roles", apierrors.NewConflict(schema.GroupResource{Resource: "roles"}, "rel-krateo-rbac", errors.New("changed")), "update_conflict"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			dyn := fakeRBACClient(
				mkRole("Role", "ns", "rel-krateo-rbac", owned(ownerA), nil, ruleOld, ruleWeb),
				// an owned object the new set does not mention, for the list path
				mkRole("Role", "gone-ns", "rel-krateo-rbac", owned(ownerA), nil, ruleOld),
			)
			dyn.PrependReactor(c.verb, c.resource, func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, c.err })
			w := recordWrites(dyn)
			out := &outcomes{}
			i := NewRBACInstaller(dyn)
			i.Prune = pcfg(PruneOn, ownerA, refA, nil, out)
			cs := computedFor(ownerA, "ns", ruleWeb)
			cs.ClusterRole = nil
			err := i.Settle(context.Background(), cs)
			require.Error(t, err)
			assert.True(t, out.has("held/"+c.reason), "%v", out.got)
			if c.verb == "get" {
				assert.Zero(t, w.count(), "a failed read writes nothing")
			}
			// whatever failed, the objects hold what they held: nothing was removed on an error
			if c.verb == "get" {
				return // every read of a role fails in this case; the zero writes above is the assertion
			}
			rules, _ := getRules(t, i, pruneGVRRoles, "gone-ns", "rel-krateo-rbac")
			assert.Equal(t, []rbacv1.PolicyRule{ruleOld}, rules, "the unmentioned object is untouched")
			if c.verb != "list" {
				rules, _ = getRules(t, i, pruneGVRRoles, "ns", "rel-krateo-rbac")
				assert.Equal(t, []rbacv1.PolicyRule{ruleOld, ruleWeb}, rules, "nothing was removed on an error")
			}
		})
	}
}

func TestSettleReleasesAnObjectTheNewSetNoLongerMentions(t *testing.T) {
	dyn := fakeRBACClient(
		// owned only by A, not mentioned by the new set: deleted
		mkRole("Role", "old-ns", "rel-krateo-rbac", owned(ownerA), provAnn(ownerA, refA, "", ruleWeb), ruleWeb),
		mkRole("RoleBinding", "old-ns", "rel-krateo-rbac", owned(ownerA), nil),
		// shared with B: A is released and the rules only A claimed go
		mkRole("Role", "shared-ns", "rel-krateo-rbac", owned(ownerA, ownerB), mergeAnn(provAnn(ownerA, refA, "", ruleWeb, ruleCM), provAnn(ownerB, refB, "", ruleCM)), ruleWeb, ruleCM),
		// not a platform name: never touched
		mkRole("Role", "foreign-ns", "somebody-elses-role", owned(ownerA), nil, ruleOld),
	)
	i := NewRBACInstaller(dyn)
	i.Prune = pcfg(PruneOn, ownerA, refA, nil, &outcomes{})
	c := computedFor(ownerA, "ns", ruleJobs)
	require.NoError(t, i.Settle(context.Background(), c))

	_, err := i.client(pruneGVRRoles, "old-ns").Get(context.Background(), "rel-krateo-rbac", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "the last owner's unmentioned Role is deleted")
	_, err = i.client(pruneGVRRoleBindings, "old-ns").Get(context.Background(), "rel-krateo-rbac", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "and its binding")

	rules, u := getRules(t, i, pruneGVRRoles, "shared-ns", "rel-krateo-rbac")
	assert.Equal(t, []rbacv1.PolicyRule{ruleCM}, rules, "B still claims ruleCM; only A claimed ruleWeb")
	assert.NotContains(t, u.GetLabels(), OwnerLabelKey(ownerA))
	assert.NotContains(t, u.GetAnnotations(), ProvenanceKey(string(ownerA)))
	assert.Contains(t, u.GetLabels(), OwnerLabelKey(ownerB))

	_, err = i.client(pruneGVRRoles, "foreign-ns").Get(context.Background(), "somebody-elses-role", metav1.GetOptions{})
	assert.NoError(t, err, "a non-platform name is left alone")
}

func TestSettleDeletesWithUIDAndResourceVersionPreconditions(t *testing.T) {
	dyn := fakeRBACClient(mkRole("Role", "old-ns", "rel-krateo-rbac", owned(ownerA), provAnn(ownerA, refA, "", ruleWeb), ruleWeb))
	var got *metav1.Preconditions
	dyn.PrependReactor("delete", "roles", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if da, ok := a.(clienttesting.DeleteActionImpl); ok {
			got = da.GetDeleteOptions().Preconditions
		}
		return false, nil, nil
	})
	i := NewRBACInstaller(dyn)
	i.Prune = pcfg(PruneOn, ownerA, refA, nil, &outcomes{})
	require.NoError(t, i.Settle(context.Background(), computedFor(ownerA, "ns", ruleJobs)))
	require.NotNil(t, got)
	require.NotNil(t, got.UID)
	assert.Equal(t, types.UID("uid-Role-old-ns-rel-krateo-rbac"), *got.UID)
	assert.NotNil(t, got.ResourceVersion)
}

func TestUninstallOwnedDropsTheAnnotationAndTheExclusiveRules(t *testing.T) {
	seed := func() *RBACInstaller {
		return NewRBACInstaller(fakeRBACClient(
			mkRole("ClusterRole", "", "rel-krateo-rbac", owned(ownerA, ownerB),
				mergeAnn(provAnn(ownerA, refA, "d", ruleWeb, ruleCM), provAnn(ownerB, refB, "d", ruleCM)), ruleWeb, ruleCM),
		))
	}
	i := seed()
	out := &outcomes{}
	i.Prune = pcfg(PruneOn, ownerA, refA, nil, out)
	n, err := i.UninstallOwned(context.Background(), ownerA)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	rules, u := getRules(t, i, pruneGVRClusterRoles, "", "rel-krateo-rbac")
	assert.Equal(t, []rbacv1.PolicyRule{ruleCM}, rules, "the rule only A claimed goes, B's stays")
	assert.NotContains(t, u.GetAnnotations(), ProvenanceKey(string(ownerA)))
	assert.Contains(t, u.GetAnnotations(), ProvenanceKey(string(ownerB)))
	assert.NotContains(t, u.GetLabels(), OwnerLabelKey(ownerA))

	// mode off: the old behaviour, label only, every rule and the annotation stay
	i = seed()
	_, err = i.UninstallOwned(context.Background(), ownerA)
	require.NoError(t, err)
	rules, u = getRules(t, i, pruneGVRClusterRoles, "", "rel-krateo-rbac")
	assert.Equal(t, []rbacv1.PolicyRule{ruleWeb, ruleCM}, rules)
	assert.Contains(t, u.GetAnnotations(), ProvenanceKey(string(ownerA)))
	assert.NotContains(t, u.GetLabels(), OwnerLabelKey(ownerA))

	// mode report: tells, then releases the label as before and removes no rule
	i = seed()
	out = &outcomes{}
	i.Prune = pcfg(PruneReport, ownerA, refA, nil, out)
	_, err = i.UninstallOwned(context.Background(), ownerA)
	require.NoError(t, err)
	rules, _ = getRules(t, i, pruneGVRClusterRoles, "", "rel-krateo-rbac")
	assert.Equal(t, []rbacv1.PolicyRule{ruleWeb, ruleCM}, rules)
	assert.True(t, out.has("would_remove//1"), "%v", out.got)
}

func TestUninstallOwnedKeepsEveryRuleWhenAnotherOwnerHasNoProvenance(t *testing.T) {
	i := NewRBACInstaller(fakeRBACClient(
		mkRole("Role", "ns", "rel-krateo-rbac", owned(ownerA, ownerB), provAnn(ownerA, refA, "d", ruleWeb), ruleWeb, ruleCM),
	))
	i.Prune = pcfg(PruneOn, ownerA, refA, nil, &outcomes{})
	_, err := i.UninstallOwned(context.Background(), ownerA)
	require.NoError(t, err)
	rules, u := getRules(t, i, pruneGVRRoles, "ns", "rel-krateo-rbac")
	assert.Equal(t, []rbacv1.PolicyRule{ruleWeb, ruleCM}, rules, "B's claim is unknown: nothing is removed")
	assert.NotContains(t, u.GetLabels(), OwnerLabelKey(ownerA), "the owner is still released")
}

// ---- the model -------------------------------------------------------------------------------------------

type ruleSet map[string]rbacv1.PolicyRule

func setOf(rs ...rbacv1.PolicyRule) ruleSet {
	s := ruleSet{}
	for _, r := range rs {
		s[RuleHash(r)] = r
	}
	return s
}

func (s ruleSet) list() []rbacv1.PolicyRule {
	keys := make([]string, 0, len(s))
	for k := range s {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]rbacv1.PolicyRule, 0, len(keys))
	for _, k := range keys {
		out = append(out, s[k])
	}
	return out
}

func (s ruleSet) union(o ruleSet) ruleSet {
	out := ruleSet{}
	for k, v := range s {
		out[k] = v
	}
	for k, v := range o {
		out[k] = v
	}
	return out
}

var modelUniverse = []rbacv1.PolicyRule{ruleOld, ruleWeb, ruleCM, ruleSec, ruleJobs, ruleSvc}

func randomSet(r *rand.Rand) ruleSet {
	s := ruleSet{}
	for _, ru := range modelUniverse {
		if r.Intn(2) == 0 {
			s[RuleHash(ru)] = ru
		}
	}
	if len(s) == 0 {
		ru := modelUniverse[r.Intn(len(modelUniverse))]
		s[RuleHash(ru)] = ru
	}
	return s
}

// modelState is what the real world needs of the derived role at any instant: the rules the DEPLOYED
// release needs, the rules an IN-FLIGHT upgrade needs, and another owner's.
type modelState struct {
	deployed ruleSet // release A runs now
	inflight ruleSet // an upgrade (started or failing) needs these; nil: none
	other    ruleSet // owner B's deployed set; nil: B is not on the object
}

func (m modelState) needed() ruleSet {
	n := m.deployed.union(m.inflight)
	if m.other != nil {
		n = n.union(m.other)
	}
	return n
}

// The invariant, checked on EVERY Update the writers make, on the object as it is about to be stored: it
// holds every rule the deployed release needs and every rule an in-flight upgrade needs (and the other
// owner's). A single missing rule at any instant is a window in which the controller loses a permission.
func TestModelNoWriteEverLeavesARoleWithoutARuleItStillNeeds(t *testing.T) {
	removals := 0
	finalExact := 0
	for seed := int64(1); seed <= 250; seed++ {
		r := rand.New(rand.NewSource(seed))
		var m modelState
		m.deployed = randomSet(r)
		ctx := context.Background()

		dyn := fakeRBACClient()
		var violations []string
		var trace []string
		check := func(a clienttesting.Action) (bool, runtime.Object, error) {
			ua, ok := a.(clienttesting.UpdateAction)
			if !ok {
				return false, nil, nil
			}
			obj, ok := ua.GetObject().(*unstructured.Unstructured)
			if !ok || (a.GetResource().Resource != "roles" && a.GetResource().Resource != "clusterroles") {
				return false, nil, nil
			}
			have, err := rulesOf(obj)
			if err != nil {
				return false, nil, err
			}
			held := setOf(have...)
			for h := range m.needed() {
				if _, ok := held[h]; !ok {
					violations = append(violations, fmt.Sprintf("seed %d after %v: %s %s lost a needed rule %s", seed, trace, a.GetResource().Resource, obj.GetName(), CanonicalRuleJSON(m.needed()[h])))
				}
			}
			return false, nil, nil
		}
		dyn.PrependReactor("update", "*", check)

		instA := NewRBACInstaller(dyn)
		instA.Prune = &PruneConfig{Mode: PruneOn, Owner: ownerA, Ref: refA, Digest: "d", Outcome: func(res, _ string, n int) {
			if res == OutcomeRemoved {
				removals += n
			}
		}, Liveness: func(context.Context, string, string) (bool, error) { return true, nil }}
		instB := NewRBACInstaller(dyn)
		instB.Prune = &PruneConfig{Mode: PruneOn, Owner: ownerB, Ref: refB, Digest: "d", Outcome: func(string, string, int) {}}

		apply := func(i *RBACInstaller, uid types.UID, s ruleSet) {
			_, err := i.ApplyRBAC(context.Background(), computedFor(uid, "ns", s.list()...))
			require.NoError(t, err, "seed %d", seed)
		}
		// the first apply: the release is installed under m.deployed
		apply(instA, ownerA, m.deployed)

		for step := 0; step < 14; step++ {
			switch op := r.Intn(8); op {
			case 0: // an upgrade starts: the pre-helm apply carries the new set
				m.inflight = randomSet(r)
				trace = append(trace, "grant")
				apply(instA, ownerA, m.inflight)
			case 1: // the upgrade succeeds
				if m.inflight != nil {
					m.deployed, m.inflight = m.inflight, nil
					trace = append(trace, "upgrade-ok")
				}
			case 2: // the upgrade fails and keeps failing: the desired chart is still the new one
				trace = append(trace, "upgrade-fail")
			case 3: // rolled back, and the spec reverted: the old set is the desired one again
				if m.inflight != nil {
					m.inflight = nil
					trace = append(trace, "rollback")
					apply(instA, ownerA, m.deployed)
				}
			case 4: // another owner joins the shared object with its own set
				if m.other == nil {
					m.other = randomSet(r)
					trace = append(trace, "join")
					apply(instB, ownerB, m.other)
				}
			case 5: // the other owner leaves
				if m.other != nil {
					trace = append(trace, "leave")
					m.other = nil // B no longer needs anything from the moment it leaves
					_, err := instB.UninstallOwned(ctx, ownerB)
					require.NoError(t, err, "seed %d", seed)
				}
			case 6: // a restart: the next pass re-applies what is needed
				trace = append(trace, "restart")
				apply(instA, ownerA, m.deployed.union(m.inflight))
			case 7: // the cdc's settle, behind its gate (nothing in flight, release deployed, revision unmoved)
				if m.inflight == nil {
					trace = append(trace, "settle")
					require.NoError(t, instA.Settle(ctx, computedFor(ownerA, "ns", m.deployed.list()...)), "seed %d", seed)
				}
			}
		}
		require.Empty(t, violations, "seed %d", seed)

		// Not vacuous: finish the work and the role holds exactly what is needed (no other owner), so
		// settle really does prune.
		if m.other != nil {
			_, err := instB.UninstallOwned(ctx, ownerB)
			require.NoError(t, err)
			m.other = nil
		}
		m.deployed, m.inflight = m.deployed.union(m.inflight), nil
		apply(instA, ownerA, m.deployed)
		require.NoError(t, instA.Settle(ctx, computedFor(ownerA, "ns", m.deployed.list()...)))
		have, _ := getRules(t, instA, pruneGVRRoles, "ns", "rel-krateo-rbac")
		assert.Equal(t, hashes(m.deployed.list()...), hashes(have...), "seed %d: after settle the role is exactly the deployed set", seed)
		finalExact++
	}
	assert.Equal(t, 250, finalExact)
	assert.Greater(t, removals, 0, "the model must exercise real removals, or the invariant is checked against nothing")
}
