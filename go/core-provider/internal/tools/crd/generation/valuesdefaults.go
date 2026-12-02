package generation

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiservervalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	k8sjson "k8s.io/apimachinery/pkg/util/json"
)

// DefaultDifference is one place where the chart's values.schema.json and its values.yaml disagree
// about a default (#686), or where values.yaml's value could not become a CRD default.
type DefaultDifference struct {
	// Path is the dotted values path ("restdefinitions.quota.enabled"); "[]" marks an array's items
	// and ".*" a map's values.
	Path string
	// Schema is the schema's default as JSON, "" when it declares none.
	Schema string
	// Values is values.yaml's value as JSON, "" when it has no key at Path.
	Values string
	// Invalid is set when values.yaml has a value at Path that the schema's own constraints refuse,
	// so it was NOT made a default (the apiserver would refuse the whole CRD).
	Invalid bool
	// SchemaType is the type the generated CRD schema has at Path, set with Invalid ("string",
	// "integer", "int-or-string", or "untyped" for a node with no type), so a reader can see what
	// the value was checked against.
	SchemaType string
}

// DefaultKind is which of the three disagreements a DefaultDifference is.
type DefaultKind string

const (
	// KindValueDiffers: the schema and values.yaml both give a value and they differ.
	KindValueDiffers DefaultKind = "valueDiffers"
	// KindSchemaDefaultWithoutValuesKey: the schema declares a default and values.yaml has no key.
	KindSchemaDefaultWithoutValuesKey DefaultKind = "schemaDefaultWithoutValuesKey"
	// KindValuesValueInvalid: values.yaml has a value the generated CRD schema refuses.
	KindValuesValueInvalid DefaultKind = "valuesValueInvalid"
)

// Kind classifies d. The status list (status.schemaDefaults) and the condition message are both cut
// from it, so they cannot disagree about what an entry is.
func (d DefaultDifference) Kind() DefaultKind {
	switch {
	case d.Invalid:
		return KindValuesValueInvalid
	case d.Values == "":
		return KindSchemaDefaultWithoutValuesKey
	default:
		return KindValueDiffers
	}
}

// maxPrintedValue bounds a values.yaml value printed in a condition message: a chart can put a
// whole document at a path, and the message is a status field.
const maxPrintedValue = 80

func truncateValue(v string) string {
	if len(v) <= maxPrintedValue {
		return v
	}
	cut := maxPrintedValue
	for cut > 0 && !utf8.RuneStart(v[cut]) {
		cut-- // never split a multi-byte character
	}
	return v[:cut] + "...(" + strconv.Itoa(len(v)) + " bytes)"
}

// String is the form the condition message uses.
func (d DefaultDifference) String() string {
	switch d.Kind() {
	case KindValuesValueInvalid:
		typ := ""
		if d.SchemaType != "" {
			typ = ", whose generated type is " + d.SchemaType
		}
		return fmt.Sprintf("%s: values.yaml=%s is not valid against the CRD schema%s, so it is not a default", d.Path, truncateValue(d.Values), typ)
	case KindSchemaDefaultWithoutValuesKey:
		return d.Path + ": schema default, no values.yaml key"
	default:
		return fmt.Sprintf("%s: schema=%s values.yaml=%s", d.Path, d.Schema, d.Values)
	}
}

