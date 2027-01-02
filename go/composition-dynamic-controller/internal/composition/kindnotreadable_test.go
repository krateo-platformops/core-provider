package composition

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/chartinspector"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/conditionreason"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// chart-inspector may not read a kind yet: that says nothing about the composition, so it is treated as no answer.
// The control is a 503 without the reason, which is a failure of chart-inspector.
func TestAKindThatIsNotReadableYetAssessesNothing(t *testing.T) {
	t.Attr("okf-feature", "chart-inspector-kinds")
	rbacComplete := metav1.Condition{Type: "RBACComplete", Status: metav1.ConditionTrue, Reason: "Complete", Message: "last pass", LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Hour))}
	for _, tc := range []struct {
		name, reason string
		waits        bool
	}{
		{"not readable yet", "KindNotReadableYet", true}, // the literal chart-inspector pins
		{"another 503", "ServiceUnavailable", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(chartinspector.CapabilitiesHeader, chartinspector.CapabilityPublicErrors)
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","code":503,"reason":"` + tc.reason + `","message":"waiting until chart-inspector may read widgets.example.com"}`))
			}))
			defer srv.Close()
			mg := fireworkFor577(t, rbacComplete, condition.Available())
			err := rbacFailureFrom(t, mg, srv.URL)
			if got := chartinspector.IsNoAssessment(err); got != tc.waits {
				t.Errorf("IsNoAssessment = %v, want %v", got, tc.waits)
			}
			if keep, _ := keepReadyWhileInspectorUnreachable(mg, err, time.Now()); keep != tc.waits {
				t.Errorf("Ready is kept: %v, want %v", keep, tc.waits)
			}
			if rc := condOf(mg, "RBACComplete"); (rc.Message == "last pass") != tc.waits {
				t.Errorf("RBACComplete = %+v", rc)
			}
			cr := condOf(mg, conditionreason.TypeChartRenderable)
			if cr == nil || cr.Reason != conditionreason.ChartInspectorUnavailable.String() {
				t.Fatalf("ChartRenderable = %+v", cr)
			}
			if got := strings.HasPrefix(cr.Message, "waiting until chart-inspector may read widgets.example.com"); got != tc.waits {
				t.Errorf("message = %q", cr.Message)
			}

			// A first create waits: no Ready of its own, and no verdict.
			first := fireworkFor577(t)
			err = rbacFailureFrom(t, first, srv.URL)
			conds, err := createFailedOnDerivedRBAC(context.Background(), first, err, time.Now())
			if err == nil {
				t.Error("the create is not repeated")
			}
			for _, c := range conds {
				if c.Type == condition.TypeReady {
					t.Errorf("a first create is given %+v", c)
				}
			}
		})
	}
}
