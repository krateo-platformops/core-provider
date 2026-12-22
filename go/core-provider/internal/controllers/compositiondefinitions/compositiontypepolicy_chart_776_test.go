package compositiondefinitions

import (
	"strings"
	"testing"

	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
)

// renderCoreConfigMap renders helm/core-provider with extra values and returns core-provider's own
// ConfigMap (the Deployment reads it with envFrom), or the error ToRenderValues gives when the
// values fail values.schema.json.
func renderCoreConfigMap(t *testing.T, extra map[string]any) (string, error) {
	t.Helper()
	chrt, err := loadChartForTest(chartDir)
	if err != nil {
		t.Fatal(err)
	}
	rv, err := chartutil.ToRenderValues(chrt, extra, chartutil.ReleaseOptions{Name: "core-provider", Namespace: "krateo-system", IsInstall: true}, chartutil.DefaultCapabilities)
	if err != nil {
		return "", err
	}
	rendered, err := engine.Render(chrt, rv)
	if err != nil {
		return "", err // a template `fail`
	}
	for name, body := range rendered {
		if strings.HasSuffix(name, "templates/configmap.yaml") {
			return body, nil
		}
	}
	t.Fatal("core-provider's ConfigMap was not rendered")
	return "", nil
}

// #776 staged enforcement: the chart value reaches the controller's env, an invalid one is refused by
// the chart's schema, and so is a mistyped key (the root and the object are additionalProperties
// false), which the open `env` map would have accepted and ignored.
func TestCompositionTypePolicyChartValue(t *testing.T) {
	t.Attr("okf-feature", "number-or-string-policy")
	for _, tc := range []struct{ value, want string }{
		{"", `COMPOSITION_TYPE_POLICY_ACTIONS: "Deny"`},
		{"Deny", `COMPOSITION_TYPE_POLICY_ACTIONS: "Deny"`},
		{"Warn", `COMPOSITION_TYPE_POLICY_ACTIONS: "Warn"`},
		{"Warn,Audit", `COMPOSITION_TYPE_POLICY_ACTIONS: "Warn,Audit"`},
	} {
		extra := map[string]any{}
		if tc.value != "" {
			extra["compositionTypePolicy"] = map[string]any{"actions": tc.value}
		}
		body, err := renderCoreConfigMap(t, extra)
		if err != nil {
			t.Fatalf("actions %q: %v", tc.value, err)
		}
		if !strings.Contains(body, tc.want) {
			t.Errorf("actions %q: the ConfigMap lacks %s:\n%s", tc.value, tc.want, body)
		}
	}
	for name, extra := range map[string]map[string]any{
		"an action outside the enum":  {"compositionTypePolicy": map[string]any{"actions": "Deny,Warn"}},
		"a misspelled action":         {"compositionTypePolicy": map[string]any{"actions": "Deney"}},
		"a mistyped key in the value": {"compositionTypePolicy": map[string]any{"action": "Warn"}},
		"a mistyped top-level key":    {"compositionTypePolicies": map[string]any{"actions": "Warn"}},
	} {
		if _, err := renderCoreConfigMap(t, extra); err == nil {
			t.Errorf("%s: the chart's schema accepted it", name)
		}
	}

	// The open env map must not set the same key: the render fails and names the typed value.
	for name, extra := range map[string]map[string]any{
		"env alone":                  {"env": map[string]any{"COMPOSITION_TYPE_POLICY_ACTIONS": "Warn"}},
		"env beside the typed value": {"env": map[string]any{"COMPOSITION_TYPE_POLICY_ACTIONS": "Warn"}, "compositionTypePolicy": map[string]any{"actions": "Deny"}},
	} {
		_, err := renderCoreConfigMap(t, extra)
		if err == nil {
			t.Errorf("%s: the render accepted a duplicate COMPOSITION_TYPE_POLICY_ACTIONS", name)
		} else if !strings.Contains(err.Error(), "compositionTypePolicy.actions") {
			t.Errorf("%s: the failure does not name the typed value: %v", name, err)
		}
	}
	// Control: other env keys still render.
	if body, err := renderCoreConfigMap(t, map[string]any{"env": map[string]any{"CORE_PROVIDER_DEBUG": "true"}}); err != nil || !strings.Contains(body, `CORE_PROVIDER_DEBUG: "true"`) {
		t.Errorf("an unrelated env key stopped rendering: %v", err)
	}
}
