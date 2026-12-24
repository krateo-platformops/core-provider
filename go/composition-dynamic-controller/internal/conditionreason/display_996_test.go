package conditionreason

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
)

// displayProblem says what is wrong with a row's display, or "" (#996): a row of a condition other than
// Ready declares one of the four values, and a Ready row declares none (its verdict is the answer).
func displayProblem(condType string, d Display) string {
	if condType == "Ready" {
		if d != "" {
			return "a Ready row has a verdict, not a display"
		}
		return ""
	}
	if d == "" {
		return "no display"
	}
	if !slices.Contains(Displays, d) {
		return "display " + string(d) + " is not one of none, info, warning, error"
	}
	return ""
}

func TestDisplayProblemRefusesWhatItShould(t *testing.T) {
	for _, c := range []struct {
		typ  string
		d    Display
		want bool
	}{
		{TypeChartRenderable, DisplayNone, false}, {TypeChartRenderable, DisplayInfo, false},
		{TypeChartRenderable, DisplayWarning, false}, {TypeChartRenderable, DisplayError, false},
		{"Synced", DisplayInfo, false}, {"Ready", "", false},
		{TypeChartRenderable, "", true}, {TypeChartRenderable, "loud", true}, {TypeChartRenderable, "Warning", true},
		{"Ready", DisplayNone, true}, {"Ready", DisplayError, true},
	} {
		if got := displayProblem(c.typ, c.d) != ""; got != c.want {
			t.Errorf("displayProblem(%s, %q) refused = %v, want %v", c.typ, c.d, got, c.want)
		}
	}
}

// Every non-Ready row declares its display with the reason, so a new reason cannot be added without one.
func TestEveryReasonDeclaresItsDisplayExactlyWhenItIsNotReady(t *testing.T) {
	rows, notReady := 0, 0
	for _, r := range Table() {
		rows++
		if r.Type() != "Ready" {
			notReady++
		}
		if p := displayProblem(r.Type(), r.Display()); p != "" {
			t.Errorf("%s/%s/%s: %s", r.Type(), r.Status(), r, p)
		}
	}
	if notReady < 30 || notReady == rows {
		t.Fatalf("%d non-Ready rows of %d: the table is not being read", notReady, rows)
	}
}

// The committed JSON carries each non-Ready entry's display at entry level, next to verdict, equal to
// the registry's; a Ready entry has none; verdict stays null where the rollup does not read; and the
// schema version did not move (the field is additive).
func TestReadyReasonsJSONCarriesTheDisplay(t *testing.T) {
	raw, err := os.ReadFile("../../../../docs/ready-reasons.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		SchemaVersion int                          `json:"schemaVersion"`
		Reasons       []map[string]json.RawMessage `json:"reasons"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if f.SchemaVersion != 1 {
		t.Errorf("schemaVersion %d: the display is additive, the version stays 1", f.SchemaVersion)
	}
	want := map[string]Display{}
	for _, r := range Table() {
		k := r.Type() + "/" + string(r.Status()) + "/" + r.String()
		if r.ReasonFrom() != "" { // its entry has no reason of its own
			k = r.Type() + "/" + string(r.Status()) + "/"
		}
		if old, ok := want[k]; ok && old != r.Display() {
			t.Errorf("%s: two writers declare different displays (%q, %q)", k, old, r.Display())
		}
		want[k] = r.Display()
	}
	seen := 0
	for _, e := range f.Reasons {
		var cond, reason, status string
		_ = json.Unmarshal(e["condition"], &cond)
		_ = json.Unmarshal(e["reason"], &reason)
		_ = json.Unmarshal(e["status"], &status)
		k := cond + "/" + status + "/" + reason
		raw, has := e["display"]
		if cond == "Ready" {
			if has {
				t.Errorf("%s: a Ready entry carries a display", k)
			}
			continue
		}
		seen++
		var d Display
		if !has || json.Unmarshal(raw, &d) != nil {
			t.Errorf("%s: no display", k)
			continue
		}
		if p := displayProblem(cond, d); p != "" {
			t.Errorf("%s: %s", k, p)
		}
		if d != want[k] {
			t.Errorf("%s: display %q, the registry declares %q", k, d, want[k])
		}
	}
	if seen < 30 {
		t.Fatalf("only %d non-Ready entries read", seen)
	}
}
