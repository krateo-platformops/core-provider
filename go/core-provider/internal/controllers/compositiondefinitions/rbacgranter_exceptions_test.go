package compositiondefinitions

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/core-provider/internal/tools/rbacgrant"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

// #942, the exception grant's objects: <release>-krateo-rbac-exceptions, written only by the granter,
// exactly, with no provenance. These tests run on a fake dynamic client; the real apiserver is
// rbacgranter_942_envtest_test.go and rbacgranter_942_flow_envtest_test.go.

var excSubject = rbacv1.Subject{Kind: "ServiceAccount", Name: "sa", Namespace: "krateo-system"}

func excRule(resource string, verb string, names ...string) rbacv1.PolicyRule {
	return rbacv1.PolicyRule{APIGroups: []string{rbacgrant.GroupRBAC}, Resources: []string{resource}, ResourceNames: names, Verbs: []string{verb}}
}

func excList(t *testing.T, raw string) rbacgrant.Exceptions {
	t.Helper()
	ex, err := rbacgrant.ParseExceptions(raw)
	require.NoError(t, err)
	return ex
}

// excGrant is one granter pass: the derived grant (base) and the exception grant, both written by w.
func excGrant(t *testing.T, w *grantWriter, uid types.UID, base, exc rbacgrant.Grant, subject rbacv1.Subject) int {
	t.Helper()
	n, err := w.grant(context.Background(), grantInput{release: prRel, uid: uid, want: base, exceptions: exc, subject: subject, digest: prDigest, ref: "g/widgets/ns/x"})
	require.NoError(t, err)
	return n
}

// holds reports whether a rule held through any binding of subject names `verb` on resource/name.
func holds(t *testing.T, dyn *dynamicfake.FakeDynamicClient, subject rbacv1.Subject, resource, verb, name string) bool {
	t.Helper()
	ctx := context.Background()
	has := func(rules []rbacv1.PolicyRule) bool {
		for _, r := range rules {
			if len(r.Resources) == 1 && r.Resources[0] == resource && len(r.Verbs) == 1 && r.Verbs[0] == verb {
				for _, n := range r.ResourceNames {
					if n == name {
						return true
					}
				}
			}
		}
		return false
	}
	rulesOf := func(kind, ns, name string) []rbacv1.PolicyRule {
		gvr := rolesGVR
		if kind == "ClusterRole" {
			gvr, ns = clusterRolesGVR, ""
		}
		var cli = dyn.Resource(gvr).Namespace(ns)
		u, err := cli.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil
		}
		r, _ := rulesOfObject(u)
		return r
	}
	for _, b := range []struct {
		gvr schema.GroupVersionResource
		ns  string
	}{{clusterRoleBindingsGVR, ""}, {roleBindingsGVR, metav1.NamespaceAll}} {
		list, err := dyn.Resource(b.gvr).Namespace(b.ns).List(ctx, metav1.ListOptions{})
		require.NoError(t, err)
		for _, u := range list.Items {
			subs, _, _ := unstructured.NestedSlice(u.Object, "subjects")
			bound := false
			for _, s := range subs {
				m := s.(map[string]any)
				bound = bound || (m["name"] == subject.Name && m["namespace"] == subject.Namespace)
			}
			ref, _, _ := unstructured.NestedMap(u.Object, "roleRef")
			if bound && has(rulesOf(ref["kind"].(string), u.GetNamespace(), ref["name"].(string))) {
				return true
			}
		}
	}
	return false
}

func existsObj(dyn *dynamicfake.FakeDynamicClient, gvr schema.GroupVersionResource, ns, name string) bool {
	_, err := dyn.Resource(gvr).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{})
	return err == nil
}

