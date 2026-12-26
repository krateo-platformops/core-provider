package composition

import (
	"context"
	"errors"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/checkedcharts"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	helm "github.com/krateo-platformops/plumbing/helm/v3"
	"github.com/krateo-platformops/plumbing/kubeutil/errortext"
	"k8s.io/client-go/rest"
)

// CheckedChartsFileEnvvar names the mounted list of charts whose own `fail` sentences may be shown. A CONTRACT
// with the chart (assets/cdc); each side pins the literal in a test.
const CheckedChartsFileEnvvar = "CHECKED_CHARTS_FILE"

// newHelmClient is the one place this controller gets a helm client from.
func (h *handler) newHelmClient(cfg *rest.Config, opts ...helm.ClientOption) (helmconfig.Client, error) {
	hc, err := helm.NewClient(cfg, opts...)
	if err != nil {
		return nil, err
	}
	return publicRender{Client: hc, checkedChartsFile: h.checkedChartsFile}, nil
}

// publicRender is the helm client of a pass, except that the error of a chart that refused its values has a
// text others may read: conditions, events, spans and the log of this controller repeat it. chart-inspector
// does the same for its answers; this is the same chart rendered here.
//
// Only the two refusals are touched (helmconfig.ErrTemplateExecution, helmconfig.ErrValuesSchema). The
// original stays reachable for errors.Is and errors.As.
type publicRender struct {
	helmconfig.Client
	checkedChartsFile string
}

func (c publicRender) Install(ctx context.Context, release, chartRef string, cfg *helmconfig.InstallConfig) (*helmconfig.OperationResult, error) {
	op, err := c.Client.Install(ctx, release, chartRef, cfg)
	return op, c.public(err, chartRef, cfg.ActionConfig)
}

func (c publicRender) Upgrade(ctx context.Context, release, chartRef string, cfg *helmconfig.UpgradeConfig) (*helmconfig.OperationResult, error) {
	op, err := c.Client.Upgrade(ctx, release, chartRef, cfg)
	return op, c.public(err, chartRef, cfg.ActionConfig)
}

func (c publicRender) Reconcile(ctx context.Context, release, chartRef string, cfg *helmconfig.UpgradeConfig) (*helmconfig.ReconcileResult, error) {
	res, err := c.Client.Reconcile(ctx, release, chartRef, cfg)
	return res, c.public(err, chartRef, cfg.ActionConfig)
}

func (c publicRender) public(err error, chartRef string, ac *helmconfig.ActionConfig) error {
	switch {
	case errors.Is(err, helmconfig.ErrValuesSchema):
		return errortext.NewError(checkedcharts.SchemaRefused, err)
	case errors.Is(err, helmconfig.ErrTemplateExecution):
		list, _ := checkedcharts.FromFile(c.checkedChartsFile) // what it cannot read is logged at start
		if ac == nil {
			ac = &helmconfig.ActionConfig{}
		}
		return errortext.NewError(list.TemplateRefused(err, chartRef, ac.ChartName, ac.ChartVersion, ac.Values), err)
	}
	return err
}
