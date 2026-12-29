//go:build envtest

// The role the granter writes against a real apiserver, used by an identity that holds nothing else: what each
// object name allows, and which rights stay while the deployed release still holds an object.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use 1.36.0 -p path -i) \
//	     go test -tags envtest ./internal/controllers/compositiondefinitions/ -run RBACGranterVerbsPerName -v
package compositiondefinitions

import (
	"context"
	"testing"
	"time"

	"github.com/krateo-platformops/core-provider/internal/tools/rbacgrant"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func TestRBACGranterVerbsPerName(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac")
	e := startStzEnv(t)
	ctx := context.Background()
	const ns = "ns"
	require.NoError(t, e.kube.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))
	for _, name := range []string{"written", "moved", "other"} {
		require.NoError(t, e.kube.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}))
	}
	as := rest.CopyConfig(e.cfg.Config)
	as.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:" + stzNS + ":sa"}
	cms, dry := kubernetes.NewForConfigOrDie(as).CoreV1().ConfigMaps(ns), []string{metav1.DryRunAll}
	// refused returns the verbs the API server refuses the identity on an existing ConfigMap. The writes are dry
	// runs: they are authorized like any other and change nothing.
	refused := func(name string) []string {
		t.Helper()
		out := []string{}
		for _, c := range []struct {
			verb string
			do   func() error
		}{
			{"get", func() error { _, err := cms.Get(ctx, name, metav1.GetOptions{}); return err }},
			{"update", func() error {
				_, err := cms.Update(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.UpdateOptions{DryRun: dry})
				return err
			}},
			{"patch", func() error {
				_, err := cms.Patch(ctx, name, types.MergePatchType, []byte(`{"data":{"k":"v"}}`), metav1.PatchOptions{DryRun: dry})
				return err
			}},
			{"delete", func() error { return cms.Delete(ctx, name, metav1.DeleteOptions{DryRun: dry}) }},
		} {
			err := c.do()
			if apierrors.IsForbidden(err) {
				out = append(out, c.verb)
				continue
			}
			require.NoErrorf(t, err, "%s %s", c.verb, name)
		}
		return out
	}
	every := []string{"get", "update", "patch", "delete"}
	for _, name := range []string{"written", "moved", "other"} {
		require.Equal(t, every, refused(name), "premise: without the derived role the identity has no right on %s", name)
	}

	dyn := dynamic.NewForConfigOrDie(e.cfg.Config)
	comps := dyn.Resource(stzGVR).Namespace(stzNS)
	comp, err := comps.Create(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "composition.krateo.io/" + stzVersion, "kind": "FireworksApp",
		"metadata": map[string]any{"name": "a", "namespace": stzNS}}}, metav1.CreateOptions{})
	require.NoError(t, err)
	ref := rbacgrant.CompositionRef(stzGVR.Group, stzGVR.Resource, stzNS, "a")
	out := &prOutcomes{}
	w := &grantWriter{dyn: dyn, prune: &granterPrune{mode: rbacgrant.PruneOn, liveness: newLiveness(dyn, e.cfg.Config), outcome: out.tell}}
	inputsAt := func(gen int64) rbacgrant.DigestInputs {
		return rbacgrant.DigestInputs{CompositionUID: string(comp.GetUID()), CompositionGeneration: gen, ReleaseName: prRel}
	}
	cm := func(name string, verbs ...string) rbacgrant.Resource {
		return rbacgrant.Resource{Version: "v1", Resource: "configmaps", Namespace: ns, Name: name, Verbs: verbs}
	}
	grant := func(want rbacgrant.Grant) {
		t.Helper()
		_, err := w.grant(ctx, grantInput{release: prRel, uid: comp.GetUID(), ref: ref, digest: prDigest, want: want,
			subject: rbacv1.Subject{Kind: "ServiceAccount", Name: "sa", Namespace: stzNS}})
		require.NoError(t, err)
	}
	// deployed records what the composition controller does after a deployment: the objects of the release and the
	// digest. This CRD has no status subresource, so the write itself can bump the generation the digest covers:
	// it is tried for the next generation, then for the current one.
	deployed := func(names ...string) {
		t.Helper()
		managed := []any{}
		for _, n := range names {
			managed = append(managed, map[string]any{"apiVersion": "v1", "resource": "configmaps", "namespace": ns, "name": n})
		}
		for _, bump := range []int64{1, 0} {
			u, err := comps.Get(ctx, "a", metav1.GetOptions{})
			require.NoError(t, err)
			gen := u.GetGeneration() + bump
			u.Object["status"] = map[string]any{"managed": managed, "rbacDeployedDigest": rbacgrant.Digest(inputsAt(gen))}
			got, err := comps.Update(ctx, u, metav1.UpdateOptions{})
			require.NoError(t, err)
			if got.GetGeneration() == gen {
				return
			}
		}
		t.Fatal("could not record a stamp equal to the digest of the resulting generation")
	}
	prune := func(want rbacgrant.Grant) {
		t.Helper()
		u, err := comps.Get(ctx, "a", metav1.GetOptions{})
		require.NoError(t, err)
		m := &metav1.PartialObjectMetadata{}
		m.SetNamespace(stzNS)
		m.SetName("a")
		m.SetUID(u.GetUID())
		in := inputsAt(u.GetGeneration())
		(&rbacGranterReconciler{dyn: dyn}).pruneAfterGrant(ctx, logging.NewNopLogger(), w, stzGVR, m, settleInput{
			release: prRel, own: ownerRef{uid: comp.GetUID(), ref: ref}, digest: rbacgrant.Digest(in), inputs: in, want: want})
	}

	// The deployed release writes both; the next render only reads "moved".
	grant(rbacgrant.Compute([]rbacgrant.Resource{cm("written", "*"), cm("moved", "*")}))
	next := rbacgrant.Compute([]rbacgrant.Resource{cm("written", "*"), cm("moved", "get", "list", "watch")})
	grant(next)
	require.Eventually(t, func() bool {
		return cms.Delete(ctx, "moved", metav1.DeleteOptions{DryRun: dry}) == nil
	}, 20*time.Second, 100*time.Millisecond, "the API server sees the role")

	// The release still holds "moved": deleting it takes the earlier rule, which stays.
	deployed("written", "moved")
	prune(next)
	require.True(t, out.has("held/release_holds_object"), "%v", out.got)
	time.Sleep(time.Second) // a role that was changed would be seen by now
	require.Empty(t, refused("moved"))

	// The release no longer holds it: each name has the verbs of its own observations.
	deployed("written")
	prune(next)
	require.Eventually(t, func() bool {
		return apierrors.IsForbidden(cms.Delete(ctx, "moved", metav1.DeleteOptions{DryRun: dry}))
	}, 20*time.Second, 100*time.Millisecond, "the API server sees the pruned role")
	require.Equal(t, []string{"update", "patch", "delete"}, refused("moved"), "a name that is only read allows get")
	require.Empty(t, refused("written"), "a written name allows everything")
	require.Equal(t, every, refused("other"), "a name nothing observed allows nothing")
}
