package compositiondefinitions

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/krateo-platformops/core-provider/internal/tools/rbacgrant"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

// #814 on the granter: provenance written by the apply path, the prune behind the stamp, the departing
// owner. The decisions are rbacgrant.Plan's and are pinned to the cdc's by docs/design/rbac-prune-parity.json
// (rbacgrant.TestPruneMatchesTheParityTable); these tests are the granter's object I/O around them. They
// mirror go/composition-dynamic-controller/internal/tools/rbac/prune_test.go.

var (
	prOld  = rbacv1.PolicyRule{APIGroups: []string{"admissionregistration.k8s.io"}, Resources: []string{"validatingadmissionpolicies"}, Verbs: []string{"*"}}
	prWeb  = rbacv1.PolicyRule{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, ResourceNames: []string{"web"}, Verbs: []string{"get", "patch"}}
	prCM   = rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get", "list", "watch"}}
	prSec  = rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{"s"}, Verbs: []string{"get"}}
	prJobs = rbacv1.PolicyRule{APIGroups: []string{"batch"}, Resources: []string{"jobs"}, Verbs: []string{"create"}}
	prSvc  = rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"services"}, Verbs: []string{"get"}}
)

const (
	prUIDA   types.UID = "aaaaaaaa-0000-0000-0000-000000000001"
	prUIDB   types.UID = "bbbbbbbb-0000-0000-0000-000000000002"
	prRefA             = "g/widgets/ns/a"
	prRefB             = "g/widgets/ns/b"
	prRel              = "rel"
	prDigest           = "0000000000000000000000000000000000000000000000000000000000000001"
)

func prFake(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		rolesGVR: "RoleList", roleBindingsGVR: "RoleBindingList", clusterRolesGVR: "ClusterRoleList", clusterRoleBindingsGVR: "ClusterRoleBindingList",
		{Group: "g", Version: "v1", Resource: "widgets"}: "WidgetList",
	}, objs...)
}

func prObj(kind, ns, name string, uids []types.UID, ann map[string]string, rules ...rbacv1.PolicyRule) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("rbac.authorization.k8s.io/v1")
	u.SetKind(kind)
	u.SetNamespace(ns)
	u.SetName(name)
	u.SetUID(types.UID("uid-" + kind + "-" + ns + "-" + name))
	lb := map[string]string{}
	for _, id := range uids {
		lb[rbacgrant.OwnerLabelKey(id)] = "true"
	}
	u.SetLabels(lb)
	if ann != nil {
		u.SetAnnotations(ann)
	}
	if kind == "Role" || kind == "ClusterRole" {
		if err := setObjectRules(u, rules); err != nil {
			panic(err)
		}
	}
	return u
}

func prProv(uid types.UID, ref, settled string, rules ...rbacv1.PolicyRule) map[string]string {
	return map[string]string{rbacgrant.ProvenanceKey(string(uid)): rbacgrant.Provenance{C: ref, Rules: rbacgrant.RuleSet(rules), Settled: settled}.Marshal()}
}

