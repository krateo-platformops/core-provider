package conditionreason

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	compositioncondition "github.com/krateo-platformops/composition-dynamic-controller/internal/condition"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Every Reason builds a Ready condition with its own reason and status, a set transition time and
// no message; WithMessage changes only the message.
func TestConditionCarriesReasonAndStatus(t *testing.T) {
	for _, r := range Table() {
		c := r.Condition()
		if c.Type != r.Type() || c.Reason != r.String() || c.Status != r.Status() || c.Message != "" || c.LastTransitionTime.IsZero() {
			t.Errorf("%s: got %+v", r, c)
		}
		if m := r.WithMessage("why"); m.Message != "why" || m.Reason != r.String() || m.Status != r.Status() {
			t.Errorf("%s WithMessage: got %+v", r, m)
		}
	}
}

// The graceful pause's readiness half stays Ready=TRUE (#241), now built here.
func TestReconcileGracefullyPausedIsReadyTrue(t *testing.T) {
	c := ReconcileGracefullyPaused.Condition()
	if c.Status != metav1.ConditionTrue || c.Reason != compositioncondition.ReasonReconcileGracefullyPaused {
		t.Fatalf("got %+v, want Ready=True/%s", c, compositioncondition.ReasonReconcileGracefullyPaused)
	}
}

// A row's identity is (condition, status, reason): one reason may be listed under two statuses
// (Ready/True and Ready/Unknown ReconcileGracefullyPaused), and no row may repeat per writer.
func TestNoDuplicateRows(t *testing.T) {
	seen := map[string]bool{}
	for _, r := range Table() {
		k := string(r.Writer()) + "/" + r.Type() + "/" + string(r.Status()) + "/" + r.String()
		if seen[k] {
			t.Errorf("duplicate row %s", k)
		}
		seen[k] = true
	}
}

// What this protects, unchanged: a reason the runtime writes is listed with the status the runtime's own
// constructor builds, so a consumer reading the table never needs the writer to know the status. It used to be
// enforced by forbidding a second status for any reason; it is now enforced on the triple. Each runtime
// constructor must find ITS (condition, status, reason) row (a status the runtime flips has no row and fails),
// and the runtime must never be listed under two statuses of one
// reason: only the cdc may add a second status.
func TestEveryRowMatchesWhatTheCodeWrites(t *testing.T) {
	rows := map[string]Reason{}
	byReason := map[string][]Reason{}
	for _, r := range Table() {
		rows[r.Type()+"/"+string(r.Status())+"/"+r.String()] = r
		k := r.Type() + "/" + r.String()
		byReason[k] = append(byReason[k], r)
	}
	for _, c := range RuntimeConstructors() {
		r, ok := rows[c.Type+"/"+string(c.Status)+"/"+c.Reason]
		if !ok {
			t.Errorf("%s/%s: the runtime's constructor builds status %s and no row lists that triple", c.Type, c.Reason, c.Status)
			continue
		}
		_ = r
	}
	two := 0
	for k, rs := range byReason {
		if len(rs) < 2 {
			continue
		}
		two++
		runtime := map[metav1.ConditionStatus]bool{}
		for _, r := range rs {
			if r.Writer() == WriterRuntime {
				runtime[r.Status()] = true
			}
		}
		if len(runtime) > 1 {
			t.Errorf("%s: the runtime is listed with two statuses", k)
		}
	}
	if two == 0 {
		t.Fatal("control: no reason is listed under two statuses; the check measured nothing")
	}
}

// Every Reason declared in this package is in Table(), so a reason a writer can use cannot be missing
// from docs/ready-reasons.md: a var added without a Table() entry would render nowhere, and a
// regenerated table would not notice (#528).
func TestEveryDeclaredReasonIsInTheTable(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "conditionreason.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	declared := map[string]bool{}
	inTable := map[string]bool{}
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.GenDecl:
			if d.Tok != token.VAR {
				continue
			}
			for _, sp := range d.Specs {
				vs := sp.(*ast.ValueSpec)
				for i, name := range vs.Names {
					if i >= len(vs.Values) {
						continue
					}
					if call, ok := vs.Values[i].(*ast.CallExpr); ok {
						if fn, ok := call.Fun.(*ast.Ident); ok && (fn.Name == "ready" || fn.Name == "on") {
							declared[name.Name] = true
						}
					}
				}
			}
		case *ast.FuncDecl:
			if d.Name.Name != "Table" {
				continue
			}
			ast.Inspect(d.Body, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok {
					inTable[id.Name] = true
				}
				return true
			})
		}
	}
	if len(declared) < 30 {
		t.Fatalf("control: found only %d declared reasons; the parse is not measuring the file", len(declared))
	}
	for name := range declared {
		if !inTable[name] {
			t.Errorf("%s is declared but not in Table(): it would be missing from docs/ready-reasons.md", name)
		}
	}
}
