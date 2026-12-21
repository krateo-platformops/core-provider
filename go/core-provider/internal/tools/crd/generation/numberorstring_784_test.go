package generation

import (
	"reflect"
	"strings"
	"testing"

	crdgen "github.com/krateo-platformops/plumbing/crdgen"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// #784: a `type` that is a JSON array. crdgen keeps the first member, so ["string","number"] became
// `type: string` and the CRD refused the number and the boolean the chart (and helm) accept. The leaf
// is untyped and the admission policy admits exactly the authored kinds.
const typeArrayShape = `{
  "type": "object",
  "properties": {
    "cpu": {"type": ["string", "number"]},
    "env": {"type": "object", "additionalProperties": {"type": ["string", "number", "boolean"]}},
    "port": {"type": ["string", "integer"]},
    "port2": {"type": ["integer", "string", "null"]},
    "flag": {"type": ["boolean", "null"]},
    "maybe": {"type": ["number", "string", "null"]},
    "structured": {"type": ["object", "string"], "properties": {"a": {"type": "string"}}},
    "single": {"type": ["string"]}
  }
}`

func TestTypeArray784_UntypedAndNotNarrowed(t *testing.T) {
	t.Attr("okf-feature", "number-or-string-policy")
	spec, _ := genWith(t, typeArrayShape, `{}`)
	for _, name := range []string{"cpu", "maybe"} {
		n := spec.Properties[name]
		if !untypedNode(n.Type, n.XPreserveUnknownFields, len(n.XValidations)) || n.XIntOrString {
			t.Errorf("%s: want the untyped field, got %+v", name, n)
		}
	}
	env := spec.Properties["env"].AdditionalProperties.Schema
	if !untypedNode(env.Type, env.XPreserveUnknownFields, len(env.XValidations)) {
		t.Errorf("env.*: want the untyped field, got %+v", env)
	}
	// Left to crdgen, as before.
	for _, name := range []string{"port", "port2"} {
		if n := spec.Properties[name]; !n.XIntOrString {
			t.Errorf("%s: {integer, string} must stay native int-or-string, got %+v", name, n)
		}
	}
	if n := spec.Properties["flag"]; n.Type != "boolean" || !n.Nullable {
		t.Errorf("flag: [boolean,null] must stay a nullable boolean, got %+v", n)
	}
	if n := spec.Properties["single"]; n.Type != "string" {
		t.Errorf("single: a one-member array is that member, got %+v", n)
	}
	// A node with structure of its own is not ours to untype: the apiserver needs a type for properties.
	if n := spec.Properties["structured"]; n.Type == "" || len(n.Properties) == 0 {
		t.Errorf("structured: must keep its type and properties, got %+v", n)
	}
}

func TestTypeArray784_PathsCarryTheAuthoredSet(t *testing.T) {
	paths, skipped := NumberOrStringPaths([]byte(typeArrayShape))
	if len(skipped) != 0 {
		t.Fatalf("skipped = %v", skipped)
	}
	got := map[string][]string{}
	for _, p := range paths {
		got[p.Display()] = p.Types
	}
	want := map[string][]string{
		"spec.cpu":   {"number", "string"},
		"spec.env.*": {"number", "string", "boolean"},
		"spec.maybe": {"number", "string", "null"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("paths\n got %v\nwant %v", got, want)
	}
}

// The walk reaches a type array at any depth: items, additionalProperties, local $ref, allOf.
func TestTypeArray784_PathsAtDepth(t *testing.T) {
	const s = `{"type":"object","$defs":{"q":{"type":["number","string"]}},"properties":{
	  "list":{"type":"array","items":{"type":["string","boolean"]}},
	  "ref":{"$ref":"#/$defs/q"},
	  "all":{"allOf":[{"type":"object","properties":{"x":{"type":["string","number","boolean"]}}}]},
	  "deep":{"type":"object","properties":{"a":{"type":"array","items":{"type":"object","properties":{"v":{"type":["boolean","number"]}}}}}}}}`
	paths, _ := NumberOrStringPaths([]byte(s))
	got := map[string]string{}
	for _, p := range paths {
		got[p.Display()] = strings.Join(p.Types, ",")
	}
	want := map[string]string{
		"spec.list[]":     "string,boolean",
		"spec.ref":        "number,string",
		"spec.all.x":      "number,string,boolean",
		"spec.deep.a[].v": "number,boolean",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("paths\n got %v\nwant %v", got, want)
	}
}

func TestTypeArray784_CELAndMessage(t *testing.T) {
	paths, _ := NumberOrStringPaths([]byte(`{"type":"object","properties":{
	  "a":{"type":["string","number"]},
	  "b":{"type":["boolean","string","number"]},
	  "c":{"type":["integer","boolean"]},
	  "d":{"type":["string","null","object","array"]}}}`))
	got := map[string]Validation{}
	for _, v := range NumberOrStringValidations(paths) {
		got[v.Message] = v
	}
	type w struct{ key, body string }
	want := map[string]w{
		"spec.a must be a number or a string":                  {"a", `(type(dyn(object.spec)["a"]) == int || type(dyn(object.spec)["a"]) == uint || type(dyn(object.spec)["a"]) == double || type(dyn(object.spec)["a"]) == string)`},
		"spec.b must be a number, a string or a boolean":       {"b", `(type(dyn(object.spec)["b"]) == int || type(dyn(object.spec)["b"]) == uint || type(dyn(object.spec)["b"]) == double || type(dyn(object.spec)["b"]) == string || type(dyn(object.spec)["b"]) == bool)`},
		"spec.c must be an integer or a boolean":               {"c", `(type(dyn(object.spec)["c"]) == int || type(dyn(object.spec)["c"]) == uint || type(dyn(object.spec)["c"]) == bool)`},
		"spec.d must be a string, null, an object or an array": {"d", `(type(dyn(object.spec)["d"]) == string || type(dyn(object.spec)["d"]) == null_type || type(dyn(object.spec)["d"]) == map || type(dyn(object.spec)["d"]) == list)`},
	}
	for msg, x := range want {
		v, ok := got[msg]
		if !ok {
			t.Errorf("no validation %q (have %v)", msg, got)
			continue
		}
		if exp := `!has(object.spec) || !("` + x.key + `" in dyn(object.spec)) || ` + x.body; v.Expression != exp {
			t.Errorf("%s:\n got %s\nwant %s", msg, v.Expression, exp)
		}
	}
	if len(got) != len(want) {
		t.Errorf("%d validations, want %d", len(got), len(want))
	}
}

// The authored order of the kinds is not part of the policy.
func TestTypeArray784_OrderDoesNotChangeThePolicy(t *testing.T) {
	a, _ := NumberOrStringPaths([]byte(`{"properties":{"a":{"type":["boolean","number","string"]}}}`))
	b, _ := NumberOrStringPaths([]byte(`{"properties":{"a":{"type":["string","boolean","number"]}}}`))
	if len(a) != 1 || !reflect.DeepEqual(NumberOrStringValidations(a), NumberOrStringValidations(b)) {
		t.Fatal("two orders of one set produced two policies")
	}
}

// A values.yaml default is held to the authored set, not to number|string.
func TestTypeArray784_DefaultsAreHeldToTheSet(t *testing.T) {
	const s = `{"type":"object","properties":{
	  "x":{"type":["string","number","boolean"]},"y":{"type":["string","number"]}}}`
	if _, invalid := genWith(t, s, `{"x": true}`); len(invalid) != 0 {
		t.Errorf("a boolean on [string,number,boolean] was refused: %+v", invalid)
	}
	_, invalid := genWith(t, s, `{"y": true}`)
	if len(invalid) != 1 || invalid[0].Path != "y" {
		t.Fatalf("a boolean on [string,number] must be invalid, got %+v", invalid)
	}
	if _, invalid := genWith(t, s, `{"y": 2}`); len(invalid) != 0 {
		t.Errorf("a number on [string,number] was refused: %+v", invalid)
	}
}

// No narrowing warning of crdgen's remains for the leaves this change untypes.
func TestTypeArray784_NoNarrowingWarningRemains(t *testing.T) {
	res, err := GenerateCRDWithWarnings([]byte(typeArrayShape), schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v1", Kind: "Tarr"})
	if err != nil {
		t.Fatal(err)
	}
	narrowed := 0
	for _, w := range res.Warnings {
		if w.Kind != crdgen.KindAcceptanceNarrowed {
			continue
		}
		narrowed++
		if !strings.Contains(w.Path, "structured") {
			t.Errorf("narrowing remains: %s", w)
		}
	}
	// The control: the one node left to crdgen (it has properties) still warns, so a zero above is not
	// an instrument that cannot see.
	if narrowed == 0 {
		t.Error("control: spec.structured is still narrowed by crdgen and must warn")
	}
}
