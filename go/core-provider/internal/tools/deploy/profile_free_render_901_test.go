package deploy

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/internal/tools/objects/templates"
)

// profileFreeChartSets are the chart values that reach the controller's Deployment and env ConfigMap
// through the places a ControllerProfile can override (#901): GOMEMLIMIT, the helm timeout, HELM_MAX_HISTORY
// and the resync interval.
var profileFreeChartSets = map[string]map[string]any{
	"defaults":              nil,
	"goMemLimit limit":      {"cdc": map[string]any{"goMemLimit": "limit"}},
	"goMemLimit literal":    {"cdc": map[string]any{"goMemLimit": "192MiB"}},
	"goMemLimit off":        {"cdc": map[string]any{"goMemLimit": ""}},
	"chart resync, workers": {"cdc": map[string]any{"workers": 3, "resyncInterval": "5m"}},
	"helm timeout":          {"cdc": map[string]any{"helmTimeout": "30m"}},
	"env max history":       {"cdc": map[string]any{"env": map[string]any{"HELM_MAX_HISTORY": "5", "COMPOSITION_CONTROLLER_DEBUG": "true"}}},
}

// renderProfileFree renders every chart value set's Deployment and env ConfigMap for a definition that
// references no profile, through the production value functions, as one text.
func renderProfileFree(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(profileFreeChartSets)) {
		cms := templateConfigMaps(t, renderShippedChart(t, profileFreeChartSets[name]))
		render := func(asset, file string, extra []any) string {
			vals := baseKeys()
			for i := 0; i < len(extra); i += 2 {
				vals[extra[i].(string)] = extra[i+1]
			}
			out, err := templates.Template(cms[asset].Data[file]).Render(vals)
			if err != nil {
				t.Fatalf("%s %s: %v", name, file, err)
			}
			return string(out)
		}
		dep := func(o DeployOptions) []any {
			v, err := cdcDeploymentValues("sa", o, map[string]string{"A": "b"})
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
		for _, c := range []struct {
			label string
			o     DeployOptions
		}{{"none", DeployOptions{}}, {"tuned", DeployOptions{Controller: tunedController(), ApiRefName: "api"}}} {
			fmt.Fprintf(&b, "##### %s / deployment / %s\n%s\n", name, c.label, render("cdc-deployment", "deployment.yaml", dep(c.o)))
			fmt.Fprintf(&b, "##### %s / configmap / %s\n%s\n", name, c.label, render("cdc-configmap", "configmap.yaml", envConfigMapValues("sa", "ns", c.o)))
		}
		fmt.Fprintf(&b, "##### %s / configmap / pool member\n%s\n", name, render("cdc-configmap", "configmap.yaml", envConfigMapValues("sa", "ns", DeployOptions{Pool: "general", Controller: tunedController()})))
		fmt.Fprintf(&b, "##### %s / identity\n%s\n", name, render("cdc-deployment", "deployment.yaml", deploymentIdentityValues("sa", "api")))
		pool := PoolOptions{Namespace: "ns", Assets: PoolAssets{AuthnURL: "http://authn"}}
		fmt.Fprintf(&b, "##### %s / pool configmap\n%s\n", name, render("cdc-configmap", "pool-configmap.yaml", poolConfigMapValues(pool, "general", PoolSizing{Workers: 4})))
		fmt.Fprintf(&b, "##### %s / pool deployment\n%s\n", name, render("cdc-deployment", "pool-deployment.yaml", poolDeploymentValues(pool, "general", `{"limits":{}}`, map[string]string{"A": "b"})))
	}
	return b.String()
}

const profileFreeGolden = "testdata/profile-free-render-901.golden"

// A definition that references no profile renders the controller byte-for-byte as it did before
// ControllerProfile existed (#901). The golden was captured from the code BEFORE the change.
func TestRenderWithoutAProfileIsByteIdentical(t *testing.T) {
	got := renderProfileFree(t)
	if os.Getenv("UPDATE_PROFILE_FREE_GOLDEN") != "" {
		if err := os.WriteFile(profileFreeGolden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(profileFreeGolden)
	if err != nil {
		t.Fatal(err)
	}
	if len(want) < 10000 {
		t.Fatalf("the golden is %d bytes: it would pass vacuously", len(want))
	}
	if got != string(want) {
		t.Errorf("the render without a profile changed; first difference near: %s", firstDiff(got, string(want)))
	}
}

func firstDiff(a, b string) string {
	n := min(len(a), len(b))
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			lo := max(0, i-120)
			return fmt.Sprintf("got %q want %q", a[lo:min(len(a), i+120)], b[lo:min(len(b), i+120)])
		}
	}
	return fmt.Sprintf("lengths %d vs %d", len(a), len(b))
}
