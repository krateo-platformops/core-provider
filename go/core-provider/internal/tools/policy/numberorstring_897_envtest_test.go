//go:build envtest

package policy

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	crdutils "github.com/krateo-platformops/core-provider/internal/tools/crd/generation"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// #897 on a REAL apiserver: the name and label values are bounded (Kyverno puts the binding's name
// in a label key and the CRD name in a label value, 63 each), objects an earlier release wrote
// under the old unbounded name are replaced with no gap, a CRD name over 63 characters gets its
// policy, an orphan binding is swept, and DeleteNumberOrStringCRD finds old and new objects.

const oneUnion897 = `{"type":"object","properties":{"t":{"anyOf":[{"type":"number"},{"type":"string"}]}}}`

type crd897 struct {
	spec NumberOrStringSpec
	res  dynamic.ResourceInterface
	gvk  schema.GroupVersionKind
	n    *int64
}

// newCRD897 creates a CRD with a number|string field and waits until it is servable.
func newCRD897(t *testing.T, h *envtestHandle, group, kind, version string) *crd897 {
	t.Helper()
	ctx := context.Background()
	gvk := schema.GroupVersionKind{Group: group, Version: version, Kind: kind}
	crd, err := crdutils.GenerateCRD([]byte(oneUnion897), gvk)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.cl.Create(ctx, crd); err != nil {
		t.Fatalf("the apiserver refused the CRD %s: %v", crd.Name, err)
	}
	gvr := schema.GroupVersionResource{Group: group, Version: version, Resource: crd.Spec.Names.Plural}
	res := h.dyn.Resource(gvr).Namespace("default")
	waitFor(t, "the CRD to become servable", func() bool { _, err := res.List(ctx, metav1.ListOptions{}); return err == nil })
	paths, _ := crdutils.NumberOrStringPaths([]byte(oneUnion897))
	return &crd897{
		spec: NumberOrStringSpec{CRDName: crd.Name, Group: group, Version: version, Resource: crd.Spec.Names.Plural, Paths: paths},
		res:  res, gvk: gvk, n: new(int64),
	}
}

// createWrong tries to create an object with a bool in the number|string field. A nil error means
// it was admitted, and the object is removed again.
func (c *crd897) createWrong() error {
	ctx := context.Background()
	i := atomic.AddInt64(c.n, 1)
	u, err := c.res.Create(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": c.gvk.GroupVersion().String(), "kind": c.gvk.Kind,
		"metadata": map[string]any{"name": fmt.Sprintf("w%d", i), "namespace": "default"},
		"spec":     map[string]any{"t": true},
	}}, metav1.CreateOptions{})
	if err == nil {
		_ = c.res.Delete(ctx, u.GetName(), metav1.DeleteOptions{})
	}
	return err
}

// refuses reports whether a wrong-typed value is refused BY THE POLICY (the path is named).
func (c *crd897) refuses() bool {
	err := c.createWrong()
	return err != nil && strings.Contains(err.Error(), "spec.t must be a number or a string")
}

func (c *crd897) waitRefuses(t *testing.T, what string) {
	t.Helper()
	waitFor(t, what, c.refuses)
}

func getOne(cl client.Client, kind, name string) error {
	return cl.Get(context.Background(), client.ObjectKey{Name: name}, emptyOf(kind))
}

