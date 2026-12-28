package deploy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

// #764: a remote definition's pullSecretRef Secret is projected to the target as is, labelled with its
// users (one label each), removed with its last user, and never when the pull would refuse it.

// The fixture is built from readable parts at test time: no credential-shaped literal sits in the source.
var (
	dockerCfgB64 = dockerConfigFor("registry.example", "fixture-user", "fixture-pass")
	plantedTok   = "planted-" + strings.Repeat("x", 12)
)

// dockerConfigFor is the base64 of a dockerconfigjson holding one auth entry for host.
func dockerConfigFor(host, user, pass string) string {
	raw, _ := json.Marshal(map[string]any{"auths": map[string]any{host: map[string]any{
		"auth": base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))}}})
	return base64.StdEncoding.EncodeToString(raw)
}

func pullChartFor(ns, name string) *compositiondefinitionsv1alpha1.ChartInfo {
	return &compositiondefinitionsv1alpha1.ChartInfo{
		Url: "oci://registry.example/charts/app", Version: "1.0.0",
		Credentials: &compositiondefinitionsv1alpha1.Credentials{
			PullSecretRef: &compositiondefinitionsv1alpha1.PullSecretReference{Namespace: ns, Name: name},
		},
	}
}

func hubPullSecret(ns, name string, annotations map[string]any) *unstructured.Unstructured {
	md := map[string]any{"namespace": ns, "name": name}
	if annotations != nil {
		md["annotations"] = annotations
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret", "metadata": md, "type": "kubernetes.io/dockerconfigjson",
		"data": map[string]any{".dockerconfigjson": dockerCfgB64, "extra": b64Other},
	}}
}

func pullShadow(cdNS, cdName, secNS, secName string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "core.krateo.io/v1alpha1", "kind": "CompositionDefinition",
		"metadata": map[string]any{"namespace": cdNS, "name": cdName},
		"spec": map[string]any{"chart": map[string]any{"credentials": map[string]any{
			"pullSecretRef": map[string]any{"namespace": secNS, "name": secName}}}},
	}}
}

func forLabelsOf(u *unstructured.Unstructured) map[string]string {
	return forLabels(u.GetLabels())
}

func project(t *testing.T, hub, spoke *dynamicfake.FakeDynamicClient, cdNS, cdName, secNS, secName string) error {
	t.Helper()
	return ProjectPullSecret(context.Background(), hub, spoke, cdNS, cdName, pullChartFor(secNS, secName))
}

// Requirement 9: copied with its type, labelled with its source and its user, the allowed
// namespaces annotation carried so the cdc on the target applies the same opt-in.
func TestProjectPullSecret_CopiesTypeAndLabels(t *testing.T) {
	hub := credFake(hubPullSecret("kube-system", "ghcr-pull", map[string]any{pullsecret.AllowedNamespacesAnnotation: "team"}))
	spoke := credFake()
	if err := project(t, hub, spoke, "team", "app", "kube-system", "ghcr-pull"); err != nil {
		t.Fatal(err)
	}
	got, ok := func() (*unstructured.Unstructured, bool) {
		u, err := spoke.Resource(secretGVR).Namespace("kube-system").Get(context.Background(), "ghcr-pull", metav1.GetOptions{})
		return u, err == nil
	}()
	if !ok {
		t.Fatal("no copy on the spoke")
	}
	if typ, _, _ := unstructured.NestedString(got.Object, "type"); typ != "kubernetes.io/dockerconfigjson" {
		t.Fatalf("type = %q: the copy must keep the Secret's type", typ)
	}
	data, _, _ := unstructured.NestedMap(got.Object, "data")
	// The one registry in this Secret serves the chart, so its document is carried over unchanged; the
	// Secret's other keys do not travel (a Secret with several registries is TestProjectPullSecret_
	// OnlyTheMatchedRegistryTravels_764).
	if len(data) != 1 || data[".dockerconfigjson"] == "" {
		t.Fatalf("data keys = %v, want only .dockerconfigjson", data)
	}
	l := got.GetLabels()
	if l[ProjectedByLabel] != ProjectedByValue || l[ProjectedFromLabel] != "kube-system.ghcr-pull" {
		t.Fatalf("labels = %v", l)
	}
	k, v := projectedForLabel("team", "app")
	if l[k] != v || v != "team.app" {
		t.Fatalf("per-definition label %s=%q missing: %v", k, l[k], l)
	}
	if got.GetAnnotations()[pullsecret.AllowedNamespacesAnnotation] != "team" {
		t.Fatalf("annotations = %v", got.GetAnnotations())
	}
	if _, err := spoke.Resource(namespaceGVR).Get(context.Background(), "kube-system", metav1.GetOptions{}); err != nil {
		t.Fatalf("namespace not ensured: %v", err)
	}
}

