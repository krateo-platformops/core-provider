package composition

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/helm/getter/cache"
	helm "github.com/krateo-platformops/plumbing/helm/v3"
	"k8s.io/client-go/rest"
)

// refusingHelm answers every operation with err.
type refusingHelm struct {
	helmconfig.Client
	err error
}

func (c refusingHelm) Install(context.Context, string, string, *helmconfig.InstallConfig) (*helmconfig.OperationResult, error) {
	return &helmconfig.OperationResult{HooksExcluded: 1}, c.err
}

func (c refusingHelm) Upgrade(context.Context, string, string, *helmconfig.UpgradeConfig) (*helmconfig.OperationResult, error) {
	return &helmconfig.OperationResult{HooksExcluded: 1}, c.err
}

func (c refusingHelm) Reconcile(context.Context, string, string, *helmconfig.UpgradeConfig) (*helmconfig.ReconcileResult, error) {
	return &helmconfig.ReconcileResult{Created: 1}, c.err
}

// A chart that refuses its values in this controller's own render: no operation passes the value on, the
// marks stay, and the sentence is shown for a chart on the list only.
func TestARefusalInOurOwnRenderRepeatsNoValue(t *testing.T) {
	const planted, chart = "PLANTED-value-7Q", "oci://ghcr.io/example/charts/web"
	list := filepath.Join(t.TempDir(), "charts")
	if err := os.WriteFile(list, []byte(chart+" >=1.0.0 <=1.0.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	said := func(sentence string) error {
		return fmt.Errorf("upgrade failed: %w", fmt.Errorf("%w: %w", helmconfig.ErrTemplateExecution, errors.New("execution error at (web/templates/cm.yaml:3:4): "+sentence)))
	}
	schema := fmt.Errorf("reconcile: %w", fmt.Errorf("%w: chart \"web\": - at '/v': '%s' does not match pattern '^[a-z]+$'", helmconfig.ErrValuesSchema, planted))
	other := fmt.Errorf("upgrade failed: %w", errors.New("connection refused"))
	for _, tc := range []struct {
		name, version, file string
		err, mark           error
		want                string
	}{
		{"a sentence with a value, not listed", "1.0.0", "", said(planted + " is not a size"), helmconfig.ErrTemplateExecution, "The blueprint refused these values, in web/templates/cm.yaml:3; its own text is not shown here"},
		{"a fixed sentence, another version listed", "1.0.1", list, said("choose a size"), helmconfig.ErrTemplateExecution, "The blueprint refused these values, in web/templates/cm.yaml:3; its own text is not shown here"},
		{"a fixed sentence, listed", "1.0.0", list, said("choose a size"), helmconfig.ErrTemplateExecution, "The blueprint refused these values: choose a size (web/templates/cm.yaml:3)"},
		{"the schema, listed", "1.0.0", list, schema, helmconfig.ErrValuesSchema, "the values do not satisfy the chart's values.schema.json; which one is not shown here"},
		{"control: another failure is passed on as it is", "1.0.0", list, other, other, other.Error()},
	} {
		c := publicRender{Client: refusingHelm{err: tc.err}, checkedChartsFile: tc.file}
		ac := &helmconfig.ActionConfig{ChartVersion: tc.version, Values: map[string]any{"v": planted}}
		ctx := context.Background()
		op, ierr := c.Install(ctx, "r", chart, &helmconfig.InstallConfig{ActionConfig: ac})
		up, uerr := c.Upgrade(ctx, "r", chart, &helmconfig.UpgradeConfig{ActionConfig: ac})
		rec, rerr := c.Reconcile(ctx, "r", chart, &helmconfig.UpgradeConfig{ActionConfig: ac})
		if op == nil || up == nil || rec == nil || rec.Created != 1 {
			t.Errorf("%s: what the operation did is lost: %v %v %v", tc.name, op, up, rec)
		}
		for name, err := range map[string]error{"install": ierr, "upgrade": uerr, "reconcile": rerr} {
			if err == nil || err.Error() != tc.want {
				t.Errorf("%s, %s: %v, want %q", tc.name, name, err, tc.want)
				continue
			}
			if !errors.Is(err, tc.mark) {
				t.Errorf("%s, %s: the mark of the refusal is lost", tc.name, name)
			}
			if s := fmt.Sprintf("%v %+v %s", err, err, fmt.Errorf("installing helm chart: %w", err)); strings.Contains(s, "PLANTED") {
				t.Errorf("%s, %s: a typed value is repeated: %s", tc.name, name, s)
			}
		}
	}
}

// The client a composition's pass works with is the one that words these refusals, with the list of the setting.
func TestTheHandlersHelmClientHasTheList(t *testing.T) {
	h := NewHandler(&HandlerOptions{CheckedChartsFile: "/the/list"}).(*handler)
	hc, err := h.newHelmClient(&rest.Config{Host: "http://127.0.0.1:1"}, helm.WithCache(cache.WithDir(t.TempDir())))
	if err != nil {
		t.Fatal(err)
	}
	defer hc.Close()
	if pr, ok := hc.(publicRender); !ok || pr.checkedChartsFile != "/the/list" {
		t.Errorf("client = %T %+v, want publicRender with the list", hc, hc)
	}
}

// The name of the setting and the place of the file are a contract with the chart.
func TestTheChartMountsTheListOfCheckedCharts(t *testing.T) {
	if CheckedChartsFileEnvvar != "CHECKED_CHARTS_FILE" {
		t.Fatalf("CheckedChartsFileEnvvar = %q", CheckedChartsFileEnvvar)
	}
	root := filepath.Join("..", "..", "..", "..", "helm", "core-provider")
	read := func(p string) string {
		b, err := os.ReadFile(filepath.Join(root, p))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	helpers := read("templates/_helpers.tpl")
	for _, want := range []string{"- name: CHECKED_CHARTS_FILE\n  value: /etc/krateo/checked-charts/charts", "mountPath: /etc/krateo/checked-charts\n", "optional: true"} {
		if !strings.Contains(helpers, want) {
			t.Errorf("_helpers.tpl lacks %q", want)
		}
	}
	for _, p := range []string{"assets/cdc/deployment.yaml", "assets/cdc/pool-deployment.yaml", "templates/chart-inspector/deployment.yaml"} {
		for _, want := range []string{"core-provider.checkedChartsEnv", "core-provider.checkedChartsMount", "core-provider.checkedChartsVolume"} {
			if n := strings.Count(read(p), `include "`+want+`"`); n != 1 {
				t.Errorf("%s includes %s %d times, want once", p, want, n)
			}
		}
	}
	if !strings.Contains(read("templates/checked-charts-configmap.yaml"), "\n  charts: |") {
		t.Error("the ConfigMap has no key named charts, which is the file the programs read")
	}
}
