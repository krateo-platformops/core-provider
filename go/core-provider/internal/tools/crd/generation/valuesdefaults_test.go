package generation

import (
	"encoding/json"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// novaSchema is nova-kog 0.1.10's shape (#686): restdefinitions.quota.enabled defaults false in the
// schema and true in values.yaml; restdefinitions.group has a schema default and no values.yaml key;
// replicas has no schema default but a values.yaml value; labels is a map, tags a list; `plain` is an
// object with no defaulted descendant; `rules` carries a default inside an array's items.
const novaSchema = `{
  "type": "object",
  "properties": {
    "replicas": {"type": "integer"},
    "restdefinitions": {
      "type": "object",
      "properties": {
        "quota": {"type": "object", "properties": {"enabled": {"type": "boolean", "default": false}}},
        "group": {"type": "object", "properties": {"enabled": {"type": "boolean", "default": false}}}
      }
    },
    "labels": {"type": "object", "additionalProperties": {"type": "string"}},
    "tags": {"type": "array", "items": {"type": "string"}},
    "plain": {"type": "object", "properties": {"name": {"type": "string"}}},
    "rules": {"type": "array", "items": {"type": "object", "properties": {"verb": {"type": "string", "default": "get"}}}}
  }
}`

const novaValues = `{"replicas": 3,
 "restdefinitions": {"quota": {"enabled": true}},
 "labels": {"a": "b"},
 "tags": ["x", "y"],
 "unknownKey": 1}`

func decodeValues(t *testing.T, valuesJSON string) map[string]any {
	t.Helper()
	if valuesJSON == "" {
		return nil
	}
	var values map[string]any
	dec := json.NewDecoder(strings.NewReader(valuesJSON))
	dec.UseNumber()
	if err := dec.Decode(&values); err != nil {
		t.Fatal(err)
	}
	return values
}

func genWith(t *testing.T, schemaJSON, valuesJSON string) (*apiextensionsv1.JSONSchemaProps, []DefaultDifference) {
	t.Helper()
	crd, err := GenerateCRD([]byte(schemaJSON), schema.GroupVersionKind{Group: "test.krateo.io", Version: "v1", Kind: "Nova"})
	if err != nil {
		t.Fatal(err)
	}
	invalid := ApplyValuesDefaults(crd, decodeValues(t, valuesJSON), []byte(schemaJSON))
	spec := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	return &spec, invalid
}

// def is the default at a dotted path of the spec schema, "<none>" when it has none.
func def(t *testing.T, spec *apiextensionsv1.JSONSchemaProps, path string) string {
	t.Helper()
	n := spec
	if path != "" {
		for _, p := range strings.Split(path, ".") {
			c, ok := n.Properties[p]
			if !ok {
				t.Fatalf("no property %q on the way to %q", p, path)
			}
			n = &c
		}
	}
	if n.Default == nil {
		return "<none>"
	}
	return string(n.Default.Raw)
}

func TestApplyValuesDefaults_Rules(t *testing.T) {
	spec, invalid := genWith(t, novaSchema, novaValues)
	if len(invalid) != 0 {
		t.Fatalf("invalid = %v", invalid)
	}
	for _, c := range []struct{ path, want, rule string }{
		{"restdefinitions.quota.enabled", "true", "rule 1: nova's case, schema false, values.yaml true: replaced"},
		{"restdefinitions.group.enabled", "<none>", "rule 2: schema default, no values.yaml key"},
		// selfservice (2.13.137): values.yaml sets these and the schema declares no default, so the CRD
		// must not add one; a has()-style CEL rule would see the field on every CR.
		{"replicas", "<none>", "rule 3: no schema default, values.yaml value: NOT added"},
		{"labels", "<none>", "rule 3: map with no schema default: NOT added"},
		{"tags", "<none>", "rule 3: list with no schema default: NOT added"},
		{"restdefinitions.quota", "{}", "rule 4: kept, a descendant is replaced"},
		{"restdefinitions", "{}", "rule 4: kept, nested two deep"},
		{"restdefinitions.group", "<none>", "rule 4: dropped, no defaulted descendant"},
		{"plain", "<none>", "rule 4: dropped, no defaulted descendant"},
		{"", "<none>", "rule 4: never adds {} where crdgen withheld it (spec has none)"},
		{"rules", "<none>", "rule 2: items"},
	} {
		if got := def(t, spec, c.path); got != c.want {
			t.Errorf("%s: default at %q = %s, want %s", c.rule, c.path, got, c.want)
		}
	}
	if d := spec.Properties["rules"].Items.Schema.Properties["verb"].Default; d != nil {
		t.Errorf("rule 2: the default inside items survived: %s", d.Raw)
	}
	if _, ok := spec.Properties["unknownKey"]; ok {
		t.Errorf("rule 3: a values.yaml key with no schema property must not appear in the CRD")
	}
}

// replaceSchema declares a default on a scalar, a list and a map; values.yaml disagrees with each.
const replaceSchema = `{"type":"object","properties":{
  "replicas":{"type":"integer","default":1},
  "labels":{"type":"object","additionalProperties":{"type":"string"},"default":{}},
  "tags":{"type":"array","items":{"type":"string"},"default":[]},
  "flag":{"type":"boolean","default":false}}}`

// A schema default of every shape is REPLACED by values.yaml's value.
func TestApplyValuesDefaults_ReplacesADeclaredDefault(t *testing.T) {
	t.Attr("okf-feature", "schema-defaults-from-values")
	spec, invalid := genWith(t, replaceSchema, `{"replicas":3,"labels":{"a":"b"},"tags":["x","y"],"flag":true}`)
	if len(invalid) != 0 {
		t.Fatalf("invalid = %v", invalid)
	}
	for path, want := range map[string]string{"replicas": "3", "labels": `{"a":"b"}`, "tags": `["x","y"]`, "flag": "true"} {
		if got := def(t, spec, path); got != want {
			t.Errorf("default at %q = %s, want %s (replaced)", path, got, want)
		}
	}
}

// No schema default, values.yaml true: NO default, at any depth (the selfservice vcluster / global case).
func TestApplyValuesDefaults_NeverAddsADefault(t *testing.T) {
	t.Attr("okf-feature", "schema-defaults-from-values")
	const s = `{"type":"object","properties":{"flag":{"type":"boolean"},"free":{"type":"object"},"vcluster":{"type":"object","properties":{"enabled":{"type":"boolean"},"sync":{"type":"object","properties":{"nodes":{"type":"boolean"}}}}}}}`
	spec, invalid := genWith(t, s, `{"flag":true,"free":{"a":1},"vcluster":{"enabled":true,"sync":{"nodes":true}}}`)
	if len(invalid) != 0 {
		t.Fatalf("invalid = %v", invalid)
	}
	for _, p := range []string{"", "flag", "free", "vcluster", "vcluster.enabled", "vcluster.sync", "vcluster.sync.nodes"} {
		if got := def(t, spec, p); got != "<none>" {
			t.Errorf("default at %q = %s, want none: the schema declared none", p, got)
		}
	}
}

// A schema default with no values.yaml key, and one whose values.yaml key is null: dropped.
func TestApplyValuesDefaults_SchemaDefaultWithoutValuesKeyIsDropped(t *testing.T) {
	t.Attr("okf-feature", "schema-defaults-from-values")
	const s = `{"type":"object","properties":{"a":{"type":"boolean","default":true},"b":{"type":"boolean","default":true}}}`
	spec, _ := genWith(t, s, `{"b":null}`)
	for _, p := range []string{"a", "b"} {
		if got := def(t, spec, p); got != "<none>" {
			t.Errorf("default at %q = %s, want none", p, got)
		}
	}
}

// An object with no schema default whose children values.yaml sets: no `default: {}` on it and no
// defaults below. A sibling object whose child the schema DOES default keeps its `{}`.
func TestApplyValuesDefaults_ObjectWithoutSchemaDefaultGetsNoEmptyDefault(t *testing.T) {
	const s = `{"type":"object","properties":{
	  "plain":{"type":"object","properties":{"a":{"type":"string"},"inner":{"type":"object","properties":{"b":{"type":"integer"}}}}},
	  "defaulted":{"type":"object","properties":{"c":{"type":"integer","default":1}}}}}`
	spec, _ := genWith(t, s, `{"plain":{"a":"x","inner":{"b":2}},"defaulted":{"c":5}}`)
	for p, want := range map[string]string{
		"plain": "<none>", "plain.a": "<none>", "plain.inner": "<none>", "plain.inner.b": "<none>",
		"defaulted": "{}", "defaulted.c": "5",
	} {
		if got := def(t, spec, p); got != want {
			t.Errorf("default at %q = %s, want %s", p, got, want)
		}
	}
}

// A chart that declares no defaults gets a spec with none at any depth, whatever values.yaml holds:
// the CRD is crdgen's render (the 2.13.136 generator) with its `default: {}` removed where nothing
// below it is defaulted.
func TestApplyValuesDefaults_NoSchemaDefaultsMeansNoDefaultsAtAnyDepth(t *testing.T) {
	const bare = `{"type":"object","properties":{"restdefinitions":{"type":"object","properties":{"quota":{"type":"object","properties":{"enabled":{"type":"boolean"}}}}},"replicas":{"type":"integer"}}}`
	spec, _ := genWith(t, bare, novaValues)
	var walk func(n *apiextensionsv1.JSONSchemaProps, path string)
	walk = func(n *apiextensionsv1.JSONSchemaProps, path string) {
		if n.Default != nil {
			t.Errorf("default %s at %q, want none", n.Default.Raw, path)
		}
		for k, c := range n.Properties {
			walk(&c, path+"."+k)
		}
	}
	walk(spec, "")
}

func TestApplyValuesDefaults_NoValuesYaml(t *testing.T) {
	spec, _ := genWith(t, novaSchema, "")
	for _, p := range []string{"", "restdefinitions", "restdefinitions.quota", "restdefinitions.quota.enabled", "replicas", "plain"} {
		if got := def(t, spec, p); got != "<none>" {
			t.Errorf("a chart with no values.yaml: default at %q = %s, want none", p, got)
		}
	}
}

func TestApplyValuesDefaults_NullKeyIsUnset(t *testing.T) {
	spec, _ := genWith(t, novaSchema, `{"restdefinitions": {"quota": {"enabled": null}}}`)
	if got := def(t, spec, "restdefinitions.quota.enabled"); got != "<none>" {
		t.Fatalf("`enabled: null` unsets the key in helm; default = %s, want none", got)
	}
}

func TestApplyValuesDefaults_InvalidValueIsNotADefault(t *testing.T) {
	spec, invalid := genWith(t, novaSchema, `{"replicas": "three"}`)
	if got := def(t, spec, "replicas"); got != "<none>" {
		t.Fatalf("default = %s, want none: a string is not an integer", got)
	}
	if len(invalid) != 1 || invalid[0].Path != "replicas" || !invalid[0].Invalid {
		t.Fatalf("invalid = %+v, want one entry for replicas", invalid)
	}
}

func TestApplyValuesDefaults_ObjectWithRequiredGetsNoEmptyDefault(t *testing.T) {
	const s = `{"type":"object","properties":{"db":{"type":"object","required":["host"],"properties":{"host":{"type":"string"},"port":{"type":"integer","default":1}}}}}`
	spec, _ := genWith(t, s, `{"db":{"host":"h","port":5432}}`)
	if got := def(t, spec, "db.port"); got != "5432" {
		t.Fatalf("db.port = %s", got)
	}
	if got := def(t, spec, "db"); got != "<none>" {
		t.Fatalf("db has required, crdgen withheld {}: %s", got)
	}
}

func TestSchemaDefaultDifferences(t *testing.T) {
	got := DescribeDifferences(SchemaDefaultDifferences([]byte(novaSchema), decodeValues(t, novaValues)), 10)
	want := "restdefinitions.group.enabled: schema default, no values.yaml key; " +
		"restdefinitions.quota.enabled: schema=false values.yaml=true; " +
		"rules[].verb: schema default, no values.yaml key"
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	// Aligned: values.yaml agrees (1 equals 1.0), or the schema has no default.
	aligned := `{"type":"object","properties":{"n":{"type":"number","default":1.0},"s":{"type":"string"}}}`
	vals := map[string]any{"n": json.Number("1"), "s": "x"}
	if d := SchemaDefaultDifferences([]byte(aligned), vals); len(d) != 0 {
		t.Fatalf("aligned chart reports %v", d)
	}
}

func TestDescribeDifferences_IsBounded(t *testing.T) {
	var d []DefaultDifference
	for i := 0; i < 13; i++ {
		d = append(d, DefaultDifference{Path: "p" + string(rune('a'+i)), Schema: "1"})
	}
	got := DescribeDifferences(d, 10)
	if !strings.HasSuffix(got, "; +3 more") || strings.Count(got, "schema default") != 10 {
		t.Fatalf("got %q", got)
	}
}

// An object the AUTHOR gave a default keeps what crdgen gave it (`{}`) when values.yaml has the key,
// and loses it when values.yaml has none (rule 2, as for a leaf).
func TestApplyValuesDefaults_ObjectWithAnAuthoredDefault(t *testing.T) {
	const s = `{"type":"object","properties":{"o":{"type":"object","default":{},"properties":{"x":{"type":"string"}}}}}`
	crd, err := GenerateCRD([]byte(s), schema.GroupVersionKind{Group: "test.krateo.io", Version: "v1", Kind: "Nova"})
	if err != nil {
		t.Fatal(err)
	}
	sp := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	if sp.Properties["o"].Default == nil {
		t.Fatalf("premise: crdgen must keep the author's default on o")
	}
	withKey, _ := genWith(t, s, `{"o":{"x":"y"}}`)
	if got := def(t, withKey, "o"); got != "{}" {
		t.Errorf("values.yaml has o: default = %s, want {}", got)
	}
	if got := def(t, withKey, "o.x"); got != "<none>" {
		t.Errorf("o.x has no schema default: default = %s, want none", got)
	}
	withoutKey, _ := genWith(t, s, `{"other":1}`)
	if got := def(t, withoutKey, "o"); got != "<none>" {
		t.Errorf("values.yaml has no o: default = %s, want none", got)
	}
}