func prMerge(ms ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, m := range ms {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

type prOutcomes struct {
	mu  sync.Mutex
	got []string
}

func (o *prOutcomes) tell(_ context.Context, result, reason string, n int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.got = append(o.got, fmt.Sprintf("%s/%s/%d", result, reason, n))
}

func (o *prOutcomes) has(prefix string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, g := range o.got {
		if strings.HasPrefix(g, prefix) {
			return true
		}
	}
	return false
}

func prWriter(dyn *dynamicfake.FakeDynamicClient, mode rbacgrant.PruneMode, live rbacgrant.Liveness, out *prOutcomes) *grantWriter {
	return &grantWriter{dyn: dyn, prune: &granterPrune{mode: mode, liveness: live, outcome: out.tell}}
}

type prWrites struct {
	mu sync.Mutex
	n  int
}

func (w *prWrites) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.n
}

func prRecord(c *dynamicfake.FakeDynamicClient) *prWrites {
	w := &prWrites{}
	for _, v := range []string{"create", "update", "patch", "delete"} {
		c.PrependReactor(v, "*", func(clienttesting.Action) (bool, runtime.Object, error) {
			w.mu.Lock()
			w.n++
			w.mu.Unlock()
			return false, nil, nil
		})
	}
	return w
}

func prWant(rules ...rbacv1.PolicyRule) rbacgrant.Grant {
	return rbacgrant.Grant{Cluster: rules, Namespaced: map[string][]rbacv1.PolicyRule{"ns": rules}}
}

func prGet(t *testing.T, w *grantWriter, gvr schema.GroupVersionResource, ns, name string) ([]rbacv1.PolicyRule, *unstructured.Unstructured) {
	t.Helper()
	u, err := w.resource(gvr, ns).Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	r, err := rulesOfObject(u)
	require.NoError(t, err)
	return r, u
}

func prGrant(t *testing.T, w *grantWriter, uid types.UID, ref string, rules ...rbacv1.PolicyRule) {
	t.Helper()
	_, err := w.grant(context.Background(), grantInput{
		release: prRel, uid: uid, want: prWant(rules...), digest: prDigest, ref: ref,
		subject: rbacv1.Subject{Kind: "ServiceAccount", Name: "sa", Namespace: "krateo-system"},
	})
	require.NoError(t, err)
}

func prSettle(w *grantWriter, uid types.UID, ref string, rules ...rbacv1.PolicyRule) error {
	return w.settle(context.Background(), settleInput{release: prRel, own: ownerRef{uid: uid, ref: ref}, want: prWant(rules...), digest: prDigest})
}

func TestGranterWritesProvenanceOnlyInModeOn(t *testing.T) {
	for mode, want := range map[rbacgrant.PruneMode]bool{rbacgrant.PruneOff: false, rbacgrant.PruneReport: false, rbacgrant.PruneOn: true} {
		t.Run(string(mode), func(t *testing.T) {
			// create path
			w := prWriter(prFake(), mode, nil, &prOutcomes{})
			prGrant(t, w, prUIDA, prRefA, prWeb, prCM)
			_, u := prGet(t, w, rolesGVR, "ns", rbacgrant.ObjectName(prRel))
			_, has := u.GetAnnotations()[rbacgrant.ProvenanceKey(string(prUIDA))]
			assert.Equal(t, want, has, "create")
			// update path: an object the cdc wrote first
			name := rbacgrant.ObjectName(prRel)
			w = prWriter(prFake(prObj("Role", "ns", name, []types.UID{prUIDA}, nil, prOld)), mode, nil, &prOutcomes{})
			prGrant(t, w, prUIDA, prRefA, prWeb, prCM)
			rules, u := prGet(t, w, rolesGVR, "ns", name)
			assert.Equal(t, []rbacv1.PolicyRule{prOld, prWeb, prCM}, rules, "union-only in every mode")
			p, err := rbacgrant.ParseProvenance(u.GetAnnotations()[rbacgrant.ProvenanceKey(string(prUIDA))])
			require.NoError(t, err)
			if want {
				require.NotNil(t, p)
				assert.Equal(t, rbacgrant.RuleSet([]rbacv1.PolicyRule{prWeb, prCM}), p.Rules)
				assert.Equal(t, prRefA, p.C)
			} else {
				assert.Nil(t, p)
			}
		})
	}
}

func TestGranterMonotoneUntilSettledThenExact(t *testing.T) {
	w := prWriter(prFake(), rbacgrant.PruneOn, nil, &prOutcomes{})
	prGrant(t, w, prUIDA, prRefA, prWeb)
	prGrant(t, w, prUIDA, prRefA, prCM)
	name := rbacgrant.ObjectName(prRel)
	rules, _ := prGet(t, w, rolesGVR, "ns", name)
	assert.Equal(t, []rbacv1.PolicyRule{prWeb, prCM}, rules)
	require.NoError(t, prSettle(w, prUIDA, prRefA, prCM))
	for _, c := range []struct {
		gvr schema.GroupVersionResource
		ns  string
	}{{rolesGVR, "ns"}, {clusterRolesGVR, ""}} {
		rules, u := prGet(t, w, c.gvr, c.ns, name)
		assert.Equal(t, []rbacv1.PolicyRule{prCM}, rules, c.gvr.Resource)
		p, _ := rbacgrant.ParseProvenance(u.GetAnnotations()[rbacgrant.ProvenanceKey(string(prUIDA))])
		assert.Equal(t, prDigest, p.Settled)
	}
}

func TestGranterSettleSharedKeepsTheOtherOwnersRulesAndReportWritesNothing(t *testing.T) {
	name := rbacgrant.ObjectName(prRel)
	ann := prMerge(prProv(prUIDA, prRefA, "", prOld, prWeb), prProv(prUIDB, prRefB, "", prSec))
	seed := func() *dynamicfake.FakeDynamicClient {
		return prFake(prObj("Role", "ns", name, []types.UID{prUIDA, prUIDB}, ann, prOld, prWeb, prSec))
	}
	alive := func(context.Context, string, string) (bool, error) { return true, nil }

	dyn := seed()
	w := prWriter(dyn, rbacgrant.PruneOn, alive, &prOutcomes{})
	require.NoError(t, w.settleRole(context.Background(), rolesGVR, "ns", name, []rbacv1.PolicyRule{prWeb}, settleInput{own: ownerRef{uid: prUIDA, ref: prRefA}, digest: prDigest}))
	rules, u := prGet(t, w, rolesGVR, "ns", name)
	assert.Equal(t, []rbacv1.PolicyRule{prWeb, prSec}, rules)
	assert.Contains(t, u.GetAnnotations(), rbacgrant.ProvenanceKey(string(prUIDB)))

	dyn = seed()
	writes := prRecord(dyn)
	out := &prOutcomes{}
	w = prWriter(dyn, rbacgrant.PruneReport, alive, out)
	require.NoError(t, w.settleRole(context.Background(), rolesGVR, "ns", name, []rbacv1.PolicyRule{prWeb}, settleInput{own: ownerRef{uid: prUIDA, ref: prRefA}, digest: prDigest}))
	assert.Zero(t, writes.count(), "report writes nothing")
	assert.True(t, out.has("would_remove//1"), "%v", out.got)

	// a liveness error is not a death
	dyn = prFake(prObj("Role", "ns", name, []types.UID{prUIDA, prUIDB}, ann, prOld, prWeb, prSec))
	out = &prOutcomes{}
	w = prWriter(dyn, rbacgrant.PruneOn, func(context.Context, string, string) (bool, error) { return false, errors.New("unreachable") }, out)
	require.NoError(t, w.settleRole(context.Background(), rolesGVR, "ns", name, []rbacv1.PolicyRule{prWeb}, settleInput{own: ownerRef{uid: prUIDA, ref: prRefA}, digest: prDigest}))
	rules, _ = prGet(t, w, rolesGVR, "ns", name)
	assert.Equal(t, []rbacv1.PolicyRule{prOld, prWeb, prSec}, rules)
	assert.True(t, out.has("held/liveness_error"), "%v", out.got)
}

func TestGranterSettleErrorPathsHold(t *testing.T) {
	name := rbacgrant.ObjectName(prRel)
	for label, c := range map[string]struct {
		verb   string
		err    error
		reason string
	}{
		"get":      {"get", errors.New("boom"), "read_error"},
		"list":     {"list", errors.New("boom"), "list_error"},
		"conflict": {"update", apierrors.NewConflict(schema.GroupResource{Resource: "roles"}, name, errors.New("changed")), "update_conflict"},
	} {
		t.Run(label, func(t *testing.T) {
			dyn := prFake(
				prObj("Role", "ns", name, []types.UID{prUIDA}, nil, prOld, prWeb),
				prObj("Role", "gone-ns", name, []types.UID{prUIDA}, nil, prOld),
			)
			dyn.PrependReactor(c.verb, "roles", func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, c.err })
			writes := prRecord(dyn)
			out := &prOutcomes{}
			w := prWriter(dyn, rbacgrant.PruneOn, nil, out)
			want := prWant(prWeb)
			want.Cluster = nil
			err := w.settle(context.Background(), settleInput{release: prRel, own: ownerRef{uid: prUIDA, ref: prRefA}, want: want, digest: prDigest})
			require.Error(t, err)
			assert.True(t, out.has("held/"+c.reason), "%v", out.got)
			if c.verb == "get" {
				assert.Zero(t, writes.count())
				return
			}
			rules, _ := prGet(t, w, rolesGVR, "gone-ns", name)
			assert.Equal(t, []rbacv1.PolicyRule{prOld}, rules, "the unmentioned object is untouched")
			if c.verb == "update" {
				rules, _ = prGet(t, w, rolesGVR, "ns", name)
				assert.Equal(t, []rbacv1.PolicyRule{prOld, prWeb}, rules)
			}
		})
	}
}

