//go:build envtest

package getters

// core-provider#732 on a real apiserver. The instance predates a create-only transition rule on spec
// ({"rule": "oldSelf.hasValue() || has(self.datastore)", "optionalOldSelf": true}). Measured here:
//   - a dry-run CREATE of a copy (the old implementation's judgment, kept below as the CONTROL) is
//     refused at spec: oldSelf has no value on a create;
//   - a real UPDATE of the instance is admitted: the rule passes with oldSelf = the object;
//   - ValidateOwnedInstances, which judges "an update keeping these values, without ratcheting", does
//     NOT refuse it, and still refuses a value the new schema rejects that ratcheting let through.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/core-provider/internal/envtestreap"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// ValidationNamePrefix and validationCopy are the old implementation's dry-run create, kept as the
// control arm of these tests only: it is what #732 shows to be the wrong judgment, so production no
// longer carries it.
const ValidationNamePrefix = "krateo-validate-"

func validationCopy(u *unstructured.Unstructured) *unstructured.Unstructured {
	c := &unstructured.Unstructured{Object: map[string]any{}}
	c.SetAPIVersion(u.GetAPIVersion())
	c.SetKind(u.GetKind())
	c.SetNamespace(u.GetNamespace())
	c.SetGenerateName(ValidationNamePrefix)
	c.SetLabels(u.GetLabels())
	c.SetAnnotations(u.GetAnnotations())
	if spec, ok := u.Object["spec"]; ok {
		c.Object["spec"] = (&unstructured.Unstructured{Object: map[string]any{"v": spec}}).DeepCopy().Object["v"]
	}
	return c
}

func TestEnvtest_732_UpdateSemanticsWithoutRatcheting(t *testing.T) {
	env := &envtest.Environment{}
	cfg, err := envtestreap.Start(env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = envtestreap.Stop(env) })
	scheme := runtime.NewScheme()
	if err := apiextensionsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cl, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	dyn := dynamic.NewForConfigOrDie(cfg)
	ctx := context.Background()

	const version = "v1-0-0"
	crd := crd732(t, specSchema732(`{"type":"object","properties":{"name":{"type":"string"},"datastore":{"type":"string"}}}`))
	crd.Name = "widgets732.composition.krateo.io"
	crd.Spec.Names = apiextensionsv1.CustomResourceDefinitionNames{Kind: "Widget732", Plural: "widgets732", ListKind: "Widget732List", Singular: "widget732"}
	crd.Spec.Versions[0].Subresources = nil
	if err := cl.Create(ctx, crd); err != nil {
		t.Fatal(err)
	}
	waitServed568(t, cl, crd.Name, version)
	gvr := schema.GroupVersionResource{Group: "composition.krateo.io", Version: version, Resource: "widgets732"}
	owner := DefinitionRef{Name: "def-732", Namespace: "default"}

	mk := func(name string, spec map[string]any) *unstructured.Unstructured {
		t.Helper()
		u := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "composition.krateo.io/" + version, "kind": "Widget732",
			"metadata": map[string]any{"name": name, "namespace": "default", "labels": map[string]any{
				deploy.CompositionVersionLabel:             version,
				deploy.CompositionDefinitionNameLabel:      owner.Name,
				deploy.CompositionDefinitionNamespaceLabel: owner.Namespace,
			}},
			"spec": spec,
		}}
		var created *unstructured.Unstructured
		if err := wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, 20*time.Second, true, func(ctx context.Context) (bool, error) {
			var err error
			created, err = dyn.Resource(gvr).Namespace("default").Create(ctx, u.DeepCopy(), metav1.CreateOptions{})
			return err == nil, nil
		}); err != nil {
			t.Fatalf("create %s never succeeded", name)
		}
		return created
	}
	// Both instances predate the rules below.
	old := mk("acme", map[string]any{"name": "acme"})
	mk("loose", map[string]any{"name": "Way-Too-Long-123"})

	// The new schema of the same version: the create-only transition rule, and a tightened pattern.
	var cur apiextensionsv1.CustomResourceDefinition
	if err := cl.Get(ctx, client.ObjectKey{Name: crd.Name}, &cur); err != nil {
		t.Fatal(err)
	}
	next := crd732(t, specSchema732(`{"type":"object","properties":{"name":{"type":"string","pattern":"^[a-z-]+$","maxLength":20},"datastore":{"type":"string"}},
	  "x-kubernetes-validations":[{"rule":"oldSelf.hasValue() || has(self.datastore)","optionalOldSelf":true,"message":"choose datastore for a new instance"}]}`))
	cur.Spec.Versions[0].Schema = next.Spec.Versions[0].Schema
	if err := cl.Update(ctx, &cur); err != nil {
		t.Fatal(err)
	}
	waitServed568(t, cl, crd.Name, version)

	// CONTROL: the old judgment. Wait until the new rule is in force, then require the dry-run
	// create of the instance without datastore to be refused at spec.
	var ctrlErr error
	if err := wait.PollUntilContextTimeout(ctx, 300*time.Millisecond, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		_, ctrlErr = dyn.Resource(gvr).Namespace("default").Create(ctx, validationCopy(old), metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		return apierrors.IsInvalid(ctrlErr), nil
	}); err != nil {
		t.Fatalf("the rule never took effect: %v", ctrlErr)
	}
	if !strings.Contains(ctrlErr.Error(), "choose datastore for a new instance") {
		t.Fatalf("control: the dry-run create must be refused by the create-only rule, got %v", ctrlErr)
	}

	// The claim the old condition made, tested: a write to the real object is admitted.
	live, err := dyn.Resource(gvr).Namespace("default").Get(ctx, "acme", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	live.SetAnnotations(map[string]string{"touched": "yes"})
	if _, err := dyn.Resource(gvr).Namespace("default").Update(ctx, live, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("an UPDATE of the pre-existing instance must pass the create-only rule: %v", err)
	}

	res, err := ValidateOwnedInstances(ctx, dyn, gvr, owner)
	if err != nil {
		t.Fatal(err)
	}
	if res.Checked != 2 || len(res.Unchecked) != 0 {
		t.Fatalf("%+v, want 2 checked and none unchecked", res)
	}
	if len(res.Refused) != 1 || res.Refused[0].Name != "loose" || strings.Join(res.Refused[0].Fields, ",") != "spec.name" {
		t.Fatalf("refused %+v, want exactly default/loose at spec.name (acme must not be refused for lacking datastore)", res.Refused)
	}
}
