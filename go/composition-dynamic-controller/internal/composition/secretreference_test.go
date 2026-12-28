package composition

import "testing"

// A child definition or KubernetesTarget that names a Secret it may not use waits for a person: failed, and the
// parent's message names the reason.
func TestKrateoEval_SecretReferenceRefused(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	ev := krateoEval(childComposition("c", "False", "SecretReferenceRefused"))
	if ev.state != childFailed || ev.detail != "SecretReferenceRefused" {
		t.Errorf("= %+v, want failed with the reason", ev)
	}
}
