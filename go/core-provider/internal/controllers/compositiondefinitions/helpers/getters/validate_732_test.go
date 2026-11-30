package getters

// core-provider#732: ValidateOwnedInstances judges an instance as an update that keeps its values,
// WITHOUT ratcheting, in process: the served version's schema plus its CEL rules with self = oldSelf
// = the instance. These tests drive the judge on CRDs built here, so they need no apiserver; the
// envtest file next to them runs the same cases against a real one, including the dry-run create the
// old implementation used as the control.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

const testVersion732 = "v1-0-0"

func crd732(t *testing.T, openAPIV3 string) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "widgets.composition.krateo.io"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "composition.krateo.io",
			Names: apiextensionsv1.CustomResourceDefinitionNames{Kind: "Widget", Plural: "widgets"},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: testVersion732, Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{}},
			}},
		},
	}
	if err := json.Unmarshal([]byte(openAPIV3), crd.Spec.Versions[0].Schema.OpenAPIV3Schema); err != nil {
		t.Fatal(err)
	}
	return crd
}

func instance732(spec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "composition.krateo.io/" + testVersion732, "kind": "Widget",
		"metadata": map[string]any{"name": "w", "namespace": "ns"},
		"spec":     spec,
	}}
}

// specSchema732 wraps a spec schema (with its own x-kubernetes-validations) into a root schema.
func specSchema732(spec string) string {
	return `{"type":"object","properties":{"spec":` + spec + `,"status":{"type":"object","x-kubernetes-preserve-unknown-fields":true}}}`
}

func judge732(t *testing.T, openAPIV3 string, spec map[string]any) ([]string, error) {
	t.Helper()
	j, err := newJudge(crd732(t, openAPIV3), testVersion732)
	if err != nil {
		t.Fatalf("building the judge: %v", err)
	}
	return j.judge(context.Background(), instance732(spec))
}

// The #732 CRD: spec carries a create-only transition rule.
const createOnlyRule732 = `{"type":"object","properties":{"name":{"type":"string"},"datastore":{"type":"string"}},
  "x-kubernetes-validations":[{"rule":"oldSelf.hasValue() || has(self.datastore)","optionalOldSelf":true,
  "message":"choose datastore for a new instance"}]}`

func TestJudge_732_CreateOnlyTransitionRuleDoesNotRefuseAnExistingInstance(t *testing.T) {
	spec := map[string]any{"name": "acme"} // predates datastore
	fields, err := judge732(t, specSchema732(createOnlyRule732), spec)
	if err != nil || len(fields) != 0 {
		t.Fatalf("an existing instance without datastore: fields=%v err=%v, want none: a write to it passes the rule", fields, err)
	}

	// CONTROL: the same instance under CREATE semantics (no old object) IS refused at spec by this
	// very rule, so the case above passes because the semantics changed, not because the input is
	// one the rule accepts. The envtest file repeats it against a real dry-run create.
	j, err := newJudge(crd732(t, specSchema732(createOnlyRule732)), testVersion732)
	if err != nil {
		t.Fatal(err)
	}
	celErrs, _ := j.cel.Validate(context.Background(), nil, j.structural, instance732(spec).Object, nil, celconfig.RuntimeCELCostBudget)
	if got := specPaths(celErrs); len(got) != 1 || got[0] != "spec" {
		t.Fatalf("control: create semantics must refuse the instance at spec, got %v (%v)", got, celErrs)
	}
}

func TestJudge_732_ValueThatRatchetingLetsThroughIsRefusedAtItsField(t *testing.T) {
	// The new version tightened name's pattern and maxLength; the instance holds a value that
	// satisfied the old one. An update keeping it would be ratcheted and admitted; this is the case
	// #614 exists for.
	const s = `{"type":"object","properties":{"name":{"type":"string","pattern":"^[a-z]+$","maxLength":5},"count":{"type":"integer","minimum":1}}}`
	fields, err := judge732(t, specSchema732(s), map[string]any{"name": "Way-Too-Long-123", "count": int64(3)})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(fields, ",") != "spec.name" {
		t.Fatalf("fields %v, want exactly spec.name", fields)
	}
	// A conforming instance of the same schema is not refused (the case discriminates).
	if fields, err := judge732(t, specSchema732(s), map[string]any{"name": "abc", "count": int64(3)}); err != nil || len(fields) != 0 {
		t.Fatalf("conforming instance: fields=%v err=%v", fields, err)
	}
}

