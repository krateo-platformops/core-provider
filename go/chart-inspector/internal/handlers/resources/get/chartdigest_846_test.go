package resources

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// #846: the render is a helm dry-run install of the definition's chart; with spec.chart.digest set it
// must be fetched by digest (ActionConfig.Digest), never by tag. The install needs a cluster, so this
// reads the source: the one helmconfig.ActionConfig literal in the handler sets Digest from the
// definition's spec.chart.digest. A guard of mention, not of reach; the getter's refusal of a pin it
// cannot honour is plumbing's (getter.WithDigest), and the cdc refuses to ask an inspector that does not
// announce the capability this build announces.
func TestRenderPinsTheDefinitionsDigest(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "resources.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	ast.Inspect(f, func(node ast.Node) bool {
		cl, ok := node.(*ast.CompositeLit)
		if !ok {
			return true
		}
		if sel, ok := cl.Type.(*ast.SelectorExpr); !ok || sel.Sel.Name != "ActionConfig" {
			return true
		}
		n++
		pinned := false
		for _, el := range cl.Elts {
			kv, isKV := el.(*ast.KeyValueExpr)
			if !isKV {
				continue
			}
			if k, isIdent := kv.Key.(*ast.Ident); isIdent && k.Name == "Digest" {
				if v, isSel := kv.Value.(*ast.SelectorExpr); isSel && v.Sel.Name == "Digest" {
					pinned = true
				}
			}
		}
		if !pinned {
			t.Errorf("%s: the ActionConfig does not set Digest from the definition's spec.chart.digest", fset.Position(cl.Pos()))
		}
		return true
	})
	if n != 1 {
		t.Errorf("found %d ActionConfig literals, want 1: a new site must carry the pin and be counted here", n)
	}
}
