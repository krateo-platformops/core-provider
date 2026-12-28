package deploy

import (
	"context"
	"errors"
	"strings"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

func credChart(ns, name, key string) *compositiondefinitionsv1alpha1.ChartInfo {
	return &compositiondefinitionsv1alpha1.ChartInfo{
		Url: "oci://registry.example/charts/app", Version: "1.0.0",
		Credentials: &compositiondefinitionsv1alpha1.Credentials{
			Username:    "u",
			PasswordRef: &rtv1.SecretKeySelector{Namespace: ns, Name: name, Key: key},
		},
	}
}

func secretObj(ns, name string, labels map[string]any, data map[string]any) *unstructured.Unstructured {
	md := map[string]any{"namespace": ns, "name": name}
	if labels != nil {
		md["labels"] = labels
	}
	// data is base64 on the wire; the fake never decodes, so the values below are real base64.
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Secret", "metadata": md, "data": data}}
}

func credFake(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		secretGVR: "SecretList", namespaceGVR: "NamespaceList", compositionDefinitionGVR: "CompositionDefinitionList",
	}, objs...)
}

func shadowCD(ns, name, credNS, credName string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "core.krateo.io/v1alpha1", "kind": "CompositionDefinition",
		"metadata": map[string]any{"namespace": ns, "name": name},
		"spec": map[string]any{"chart": map[string]any{"credentials": map[string]any{
			"passwordRef": map[string]any{"namespace": credNS, "name": credName, "key": "token"}}}},
	}}
}

// "s3cret", "n3w" and "other", base64.
const (
	b64Secret = "czNjcmV0"
	b64New    = "bjN3"
	b64Other  = "b3RoZXI="
)

func getSpokeSecret(spoke *dynamicfake.FakeDynamicClient, ns, name string) (*unstructured.Unstructured, bool) {
	u, err := spoke.Resource(secretGVR).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		return nil, false
	}
	return u, true
}

func countSecretWrites(spoke *dynamicfake.FakeDynamicClient) int {
	n := 0
	for _, a := range spoke.Actions() {
		if a.GetResource().Resource == "secrets" && (a.GetVerb() == "create" || a.GetVerb() == "update") {
			n++
		}
	}
	return n
}

// A remote definition with a passwordRef: the spoke gets the Secret, with only the referenced key, the
// label, and the namespace it names. FAILS if the projection is skipped.
func TestProjectChartCredential_CopiesOnlyTheReferencedKeyWithLabel(t *testing.T) {
	hub := credFake(secretObj("creds", "chart-pw", nil, map[string]any{"token": b64Secret, "unrelated": b64Other}))
	spoke := credFake()

	if err := ProjectChartCredential(context.Background(), hub, spoke, "team", "a", credChart("creds", "chart-pw", "token")); err != nil {
		t.Fatal(err)
	}
	got, ok := getSpokeSecret(spoke, "creds", "chart-pw")
	if !ok {
		t.Fatal("the spoke has no copy of the chart credential Secret")
	}
	data, _, _ := unstructured.NestedMap(got.Object, "data")
	if len(data) != 1 || data["token"] != b64Secret {
		t.Fatalf("spoke copy data = %v, want only token=%s", data, b64Secret)
	}
	if got.GetLabels()[ProjectedByLabel] != ProjectedByValue {
		t.Fatalf("labels = %v, want %s=%s", got.GetLabels(), ProjectedByLabel, ProjectedByValue)
	}
	if _, err := spoke.Resource(namespaceGVR).Get(context.Background(), "creds", metav1.GetOptions{}); err != nil {
		t.Fatalf("the credential's namespace was not ensured on the spoke: %v", err)
	}
}

// A local definition (no passwordRef) projects nothing.
func TestProjectChartCredential_NoPasswordRefProjectsNothing(t *testing.T) {
	spoke := credFake()
	for _, chart := range []*compositiondefinitionsv1alpha1.ChartInfo{nil, {Url: "oci://x"}} {
		if err := ProjectChartCredential(context.Background(), credFake(), spoke, "team", "a", chart); err != nil {
			t.Fatal(err)
		}
	}
	if len(spoke.Actions()) != 0 {
		t.Fatalf("spoke was touched: %v", spoke.Actions())
	}
}

