package conditionreason

import (
	"strings"
	"testing"
)

// The portal shows a reason's Action as the next step; a row without one shows only the raw message.
// Healthy and deliberate rows carry one too ("Nothing to do: ..."), so no row ships without it.
func TestEveryReasonHasAnAction(t *testing.T) {
	rows := Table()
	if len(rows) == 0 {
		t.Fatal("Table() returned no rows: the guard would pass vacuously")
	}
	for _, r := range rows {
		if strings.TrimSpace(r.Action()) == "" {
			t.Errorf("%s/%s/%s: Action is empty; write the next step (\"Nothing to do: ...\" for a healthy or deliberate state)",
				r.Type(), r.Status(), r)
		}
	}
}