// One label PER definition, never a list in one value: A and B each add only their own, neither
// rewrites the other's, and re-projecting without a change writes nothing.
func TestProjectPullSecret_OneLabelPerDefinitionAndNoFlapping(t *testing.T) {
	hub := credFake(hubPullSecret("team", "pull", nil))
	spoke := credFake()
	for _, cd := range []string{"a", "b"} {
		if err := project(t, hub, spoke, "team", cd, "team", "pull"); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := spoke.Resource(secretGVR).Namespace("team").Get(context.Background(), "pull", metav1.GetOptions{})
	fl := forLabelsOf(got)
	if len(fl) != 2 {
		t.Fatalf("per-definition labels = %v, want one each for a and b", fl)
	}
	vals := map[string]bool{}
	for _, v := range fl {
		vals[v] = true
	}
	if !vals["team.a"] || !vals["team.b"] {
		t.Fatalf("label values = %v", fl)
	}
	before := countSecretWrites(spoke)
	for _, cd := range []string{"a", "b", "a"} {
		if err := project(t, hub, spoke, "team", cd, "team", "pull"); err != nil {
			t.Fatal(err)
		}
	}
	if after := countSecretWrites(spoke); after != before {
		t.Fatalf("an unchanged re-projection wrote %d times (flapping)", after-before)
	}
}

// Ref-counted removal: the copy goes with its LAST user, and a shadow definition on the target that
// still names it keeps it even when its label was lost.
func TestDeleteProjectedPullSecret_RefCounted(t *testing.T) {
	hub := credFake(hubPullSecret("team", "pull", nil))
	spoke := credFake()
	ctx := context.Background()
	for _, cd := range []string{"a", "b"} {
		if err := project(t, hub, spoke, "team", cd, "team", "pull"); err != nil {
			t.Fatal(err)
		}
	}
	exists := func() bool {
		_, err := spoke.Resource(secretGVR).Namespace("team").Get(ctx, "pull", metav1.GetOptions{})
		return err == nil
	}
	if err := DeleteProjectedPullSecret(ctx, spoke, "team", "a", pullChartFor("team", "pull")); err != nil {
		t.Fatal(err)
	}
	if !exists() {
		t.Fatal("the copy was deleted while b still uses it")
	}
	got, _ := spoke.Resource(secretGVR).Namespace("team").Get(ctx, "pull", metav1.GetOptions{})
	if fl := forLabelsOf(got); len(fl) != 1 {
		t.Fatalf("labels after a left = %v, want only b's", fl)
	}
	if err := DeleteProjectedPullSecret(ctx, spoke, "team", "b", pullChartFor("team", "pull")); err != nil {
		t.Fatal(err)
	}
	if exists() {
		t.Fatal("the copy outlived its last user")
	}

	// A shadow naming it keeps the copy although no per-definition label is left.
	spoke2 := credFake(pullShadow("team", "c", "team", "pull"))
	if err := project(t, hub, spoke2, "team", "a", "team", "pull"); err != nil {
		t.Fatal(err)
	}
	if err := DeleteProjectedPullSecret(ctx, spoke2, "team", "a", pullChartFor("team", "pull")); err != nil {
		t.Fatal(err)
	}
	if _, err := spoke2.Resource(secretGVR).Namespace("team").Get(ctx, "pull", metav1.GetOptions{}); err != nil {
		t.Fatal("the copy was deleted while a shadow definition still names it")
	}
}

// An unreachable target is an ERROR on removal, never a quiet success: the teardown stays pending and is
// retried. Nothing is deleted on a failed read.
func TestDeleteProjectedPullSecret_UnreachableTargetIsAnErrorNotADrop(t *testing.T) {
	hub := credFake(hubPullSecret("team", "pull", nil))
	spoke := credFake()
	if err := project(t, hub, spoke, "team", "a", "team", "pull"); err != nil {
		t.Fatal(err)
	}
	down := errors.New("dial tcp 10.0.0.1:443: i/o timeout")
	spoke.PrependReactor("*", "*", func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, down })
	err := DeleteProjectedPullSecret(context.Background(), spoke, "team", "a", pullChartFor("team", "pull"))
	if err == nil || !strings.Contains(err.Error(), "i/o timeout") {
		t.Fatalf("an unreachable target must fail the removal (so it is retried): %v", err)
	}
	for _, a := range spoke.Actions() {
		if a.GetVerb() == "delete" {
			t.Fatal("a delete was sent to an unreachable target")
		}
	}
}

