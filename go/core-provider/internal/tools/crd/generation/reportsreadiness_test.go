package generation

import (
	"testing"

	"github.com/krateo-platformops/plumbing/conditions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// A generated composition CRD carries krateo.io/reports-readiness: "true" on its own metadata. Generated
// twice for the same schema, because the second call is a cache hit and the label must not depend on
// which one ran.
func TestGenerateCRD_CarriesTheReportsReadinessLabel(t *testing.T) {
	spec := []byte(`{"type":"object","properties":{"spec":{"type":"object","properties":{"foo":{"type":"string"}}}}}`)
	gvk := schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v1-0-0", Kind: "ReportsReadinessProbe"}
	for _, pass := range []string{"cache miss", "cache hit"} {
		crd, err := GenerateCRD(spec, gvk)
		if err != nil {
			t.Fatal(err)
		}
		if got := crd.Labels[conditions.LabelReportsReadiness]; got != conditions.LabelReportsReadinessValue {
			t.Fatalf("%s: label %q = %q, want %q (labels %v)", pass, conditions.LabelReportsReadiness, got, conditions.LabelReportsReadinessValue, crd.Labels)
		}
		if !conditions.ReportsReadiness(crd.Labels) {
			t.Fatalf("%s: plumbing does not read this CRD as reporting readiness: %v", pass, crd.Labels)
		}
	}
}

func TestSyncReportsReadiness(t *testing.T) {
	crd := func(labels map[string]string) *apiextensionsv1.CustomResourceDefinition {
		return &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: "x.composition.krateo.io", Labels: labels}}
	}
	want := map[string]string{conditions.LabelReportsReadiness: "true"}
	cases := []struct {
		name       string
		live, desd map[string]string
		changed    bool
		wantLabels map[string]string
	}{
		{"missing on live is a difference", nil, want, true, want},
		{"other labels are kept", map[string]string{"a": "b"}, want, true, map[string]string{"a": "b", conditions.LabelReportsReadiness: "true"}},
		{"a wrong value is corrected", map[string]string{conditions.LabelReportsReadiness: "false"}, want, true, want},
		{"already there is no difference", want, want, false, want},
		{"a desired CRD without the label changes nothing", map[string]string{"a": "b"}, nil, false, map[string]string{"a": "b"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			live := crd(tc.live)
			if got := SyncReportsReadiness(live, crd(tc.desd)); got != tc.changed {
				t.Errorf("changed = %v, want %v", got, tc.changed)
			}
			if len(live.Labels) != len(tc.wantLabels) {
				t.Fatalf("labels = %v, want %v", live.Labels, tc.wantLabels)
			}
			for k, v := range tc.wantLabels {
				if live.Labels[k] != v {
					t.Errorf("labels = %v, want %v", live.Labels, tc.wantLabels)
				}
			}
		})
	}
}
