//go:build envtest

// The granter's stale-rule removal (#814) against a real apiserver: the object I/O the fake-client tests cannot
// vouch for (an empty ClusterRole comes back with `rules: null`, a real liveness read through discovery, a real
// resourceVersion on the update). The decisions are rbacgrant.Plan's, pinned by the parity table.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use 1.36.0 -p path -i) \
//	     go test -tags envtest ./internal/controllers/compositiondefinitions/ -run RBACGranter814 -v
package compositiondefinitions

import (
	"context"
	"testing"

	"github.com/krateo-platformops/core-provider/internal/tools/rbacgrant"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

func TestRBACGranter814PruneAgainstARealApiserver(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac-prune")
	e := startStzEnv(t)
	ctx := context.Background()
	require.NoError(t, e.kube.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns"}}))
	dyn := dynamic.NewForConfigOrDie(e.cfg.Config)
	comp := func(name string) *unstructured.Unstructured {
		u, err := dyn.Resource(stzGVR).Namespace(stzNS).Create(ctx, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "composition.krateo.io/" + stzVersion, "kind": "FireworksApp",
			"metadata": map[string]any{"name": name, "namespace": stzNS}}}, metav1.CreateOptions{})
		require.NoError(t, err)
		return u
	}
	a, b := comp("a"), comp("b")
	refA := rbacgrant.CompositionRef(stzGVR.Group, stzGVR.Resource, stzNS, "a")
	refB := rbacgrant.CompositionRef(stzGVR.Group, stzGVR.Resource, stzNS, "b")
	out := &prOutcomes{}
	w := &grantWriter{dyn: dyn, prune: &granterPrune{mode: rbacgrant.PruneOn, liveness: newLiveness(dyn, e.cfg.Config), outcome: out.tell}}
	name := rbacgrant.ObjectName(prRel)
	grant := func(uid, ref string, rules ...rbacv1.PolicyRule) {
		t.Helper()
		_, err := w.grant(ctx, grantInput{
			release: prRel, uid: types.UID(uid), ref: ref, digest: prDigest,
			want:    rbacgrant.Grant{Namespaced: map[string][]rbacv1.PolicyRule{"ns": rules}}, // no cluster rules: an empty ClusterRole
			subject: rbacv1.Subject{Kind: "ServiceAccount", Name: "sa", Namespace: "krateo-system"},
		})
		require.NoError(t, err)
	}
	rolesOf := func() []rbacv1.PolicyRule {
		t.Helper()
		u, err := dyn.Resource(rolesGVR).Namespace("ns").Get(ctx, name, metav1.GetOptions{})
		require.NoError(t, err)
		r, err := rulesOfObject(u)
		require.NoError(t, err)
		return r
	}
	stamp := func(name, digest string) {
		t.Helper()
		u, err := dyn.Resource(stzGVR).Namespace(stzNS).Get(ctx, name, metav1.GetOptions{})
		require.NoError(t, err)
		require.NoError(t, unstructured.SetNestedField(u.Object, digest, "status", "rbacDeployedDigest"))
		_, err = dyn.Resource(stzGVR).Namespace(stzNS).Update(ctx, u, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	meta := func(u *unstructured.Unstructured) *metav1.PartialObjectMetadata {
		m := &metav1.PartialObjectMetadata{}
		m.SetNamespace(u.GetNamespace())
		m.SetName(u.GetName())
		m.SetUID(u.GetUID())
		return m
	}
	inputsAt := func(uid types.UID, gen int64) rbacgrant.DigestInputs {
		return rbacgrant.DigestInputs{CompositionUID: string(uid), CompositionGeneration: gen, ReleaseName: prRel}
	}
	// stampValid records the digest of the generation the object has AFTER the stamp write (without a status
	// subresource the write itself bumps the generation, so it is tried at g+1, then at g).
	stampValid := func(name string) {
		t.Helper()
		for _, bump := range []int64{1, 0} {
			u, err := dyn.Resource(stzGVR).Namespace(stzNS).Get(ctx, name, metav1.GetOptions{})
			require.NoError(t, err)
			want := u.GetGeneration() + bump
			require.NoError(t, unstructured.SetNestedField(u.Object, rbacgrant.Digest(inputsAt(u.GetUID(), want)), "status", "rbacDeployedDigest"))
			got, err := dyn.Resource(stzGVR).Namespace(stzNS).Update(ctx, u, metav1.UpdateOptions{})
			require.NoError(t, err)
			if got.GetGeneration() == want {
				return
			}
		}
		t.Fatal("could not record a stamp equal to the digest of the resulting generation")
	}
	prune := func(c *unstructured.Unstructured, ref string, rules ...rbacv1.PolicyRule) {
		t.Helper()
		r := &rbacGranterReconciler{dyn: dyn}
		live, err := dyn.Resource(stzGVR).Namespace(stzNS).Get(ctx, c.GetName(), metav1.GetOptions{})
		require.NoError(t, err)
		in := inputsAt(live.GetUID(), live.GetGeneration())
		r.pruneAfterGrant(ctx, logging.NewNopLogger(), w, stzGVR, meta(c), settleInput{
			release: prRel, own: ownerRef{uid: c.GetUID(), ref: ref}, digest: rbacgrant.Digest(in), inputs: in,
			want: rbacgrant.Grant{Namespaced: map[string][]rbacv1.PolicyRule{"ns": rules}},
		})
	}

	// the grant path is union-only: a swap keeps both until the settle
	grant(string(a.GetUID()), refA, prWeb)
	grant(string(a.GetUID()), refA, prCM)
	assert.Equal(t, []rbacv1.PolicyRule{prWeb, prCM}, rolesOf())
	cr, err := dyn.Resource(clusterRolesGVR).Get(ctx, name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Contains(t, cr.GetAnnotations(), rbacgrant.ProvenanceKey(string(a.GetUID())), "an empty ClusterRole carries the claim too")

	// no stamp, no prune; a stamp that is another digest, no prune
	prune(a, refA, prCM)
	assert.Equal(t, []rbacv1.PolicyRule{prWeb, prCM}, rolesOf())
	assert.True(t, out.has("held/stamp_missing"), "%v", out.got)
	stamp("a", "0000000000000000000000000000000000000000000000000000000000000002")
	prune(a, refA, prCM)
	assert.Equal(t, []rbacv1.PolicyRule{prWeb, prCM}, rolesOf())
	assert.True(t, out.has("held/stamp_mismatch"), "%v", out.got)

	// the stamp equals the marker digest: the old rule goes, on the Role and on the empty ClusterRole alike
	stampValid("a")
	prune(a, refA, prCM)
	assert.Equal(t, []rbacv1.PolicyRule{prCM}, rolesOf())
	assert.False(t, out.has("held/unreadable_object"), "%v", out.got)

	// a second owner joins; the shared object keeps what it claims, and it is reaped once its composition is gone
	grant(string(b.GetUID()), refB, prSec)
	assert.ElementsMatch(t, []rbacv1.PolicyRule{prCM, prSec}, rolesOf())
	stampValid("a")
	prune(a, refA, prCM)
	assert.ElementsMatch(t, []rbacv1.PolicyRule{prCM, prSec}, rolesOf(), "B is alive (a live read of its composition): its rule stays")
	require.NoError(t, dyn.Resource(stzGVR).Namespace(stzNS).Delete(ctx, "b", metav1.DeleteOptions{}))
	prune(a, refA, prCM)
	assert.Equal(t, []rbacv1.PolicyRule{prCM}, rolesOf(), "B's composition is gone: it is reaped with its exclusive rule")
	u, err := dyn.Resource(rolesGVR).Namespace("ns").Get(ctx, name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.NotContains(t, u.GetLabels(), rbacgrant.OwnerLabelKey(b.GetUID()))
}