// The operator's own Secret on the target (no projected-by label) is never overwritten or deleted.
func TestProjectPullSecret_OperatorsOwnSecretIsLeftAlone(t *testing.T) {
	hub := credFake(hubPullSecret("team", "pull", nil))
	own := hubPullSecret("team", "pull", nil)
	own.Object["data"] = map[string]any{".dockerconfigjson": b64Other}
	spoke := credFake(own)
	if err := project(t, hub, spoke, "team", "a", "team", "pull"); err != nil {
		t.Fatal(err)
	}
	if err := DeleteProjectedPullSecret(context.Background(), spoke, "team", "a", pullChartFor("team", "pull")); err != nil {
		t.Fatal(err)
	}
	got, err := spoke.Resource(secretGVR).Namespace("team").Get(context.Background(), "pull", metav1.GetOptions{})
	if err != nil {
		t.Fatal("the operator's Secret was deleted")
	}
	if d, _, _ := unstructured.NestedMap(got.Object, "data"); d[".dockerconfigjson"] != b64Other {
		t.Fatal("the operator's Secret was overwritten")
	}
}

// Requirement 8 on the projection: a Secret in another namespace is not copied unless it lists the
// definition's namespace, so a Secret the pull would refuse never travels either. A Secret that is not
// a dockerconfigjson one is refused as well. Nothing reaches the target in either case.
func TestProjectPullSecret_RefusesWhatThePullRefuses(t *testing.T) {
	spoke := credFake()
	if err := project(t, credFake(hubPullSecret("kube-system", "pull", nil)), spoke, "team", "a", "kube-system", "pull"); err == nil ||
		!strings.Contains(err.Error(), pullsecret.AllowedNamespacesAnnotation) {
		t.Fatalf("cross-namespace without opt-in: %v", err)
	}
	if err := project(t, credFake(hubPullSecret("kube-system", "pull", map[string]any{pullsecret.AllowedNamespacesAnnotation: "other"})), spoke, "team", "a", "kube-system", "pull"); err == nil {
		t.Fatal("a Secret listing another namespace was projected")
	}
	opaque := hubPullSecret("team", "pull", nil)
	opaque.Object["type"] = "Opaque"
	if err := project(t, credFake(opaque), spoke, "team", "a", "team", "pull"); err == nil {
		t.Fatal("a non-dockerconfigjson Secret was projected")
	}
	for _, a := range spoke.Actions() {
		if a.GetVerb() == "create" || a.GetVerb() == "update" {
			t.Fatalf("a refused projection still wrote to the target: %s %s", a.GetVerb(), a.GetResource().Resource)
		}
	}
	// Same-namespace works with no annotation; the opt-in works when it lists the namespace.
	if err := project(t, credFake(hubPullSecret("team", "pull", nil)), credFake(), "team", "a", "team", "pull"); err != nil {
		t.Fatal(err)
	}
	if err := project(t, credFake(hubPullSecret("kube-system", "pull", map[string]any{pullsecret.AllowedNamespacesAnnotation: "x, team"})), credFake(), "team", "a", "kube-system", "pull"); err != nil {
		t.Fatal(err)
	}
}

