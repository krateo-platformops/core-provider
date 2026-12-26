//go:build envtest

package composition

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/krateo-platformops/plumbing/http/response"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func schemaRefused1085(t *testing.T, n int) *failure646 {
	t.Helper()
	st := response.New(http.StatusBadRequest, fmt.Errorf("the values do not satisfy the schema"))
	st.Reason, st.Details = "ValuesSchemaViolation", &response.StatusDetails{}
	for i := range n {
		st.Details.Causes = append(st.Details.Causes, response.StatusCause{Type: "wrongType", Field: fmt.Sprintf("/f%02d", i)})
	}
	if n == 0 {
		st.Details = nil
	}
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	return &failure646{http.StatusBadRequest, string(b)}
}

// status.refusedValues comes with the refusal and goes with it, through the real runtime and a CRD that prunes what it
// doesn't declare: on a first create and on an installed composition.
func TestEnvtest_1085_RefusedValues(t *testing.T) {
	e := start636(t)
	a := e.arm(t, "refusedvalues", getter636{ann: map[string]string{}})
	i := a.inspector646(schemaRefused1085(t, 1))
	a.create646(nil)

	field := func() map[string]any {
		m, _, err := unstructured.NestedMap(a.get().Object, "status", refusedValuesField)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	one := map[string]any{"total": int64(1), "fields": []any{map[string]any{"path": "/f00", "fault": "wrongType"}}}
	check := func(when, chart string, want map[string]any) {
		t.Helper()
		a.failedPasses646(i, 3)
		if got := field(); !reflect.DeepEqual(got, want) || !a.has646("ChartRenderable", chart) {
			t.Errorf("%s: %v with %s, want %v", when, got, a.conds646(), want)
		}
	}

	stop := a.run636()
	check("a first create", "False/ValuesSchemaViolation", one)
	i.failed.Store(schemaRefused1085(t, 0))
	check("a refusal that names no field", "False/ValuesSchemaViolation", nil)
	i.failed.Store(schemaRefused1085(t, 1))
	check("again", "False/ValuesSchemaViolation", one)
	i.failed.Store(refused646(t))
	check("the templates refuse", "False/TemplateRefused", nil)
	i.failed.Store(schemaRefused1085(t, 1))
	check("and again", "False/ValuesSchemaViolation", one)
	i.failed.Store(&failure646{http.StatusInternalServerError, `{"message":"no"}`})
	check("no verdict", "False/InspectorUnavailable", nil)

	i.failed.Store(schemaRefused1085(t, 25))
	a.failedPasses646(i, 3)
	if m := field(); m["total"] != int64(25) || len(m["fields"].([]any)) != maxRefusedValues {
		t.Errorf("25 faults: %v", m)
	}
	i.failed.Store(nil)
	waitUntil(t, "the install", 120*time.Second, func() bool {
		return a.has646("Synced", "True/ReconcileSuccess") && a.history() == "1:deployed"
	})
	if got := field(); got != nil {
		t.Errorf("accepted: %v", got)
	}

	i.failed.Store(schemaRefused1085(t, 1))
	a.edit(func(u *unstructured.Unstructured) { _ = unstructured.SetNestedField(u.Object, "v2", "spec", "k") })
	check("an installed composition", "False/ValuesSchemaViolation", one)
	i.failed.Store(nil)
	waitUntil(t, "the upgrade", 120*time.Second, func() bool { return a.has646("ChartRenderable", "True/Renderable") })
	if got := field(); got != nil {
		t.Errorf("accepted again: %v", got)
	}
	stop()
}
