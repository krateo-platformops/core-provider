package deploy

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

const inspectorTemplates = "core-provider/templates/chart-inspector/"

func kindsValues(mode string) map[string]any {
	return map[string]any{"chartInspector": map[string]any{"kinds": map[string]any{"mode": mode}}}
}

// inspectorRole is chart-inspector's ClusterRole, rendered with values.
func inspectorRole(t *testing.T, values map[string]any) rbacv1.ClusterRole {
	t.Helper()
	var r rbacv1.ClusterRole
	if err := yaml.Unmarshal([]byte(renderChartAt(t, shippedChart, values)[inspectorTemplates+"clusterrole.yaml"]), &r); err != nil {
		t.Fatal(err)
	}
	if len(r.Rules) == 0 {
		t.Fatal("chart-inspector's ClusterRole has no rules")
	}
	return r
}

func TestInspectorKinds_TheRoleInEachMode(t *testing.T) {
	t.Attr("okf-feature", "chart-inspector-kinds")
	for _, mode := range []string{"", "off", "report"} {
		values := kindsValues(mode)
		if mode == "" {
			values = nil
		}
		r := inspectorRole(t, values)
		if len(r.Rules) != 1 || !slices.Equal(r.Rules[0].Resources, []string{"*"}) || !slices.Equal(r.Rules[0].APIGroups, []string{"*"}) || r.Labels[chartInspectorRoleLabel] != "" {
			t.Errorf("mode %q: role = %+v, want every kind, as before", mode, r.Rules)
		}
	}

	r := inspectorRole(t, kindsValues("on"))
	if r.Labels[chartInspectorRoleLabel] != chartInspectorRoleListed {
		t.Errorf("labels = %v: a remote target would get the hub's list", r.Labels)
	}
	secrets := false
	for _, rule := range r.Rules {
		if !slices.Equal(rule.Verbs, []string{"get", "list", "watch"}) {
			t.Errorf("verbs = %v for %v", rule.Verbs, rule.Resources)
		}
		for _, name := range append(slices.Clone(rule.APIGroups), rule.Resources...) {
			if strings.ContainsAny(name, "*/") {
				t.Errorf("the list has %q: no wildcard and no access path below a kind", name)
			}
		}
		secrets = secrets || slices.Contains(rule.Resources, "secrets")
	}
	if !secrets {
		t.Error("the list has no secrets: every chart that brings one would be refused")
	}
}

