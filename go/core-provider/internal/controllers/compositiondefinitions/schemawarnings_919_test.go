package compositiondefinitions

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/plumbing/crdgen"
)

// #919: status.schemaWarnings, the complete list behind the SchemaFullyEnforced condition.

func TestSchemaWarnings_DedupesOnTheExactTriple(t *testing.T) {
	other := wDropped
	other.Message = "a different message"
	st := schemaWarningsStatus([]crdgen.Warning{wDropped, wDropped, other, wLoosened, wLoosened})
	if len(st.Warnings) != 3 || st.Dropped != 0 {
		t.Fatalf("got %+v, want 3 entries (same path+kind, different message stays) and dropped 0", st)
	}
	// Same path and message, different kind, is a different warning.
	kinds := schemaWarningsStatus([]crdgen.Warning{
		{Path: "p", Kind: crdgen.KindConstraintDropped, Message: "m"},
		{Path: "p", Kind: crdgen.KindStructureLoosened, Message: "m"},
	})
	if len(kinds.Warnings) != 2 {
		t.Fatalf("kind is part of the identity, got %+v", kinds)
	}
}

func TestSchemaWarnings_SortedByPathKindMessage(t *testing.T) {
	in := []crdgen.Warning{
		{Path: "b", Kind: "A", Message: "x"},
		{Path: "a", Kind: "B", Message: "y"},
		{Path: "a", Kind: "B", Message: "x"},
		{Path: "a", Kind: "A", Message: "z"},
		{Path: "", Kind: "Z", Message: "whole"},
	}
	rev := make([]crdgen.Warning, len(in))
	for i := range in {
		rev[len(in)-1-i] = in[i]
	}
	want := "|Z|whole;a|A|z;a|B|x;a|B|y;b|A|x"
	for _, w := range [][]crdgen.Warning{in, rev} {
		var got []string
		for _, e := range schemaWarningsStatus(w).Warnings {
			got = append(got, e.Path+"|"+e.Kind+"|"+e.Message)
		}
		if strings.Join(got, ";") != want {
			t.Fatalf("order = %s, want %s", strings.Join(got, ";"), want)
		}
	}
}

func TestSchemaWarnings_EveryKindAndMessageWithoutPathPrefix(t *testing.T) {
	st := schemaWarningsStatus([]crdgen.Warning{wDropped, wLoosened, wStamp, wNarrowed, {Kind: crdgen.KindConventionConflict, Message: "whole-CRD note"}})
	if len(st.Warnings) != 5 {
		t.Fatalf("every kind is listed, got %+v", st)
	}
	byKind := map[string]v1alpha1.SchemaWarning{}
	for _, w := range st.Warnings {
		byKind[w.Kind] = w
		if w.Path != "" && strings.HasPrefix(w.Message, w.Path+": ") {
			t.Errorf("message %q carries the path prefix", w.Message)
		}
	}
	for _, k := range []crdgen.WarningKind{crdgen.KindConstraintDropped, crdgen.KindStructureLoosened, crdgen.KindParentDefaulted, crdgen.KindAcceptanceNarrowed, crdgen.KindConventionConflict} {
		if _, ok := byKind[string(k)]; !ok {
			t.Errorf("kind %s missing", k)
		}
	}
	if got := byKind["ConstraintDropped"]; got.Path != wDropped.Path || got.Message != wDropped.Message {
		t.Errorf("entry = %+v, want path %q and message %q verbatim", got, wDropped.Path, wDropped.Message)
	}
	if got := byKind["ConventionConflict"]; got.Path != "" || got.Message != "whole-CRD note" {
		t.Errorf("whole-CRD entry = %+v", got)
	}
}

