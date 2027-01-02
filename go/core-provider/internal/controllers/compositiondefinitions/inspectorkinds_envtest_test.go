//go:build envtest

package compositiondefinitions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/internal/controllers/inspectorkinds"
	"github.com/krateo-platformops/core-provider/internal/tools/chart"
	crdutils "github.com/krateo-platformops/core-provider/internal/tools/crd/generation"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
)

// With chartInspector.kinds.mode on, no controller starts before chart-inspector may read its Kind, neither by Create
// nor by Update. The role cannot be written here, because the chart's binding to it is missing.
// CONTROL: with the mode off both go past that step.
func TestEnvtest_NoControllerBeforeChartInspectorMayReadItsKind(t *testing.T) {
	t.Attr("okf-feature", "chart-inspector-kinds")
	const role = "ci-krateo-system-crds"
	ctx := context.Background()
	cl, dyn, cfg := startAddEnvConfig(t)
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: cl.Scheme(), Metrics: metricsserver.Options{BindAddress: "0"}})
	if err != nil {
		t.Fatal(err)
	}
	keeper, err := inspectorkinds.Setup(mgr, inspectorkinds.Options{Mode: inspectorkinds.On, Role: role, SkipNameValidation: ptr.To(true)}, logging.NewNopLogger())
	if err != nil {
		t.Fatal(err)
	}
	tgz := versionedChartTGZ(t, "1.0.0")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(tgz) }))
	defer srv.Close()
	cr := &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Name: "widget", Namespace: "default"}}
	cr.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: srv.URL + "/widget.tgz", Version: "1.0.0"}
	if err := cl.Create(ctx, cr); err != nil {
		t.Fatal(err)
	}
	pkg, dir, err := chart.ChartInfoFromSpec(ctx, dyn, cr.Spec.Chart, "default")
	if err != nil {
		t.Fatal(err)
	}
	gvk, err := chart.ChartGroupVersionKind(pkg, dir)
	if err != nil {
		t.Fatal(err)
	}
	schema, err := chart.ChartJsonSchema(pkg, dir)
	if err != nil {
		t.Fatal(err)
	}
	crd, err := crdutils.GenerateCRD(schema, gvk)
	if err != nil {
		t.Fatal(err)
	}

	for name, start := range map[string]func(e *external) error{
		"Create": func(e *external) error { return e.Create(ctx, cr.DeepCopy()) },
		"Update": func(e *external) error {
			_, err := e.deployController(ctx, cr.DeepCopy(), gvk, crd.DeepCopy(), schema, logging.NewNopLogger())
			return err
		},
	} {
		for _, on := range []bool{true, false} {
			e := newExternal(cl, dyn)
			e.mgmtDynamic = dyn
			if on {
				e.inspectorKinds = keeper
			}
			err := func() (err error) {
				defer func() {
					if r := recover(); r != nil && !on {
						err = nil // past the step; this external has no client for the rest
					} else if r != nil {
						panic(r)
					}
				}()
				return start(e)
			}()
			if named := err != nil && strings.Contains(err.Error(), role); named != on {
				t.Errorf("%s, mode on %v: %v", name, on, err)
			}
			var ds appsv1.DeploymentList
			if err := cl.List(ctx, &ds); err != nil {
				t.Fatal(err)
			}
			if on && len(ds.Items) != 0 {
				t.Errorf("%s started a controller", name)
			}
		}
	}
}
