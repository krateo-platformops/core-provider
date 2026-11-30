package discoverycache_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The discovery cache is keyed on path and Accept only, which is sound only while every client in
// chart-inspector is the same identity (its ServiceAccount). Discovery answers can differ per
// identity (RBAC filters what a caller may see), so a client that impersonated would be served
// another identity's cached discovery. This pins that no chart-inspector code sets Impersonate;
// Install refuses an impersonating config at runtime as the second line.
//
// It walks the AST (a comment or string mentioning the word does not count) over every non-test Go
// file of the module, and first runs a known positive: a source with `c.Impersonate.UserName = "x"`
// must be caught, or the walk proves nothing.
func TestNoClientInChartInspectorImpersonates(t *testing.T) {
	positive := `package p
import "k8s.io/client-go/rest"
func f(c *rest.Config) { c.Impersonate.UserName = "x"; _ = rest.ImpersonationConfig{} }`
	if n := impersonations(t, "control.go", positive); n < 2 {
		t.Fatalf("control: the detector found %d impersonation uses in a source that has 2", n)
	}

	root := filepath.Join("..", "..")
	files, hits := 0, 0
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "testdata" || d.Name() == "docs") {
			return fs.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		// The cache itself reads Impersonate to REFUSE it.
		if filepath.Base(filepath.Dir(p)) == "discoverycache" {
			return nil
		}
		files++
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if n := impersonations(t, p, string(b)); n > 0 {
			t.Errorf("%s uses Impersonate (%d): the discovery cache would share this identity's discovery with the others", p, n)
			hits += n
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("scanned %d non-test Go files, %d impersonation uses", files, hits)
	if files < 10 {
		t.Fatalf("scanned only %d files: the walk is not reaching the module", files)
	}
}

func impersonations(t *testing.T, name, src string) int {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), name, src, 0)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	ast.Inspect(f, func(x ast.Node) bool {
		switch v := x.(type) {
		case *ast.SelectorExpr:
			if v.Sel.Name == "Impersonate" || v.Sel.Name == "ImpersonationConfig" {
				n++
			}
		case *ast.KeyValueExpr:
			if id, ok := v.Key.(*ast.Ident); ok && id.Name == "Impersonate" {
				n++
			}
		}
		return true
	})
	return n
}