// THE FLAP (#942 review). A granter write in write mode with prune on, then the cdc's settle decision with
// the cdc's computed set (no escalate) on the shared <release>-krateo-rbac objects: the controller's identity
// must STILL hold escalate on the excepted roles, and the next granter pass must have nothing to rewrite.
// On the first version of #943 the escalate rule sat on the shared object, the settle removed it and the next
// grant added it back, every pass.
func TestExceptionGrantSurvivesTheCDCSettle(t *testing.T) {
	dyn := prFake()
	w := prWriter(dyn, rbacgrant.PruneOn, nil, &prOutcomes{})
	base := prWant(prCM)
	exc := excList(t, `["ClusterRole//xcr/rel","Role/ns/xrole/rel",`+bindList+`]`).Grant(prRel, bindRes)

	excGrant(t, w, prUIDA, base, exc, excSubject)
	assert.True(t, holds(t, dyn, excSubject, "clusterroles", "escalate", "xcr"))
	assert.True(t, holds(t, dyn, excSubject, "roles", "escalate", "xrole"))
	assertBindsHeld(t, dyn, excSubject)

	// the cdc settles the shared objects with its own set: the derived rules, no escalate
	require.NoError(t, prSettle(w, prUIDA, prRefA, prCM))
	assert.True(t, holds(t, dyn, excSubject, "clusterroles", "escalate", "xcr"), "the cdc's settle removed the escalate grant")
	assert.True(t, holds(t, dyn, excSubject, "roles", "escalate", "xrole"), "the cdc's settle removed the escalate grant")
	assertBindsHeld(t, dyn, excSubject) // the same for the bind rules (#942, bindings)

	// and the granter's next pass has nothing to rewrite in the exception objects, and re-adds nothing to the
	// shared ones: no flap. (The shared objects' "settled" annotation does move between a grant and a settle,
	// by design; their RULES must not.)
	rulesBefore, _ := prGet(t, w, clusterRolesGVR, "", rbacgrant.ObjectName(prRel))
	var excWrites []string
	dyn.PrependReactor("*", "*", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if c, ok := a.(clienttesting.CreateAction); ok {
			if u, ok := c.GetObject().(*unstructured.Unstructured); ok && rbacgrant.OwnedExceptionsName(u.GetName()) {
				excWrites = append(excWrites, a.GetVerb()+" "+u.GetName())
			}
		}
		if c, ok := a.(clienttesting.UpdateAction); ok {
			if u, ok := c.GetObject().(*unstructured.Unstructured); ok && rbacgrant.OwnedExceptionsName(u.GetName()) {
				excWrites = append(excWrites, a.GetVerb()+" "+u.GetName())
			}
		}
		return false, nil, nil
	})
	excGrant(t, w, prUIDA, base, exc, excSubject)
	require.NoError(t, prSettle(w, prUIDA, prRefA, prCM))
	assert.Empty(t, excWrites, "a pass after the settle rewrote the exception objects: the two writers still disagree")
	rulesAfter, _ := prGet(t, w, clusterRolesGVR, "", rbacgrant.ObjectName(prRel))
	assert.Equal(t, rulesBefore, rulesAfter, "the shared ClusterRole's rules moved between passes")
	assert.True(t, holds(t, dyn, excSubject, "clusterroles", "escalate", "xcr"))
	assertBindsHeld(t, dyn, excSubject)
}

