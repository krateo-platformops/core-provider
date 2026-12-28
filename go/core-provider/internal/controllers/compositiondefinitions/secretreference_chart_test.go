package compositiondefinitions

import (
	"regexp"
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
)

// secretReferences.namespace and .server reach core-provider, chart-inspector and both controller ConfigMaps (dedicated
// and pool) under the names they read, each by itself; off renders nothing. By default
// the namespace rule reports and the server rule is off.
func TestShippedChart_SecretReferences(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	render := func(extra map[string]any) (map[string]string, error) {
		t.Helper()
		chrt, err := loadChartForTest(chartDir)
		if err != nil {
			t.Fatal(err)
		}
		rv, err := chartutil.ToRenderValues(chrt, extra, chartutil.ReleaseOptions{Name: "core-provider", Namespace: "krateo-system", IsInstall: true}, chartutil.DefaultCapabilities)
		if err != nil {
			return nil, err
		}
		return engine.Render(chrt, rv)
	}
	modes := func(namespace, server string) map[string]any {
		return map[string]any{"secretReferences": map[string]any{"namespace": namespace, "server": server}}
	}
	count := func(extra map[string]any, env, value string) (right, all int) {
		t.Helper()
		out, err := render(extra)
		if err != nil {
			t.Fatal(err)
		}
		for _, body := range out {
			all += len(regexp.MustCompile(`(?m)^\s*`+env+`:`).FindAllString(body, -1))
			right += len(regexp.MustCompile(`(?m)^\s*`+env+`: "`+value+`"$`).FindAllString(body, -1))
		}
		return right, all
	}
	places := map[string]int{"off": 0, "report": 4, "on": 4}
	for namespace := range places {
		for server := range places {
			for env, value := range map[string]string{pullsecret.NamespaceRule.Env: namespace, pullsecret.ServerRule.Env: server} {
				if right, all := count(modes(namespace, server), env, value); right != places[value] || all != right {
					t.Errorf("namespace=%s server=%s: %s is there %d times, %d of them right, want %d", namespace, server, env, all, right, places[value])
				}
			}
		}
	}
	for _, r := range pullsecret.Rules() {
		byDefault := map[*pullsecret.Rule]string{pullsecret.NamespaceRule: "report", pullsecret.ServerRule: "off"}[r]
		if right, all := count(nil, r.Env, byDefault); right != places[byDefault] || all != right {
			t.Errorf("by default %s is there %d times, %d of them %q, want %d", r.Env, all, right, byDefault, places[byDefault])
		}
		for _, where := range []string{"env", "cdc", "chartInspector"} {
			env := map[string]any{r.Env: "off"}
			extra := map[string]any{where: map[string]any{"env": env}}
			if where == "env" {
				extra = map[string]any{"env": env}
			}
			if _, err := render(extra); err == nil || !strings.Contains(err.Error(), r.Setting) {
				t.Errorf("%s sets %s by hand: %v, want the render to fail", where, r.Env, err)
			}
		}
	}
	for _, extra := range []map[string]any{modes("On", "off"), modes("off", "yes"), {"secretReferences": map[string]any{"mode": "on"}}} {
		if _, err := render(extra); err == nil {
			t.Errorf("%v renders", extra)
		}
	}
}