// A passwordRef projection and a pullSecretRef projection of the SAME Secret conflict: named, never
// overwritten.
func TestProjectPullSecret_ConflictWithAPasswordRefCopyIsNamed(t *testing.T) {
	spoke := credFake(secretObj("team", "pull", map[string]any{ProjectedByLabel: ProjectedByValue}, map[string]any{"token": b64Secret}))
	err := project(t, credFake(hubPullSecret("team", "pull", nil)), spoke, "team", "a", "team", "pull")
	if err == nil || !strings.Contains(err.Error(), "one form per Secret") {
		t.Fatalf("err = %v", err)
	}
}

// A definition that changes its reference stops holding the old copy.
func TestProjectPullSecret_ChangedReferenceReleasesTheOldCopy(t *testing.T) {
	hub := credFake(hubPullSecret("team", "old", nil), hubPullSecret("team", "new", nil))
	spoke := credFake()
	if err := project(t, hub, spoke, "team", "a", "team", "old"); err != nil {
		t.Fatal(err)
	}
	if err := project(t, hub, spoke, "team", "a", "team", "new"); err != nil {
		t.Fatal(err)
	}
	if _, err := spoke.Resource(secretGVR).Namespace("team").Get(context.Background(), "old", metav1.GetOptions{}); err == nil {
		t.Fatal("the old copy outlived the only definition that used it")
	}
	if _, err := spoke.Resource(secretGVR).Namespace("team").Get(context.Background(), "new", metav1.GetOptions{}); err != nil {
		t.Fatal("the new copy is missing")
	}
	// And a definition that drops pullSecretRef altogether releases it too.
	if err := ProjectPullSecret(context.Background(), hub, spoke, "team", "a", &compositiondefinitionsv1alpha1.ChartInfo{Url: "oci://x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := spoke.Resource(secretGVR).Namespace("team").Get(context.Background(), "new", metav1.GetOptions{}); err == nil {
		t.Fatal("a definition with no pullSecretRef still holds a copy")
	}
}

// The passwordRef projection of #761 must not trip over a definition that uses pullSecretRef (its
// passwordRef is nil).
func TestProjectChartCredential_IgnoresAPullSecretRefDefinition(t *testing.T) {
	spoke := credFake()
	if err := ProjectChartCredential(context.Background(), credFake(), spoke, "team", "a", pullChartFor("team", "pull")); err != nil {
		t.Fatal(err)
	}
	if err := DeleteProjectedChartCredential(context.Background(), spoke, "team", "a", pullChartFor("team", "pull")); err != nil {
		t.Fatal(err)
	}
	if len(spoke.Actions()) != 0 {
		t.Fatalf("the passwordRef steps touched the target for a pullSecretRef definition: %v", spoke.Actions())
	}
}

// ListProjectedCopies names every copy with its users, whichever form put it there, and fails (never
// answers "none") when it cannot read.
func TestListProjectedCopies(t *testing.T) {
	hub := credFake(hubPullSecret("team", "pull", nil))
	spoke := credFake(
		secretObj("creds", "chart-pw", map[string]any{ProjectedByLabel: ProjectedByValue}, map[string]any{"token": b64Secret}),
		secretObj("creds", "operators", nil, map[string]any{"token": b64Secret}),
		shadowCD("team", "legacy", "creds", "chart-pw"),
	)
	if err := project(t, hub, spoke, "team", "app", "team", "pull"); err != nil {
		t.Fatal(err)
	}
	copies, err := ListProjectedCopies(context.Background(), spoke)
	if err != nil {
		t.Fatal(err)
	}
	if len(copies) != 2 {
		t.Fatalf("copies = %v, want the pull secret and the passwordRef one (not the operator's)", copies)
	}
	if got := copies[0].String(); got != "creds/chart-pw (used by team.legacy)" {
		t.Errorf("copies[0] = %q", got)
	}
	if got := copies[1].String(); got != "team/pull (used by team.app)" {
		t.Errorf("copies[1] = %q", got)
	}

	spoke.PrependReactor("list", "secrets", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection refused")
	})
	if c, err := ListProjectedCopies(context.Background(), spoke); err == nil {
		t.Fatalf("an unreadable target answered %v instead of failing", c)
	}
}