// The shared objects carry only the derived grant; the exception objects carry exactly the exception grant,
// no provenance and only the exception owner key. #814's prune and the shared revoke never see them.
func TestExceptionObjectsAreExactSeparateAndProvenanceFree(t *testing.T) {
	dyn := prFake()
	w := prWriter(dyn, rbacgrant.PruneOn, nil, &prOutcomes{})
	base := prWant(prCM)
	exc := excList(t, `["ClusterRole//cr1/rel","Role/ns/r1/rel","Role/ns2/r2/rel"]`).Grant(prRel, nil)
	excGrant(t, w, prUIDA, base, exc, excSubject)

	en := rbacgrant.ExceptionsObjectName(prRel)
	require.Equal(t, "rel-krateo-rbac-exceptions", en)
	cr, crU := prGet(t, w, clusterRolesGVR, "", en)
	assert.Equal(t, []rbacv1.PolicyRule{excRule("clusterroles", "escalate", "cr1")}, cr)
	r1, r1U := prGet(t, w, rolesGVR, "ns", en)
	assert.Equal(t, []rbacv1.PolicyRule{excRule("roles", "escalate", "r1")}, r1)
	r2, _ := prGet(t, w, rolesGVR, "ns2", en)
	assert.Equal(t, []rbacv1.PolicyRule{excRule("roles", "escalate", "r2")}, r2)
	for _, u := range []*unstructured.Unstructured{crU, r1U} {
		for k := range u.GetAnnotations() {
			assert.False(t, strings.HasPrefix(k, "provenance.rbac.krateo.io/"), "%s carries a provenance annotation %q", u.GetName(), k)
		}
		assert.Equal(t, map[string]string{rbacgrant.ExceptionsOwnerLabelKey(prUIDA): "true"}, u.GetLabels(), "only the exception owner key")
	}
	for _, c := range []struct {
		gvr schema.GroupVersionResource
		ns  string
	}{{clusterRoleBindingsGVR, ""}, {roleBindingsGVR, "ns"}, {roleBindingsGVR, "ns2"}} {
		u, err := dyn.Resource(c.gvr).Namespace(c.ns).Get(context.Background(), en, metav1.GetOptions{})
		require.NoError(t, err)
		subs, _, _ := unstructured.NestedSlice(u.Object, "subjects")
		require.Len(t, subs, 1)
		assert.Equal(t, "sa", subs[0].(map[string]any)["name"])
		ref, _, _ := unstructured.NestedMap(u.Object, "roleRef")
		assert.Equal(t, en, ref["name"])
	}

	// the shared objects hold ONLY the derived grant: no escalate
	scr, _ := prGet(t, w, clusterRolesGVR, "", rbacgrant.ObjectName(prRel))
	assert.Equal(t, []rbacv1.PolicyRule{prCM}, scr, "the escalate rule leaked into the shared ClusterRole")
	sr, _ := prGet(t, w, rolesGVR, "ns", rbacgrant.ObjectName(prRel))
	assert.Equal(t, []rbacv1.PolicyRule{prCM}, sr, "the escalate rule leaked into the shared Role")
}

// Exact, not union; a removed exception removes its rule; the last one removed deletes the objects.
func TestExceptionGrantIsExactAndShrinksToNothing(t *testing.T) {
	dyn := prFake()
	w := prWriter(dyn, rbacgrant.PruneOn, nil, &prOutcomes{})
	base := prWant(prCM)
	en := rbacgrant.ExceptionsObjectName(prRel)
	step := func(raw string) { excGrant(t, w, prUIDA, base, excList(t, raw).Grant(prRel, nil), excSubject) }

	step(`["ClusterRole//cr1/rel","Role/ns/r1/rel","Role/ns2/r2/rel"]`)
	// the exception list changes: r1 becomes r1b, ns2 goes
	step(`["ClusterRole//cr1/rel","Role/ns/r1b/rel"]`)
	r, _ := prGet(t, w, rolesGVR, "ns", en)
	assert.Equal(t, []rbacv1.PolicyRule{excRule("roles", "escalate", "r1b")}, r, "the removed exception's rule must be gone, not kept beside the new one")
	assert.False(t, existsObj(dyn, rolesGVR, "ns2", en), "the Role of a namespace no exception reaches any more survived")
	assert.False(t, existsObj(dyn, roleBindingsGVR, "ns2", en), "its RoleBinding survived")
	assert.False(t, holds(t, dyn, excSubject, "roles", "escalate", "r1"))
	assert.True(t, holds(t, dyn, excSubject, "roles", "escalate", "r1b"))

	// the cluster entry goes: the ClusterRole and its binding are deleted; the Role stays
	step(`["Role/ns/r1b/rel"]`)
	assert.False(t, existsObj(dyn, clusterRolesGVR, "", en))
	assert.False(t, existsObj(dyn, clusterRoleBindingsGVR, "", en))
	assert.True(t, existsObj(dyn, rolesGVR, "ns", en))

	// the last exception goes: nothing of the exception grant remains, the shared objects are untouched
	step(`[]`)
	for _, c := range []struct {
		gvr schema.GroupVersionResource
		ns  string
	}{{clusterRolesGVR, ""}, {clusterRoleBindingsGVR, ""}, {rolesGVR, "ns"}, {roleBindingsGVR, "ns"}} {
		assert.False(t, existsObj(dyn, c.gvr, c.ns, en), "%s survived the last exception", c.gvr.Resource)
	}
	scr, _ := prGet(t, w, clusterRolesGVR, "", rbacgrant.ObjectName(prRel))
	assert.Equal(t, []rbacv1.PolicyRule{prCM}, scr)
	assert.True(t, existsObj(dyn, roleBindingsGVR, "ns", rbacgrant.ObjectName(prRel)))
}

