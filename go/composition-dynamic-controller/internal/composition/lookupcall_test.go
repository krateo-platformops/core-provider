package composition

import (
	"bytes"
	"testing"
)

// The constructs the 1.8.187 charts actually contain (oci://ghcr.io/krateo-platformops/charts/<name>),
// as minimal excerpts: portal calls lookup (rbac.cyberjoker-rbac.yaml); audit-page, dashboard-page,
// observability-page and portal-agents only mention it in comments, which the word scan flagged (#697).
func TestChartUsesLookup_ExcerptsOfTheRealCharts(t *testing.T) {
	for name, tc := range map[string]struct {
		tpl  string
		want bool
	}{
		"portal: a call after a comment about it": {
			"{{/* lookup the live Secret and reuse its password; generate only on first create. */}}\n" +
				"{{- $existing := lookup \"v1\" \"Secret\" .Release.Namespace \"cyberjoker-password\" }}\n", true},
		"portal-agents: a comment inside a template line": {
			"{{/* resolve to (namespace, service) and the exposure lookup uses THAT namespace. */}}\nkind: RESTAction\n", false},
		"audit-page: lookup in a YAML-side prose block": {
			"kind: Widget\n# inner set is the audit trail's own trace ids, so the lookup is bounded by the\nspec: {}\n", false},
	} {
		got, err := archiveFacts(bytes.NewReader(chartArchive(t, "c", map[string]string{"Chart.yaml": chartYAML("c"), "templates/x.yaml": tc.tpl}, nil)))
		if err != nil || got.Lookup != tc.want {
			t.Errorf("%s: %+v, %v, want Lookup=%v", name, got, err, tc.want)
		}
	}
}
