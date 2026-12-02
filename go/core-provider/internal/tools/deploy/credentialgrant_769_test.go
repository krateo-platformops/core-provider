package deploy

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	definitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

// #769: revoking a pullSecretRef Secret's cross-namespace opt-in removes the controller's Role and
// RoleBinding on it. Before, a false gate only skipped creating them, so a grant made while the opt-in
// stood outlived it. The Role is named per Kind+version and so is shared by every definition on that
// Kind+version and placement: it is removed only when the live Role grants exactly this definition's Secret
// and no sibling still needs it, and never when that cannot be determined.

func revokeSpec() *definitionsv1alpha1.ChartInfo {
	return &definitionsv1alpha1.ChartInfo{Url: "oci://example/portal", Version: "1.8.127", Credentials: &definitionsv1alpha1.Credentials{
		PullSecretRef: &definitionsv1alpha1.PullSecretReference{Namespace: "creds", Name: "ghcr-pull"}}}
}

func grantsPresent(t *testing.T, dyn *dynamicfake.FakeDynamicClient) (role, binding bool) {
	t.Helper()
	for gvr, out := range map[schema.GroupVersionResource]*bool{roleGVR: &role, roleBindingGVR: &binding} {
		_, err := dyn.Resource(gvr).Namespace("creds").Get(contractCtx(), "portals-v1-8-127-secret", metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		*out = err == nil
	}
	return
}

// deployWith is a real (not dry-run) Deploy, which is the one that writes and deletes. Nothing here runs the
// Deployment's rollout, which a real Deploy then waits for, so the wait is cut short: every write and delete
// under test happens before it. The digest comes from the dry run, which is computed by the same code.
func deployWith(t *testing.T, root string, dyn *dynamicfake.FakeDynamicClient, needed func(context.Context, string, string) (bool, error)) string {
	t.Helper()
	o := contractDeployOptions(root, dyn)
	o.Spec = revokeSpec()
	o.CredentialGrantNeededElsewhere = needed
	dig, err := Deploy(contractCtx(), nil, o)
	if err != nil {
		t.Fatalf("dry-run Deploy: %v", err)
	}
	o.DryRunServer = false
	ctx, cancel := context.WithTimeout(contractCtx(), 300*time.Millisecond)
	defer cancel()
	if _, err := Deploy(ctx, nil, o); err != nil && !strings.Contains(err.Error(), "waiting for deployment") {
		t.Fatalf("Deploy: %v", err)
	}
	return dig
}

func lookupDigest(t *testing.T, root string, dyn *dynamicfake.FakeDynamicClient) string {
	t.Helper()
	o := contractDeployOptions(root, dyn)
	o.Spec = revokeSpec()
	o.CredentialGrantNeededElsewhere = never // production sets it on the options Observe gives both calls
	dig, err := Lookup(contractCtx(), nil, o)
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	return dig
}

func setAnnotation(t *testing.T, dyn *dynamicfake.FakeDynamicClient, ann map[string]any) {
	t.Helper()
	u, err := dyn.Resource(secretGVR).Namespace("creds").Get(contractCtx(), "ghcr-pull", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	md := u.Object["metadata"].(map[string]any)
	if ann == nil {
		delete(md, "annotations")
	} else {
		md["annotations"] = ann
	}
	if _, err := dyn.Resource(secretGVR).Namespace("creds").Update(contractCtx(), u, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func never(context.Context, string, string) (bool, error) { return false, nil }

func TestRevokingTheOptInRemovesTheGrant(t *testing.T) {
	root := mountShipped(t, nil)
	dyn := contractCluster(hubPullSecret("creds", "ghcr-pull", map[string]any{pullsecret.AllowedNamespacesAnnotation: "tenant-a"}))
	granted := deployWith(t, root, dyn, never)
	if role, binding := grantsPresent(t, dyn); !role || !binding {
		t.Fatalf("control: the opted-in grant is not there: role=%v binding=%v", role, binding)
	}
	if got := lookupDigest(t, root, dyn); got != granted {
		t.Fatalf("control: Lookup %s differs from Deploy %s while the opt-in stands", got, granted)
	}

	setAnnotation(t, dyn, nil)
	// The grant still stands, so Lookup must see drift or Observe never runs Update to remove it.
	// What Observe compares it to is the digest of the revoked state (Deploy's dry run), which is also what a
	// status written by a core-provider that never removed the grant holds.
	o := contractDeployOptions(root, dyn)
	o.Spec = revokeSpec()
	want, err := Deploy(contractCtx(), nil, o)
	if err != nil {
		t.Fatal(err)
	}
	if want == granted {
		t.Fatal("control: the revoked state renders the granted digest")
	}
	if stale := lookupDigest(t, root, dyn); stale == want {
		t.Fatal("the revoked grant still stands and Lookup's digest equals the revoked state's: Observe would never run Update to remove it")
	}
	revoked := deployWith(t, root, dyn, never)
	if role, binding := grantsPresent(t, dyn); role || binding {
		t.Fatalf("the opt-in was revoked and the grant survived: role=%v binding=%v", role, binding)
	}
	if got := lookupDigest(t, root, dyn); got != revoked {
		t.Fatalf("after the removal Lookup %s differs from Deploy %s", got, revoked)
	}
}

// A dry run only previews: Observe runs it every pass and must not delete.
func TestADryRunDoesNotRevoke(t *testing.T) {
	root := mountShipped(t, nil)
	dyn := contractCluster(hubPullSecret("creds", "ghcr-pull", map[string]any{pullsecret.AllowedNamespacesAnnotation: "tenant-a"}))
	deployWith(t, root, dyn, never)
	setAnnotation(t, dyn, nil)
	o := contractDeployOptions(root, dyn)
	o.Spec = revokeSpec()
	o.CredentialGrantNeededElsewhere = never
	if _, err := Deploy(contractCtx(), nil, o); err != nil {
		t.Fatal(err)
	}
	if role, binding := grantsPresent(t, dyn); !role || !binding {
		t.Fatalf("a dry-run Deploy removed the grant: role=%v binding=%v", role, binding)
	}
}

// Two definitions share the Role. Revoking for one leaves the grant the other still needs.
func TestRevokingForOneDefinitionKeepsTheGrantASiblingNeeds(t *testing.T) {
	root := mountShipped(t, nil)
	dyn := contractCluster(hubPullSecret("creds", "ghcr-pull", map[string]any{pullsecret.AllowedNamespacesAnnotation: "tenant-a,tenant-b"}))
	deployWith(t, root, dyn, never)

	// tenant-b is the sibling on the same Secret: still allowed.
	siblingNeeds := func(ctx context.Context, _, _ string) (bool, error) {
		return SiblingNeedsCredentialGrant(ctx, dyn, revokeSpec(), "tenant-b", "creds", "ghcr-pull"), nil
	}
	// Revoke tenant-a only (the annotation now lists tenant-b alone).
	setAnnotation(t, dyn, map[string]any{pullsecret.AllowedNamespacesAnnotation: "tenant-b"})
	deployWith(t, root, dyn, siblingNeeds)
	if role, binding := grantsPresent(t, dyn); !role || !binding {
		t.Fatalf("revoking tenant-a removed the grant tenant-b still needs: role=%v binding=%v", role, binding)
	}
	// Control: with the sibling also revoked, the same Deploy removes it.
	setAnnotation(t, dyn, nil)
	deployWith(t, root, dyn, siblingNeeds)
	if role, binding := grantsPresent(t, dyn); role || binding {
		t.Fatalf("control: with no sibling left the grant survived: role=%v binding=%v", role, binding)
	}
}

// A sibling whose Secret cannot be read counts as needing the grant.
func TestASiblingWhoseSecretCannotBeReadStillNeedsTheGrant(t *testing.T) {
	dyn := contractCluster()
	dyn.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver unavailable")
	})
	if !SiblingNeedsCredentialGrant(contractCtx(), dyn, revokeSpec(), "tenant-b", "creds", "ghcr-pull") {
		t.Fatal("an unreadable sibling Secret was treated as not needing the grant")
	}
	// Control: a Secret that is gone is determinately denied, and a different Secret is not this grant.
	gone := contractCluster()
	if SiblingNeedsCredentialGrant(contractCtx(), gone, revokeSpec(), "tenant-b", "creds", "ghcr-pull") {
		t.Fatal("control: a sibling whose Secret is gone was treated as needing the grant")
	}
	if SiblingNeedsCredentialGrant(contractCtx(), dyn, revokeSpec(), "tenant-b", "creds", "other") {
		t.Fatal("control: a sibling naming another Secret was treated as needing this grant")
	}
}

// The Secret cannot be read: this definition's gate is unknown, and an unknown gate removes nothing, even
// when no sibling needs the grant.
func TestAnUnreadableSecretDoesNotRevokeTheGrant(t *testing.T) {
	root := mountShipped(t, nil)
	dyn := contractCluster(hubPullSecret("creds", "ghcr-pull", map[string]any{pullsecret.AllowedNamespacesAnnotation: "tenant-a"}))
	deployWith(t, root, dyn, never)
	dyn.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver unavailable")
	})
	deployWith(t, root, dyn, never)
	if role, binding := grantsPresent(t, dyn); !role || !binding {
		t.Fatalf("a transient failure reading the Secret removed the grant: role=%v binding=%v", role, binding)
	}
}

