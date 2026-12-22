package generation

import (
	"reflect"
	"strings"
	"testing"
)

// krateo-observability's shape (#776): a threshold written as a number OR a string, below an array.
// Its values.yaml holds numbers. Until #776 the union was collapsed to `type: string`, so the CRD
// generated from the chart's own schema refused the chart's own values.yaml, one valuesValueInvalid
// per threshold.
const observabilityShape = `{
  "type": "object",
  "properties": {
    "threshold": {"anyOf": [{"type": "number"}, {"type": "string"}], "default": 0.8},
    "burst": {"oneOf": [{"type": "string"}, {"type": "integer"}], "default": 5},
    "defaultAlerts": {"type": "object", "properties": {"alerts": {"type": "array", "items": {"type": "object", "properties": {
      "threshold": {"anyOf": [{"type": "number"}, {"type": "string"}]}
    }}}}}
  }
}`

func TestNumberOrString776_ValuesYamlNumbersAreNotInvalid(t *testing.T) {
	spec, invalid := genWith(t, observabilityShape, `{"threshold": 0.9, "burst": 7}`)
	if len(invalid) != 0 {
		t.Fatalf("a values.yaml number on a number|string field was refused: %+v", invalid)
	}
	thr := spec.Properties["threshold"]
	if thr.Type == "string" {
		t.Fatalf("threshold is still collapsed to type: string: %+v", thr)
	}
	if thr.Type != "" || thr.XIntOrString || thr.XPreserveUnknownFields == nil || !*thr.XPreserveUnknownFields || len(thr.XValidations) != 0 {
		t.Fatalf("threshold: want untyped (preserve-unknown-fields, no type, no rule), got %+v", thr)
	}
	if got := def(t, spec, "threshold"); got != "0.9" {
		t.Fatalf("a number default must be values.yaml's number, got %s", got)
	}
}

// Below an array's items and a map's values the field is the same untyped field (the apiserver
// refuses a CEL rule there for its cost, so there is none to differ).
func TestNumberOrString776_UnionInACollectionIsUntyped(t *testing.T) {
	t.Attr("okf-feature", "number-or-string-policy")
	const s = `{"type":"object","properties":{
	  "list":{"type":"array","items":{"oneOf":[{"type":"number"},{"type":"string"}]}},
	  "map":{"type":"object","additionalProperties":{"anyOf":[{"type":"number"},{"type":"string"}]}}}}`
	spec, _ := genWith(t, s, `{}`)
	for name, n := range map[string]bool{
		"list.items":               untypedNode(spec.Properties["list"].Items.Schema.Type, spec.Properties["list"].Items.Schema.XPreserveUnknownFields, len(spec.Properties["list"].Items.Schema.XValidations)),
		"map.additionalProperties": untypedNode(spec.Properties["map"].AdditionalProperties.Schema.Type, spec.Properties["map"].AdditionalProperties.Schema.XPreserveUnknownFields, len(spec.Properties["map"].AdditionalProperties.Schema.XValidations)),
	} {
		if !n {
			t.Errorf("%s: want the untyped field", name)
		}
	}
}

func untypedNode(typ string, preserve *bool, rules int) bool {
	return typ == "" && preserve != nil && *preserve && rules == 0
}

// A string on the field is still valid, a default included: "128Mi" is the ACK ec2-chart's quantity.
func TestNumberOrString776_QuantityStringStillAccepted(t *testing.T) {
	const s = `{"type":"object","properties":{"resources":{"type":"object","properties":{"requests":{"type":"object","properties":{
	  "cpu":{"oneOf":[{"type":"number"},{"type":"string"}],"default":"100m"}}}}}}}`
	spec, invalid := genWith(t, s, `{"resources":{"requests":{"cpu":"128Mi"}}}`)
	if len(invalid) != 0 {
		t.Fatalf("a quantity string was refused: %+v", invalid)
	}
	if got := def(t, spec, "resources.requests.cpu"); got != `"128Mi"` {
		t.Fatalf("default = %s, want \"128Mi\"", got)
	}
}

// The field is untyped, so the schema validator admits a bool; the admission policy refuses it, and
// a values.yaml value of that shape must not become a default (every composition would refuse itself).
func TestNumberOrString776_BoolListAndMapAreInvalidValues(t *testing.T) {
	for _, v := range []string{`true`, `[1]`, `{"a":1}`} {
		_, invalid := genWith(t, observabilityShape, `{"threshold": `+v+`}`)
		if len(invalid) != 1 || invalid[0].Path != "threshold" || !invalid[0].Invalid {
			t.Errorf("threshold=%s: want one invalid entry for threshold, got %+v", v, invalid)
			continue
		}
		if invalid[0].SchemaType != "untyped" {
			t.Errorf("threshold=%s: SchemaType = %q, want untyped", v, invalid[0].SchemaType)
		}
	}
}