// ApplyValuesDefaults makes the generated CRD's defaults agree with the chart's values.yaml where the
// chart's values.schema.json declares a default (#686), and adds none. It rewrites every `default` in
// the spec schema of every version of crd, in place, and returns the values.yaml values it could not
// use. authored is the chart's values.schema.json spec schema as the chart wrote it (not crdgen's
// output, which adds a `default: {}` the author never wrote).
//
// Why. helm never applies a values.schema.json default: a `helm install` of the chart takes its
// defaults from values.yaml. crdgen puts the schema's defaults in the CRD, and `default: {}` on every
// object without `required`, so the apiserver materializes an omitted object and with it every nested
// default. Where a schema default disagrees with values.yaml, a Composition and a plain `helm
// install` of the same chart behaved differently, silently (nova-kog 0.1.10
// restdefinitions.quota.enabled: schema false, values.yaml true). The decision (Diego, 2026-11-28) is
// that the CRD follows values.yaml, so the two install paths agree by construction.
//
// Replace, never add (Diego, 2026-11-28, after 2.13.137: selfservice forbids `vcluster` and `global`
// with `!has(self.vcluster)`, declares no default for them, and values.yaml sets them; defaulting
// them made the apiserver add them before validation and reject every CR). For a field the schema
// does not default, the spec omits it and helm fills it from values.yaml at render, exactly as `helm
// install` does, so adding a default there agrees with nothing and breaks has()-style rules.
//
// The rules, per schema property at a path:
//  1. The schema DECLARES a default at the path and values.yaml has a scalar, list or map there: the
//     CRD default is the values.yaml value, replacing the schema's.
//  2. The schema declares a default and values.yaml has no key (or null, which helm treats as unset):
//     there is NO default, because helm would not apply it either. This holds below arrays and maps
//     too: the defaults inside `items` and `additionalProperties` come from no values.yaml path.
//  3. The schema declares NO default at the path: the CRD has none, whatever values.yaml holds. A
//     values.yaml key with no schema property is left alone too: the CRD cannot default what it does
//     not declare.
//  4. An object that declares properties keeps crdgen's `default: {}` ONLY when crdgen gave it one
//     and either a descendant received a (replaced) default, or the authored schema declared a
//     default on the object and values.yaml has the key. An object without those gets no `default`.
//     This function never adds a `default: {}`: where crdgen withheld it (an object with
//     `required`), it stays withheld; with no schema defaults anywhere the result has none.
//  5. CRD defaulting applies to omitted fields only, so values a composition already stores do not
//     change. (The apiserver also applies defaults when it READS, so a served schema is not rewritten
//     in place unless the difference is defaults-only: see specdrift.go, which also takes the
//     removal of defaults 2.13.137 to 2.13.140 added.)
//
// A values.yaml value the schema's constraints refuse (a type mismatch, an enum, a bound) is not made
// a default and is returned with Invalid set, whether or not the schema declares a default there:
// helm validates values.yaml against the schema, and one bad default would refuse the whole CRD.
func ApplyValuesDefaults(crd *apiextensionsv1.CustomResourceDefinition, values map[string]any, authored []byte) []DefaultDifference {
	var invalid []DefaultDifference
	if crd == nil {
		return nil
	}
	var auth map[string]any
	dec := json.NewDecoder(bytes.NewReader(authored))
	dec.UseNumber()
	if err := dec.Decode(&auth); err != nil {
		auth = nil // no authored schema to read: no default is declared anywhere, so none is set
	}
	for i := range crd.Spec.Versions {
		v := &crd.Spec.Versions[i]
		if v.Schema == nil || v.Schema.OpenAPIV3Schema == nil {
			continue
		}
		spec, ok := v.Schema.OpenAPIV3Schema.Properties["spec"]
		if !ok {
			continue
		}
		var root any
		if values != nil {
			root = values
		}
		applyNode(&spec, auth, root, values != nil, "", &invalid)
		v.Schema.OpenAPIV3Schema.Properties["spec"] = spec
	}
	sort.Slice(invalid, func(i, j int) bool { return invalid[i].Path < invalid[j].Path })
	return invalid
}

// applyNode rewrites n's default (and its descendants') from val, the values.yaml value at path, and
// auth, the authored schema node at the same path (nil when the authored schema has none there). It
// reports whether n or a descendant received a default.
func applyNode(n *apiextensionsv1.JSONSchemaProps, auth map[string]any, val any, has bool, path string, invalid *[]DefaultDifference) bool {
	if has && val == nil {
		has = false // `key: null` unsets the key in helm
	}
	_, authDefault := auth["default"]
	if len(n.Properties) > 0 {
		hadDefault := n.Default != nil
		m, _ := val.(map[string]any)
		authProps, _ := auth["properties"].(map[string]any)
		anyDefault := false
		for name, child := range n.Properties {
			cv, ch := m[name]
			ca, _ := authProps[name].(map[string]any)
			if applyNode(&child, ca, cv, has && ch, joinPath(path, name), invalid) {
				anyDefault = true
			}
			n.Properties[name] = child
		}
		n.Default = nil
		if hadDefault && len(n.Required) == 0 && (anyDefault || (authDefault && has)) {
			n.Default = &apiextensionsv1.JSON{Raw: []byte("{}")}
		}
		return anyDefault
	}
	// A leaf: scalar, list, or a map with no declared properties. Nothing below it has a values path.
	stripDefaults(n.Items)
	stripDefaults(n.AdditionalProperties)
	n.Default = nil
	if !has {
		return false
	}
	err := validAgainst(n, val)
	if types, isUnion := authoredUnionTypes(auth); err == nil && isUnion && !matchesUnionTypes(val, types) {
		// The generated field is untyped (so it accepts anything at all), and the admission policy
		// for it (internal/tools/policy) refuses every kind the chart did not author. A default of
		// another shape would make every composition refuse itself.
		err = fmt.Errorf("must be %s", allowedPhrase(types))
	}
	if err != nil {
		*invalid = append(*invalid, DefaultDifference{Path: path, Values: jsonOf(val), Invalid: true, SchemaType: schemaTypeOf(n)})
		return false
	}
	if !authDefault {
		return false // replace, never add
	}
	raw, err := json.Marshal(val)
	if err != nil {
		*invalid = append(*invalid, DefaultDifference{Path: path, Values: jsonOf(val), Invalid: true, SchemaType: schemaTypeOf(n)})
		return false
	}
	n.Default = &apiextensionsv1.JSON{Raw: raw}
	return true
}

