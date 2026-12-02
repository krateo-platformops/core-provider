package generation

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// A values.schema.json field declared as a union of a number and a string (#776) is generated as an
// untyped CRD field (normalizeIntOrStringUnions), which the apiserver accepts with ANY value. The
// narrowing to "a number or a string" is a ValidatingAdmissionPolicy built from the paths this file
// computes. The paths come from a walk over the same schema, with the same predicate
// (isNumberOrStringUnion) that untypes the fields, so the policy and the CRD cannot name different
// fields.

// SegKind is one step of a NumberOrStringPath.
type SegKind int

const (
	// SegProp is a named property of an object.
	SegProp SegKind = iota
	// SegItems is every element of an array.
	SegItems
	// SegValues is every value of a map (additionalProperties).
	SegValues
)

// PathSeg is one step from the root of a composition object down to a number|string field.
type PathSeg struct {
	Kind SegKind
	Name string // SegProp only
}

// NumberOrStringPath addresses a number|string field from the composition's root: the first step is
// always the property "spec".
type NumberOrStringPath []PathSeg

// Display is the path as a reader writes it: spec.defaultAlerts.alerts[].threshold ("[]" is an
// array's elements, ".*" a map's values).
func (p NumberOrStringPath) Display() string {
	var b strings.Builder
	for i, s := range p {
		switch s.Kind {
		case SegProp:
			if i > 0 {
				b.WriteString(".")
			}
			b.WriteString(s.Name)
		case SegItems:
			b.WriteString("[]")
		case SegValues:
			b.WriteString(".*")
		}
	}
	return b.String()
}

// NumberOrStringPaths returns where specSchema (the chart's values.schema.json spec schema, as
// authored) declares a number|string union, below the composition's `spec`, sorted by Display. It
// follows local $ref (#/...) and allOf members. A property name is never a reason to skip: every
// segment is addressed by index (see celPath), which takes any string.
//
// skipped names the unions the policy does NOT reach, because they sit where a path cannot name them:
// inside a oneOf/anyOf that is not itself the number|string union, a not, an if/then/else, patternProperties,
// additionalItems, a tuple `items`, dependencies. Those fields are still untyped (the normalizer
// untypes every such union) and so accept any value, which is why they are returned and reported.
func NumberOrStringPaths(specSchema []byte) (paths []NumberOrStringPath, skipped []string) {
	var root map[string]any
	if err := json.Unmarshal(specSchema, &root); err != nil {
		return nil, nil
	}
	seen := map[string]bool{}
	seenSkipped := map[string]bool{}
	var walk func(node map[string]any, at NumberOrStringPath, refs map[string]bool)
	walk = func(node map[string]any, at NumberOrStringPath, refs map[string]bool) {
		if ref, ok := node["$ref"].(string); ok {
			target := resolveRef(root, ref)
			if target == nil || refs[ref] {
				return
			}
			next := map[string]bool{ref: true}
			for k := range refs {
				next[k] = true
			}
			walk(target, at, next)
			return
		}
		for _, key := range []string{"oneOf", "anyOf"} {
			if raw, ok := node[key]; ok && isNumberOrStringUnion(raw) {
				d := at.Display()
				if seen[d] {
					return
				}
				seen[d] = true
				paths = append(paths, at)
				return
			}
		}
		if props, ok := node["properties"].(map[string]any); ok {
			for name, c := range props {
				if cm, ok := c.(map[string]any); ok {
					walk(cm, append(append(NumberOrStringPath{}, at...), PathSeg{Kind: SegProp, Name: name}), refs)
				}
			}
		}
		if items, ok := node["items"].(map[string]any); ok {
			walk(items, append(append(NumberOrStringPath{}, at...), PathSeg{Kind: SegItems}), refs)
		}
		if ap, ok := node["additionalProperties"].(map[string]any); ok {
			walk(ap, append(append(NumberOrStringPath{}, at...), PathSeg{Kind: SegValues}), refs)
		}
		if all, ok := node["allOf"].([]any); ok {
			for _, m := range all {
				if mm, ok := m.(map[string]any); ok {
					walk(mm, at, refs)
				}
			}
		}
		// What the walk cannot name: say it.
		for _, key := range []string{"oneOf", "anyOf", "not", "if", "then", "else", "patternProperties", "additionalItems", "dependencies", "dependentSchemas", "prefixItems"} {
			if sub, ok := node[key]; ok && containsUnion(sub) {
				note := at.Display() + " (inside " + key + ")"
				if !seenSkipped[note] {
					seenSkipped[note] = true
					skipped = append(skipped, note)
				}
			}
		}
		if tuple, ok := node["items"].([]any); ok && containsUnion(tuple) {
			note := at.Display() + " (inside a tuple items)"
			if !seenSkipped[note] {
				seenSkipped[note] = true
				skipped = append(skipped, note)
			}
		}
	}
	walk(root, NumberOrStringPath{{Kind: SegProp, Name: "spec"}}, map[string]bool{})
	sort.Slice(paths, func(i, j int) bool { return paths[i].Display() < paths[j].Display() })
	sort.Strings(skipped)
	return paths, skipped
}