func TestGranterPrunesOnlyAgainstTheDeployedStamp(t *testing.T) {
	name := rbacgrant.ObjectName(prRel)
	widgets := schema.GroupVersionResource{Group: "g", Version: "v1", Resource: "widgets"}
	managed := func(resource, namespace, name string) []any {
		return []any{map[string]any{"apiVersion": "v1", "resource": resource, "namespace": namespace, "name": name, "path": "/p"}}
	}
	inputs := func(gen int64) rbacgrant.DigestInputs {
		return rbacgrant.DigestInputs{CompositionUID: string(prUIDA), CompositionGeneration: gen, ReleaseName: prRel, ChartURL: "oci://x/y", ChartVersion: "1.0.0"}
	}
	d1, d2 := rbacgrant.Digest(inputs(1)), rbacgrant.Digest(inputs(2))
	widgetGen := func(gen int64, uid types.UID, status map[string]any) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "g/v1", "kind": "Widget",
			"metadata": map[string]any{"name": "a", "namespace": "ns"}}}
		u.SetUID(uid)
		u.SetGeneration(gen)
		if status != nil {
			u.Object["status"] = status
		}
		return u
	}
	widget := func(uid types.UID, status map[string]any) *unstructured.Unstructured {
		return widgetGen(1, uid, status)
	}
	in := settleInput{release: prRel, own: ownerRef{uid: prUIDA, ref: prRefA}, want: prWant(prWeb), digest: d1, inputs: inputs(1)}
	comp := &metav1.PartialObjectMetadata{}
	comp.SetNamespace("ns")
	comp.SetName("a")
	comp.SetUID(prUIDA)

	cases := map[string]struct {
		objs       []runtime.Object
		failGet    bool
		wantReason string
		wantPruned bool
	}{
		"stamp equals the marker digest": {objs: []runtime.Object{widget(prUIDA, map[string]any{"rbacDeployedDigest": d1})}, wantPruned: true},
		// deleting that object takes a rule the grant (prWeb) does not have
		"the release holds an object the grant cannot delete": {objs: []runtime.Object{widget(prUIDA, map[string]any{"rbacDeployedDigest": d1, "managed": managed("secrets", "ns", "s")})}, wantReason: "release_holds_object"},
		"stamp missing":                  {objs: []runtime.Object{widget(prUIDA, map[string]any{})}, wantReason: "stamp_missing"},
		"stamp is another digest":        {objs: []runtime.Object{widget(prUIDA, map[string]any{"rbacDeployedDigest": strings.Repeat("a", 64)})}, wantReason: "stamp_mismatch"},
		"the composition is not found":   {wantReason: "stamp_unreadable"},
		"the composition read fails":     {failGet: true, wantReason: "stamp_unreadable"},
		"another object under that name": {objs: []runtime.Object{widget("someone-else", map[string]any{"rbacDeployedDigest": d1})}, wantReason: "stamp_other_object"},
		"no status at all":               {objs: []runtime.Object{widget(prUIDA, nil)}, wantReason: "stamp_missing"},
		// the race: the user bumped the composition to generation 2 after this grant (digest d1) was computed; the
		// cdc may already have unioned generation 2's rules while the stamp still names generation 1.
		"stamp N, the live composition is at N+1": {objs: []runtime.Object{widgetGen(2, prUIDA, map[string]any{"rbacDeployedDigest": d1})}, wantReason: "live_digest_moved"},
		"stamp N+1, the grant was computed for N": {objs: []runtime.Object{widgetGen(2, prUIDA, map[string]any{"rbacDeployedDigest": d2})}, wantReason: "stamp_mismatch"},
	}
	for label, c := range cases {
		t.Run(label, func(t *testing.T) {
			objs := append([]runtime.Object{prObj("Role", "ns", name, []types.UID{prUIDA}, nil, prOld, prWeb)}, c.objs...)
			dyn := prFake(objs...)
			if c.failGet {
				dyn.PrependReactor("get", "widgets", func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("boom") })
			}
			out := &prOutcomes{}
			w := prWriter(dyn, rbacgrant.PruneOn, nil, out)
			r := &rbacGranterReconciler{dyn: dyn}
			r.pruneAfterGrant(context.Background(), logging.NewNopLogger(), w, widgets, comp, in)
			rules, _ := prGet(t, w, rolesGVR, "ns", name)
			if c.wantPruned {
				assert.Equal(t, []rbacv1.PolicyRule{prWeb}, rules)
				return
			}
			assert.Equal(t, []rbacv1.PolicyRule{prOld, prWeb}, rules, "no stamp, no prune")
			assert.True(t, out.has("held/"+c.wantReason), "%v", out.got)
		})
	}
}

