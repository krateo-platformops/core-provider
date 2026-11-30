package getters

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"k8s.io/apiextensions-apiserver/pkg/apihelpers"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	celvalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	apiservervalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/client-go/dynamic"
)

// core-provider#614. A version migration rewrites only an instance's version label, and the apiserver
// RATCHETS CRD validation on update: a write that leaves an invalid field unchanged is admitted. So an
// instance can migrate onto a version whose schema refuses a value it already holds (a boolean leaf
// that became integer-or-string, for example), and nothing says so until a user edit that touches the
// field is refused (#568 child 8, inferredmigration_568_envtest_test.go).
//
// ValidateOwnedInstances judges each instance as "an update that keeps these values, WITHOUT
// ratcheting", in process, with the apiserver's own libraries and the served version's schema read
// from the live CRD (core-provider#732):
//   - the OpenAPI v3 schema (types, formats, enums, patterns, required, min/max) through
//     apiextensions-apiserver's validation.ValidateCustomResource, a plain full validation: it is the
//     ratcheting option that is left out, not the validator;
//   - the x-kubernetes-validations CEL rules through schema/cel's Validator, with self = the instance
//     and oldSelf = the same instance, so oldSelf HAS a value and a transition rule gets the update
//     semantics a real write to this object would give it. No ratcheting option is passed either.
//
// Why not a server-side dry-run CREATE of a copy, which this did before #732: a create has no old
// object, so a create-only transition rule ({"rule": "oldSelf.hasValue() || has(self.datastore)",
// "optionalOldSelf": true}) refused every pre-existing instance without the field, permanently, while
// a write to the real object passes it. And a dry-run UPDATE keeping the same spec would be ratcheted
// and hide exactly the values this check exists for.
//
// OUT OF SCOPE: admission. Policies and webhooks are not a property of the served version's schema,
// which is what the condition reports; the dry run used to reach them and class a denial as Unchecked.
//
// COST: no apiserver call per instance. One CRD read per check (none when there are no instances).

// RefusedInstance is an instance the served version refuses, with the spec fields it names.
type RefusedInstance struct {
	Namespace string
	Name      string
	// Fields are the schema and CEL errors' paths under spec, sorted and de-duplicated.
	Fields []string
}

// UncheckedInstance is an instance whose values could not be judged: the CRD could not be read, its
// schema is not structural, a rule does not compile, or the CEL cost budget ran out. It is never
// counted as valid.
type UncheckedInstance struct {
	Namespace string
	Name      string
	Err       string
}

// ValidationResult is one check of every instance an owner has on the served version.
type ValidationResult struct {
	Version   string
	Checked   int
	Refused   []RefusedInstance
	Unchecked []UncheckedInstance
}

var crdGVR = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}

// ValidateOwnedInstances judges every instance OWNED BY owner and labelled with gvr.Version against
// that version's schema and CEL rules (see the header), and reports which ones it refuses. A list
// failure is returned as an error: with no list there is nothing to judge, and "zero refused" would
// be a false all-clear. A CRD that cannot be read or used leaves every instance Unchecked.
func ValidateOwnedInstances(ctx context.Context, dyn dynamic.Interface, gvr schema.GroupVersionResource, owner DefinitionRef) (ValidationResult, error) {
	res := ValidationResult{Version: gvr.Version}
	ul, err := GetOwnedCompositionsByVersionLabel(ctx, dyn, gvr, gvr.Version, owner)
	if err != nil {
		return res, fmt.Errorf("listing instances on %s: %w", gvr.Version, err)
	}
	if len(ul.Items) == 0 {
		return res, nil
	}
	j, jerr := servedVersionJudge(ctx, dyn, gvr)
	for i := range ul.Items {
		u := &ul.Items[i]
		res.Checked++
		if jerr != nil {
			res.Unchecked = append(res.Unchecked, UncheckedInstance{Namespace: u.GetNamespace(), Name: u.GetName(), Err: jerr.Error()})
			continue
		}
		fields, uerr := j.judge(ctx, u)
		switch {
		case uerr != nil:
			res.Unchecked = append(res.Unchecked, UncheckedInstance{Namespace: u.GetNamespace(), Name: u.GetName(), Err: uerr.Error()})
		case len(fields) > 0:
			res.Refused = append(res.Refused, RefusedInstance{Namespace: u.GetNamespace(), Name: u.GetName(), Fields: fields})
		}
	}
	return res, nil
}

// judge is the served version's schema validator and CEL validator, built once per check.
type judge struct {
	structural *structuralschema.Structural
	schema     apiservervalidation.SchemaValidator
	cel        *celvalidation.Validator // nil when the schema carries no rules
}

