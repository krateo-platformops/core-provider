package deploy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

func multiRegistrySecret(ns, name string, ann map[string]any) *unstructured.Unstructured {
	cfg, _ := json.Marshal(map[string]any{"auths": map[string]any{
		"ghcr.io":                  map[string]any{"auth": b64("ghcr-user:ghcr-token")},
		"https://index.docker.io/": map[string]any{"auth": b64("hub-user:hub-token")},
		"quay.io":                  map[string]any{"auth": b64("quay-user:quay-token")},
	}})
	u := hubPullSecret(ns, name, ann)
	u.Object["data"] = map[string]any{
		".dockerconfigjson": base64.StdEncoding.EncodeToString(cfg),
		"other-key":         b64Other,
	}
	return u
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func authKeysOf(m map[string]json.RawMessage) []string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	return ks
}

func decodeSecretU(t *testing.T, u *unstructured.Unstructured) *corev1.Secret {
	t.Helper()
	sec := &corev1.Secret{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, sec); err != nil {
		t.Fatal(err)
	}
	return sec
}

// The copy holds ONLY the auths entry that serves the chart's registry: the Secret is the cluster's
// pull secret and holds every registry's credential, and the target needs one.
func TestProjectPullSecret_OnlyTheMatchedRegistryTravels_764(t *testing.T) {
	hub := credFake(multiRegistrySecret("team", "pull", nil))
	spoke := credFake()
	chart := pullChartFor("team", "pull")
	chart.Url = "oci://ghcr.io/krateo/charts/app"
	if err := ProjectPullSecret(context.Background(), hub, spoke, "team", "a", chart); err != nil {
		t.Fatal(err)
	}
	got, err := spoke.Resource(secretGVR).Namespace("team").Get(context.Background(), "pull", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	data, _, _ := unstructured.NestedMap(got.Object, "data")
	if len(data) != 1 {
		t.Fatalf("data keys = %v: only .dockerconfigjson may travel", data)
	}
	raw, _ := base64.StdEncoding.DecodeString(data[".dockerconfigjson"].(string))
	var cfg struct {
		Auths map[string]json.RawMessage `json:"auths"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Auths) != 1 || cfg.Auths["ghcr.io"] == nil {
		t.Fatalf("auths on the target = %v, want only ghcr.io", authKeysOf(cfg.Auths))
	}
	for _, leaked := range []string{"hub-token", b64("hub-user:hub-token"), "quay-token", "docker.io", "quay.io"} {
		if strings.Contains(string(raw), leaked) {
			t.Fatalf("the copy carries another registry's entry (%q): %s", leaked, raw)
		}
	}
	// The copy is still a Secret the pull accepts for the same host.
	var sec = decodeSecretU(t, got)
	if _, err := pullsecret.FromSecret(sec, "ghcr.io"); err != nil {
		t.Fatalf("the filtered copy no longer serves ghcr.io: %v", err)
	}
	if _, err := pullsecret.FromSecret(sec, "index.docker.io"); err == nil {
		t.Fatal("the filtered copy still serves another registry")
	}
}

// A chart on a registry the Secret has no entry for is refused and projects nothing.
func TestProjectPullSecret_NoEntryForTheChartsRegistryProjectsNothing_764(t *testing.T) {
	hub := credFake(multiRegistrySecret("team", "pull", nil))
	spoke := credFake()
	chart := pullChartFor("team", "pull")
	chart.Url = "oci://registry.example/charts/app"
	err := ProjectPullSecret(context.Background(), hub, spoke, "team", "a", chart)
	if err == nil || !strings.Contains(err.Error(), `no auth for registry "registry.example"`) || strings.Contains(err.Error(), "token") {
		t.Fatalf("err = %v", err)
	}
	if _, gerr := spoke.Resource(secretGVR).Namespace("team").Get(context.Background(), "pull", metav1.GetOptions{}); gerr == nil {
		t.Fatal("a refused projection wrote a copy")
	}
}

// Revocation: the opt-in annotation is removed from the Secret, and the copy this definition held is
// removed with it (when no other definition references it).
func TestProjectPullSecret_RevokingTheOptInRemovesTheCopy_764(t *testing.T) {
	ctx := context.Background()
	const hubNS = "kube-system"
	optIn := multiRegistrySecret(hubNS, "pull", map[string]any{pullsecret.AllowedNamespacesAnnotation: "team"})
	hub := credFake(optIn)
	spoke := credFake()
	chart := pullChartFor(hubNS, "pull")
	chart.Url = "oci://ghcr.io/krateo/charts/app"
	exists := func() bool {
		_, err := spoke.Resource(secretGVR).Namespace(hubNS).Get(ctx, "pull", metav1.GetOptions{})
		return err == nil
	}

	if err := ProjectPullSecret(ctx, hub, spoke, "team", "a", chart); err != nil {
		t.Fatal(err)
	}
	if err := ProjectPullSecret(ctx, hub, spoke, "team", "b", chart); err != nil {
		t.Fatal(err)
	}
	if !exists() {
		t.Fatal("control: the opted-in copy was not projected")
	}

	// Revoke: the annotation goes. Each definition's next projection is refused and releases its hold.
	live, _ := hub.Resource(secretGVR).Namespace(hubNS).Get(ctx, "pull", metav1.GetOptions{})
	live.SetAnnotations(nil)
	if _, err := hub.Resource(secretGVR).Namespace(hubNS).Update(ctx, live, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ProjectPullSecret(ctx, hub, spoke, "team", "a", chart); err == nil || !strings.Contains(err.Error(), pullsecret.AllowedNamespacesAnnotation) {
		t.Fatalf("revoked opt-in: err = %v", err)
	}
	if !exists() {
		t.Fatal("the copy was removed while another definition (b) still held it: ref-counting broken")
	}
	if err := ProjectPullSecret(ctx, hub, spoke, "team", "b", chart); err == nil {
		t.Fatal("revoked opt-in accepted for b")
	}
	if exists() {
		t.Fatal("the copy outlived the revoked opt-in")
	}
}

// Retyping the Secret away from dockerconfigjson revokes in the same way.
func TestProjectPullSecret_RetypedSecretRemovesTheCopy_764(t *testing.T) {
	ctx := context.Background()
	hub := credFake(multiRegistrySecret("team", "pull", nil))
	spoke := credFake()
	chart := pullChartFor("team", "pull")
	chart.Url = "oci://ghcr.io/krateo/charts/app"
	if err := ProjectPullSecret(ctx, hub, spoke, "team", "a", chart); err != nil {
		t.Fatal(err)
	}
	live, _ := hub.Resource(secretGVR).Namespace("team").Get(ctx, "pull", metav1.GetOptions{})
	live.Object["type"] = "Opaque"
	if _, err := hub.Resource(secretGVR).Namespace("team").Update(ctx, live, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ProjectPullSecret(ctx, hub, spoke, "team", "a", chart); err == nil {
		t.Fatal("a retyped Secret was projected")
	}
	if _, err := spoke.Resource(secretGVR).Namespace("team").Get(ctx, "pull", metav1.GetOptions{}); err == nil {
		t.Fatal("the copy outlived the Secret's retype")
	}
}
