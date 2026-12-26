package chartinspector

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const planted = "PLANTED-value-7Q"

// The literal is a contract with chart-inspector (internal/handlers.CapabilityPublicErrors).
func TestCapabilityPublicErrorsIsTheContractLiteral(t *testing.T) {
	if CapabilityPublicErrors != "public-errors" {
		t.Fatalf("CapabilityPublicErrors = %q", CapabilityPublicErrors)
	}
}

func TestOnlyAnAnnouncedTextIsShown(t *testing.T) {
	status := func(msg string) string {
		return fmt.Sprintf(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":%q,"reason":"TemplateRefused","code":400}`, msg)
	}
	const announcedBoth = "chart-digest," + CapabilityPublicErrors
	for _, tc := range []struct {
		name, capabilities, body, want string
	}{
		{"announced", announcedBoth, status("The blueprint refused these values: choose a size"), "The blueprint refused these values: choose a size"},
		{"announced with blanks", " chart-digest , public-errors ", status("choose a size"), "choose a size"},
		{"an older inspector, a template", "chart-digest", status("execution error at (web/templates/x.yaml:3:4): " + planted), "chart template failed at web/templates/x.yaml:3; its text is not shown here"},
		{"an older inspector, a schema", "chart-digest", status("at '/v': '" + planted + "' does not match pattern '^[a-z]+$'"), "its text is not shown here, "},
		{"no header at all", "", status(planted), "its text is not shown here, "},
		{"a similar word", "public-errors-not", status(planted), "its text is not shown here, "},
		{"announced, not a Status", announcedBoth, "404 " + planted, "its text is not shown here, "},
		{"announced, a Status without message", announcedBoth, `{"kind":"Status","x":"` + planted + `"}`, "its text is not shown here, "},
		{"nothing", announcedBoth, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.capabilities != "" {
					w.Header().Set(CapabilitiesHeader, tc.capabilities)
				}
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			c := NewChartInspector(srv.URL)
			_, err := c.Resources(context.Background(), Parameters{CompositionName: "a", CompositionNamespace: "b", CompositionVersion: "c", CompositionResource: "d", CompositionDefinitionName: "e", CompositionDefinitionNamespace: "f", ReleaseName: "g"})
			se, ok := AsStatusError(err)
			if !ok {
				t.Fatalf("premise: %v", err)
			}
			if d := se.Detail(); !strings.HasPrefix(d, tc.want) || (tc.want == "") != (d == "") {
				t.Errorf("Detail = %q, want it to start with %q", d, tc.want)
			}
			for _, s := range []string{se.Detail(), se.Error(), fmt.Sprintf("%v", err)} {
				if strings.Contains(s, planted) {
					t.Errorf("a typed value is repeated: %q", s)
				}
			}
		})
	}
}