func TestJudge_732_ImmutabilityRuleHoldsWhenUnchanged(t *testing.T) {
	const s = `{"type":"object","properties":{"datastore":{"type":"string"}},
	  "x-kubernetes-validations":[{"rule":"self.datastore == oldSelf.datastore","message":"immutable"}]}`
	fields, err := judge732(t, specSchema732(s), map[string]any{"datastore": "etcd"})
	if err != nil || len(fields) != 0 {
		t.Fatalf("self == oldSelf: fields=%v err=%v, want none", fields, err)
	}
}

func TestJudge_732_PlainRuleStillRefuses(t *testing.T) {
	const s = `{"type":"object","properties":{"vcluster":{"type":"object","x-kubernetes-preserve-unknown-fields":true}},
	  "x-kubernetes-validations":[{"rule":"!has(self.vcluster)","message":"vcluster is no longer supported"}]}`
	fields, err := judge732(t, specSchema732(s), map[string]any{"vcluster": map[string]any{"enabled": true}})
	if err != nil || strings.Join(fields, ",") != "spec" {
		t.Fatalf("fields=%v err=%v, want spec", fields, err)
	}
	if fields, err := judge732(t, specSchema732(s), map[string]any{}); err != nil || len(fields) != 0 {
		t.Fatalf("without vcluster: fields=%v err=%v, want none", fields, err)
	}
}

func TestJudge_732_WhatCannotBeEvaluatedIsUncheckedNeverValid(t *testing.T) {
	t.Run("a CEL rule that does not compile", func(t *testing.T) {
		const s = `{"type":"object","properties":{"name":{"type":"string"}},
		  "x-kubernetes-validations":[{"rule":"self.nope.("}]}`
		fields, err := judge732(t, specSchema732(s), map[string]any{"name": "a"})
		if err == nil {
			t.Fatalf("a rule that does not compile was judged: fields=%v, want an error (Unchecked)", fields)
		}
	})
	t.Run("a schema that is not structural", func(t *testing.T) {
		// A property without a type is not structural.
		const s = `{"type":"object","properties":{"name":{}}}`
		if _, err := newJudge(crd732(t, specSchema732(s)), testVersion732); err == nil {
			t.Fatal("a non-structural schema produced a judge, want an error")
		}
	})
	t.Run("a version the CRD does not carry", func(t *testing.T) {
		if _, err := newJudge(crd732(t, specSchema732(`{"type":"object"}`)), "v9-9-9"); err == nil {
			t.Fatal("an unknown version produced a judge, want an error")
		}
	})
}

// Through ValidateOwnedInstances: with instances but no readable CRD every instance is Unchecked
// (never valid), and with no instance there is nothing to check and no CRD is read.
func TestValidateOwnedInstances_732_UnreadableCRDIsUnchecked(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "composition.krateo.io", Version: testVersion732, Resource: "widgets"}
	owner := DefinitionRef{Name: "def", Namespace: "default"}
	u := instance732(map[string]any{"name": "a"})
	u.SetLabels(map[string]string{
		deploy.CompositionVersionLabel:             testVersion732,
		deploy.CompositionDefinitionNameLabel:      owner.Name,
		deploy.CompositionDefinitionNamespaceLabel: owner.Namespace,
	})
	kinds := map[schema.GroupVersionResource]string{gvr: "WidgetList", crdGVR: "CustomResourceDefinitionList"}

	empty := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kinds)
	res, err := ValidateOwnedInstances(context.Background(), empty, gvr, owner)
	if err != nil || res.Checked != 0 || len(res.Refused) != 0 || len(res.Unchecked) != 0 {
		t.Fatalf("no instances: %+v err=%v, want nothing checked", res, err)
	}

	withOne := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kinds, u)
	res, err = ValidateOwnedInstances(context.Background(), withOne, gvr, owner)
	if err != nil {
		t.Fatal(err)
	}
	if res.Checked != 1 || len(res.Refused) != 0 || len(res.Unchecked) != 1 || !strings.Contains(res.Unchecked[0].Err, "reading the CRD") {
		t.Fatalf("an instance with no CRD to judge it by: %+v, want 1 checked, 1 unchecked", res)
	}
}
