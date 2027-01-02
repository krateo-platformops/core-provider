package deploy

import (
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

// core-provider's own ClusterRole names every verb it holds, so that each one is a visible choice;
// pods are only read.
func TestShippedChart_ClusterRoleListsItsVerbs(t *testing.T) {
	listed := []string{"get", "list", "watch", "create", "update", "patch", "delete", "escalate", "bind"}
	// With leader election off as well: one rule of the role is behind a values condition.
	for name, overrides := range map[string]map[string]any{
		"default values":      nil,
		"leader election off": {"leaderElection": map[string]any{"enabled": false}},
	} {
		t.Run(name, func(t *testing.T) {
			m := renderShippedChart(t, overrides)
			var cr rbacv1.ClusterRole
			if err := yaml.Unmarshal([]byte(m["core-provider/templates/clusterrole.yaml"]), &cr); err != nil {
				t.Fatalf("decoding the ClusterRole: %v", err)
			}
			pods := 0
			for _, r := range cr.Rules {
				for _, v := range r.Verbs {
					if !slices.Contains(listed, v) {
						t.Errorf("verb %q on %v %v: not one of the verbs this role lists", v, r.APIGroups, r.Resources)
					}
				}
				if !slices.Contains(r.APIGroups, "") && !slices.Contains(r.APIGroups, "*") {
					continue
				}
				if !slices.ContainsFunc(r.Resources, func(res string) bool {
					return res == "*" || res == "pods" || strings.HasPrefix(res, "pods/")
				}) {
					continue
				}
				pods++
				for _, v := range r.Verbs {
					if v != "get" && v != "list" && v != "watch" {
						t.Errorf("verb %q on %v: pods are only read", v, r.Resources)
					}
				}
			}
			// Without a rule for pods the loop above has judged nothing about them.
			if pods == 0 {
				t.Error("no rule for pods in the rendered ClusterRole")
			}
		})
	}
}
