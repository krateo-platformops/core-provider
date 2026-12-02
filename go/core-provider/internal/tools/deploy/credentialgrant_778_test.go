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

// #778: a definition that drops spec.chart.credentials, or points it at another Secret or namespace, no
// longer names the credential namespace its grant was made in, so #777's revoke (which starts from the
// spec) never reaches it. Each grant is marked with the definitions that reference it; a reconcile finds
// the grants marked for this definition that its spec no longer names.

const grantRole = "portals-v1-8-127-secret"

type neededFn = func(context.Context, string, string) (bool, error)

func specFor(ns, name string) *definitionsv1alpha1.ChartInfo {
	if name == "" {
		return &definitionsv1alpha1.ChartInfo{Url: "oci://example/portal", Version: "1.8.127"}
	}
	return &definitionsv1alpha1.ChartInfo{Url: "oci://example/portal", Version: "1.8.127", Credentials: &definitionsv1alpha1.Credentials{
		PullSecretRef: &definitionsv1alpha1.PullSecretReference{Namespace: ns, Name: name}}}
}

func optedIn(ns, name string) runtime.Object {
	return hubPullSecret(ns, name, map[string]any{pullsecret.AllowedNamespacesAnnotation: "tenant-a"})
}

func opts778(root string, dyn *dynamicfake.FakeDynamicClient, spec *definitionsv1alpha1.ChartInfo, def string, needed neededFn) DeployOptions {
	o := contractDeployOptions(root, dyn)
	o.Spec = spec
	o.DefinitionName = def
	o.CredentialGrantNeededElsewhere = needed
	return o
}

// deploy778 is a real Deploy (the rollout wait is cut short: every write under test precedes it).
func deploy778(t *testing.T, root string, dyn *dynamicfake.FakeDynamicClient, spec *definitionsv1alpha1.ChartInfo, def string, needed neededFn) {
	t.Helper()
	o := opts778(root, dyn, spec, def, needed)
	o.DryRunServer = false
	ctx, cancel := context.WithTimeout(contractCtx(), 300*time.Millisecond)
	defer cancel()
	if _, err := Deploy(ctx, nil, o); err != nil && !strings.Contains(err.Error(), "waiting for deployment") {
		t.Fatalf("Deploy: %v", err)
	}
}

