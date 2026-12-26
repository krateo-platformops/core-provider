package composition

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// A child whose chart refused its values never gets ready by itself, and the parent says so, with the reason and
// without the child's message (#1088).
func TestRollup_SaysWhenAChildIsRefusedForGood(t *testing.T) {
	const wait = " (%: does not resolve by itself)"
	child := func(name, ready, status, reason string) *unstructured.Unstructured {
		u := namedKrateoCR(name, "False", ready, true)
		conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
		conds = append(conds, map[string]any{"type": "ChartRenderable", "status": status, "reason": reason, "message": "users[3] has the value secret-4711"})
		if err := unstructured.SetNestedSlice(u.Object, conds, "status", "conditions"); err != nil {
			t.Fatal(err)
		}
		return u
	}
	for _, tc := range []struct {
		name, ready, status, reason, want string
	}{
		{"the templates refused", "Unavailable", "False", "TemplateRefused", wait},
		{"the schema refused", "Unavailable", "False", "ValuesSchemaViolation", wait},
		{"control: chart-inspector is down", "Unavailable", "False", "InspectorUnavailable", ""},
		{"control: the kind comes with its CRD", "Unavailable", "False", "UnservedKind", ""},
		{"control: the chart renders", "Unavailable", "True", "Renderable", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mg := &unstructured.Unstructured{Object: map[string]any{}}
			objs := []runtime.Object{child("z", tc.ready, tc.status, tc.reason)}
			setManaged(mg, krateoRef("a"), krateoRef("b"), krateoRef("c"), krateoRef("z"))
			for _, n := range []string{"a", "b", "c"} {
				objs = append(objs, namedKrateoCR(n, "False", "Unavailable", true))
			}
			v := (&handler{}).rollupManagedChildren(context.Background(), fakeDynWith(objs...), mg)
			if v.ready || v.reason != "Unavailable" || len(v.failing) != 4 {
				t.Fatalf("ready=%v reason=%q failing=%v, want Unavailable with four", v.ready, v.reason, v.failing)
			}
			id, at := childID(krateoRef("z")), 3
			if tc.want != "" {
				id, at = id+strings.ReplaceAll(tc.want, "%", tc.reason), 0
			}
			if v.failing[at] != id {
				t.Errorf("failing = %q, want %q at %d", v.failing, id, at)
			}
			if tc.want != "" && !strings.Contains(v.message, id) {
				t.Errorf("the message does not say it: %s", v.message)
			}
			if strings.Contains(v.message, "4711") {
				t.Errorf("the child's message is in the parent's: %s", v.message)
			}
		})
	}
}