func TestDeletesManaged(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac-prune")
	want := rbacgrant.Compute([]rbacgrant.Resource{
		{Resource: "secrets", Namespace: "ns", Name: "written", Verbs: []string{"*"}},
		{Resource: "secrets", Namespace: "ns", Name: "read", Verbs: []string{"get", "list", "watch"}},
		{Resource: "namespaces", Name: "n", Verbs: []string{"*"}},
		{Group: "g", Resource: "legacy", Namespace: "ns", Name: "l"},
	})
	obj := func(apiVersion, resource, namespace, name string) any {
		return map[string]any{"apiVersion": apiVersion, "resource": resource, "namespace": namespace, "name": name}
	}
	for name, c := range map[string]struct {
		status map[string]any
		want   bool
	}{
		"no status":                          {nil, true},
		"nothing managed":                    {map[string]any{"managed": []any{}}, true},
		"a written name":                     {map[string]any{"managed": []any{obj("v1", "secrets", "ns", "written")}}, true},
		"a cluster-scoped written name":      {map[string]any{"managed": []any{obj("v1", "namespaces", "", "n")}}, true},
		"under an unscoped wildcard":         {map[string]any{"managed": []any{obj("g/v1", "legacy", "ns", "any")}}, true},
		"a name that is only read":           {map[string]any{"managed": []any{obj("v1", "secrets", "ns", "written"), obj("v1", "secrets", "ns", "read")}}, false},
		"a name the grant does not mention":  {map[string]any{"managed": []any{obj("v1", "secrets", "ns", "gone")}}, false},
		"the same name in another namespace": {map[string]any{"managed": []any{obj("v1", "secrets", "ns2", "written")}}, false},
		"the same resource in another group": {map[string]any{"managed": []any{obj("g/v1", "secrets", "ns", "written")}}, false},
		"an entry that is not an object":     {map[string]any{"managed": []any{"x"}}, false},
		"managed is not a list":              {map[string]any{"managed": "x"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			u := &unstructured.Unstructured{Object: map[string]any{}}
			if c.status != nil {
				u.Object["status"] = c.status
			}
			assert.Equal(t, c.want, deletesManaged(want, u))
		})
	}
}

