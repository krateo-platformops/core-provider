package composition

import (
	"context"
	"testing"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/rbacgrant"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/archive"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/rbac"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func pruneRelease(status helmconfig.Status, rev int, chart string) *helmconfig.Release {
	return &helmconfig.Release{Name: "rel", Status: status, Revision: rev, ChartVersion: chart}
}

func gateInput(h *handler) pruneInput {
	return pruneInput{
		pkg:         &archive.Info{Version: "1.0.0", DefinitionVersion: "1.0.0"},
		releaseName: "rel",
		use:         &rbacCacheUse{revision: 4, computed: &rbac.RBAC{}},
		rel:         pruneRelease(helmconfig.StatusDeployed, 4, "1.0.0"),
	}
}

// Every gate of the prune, one at a time: each one alone holds, and with none of them failing the gate is
// open. A gate that cannot fail would let a prune run while an upgrade is in flight.
func TestPruneGateHoldsOnEachCondition(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac-prune")
	h := &handler{rbacPrune: rbac.PruneOn}
	require.Equal(t, "", h.pruneGate(gateInput(h)), "all gates satisfied: open")

	cases := map[string]struct {
		mut  func(h *handler, in *pruneInput)
		want string
	}{
		"core-provider's granter owns the RBAC (wait path)": {func(h *handler, in *pruneInput) { h.grant = &grantGate{} }, pruneGateWaitPath},
		"no chart-inspector answer this pass":               {func(h *handler, in *pruneInput) { in.use.computed = nil }, pruneGateNoRBAC},
		"no cache use at all":                               {func(h *handler, in *pruneInput) { in.use = nil }, pruneGateNoRBAC},
		"this pass wrote the release":                       {func(h *handler, in *pruneInput) { in.helmWrote = true }, pruneGateHelmWrote},
		"release failed":                                    {func(h *handler, in *pruneInput) { in.rel = pruneRelease(helmconfig.StatusFailed, 4, "1.0.0") }, pruneGateNotDeployed},
		"release pending-upgrade":                           {func(h *handler, in *pruneInput) { in.rel = pruneRelease(helmconfig.StatusPendingUpgrade, 4, "1.0.0") }, pruneGateNotDeployed},
		"no release":                                        {func(h *handler, in *pruneInput) { in.rel = nil }, pruneGateNotDeployed},
		"the revision is not the one the set was computed for": {func(h *handler, in *pruneInput) {
			in.rel = pruneRelease(helmconfig.StatusDeployed, 5, "1.0.0")
		}, pruneGateRevision},
		"the controller is retiring":                      {func(h *handler, in *pruneInput) { in.retiring = true }, pruneGateRetiring},
		"the management policy withholds updates":         {func(h *handler, in *pruneInput) { in.withheld = true }, pruneGateWithheld},
		"an object the render dropped is not deleted yet": {func(h *handler, in *pruneInput) { in.undeleted = 1 }, pruneGateUndeleted},
		"the release runs another chart than this controller renders": {func(h *handler, in *pruneInput) {
			in.rel = pruneRelease(helmconfig.StatusDeployed, 4, "0.9.0")
		}, pruneGateChart},
		"chart-inspector renders a newer chart than this older controller runs": {func(h *handler, in *pruneInput) {
			in.pkg = &archive.Info{Version: "1.0.0", DefinitionVersion: "1.1.0"}
		}, pruneGateChart},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h := &handler{rbacPrune: rbac.PruneOn}
			in := gateInput(h)
			c.mut(h, &in)
			assert.Equal(t, c.want, h.pruneGate(in))
		})
	}
}

func TestSettleDoesNothingWhenThePruneIsOff(t *testing.T) {
	h := &handler{} // the zero mode is off
	// no pluralizer, no client: reaching either would panic
	h.settleDerivedRBAC(context.Background(), &unstructured.Unstructured{}, nil, gateInput(h))
}

func TestDeployedDigestIsTheGrantDigestOfADeployedRelease(t *testing.T) {
	h := &handler{}
	mg := &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "a", "namespace": "ns", "uid": "u-1", "generation": int64(3)}}}
	pkg := &archive.Info{URL: "oci://x/y", Version: "1.2.3", ChartDigest: "sha256:abc", CompositionDefinitionInfo: &archive.CompositionDefinitionInfo{UID: "d-1", Generation: 7}}
	want := rbacgrant.Digest(rbacgrant.Inputs{
		CompositionUID: "u-1", CompositionGeneration: 3, ReleaseName: "rel", DefinitionUID: "d-1", DefinitionGeneration: 7,
		ChartURL: "oci://x/y", ChartVersion: "1.2.3", ChartDigest: "sha256:abc",
	})
	assert.Equal(t, want, h.deployedDigest(mg, pkg, "rel", pruneRelease(helmconfig.StatusDeployed, 1, "1.2.3")))
	assert.Equal(t, "", h.deployedDigest(mg, pkg, "rel", pruneRelease(helmconfig.StatusFailed, 1, "1.2.3")), "a failed release stamps nothing")
	assert.Equal(t, "", h.deployedDigest(mg, pkg, "rel", nil))
	assert.Equal(t, "", observeDeployedDigest(h, mg, pkg, "rel", pruneRelease(helmconfig.StatusDeployed, 1, "1.2.3"), true, ""), "a withheld update stamps nothing")
	assert.Equal(t, "", observeDeployedDigest(h, mg, pkg, "rel", pruneRelease(helmconfig.StatusDeployed, 1, "1.2.3"), false, "would apply x"))
	assert.Equal(t, want, observeDeployedDigest(h, mg, pkg, "rel", pruneRelease(helmconfig.StatusDeployed, 1, "1.2.3"), false, ""))
}

func TestSetStatusWritesTheDeployedDigestAndKeepsItWhenEmpty(t *testing.T) {
	h := &handler{}
	mg := fireworksMg(1)
	require.NoError(t, h.setStatus(context.Background(), mg, &statusManagerOpts{
		digest: "d", chartURL: "u", chartVersion: "v", releaseName: "rel", rbacDeployedDigest: "stamp-1", message: readyMessageAvailable, conditionType: ConditionTypeAvailable,
	}))
	got, _, _ := unstructured.NestedString(mg.Object, "status", "rbacDeployedDigest")
	assert.Equal(t, "stamp-1", got)
	// a pass that deployed nothing (empty) leaves the last deployment's digest in place
	require.NoError(t, h.setStatus(context.Background(), mg, &statusManagerOpts{
		digest: "d", chartURL: "u", chartVersion: "v", releaseName: "rel", message: readyMessageAvailable, conditionType: ConditionTypeAvailable,
	}))
	got, _, _ = unstructured.NestedString(mg.Object, "status", "rbacDeployedDigest")
	assert.Equal(t, "stamp-1", got)
}
