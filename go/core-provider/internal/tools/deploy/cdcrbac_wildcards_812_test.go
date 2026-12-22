package deploy

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/internal/tools/objects/templates"
	"sigs.k8s.io/yaml"
)

// #812 stage 1, the regression guard acmp asked for: no Role or ClusterRole a cdc is given by the
// static templates may carry an unscoped `*` on rbac.authorization.k8s.io or composition.krateo.io
// (or apiGroups `*`).
//
// WHY A RATCHET AND NOT A SKIP OR A BUILD TAG. The base ClusterRole holds those wildcards today
// (clusterrole.yaml), and stage 3 of #812 is what removes them, so a strict guard fails on main now.
// A skipped test passes forever and would still pass after stage 3 removed the reason; a build tag
// nobody sets is the same. This test instead asserts the CURRENT, KNOWN set and fails in BOTH
// directions: a wildcard that is not in knownUnscopedWildcards is a regression (a new one, or one
// widened), and an entry of knownUnscopedWildcards that is no longer rendered is a stage-3 landing
// that must delete its line. When the list is empty this is exactly the strict guard, with nothing to
// re-enable.
//
// Stage 3 of #812 (core-provider#812, "the static cdc role is its own Kind plus /status and
// /finalizers") is the change that empties this list.
var knownUnscopedWildcards = []string{
	// clusterrole.yaml: the cdc's whole Kind group, every verb.
	"ClusterRole {{ .resource }}-{{ .apiVersion }}: groups=[composition.krateo.io] resources=[*] verbs=[*]",
	// clusterrole.yaml: the four RBAC kinds, every verb (which includes escalate and bind).
	"ClusterRole {{ .resource }}-{{ .apiVersion }}: groups=[rbac.authorization.k8s.io] resources=[roles rolebindings clusterroles clusterrolebindings] verbs=[*]",
}

// unscopedWildcards renders every template under assets/cdc/rbac the way production does (the
// chart's `{{`...`}}` escapes removed, then rendered with every key set) and lists each Role or
// ClusterRole rule that names an rbac or composition group, or apiGroups `*`, with `*` in resources
// or verbs. It walks the directory, so a template added later is judged without being listed.
func unscopedWildcards(t *testing.T) []string {
	t.Helper()
	const dir = "../../../../../helm/core-provider/assets/cdc/rbac"
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no templates under %s (%v): the guard would pass on nothing", dir, err)
	}
	vals := baseKeys()
	for _, k := range []string{"serviceAccount", "saNamespace", "secretName", "controllerLease", "saName", "principal", "group", "displayName", "name", "delegationAllowed", "delegationMaxDepth"} {
		vals[k] = "x"
	}
	var out []string
	judged := 0
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		body := strings.NewReplacer("{{`", "", "`}}", "").Replace(string(raw))
		// Only a Role or ClusterRole is judged; the other templates (ServiceAccount, bindings, the authn
		// mapping) need keys this test has no reason to fill.
		if !regexp.MustCompile(`(?m)^kind: (Cluster)?Role\s*$`).MatchString(body) {
			continue
		}
		// Keep the placeholders readable in the report: render only what production fills in, and
		// compare on the template's own spelling for the names.
		rendered, err := templates.Template(body).Render(vals)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		var doc struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Rules []struct {
				APIGroups []string `json:"apiGroups"`
				Resources []string `json:"resources"`
				Verbs     []string `json:"verbs"`
			} `json:"rules"`
		}
		if err := yaml.Unmarshal(rendered, &doc); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if doc.Kind != "Role" && doc.Kind != "ClusterRole" {
			continue
		}
		judged++
		name := doc.Metadata.Name
		// ClusterRole and Role names are <resource>-<apiVersion>[-suffix]: spell them as the template does.
		name = strings.Replace(name, baseKeys()["resource"].(string)+"-"+baseKeys()["apiVersion"].(string), "{{ .resource }}-{{ .apiVersion }}", 1)
		for _, r := range doc.Rules {
			// apiGroups `*` is a violation by itself; an rbac or composition group is one when resources
			// or verbs carry `*`.
			anyGroup := slices.Contains(r.APIGroups, "*")
			named := slices.ContainsFunc(r.APIGroups, func(g string) bool {
				return g == "rbac.authorization.k8s.io" || g == "composition.krateo.io"
			})
			if anyGroup || (named && (slices.Contains(r.Resources, "*") || slices.Contains(r.Verbs, "*"))) {
				out = append(out, doc.Kind+" "+name+": groups="+list(r.APIGroups)+" resources="+list(r.Resources)+" verbs="+list(r.Verbs))
			}
		}
	}
	// The denominator: a walk that judged nothing would read as "no wildcards".
	if judged < 4 {
		t.Fatalf("judged %d Role/ClusterRole templates, want the shipped 4 or more: the walk is not seeing the files", judged)
	}
	slices.Sort(out)
	return out
}

func list(s []string) string { return "[" + strings.Join(s, " ") + "]" }

func TestCDCStaticRolesUnscopedWildcardRatchet_812(t *testing.T) {
	t.Attr("okf-feature", "cdc-rbac-bound")
	got := unscopedWildcards(t)
	want := slices.Clone(knownUnscopedWildcards)
	slices.Sort(want)
	for _, g := range got {
		if !slices.Contains(want, g) {
			t.Errorf("NEW unscoped wildcard in a cdc Role or ClusterRole template: %s\n"+
				"#812: a composition controller must not hold * on rbac.authorization.k8s.io, composition.krateo.io or apiGroups *.", g)
		}
	}
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Errorf("knownUnscopedWildcards lists a wildcard the templates no longer carry: %s\n"+
				"#812 stage 3 has landed for it: delete this line (the list is a ratchet down to empty).", w)
		}
	}
}
