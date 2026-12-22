package policy

import (
	"context"
	"reflect"
	"testing"

	crdutils "github.com/krateo-platformops/core-provider/internal/tools/crd/generation"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func pathsOf(t *testing.T, schema string) []crdutils.NumberOrStringPath {
	t.Helper()
	p, _ := crdutils.NumberOrStringPaths([]byte(schema))
	if len(p) == 0 {
		t.Fatalf("no paths in %s", schema)
	}
	return p
}

const oneUnion = `{"type":"object","properties":{"t":{"anyOf":[{"type":"number"},{"type":"string"}]}}}`
const twoUnions = `{"type":"object","properties":{"t":{"anyOf":[{"type":"number"},{"type":"string"}]},
  "alerts":{"type":"array","items":{"type":"object","properties":{"v":{"anyOf":[{"type":"number"},{"type":"string"}]}}}}}}`

func specFor(t *testing.T, schema, version string, actions ...string) NumberOrStringSpec {
	return NumberOrStringSpec{CRDName: "nsqs.composition.krateo.io", Group: "composition.krateo.io", Version: version, Resource: "nsqs", Paths: pathsOf(t, schema), Actions: actions}
}

func TestNumberOrStringObjects_Shape(t *testing.T) {
	t.Attr("okf-feature", "number-or-string-policy")
	p, b := NumberOrStringObjects(specFor(t, twoUnions, "v1"))
	if p == nil || b == nil {
		t.Fatal("no objects for a spec with paths")
	}
	spec := p.Object["spec"].(map[string]any)
	if spec["failurePolicy"] != "Fail" {
		t.Errorf("failurePolicy = %v, want Fail", spec["failurePolicy"])
	}
	mc := spec["matchConstraints"].(map[string]any)
	if mc["matchPolicy"] != "Exact" {
		t.Errorf("matchPolicy = %v, want Exact", mc["matchPolicy"])
	}
	rule := mc["resourceRules"].([]any)[0].(map[string]any)
	if !reflect.DeepEqual(rule["operations"], []any{"CREATE", "UPDATE"}) {
		t.Errorf("operations = %v", rule["operations"])
	}
	// The main resource only: a controller's own status write is "nsqs/status" and must not match.
	if !reflect.DeepEqual(rule["resources"], []any{"nsqs"}) || !reflect.DeepEqual(rule["apiVersions"], []any{"v1"}) || !reflect.DeepEqual(rule["apiGroups"], []any{"composition.krateo.io"}) {
		t.Errorf("rule = %v, want group composition.krateo.io, version v1, resource nsqs alone", rule)
	}
	if n := len(spec["validations"].([]any)); n != 2 {
		t.Errorf("%d validations, want one per path (2)", n)
	}
	bs := b.Object["spec"].(map[string]any)
	if bs["policyName"] != p.GetName() {
		t.Errorf("binding names policy %v, want %s", bs["policyName"], p.GetName())
	}
	if p.GetLabels()[ManagedByLabel] != managedByValue || b.GetLabels()[ManagedByLabel] != managedByValue {
		t.Error("the objects must carry the managed-by label teardown selects on")
	}
}

// The binding carries the configured validationActions (staged enforcement).
func TestNumberOrStringObjects_BindingCarriesTheConfiguredActions(t *testing.T) {
	t.Attr("okf-feature", "number-or-string-policy")
	for _, tc := range []struct {
		in   string
		want []any
	}{
		{"", []any{"Deny"}},
		{"Deny", []any{"Deny"}},
		{"Warn", []any{"Warn"}},
		{"Warn,Audit", []any{"Warn", "Audit"}},
		{" Warn , Audit ", []any{"Warn", "Audit"}},
	} {
		acts, err := ParseActions(tc.in)
		if err != nil {
			t.Fatalf("%q: %v", tc.in, err)
		}
		_, b := NumberOrStringObjects(specFor(t, oneUnion, "v1", acts...))
		if got := b.Object["spec"].(map[string]any)["validationActions"]; !reflect.DeepEqual(got, tc.want) {
			t.Errorf("COMPOSITION_TYPE_POLICY_ACTIONS=%q: validationActions = %v, want %v", tc.in, got, tc.want)
		}
	}
	if _, err := ParseActions("Warn,Deney"); err == nil {
		t.Error("a mistyped action must be an error, not a fallback to Deny")
	}
	// An action change is a change of the binding.
	a := specFor(t, oneUnion, "v1", "Deny")
	b := specFor(t, oneUnion, "v1", "Warn")
	if a.digest() == b.digest() {
		t.Error("the digest ignores the actions: a changed setting would never be applied")
	}
}

func TestNumberOrStringObjects_NoPathsNoObjects(t *testing.T) {
	p, b := NumberOrStringObjects(NumberOrStringSpec{CRDName: "x.g", Group: "g", Version: "v1", Resource: "x"})
	if p != nil || b != nil {
		t.Fatal("a version with no number|string field must have no policy")
	}
}

func getNOS(t *testing.T, c client.Client, kind, name string) (*unstructured.Unstructured, error) {
	t.Helper()
	u := emptyOf(kind)
	err := c.Get(context.Background(), client.ObjectKey{Name: name}, u)
	return u, err
}

func TestEnsureNumberOrString_CreateUpdateDelete(t *testing.T) {
	t.Attr("okf-feature", "number-or-string-policy")
	ctx := context.Background()
	c := fake.NewClientBuilder().Build()
	name := NumberOrStringPolicyName("nsqs.composition.krateo.io", "v1")

	// create
	s1 := specFor(t, oneUnion, "v1")
	if err := EnsureNumberOrString(ctx, c, s1); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{policyKind, bindingKind} {
		if _, err := getNOS(t, c, kind, name); err != nil {
			t.Fatalf("%s not created: %v", kind, err)
		}
	}
	if ok, err := NumberOrStringInSync(ctx, c, s1); err != nil || !ok {
		t.Fatalf("in sync after create = %v, %v", ok, err)
	}

	// update: a changed path set replaces the policy's validations
	s2 := specFor(t, twoUnions, "v1")
	if ok, _ := NumberOrStringInSync(ctx, c, s2); ok {
		t.Fatal("a changed path set must read as out of sync")
	}
	if err := EnsureNumberOrString(ctx, c, s2); err != nil {
		t.Fatal(err)
	}
	p, _ := getNOS(t, c, policyKind, name)
	if n := len(p.Object["spec"].(map[string]any)["validations"].([]any)); n != 2 {
		t.Errorf("after the update the policy has %d validations, want 2", n)
	}
	if ok, _ := NumberOrStringInSync(ctx, c, s2); !ok {
		t.Error("not in sync after the update")
	}

	// a changed action replaces the binding
	s3 := specFor(t, twoUnions, "v1", "Warn")
	if err := EnsureNumberOrString(ctx, c, s3); err != nil {
		t.Fatal(err)
	}
	bd, _ := getNOS(t, c, bindingKind, name)
	if got := bd.Object["spec"].(map[string]any)["validationActions"]; !reflect.DeepEqual(got, []any{"Warn"}) {
		t.Errorf("binding actions = %v, want [Warn]", got)
	}

	// no paths: removed
	none := NumberOrStringSpec{CRDName: s1.CRDName, Group: s1.Group, Version: "v1", Resource: "nsqs"}
	if err := EnsureNumberOrString(ctx, c, none); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{policyKind, bindingKind} {
		if _, err := getNOS(t, c, kind, name); !apierrors.IsNotFound(err) {
			t.Errorf("%s still there after the paths went away: %v", kind, err)
		}
	}
}

func TestNumberOrString_DeleteAndSweepFindOnlyTheirOwn(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().Build()
	crd := "nsqs.composition.krateo.io"
	for _, v := range []string{"v1", "v2", "v3"} {
		if err := EnsureNumberOrString(ctx, c, specFor(t, oneUnion, v)); err != nil {
			t.Fatal(err)
		}
	}
	// someone else's policy with a name of the same family, and one of another CRD
	other := emptyOf(policyKind)
	other.SetName("somebody-elses")
	if err := c.Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	otherCRD := specFor(t, oneUnion, "v1")
	otherCRD.CRDName, otherCRD.Resource = "other.composition.krateo.io", "other"
	if err := EnsureNumberOrString(ctx, c, otherCRD); err != nil {
		t.Fatal(err)
	}

	// sweep: v3 is gone from the CRD
	if err := SweepNumberOrString(ctx, c, crd, map[string]bool{"v1": true, "v2": true}); err != nil {
		t.Fatal(err)
	}
	if _, err := getNOS(t, c, policyKind, NumberOrStringPolicyName(crd, "v3")); !apierrors.IsNotFound(err) {
		t.Errorf("v3's policy survived the sweep: %v", err)
	}
	if _, err := getNOS(t, c, policyKind, NumberOrStringPolicyName(crd, "v2")); err != nil {
		t.Errorf("v2's policy was swept though v2 is kept: %v", err)
	}

	// delete one version, then the CRD
	if err := DeleteNumberOrStringVersion(ctx, c, crd, "v2"); err != nil {
		t.Fatal(err)
	}
	if _, err := getNOS(t, c, bindingKind, NumberOrStringPolicyName(crd, "v2")); !apierrors.IsNotFound(err) {
		t.Errorf("v2's binding survived: %v", err)
	}
	if err := DeleteNumberOrStringCRD(ctx, c, crd); err != nil {
		t.Fatal(err)
	}
	if _, err := getNOS(t, c, policyKind, NumberOrStringPolicyName(crd, "v1")); !apierrors.IsNotFound(err) {
		t.Errorf("v1's policy survived the CRD's removal: %v", err)
	}
	if _, err := getNOS(t, c, policyKind, "somebody-elses"); err != nil {
		t.Errorf("another owner's policy was deleted: %v", err)
	}
	if _, err := getNOS(t, c, policyKind, NumberOrStringPolicyName("other.composition.krateo.io", "v1")); err != nil {
		t.Errorf("another CRD's policy was deleted: %v", err)
	}
}

func TestTypeCheckWarnings(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().Build()
	s := specFor(t, oneUnion, "v1")
	if w, err := TypeCheckWarnings(ctx, c, s.CRDName, "v1"); err != nil || len(w) != 0 {
		t.Fatalf("absent policy: %v, %v", w, err)
	}
	p, _ := NumberOrStringObjects(s)
	_ = unstructured.SetNestedSlice(p.Object, []any{map[string]any{"fieldRef": "spec.validations[0].expression", "warning": "undefined field 'x'"}}, "status", "typeChecking", "expressionWarnings")
	if err := c.Create(ctx, p); err != nil {
		t.Fatal(err)
	}
	w, err := TypeCheckWarnings(ctx, c, s.CRDName, "v1")
	if err != nil || len(w) != 1 || w[0] != "spec.validations[0].expression: undefined field 'x'" {
		t.Fatalf("warnings = %v, %v", w, err)
	}
}