// {integer, string} is crdgen's own int-or-string, which the rewrite must leave to it.
func TestNumberOrString776_IntegerStringStaysNativeIntOrString(t *testing.T) {
	spec, invalid := genWith(t, observabilityShape, `{"burst": 7}`)
	if len(invalid) != 0 {
		t.Fatalf("invalid = %+v", invalid)
	}
	if b := spec.Properties["burst"]; !b.XIntOrString {
		t.Fatalf("burst: want x-kubernetes-int-or-string, got %+v", b)
	}
	paths, _ := NumberOrStringPaths([]byte(observabilityShape))
	for _, p := range paths {
		if strings.Contains(p.Display(), "burst") {
			t.Errorf("an integer|string field must not be policed: %s", p.Display())
		}
	}
}

func TestNumberOrStringPaths(t *testing.T) {
	const s = `{"type":"object","$defs":{"q":{"oneOf":[{"type":"number"},{"type":"string"}]}},"properties":{
	  "a":{"anyOf":[{"type":"string"},{"type":"number"}]},
	  "deep":{"type":"object","properties":{"alerts":{"type":"array","items":{"type":"object","properties":{"t":{"oneOf":[{"type":"number"},{"type":"string"}]}}}}}},
	  "m":{"type":"object","additionalProperties":{"$ref":"#/$defs/q"}},
	  "viaRef":{"$ref":"#/$defs/q"},
	  "viaAllOf":{"allOf":[{"type":"object","properties":{"x":{"oneOf":[{"type":"number"},{"type":"string"}]}}}]},
	  "int":{"oneOf":[{"type":"integer"},{"type":"string"}]},
	  "three":{"oneOf":[{"type":"number"},{"type":"string"},{"type":"boolean"}]},
	  "wide":{"oneOf":[{"type":"number","minimum":1},{"type":"string"}]},
	  "9bad":{"oneOf":[{"type":"number"},{"type":"string"}]},
	  "a__b":{"oneOf":[{"type":"number"},{"type":"string"}]},
	  "x.y/z":{"oneOf":[{"type":"number"},{"type":"string"}]},
	  "in":{"oneOf":[{"type":"number"},{"type":"string"}]},
	  "sp ace":{"oneOf":[{"type":"number"},{"type":"string"}]},
	  "inOneOf":{"oneOf":[{"type":"object","properties":{"u":{"oneOf":[{"type":"number"},{"type":"string"}]}}},{"type":"null"}]},
	  "pat":{"type":"object","patternProperties":{"^x":{"anyOf":[{"type":"number"},{"type":"string"}]}}}
	}}`
	paths, skipped := NumberOrStringPaths([]byte(s))
	var got []string
	for _, p := range paths {
		got = append(got, p.Display())
	}
	// Every property name is addressed (by index): a leading digit, a double underscore, a dot and a
	// slash, a reserved word and a space are paths like any other.
	want := []string{"spec.9bad", "spec.a", "spec.a__b", "spec.deep.alerts[].t", "spec.in", "spec.m.*", "spec.sp ace", "spec.viaAllOf.x", "spec.viaRef", "spec.x.y/z"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("paths\n got %v\nwant %v", got, want)
	}
	// What the walk cannot name is reported: a union inside a oneOf that is not the union, and inside
	// patternProperties.
	if !reflect.DeepEqual(skipped, []string{"spec.inOneOf (inside oneOf)", "spec.pat (inside patternProperties)"}) {
		t.Errorf("skipped = %v", skipped)
	}
}

// The paths and the fields the normalizer untypes come from one predicate: every path's field is
// untyped in the generated CRD, and every untyped number|string field has a path.
func TestNumberOrStringPaths_NameTheUntypedFields(t *testing.T) {
	spec, _ := genWith(t, observabilityShape, `{}`)
	paths, _ := NumberOrStringPaths([]byte(observabilityShape))
	if len(paths) != 2 {
		t.Fatalf("paths = %v", paths)
	}
	if n := spec.Properties["threshold"]; n.Type != "" || n.XIntOrString {
		t.Errorf("spec.threshold is in the paths and is not untyped: %+v", n)
	}
	if n := spec.Properties["defaultAlerts"].Properties["alerts"].Items.Schema.Properties["threshold"]; n.Type != "" || n.XIntOrString {
		t.Errorf("spec.defaultAlerts.alerts[].threshold is in the paths and is not untyped: %+v", n)
	}
}

