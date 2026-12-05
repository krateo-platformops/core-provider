package compositionmirror

import (
	"testing"

	"github.com/krateo-platformops/plumbing/labels"
)

// A recorded owner is still authoritative while another definition is unknown.
func TestAttribution_822_RecordedOwnerUnaffected(t *testing.T) {
	c := candidates{unknown: []string{"x"}}
	u := inst("c", "")
	u.SetLabels(map[string]string{
		labels.CompositionDefinitionNameLabel: "a", labels.CompositionDefinitionNamespaceLabel: sharedNS,
		labels.CompositionVersionLabel: testGVR.Version})
	if v := attribute(u, c); !v.attributed || !v.recorded || v.owner.Name != "a" {
		t.Errorf("a recorded owner must be honoured, got %+v", v)
	}
}