func TestNumberOrStringNamesAndMigrationOnARealApiserverEnvtest_897(t *testing.T) {
	h, ctx := startTypeCheckEnv(t)
	cl := h.cl

	// CONTROL: without a policy the untyped field admits a bool, so every refusal below is the policy's.
	a := newCRD897(t, h, "composition.krateo.io", "Migrated", "v1")
	if err := a.createWrong(); err != nil {
		t.Fatalf("control: the CRD alone must admit a bool: %v", err)
	}

	// (a) An earlier release's objects: the old unbounded name and the old labels.
	old := oldNamed(t, cl, a.spec, policyKind, bindingKind)
	if old == NumberOrStringPolicyName(a.spec.CRDName, a.spec.Version) {
		t.Fatalf("test setup: the old name %q equals the new one", old)
	}
	a.waitRefuses(t, "the OLD-named policy to be enforced")

	var admitted, probes int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			atomic.AddInt64(&probes, 1)
			if a.createWrong() == nil {
				atomic.AddInt64(&admitted, 1)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	if err := EnsureNumberOrString(ctx, cl, a.spec); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	close(stop)
	wg.Wait()
	t.Logf("during the replacement: %d wrong-typed writes admitted of %d probes (informative: the apiserver's policy informer is asynchronous)", admitted, probes)

	newName := NumberOrStringPolicyName(a.spec.CRDName, a.spec.Version)
	for _, kind := range []string{policyKind, bindingKind} {
		if err := getOne(cl, kind, newName); err != nil {
			t.Errorf("the new %s %s is missing: %v", kind, newName, err)
		}
		if err := getOne(cl, kind, old); !apierrors.IsNotFound(err) {
			t.Errorf("the old-named %s %s survived: %v", kind, old, err)
		}
	}
	if !a.refuses() {
		t.Error("after the replacement a wrong-typed value is not refused by the policy")
	}
	if in, err := NumberOrStringInSync(ctx, cl, a.spec); err != nil || !in {
		t.Errorf("in sync after the replacement = %v, %v", in, err)
	}
	np := emptyOf(policyKind)
	if err := cl.Get(ctx, client.ObjectKey{Name: newName}, np); err != nil {
		t.Fatal(err)
	}
	if np.GetAnnotations()[crdNameAnnotation] != a.spec.CRDName || np.GetAnnotations()[versionAnnotation] != "v1" {
		t.Errorf("annotations = %v", np.GetAnnotations())
	}

	// (b) A CRD name over 63 characters.
	long := newCRD897(t, h, "a-rather-long-group-name.composition.krateo.io", "Averylongkindnamethatpushesthecrdnamepastsixtythree", "v1-11-0")
	if len(long.spec.CRDName) <= 63 {
		t.Fatalf("test setup: the CRD name %q is only %d characters", long.spec.CRDName, len(long.spec.CRDName))
	}
	if err := long.createWrong(); err != nil {
		t.Fatalf("control: the long CRD alone must admit a bool: %v", err)
	}
	if err := EnsureNumberOrString(ctx, cl, long.spec); err != nil {
		t.Fatalf("a CRD name of %d characters: %v", len(long.spec.CRDName), err)
	}
	long.waitRefuses(t, "the long-named CRD's policy to be enforced")
	longName := NumberOrStringPolicyName(long.spec.CRDName, long.spec.Version)
	for _, kind := range []string{policyKind, bindingKind} {
		o := emptyOf(kind)
		if err := cl.Get(ctx, client.ObjectKey{Name: longName}, o); err != nil {
			t.Fatalf("%s %s: %v", kind, longName, err)
		}
		if len(o.GetName()) > 63 || len(validation.IsDNS1123Subdomain(o.GetName())) != 0 {
			t.Errorf("%s name %q", kind, o.GetName())
		}
		for k, v := range o.GetLabels() {
			if errs := validation.IsValidLabelValue(v); len(errs) != 0 {
				t.Errorf("%s label %s=%q: %v", kind, k, v, errs)
			}
		}
		if o.GetAnnotations()[crdNameAnnotation] != long.spec.CRDName {
			t.Errorf("%s does not record the full CRD name: %v", kind, o.GetAnnotations())
		}
	}

	// (c) An orphan binding: its policy is gone, the sweep must still find it.
	orphan := a.spec
	orphan.Version = "v9"
	if err := EnsureNumberOrString(ctx, cl, orphan); err != nil {
		t.Fatal(err)
	}
	orphanName := NumberOrStringPolicyName(orphan.CRDName, "v9")
	if err := cl.Delete(ctx, mustGetEnv(t, cl, policyKind, orphanName)); err != nil {
		t.Fatal(err)
	}
	if err := getOne(cl, bindingKind, orphanName); err != nil {
		t.Fatalf("setup: the orphan binding is not there: %v", err)
	}
	if err := SweepNumberOrString(ctx, cl, a.spec.CRDName, map[string]bool{"v1": true}); err != nil {
		t.Fatal(err)
	}
	if err := getOne(cl, bindingKind, orphanName); !apierrors.IsNotFound(err) {
		t.Errorf("the orphan binding survived the sweep: %v", err)
	}
	if err := getOne(cl, bindingKind, newName); err != nil {
		t.Errorf("the sweep removed the kept version's binding: %v", err)
	}

	// (d) DeleteNumberOrStringCRD removes old- and new-labelled objects. a has the new-named v1 pair;
	// add an old-named pair for another version.
	v2 := a.spec
	v2.Version = "v2"
	oldV2 := oldNamed(t, cl, v2, policyKind, bindingKind)
	if err := DeleteNumberOrStringCRD(ctx, cl, a.spec.CRDName); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{policyKind, bindingKind} {
		for _, name := range []string{newName, oldV2} {
			if err := getOne(cl, kind, name); !apierrors.IsNotFound(err) {
				t.Errorf("%s %s survived DeleteNumberOrStringCRD: %v", kind, name, err)
			}
		}
		if err := getOne(cl, kind, longName); err != nil {
			t.Errorf("another CRD's %s was deleted: %v", kind, err)
		}
	}
	waitFor(t, "the refusal on the first CRD to lift", func() bool { return a.createWrong() == nil })
	if err := DeleteNumberOrStringCRD(ctx, cl, long.spec.CRDName); err != nil {
		t.Fatal(err)
	}
	if err := getOne(cl, policyKind, longName); !apierrors.IsNotFound(err) {
		t.Errorf("the long-named CRD's policy survived its delete: %v", err)
	}
}

func mustGetEnv(t *testing.T, cl client.Client, kind, name string) *unstructured.Unstructured {
	t.Helper()
	u := emptyOf(kind)
	if err := cl.Get(context.Background(), client.ObjectKey{Name: name}, u); err != nil {
		t.Fatal(err)
	}
	return u
}
