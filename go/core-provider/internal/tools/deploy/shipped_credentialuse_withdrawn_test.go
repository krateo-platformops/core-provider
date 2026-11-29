package deploy

import (
	"reflect"
	"strings"
	"testing"

	"helm.sh/helm/v3/pkg/chartutil"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

// #402 fix 2 (credential-use) was withdrawn. The chart renders no CORE_PROVIDER_CREDENTIAL_USE* key
// and accepts no credentialUse value, and the ClusterRole's namespaces rule is exactly the one it was
// before #711: get only (the audit's krateo.io/purpose read, #423).
func TestShippedChart_CredentialUseIsWithdrawn(t *testing.T) {
	manifests := renderShippedChart(t, nil)
	if len(manifests) == 0 {
		t.Fatal("the chart rendered no manifests: the check below would run over nothing")
	}
	for path, raw := range manifests {
		if strings.Contains(raw, "CREDENTIAL_USE") || strings.Contains(raw, "credential-use") {
			t.Errorf("%s renders a credential-use key or name", path)
		}
	}

	raw := manifests["core-provider/templates/clusterrole.yaml"]
	var cr rbacv1.ClusterRole
	if err := yaml.Unmarshal([]byte(raw), &cr); err != nil {
		t.Fatalf("decoding the ClusterRole: %v", err)
	}
	var nsRules []rbacv1.PolicyRule
	for _, r := range cr.Rules {
		for _, res := range r.Resources {
			if res == "namespaces" {
				nsRules = append(nsRules, r)
			}
		}
	}
	if len(nsRules) != 1 {
		t.Fatalf("want exactly one rule naming namespaces, got %d: %+v", len(nsRules), nsRules)
	}
	want := rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"namespaces"}, Verbs: []string{"get"}}
	if !reflect.DeepEqual(nsRules[0], want) {
		t.Errorf("namespaces rule = %+v, want exactly %+v", nsRules[0], want)
	}

	// A credentialUse value is not part of the chart's schema.
	chrt := loadChartWithVersions(t, shippedChart)
	_, err := chartutil.ToRenderValues(chrt, map[string]any{"credentialUse": map[string]any{"enabled": true}},
		chartutil.ReleaseOptions{Name: "core-provider", Namespace: "krateo-system", IsInstall: true}, chartutil.DefaultCapabilities.Copy())
	if err == nil {
		t.Error("credentialUse.enabled is accepted by the chart's schema; it must be refused as an unknown key")
	}
}