// Rotation: changed hub data updates the copy; unchanged data is not written.
func TestProjectChartCredential_RotationUpdatesAndUnchangedDoesNotWrite(t *testing.T) {
	hub := credFake(secretObj("creds", "chart-pw", nil, map[string]any{"token": b64Secret}))
	spoke := credFake()
	chart := credChart("creds", "chart-pw", "token")
	ctx := context.Background()

	if err := ProjectChartCredential(ctx, hub, spoke, "team", "a", chart); err != nil {
		t.Fatal(err)
	}
	if n := countSecretWrites(spoke); n != 1 {
		t.Fatalf("first projection wrote %d times, want 1", n)
	}
	spoke.ClearActions()
	if err := ProjectChartCredential(ctx, hub, spoke, "team", "a", chart); err != nil {
		t.Fatal(err)
	}
	if n := countSecretWrites(spoke); n != 0 {
		t.Fatalf("an unchanged Secret was written %d times", n)
	}

	if _, err := hub.Resource(secretGVR).Namespace("creds").Update(ctx, secretObj("creds", "chart-pw", nil, map[string]any{"token": b64New}), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ProjectChartCredential(ctx, hub, spoke, "team", "a", chart); err != nil {
		t.Fatal(err)
	}
	got, _ := getSpokeSecret(spoke, "creds", "chart-pw")
	if v, _, _ := unstructured.NestedString(got.Object, "data", "token"); v != b64New {
		t.Fatalf("rotated value not projected: %q", v)
	}
}

// A Secret the operator already provided on the spoke (no label) is not overwritten.
func TestProjectChartCredential_OperatorSecretIsLeftAlone(t *testing.T) {
	hub := credFake(secretObj("creds", "chart-pw", nil, map[string]any{"token": b64Secret}))
	spoke := credFake(secretObj("creds", "chart-pw", nil, map[string]any{"token": b64Other}))
	if err := ProjectChartCredential(context.Background(), hub, spoke, "team", "a", credChart("creds", "chart-pw", "token")); err != nil {
		t.Fatal(err)
	}
	got, _ := getSpokeSecret(spoke, "creds", "chart-pw")
	if v, _, _ := unstructured.NestedString(got.Object, "data", "token"); v != b64Other {
		t.Fatalf("operator's Secret was overwritten: %q", v)
	}
}

// Hub Secret missing (or its key): an error, and nothing written to the spoke.
func TestProjectChartCredential_HubSecretMissingIsAnErrorAndWritesNothing(t *testing.T) {
	spoke := credFake()
	err := ProjectChartCredential(context.Background(), credFake(), spoke, "team", "a", credChart("creds", "chart-pw", "token"))
	if err == nil || !strings.Contains(err.Error(), "creds/chart-pw") {
		t.Fatalf("want an error naming the Secret, got %v", err)
	}
	hub := credFake(secretObj("creds", "chart-pw", nil, map[string]any{"other": b64Other}))
	if err := ProjectChartCredential(context.Background(), hub, spoke, "team", "a", credChart("creds", "chart-pw", "token")); err == nil {
		t.Fatal("a missing key must be an error")
	}
	if len(spoke.Actions()) != 0 {
		t.Fatalf("spoke was written: %v", spoke.Actions())
	}
}

// Removal: the copy goes with the last definition that names it, and stays while another does.
func TestDeleteProjectedChartCredential_RefCountedByShadows(t *testing.T) {
	ctx := context.Background()
	chart := credChart("creds", "chart-pw", "token")
	label := map[string]any{ProjectedByLabel: ProjectedByValue}

	// One definition: deleted.
	spoke := credFake(secretObj("creds", "chart-pw", label, map[string]any{"token": b64Secret}), shadowCD("ns", "a", "creds", "chart-pw"))
	if err := DeleteProjectedChartCredential(ctx, spoke, "ns", "a", chart); err != nil {
		t.Fatal(err)
	}
	if _, ok := getSpokeSecret(spoke, "creds", "chart-pw"); ok {
		t.Fatal("the copy survived the deletion of its only definition")
	}

	// Two sharing one Secret, one deleted: kept.
	spoke = credFake(secretObj("creds", "chart-pw", label, map[string]any{"token": b64Secret}),
		shadowCD("ns", "a", "creds", "chart-pw"), shadowCD("other", "b", "creds", "chart-pw"))
	if err := DeleteProjectedChartCredential(ctx, spoke, "ns", "a", chart); err != nil {
		t.Fatal(err)
	}
	if _, ok := getSpokeSecret(spoke, "creds", "chart-pw"); !ok {
		t.Fatal("a shared credential was deleted while another definition still names it")
	}

	// A shadow naming a DIFFERENT Secret does not keep this one.
	spoke = credFake(secretObj("creds", "chart-pw", label, map[string]any{"token": b64Secret}),
		shadowCD("ns", "a", "creds", "chart-pw"), shadowCD("other", "b", "creds", "unrelated"))
	if err := DeleteProjectedChartCredential(ctx, spoke, "ns", "a", chart); err != nil {
		t.Fatal(err)
	}
	if _, ok := getSpokeSecret(spoke, "creds", "chart-pw"); ok {
		t.Fatal("an unrelated shadow kept the copy")
	}
}

// "Could not determine" never deletes, and an unlabeled (operator's) Secret is never deleted.
func TestDeleteProjectedChartCredential_UndeterminableOrForeignIsNeverDeleted(t *testing.T) {
	ctx := context.Background()
	chart := credChart("creds", "chart-pw", "token")
	label := map[string]any{ProjectedByLabel: ProjectedByValue}

	spoke := credFake(secretObj("creds", "chart-pw", label, map[string]any{"token": b64Secret}), shadowCD("ns", "a", "creds", "chart-pw"))
	spoke.PrependReactor("list", "compositiondefinitions", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver unavailable")
	})
	if err := DeleteProjectedChartCredential(ctx, spoke, "ns", "a", chart); err == nil {
		t.Fatal("a failed LIST must be an error")
	}
	if _, ok := getSpokeSecret(spoke, "creds", "chart-pw"); !ok {
		t.Fatal("the copy was deleted although the shadow LIST failed")
	}

	spoke = credFake(secretObj("creds", "chart-pw", nil, map[string]any{"token": b64Secret}), shadowCD("ns", "a", "creds", "chart-pw"))
	if err := DeleteProjectedChartCredential(ctx, spoke, "ns", "a", chart); err != nil {
		t.Fatal(err)
	}
	if _, ok := getSpokeSecret(spoke, "creds", "chart-pw"); !ok {
		t.Fatal("an operator-provided Secret was deleted")
	}
}