func TestSchemaWarnings_BoundedAt256WithDropped(t *testing.T) {
	ws := manyLosing(300)
	st := schemaWarningsStatus(ws)
	if len(st.Warnings) != 256 || st.Dropped != 44 {
		t.Fatalf("got %d listed, dropped %d; want 256 and 44", len(st.Warnings), st.Dropped)
	}
	if st.Warnings[255].Path != "spec.f255" {
		t.Errorf("the cut is not at the sorted prefix: last = %s", st.Warnings[255].Path)
	}
	exact := schemaWarningsStatus(ws[:256])
	if len(exact.Warnings) != 256 || exact.Dropped != 0 {
		t.Fatalf("exactly 256: got %d, dropped %d", len(exact.Warnings), exact.Dropped)
	}
	// Dropped counts after dedupe: 300 raw with 100 duplicates is 200 listed.
	dup := append(append([]crdgen.Warning{}, ws[:200]...), ws[:100]...)
	if st := schemaWarningsStatus(dup); len(st.Warnings) != 200 || st.Dropped != 0 {
		t.Fatalf("dedupe before the bound: got %d, dropped %d", len(st.Warnings), st.Dropped)
	}
}

// A clean render is PRESENT and empty, and on the wire an empty array, never null.
func TestSchemaWarnings_CleanIsPresentEmptyAndSerializesAsArray(t *testing.T) {
	for _, in := range [][]crdgen.Warning{nil, {}} {
		st := schemaWarningsStatus(in)
		if st == nil || st.Warnings == nil || len(st.Warnings) != 0 || st.Dropped != 0 {
			t.Fatalf("clean render = %+v, want present, non-nil empty, dropped 0", st)
		}
		b, err := json.Marshal(v1alpha1.CompositionDefinitionStatus{SchemaWarnings: st})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), `"schemaWarnings":{"warnings":[],"dropped":0}`) {
			t.Fatalf("wire form = %s, want an empty array", b)
		}
		var back v1alpha1.CompositionDefinitionStatus
		if err := json.Unmarshal(b, &back); err != nil {
			t.Fatal(err)
		}
		if back.SchemaWarnings == nil || back.SchemaWarnings.Warnings == nil {
			t.Fatalf("round trip lost present-and-empty: %+v", back.SchemaWarnings)
		}
	}
	// Absent stays absent on the wire.
	b, _ := json.Marshal(v1alpha1.CompositionDefinitionStatus{})
	if strings.Contains(string(b), "schemaWarnings") {
		t.Fatalf("an unset field must be omitted, got %s", b)
	}
}

func TestSchemaWarnings_FollowerClearsWhatItPublishedAsOwner(t *testing.T) {
	cr := &v1alpha1.CompositionDefinition{}
	cr.Status.SchemaWarnings = schemaWarningsStatus([]crdgen.Warning{wDropped})
	if cr.Status.SchemaWarnings == nil {
		t.Fatal("premise: the owner publishes")
	}
	markSchemaOwnedElsewhere(cr, "krateo-system", "owner-cd")
	if cr.Status.SchemaWarnings != nil {
		t.Fatalf("a follower keeps stale schemaWarnings: %+v", cr.Status.SchemaWarnings)
	}
	if c := cr.GetCondition(cdreason.TypeSchemaFullyEnforced); c.Status != metav1.ConditionUnknown {
		t.Errorf("follower condition = %s", c.Status)
	}
}

func manyLosing(n int) []crdgen.Warning {
	var ws []crdgen.Warning
	for i := 0; i < n; i++ {
		ws = append(ws, crdgen.Warning{Path: fmt.Sprintf("spec.f%03d", i), Kind: crdgen.KindConstraintDropped, Message: "x"})
	}
	return ws
}

func TestSchemaWarnings_TruncatedConditionAndEventPointAtTheField(t *testing.T) {
	ws := manyLosing(15)
	c := schemaEnforcedCondition(ws)
	if !strings.Contains(c.Message, "; and 5 more (all listed in status.schemaWarnings)") {
		t.Fatalf("condition = %q", c.Message)
	}
	rec := events.NewFakeRecorder(10)
	emitSchemaEvents(rec, &v1alpha1.CompositionDefinition{}, ws, true)
	ev := <-rec.Events
	if !strings.Contains(ev, "; and 5 more (all listed in status.schemaWarnings)") {
		t.Fatalf("event = %q", ev)
	}
	// Not truncated: no pointer.
	if c := schemaEnforcedCondition(manyLosing(10)); strings.Contains(c.Message, "status.schemaWarnings") {
		t.Fatalf("an untruncated message points at the field: %q", c.Message)
	}
}

