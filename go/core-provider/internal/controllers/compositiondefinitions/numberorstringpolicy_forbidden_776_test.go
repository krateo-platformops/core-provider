package compositiondefinitions

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// A core-provider whose ClusterRole predates #776 (the exercise installs the PUBLISHED chart with this
// commit's image, and a remote target's RBAC can lag too) may not touch the ValidatingAdmissionPolicy
// API. That is a separate enforcement layer: it must not fail Observe, Update or Delete of a
// definition, whose Ready is the CRD's.

const (
	noUnionSchema   = `{"type":"object","properties":{"rev":{"type":"integer"}}}`
	withUnionSchema = `{"type":"object","properties":{"t":{"anyOf":[{"type":"number"},{"type":"string"}]}}}`
)

func vapForbidden(err error) client.Client {
	isVAP := func(obj client.Object) bool {
		return strings.Contains(obj.GetObjectKind().GroupVersionKind().Kind, "AdmissionPolic")
	}
	forbid := func() error {
		return apierrors.NewForbidden(schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "validatingadmissionpolicies"}, "",
			errors.New(`"system:serviceaccount:krateo-system:core-provider" cannot get resource "validatingadmissionpolicies" in API group "admissionregistration.k8s.io" at the cluster scope`))
	}
	return fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if isVAP(obj) {
				if err != nil {
					return err
				}
				return forbid()
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if strings.Contains(list.GetObjectKind().GroupVersionKind().Kind, "AdmissionPolic") {
				if err != nil {
					return err
				}
				return forbid()
			}
			return c.List(ctx, list, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if isVAP(obj) {
				if err != nil {
					return err
				}
				return forbid()
			}
			return c.Create(ctx, obj, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if isVAP(obj) {
				return forbid()
			}
			return c.Delete(ctx, obj, opts...)
		},
	}).Build()
}

func extFor(c client.Client) *external { return &external{kube: c, log: logging.NewNopLogger()} }

// A definition with NO number|string field: Observe, Update's write and Delete's cleanup all succeed
// with the policy API forbidden, and it carries no condition about it.
func TestForbiddenPolicyAPI_DefinitionWithoutFieldsIsUnaffected(t *testing.T) {
	ctx := context.Background()
	e := extFor(vapForbidden(nil))
	cr := &v1alpha1.CompositionDefinition{}
	needs, err := e.observeNumberOrStringPolicy(ctx, cr, []byte(noUnionSchema), nosGVR)
	if err != nil || needs {
		t.Fatalf("Observe's policy step: needsWrite=%v err=%v, want false and nil", needs, err)
	}
	if r := cr.GetCondition(cdreason.TypeNumberOrStringPolicyChecked).Reason; r != "" {
		t.Errorf("a definition with no number|string field got the condition %q", r)
	}
	if err := e.ensureNumberOrStringPolicy(ctx, []byte(noUnionSchema), nosGVR); err != nil {
		t.Errorf("Update's policy step failed a definition with no number|string field: %v", err)
	}
	if err := e.removeNumberOrStringPolicies(ctx, nosGVR); err != nil {
		t.Errorf("Delete's policy cleanup made a definition undeletable: %v", err)
	}
	// A transient (not forbidden) read error is also best effort for such a definition.
	e2 := extFor(vapForbidden(errors.New("etcd timeout")))
	if needs, err := e2.observeNumberOrStringPolicy(ctx, &v1alpha1.CompositionDefinition{}, []byte(noUnionSchema), nosGVR); err != nil || needs {
		t.Errorf("a transient read error failed Observe for a definition with no fields: %v %v", needs, err)
	}
	if err := e2.ensureNumberOrStringPolicy(ctx, []byte(noUnionSchema), nosGVR); err != nil {
		t.Errorf("a transient error failed Update for a definition with no fields: %v", err)
	}
}

// A definition WITH fields: the condition names the missing permission, Observe does not fail and asks
// for no write it could not make, and Update does not fail.
func TestForbiddenPolicyAPI_DefinitionWithFieldsSaysWhatIsMissing(t *testing.T) {
	ctx := context.Background()
	e := extFor(vapForbidden(nil))
	cr := &v1alpha1.CompositionDefinition{}
	needs, err := e.observeNumberOrStringPolicy(ctx, cr, []byte(withUnionSchema), nosGVR)
	if err != nil || needs {
		t.Fatalf("Observe's policy step: needsWrite=%v err=%v, want false and nil", needs, err)
	}
	c := cr.GetCondition(cdreason.TypeNumberOrStringPolicyChecked)
	if c.Reason != "NotChecked" || c.Status != "Unknown" {
		t.Fatalf("condition = %s/%s %q, want Unknown/NotChecked", c.Status, c.Reason, c.Message)
	}
	for _, want := range []string{"validatingadmissionpolicies", "validatingadmissionpolicybindings", "admissionregistration.k8s.io", "get, list, watch, create, update and delete", "accept any value", "1 number|string field"} {
		if !strings.Contains(c.Message, want) {
			t.Errorf("the message does not say %q: %s", want, c.Message)
		}
	}
	if err := e.ensureNumberOrStringPolicy(ctx, []byte(withUnionSchema), nosGVR); err != nil {
		t.Errorf("Update failed on a forbidden policy API: %v", err)
	}
	// CONTROL: a failure that is NOT "the API is unavailable" is still an error for a definition with fields.
	e3 := extFor(vapForbidden(apierrors.NewInternalError(errors.New("boom"))))
	if err := e3.ensureNumberOrStringPolicy(ctx, []byte(withUnionSchema), nosGVR); err == nil {
		t.Error("an internal error writing the policy of a definition with fields was swallowed")
	}
}

// A definition that already carries the condition, or has fields the policy cannot name, still says
// so when it cannot read the API.
func TestForbiddenPolicyAPI_NoFieldsButSkippedOrHadConditionSaysSo(t *testing.T) {
	ctx := context.Background()
	e := extFor(vapForbidden(nil))
	const skippedOnly = `{"type":"object","properties":{"pat":{"type":"object","patternProperties":{"^x":{"anyOf":[{"type":"number"},{"type":"string"}]}}}}}`
	cr := &v1alpha1.CompositionDefinition{}
	if _, err := e.observeNumberOrStringPolicy(ctx, cr, []byte(skippedOnly), nosGVR); err != nil {
		t.Fatal(err)
	}
	if r := cr.GetCondition(cdreason.TypeNumberOrStringPolicyChecked).Reason; r != "NotChecked" {
		t.Errorf("reason = %q, want NotChecked", r)
	}
	had := &v1alpha1.CompositionDefinition{}
	had.SetConditions(cdreason.NumberOrStringPolicyChecked.WithMessage("earlier"))
	if _, err := e.observeNumberOrStringPolicy(ctx, had, []byte(noUnionSchema), nosGVR); err != nil {
		t.Fatal(err)
	}
	if r := had.GetCondition(cdreason.TypeNumberOrStringPolicyChecked).Reason; r != "NotChecked" {
		t.Errorf("a definition that carried the condition: reason = %q, want NotChecked", r)
	}
}