func grantIn(t *testing.T, dyn *dynamicfake.FakeDynamicClient, ns string) (role, binding bool) {
	t.Helper()
	_, err := dyn.Resource(roleGVR).Namespace(ns).Get(contractCtx(), grantRole, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	role = err == nil
	_, err = dyn.Resource(roleBindingGVR).Namespace(ns).Get(contractCtx(), grantRole, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return role, err == nil
}

func markersOn(t *testing.T, dyn *dynamicfake.FakeDynamicClient, ns string) []string {
	t.Helper()
	u, err := dyn.Resource(roleGVR).Namespace(ns).Get(contractCtx(), grantRole, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return markerKeys(u.GetLabels())
}

func wantGrant(t *testing.T, dyn *dynamicfake.FakeDynamicClient, ns string, want bool, why string) {
	t.Helper()
	if role, binding := grantIn(t, dyn, ns); role != want || binding != want {
		t.Fatalf("%s: grant in %s: role=%v binding=%v, want both %v", why, ns, role, binding, want)
	}
}

func markedFixture(t *testing.T, objs ...runtime.Object) (string, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	root := mountShipped(t, nil)
	dyn := contractCluster(append([]runtime.Object{optedIn("creds", "ghcr-pull")}, objs...)...)
	deploy778(t, root, dyn, specFor("creds", "ghcr-pull"), "cd-a", never)
	wantGrant(t, dyn, "creds", true, "control: the opted-in grant")
	if got := markersOn(t, dyn, "creds"); len(got) != 1 {
		t.Fatalf("control: Deploy left %d markers on the grant, want 1", len(got))
	}
	return root, dyn
}

func TestDroppingTheCredentialsBlockRemovesTheOldGrant(t *testing.T) {
	root, dyn := markedFixture(t)
	// Lookup must see the dropped grant as drift: the spec has no credential, so what it compares with is the
	// digest of a definition that never had one.
	lo := opts778(root, dyn, specFor("", ""), "cd-a", never)
	want, err := Deploy(contractCtx(), nil, lo)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := Lookup(contractCtx(), nil, lo); err != nil || got == want {
		t.Fatalf("Lookup does not see the dropped grant as drift (err=%v, digest equals the no-credential state: %v): Observe would never run Update", err, got == want)
	}
	deploy778(t, root, dyn, specFor("", ""), "cd-a", never)
	wantGrant(t, dyn, "creds", false, "the definition dropped spec.chart.credentials")
	if got, err := Lookup(contractCtx(), nil, lo); err != nil || got != want {
		t.Fatalf("after the removal Lookup %s (err=%v) differs from Deploy %s", got, err, want)
	}
}

func TestChangingTheSecretNamespaceRemovesTheOldNamespacesGrant(t *testing.T) {
	root, dyn := markedFixture(t, optedIn("creds2", "ghcr-pull"))
	deploy778(t, root, dyn, specFor("creds2", "ghcr-pull"), "cd-a", never)
	wantGrant(t, dyn, "creds", false, "the Secret moved to creds2")
	wantGrant(t, dyn, "creds2", true, "the new namespace's grant")
	if got := markersOn(t, dyn, "creds2"); len(got) != 1 {
		t.Fatalf("the new grant carries %d markers, want 1", len(got))
	}
}

// Another Secret in the same namespace is the same Role object: the apply replaces what it grants, and
// the marker follows.
func TestChangingTheSecretNameReplacesTheGrantAndKeepsItMarked(t *testing.T) {
	root, dyn := markedFixture(t, optedIn("creds", "other-pull"))
	deploy778(t, root, dyn, specFor("creds", "other-pull"), "cd-a", never)
	u, err := dyn.Resource(roleGVR).Namespace("creds").Get(contractCtx(), grantRole, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, r := range u.Object["rules"].([]any) {
		for _, n := range r.(map[string]any)["resourceNames"].([]any) {
			names = append(names, n.(string))
		}
	}
	if len(names) != 1 || names[0] != "other-pull" {
		t.Fatalf("the grant still names %v, want [other-pull]", names)
	}
	if got := markersOn(t, dyn, "creds"); len(got) != 1 {
		t.Fatalf("the replaced grant carries %d markers, want 1", len(got))
	}
}

// A sibling that still names the old Secret keeps the grant; only this definition's marker comes off.
func TestASiblingStillNeedingTheOldSecretKeepsTheGrantAndOnlyTheMarkerGoes(t *testing.T) {
	root, dyn := markedFixture(t)
	var asked [][2]string
	siblingNeeds := func(_ context.Context, ns, name string) (bool, error) {
		asked = append(asked, [2]string{ns, name})
		return true, nil
	}
	deploy778(t, root, dyn, specFor("", ""), "cd-a", siblingNeeds)
	wantGrant(t, dyn, "creds", true, "a sibling still needs the Secret")
	if len(asked) == 0 || asked[0] != [2]string{"creds", "ghcr-pull"} {
		t.Fatalf("the sibling answer was asked about %v, want the dropped Secret creds/ghcr-pull", asked)
	}
	if got := markersOn(t, dyn, "creds"); len(got) != 0 {
		t.Fatalf("this definition's marker was not dropped: %v", got)
	}
	// Control: the grant is now unmarked, so it is nobody's to delete here until a definition marks it again.
	deploy778(t, root, dyn, specFor("", ""), "cd-a", never)
	wantGrant(t, dyn, "creds", true, "control: an unmarked grant")
}

// A second definition's marker on the Role is a reference: the revoke drops this one's marker and
// deletes nothing, without needing the sibling answer.
func TestAnotherDefinitionsMarkerKeepsTheGrant(t *testing.T) {
	root, dyn := markedFixture(t)
	deploy778(t, root, dyn, specFor("creds", "ghcr-pull"), "cd-b", never) // cd-b is in tenant-a too, marks the same Role
	if got := markersOn(t, dyn, "creds"); len(got) != 2 {
		t.Fatalf("control: two definitions marked the Role, found %d markers", len(got))
	}
	failing := func(context.Context, string, string) (bool, error) { return false, errors.New("must not be asked") }
	deploy778(t, root, dyn, specFor("", ""), "cd-a", failing)
	wantGrant(t, dyn, "creds", true, "cd-b still references the grant")
	got := markersOn(t, dyn, "creds")
	bKey, _, _ := credentialGrantMarker("tenant-a", "cd-b")
	if len(got) != 1 || got[0] != bKey {
		t.Fatalf("markers after cd-a dropped its reference: %v, want only cd-b's", got)
	}
	// Control: cd-b dropping too removes it.
	deploy778(t, root, dyn, specFor("", ""), "cd-b", never)
	wantGrant(t, dyn, "creds", false, "control: the last reference was dropped")
}

// A grant made before this change carries no marker: it is left alone, and the definition's next Deploy
// that still names it marks it, after which dropping the credential removes it.
func TestAnUnmarkedLegacyGrantIsNotDeletedUntilItsDefinitionMarksIt(t *testing.T) {
	legacy := func(t *testing.T) (string, *dynamicfake.FakeDynamicClient) {
		root := mountShipped(t, nil)
		dyn := contractCluster(optedIn("creds", "ghcr-pull"))
		deploy778(t, root, dyn, specFor("creds", "ghcr-pull"), "", never) // what a core-provider before the marker wrote
		if got := markersOn(t, dyn, "creds"); len(got) != 0 {
			t.Fatalf("control: the legacy grant carries markers %v", got)
		}
		return root, dyn
	}
	// Lookup sees the unmarked grant as drift, so the next Observe runs the Update that marks it.
	root, dyn := legacy(t)
	lo := opts778(root, dyn, specFor("creds", "ghcr-pull"), "cd-a", never)
	unmarked, err := Lookup(contractCtx(), nil, lo)
	if err != nil {
		t.Fatal(err)
	}
	deploy778(t, root, dyn, specFor("creds", "ghcr-pull"), "cd-a", never) // the reconcile that marks it
	if got := markersOn(t, dyn, "creds"); len(got) != 1 {
		t.Fatalf("Deploy did not mark the grant it confirmed: %v", got)
	}
	if marked, err := Lookup(contractCtx(), nil, lo); err != nil || marked == unmarked {
		t.Fatalf("Lookup does not tell an unmarked grant from a marked one (err=%v): Observe would never run the Update that marks it", err)
	}
	deploy778(t, root, dyn, specFor("", ""), "cd-a", never)
	wantGrant(t, dyn, "creds", false, "marked, then dropped")

	// Dropped BEFORE the grant was marked: not guessed at.
	root, dyn = legacy(t)
	deploy778(t, root, dyn, specFor("", ""), "cd-a", never)
	wantGrant(t, dyn, "creds", true, "an unmarked grant is not guessed at")
}

// Cannot determine deletes nothing: a failing or missing sibling answer, an unlistable Role set.
func TestAnUndeterminedDroppedGrantIsKept(t *testing.T) {
	for name, tc := range map[string]struct {
		needed neededFn
		list   bool
	}{
		"sibling answer errors": {needed: func(context.Context, string, string) (bool, error) { return false, errors.New("listing failed") }},
		"no sibling answer":     {needed: nil},
		"role list errors":      {needed: never, list: true},
	} {
		t.Run(name, func(t *testing.T) {
			root, dyn := markedFixture(t)
			if tc.list {
				dyn.PrependReactor("list", "roles", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("apiserver unavailable")
				})
			}
			deploy778(t, root, dyn, specFor("", ""), "cd-a", tc.needed)
			wantGrant(t, dyn, "creds", true, name)
			if got := markersOn(t, dyn, "creds"); len(got) != 1 {
				t.Fatalf("%s: the marker was dropped without an answer: %v", name, got)
			}
		})
	}
}

// A dry run (Observe runs one every pass) only previews.
func TestADryRunDoesNotRevokeADroppedGrant(t *testing.T) {
	root, dyn := markedFixture(t)
	if _, err := Deploy(contractCtx(), nil, opts778(root, dyn, specFor("", ""), "cd-a", never)); err != nil {
		t.Fatal(err)
	}
	wantGrant(t, dyn, "creds", true, "a dry run")
}

// A definition deleted (or retired) while the Role stays for others takes its own marker off, so a marker of
// a definition that no longer exists never keeps a grant alive.
func TestUndeployKeepingTheSharedGrantDropsOnlyThisDefinitionsMarker(t *testing.T) {
	root, dyn := markedFixture(t)
	deploy778(t, root, dyn, specFor("creds", "ghcr-pull"), "cd-b", never)
	u := contractUndeployOptions(root, dyn)
	u.Spec = specFor("creds", "ghcr-pull")
	u.DefinitionName = "cd-a"
	u.KeepShared = true
	if err := Undeploy(contractCtx(), nil, u); err != nil {
		t.Fatalf("Undeploy: %v", err)
	}
	wantGrant(t, dyn, "creds", true, "the Role is shared and kept")
	bKey, _, _ := credentialGrantMarker("tenant-a", "cd-b")
	if got := markersOn(t, dyn, "creds"); len(got) != 1 || got[0] != bKey {
		t.Fatalf("markers after cd-a was undeployed: %v, want only cd-b's", got)
	}
}

// Two definitions marking one Role: a sibling's marker written between this definition's read and its
// Update (the write answers 409) is carried by the retry, which re-reads. A write that took its markers from
// an earlier read, or that replaced them blind, would erase it.
func TestAConcurrentSiblingMarkerSurvivesTheConflictedWrite(t *testing.T) {
	root, dyn := markedFixture(t)
	cKey, cVal, cID := credentialGrantMarker("tenant-a", "cd-c")
	conflicts := 0
	dyn.PrependReactor("update", "roles", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if conflicts > 0 {
			return false, nil, nil
		}
		conflicts++
		// cd-c marks the Role after cd-b read it, so cd-b's resourceVersion is stale.
		cur, err := dyn.Tracker().Get(roleGVR, "creds", grantRole)
		if err != nil {
			t.Fatal(err)
		}
		u := cur.(*unstructured.Unstructured).DeepCopy()
		l, an := u.GetLabels(), u.GetAnnotations()
		l[cKey], an[cKey] = cVal, cID
		u.SetLabels(l)
		u.SetAnnotations(an)
		if err := dyn.Tracker().Update(roleGVR, u, "creds"); err != nil {
			t.Fatal(err)
		}
		return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "rbac.authorization.k8s.io", Resource: "roles"}, grantRole, errors.New("the object has been modified"))
	})
	deploy778(t, root, dyn, specFor("creds", "ghcr-pull"), "cd-b", never)
	if conflicts != 1 {
		t.Fatalf("control: the conflict was injected %d times, want 1", conflicts)
	}
	got := map[string]bool{}
	for _, k := range markersOn(t, dyn, "creds") {
		got[k] = true
	}
	aKey, _, _ := credentialGrantMarker("tenant-a", "cd-a")
	bKey, _, _ := credentialGrantMarker("tenant-a", "cd-b")
	for name, k := range map[string]string{"cd-a (before)": aKey, "cd-b (the writer)": bKey, "cd-c (concurrent)": cKey} {
		if !got[k] {
			t.Errorf("the marker of %s is missing after the conflicted write: %v", name, markersOn(t, dyn, "creds"))
		}
	}
}

