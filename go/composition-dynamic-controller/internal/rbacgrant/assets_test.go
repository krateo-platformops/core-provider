package rbacgrant

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The cdc RBAC assets are Go templates inside a Helm chart, so a YAML mistake in one is invisible to the
// chart's own checks and shows only when core-provider renders it. This parses every one (with the
// {{`{{ .x }}`}} placeholders filled) and asserts the rule the wait path needs: a comment glued to the end of a
// flow sequence (`]# ...`) once swallowed the line without an error from any other test.

var placeholder = regexp.MustCompile("\\{\\{`\\{\\{[^`]*\\}\\}`\\}\\}")

// controlLine is a whole line holding only an if, else or end action: dropped, so both branches are parsed.
var controlLine = regexp.MustCompile("(?m)^[ \\t]*\\{\\{`\\{\\{-?\\s*(if|else|end)[^`]*\\}\\}`\\}\\}[ \\t]*\\n")

type rbacRule struct {
	APIGroups     []string `json:"apiGroups"`
	Resources     []string `json:"resources"`
	Verbs         []string `json:"verbs"`
	ResourceNames []string `json:"resourceNames"`
}

type rbacAsset struct {
	Kind  string     `json:"kind"`
	Rules []rbacRule `json:"rules"`
}

func TestCDCRBACAssetsParse(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(repoRoot, "helm/core-provider/assets/cdc/rbac/*.yaml"))
	if err != nil || len(files) < 5 {
		t.Fatalf("found %d assets (%v): the glob measures nothing", len(files), err)
	}
	parsed := map[string]rbacAsset{}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		text := placeholder.ReplaceAllString(controlLine.ReplaceAllString(string(raw), ""), "x")
		if strings.Contains(text, "{{") {
			t.Errorf("%s: a template action the test does not fill: %s", f, text[strings.Index(text, "{{"):][:40])
			continue
		}
		var a rbacAsset
		if err := yaml.Unmarshal([]byte(text), &a); err != nil {
			t.Errorf("%s does not parse: %v", f, err)
			continue
		}
		parsed[filepath.Base(f)] = a
		for _, line := range strings.Split(string(raw), "\n") {
			if !strings.HasPrefix(strings.TrimSpace(line), "#") && strings.Contains(line, "]#") {
				t.Errorf("%s: a comment glued to a value: %q", f, line)
			}
		}
		if filepath.Base(f) == "clusterrole.yaml" && !strings.HasSuffix(string(raw), "\n") {
			t.Errorf("%s does not end with a newline: the next appended line joins the last", f)
		}
	}
	cr := parsed["clusterrole.yaml"]
	if cr.Kind != "ClusterRole" {
		t.Fatalf("clusterrole.yaml parsed as %q", cr.Kind)
	}
	found := false
	for _, r := range cr.Rules {
		if len(r.ResourceNames) == 1 && r.ResourceNames[0] == HeartbeatLeaseName {
			found = len(r.Verbs) == 1 && r.Verbs[0] == "get" && len(r.Resources) == 1 && r.Resources[0] == "leases" &&
				len(r.APIGroups) == 1 && r.APIGroups[0] == "coordination.k8s.io"
		}
	}
	if !found {
		t.Errorf("the cdc ClusterRole has no get-only rule on Lease %s: %+v", HeartbeatLeaseName, cr.Rules)
	}
	// Control: the last rule before ours still parsed, so a swallowed line would have been missed above.
	last := cr.Rules[len(cr.Rules)-2]
	if len(last.Verbs) != 3 || last.Resources[0] != "configmaps" {
		t.Errorf("control: the rule before the lease rule is %+v", last)
	}
}