// What chart-inspector is told and what its role says are the same list.
func TestInspectorKinds_TheSettingsMatchTheRole(t *testing.T) {
	for _, mode := range []string{"off", "report", "on"} {
		values := kindsValues(mode)
		values["chartInspector"].(map[string]any)["kinds"].(map[string]any)["additional"] = []any{map[string]any{"apiGroup": "metrics.k8s.io", "resources": []any{"pods", "nodes"}}}
		files := renderChartAt(t, shippedChart, values)
		var cm, own struct{ Data map[string]string }
		var binding rbacv1.ClusterRoleBinding
		if err := yaml.Unmarshal([]byte(files[inspectorTemplates+"configmap.yaml"]), &cm); err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal([]byte(files["core-provider/templates/configmap.yaml"]), &own); err != nil {
			t.Fatal(err)
		}
		docs := strings.Split(files[inspectorTemplates+"clusterrolebinding.yaml"], "\n---")
		if mode == "off" {
			if len(docs) != 1 || cm.Data["CHART_INSPECTOR_KINDS_MODE"] != "" || own.Data["CORE_PROVIDER_INSPECTOR_KINDS_MODE"] != "" {
				t.Errorf("off: %d bindings, settings %q and %q, want nothing new", len(docs), cm.Data["CHART_INSPECTOR_KINDS_MODE"], own.Data["CORE_PROVIDER_INSPECTOR_KINDS_MODE"])
			}
			continue
		}
		if len(docs) != 2 {
			t.Fatalf("%s: %d bindings, want 2", mode, len(docs))
		}
		if err := yaml.Unmarshal([]byte(docs[1]), &binding); err != nil {
			t.Fatal(err)
		}
		role := own.Data["CORE_PROVIDER_INSPECTOR_KINDS_ROLE"]
		if role == "" || binding.Name != role || binding.RoleRef.Name != role || binding.Labels[chartInspectorRoleLabel] != chartInspectorRoleCRDs {
			t.Errorf("%s: core-provider keeps %q, and the binding is %s to %s with labels %v", mode, role, binding.Name, binding.RoleRef.Name, binding.Labels)
		}
		if cm.Data["CHART_INSPECTOR_KINDS_MODE"] != mode || own.Data["CORE_PROVIDER_INSPECTOR_KINDS_MODE"] != mode {
			t.Errorf("%s: the programs are told %q and %q", mode, cm.Data["CHART_INSPECTOR_KINDS_MODE"], own.Data["CORE_PROVIDER_INSPECTOR_KINDS_MODE"])
		}
		var told []rbacv1.PolicyRule
		if err := json.Unmarshal([]byte(cm.Data["CHART_INSPECTOR_KINDS_LISTED"]), &told); err != nil {
			t.Fatal(err)
		}
		values["chartInspector"].(map[string]any)["kinds"].(map[string]any)["mode"] = "on"
		granted := inspectorRole(t, values).Rules
		if len(told) != len(granted) || len(told) < 20 {
			t.Fatalf("%s: told %d rules, granted %d", mode, len(told), len(granted))
		}
		for i := range told {
			if !slices.Equal(told[i].APIGroups, granted[i].APIGroups) || !slices.Equal(told[i].Resources, granted[i].Resources) {
				t.Errorf("%s: told %v, granted %v", mode, told[i], granted[i])
			}
		}
		if last := granted[len(granted)-1]; last.APIGroups[0] != "metrics.k8s.io" || !slices.Equal(last.Resources, []string{"pods", "nodes"}) {
			t.Errorf("%s: additional is not granted: %v", mode, last)
		}
	}
}

func TestInspectorKinds_WhatTheChartRefuses(t *testing.T) {
	render := func(values map[string]any) error {
		chrt := loadChartWithVersions(t, shippedChart)
		vals, err := chartutil.ToRenderValues(chrt, values, chartutil.ReleaseOptions{Name: "core-provider", Namespace: "krateo-system", IsInstall: true}, chartutil.DefaultCapabilities.Copy())
		if err == nil {
			_, err = engine.Render(chrt, vals)
		}
		return err
	}
	with := func(kinds map[string]any) map[string]any {
		return map[string]any{"chartInspector": map[string]any{"kinds": kinds}}
	}
	for name, kinds := range map[string]map[string]any{
		"an unknown mode":         {"mode": "yes"},
		"every kind of a group":   {"additional": []any{map[string]any{"apiGroup": "metrics.k8s.io", "resources": []any{"*"}}}},
		"every group":             {"additional": []any{map[string]any{"apiGroup": "*", "resources": []any{"pods"}}}},
		"an access path below":    {"additional": []any{map[string]any{"apiGroup": "", "resources": []any{"pods/log"}}}},
		"a rule without resource": {"additional": []any{map[string]any{"apiGroup": "metrics.k8s.io"}}},
	} {
		if err := render(with(kinds)); err == nil {
			t.Errorf("%s is accepted", name)
		}
	}
	shared := with(map[string]any{"mode": "on"})
	shared["serviceAccount"] = map[string]any{"create": false, "name": "shared"}
	if err := render(shared); err == nil || !strings.Contains(err.Error(), "serviceAccount.create") {
		t.Errorf("one account for both programs: %v, want a refusal that names the setting", err)
	}
	if err := render(with(map[string]any{"mode": "on"})); err != nil {
		t.Errorf("control: %v", err)
	}
}