// An object of an exception name the granter did not write is never overwritten or deleted: not one helm
// owns, not one with no exception owner key.
func TestExceptionObjectsRefuseAForeignObjectOfTheirName(t *testing.T) {
	en := rbacgrant.ExceptionsObjectName(prRel)
	exc := excList(t, `["ClusterRole//cr1/rel"]`).Grant(prRel, nil)
	for name, ann := range map[string]map[string]string{"unlabelled": nil, "helm-owned": {rbacgrant.HelmReleaseAnnotation: "somechart"}} {
		t.Run(name, func(t *testing.T) {
			foreign := prObj("ClusterRole", "", en, nil, ann, prSec)
			if name == "helm-owned" {
				foreign.SetLabels(map[string]string{rbacgrant.ExceptionsOwnerLabelPrefix + "other": "true"})
			}
			dyn := prFake(foreign)
			w := prWriter(dyn, rbacgrant.PruneOn, nil, &prOutcomes{})
			_, err := w.grant(context.Background(), grantInput{release: prRel, uid: prUIDA, want: prWant(prCM), exceptions: exc, subject: excSubject, digest: prDigest, ref: prRefA})
			var gr *grantRefusal
			require.True(t, errors.As(err, &gr), "want a grant refusal, got %v", err)
			got, _ := prGet(t, w, clusterRolesGVR, "", en)
			assert.Equal(t, []rbacv1.PolicyRule{prSec}, got, "the foreign object was overwritten")
			// and an empty grant does not delete it either
			_, err = w.grant(context.Background(), grantInput{release: prRel, uid: prUIDA, want: prWant(prCM), subject: excSubject, digest: prDigest, ref: prRefA})
			require.NoError(t, err)
			assert.True(t, existsObj(dyn, clusterRolesGVR, "", en), "the foreign object was deleted")
		})
	}
}

// The marker is the commit the cdc's wait path reads, so it is written AFTER the exception grant: a grant
// whose exception objects could not be written has no marker.
func TestMarkerIsWrittenAfterTheExceptionGrant(t *testing.T) {
	en := rbacgrant.ExceptionsObjectName(prRel)
	exc := excList(t, `["Role/ns/r1/rel"]`).Grant(prRel, nil)
	dyn := prFake()
	dyn.PrependReactor("create", "roles", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if o := a.(clienttesting.CreateAction).GetObject().(*unstructured.Unstructured); o.GetName() == en {
			return true, nil, errors.New("boom")
		}
		return false, nil, nil
	})
	w := prWriter(dyn, rbacgrant.PruneOn, nil, &prOutcomes{})
	_, err := w.grant(context.Background(), grantInput{release: prRel, uid: prUIDA, want: prWant(prCM), exceptions: exc, subject: excSubject, digest: prDigest, ref: prRefA})
	require.Error(t, err)
	_, u := prGet(t, w, clusterRolesGVR, "", rbacgrant.ObjectName(prRel))
	assert.NotContains(t, u.GetAnnotations(), rbacgrant.AnnotationGrantState, "the marker was written although the exception grant was not")

	// control: without the failure the marker is there, and the exception Role exists
	dyn2 := prFake()
	w2 := prWriter(dyn2, rbacgrant.PruneOn, nil, &prOutcomes{})
	excGrant(t, w2, prUIDA, prWant(prCM), exc, excSubject)
	_, u2 := prGet(t, w2, clusterRolesGVR, "", rbacgrant.ObjectName(prRel))
	assert.Equal(t, rbacgrant.GrantStateGranted, u2.GetAnnotations()[rbacgrant.AnnotationGrantState])
	assert.True(t, existsObj(dyn2, rolesGVR, "ns", en))
}

