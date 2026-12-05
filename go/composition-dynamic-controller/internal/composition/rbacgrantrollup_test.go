package composition

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/conditionreason"
)

func grantChild(conds ...map[string]any) *unstructured.Unstructured {
	s := make([]any, 0, len(conds))
	for _, c := range conds {
		s = append(s, c)
	}
	return &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"conditions": s}}}
}

func grantCond(typ, status, reason string) map[string]any {
	return map[string]any{"type": typ, "status": status, "reason": reason}
}

// #812 stage 2, PR 1. The rollup reads a child's Ready and nothing else, so the new RBACComplete
// values must not move a parent: the child's own Ready carries the consequence, through rows that
// already exist (converging while pending, Unavailable when refused). Pinned per reason so a future
// "precise reason lands in the default arm" cannot start counting RBACComplete without a decision.
func TestRBACGrantReasonsRollUpThroughTheChildsReadyOnly(t *testing.T) {
	for _, tc := range []struct {
		name  string
		rbac  conditionreason.Reason
		ready map[string]any
		want  childState
	}{
		{"pending, Ready converging", conditionreason.RBACGrantPending, grantCond("Ready", "False", "Creating"), childConverging},
		{"refused, Ready Unavailable", conditionreason.RBACGrantRefused, grantCond("Ready", "False", "Unavailable"), childFailed},
		{"grantor unavailable, Ready converging", conditionreason.RBACGrantorUnavailable, grantCond("Ready", "False", "Creating"), childConverging},
		// An already-Ready composition keeps its Ready while the granter is away (the #577 grace), so a
		// non-True RBACComplete beside Ready=True must stay healthy: it is informational.
		{"pending beside Ready=True", conditionreason.RBACGrantPending, grantCond("Ready", "True", "Available"), childHealthy},
		{"refused beside Ready=True", conditionreason.RBACGrantRefused, grantCond("Ready", "True", "Available"), childHealthy},
		{"grantor unavailable beside Ready=True", conditionreason.RBACGrantorUnavailable, grantCond("Ready", "True", "Available"), childHealthy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := tc.rbac.WithMessage("m")
			obj := grantChild(grantCond(c.Type, string(c.Status), c.Reason), tc.ready)
			if got := krateoEval(obj).state; got != tc.want {
				t.Fatalf("verdict = %v, want %v", got, tc.want)
			}
			// Control: with no Ready condition the same RBACComplete alone is unevaluated, never
			// assessed, so the verdict above came from Ready and not from the RBACComplete entry.
			alone := krateoEval(grantChild(grantCond(c.Type, string(c.Status), c.Reason)))
			if alone.state == childHealthy || alone.state == childFailed || alone.state == childConverging {
				t.Fatalf("RBACComplete alone was assessed as %v: the rollup is reading it", alone.state)
			}
		})
	}
}

// The Ready reasons those children carry must be rows that exist: the decision is that Ready gets no
// row for this.
func TestRBACGrantReasonsNeedNoReadyRow(t *testing.T) {
	have := map[string]bool{}
	for _, r := range conditionreason.Table() {
		if r.Type() == "Ready" {
			have[r.String()] = true
		}
	}
	for _, name := range []string{"Creating", "Unavailable"} {
		if !have[name] {
			t.Errorf("Ready row %q is missing from the table", name)
		}
	}
}