// servedVersionJudge reads the CRD that serves gvr and builds the validators of gvr.Version.
func servedVersionJudge(ctx context.Context, dyn dynamic.Interface, gvr schema.GroupVersionResource) (*judge, error) {
	u, err := dyn.Resource(crdGVR).Get(ctx, gvr.Resource+"."+gvr.Group, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("reading the CRD of %s.%s: %w", gvr.Resource, gvr.Group, err)
	}
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, crd); err != nil {
		return nil, fmt.Errorf("decoding the CRD of %s.%s: %w", gvr.Resource, gvr.Group, err)
	}
	return newJudge(crd, gvr.Version)
}

// newJudge builds the validators for one served version of crd, the way the apiserver does for a
// write (apiserver/customresource_handler.go and registry/customresource/strategy.go).
func newJudge(crd *apiextensionsv1.CustomResourceDefinition, version string) (*judge, error) {
	v1Schema, err := apihelpers.GetSchemaForVersion(crd, version)
	if err != nil {
		return nil, fmt.Errorf("version %s has no schema in CRD %s: %w", version, crd.Name, err)
	}
	if v1Schema == nil || v1Schema.OpenAPIV3Schema == nil {
		return nil, fmt.Errorf("version %s of CRD %s declares no schema", version, crd.Name)
	}
	internal := &apiextensions.CustomResourceValidation{}
	if err := apiextensionsv1.Convert_v1_CustomResourceValidation_To_apiextensions_CustomResourceValidation(v1Schema, internal, nil); err != nil {
		return nil, fmt.Errorf("converting the schema of version %s: %w", version, err)
	}
	structural, err := structuralschema.NewStructural(internal.OpenAPIV3Schema)
	if err != nil {
		return nil, fmt.Errorf("the schema of version %s is not structural: %w", version, err)
	}
	if errs := structuralschema.ValidateStructural(nil, structural); len(errs) > 0 {
		return nil, fmt.Errorf("the schema of version %s is not structural: %v", version, errs.ToAggregate())
	}
	sv, _, err := apiservervalidation.NewSchemaValidator(internal.OpenAPIV3Schema)
	if err != nil {
		return nil, fmt.Errorf("building the schema validator of version %s: %w", version, err)
	}
	return &judge{structural: structural, schema: sv, cel: celvalidation.NewValidator(structural, true, celconfig.PerCallLimit)}, nil
}

// Messages of schema/cel's Validator for a rule it could not evaluate (validation.go). They are
// Invalid errors like a verdict is, so they are told apart by text; a test pins that a rule that does
// not compile reaches the unchecked arm, so a library change that moves them fails there.
const (
	celCompileError     = "rule compile error"
	celCompilerInitFail = "rule compiler initialization error"
)

// judge returns the spec paths the served version refuses in u, or an error when u could not be
// judged. self = oldSelf = the instance: update semantics, no ratcheting.
func (j *judge) judge(ctx context.Context, u *unstructured.Unstructured) ([]string, error) {
	obj := u.DeepCopy().Object
	old := u.DeepCopy().Object

	errs := apiservervalidation.ValidateCustomResource(nil, obj, j.schema)
	// The apiserver skips CEL when the value is not of the declared shape: rules assume it (strategy.go).
	blocking := false
	for _, e := range errs {
		switch e.Type {
		case field.ErrorTypeNotSupported, field.ErrorTypeRequired, field.ErrorTypeTooLong, field.ErrorTypeTooMany, field.ErrorTypeTypeInvalid:
			blocking = true
		}
	}
	if j.cel != nil && !blocking {
		celErrs, remaining := j.cel.Validate(ctx, nil, j.structural, obj, old, celconfig.RuntimeCELCostBudget)
		if remaining < 0 {
			return nil, fmt.Errorf("the CEL rules could not be evaluated within the cost budget")
		}
		for _, e := range celErrs {
			if e.Type == field.ErrorTypeInternal || strings.HasPrefix(e.Detail, celCompileError) || strings.HasPrefix(e.Detail, celCompilerInitFail) {
				return nil, fmt.Errorf("a CEL rule could not be evaluated at %s: %s", e.Field, e.Detail)
			}
		}
		errs = append(errs, celErrs...)
	}
	return specPaths(errs), nil
}

// specPaths returns the paths of errs that are under spec, sorted and de-duplicated. An error naming
// nothing under spec (metadata, status, the root) is not a verdict on the values.
func specPaths(errs field.ErrorList) []string {
	seen := map[string]bool{}
	var out []string
	for _, e := range errs {
		f := e.Field
		if f != "spec" && !strings.HasPrefix(f, "spec.") && !strings.HasPrefix(f, "spec[") {
			continue
		}
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	sort.Strings(out)
	return out
}
