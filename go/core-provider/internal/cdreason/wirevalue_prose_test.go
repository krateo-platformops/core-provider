package cdreason

import (
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"sort"
	"testing"
)

// registryIdentifiers returns the Go identifiers of the package-level rows declared in cdreason.go
// (a var initialised by a call to ready or on), read with go/ast because the runtime registry holds
// the reason strings, not the identifiers that declared them.
func registryIdentifiers(t *testing.T) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "cdreason.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, d := range file.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			continue
		}
		for _, s := range gd.Specs {
			vs := s.(*ast.ValueSpec)
			for i, v := range vs.Values {
				call, ok := v.(*ast.CallExpr)
				if !ok || i >= len(vs.Names) {
					continue
				}
				if fn, ok := call.Fun.(*ast.Ident); ok && (fn.Name == "ready" || fn.Name == "on") {
					ids = append(ids, vs.Names[i].Name)
				}
			}
		}
	}
	return ids
}

// leakedIdentifiers returns the identifiers that text names as a whole word.
func leakedIdentifiers(text string, identifiers []string) []string {
	var out []string
	for _, id := range identifiers {
		if regexp.MustCompile(`\b` + regexp.QuoteMeta(id) + `\b`).MatchString(text) {
			out = append(out, id)
		}
	}
	return out
}

// Prose in the table names a reason by the string a writer emits (the wire value), never by the Go
// identifier of the constant that declares it: `ControllerUnavailable` is the identifier of the
// ControllerActive row whose reason string is `Unavailable`, and a consumer vendoring from the prose
// would look for a string no writer emits (found by installer). An identifier is a leak when it is
// not itself the reason string or the condition type of any registered row.
func TestProseNamesWireValuesNotGoIdentifiers(t *testing.T) {
	strs := map[string]bool{}
	for _, r := range Table() {
		strs[r.String()] = true
		strs[string(r.Type())] = true // a condition type is a wire value too: ValuesSchemaAuthored=False
	}
	var differing []string
	for _, id := range registryIdentifiers(t) {
		if !strs[id] {
			differing = append(differing, id)
		}
	}
	sort.Strings(differing)
	// Control: the extraction must find the identifier of a row whose string differs, and the
	// matcher must find it in text and refuse a longer word containing it.
	found := false
	for _, id := range differing {
		found = found || id == "ControllerUnavailable"
	}
	if !found || len(leakedIdentifiers("a ControllerUnavailable b", differing)) != 1 ||
		len(leakedIdentifiers("ControllerUnavailableX", differing)) != 0 {
		t.Fatalf("control: identifier extraction or matching is broken (%d differing identifiers)", len(differing))
	}
	checked := 0
	for _, r := range Table() {
		fields := map[string]string{"meaning": r.Meaning(), "clears note": r.Clears().Note, "action": r.Action()}
		for name, text := range fields {
			checked++
			if leaks := leakedIdentifiers(text, differing); len(leaks) > 0 {
				t.Errorf("%s/%s/%s %s names the Go identifier %v, whose reason string differs: name the wire value (for example ControllerActive=False/Unavailable)", r.Type(), r, r.Status(), name, leaks)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no field was checked")
	}
}