func TestGranterRevokeDropsTheAnnotationAndTheExclusiveRules(t *testing.T) {
	name := rbacgrant.ObjectName(prRel)
	seed := func() *dynamicfake.FakeDynamicClient {
		return prFake(prObj("ClusterRole", "", name, []types.UID{prUIDA, prUIDB},
			prMerge(prProv(prUIDA, prRefA, "d", prWeb, prCM), prProv(prUIDB, prRefB, "d", prCM)), prWeb, prCM))
	}
	w := prWriter(seed(), rbacgrant.PruneOn, nil, &prOutcomes{})
	res, err := w.revoke(context.Background(), prUIDA)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Released)
	rules, u := prGet(t, w, clusterRolesGVR, "", name)
	assert.Equal(t, []rbacv1.PolicyRule{prCM}, rules)
	assert.NotContains(t, u.GetAnnotations(), rbacgrant.ProvenanceKey(string(prUIDA)))
	assert.Contains(t, u.GetAnnotations(), rbacgrant.ProvenanceKey(string(prUIDB)))
	assert.NotContains(t, u.GetLabels(), rbacgrant.OwnerLabelKey(prUIDA))

	// off: the old behaviour (label only)
	w = prWriter(seed(), rbacgrant.PruneOff, nil, &prOutcomes{})
	_, err = w.revoke(context.Background(), prUIDA)
	require.NoError(t, err)
	rules, u = prGet(t, w, clusterRolesGVR, "", name)
	assert.Equal(t, []rbacv1.PolicyRule{prWeb, prCM}, rules)
	assert.Contains(t, u.GetAnnotations(), rbacgrant.ProvenanceKey(string(prUIDA)))

	// report: tells, releases the label, removes no rule
	out := &prOutcomes{}
	w = prWriter(seed(), rbacgrant.PruneReport, nil, out)
	_, err = w.revoke(context.Background(), prUIDA)
	require.NoError(t, err)
	rules, _ = prGet(t, w, clusterRolesGVR, "", name)
	assert.Equal(t, []rbacv1.PolicyRule{prWeb, prCM}, rules)
	assert.True(t, out.has("would_remove//1"), "%v", out.got)
}

