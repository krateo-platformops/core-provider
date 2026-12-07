package envtestreap

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

func pidAlive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// bystander is a process the reaper must never touch.
func bystander(t *testing.T) *exec.Cmd {
	t.Helper()
	c := exec.Command("sleep", "600")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Process.Kill(); _ = c.Wait() })
	return c
}

// TestReaperIgnoresRecycledPID: a target whose start time no longer matches
// (a recycled PID) is not signalled.
//
// The bystander is reaped by a goroutine, so its death is observed through
// Wait returning, not through kill(pid, 0): a killed but unreaped child stays
// a zombie, and a zombie still answers kill(pid, 0) and still shows a start
// time, which would let a reaper that signals a recycled PID pass this test.
func TestReaperIgnoresRecycledPID(t *testing.T) {
	by := bystander(t)
	exited := make(chan struct{})
	go func() { _ = by.Wait(); close(exited) }()

	tg := target{pid: by.Process.Pid, start: "Thu Jan  1 00:00:00 1970"}
	terminate([]target{tg})
	select {
	case <-exited:
		t.Fatal("terminate signalled a PID whose start time did not match")
	case <-time.After(time.Second):
	}

	real := target{pid: by.Process.Pid, start: startTime(by.Process.Pid)}
	if real.start == "" {
		t.Fatal("cannot read start time")
	}
	terminate([]target{real})
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("terminate did not stop a matching target")
	}
}

const envtestImport = "sigs.k8s.io/controller-runtime/pkg/envtest"

var rawEnvtestName = regexp.MustCompile(`(?i)^env\w*$`)

// rawEnvtestCalls returns the position of every zero-argument Start()/Stop()
// call on an envtest.Environment in f: a name declared with that type (a
// literal, or a *envtest.Environment variable, parameter or field) or, as a
// fallback for values that arrive under another declaration, an env-named
// identifier. The file is parsed, not matched as text, so comments and strings
// are ignored; the parse ignores build constraints, so envtest-tagged files
// are seen too.
func rawEnvtestCalls(f *ast.File) []token.Pos {
	local := ""
	for _, im := range f.Imports {
		if strings.Trim(im.Path.Value, `"`) == envtestImport {
			local = "envtest"
			if im.Name != nil {
				local = im.Name.Name
			}
		}
	}
	isEnvType := func(e ast.Expr) bool {
		if u, ok := e.(*ast.UnaryExpr); ok {
			e = u.X
		}
		if cl, ok := e.(*ast.CompositeLit); ok {
			e = cl.Type
		}
		if st, ok := e.(*ast.StarExpr); ok {
			e = st.X
		}
		sel, ok := e.(*ast.SelectorExpr)
		if !ok || local == "" {
			return false
		}
		id, ok := sel.X.(*ast.Ident)
		return ok && id.Name == local && sel.Sel.Name == "Environment"
	}
	typed := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			for i, l := range x.Lhs {
				if id, ok := l.(*ast.Ident); ok && i < len(x.Rhs) && isEnvType(x.Rhs[i]) {
					typed[id.Name] = true
				}
			}
		case *ast.ValueSpec:
			for i, id := range x.Names {
				if (x.Type != nil && isEnvType(x.Type)) || (i < len(x.Values) && isEnvType(x.Values[i])) {
					typed[id.Name] = true
				}
			}
		case *ast.Field:
			if isEnvType(x.Type) {
				for _, id := range x.Names {
					typed[id.Name] = true
				}
			}
		}
		return true
	})
	var out []token.Pos
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 0 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || (sel.Sel.Name != "Start" && sel.Sel.Name != "Stop") {
			return true
		}
		name := ""
		switch r := sel.X.(type) {
		case *ast.Ident:
			name = r.Name
		case *ast.SelectorExpr:
			name = r.Sel.Name
		}
		if typed[name] || rawEnvtestName.MatchString(name) {
			out = append(out, call.Pos())
		}
		return true
	})
	return out
}

// TestEverySiteUsesTheHelper: no test file in this module, under any build
// tag and whether or not it spells out envtest.Environment{, starts or stops
// an envtest.Environment directly. It is a syntactic guard (the behavioural
// tests above are what prove the reaper works) and it does not follow an
// environment handed through a differently named, otherwise-typed variable;
// golang.org/x/tools type information would, but x/tools is not a dependency
// of every module that carries this file.
func TestEverySiteUsesTheHelper(t *testing.T) {
	root := filepath.Join("..", "..")
	n := 0
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, "_test.go") || filepath.Base(filepath.Dir(p)) == "envtestreap" {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, p, b, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		if bytes.Contains(b, []byte("envtest.Environment{")) {
			n++
			if !bytes.Contains(b, []byte("envtestreap.Start(")) {
				t.Errorf("%s builds an envtest.Environment but never calls envtestreap.Start", p)
			}
		}
		for _, pos := range rawEnvtestCalls(f) {
			t.Errorf("%s calls Start/Stop on an envtest.Environment directly; use envtestreap.Start/Stop", fset.Position(pos))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("found no envtest site: the walk is vacuous")
	}
}

// TestCopiesAreIdentical: the helper is copied into each module (no
// cross-module replace); the copies must not drift.
func TestCopiesAreIdentical(t *testing.T) {
	self, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	goDir := filepath.Dir(self)
	compared := 0
	for _, m := range []string{"core-provider", "composition-dynamic-controller", "chart-inspector"} {
		other := filepath.Join(goDir, m)
		if other == self {
			continue
		}
		for _, f := range []string{"envtestreap.go", "envtestreap_test.go", "envtestreap_envtest_test.go"} {
			a, errA := os.ReadFile(filepath.Join(self, "internal", "envtestreap", f))
			b, errB := os.ReadFile(filepath.Join(other, "internal", "envtestreap", f))
			if errA != nil || errB != nil {
				t.Logf("sibling %s/%s not present: skipped", m, f)
				continue
			}
			compared++
			if !bytes.Equal(a, b) {
				t.Errorf("%s differs between %s and %s", f, self, other)
			}
		}
	}
	t.Logf("compared %d file pairs", compared)
}
