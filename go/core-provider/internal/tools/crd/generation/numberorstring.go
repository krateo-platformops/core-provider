package generation

import (
	"encoding/json"
	"fmt"
	celescape "k8s.io/apiserver/pkg/cel"
	"math"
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

// NumberOrStringPath addresses an untyped union field from the composition's root: the first step is
// always the property "spec". Types is the set of kinds the chart's schema authored for it, in
// canonical order (see unionTypeOrder): the admission policy admits exactly those. The name is from
// #776, where the only union was number|string; since #784 a type array such as ["string","number",
// "boolean"] is the same mechanism with another set.
type NumberOrStringPath struct {
	Segs  []PathSeg
	Types []string
}

func (p NumberOrStringPath) with(s PathSeg) NumberOrStringPath {
	return NumberOrStringPath{Segs: append(append([]PathSeg{}, p.Segs...), s)}
}

// Display is the path as a reader writes it: spec.defaultAlerts.alerts[].threshold ("[]" is an
// array's elements, ".*" a map's values).
func (p NumberOrStringPath) Display() string {
	var b strings.Builder
	for i, s := range p.Segs {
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
		if types, ok := authoredUnionTypes(node); ok {
			d := at.Display()
			if seen[d] {
				return
			}
			seen[d] = true
			at.Types = types
			paths = append(paths, at)
			return
		}
		if props, ok := node["properties"].(map[string]any); ok {
			for name, c := range props {
				if cm, ok := c.(map[string]any); ok {
					walk(cm, at.with(PathSeg{Kind: SegProp, Name: name}), refs)
				}
			}
		}
		if items, ok := node["items"].(map[string]any); ok {
			walk(items, at.with(PathSeg{Kind: SegItems}), refs)
		}
		if ap, ok := node["additionalProperties"].(map[string]any); ok {
			walk(ap, at.with(PathSeg{Kind: SegValues}), refs)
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
	walk(root, NumberOrStringPath{Segs: []PathSeg{{Kind: SegProp, Name: "spec"}}}, map[string]bool{})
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

// isNumberOrStringAuthored reports whether an authored schema node is an untyped union: a number|string
// oneOf/anyOf, or a type array (#784).
func isNumberOrStringAuthored(node map[string]any) bool {
	_, ok := authoredUnionTypes(node)
	return ok
}

// unionTypeOrder is the canonical order of the kinds a union may name. The policy's expression and
// message follow it, so one authored set is one policy whatever order the chart wrote it in.
var unionTypeOrder = []string{"number", "integer", "string", "boolean", "null", "object", "array"}

// authoredUnionTypes is THE predicate for an untyped union, used by the normalizer (which untypes the
// field), the path walk (which names it for the policy) and the defaults check. It returns the kinds the
// node authored, in canonical order: {number, string} for a number|string oneOf/anyOf, the members of
// a `type` array otherwise (typeArrayUnion).
func authoredUnionTypes(node map[string]any) ([]string, bool) {
	for _, key := range []string{"oneOf", "anyOf"} {
		if raw, ok := node[key]; ok && isNumberOrStringUnion(raw) {
			return []string{"number", "string"}, true
		}
	}
	return typeArrayUnion(node)
}

// typeArrayUnion reports whether node's `type` is a JSON array that crdgen cannot carry: two or more
// distinct kinds besides null, not exactly {integer, string} (crdgen's native int-or-string, null or
// not). Such an array is narrowed by crdgen to its first member. It returns the kinds in canonical
// order, null included when authored. A node that has structure of its own (properties, items,
// additionalProperties) is left to crdgen: an untyped node cannot carry them, and a member that is
// an unknown word is not ours to interpret.
func typeArrayUnion(node map[string]any) ([]string, bool) {
	arr, ok := node["type"].([]any)
	if !ok {
		return nil, false
	}
	for _, k := range []string{"properties", "items", "additionalProperties", "patternProperties"} {
		if _, has := node[k]; has {
			return nil, false
		}
	}
	have := map[string]bool{}
	for _, e := range arr {
		t, ok := e.(string)
		if !ok || !containsString(unionTypeOrder, t) {
			return nil, false
		}
		have[t] = true
	}
	nonNull := 0
	for t := range have {
		if t != "null" {
			nonNull++
		}
	}
	if nonNull < 2 || (nonNull == 2 && have["integer"] && have["string"]) {
		return nil, false
	}
	var out []string
	for _, t := range unionTypeOrder {
		if have[t] {
			out = append(out, t)
		}
	}
	return out, true
}

func containsString(l []string, s string) bool {
	for _, e := range l {
		if e == s {
			return true
		}
	}
	return false
}

// matchesUnionTypes reports whether a decoded JSON value is one of the kinds (an integer is a number
// with no fraction). It is the defaults check's twin of the policy's CEL type list.
func matchesUnionTypes(v any, types []string) bool {
	for _, t := range types {
		switch t {
		case "null":
			if v == nil {
				return true
			}
		case "string":
			if _, ok := v.(string); ok {
				return true
			}
		case "boolean":
			if _, ok := v.(bool); ok {
				return true
			}
		case "object":
			if _, ok := v.(map[string]any); ok {
				return true
			}
		case "array":
			if _, ok := v.([]any); ok {
				return true
			}
		case "number", "integer":
			f, ok := numberOf(v)
			if ok && (t == "number" || f == math.Trunc(f)) {
				return true
			}
		}
	}
	return false
}

func numberOf(v any) (float64, bool) {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint32:
		return float64(n), true
	case uint64:
		return float64(n), true
	}
	return 0, false
}

// celTypes are the CEL type names that make up a kind: number is every numeric type, integer only the
// whole ones.
var celTypes = map[string][]string{
	"number":  {"int", "uint", "double"},
	"integer": {"int", "uint"},
	"string":  {"string"},
	"boolean": {"bool"},
	"null":    {"null_type"},
	"object":  {"map"},
	"array":   {"list"},
}

var typeNoun = map[string]string{
	"number": "a number", "integer": "an integer", "string": "a string", "boolean": "a boolean",
	"null": "null", "object": "an object", "array": "an array",
}

// allowedPhrase is "a number or a string", "a number, a string or a boolean".
func allowedPhrase(types []string) string {
	var ns []string
	for _, t := range types {
		ns = append(ns, typeNoun[t])
	}
	if len(ns) == 1 {
		return ns[0]
	}
	return strings.Join(ns[:len(ns)-1], ", ") + " or " + ns[len(ns)-1]
}

// celTypeCheck is `type(e) == int || ...` for the kinds, without a duplicate.
func celTypeCheck(expr string, types []string) string {
	var parts []string
	seen := map[string]bool{}
	for _, t := range types {
		for _, c := range celTypes[t] {
			if !seen[c] {
				seen[c] = true
				parts = append(parts, fmt.Sprintf("type(%s) == %s", expr, c))
			}
		}
	}
	return "(" + strings.Join(parts, " || ") + ")"
}

// celPath builds the check for one path: true when the field is absent or one of the authored kinds,
// for every element of every array and every value of every map on the way.
//
// The apiserver type-checks a ValidatingAdmissionPolicy against the CRD's structural schema, and the
// access form must match the node's kind there. MEASURED on 1.36 (status.typeChecking, which the CD
// reports as NumberOrStringPolicyChecked=False/TypeCheckFailed when it is not empty):
//
//   - a node with declared `properties` is an OBJECT: `"k" in obj` and `obj["k"]` are type errors
//     ("no matching overload for '@in'" / "'_[_]'"), and a field is read as obj.k (presence has(obj.k)),
//     when the name is a plain CEL identifier;
//   - a node with additionalProperties is a MAP: iterated with .all(k, ...) and read as m[k];
//   - a node with no `type` (the untyped number|string leaf, or a map or array of them) is NOT part of
//     the object's CEL type at all, so obj.leaf is "undefined field". Nothing can select it, which is why
//     the last property of a path is read from dyn(holder): the same value, typed dynamic, on which
//     `in` and indexing are defined (and take any property name, with no escaping).
//
// So the walk selects declared properties down to the holder of the last property, and from there reads
// by index. A property whose name is not a plain CEL identifier (see celField) starts the dynamic part
// at its holder.
func celPath(p NumberOrStringPath) string {
	rest := p.Segs[1:] // below spec
	// dyn is the index in rest of the first property that is read by index: the last one, or the first
	// whose name cannot be selected, whichever comes first. -1 when rest has no property.
	dyn := -1
	for i, sg := range rest {
		if sg.Kind != SegProp {
			continue
		}
		dyn = i
		if _, ok := celField(sg.Name); !ok {
			break
		}
	}
	var gen func(expr string, segs []PathSeg, depth int, at int) string
	gen = func(expr string, segs []PathSeg, depth int, at int) string {
		if len(segs) == 0 {
			return celTypeCheck(expr, p.Types)
		}
		switch s := segs[0]; s.Kind {
		case SegProp:
			if dyn >= 0 && at >= dyn {
				d := expr
				if at == dyn {
					d = "dyn(" + expr + ")"
				}
				key := strconv.Quote(s.Name)
				return fmt.Sprintf("!(%s in %s) || %s", key, d, gen(fmt.Sprintf("%s[%s]", d, key), segs[1:], depth, at+1))
			}
			f, _ := celField(s.Name)
			child := expr + "." + f
			return fmt.Sprintf("!has(%s) || %s", child, gen(child, segs[1:], depth, at+1))
		case SegItems:
			v := fmt.Sprintf("e%d", depth)
			return fmt.Sprintf("%s.all(%s, %s)", expr, v, gen(v, segs[1:], depth+1, at+1))
		default:
			k := fmt.Sprintf("k%d", depth)
			return fmt.Sprintf("%s.all(%s, %s)", expr, k, gen(fmt.Sprintf("%s[%s]", expr, k), segs[1:], depth+1, at+1))
		}
	}
	root := "object.spec"
	if dyn == -1 {
		// spec itself is the union, or a list or map of it: read it dynamically like any untyped value.
		root = "dyn(object.spec)"
	}
	return fmt.Sprintf("!has(object.spec) || %s", gen(root, rest, 0, 0))
}

// celField is the identifier a declared property is selected by, and ok is true only when that is the
// name itself. Kubernetes escapes a name that is not a CEL identifier ('-' as __dash__, '.' as __dot__,
// '__' as __underscores__, a reserved word w as __w__) for the TYPE CHECKER, but the admission plugin
// evaluates the policy on the object's own keys and does not unescape: MEASURED on 1.36, a policy that
// selected my__dash__key type-checked clean and never fired, because the key is "my-key". So an escaped
// name is unusable on both sides, and a property whose name needs escaping is read by index on a dynamic
// holder instead (see celPath), where the literal key is used and nothing is escaped.
func celField(name string) (string, bool) {
	esc, ok := celescape.Escape(name)
	return esc, ok && esc == name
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
		out = append(out, Validation{Expression: expr, Message: p.Display() + " must be " + allowedPhrase(p.Types)})
	}
	return out
}