// A grant marked by a sibling after the plan read it is not deleted by that plan (the delete carries the
// version the plan read).
func TestADeleteDoesNotRemoveAGrantASiblingMarkedAfterThePlan(t *testing.T) {
	root, dyn := markedFixture(t)
	sawPrecondition := false
	dyn.PrependReactor("delete", "roles", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if del, ok := a.(k8stesting.DeleteActionImpl); ok {
			pre := del.GetDeleteOptions().Preconditions
			sawPrecondition = pre != nil && pre.ResourceVersion != nil
		}
		return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "rbac.authorization.k8s.io", Resource: "roles"}, grantRole, errors.New("precondition failed"))
	})
	o := opts778(root, dyn, specFor("", ""), "cd-a", never)
	o.DryRunServer = false
	ctx, cancel := context.WithTimeout(contractCtx(), 300*time.Millisecond)
	defer cancel()
	if _, err := Deploy(ctx, nil, o); err == nil || strings.Contains(err.Error(), "waiting for deployment") {
		t.Fatalf("a refused delete should fail the Deploy so the next reconcile re-plans, got %v", err)
	}
	if !sawPrecondition {
		t.Fatal("the Role delete carries no resourceVersion precondition")
	}
	wantGrant(t, dyn, "creds", true, "the delete was refused")
}

