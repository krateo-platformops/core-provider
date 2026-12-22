package policy

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// #875: the cdc-RBAC admission policies matched `<resource>-<version>-controller`, a name nothing
// creates: the dedicated controller's ServiceAccount is `<resource>-<version>` (the Deployment, not the
// ServiceAccount, carries -controller), so the policies bounded pools only.
//
// The username a test impersonates for a dedicated controller therefore comes from the rendering path
// Deploy itself uses (deploy.ControllerServiceAccount: createRBACResources over the SHIPPED templates),
// never from a literal.

const (
	shippedRBACAssets = "helm/core-provider/assets/cdc/rbac"
	cdcFixtureKind    = "fireworksapps"
	cdcTemplate       = "helm/core-provider/templates/cdc-rbac-policy.yaml"
)

// renderedControllerUsername is system:serviceaccount:<ns>:<name of the ServiceAccount Deploy renders>.
func renderedControllerUsername(t *testing.T, ns string, version string) string {
	t.Helper()
	root, err := filepath.Abs(repoRootFromPackage)
	if err != nil {
		t.Fatal(err)
	}
	// The chart ships these templates inside `{{`...`}}` escapes and renders them with tpl, so the files
	// core-provider reads at runtime (/tmp/assets/cdc-rbac) have the escapes removed. Do the same, to a copy.
	src := filepath.Join(root, shippedRBACAssets)
	files, err := filepath.Glob(filepath.Join(src, "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no shipped templates under %s (%v)", src, err)
	}
	dir := t.TempDir()
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		body := strings.NewReplacer("{{`", "", "`}}", "").Replace(string(raw))
		if err := os.WriteFile(filepath.Join(dir, filepath.Base(f)), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sa, err := deploy.ControllerServiceAccount(ns, schema.GroupVersionResource{
		Group: "composition.krateo.io", Version: version, Resource: cdcFixtureKind,
	}, dir)
	if err != nil {
		t.Fatalf("rendering the controller ServiceAccount: %v", err)
	}
	if sa.Namespace != ns {
		t.Fatalf("rendered ServiceAccount namespace = %q, want %q", sa.Namespace, ns)
	}
	return "system:serviceaccount:" + sa.Namespace + ":" + sa.Name
}

// The rendered ServiceAccount name has no -controller suffix. This is the verification the issue rests on.
func TestRenderedControllerServiceAccountHasNoControllerSuffix_875(t *testing.T) {
	got := renderedControllerUsername(t, "krateo-system", "v1-0-0")
	if want := "system:serviceaccount:krateo-system:fireworksapps-v1-0-0"; got != want {
		t.Fatalf("rendered controller username = %q, want %q", got, want)
	}
}

func cdcPolicyUsernamePatterns(t *testing.T) []string {
	t.Helper()
	root, err := filepath.Abs(repoRootFromPackage)
	if err != nil {
		t.Fatal(err)
	}
	docs := loadChartDocuments(t, filepath.Join(root, cdcTemplate))
	var out []string
	for _, d := range docs {
		if d["kind"] != "ValidatingAdmissionPolicy" {
			continue
		}
		spec, _ := d["spec"].(map[string]any)
		conds, _ := spec["matchConditions"].([]any)
		for _, c := range conds {
			expr, _ := c.(map[string]any)["expression"].(string)
			m := regexp.MustCompile(`matches\('([^']*)'\)`).FindStringSubmatch(expr)
			if m == nil {
				t.Fatalf("no matches('...') in matchCondition %q", expr)
			}
			out = append(out, m[1])
		}
	}
	if len(out) != 2 {
		t.Fatalf("found %d username patterns, want 2 (roles and bindings)", len(out))
	}
	return out
}

// The policies' username pattern, as the chart renders it, carries deploy.CompositionVersionExpr
// verbatim (the discriminator danglingrbac.go uses), and, compiled, matches the rendered controller
// ServiceAccount and not the lookalikes. CEL's matches() is RE2, as is Go's regexp.
func TestCDCPolicyUsernamePatternMatchesRenderedServiceAccount_875(t *testing.T) {
	t.Attr("okf-feature", "cdc-rbac-bound")
	user := func(ns, sa string) string { return "system:serviceaccount:" + ns + ":" + sa }
	for _, pat := range cdcPolicyUsernamePatterns(t) {
		if !strings.Contains(pat, "-"+deploy.CompositionVersionExpr+"|") {
			t.Errorf("pattern %q does not carry -%s", pat, deploy.CompositionVersionExpr)
		}
		re := regexp.MustCompile(pat)
		for _, v := range []string{"v1-0-0", "v1-8-101", "v1-0-0-rc-1"} {
			if u := renderedControllerUsername(t, "krateo-system", v); !re.MatchString(u) {
				t.Errorf("pattern does not match the rendered controller %s", u)
			}
		}
		if !re.MatchString(user("krateo-system", "cdc-pool-alerts")) {
			t.Error("pattern does not match a pool ServiceAccount")
		}
		for _, u := range []string{
			user("krateo-system", "core-provider"),
			user("krateo-system", "snowplow-controller"),
			user("krateo-system", "modelconfigs-v1alpha2"),
			user("krateo-system", "fireworksapps"),
			"system:node:fireworksapps-v1-0-0",
		} {
			if re.MatchString(u) {
				t.Errorf("pattern matches %s, which is not a cdc", u)
			}
		}
	}
}
