package generation

import (
	"encoding/json"
	"testing"
)

// A chart's `type: number` stays a number in the generated CRD, with its default and format.
// Until this change normalizeSchemaNode rewrote every bare number to `string` and deleted `format`
// and `default` (a controller-gen-era workaround), so a chart's `trialUsd: {number, default 7.5}`
// lost its default (SchemaDefaultsMatchValues=False) and a CR could only send a string, which
// helm's own values.schema.json refuses.

// AcmpCredits is acmp's exact shape: a draft-6 numeric exclusiveMinimum with a number default, as
// on the demo cluster.
const AcmpCredits = `{"type":"object","properties":{"credits":{"type":"object","properties":{
  "trialUsd":{"type":"number","exclusiveMinimum":0,"default":7.5},
  "standardMonthlyUsd":{"type":"number","exclusiveMinimum":0,"default":40}}}}}`

func TestNumberStaysNumber_AcmpCredits(t *testing.T) {
	spec, invalid := genWith(t, AcmpCredits, `{"credits":{"trialUsd":7.5,"standardMonthlyUsd":40}}`)
	if len(invalid) != 0 {
		t.Fatalf("values.yaml refused by the generated CRD: %+v", invalid)
	}
	credits := spec.Properties["credits"]
	for name, want := range map[string]string{"trialUsd": "7.5", "standardMonthlyUsd": "40"} {
		n := credits.Properties[name]
		if n.Type != "number" {
			t.Errorf("%s: type %q, want number", name, n.Type)
		}
		if n.Minimum == nil || *n.Minimum != 0 || !n.ExclusiveMinimum {
			t.Errorf("%s: want minimum 0 with exclusiveMinimum true, got min=%v excl=%v", name, n.Minimum, n.ExclusiveMinimum)
		}
		if n.Default == nil || string(n.Default.Raw) != want {
			t.Errorf("%s: default %v, want %s", name, n.Default, want)
		}
	}
}

func TestNumberStaysNumber_FormatKept(t *testing.T) {
	spec, _ := genWith(t, `{"type":"object","properties":{
	  "f":{"type":"number","format":"float","default":1.5},
	  "d":{"type":"number","format":"double"}}}`, `{"f":1.5}`)
	if f := spec.Properties["f"]; f.Type != "number" || f.Format != "float" || def(t, spec, "f") != "1.5" {
		t.Errorf("f: want number/float/1.5, got %s/%s/%s", f.Type, f.Format, def(t, spec, "f"))
	}
	if d := spec.Properties["d"]; d.Type != "number" || d.Format != "double" {
		t.Errorf("d: want number/double, got %s/%s", d.Type, d.Format)
	}
}

func TestNumberStaysNumber_NestedInObjectArrayAndMap(t *testing.T) {
	spec, _ := genWith(t, `{"type":"object","properties":{
	  "obj":{"type":"object","properties":{"ratio":{"type":"number","default":0.25}}},
	  "list":{"type":"array","items":{"type":"number"}},
	  "objs":{"type":"array","items":{"type":"object","properties":{"w":{"type":"number"}}}},
	  "map":{"type":"object","additionalProperties":{"type":"number"}}}}`, `{"obj":{"ratio":0.25}}`)
	if r := spec.Properties["obj"].Properties["ratio"]; r.Type != "number" || def(t, spec, "obj.ratio") != "0.25" {
		t.Errorf("obj.ratio: want number/0.25, got %s/%s", r.Type, def(t, spec, "obj.ratio"))
	}
	if it := spec.Properties["list"].Items.Schema; it.Type != "number" {
		t.Errorf("list.items: type %q, want number", it.Type)
	}
	if w := spec.Properties["objs"].Items.Schema.Properties["w"]; w.Type != "number" {
		t.Errorf("objs.items.w: type %q, want number", w.Type)
	}
	if ap := spec.Properties["map"].AdditionalProperties.Schema; ap == nil || ap.Type != "number" {
		t.Errorf("map.additionalProperties: want number, got %+v", ap)
	}
}

// A number inside a oneOf that is NOT the {number, string} union is left alone by this change. Two
// facts, measured: the normalizer keeps the member's `type: number` (it used to make it `string`),
// and the transpiler then renders a oneOf of differently typed members as an untyped field, but a
// parent `type: number` with a constraint-only oneOf keeps both.
func TestNumberStaysNumber_NumberInANonUnionOneOf(t *testing.T) {
	const s = `{"type":"object","properties":{"n":{"oneOf":[{"type":"number","minimum":1},{"type":"boolean"}]}}}`
	var root map[string]any
	if err := json.Unmarshal(normalizeIntOrStringUnions([]byte(s)), &root); err != nil {
		t.Fatal(err)
	}
	members := root["properties"].(map[string]any)["n"].(map[string]any)["oneOf"].([]any)
	if got := members[0].(map[string]any)["type"]; got != "number" {
		t.Errorf("the number member of a non-union oneOf became %v, want number: %v", got, members)
	}
	if len(members) != 2 {
		t.Errorf("the oneOf was rewritten: %v", members)
	}

	spec, _ := genWith(t, s, `{}`)
	if n := spec.Properties["n"]; n.Type == "string" {
		t.Errorf("the generated node is a string: %+v", n)
	}

	spec, _ = genWith(t, `{"type":"object","properties":{"n":{"type":"number","oneOf":[{"minimum":1},{"maximum":-1}]}}}`, `{}`)
	if n := spec.Properties["n"]; n.Type != "number" || len(n.OneOf) != 2 {
		t.Errorf("a number with a constraint-only oneOf: want type number and both branches, got type %q, %d branches", n.Type, len(n.OneOf))
	}
}

// The deliberate {number, string} design is unchanged by this fix: still untyped (#776).
func TestNumberStaysNumber_UnionStillUntyped(t *testing.T) {
	spec, _ := genWith(t, `{"type":"object","properties":{"u":{"anyOf":[{"type":"number"},{"type":"string"}]}}}`, `{}`)
	u := spec.Properties["u"]
	if u.Type != "" || u.XPreserveUnknownFields == nil || !*u.XPreserveUnknownFields {
		t.Errorf("the number|string union must stay untyped, got %+v", u)
	}
}