// A pool's ServiceAccount is the subject, as for the shared binding.
func TestExceptionBindingNamesThePoolServiceAccount(t *testing.T) {
	dyn := prFake()
	w := prWriter(dyn, rbacgrant.PruneOn, nil, &prOutcomes{})
	sa := deploy.PoolServiceAccount("p1", "krateo-system")
	pool := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: sa.Name, Namespace: sa.Namespace}
	exc := excList(t, `["ClusterRole//cr1/rel","Role/ns/r1/rel"]`).Grant(prRel, nil)
	excGrant(t, w, prUIDA, prWant(prCM), exc, pool)
	en := rbacgrant.ExceptionsObjectName(prRel)
	for _, c := range []struct {
		gvr schema.GroupVersionResource
		ns  string
	}{{clusterRoleBindingsGVR, ""}, {roleBindingsGVR, "ns"}} {
		u, err := dyn.Resource(c.gvr).Namespace(c.ns).Get(context.Background(), en, metav1.GetOptions{})
		require.NoError(t, err)
		subs, _, _ := unstructured.NestedSlice(u.Object, "subjects")
		require.Len(t, subs, 1)
		assert.Equal(t, sa.Name, subs[0].(map[string]any)["name"])
		assert.Equal(t, "krateo-system", subs[0].(map[string]any)["namespace"])
	}
	assert.True(t, strings.HasPrefix(sa.Name, "cdc-pool-"), sa.Name)
	assert.True(t, holds(t, dyn, pool, "roles", "escalate", "r1"))
}

// #944 will add name scoped `bind`: the objects take any rule of the Grant, per scope, written exactly.
func TestExceptionObjectsCarryAnyRuleOfTheGrant(t *testing.T) {
	dyn := prFake()
	w := prWriter(dyn, rbacgrant.PruneOn, nil, &prOutcomes{})
	bindC, bindN := excRule("clusterroles", "bind", "some-cr"), excRule("roles", "bind", "some-role")
	exc := excList(t, `["ClusterRole//cr1/rel","Role/ns/r1/rel"]`).Grant(prRel, nil)
	exc.Cluster = append(exc.Cluster, bindC)
	exc.Namespaced["ns"] = append(exc.Namespaced["ns"], bindN)
	excGrant(t, w, prUIDA, prWant(prCM), exc, excSubject)
	en := rbacgrant.ExceptionsObjectName(prRel)
	cr, _ := prGet(t, w, clusterRolesGVR, "", en)
	assert.Equal(t, []rbacv1.PolicyRule{excRule("clusterroles", "escalate", "cr1"), bindC}, cr)
	r, _ := prGet(t, w, rolesGVR, "ns", en)
	assert.Equal(t, []rbacv1.PolicyRule{excRule("roles", "escalate", "r1"), bindN}, r)
	// and dropping the bind rule removes it
	exc.Cluster, exc.Namespaced["ns"] = exc.Cluster[:1], exc.Namespaced["ns"][:1]
	excGrant(t, w, prUIDA, prWant(prCM), exc, excSubject)
	cr, _ = prGet(t, w, clusterRolesGVR, "", en)
	assert.Equal(t, []rbacv1.PolicyRule{excRule("clusterroles", "escalate", "cr1")}, cr)
}

// REVOKE. A composition going away revokes its exception objects, by their own owner key; two compositions
// of one release keep them until the last is gone; the shared revoke never touches them.
func TestExceptionObjectsAreRevokedWithTheComposition(t *testing.T) {
	dyn := prFake()
	w := prWriter(dyn, rbacgrant.PruneOn, nil, &prOutcomes{})
	exc := excList(t, `["ClusterRole//cr1/rel","Role/ns/r1/rel"]`).Grant(prRel, nil)
	en := rbacgrant.ExceptionsObjectName(prRel)
	excGrant(t, w, prUIDA, prWant(prCM), exc, excSubject)
	excGrant(t, w, prUIDB, prWant(prCM), exc, excSubject)

	// the shared revoke of A leaves every exception object alone
	_, err := w.revoke(context.Background(), prUIDA)
	require.NoError(t, err)
	assert.True(t, existsObj(dyn, clusterRolesGVR, "", en))
	assert.True(t, existsObj(dyn, rolesGVR, "ns", en))

	// A's exception revoke: B still owns them
	res, err := w.revokeExceptions(context.Background(), prUIDA)
	require.NoError(t, err)
	assert.Equal(t, 4, res.Released)
	_, u := prGet(t, w, clusterRolesGVR, "", en)
	assert.NotContains(t, u.GetLabels(), rbacgrant.ExceptionsOwnerLabelKey(prUIDA))
	assert.Contains(t, u.GetLabels(), rbacgrant.ExceptionsOwnerLabelKey(prUIDB))

	// B's: nobody owns them, they are deleted
	res, err = w.revokeExceptions(context.Background(), prUIDB)
	require.NoError(t, err)
	assert.Equal(t, 4, res.Deleted)
	for _, c := range []struct {
		gvr schema.GroupVersionResource
		ns  string
	}{{clusterRolesGVR, ""}, {clusterRoleBindingsGVR, ""}, {rolesGVR, "ns"}, {roleBindingsGVR, "ns"}} {
		assert.False(t, existsObj(dyn, c.gvr, c.ns, en), "%s survived the revoke", c.gvr.Resource)
	}
	_, err = w.revokeExceptions(context.Background(), "")
	assert.Error(t, err, "an empty UID selects nothing and must not read as 'none owned'")
}