// Without an answer about siblings (nil, or an error) nothing is deleted: cannot determine is not "no".
func TestNoAnswerAboutSiblingsRevokesNothing(t *testing.T) {
	for name, needed := range map[string]func(context.Context, string, string) (bool, error){
		"nil":   nil,
		"error": func(context.Context, string, string) (bool, error) { return false, errors.New("listing failed") },
	} {
		t.Run(name, func(t *testing.T) {
			root := mountShipped(t, nil)
			dyn := contractCluster(hubPullSecret("creds", "ghcr-pull", map[string]any{pullsecret.AllowedNamespacesAnnotation: "tenant-a"}))
			deployWith(t, root, dyn, never)
			setAnnotation(t, dyn, nil)
			o := contractDeployOptions(root, dyn)
			o.DryRunServer = false
			o.Spec = revokeSpec()
			o.CredentialGrantNeededElsewhere = needed
			ctx, cancel := context.WithTimeout(contractCtx(), 300*time.Millisecond)
			defer cancel()
			_, _ = Deploy(ctx, nil, o)
			if role, binding := grantsPresent(t, dyn); !role || !binding {
				t.Fatalf("the grant was removed without knowing whether a sibling needs it: role=%v binding=%v", role, binding)
			}
		})
	}
}

// A Role of the same name that grants ANOTHER Secret (a sibling with a different reference wrote it last)
// is not this definition's to remove.
func TestRevokingDoesNotRemoveARoleThatGrantsAnotherSecret(t *testing.T) {
	root := mountShipped(t, nil)
	dyn := contractCluster(hubPullSecret("creds", "ghcr-pull", nil))
	foreign := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role",
		"metadata": map[string]any{"namespace": "creds", "name": "portals-v1-8-127-secret"},
		"rules": []any{map[string]any{"apiGroups": []any{""}, "resources": []any{"secrets"},
			"verbs": []any{"get"}, "resourceNames": []any{"someone-elses"}}},
	}}
	if _, err := dyn.Resource(roleGVR).Namespace("creds").Create(contractCtx(), foreign, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	deployWith(t, root, dyn, never) // this definition is denied (no annotation) and no sibling needs a grant
	if role, _ := grantsPresent(t, dyn); !role {
		t.Fatal("a Role granting another Secret was removed")
	}
}

