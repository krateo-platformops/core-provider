package composition

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A child at Ready=False/BlockedUntilSpecChange (plumbing's shared permanent reason, first written by
// oasgen-provider's RestDefinition render failure) is FAILED: only a changed spec clears it. Only
// status False; Unknown and True with this reason stay on their existing paths.
func TestKrateoEval_BlockedUntilSpecChange(t *testing.T) {
	for _, tc := range []struct {
		status, reason string
		want           childState
	}{
		{"False", "BlockedUntilSpecChange", childFailed},
		{"Unknown", "BlockedUntilSpecChange", childConverging},
		{"True", "BlockedUntilSpecChange", childHealthy},
		{"False", "Creating", childConverging}, // CONTROL: the default arm is still converging
	} {
		ev := krateoEval(childComposition("c", tc.status, tc.reason))
		if ev.state != tc.want {
			t.Errorf("Ready=%s/%s: state %d; want %d", tc.status, tc.reason, ev.state, tc.want)
		}
	}
}

func TestRollup_BlockedUntilSpecChangeFailsParent(t *testing.T) {
	ref := func(name string) map[string]any {
		return map[string]any{"apiVersion": "composition.krateo.io/v0-1-0", "resource": "portals", "name": name, "namespace": "ns"}
	}
	h := &handler{}
	mg := &unstructured.Unstructured{Object: map[string]any{}}
	setManaged(mg, ref("blocked"), ref("ok"))
	v := h.rollupManagedChildren(context.Background(), fakeDynWith(
		childComposition("blocked", "False", "BlockedUntilSpecChange"),
		childComposition("ok", "True", "Available"),
	), mg)
	if v.ready || v.reason != "Unavailable" {
		t.Fatalf("a permanently blocked child must fail the parent: ready=%v reason=%s message=%q", v.ready, v.reason, v.message)
	}
	if len(v.failing) != 1 || !strings.Contains(v.failing[0], "portals/ns/blocked") || !strings.Contains(v.message, "portals/ns/blocked") {
		t.Errorf("the parent must name the child: failing=%v message=%q", v.failing, v.message)
	}
}