// The reconciler's revoke path (a composition's delete event) revokes the exception objects too.
func TestRevokeForAlsoRevokesTheExceptionObjects(t *testing.T) {
	dyn := prFake()
	w := prWriter(dyn, rbacgrant.PruneOn, nil, &prOutcomes{})
	exc := excList(t, `["ClusterRole//cr1/rel","Role/ns/r1/rel"]`).Grant(prRel, nil)
	en := rbacgrant.ExceptionsObjectName(prRel)
	excGrant(t, w, prUIDA, prWant(prCM), exc, excSubject)
	met, err := newGranterMetrics(sdkmetric.NewMeterProvider())
	require.NoError(t, err)
	r := &rbacGranterReconciler{dyn: dyn, mode: rbacgrant.ModeWrite, log: logging.NewNopLogger(), met: met}
	gvr := schema.GroupVersionResource{Group: "g", Version: "v1", Resource: "widgets"}
	_, err = r.revokeFor(context.Background(), grantRequest{Namespace: "ns", Name: "gone", RevokeUID: prUIDA, GVR: gvr})
	require.NoError(t, err)
	assert.False(t, existsObj(dyn, clusterRolesGVR, "", en), "the exception ClusterRole survived the composition's deletion")
	assert.False(t, existsObj(dyn, rolesGVR, "ns", en), "the exception Role survived the composition's deletion")
	assert.False(t, existsObj(dyn, clusterRolesGVR, "", rbacgrant.ObjectName(prRel)), "control: the shared ClusterRole is revoked as before")
}

// SHADOW writes nothing and reports what it would write.
func TestShadowReportsTheExceptionGrantAndWritesNothing(t *testing.T) {
	exc := excList(t, `["ClusterRole//cr1/rel"]`).Grant(prRel, nil)
	en := rbacgrant.ExceptionsObjectName(prRel)
	dyn := prFake()
	rec := prRecord(dyn)
	r := &rbacGranterReconciler{dyn: dyn, mode: rbacgrant.ModeShadow, log: logging.NewNopLogger()}
	state, err := r.shadowExceptions(context.Background(), prRel, exc)
	require.NoError(t, err)
	assert.Equal(t, "differs", state, "a wanted object that does not exist is a difference")
	state, err = r.shadowExceptions(context.Background(), prRel, rbacgrant.Grant{})
	require.NoError(t, err)
	assert.Equal(t, "absent", state)
	assert.Zero(t, rec.count())

	// with the objects in place it matches; a stale one differs
	w := prWriter(dyn, rbacgrant.PruneOn, nil, &prOutcomes{})
	excGrant(t, w, prUIDA, prWant(prCM), exc, excSubject)
	before := rec.count()
	state, _ = r.shadowExceptions(context.Background(), prRel, exc)
	assert.Equal(t, "match", state)
	state, _ = r.shadowExceptions(context.Background(), prRel, rbacgrant.Grant{})
	assert.Equal(t, "differs", state, "an object the list no longer wants is reported")
	assert.Equal(t, before, rec.count(), "shadow persisted a write")
	assert.True(t, existsObj(dyn, clusterRolesGVR, "", en))
}