func TestNumberOrStringValidations_CEL(t *testing.T) {
	paths, _ := NumberOrStringPaths([]byte(`{"type":"object","properties":{
	  "t":{"anyOf":[{"type":"number"},{"type":"string"}]},
	  "alerts":{"type":"array","items":{"type":"object","properties":{"v":{"anyOf":[{"type":"number"},{"type":"string"}]}}}},
	  "m":{"type":"object","additionalProperties":{"anyOf":[{"type":"number"},{"type":"string"}]}},
	  "my-key":{"anyOf":[{"type":"number"},{"type":"string"}]}}}`))
	got := map[string]Validation{}
	for _, v := range NumberOrStringValidations(paths) {
		got[v.Message] = v
	}
	isNum := func(e string) string {
		return "(type(" + e + ") == int || type(" + e + ") == uint || type(" + e + ") == double || type(" + e + ") == string)"
	}
	want := map[string]string{
		// The last property is read from dyn(holder): an untyped node is not in the object's CEL type.
		"spec.t must be a number or a string": `!has(object.spec) || !("t" in dyn(object.spec)) || ` + isNum(`dyn(object.spec)["t"]`),
		// A typed container above it (the array of objects) is selected and iterated.
		"spec.alerts[].v must be a number or a string": `!has(object.spec) || !has(object.spec.alerts) || object.spec.alerts.all(e0, !("v" in dyn(e0)) || ` + isNum(`dyn(e0)["v"]`) + ")",
		// A map of untyped values is itself untyped: read from the holder, iterated and indexed.
		"spec.m.* must be a number or a string": `!has(object.spec) || !("m" in dyn(object.spec)) || dyn(object.spec)["m"].all(k0, ` + isNum(`dyn(object.spec)["m"][k0]`) + ")",
		// A name that is not a CEL identifier is the literal key: no escaping.
		"spec.my-key must be a number or a string": `!has(object.spec) || !("my-key" in dyn(object.spec)) || ` + isNum(`dyn(object.spec)["my-key"]`),
	}
	for msg, expr := range want {
		v, ok := got[msg]
		if !ok {
			t.Errorf("no validation with message %q (have %v)", msg, got)
			continue
		}
		if v.Expression != expr {
			t.Errorf("%s:\n got %s\nwant %s", msg, v.Expression, expr)
		}
	}
	if len(got) != len(want) {
		t.Errorf("%d validations, want %d", len(got), len(want))
	}
}

// DefaultDifference.String bounds a printed values.yaml value (#776) and names the generated type.
func TestDefaultDifferenceString_TruncatesAnInvalidValueAndNamesTheType(t *testing.T) {
	long := `"` + strings.Repeat("x", 500) + `"`
	got := DefaultDifference{Path: "a.b", Values: long, Invalid: true, SchemaType: "string"}.String()
	if len(got) > 300 {
		t.Fatalf("an invalid entry is %d bytes: %s", len(got), got)
	}
	for _, want := range []string{"a.b: values.yaml=", "(502 bytes)", "whose generated type is string", "not valid against the CRD schema"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q does not contain %q", got, want)
		}
	}
	short := DefaultDifference{Path: "n", Values: "0.8", Invalid: true}.String()
	if !strings.Contains(short, "values.yaml=0.8 ") || strings.Contains(short, "bytes") {
		t.Errorf("a short value must print whole: %s", short)
	}
	// A multi-byte character is never split.
	multi := DefaultDifference{Path: "m", Values: `"` + strings.Repeat("é", 100) + `"`, Invalid: true}.String()
	if strings.ContainsRune(multi, '\uFFFD') {
		t.Errorf("a multi-byte character was split: %s", multi)
	}
}

// #776: Kubernetes escapes a property name for the type checker (my-key is my__dash__key), but the
// admission plugin evaluates on the object's own keys and does not unescape: MEASURED on 1.36, a policy
// that selected an escaped name type-checked clean and never fired. No escaped name may be emitted; a
// property that needs escaping is read by its literal key from dyn(holder).
func TestNumberOrStringValidations_NeverEmitAnEscapedName(t *testing.T) {
	const u = `{"oneOf":[{"type":"number"},{"type":"string"}]}`
	paths, skipped := NumberOrStringPaths([]byte(`{"type":"object","properties":{
	  "cont.ainer":{"type":"object","properties":{"in":{"type":"object","properties":{"x-y":` + u + `}}}},
	  "9digit":{"type":"object","properties":{"leaf":` + u + `}},
	  "a__b":{"type":"object","properties":{"c/d":{"type":"array","items":{"type":"object","properties":{"v":` + u + `}}}}},
	  "in":` + u + `, "my-key":` + u + `}}`))
	if len(skipped) != 0 || len(paths) != 5 {
		t.Fatalf("paths=%v skipped=%v", paths, skipped)
	}
	for _, v := range NumberOrStringValidations(paths) {
		for _, tok := range []string{"__dot__", "__dash__", "__underscores__", "__slash__", "__in__"} {
			if strings.Contains(v.Expression, tok) {
				t.Errorf("%s: the expression carries the escaped token %s: %s", v.Message, tok, v.Expression)
			}
		}
		// A declared property above the holder is selected only when its name is a plain identifier.
		if strings.Contains(v.Message, "cont.ainer") && !strings.Contains(v.Expression, `dyn(object.spec)["cont.ainer"]`) {
			t.Errorf("%s: want the literal key read from dyn(object.spec): %s", v.Message, v.Expression)
		}
	}
}
