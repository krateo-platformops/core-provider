package rbacgrant

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakediscovery "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

// Every composition Kind shares ONE API group and serves its OWN version. A liveness read at the group's
// preferred version (the first one) answers NotFound for an object of another Kind that exists, and a live
// owner would be "proven dead", its claim reaped and its rules removed. The version must be the one that
// serves the owner's resource; no version serving it is an error, never "dead".
func twoKindsOneGroup(t *testing.T) (Liveness, func(group, resource string) (string, error)) {
	t.Helper()
	disc := &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{Resources: []*metav1.APIResourceList{
		{GroupVersion: "comp.example.io/v1-0-0", APIResources: []metav1.APIResource{{Name: "alphas", Kind: "Alpha"}, {Name: "alphas/status", Kind: "Alpha"}}},
		{GroupVersion: "comp.example.io/v2-0-0", APIResources: []metav1.APIResource{{Name: "betas", Kind: "Beta"}}},
	}}}
	beta := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "comp.example.io/v2-0-0", "kind": "Beta",
		"metadata": map[string]any{"name": "b", "namespace": "ns", "uid": "uid-b"}}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Group: "comp.example.io", Version: "v1-0-0", Resource: "alphas"}: "AlphaList",
		{Group: "comp.example.io", Version: "v2-0-0", Resource: "betas"}:  "BetaList",
	}, beta)
	resolve := func(group, resource string) (string, error) { return ResolveServedVersion(disc, group, resource) }
	return NewLiveness(dyn, resolve), resolve
}

func TestLivenessResolvesTheVersionThatServesTheResource(t *testing.T) {
	live, resolve := twoKindsOneGroup(t)
	ctx := context.Background()

	v, err := resolve("comp.example.io", "betas")
	require.NoError(t, err)
	assert.Equal(t, "v2-0-0", v, "betas are served at v2, not at the group's preferred (first) version")
	v, err = resolve("comp.example.io", "alphas")
	require.NoError(t, err)
	assert.Equal(t, "v1-0-0", v)

	alive, err := live(ctx, "comp.example.io/betas/ns/b", "uid-b")
	require.NoError(t, err)
	assert.True(t, alive, "a live owner of the OTHER Kind must not be proven dead")

	alive, err = live(ctx, "comp.example.io/betas/ns/gone", "uid-x")
	require.NoError(t, err)
	assert.False(t, alive, "an object-level NotFound on a version that serves the resource is a death")
	alive, err = live(ctx, "comp.example.io/betas/ns/b", "another-uid")
	require.NoError(t, err)
	assert.False(t, alive, "another UID at that name is a death")

	// no version serves the resource: could not tell, never dead
	_, err = live(ctx, "comp.example.io/gammas/ns/g", "uid-g")
	require.Error(t, err)
	_, err = live(ctx, "other.example.io/betas/ns/b", "uid-b")
	require.Error(t, err)
}

func TestSharedObjectOfTwoKindsDoesNotReapTheLiveOwner(t *testing.T) {
	live, _ := twoKindsOneGroup(t)
	mine := rbacv1.PolicyRule{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, ResourceNames: []string{"web"}, Verbs: []string{"get"}}
	theirs := rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{"s"}, Verbs: []string{"get"}}
	stale := rbacv1.PolicyRule{APIGroups: []string{"batch"}, Resources: []string{"jobs"}, Verbs: []string{"create"}}
	// the owner label's UID is the live object's uid, which is what the liveness read compares
	labels := map[string]string{OwnerLabelPrefix + "uid-a": "true", OwnerLabelPrefix + "uid-b": "true"}
	ann := map[string]string{
		ProvenanceKey("uid-a"): Provenance{C: "comp.example.io/alphas/ns/a", Rules: RuleSet([]rbacv1.PolicyRule{mine})}.Marshal(),
		ProvenanceKey("uid-b"): Provenance{C: "comp.example.io/betas/ns/b", Rules: RuleSet([]rbacv1.PolicyRule{theirs})}.Marshal(),
	}
	res := Plan(context.Background(), PlanInput{
		Self: "uid-a", Ref: "comp.example.io/alphas/ns/a", Labels: labels, Annotations: ann,
		Rules: []rbacv1.PolicyRule{mine, theirs, stale}, Computed: []rbacv1.PolicyRule{mine},
		Settle: true, Digest: "d", Liveness: live,
	})
	assert.Empty(t, res.Reaped, "the live owner of the other Kind is not reaped")
	assert.Contains(t, res.Labels, OwnerLabelPrefix+"uid-b")
	assert.Equal(t, []rbacv1.PolicyRule{mine, theirs}, res.Rules, "its rule stays; only the unclaimed one goes")
}
