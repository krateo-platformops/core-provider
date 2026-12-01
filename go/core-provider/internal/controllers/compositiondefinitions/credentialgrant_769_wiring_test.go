package compositiondefinitions

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// #769: every DeployOptions this package builds carries the sibling answer. deploy treats a missing one as
// "cannot determine" and deletes nothing, so a site that forgets it silently keeps the stale grant.
func TestEveryDeployOptionsCarriesTheCredentialGrantAnswer(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	literals := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			sel, ok := lit.Type.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "DeployOptions" {
				return true
			}
			literals++
			for _, el := range lit.Elts {
				if kv, ok := el.(*ast.KeyValueExpr); ok {
					if id, ok := kv.Key.(*ast.Ident); ok && id.Name == "CredentialGrantNeededElsewhere" {
						return true
					}
				}
			}
			t.Errorf("%s: a deploy.DeployOptions literal does not set CredentialGrantNeededElsewhere", f)
			return true
		})
	}
	if literals < 3 {
		t.Fatalf("control: found %d DeployOptions literals, the guard is not reading the code (3 at the time of writing)", literals)
	}
}
