package compositiondefinitions

import (
	"context"
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/core-provider/internal/tools/policy"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// #776: the condition follows what the apiserver reports in the policy's status.typeChecking. Clean
// (what the generator now produces, proved against a real apiserver in the policy package's envtest)
// reads True/Checked; a warning reads False/TypeCheckFailed and carries the warning.
func TestNumberOrStringPolicyCondition_FollowsTheTypeCheckStatus(t *testing.T) {
	t.Attr("okf-feature", "number-or-string-policy")
	const sch = `{"type":"object","properties":{"cpu":{"anyOf":[{"type":"number"},{"type":"string"}]}}}`
	run := func(t *testing.T, warnings []any) *v1alpha1.CompositionDefinition {
		t.Helper()
		ctx := context.Background()
		e := &external{kube: fake.NewClientBuilder().Build()}
		spec, _, err := numberOrStringSpec([]byte(sch), nosGVR)
		if err != nil {
			t.Fatal(err)
		}
		if err := policy.EnsureNumberOrString(ctx, e.kube, spec); err != nil {
			t.Fatal(err)
		}
		if warnings != nil {
			p := &unstructured.Unstructured{}
			p.SetAPIVersion("admissionregistration.k8s.io/v1")
			p.SetKind("ValidatingAdmissionPolicy")
			if err := e.kube.Get(ctx, client.ObjectKey{Name: policy.NumberOrStringPolicyName(spec.CRDName, spec.Version)}, p); err != nil {
				t.Fatal(err)
			}
			if err := unstructured.SetNestedSlice(p.Object, warnings, "status", "typeChecking", "expressionWarnings"); err != nil {
				t.Fatal(err)
			}
			if err := e.kube.Update(ctx, p); err != nil {
				t.Fatal(err)
			}
		}
		cr := &v1alpha1.CompositionDefinition{}
		if _, err := e.observeNumberOrStringPolicy(ctx, cr, []byte(sch), nosGVR); err != nil {
			t.Fatal(err)
		}
		return cr
	}

	// The apiserver reports nothing: no status.typeChecking at all, and an empty warnings list.
	for name, w := range map[string][]any{"no status": nil, "empty warnings": {}} {
		c := run(t, w).GetCondition(cdreason.TypeNumberOrStringPolicyChecked)
		if c.Status != "True" || c.Reason != "Checked" {
			t.Errorf("%s: condition = %s/%s %q, want True/Checked", name, c.Status, c.Reason, c.Message)
		}
	}

	// CONTROL: the same path with a warning reads False/TypeCheckFailed and names it.
	c := run(t, []any{map[string]any{
		"fieldRef": "spec.validations[0].expression",
		"warning":  "ERROR: found no matching overload for '@in'",
	}}).GetCondition(cdreason.TypeNumberOrStringPolicyChecked)
	if c.Status != "False" || c.Reason != "TypeCheckFailed" || !strings.Contains(c.Message, "found no matching overload") {
		t.Errorf("with a warning: condition = %s/%s %q, want False/TypeCheckFailed naming it", c.Status, c.Reason, c.Message)
	}
}
