package composition

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/template/parse"

	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"
)

// Whether a render calls `lookup`, decided by PARSING the templates helm would render and looking for the
// function in a call, not by searching for the word (a chart that only mentions `lookup` in a comment,
// as audit-page, dashboard-page, observability-page and portal-agents do, calls nothing).
//
// SAFETY DIRECTION: a false "no lookup" applies stale RBAC; a false "lookup" costs one chart-inspector
// call. So everything this file cannot decide counts as a call: a template that does not parse, a node
// type it does not know, a value or file that holds template text it cannot parse.
//
// What is scanned:
//   - every file under templates/ of the chart and of each subchart at any depth: manifests, _helpers.tpl,
//     *.tpl, and NOTES.txt too (helm executes NOTES.txt in the same render, so a lookup there reads the
//     cluster even though its output is not a manifest). Files of any extension: helm parses them all.
//   - when ANY chart of the tree calls `tpl` (which renders whatever string it is given): every string
//     of every chart's values.yaml, and of the composition's values, that holds `{{` is parsed the same
//     way, and so is every other file of the chart that holds `{{` (`tpl (.Files.Get "x.tmpl") .`).
//     A string without `{{` is data, not a call, so the word in a value is not enough. A chart that
//     never calls `tpl` never renders a value, so its values are not looked at.
//
// A template that cannot call `tpl` cannot turn a string into a call: `lookup` is a function name
// resolved when the template is parsed, never from data.

// chartFacts is what the scan of one chart (with its subcharts) established.
type chartFacts struct {
	// Lookup: some template, or (with Tpl) some default value or file, calls `lookup`, or could not be read.
	Lookup bool
	// Tpl: some template of the tree calls `tpl`, so a composition value is rendered as a template.
	Tpl bool
}

// textCalls parses text as a Go template with helm's delimiters and reports whether it calls the named
// function. Unknown functions do not fail the parse (SkipFuncCheck); a parse error reports ok=false.
func textCalls(text string, fn string) (called, ok bool) {
	treeSet := map[string]*parse.Tree{}
	t := parse.New("scan")
	t.Mode = parse.SkipFuncCheck
	if _, err := t.Parse(text, "", "", treeSet); err != nil {
		return false, false
	}
	for _, tr := range treeSet {
		if tr == nil || tr.Root == nil {
			continue
		}
		c, known := nodeCalls(tr.Root, fn)
		if !known {
			return false, false
		}
		if c {
			called = true
		}
	}
	return called, true
}

// nodeCalls walks a node. known=false is a node type this code was not written for.
func nodeCalls(n parse.Node, fn string) (called, known bool) {
	switch n := n.(type) {
	case nil:
		return false, true
	case *parse.ListNode:
		if n == nil {
			return false, true
		}
		for _, c := range n.Nodes {
			cc, k := nodeCalls(c, fn)
			if !k {
				return false, false
			}
			called = called || cc
		}
		return called, true
	case *parse.ActionNode:
		return nodeCalls(n.Pipe, fn)
	case *parse.PipeNode:
		if n == nil {
			return false, true
		}
		for _, c := range n.Cmds {
			cc, k := nodeCalls(c, fn)
			if !k {
				return false, false
			}
			called = called || cc
		}
		return called, true
	case *parse.CommandNode:
		for _, a := range n.Args {
			cc, k := nodeCalls(a, fn)
			if !k {
				return false, false
			}
			called = called || cc
		}
		return called, true
	case *parse.IdentifierNode:
		return n.Ident == fn, true
	case *parse.ChainNode:
		return nodeCalls(n.Node, fn)
	case *parse.IfNode:
		return branchCalls(&n.BranchNode, fn)
	case *parse.RangeNode:
		return branchCalls(&n.BranchNode, fn)
	case *parse.WithNode:
		return branchCalls(&n.BranchNode, fn)
	case *parse.TemplateNode:
		return nodeCalls(n.Pipe, fn)
	case *parse.TextNode, *parse.FieldNode, *parse.VariableNode, *parse.DotNode, *parse.NilNode,
		*parse.BoolNode, *parse.NumberNode, *parse.StringNode, *parse.BreakNode, *parse.ContinueNode,
		*parse.CommentNode:
		return false, true
	}
	return false, false
}

func branchCalls(b *parse.BranchNode, fn string) (called, known bool) {
	for _, c := range []parse.Node{b.Pipe, b.List, b.ElseList} {
		// a typed nil *ListNode / *PipeNode is handled by the cases above
		cc, k := nodeCalls(c, fn)
		if !k {
			return false, false
		}
		called = called || cc
	}
	return called, true
}

// stringsCall reports whether any string (or map key) in a decoded JSON/YAML value holds template text
// that calls `lookup`. A string with `{{` that does not parse counts as a call.
func stringsCall(v any) bool {
	switch v := v.(type) {
	case string:
		return textHoldsLookup(v)
	case map[string]any:
		for k, e := range v {
			if textHoldsLookup(k) || stringsCall(e) {
				return true
			}
		}
	case []any:
		for _, e := range v {
			if stringsCall(e) {
				return true
			}
		}
	}
	return false
}

// textHoldsLookup: template text (it holds `{{`) that calls lookup, or cannot be parsed.
func textHoldsLookup(s string) bool {
	if !strings.Contains(s, "{{") {
		return false
	}
	called, ok := textCalls(s, "lookup")
	return called || !ok
}

// valuesCallLookup reports whether the composition's values (JSON) hold template text that calls
// `lookup`. Undecodable values count as a call.
func valuesCallLookup(raw []byte) bool {
	if !bytes.Contains(raw, []byte("{{")) {
		return false
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return true
	}
	return stringsCall(v)
}

// archiveFacts scans the chart archive in r.
func archiveFacts(r io.Reader) (chartFacts, error) {
	ch, err := loader.LoadArchive(r)
	if err != nil {
		return chartFacts{}, fmt.Errorf("loading chart archive: %w", err)
	}
	return chartFactsOf(ch), nil
}

// chartFactsOf scans a loaded chart and its subcharts at any depth.
func chartFactsOf(ch *chart.Chart) chartFacts {
	var f chartFacts
	var charts []*chart.Chart
	var collect func(c *chart.Chart)
	collect = func(c *chart.Chart) {
		charts = append(charts, c)
		for _, d := range c.Dependencies() {
			collect(d)
		}
	}
	collect(ch)

	for _, c := range charts {
		for _, t := range c.Templates {
			text := string(t.Data)
			if called, ok := textCalls(text, "lookup"); called || !ok {
				f.Lookup = true
			}
			if called, ok := textCalls(text, "tpl"); called || !ok {
				f.Tpl = true // unknown counts as rendering strings
			}
		}
	}
	if !f.Tpl {
		return f
	}
	// Some template renders strings: default values and chart files are template text too.
	for _, c := range charts {
		if stringsCall(map[string]any(c.Values)) {
			f.Lookup = true
		}
		for _, file := range c.Files {
			if file.Name == chartValuesFile || file.Name == "Chart.yaml" {
				continue
			}
			if textHoldsLookup(string(file.Data)) {
				f.Lookup = true
			}
		}
	}
	return f
}

const chartValuesFile = "values.yaml"
