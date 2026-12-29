package composition

import (
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// managedEntry is the shape Create/Update write into status.managed.
func managedEntry(resource, name, namespace string) any {
	return map[string]any{
		"apiVersion": "metal3.io/v1alpha1",
		"resource":   resource,
		"name":       name,
		"namespace":  namespace,
		"path":       "/apis/metal3.io/v1alpha1/namespaces/" + namespace + "/" + resource + "/" + name,
	}
}

func compositionWithInventory(managed []any, managedDigest string) *unstructured.Unstructured {
	status := map[string]any{"digest": "current"}
	if managed != nil {
		status["managed"] = managed
	}
	if managedDigest != "" {
		status["managedDigest"] = managedDigest
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "composition.krateo.io/v0-13-8",
		"kind":       "KubernetesCluster",
		"metadata":   map[string]any{"name": "lab-ha", "namespace": "krateo-system"},
		"status":     status,
	}}
}

// THE CASE THE FIX EXISTS FOR, in the direction that matters.
//
// The render GAINS entries between reconciles with the earlier inventory already stored — kog's
// chart gates its BaremetalHosts on a helm `lookup` of a PKI Secret that only exists after the
// first apply, so the five-entry inventory is correct when written and becomes a strict subset
// afterwards.
//
// This direction is load-bearing. A test built on a SHRINKING render would pass against code that
// only ever appends, which is the same shape as the rename argument that made #261's first test
// vacuous: a one-directional test cannot distinguish a fix from a fix's happy accident.
func TestInventoryStale_RenderGrewAfterTheInventoryWasRecorded(t *testing.T) {
	// Five entries, recorded from the release whose digest was "five-entry-render".
	five := []any{
		managedEntry("serviceaccounts", "lab-ha-cp-publisher", "krateo-system"),
		managedEntry("secrets", "lab-ha-kubeadm-pki", "krateo-system"),
		managedEntry("secrets", "lab-ha-cp-publisher-token", "krateo-system"),
		managedEntry("roles", "lab-ha-cp-publisher", "krateo-system"),
		managedEntry("rolebindings", "lab-ha-cp-publisher", "krateo-system"),
	}
	mg := compositionWithInventory(five, "five-entry-render")

	// The release now renders eleven: the six BaremetalHosts appeared once the PKI Secret existed.
	// Observe computes the current digest from that release.
	reason, err := inventoryStaleReason(mg, "eleven-entry-render", &helmconfig.Release{Name: "r"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if reason == "" {
		t.Fatal("a five-entry inventory recorded against a different render must report drift; " +
			"got no reason, which is the #273 bug: Ready=True over six children the rollup never sees")
	}
	if !strings.Contains(reason, "five-entry-render") || !strings.Contains(reason, "eleven-entry-render") {
		t.Errorf("the reason must name BOTH digests so the divergence is diagnosable, got %q", reason)
	}
}

// THE CONTROL. The same inventory, stamped with the digest of the release actually current, must
// NOT report drift — otherwise the check reports drift unconditionally and the test above passes
// for the wrong reason. Without this arm, a function that always returned a reason would be green.
func TestInventoryStale_MatchingStampIsNotDrift(t *testing.T) {
	mg := compositionWithInventory([]any{
		managedEntry("baremetalhosts", "cp-blade01", "krateo-system"),
	}, "current")

	reason, err := inventoryStaleReason(mg, "current", &helmconfig.Release{Name: "r"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if reason != "" {
		t.Errorf("an inventory stamped with the current release's digest is not drift, got %q", reason)
	}
}

// The shrinking direction, for completeness rather than as the primary evidence: a digest compares
// unequal whichever way the render moved, so this is one assertion rather than a second mechanism.
func TestInventoryStale_RenderShrank(t *testing.T) {
	mg := compositionWithInventory([]any{
		managedEntry("baremetalhosts", "cp-blade01", "krateo-system"),
		managedEntry("baremetalhosts", "cp-blade02", "krateo-system"),
	}, "two-entry-render")

	reason, err := inventoryStaleReason(mg, "one-entry-render", &helmconfig.Release{Name: "r"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if reason == "" {
		t.Error("a render that shrank also leaves the inventory unmatched and must report drift")
	}
}

// An inventory with NO stamp is the state of every composition recorded before this fix, including
// the live #273 case. It must report drift: the single Update that costs is what rewrites an
// inventory frozen for weeks, and after it the stamp is present so this never fires again for that
// composition.
//
// Asserting the opposite — treating the unverifiable case as healthy — would make the fix silent on
// the only population that currently has the bug, which is the failure mode this test exists to
// prevent rather than a style preference.
func TestInventoryStale_UnstampedInventoryIsUnverifiableSoItReportsDrift(t *testing.T) {
	mg := compositionWithInventory([]any{
		managedEntry("secrets", "lab-ha-kubeadm-pki", "krateo-system"),
	}, "")

	reason, err := inventoryStaleReason(mg, "current", &helmconfig.Release{Name: "r"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if reason == "" {
		t.Fatal("an inventory with no digest cannot be shown to match the release and must report " +
			"drift; treating it as healthy leaves every pre-fix composition broken")
	}
	if !strings.Contains(reason, "no digest") {
		t.Errorf("the reason should say the stamp is missing rather than name a digest, got %q", reason)
	}
}

// An ABSENT inventory used to be excluded unconditionally, on the reasoning that it is #248's
// ZeroEvidence and that reporting drift would dispatch an Update for a composition that may not
// have been created yet. #326 split that: the reasoning holds when there is NO RELEASE and is false
// when there is one, and conflating them made the state self-perpetuating — no drift, so no Update,
// and Update is the only writer of status.managed.
//
// Both arms in one test, because the value of either depends entirely on the other being different.
// A test that only asserted the no-release arm would pass against the defect.
func TestInventoryStale_AbsentInventoryDependsOnWhetherAReleaseExists(t *testing.T) {
	mg := compositionWithInventory(nil, "")

	// NO RELEASE: unchanged. Nothing has installed anything, so there is nothing to inventory and
	// an Update here would run against a composition that may genuinely not be created yet.
	reason, err := inventoryStaleReason(mg, "current", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if reason != "" {
		t.Errorf("an absent inventory with NO release is #248's ZeroEvidence, not drift, got %q", reason)
	}

	// A RELEASE EXISTS: drift, so Update rewrites the inventory. This is #326, measured on d4 as
	// heat holding one deployed release and 12 running pods while reporting
	// Ready=Unknown/ZeroEvidence indefinitely — with magnum never emitted, because its only
	// unsatisfied dependency was heat.
	reason, err = inventoryStaleReason(mg, "current", &helmconfig.Release{Name: "r"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if reason == "" {
		t.Error("an absent inventory beside an EXISTING release reported no drift. Nothing else " +
			"writes status.managed: Observe passes recordManaged false precisely so it cannot, so " +
			"this composition reports ZeroEvidence forever and every consumer gating on its " +
			"readiness waits forever with it")
	}
}

// Present-and-empty is a DIFFERENT state — "rendered, found nothing" — and is deliberately NOT
// excluded: it is a recorded inventory like any other and its stamp is checked. Asserted beside the
// absent case because the two are one bit apart in the status and opposite in treatment.
func TestInventoryStale_PresentAndEmptyIsNotTheAbsentCase(t *testing.T) {
	mg := compositionWithInventory([]any{}, "matching")

	// Stamped and matching: no drift, with and without a release.
	for name, rel := range map[string]*helmconfig.Release{
		"no release":       nil,
		"release existing": {Name: "r"},
	} {
		reason, err := inventoryStaleReason(mg, "matching", rel)
		if err != nil {
			t.Fatalf("unexpected error (%s): %v", name, err)
		}
		if reason != "" {
			t.Errorf("a recorded empty inventory whose stamp MATCHES reported drift (%s): %q. "+
				"#326's new arm must not swallow the present-and-empty case, which is an honest "+
				"record of a chart that renders nothing", name, reason)
		}
	}
}

func TestInventoryStale_EmptyInventoryIsRecordedAndStillChecked(t *testing.T) {
	// "rendered, found nothing", stamped against a render that has since changed.
	mg := compositionWithInventory([]any{}, "empty-render")

	reason, err := inventoryStaleReason(mg, "now-renders-something", &helmconfig.Release{Name: "r"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if reason == "" {
		t.Error("managed: [] is a recorded inventory, so a changed render must still report drift")
	}
}

func TestInventoryStale_NilComposition(t *testing.T) {
	if _, err := inventoryStaleReason(nil, "current", &helmconfig.Release{Name: "r"}); err == nil {
		t.Error("a nil composition must error rather than report no drift: 'could not determine' " +
			"must not read as 'nothing to do'")
	}
}

// #1111: a release that renders only hooks has an empty manifest and so an empty digest. Its empty record
// is current; everything one step beside it is not.
func TestInventoryStale_ReleaseWithOnlyHooks(t *testing.T) {
	rel := &helmconfig.Release{Name: "r"}
	unstamped := compositionWithInventory([]any{}, "")
	unstructured.RemoveNestedField(unstamped.Object, "status", "managedDigest")

	for name, tc := range map[string]struct {
		mg    *unstructured.Unstructured
		now   string
		drift bool
	}{
		"nothing recorded, nothing rendered":        {mg: stampedInventory(t, []any{}, ""), now: ""},
		"nothing recorded, the release now renders": {mg: stampedInventory(t, []any{}, ""), now: "renders-something", drift: true},
		"children recorded without a digest": {
			mg: stampedInventory(t, []any{managedEntry("configmaps", "a", "ns")}, ""), now: "", drift: true},
		"no digest recorded at all": {mg: unstamped, now: "", drift: true},
	} {
		reason, err := inventoryStaleReason(tc.mg, tc.now, rel)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if (reason != "") != tc.drift {
			t.Errorf("%s: drift = %t (%q), want %t", name, reason != "", reason, tc.drift)
		}
	}
}

// stampedInventory records the digest even when it is empty, as setStatus does.
func stampedInventory(t *testing.T, entries []any, digest string) *unstructured.Unstructured {
	t.Helper()
	mg := compositionWithInventory(entries, digest)
	if err := unstructured.SetNestedField(mg.Object, digest, "status", "managedDigest"); err != nil {
		t.Fatal(err)
	}
	return mg
}