// schemaTypeOf names the type of a generated schema node for a message.
func schemaTypeOf(n *apiextensionsv1.JSONSchemaProps) string {
	switch {
	case n.XIntOrString:
		return "int-or-string"
	case n.Type != "":
		return n.Type
	default:
		return "untyped"
	}
}

// stripDefaults removes every `default` below an items / additionalProperties schema.
func stripDefaults(x any) {
	switch s := x.(type) {
	case *apiextensionsv1.JSONSchemaPropsOrArray:
		if s == nil {
			return
		}
		stripDefaults(s.Schema)
		for i := range s.JSONSchemas {
			stripDefaults(&s.JSONSchemas[i])
		}
	case *apiextensionsv1.JSONSchemaPropsOrBool:
		if s == nil {
			return
		}
		stripDefaults(s.Schema)
	case *apiextensionsv1.JSONSchemaProps:
		if s == nil {
			return
		}
		s.Default = nil
		for k, p := range s.Properties {
			stripDefaults(&p)
			s.Properties[k] = p
		}
		stripDefaults(s.Items)
		stripDefaults(s.AdditionalProperties)
	}
}

// validAgainst checks val against n's own constraints (n's default is already cleared).
func validAgainst(n *apiextensionsv1.JSONSchemaProps, val any) error {
	var internal apiextensions.JSONSchemaProps
	if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(n, &internal, nil); err != nil {
		return err
	}
	validator, _, err := apiservervalidation.NewSchemaValidator(&internal)
	if err != nil {
		return err
	}
	// The validator wants the apiserver's number types (int64, float64), not json.Number.
	b, err := json.Marshal(val)
	if err != nil {
		return err
	}
	var native any
	if err := k8sjson.Unmarshal(b, &native); err != nil {
		return err
	}
	if errs := apiservervalidation.ValidateCustomResource(nil, native, validator); len(errs) > 0 {
		return errs.ToAggregate()
	}
	return nil
}

// SchemaDefaultDifferences lists where the chart's values.schema.json declares a `default` that
// values.yaml does not agree with (#686): a different value, or no key at all. It reads the AUTHORED
// schema, not the CRD, because crdgen's own `default: {}` on objects is not something the author
// wrote. Sorted by path.
func SchemaDefaultDifferences(specSchema []byte, values map[string]any) []DefaultDifference {
	dec := json.NewDecoder(bytes.NewReader(specSchema))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil {
		return nil
	}
	var out []DefaultDifference
	var vroot any
	if values != nil {
		vroot = values
	}
	walkAuthored(root, vroot, values != nil, "", &out)
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func walkAuthored(node map[string]any, val any, has bool, path string, out *[]DefaultDifference) {
	if has && val == nil {
		has = false
	}
	if d, ok := node["default"]; ok && path != "" {
		switch {
		case !has:
			*out = append(*out, DefaultDifference{Path: path, Schema: jsonOf(d)})
		case !jsonEqual(d, val):
			*out = append(*out, DefaultDifference{Path: path, Schema: jsonOf(d), Values: jsonOf(val)})
		}
	}
	if props, ok := node["properties"].(map[string]any); ok {
		m, _ := val.(map[string]any)
		for name, c := range props {
			if cm, ok := c.(map[string]any); ok {
				cv, ch := m[name]
				walkAuthored(cm, cv, has && ch, joinPath(path, name), out)
			}
		}
	}
	// Below an array or a map there is no values path: any default there is a schema default with no
	// values.yaml key.
	if items, ok := node["items"].(map[string]any); ok {
		walkAuthored(items, nil, false, path+"[]", out)
	}
	if ap, ok := node["additionalProperties"].(map[string]any); ok {
		walkAuthored(ap, nil, false, path+".*", out)
	}
}

func joinPath(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "." + name
}

func jsonOf(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

// jsonEqual compares two decoded JSON values, numbers by value (1 equals 1.0).
func jsonEqual(a, b any) bool {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, xv := range x {
			yv, ok := y[k]
			if !ok || !jsonEqual(xv, yv) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !jsonEqual(x[i], y[i]) {
				return false
			}
		}
		return true
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			return false
		}
		xf, e1 := x.Float64()
		yf, e2 := y.Float64()
		return e1 == nil && e2 == nil && xf == yf
	default:
		return a == b
	}
}

// DescribeDifferences renders at most max differences as "; "-joined text with a "+N more" tail.
func DescribeDifferences(diffs []DefaultDifference, max int) string {
	parts := make([]string, 0, len(diffs))
	for _, d := range diffs {
		parts = append(parts, d.String())
	}
	if len(parts) <= max {
		return strings.Join(parts, "; ")
	}
	return strings.Join(parts[:max], "; ") + fmt.Sprintf("; +%d more", len(parts)-max)
}