func TestGranterSettleReleasesWhatTheGrantNoLongerMentions(t *testing.T) {
	name := rbacgrant.ObjectName(prRel)
	dyn := prFake(
		prObj("Role", "old-ns", name, []types.UID{prUIDA}, prProv(prUIDA, prRefA, "", prWeb), prWeb),
		prObj("RoleBinding", "old-ns", name, []types.UID{prUIDA}, nil),
		prObj("Role", "foreign-ns", "somebody-elses-role", []types.UID{prUIDA}, nil, prOld),
	)
	var pre *metav1.Preconditions
	dyn.PrependReactor("delete", "roles", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if da, ok := a.(clienttesting.DeleteActionImpl); ok {
			pre = da.GetDeleteOptions().Preconditions
		}
		return false, nil, nil
	})
	w := prWriter(dyn, rbacgrant.PruneOn, nil, &prOutcomes{})
	require.NoError(t, prSettle(w, prUIDA, prRefA, prJobs))
	_, err := w.resource(rolesGVR, "old-ns").Get(context.Background(), name, metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
	_, err = w.resource(roleBindingsGVR, "old-ns").Get(context.Background(), name, metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
	_, err = w.resource(rolesGVR, "foreign-ns").Get(context.Background(), "somebody-elses-role", metav1.GetOptions{})
	assert.NoError(t, err, "not a platform name")
	require.NotNil(t, pre)
	require.NotNil(t, pre.UID)
	assert.NotNil(t, pre.ResourceVersion)
}

// ---- the model (the cdc's, over the granter's writer) ---------------------------------------------------------

type prSet map[string]rbacv1.PolicyRule

func prSetOf(rs ...rbacv1.PolicyRule) prSet {
	s := prSet{}
	for _, r := range rs {
		s[rbacgrant.RuleHash(r)] = r
	}
	return s
}

func (s prSet) list() []rbacv1.PolicyRule {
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

func (s prSet) union(o prSet) prSet {
	out := prSet{}
	for k, v := range s {
		out[k] = v
	}
	for k, v := range o {
		out[k] = v
	}
	return out
}

var prUniverse = []rbacv1.PolicyRule{prOld, prWeb, prCM, prSec, prJobs, prSvc}

func prRandomSet(r *rand.Rand) prSet {
	s := prSet{}
	for _, ru := range prUniverse {
		if r.Intn(2) == 0 {
			s[rbacgrant.RuleHash(ru)] = ru
		}
	}
	if len(s) == 0 {
		ru := prUniverse[r.Intn(len(prUniverse))]
		s[rbacgrant.RuleHash(ru)] = ru
	}
	return s
}

// After EVERY Update the granter makes, the role holds every rule the deployed release needs, every rule an
// in-flight upgrade needs and the other owner's.
func TestGranterModelNoWriteEverLeavesARoleWithoutARuleItStillNeeds(t *testing.T) {
	removals := 0
	name := rbacgrant.ObjectName(prRel)
	for seed := int64(1); seed <= 150; seed++ {
		r := rand.New(rand.NewSource(seed))
		deployed, inflight, other := prRandomSet(r), prSet(nil), prSet(nil)
		needed := func() prSet {
			n := deployed.union(inflight)
			if other != nil {
				n = n.union(other)
			}
			return n
		}
		dyn := prFake()
		var violations []string
		var trace []string
		dyn.PrependReactor("update", "*", func(a clienttesting.Action) (bool, runtime.Object, error) {
			ua, ok := a.(clienttesting.UpdateAction)
			if !ok || (a.GetResource().Resource != "roles" && a.GetResource().Resource != "clusterroles") {
				return false, nil, nil
			}
			obj := ua.GetObject().(*unstructured.Unstructured)
			have, err := rulesOfObject(obj)
			if err != nil {
				return false, nil, err
			}
			held := prSetOf(have...)
			for h, ru := range needed() {
				if _, ok := held[h]; !ok {
					violations = append(violations, fmt.Sprintf("seed %d after %v: %s lost %s", seed, trace, a.GetResource().Resource, rbacgrant.CanonicalRuleJSON(ru)))
				}
			}
			return false, nil, nil
		})
		wA := &grantWriter{dyn: dyn, prune: &granterPrune{mode: rbacgrant.PruneOn,
			liveness: func(context.Context, string, string) (bool, error) { return true, nil },
			outcome: func(_ context.Context, res, _ string, n int) {
				if res == pruneRemoved {
					removals += n
				}
			}}}
		wB := &grantWriter{dyn: dyn, prune: &granterPrune{mode: rbacgrant.PruneOn}}

		prGrant(t, wA, prUIDA, prRefA, deployed.list()...)
		for step := 0; step < 14; step++ {
			switch r.Intn(8) {
			case 0:
				inflight = prRandomSet(r)
				trace = append(trace, "grant")
				prGrant(t, wA, prUIDA, prRefA, inflight.list()...)
			case 1:
				if inflight != nil {
					deployed, inflight = inflight, nil
					trace = append(trace, "upgrade-ok")
				}
			case 2:
				trace = append(trace, "upgrade-fail")
			case 3:
				if inflight != nil {
					inflight = nil
					trace = append(trace, "rollback")
					prGrant(t, wA, prUIDA, prRefA, deployed.list()...)
				}
			case 4:
				if other == nil {
					other = prRandomSet(r)
					trace = append(trace, "join")
					prGrant(t, wB, prUIDB, prRefB, other.list()...)
				}
			case 5:
				if other != nil {
					trace = append(trace, "leave")
					other = nil
					_, err := wB.revoke(context.Background(), prUIDB)
					require.NoError(t, err, "seed %d", seed)
				}
			case 6:
				trace = append(trace, "restart")
				prGrant(t, wA, prUIDA, prRefA, deployed.union(inflight).list()...)
			case 7:
				if inflight == nil {
					trace = append(trace, "settle")
					require.NoError(t, prSettle(wA, prUIDA, prRefA, deployed.list()...), "seed %d", seed)
				}
			}
		}
		require.Empty(t, violations, "seed %d", seed)

		if other != nil {
			_, err := wB.revoke(context.Background(), prUIDB)
			require.NoError(t, err)
			other = nil
		}
		deployed, inflight = deployed.union(inflight), nil
		prGrant(t, wA, prUIDA, prRefA, deployed.list()...)
		require.NoError(t, prSettle(wA, prUIDA, prRefA, deployed.list()...))
		have, _ := prGet(t, wA, rolesGVR, "ns", name)
		assert.Equal(t, rbacgrant.RuleSet(deployed.list()), rbacgrant.RuleSet(have), "seed %d: exact after settle", seed)
	}
	assert.Greater(t, removals, 0, "the model must exercise real removals")
}