// containsUnion reports whether a decoded schema fragment holds a number|string union anywhere.
func containsUnion(v any) bool {
	switch n := v.(type) {
	case map[string]any:
		if isNumberOrStringAuthored(n) {
			return true
		}
		for _, c := range n {
			if containsUnion(c) {
				return true
			}
		}
	case []any:
		for _, c := range n {
			if containsUnion(c) {
				return true
			}
		}
	}
	return false
}

// resolveRef follows a local JSON pointer ("#/$defs/q") in root, nil when it does not resolve.
func resolveRef(root map[string]any, ref string) map[string]any {
	if !strings.HasPrefix(ref, "#/") {
		return nil
	}
	var cur any = root
	for _, part := range strings.Split(ref[2:], "/") {
		part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[part]
	}
	out, _ := cur.(map[string]any)
	return out
}

// isNumberOrStringAuthored reports whether an authored schema node is a number|string union.
func isNumberOrStringAuthored(node map[string]any) bool {
	for _, key := range []string{"oneOf", "anyOf"} {
		if raw, ok := node[key]; ok && isNumberOrStringUnion(raw) {
			return true
		}
	}
	return false
}

// isNumberOrString reports whether a decoded JSON value is a number or a string.
func isNumberOrString(v any) bool {
	switch v.(type) {
	case string, json.Number, float64, float32, int, int32, int64, uint, uint32, uint64:
		return true
	}
	return false
}

// celPath builds the check for one path: true when the field is absent or a number or a string, for
// every element of every array and every value of every map on the way. Every segment below `spec` is
// addressed by INDEX, `'name' in m` as the presence guard and `m['name']` as the access, never by
// field selection. In a ValidatingAdmissionPolicy the object is dynamically typed and its children are
// maps, so Kubernetes' property-name escaping (__dash__, __in__) does not apply: MEASURED on 1.36, a
// policy that selected `my__dash__key` was accepted and never fired. An index takes any string, so a
// name with a dash, a dot, a double underscore, a leading digit or a reserved word is checked like any
// other.
func celPath(p NumberOrStringPath) string {
	var gen func(expr string, segs NumberOrStringPath, depth int) string
	gen = func(expr string, segs NumberOrStringPath, depth int) string {
		if len(segs) == 0 {
			return fmt.Sprintf("(type(%[1]s) == int || type(%[1]s) == uint || type(%[1]s) == double || type(%[1]s) == string)", expr)
		}
		switch s := segs[0]; s.Kind {
		case SegProp:
			key := strconv.Quote(s.Name)
			return fmt.Sprintf("!(%s in %s) || %s", key, expr, gen(fmt.Sprintf("%s[%s]", expr, key), segs[1:], depth))
		case SegItems:
			v := fmt.Sprintf("e%d", depth)
			return fmt.Sprintf("%s.all(%s, %s)", expr, v, gen(v, segs[1:], depth+1))
		default:
			k := fmt.Sprintf("k%d", depth)
			return fmt.Sprintf("%s.all(%s, %s)", expr, k, gen(fmt.Sprintf("%s[%s]", expr, k), segs[1:], depth+1))
		}
	}
	// p[0] is always `spec`, which has a field of its own on the object.
	return fmt.Sprintf("!has(object.spec) || %s", gen("object.spec", p[1:], 0))
}

// Validation is one rule of the generated admission policy.
type Validation struct {
	Expression string
	Message    string
}

// NumberOrStringValidations is the admission policy's rules for paths, one per path, in order.
func NumberOrStringValidations(paths []NumberOrStringPath) []Validation {
	out := make([]Validation, 0, len(paths))
	for _, p := range paths {
		expr := celPath(p)
		out = append(out, Validation{Expression: expr, Message: p.Display() + " must be a number or a string"})
	}
	return out
}