// A sibling list that fails skips ONLY the revoke: Deploy and Lookup carry on, and the grant stays for the
// next reconcile to retry. Before, the error aborted every Deploy and Observe of the definition.
func TestAFailedSiblingListSkipsTheRevokeAndDeployContinues(t *testing.T) {
	root := mountShipped(t, nil)
	dyn := contractCluster(hubPullSecret("creds", "ghcr-pull", map[string]any{pullsecret.AllowedNamespacesAnnotation: "tenant-a"}))
	deployWith(t, root, dyn, never)
	setAnnotation(t, dyn, nil)
	failing := func(context.Context, string, string) (bool, error) { return false, errors.New("listing failed") }

	o := contractDeployOptions(root, dyn)
	o.Spec = revokeSpec()
	o.CredentialGrantNeededElsewhere = failing
	if _, err := Deploy(contractCtx(), nil, o); err != nil {
		t.Fatalf("a failed sibling list aborted the dry-run Deploy: %v", err)
	}
	if _, err := Lookup(contractCtx(), nil, o); err != nil {
		t.Fatalf("a failed sibling list aborted Lookup: %v", err)
	}
	o.DryRunServer = false
	ctx, cancel := context.WithTimeout(contractCtx(), 300*time.Millisecond)
	defer cancel()
	// The rollout wait is all that may fail here (nothing runs it); everything before it must succeed.
	if _, err := Deploy(ctx, nil, o); err != nil && !strings.Contains(err.Error(), "waiting for deployment") {
		t.Fatalf("a failed sibling list aborted Deploy: %v", err)
	}
	if role, binding := grantsPresent(t, dyn); !role || !binding {
		t.Fatalf("the grant was removed although the sibling list failed: role=%v binding=%v", role, binding)
	}
}
