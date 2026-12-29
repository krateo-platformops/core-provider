package compositiondefinitions

import (
	"fmt"
	"github.com/krateo-platformops/core-provider/internal/tools/auditrec"

	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/core-provider/internal/tools/rbacgrant"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"go.opentelemetry.io/otel"
	"k8s.io/client-go/dynamic"
	ctrl "sigs.k8s.io/controller-runtime"
)

// SetupRBACGranterFromConfig is main's single call: it parses the two settings (the mode and the
// exceptions JSON), and registers the granter when the mode is not off (shadow or write). An unknown mode or malformed
// exceptions is an error, so the process does not start rather than run in a mode nobody chose.
//
// It reaches chart-inspector at the URL every cdc is given (URL_CHART_INSPECTOR in the cdc ConfigMap
// template), so the granter asks the same service the cdc asks today.
func SetupRBACGranterFromConfig(mgr ctrl.Manager, audit *auditrec.Recorder, modeStr, pruneStr, exceptionsJSON string, log logging.Logger) error {
	mode, err := rbacgrant.ParseMode(modeStr)
	if err != nil {
		return err
	}
	// The prune switch is validated whatever the mode: a typo in rbacGranter.prune is refused at startup
	// even while the granter itself is off, so it cannot sit there waiting to be read as "on".
	prune, err := rbacgrant.ParsePruneMode(pruneStr)
	if err != nil {
		return err
	}
	if !mode.Enabled() {
		return nil
	}
	exceptions, err := rbacgrant.ParseExceptions(exceptionsJSON)
	if err != nil {
		return err
	}
	url, err := deploy.ChartInspectorURLFromConfigmapTemplate(CDCtemplateConfigmapPath)
	if err != nil {
		return fmt.Errorf("the rbac granter cannot find chart-inspector: %w", err)
	}
	log.Info("RBAC granter enabled", "mode", string(mode), "prune", string(prune), "exceptions", len(exceptions), "chartInspector", url)
	return SetupRBACGranter(mgr, dynamic.NewForConfigOrDie(mgr.GetConfig()), RBACGranterOptions{
		Mode: mode, Prune: prune, RestConfig: mgr.GetConfig(), Exceptions: exceptions, InspectorURL: url,
		LeaseNamespace: ManagementNamespace, MeterProvider: otel.GetMeterProvider(), Audit: audit,
	}, log)
}