// A failing Role list or sibling answer is told to the caller, which turns it into a Warning Event.
func TestADeferredCleanupIsReported(t *testing.T) {
	for name, tc := range map[string]struct {
		needed neededFn
		list   bool
		step   string
	}{
		"role list errors":      {needed: never, list: true, step: "listing the Roles"},
		"sibling answer errors": {needed: func(context.Context, string, string) (bool, error) { return false, errors.New("listing failed") }, step: "asking whether another definition needs"},
	} {
		t.Run(name, func(t *testing.T) {
			root, dyn := markedFixture(t)
			if tc.list {
				dyn.PrependReactor("list", "roles", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("apiserver unavailable")
				})
			}
			var steps []string
			o := opts778(root, dyn, specFor("", ""), "cd-a", tc.needed)
			o.CredentialGrantCleanupDeferred = func(step string, err error) { steps = append(steps, step+": "+err.Error()) }
			// Lookup plans the sweep on every Observe pass, so a persistent failure is reported there too.
			if _, err := Lookup(contractCtx(), nil, o); err != nil {
				t.Fatal(err)
			}
			if len(steps) == 0 || !strings.Contains(steps[0], tc.step) {
				t.Fatalf("the deferred cleanup was not reported (got %v), want a step containing %q", steps, tc.step)
			}
		})
	}
}
