package resources

import (
	"encoding/base64"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/krateo-platformops/chart-inspector/internal/handlers"
	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
)

// A render whose chart password may not be used answers before the render, in words a person can act on. Off, the
// same request gets as far as the render.
func TestHandler_RefusedPassword(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	object := func(apiVersion, kind, name string, more map[string]any) *unstructured.Unstructured {
		o := map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": map[string]any{"name": name, "namespace": "krateo-system"}}
		for k, v := range more {
			o[k] = v
		}
		return &unstructured.Unstructured{Object: o}
	}
	secret := object("v1", "Secret", "pw", map[string]any{"data": map[string]any{"token": base64.StdEncoding.EncodeToString([]byte("planted-token"))}})
	secret.SetNamespace("elsewhere")
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Group: "core.krateo.io", Version: "v1alpha1", Resource: "compositiondefinitions"}: "CompositionDefinitionList",
		{Group: "composition.krateo.io", Version: "v1-0-0", Resource: "fireworks"}:         "FireworksList",
		{Version: "v1", Resource: "secrets"}:                                               "SecretList",
	}, secret, object("composition.krateo.io/v1-0-0", "Firework", "fw", map[string]any{"spec": map[string]any{}}),
		object("core.krateo.io/v1alpha1", "CompositionDefinition", "fireworksapp", map[string]any{"spec": map[string]any{"chart": map[string]any{
			"url": "oci://ghcr.io/example/charts/fireworks", "version": "1.0.0", "credentials": map[string]any{"username": "u",
				"passwordRef": map[string]any{"name": "pw", "namespace": "elsewhere", "key": "token"}}}}}))
	h := GetResources(handlers.HandlerOptions{Log: slog.Default(), DynamicClient: dyn, KrateoNamespace: "krateo-system", Plurarizer: stubPluralizer{},
		RestConfig: &rest.Config{Host: "https://api.example.invalid:6443"}, HelmClient: brokenHelmClient{}})

	requireReachedRender(t, doRequest(t, h)) // off

	for _, rule := range pullsecret.Rules() {
		rule.Set(pullsecret.ModeOn)
		rec := doRequest(t, h)
		rule.Set(pullsecret.ModeOff)
		if body := rec.Body.String(); rec.Code != http.StatusInternalServerError || !strings.Contains(body, pullsecret.RefPassword+" is refused by "+rule.Setting) || strings.Contains(body, "planted") {
			t.Errorf("%s: status %d, body %s; want the refusal", rule.Setting, rec.Code, body)
		}
	}
}