// The condition counts after de-duplication, and its count equals the deduped losing entries of the
// status list: the two cannot disagree.
func TestSchemaWarnings_ConditionCountIsTheDedupedLosingCount(t *testing.T) {
	ws := append(manyLosing(12), manyLosing(12)...) // every warning twice
	ws = append(ws, wStamp, wNarrowed, wStamp)
	c := schemaEnforcedCondition(ws)
	if !strings.Contains(c.Message, "does not enforce 12 constraint(s)") {
		t.Fatalf("condition = %q, want 12 after de-duplication", c.Message)
	}
	losing := 0
	for _, w := range schemaWarningsStatus(ws).Warnings {
		if crdgen.WarningKind(w.Kind).LosesEnforcement() {
			losing++
		}
	}
	if losing != 12 {
		t.Fatalf("status lists %d losing entries, want 12", losing)
	}
}

// The reported case, through the real generator: a patternProperties loss under a node with named
// properties sorts after the 10th losing warning, so it was never readable in the condition.
const patternPropsLateSchema = `{
  "type": "object",
  "properties": {
    "a00": {"type": "string", "dependentRequired": {"b": ["c"]}},
    "a01": {"type": "string", "dependentRequired": {"b": ["c"]}},
    "a02": {"type": "string", "dependentRequired": {"b": ["c"]}},
    "a03": {"type": "string", "dependentRequired": {"b": ["c"]}},
    "a04": {"type": "string", "dependentRequired": {"b": ["c"]}},
    "a05": {"type": "string", "dependentRequired": {"b": ["c"]}},
    "a06": {"type": "string", "dependentRequired": {"b": ["c"]}},
    "a07": {"type": "string", "dependentRequired": {"b": ["c"]}},
    "a08": {"type": "string", "dependentRequired": {"b": ["c"]}},
    "a09": {"type": "string", "dependentRequired": {"b": ["c"]}},
    "a10": {"type": "string", "dependentRequired": {"b": ["c"]}},
    "a11": {"type": "string", "dependentRequired": {"b": ["c"]}},
    "zz": {
      "type": "object",
      "properties": {"known": {"type": "string"}},
      "patternProperties": {"^x-": {"type": "string"}}
    }
  }
}`

func TestSchemaWarnings_RealRender_PatternPropertiesBeyondTheTenth(t *testing.T) {
	spec := chartWith(t, patternPropsLateSchema, "")
	g, _, err := generatedFromChart(spec, novaGVK)
	if err != nil {
		t.Fatal(err)
	}
	st := schemaWarningsStatus(g.Warnings)
	var pp *v1alpha1.SchemaWarning
	losing := 0
	for i, w := range st.Warnings {
		if crdgen.WarningKind(w.Kind).LosesEnforcement() {
			losing++
		}
		if strings.Contains(w.Message, "patternProperties") {
			pp = &st.Warnings[i]
		}
	}
	if pp == nil {
		t.Fatalf("no patternProperties warning in status.schemaWarnings: %+v (raw %v)", st.Warnings, g.Warnings)
	}
	if losing < 11 {
		t.Fatalf("premise: %d losing warnings, want >= 11 so the patternProperties one is past the 10th", losing)
	}
	if !crdgen.WarningKind(pp.Kind).LosesEnforcement() || !strings.HasSuffix(pp.Path, "zz") {
		t.Errorf("entry = %+v", pp)
	}
	conds := schemaSourceConditions(spec, g.Warnings)
	msg := conds[0].Message
	if !strings.Contains(msg, "(all listed in status.schemaWarnings)") {
		t.Fatalf("condition = %q", msg)
	}
	if strings.Contains(msg, "patternProperties") {
		t.Fatalf("premise: the condition message is expected to cut before the patternProperties entry: %q", msg)
	}
	if !strings.Contains(msg, fmt.Sprintf("does not enforce %d constraint(s)", losing)) {
		t.Errorf("condition count != status losing count %d: %q", losing, msg)
	}
}
