package policy

import (
	"context"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// #897: Kyverno puts a binding's name into a label key (63 max) and the CRD name into a label value
// (63 max), so both must be bounded for every CRD name up to 253 characters.

// crdOfLen is a valid CRD name of exactly n characters: "<plural>.composition.krateo.io".
func crdOfLen(n int) string {
	const tail = ".composition.krateo.io"
	if n <= len(tail)+1 {
		return strings.Repeat("a", n)
	}
	return strings.Repeat("p", n-len(tail)) + tail
}

func TestNumberOrStringNameAndLabelsAreBounded_897(t *testing.T) {
	crds := []string{
		"a.b", "nsqs.composition.krateo.io",
		"controllerrenderservices.composition.krateo.io", "krateoobservabilities.composition.krateo.io",
		crdOfLen(63), crdOfLen(64), crdOfLen(200), crdOfLen(253),
		// a plural whose truncation lands on a separator
		strings.Repeat("a", 25) + "-" + strings.Repeat("b", 40) + ".g.io",
	}
	versions := []string{"v1", "v1-11-0", "v0-1-99", "v1beta1", "v" + strings.Repeat("1", 62), strings.Repeat("a", 63), "a-" + strings.Repeat("b", 12) + "-c"}
	seen := map[string]string{}
	for _, crd := range crds {
		for _, v := range versions {
			name := NumberOrStringPolicyName(crd, v)
			if len(name) > 63 {
				t.Errorf("name %q for %d-char CRD, version %q is %d chars, want <= 63", name, len(crd), v, len(name))
			}
			if errs := validation.IsDNS1123Subdomain(name); len(errs) != 0 {
				t.Errorf("name %q is not a DNS subdomain: %v", name, errs)
			}
			if !strings.HasPrefix(name, "krateo-nos-") {
				t.Errorf("name %q lost its prefix", name)
			}
			if name != NumberOrStringPolicyName(crd, v) {
				t.Errorf("name for %q/%q is not deterministic", crd, v)
			}
			if prev, dup := seen[name]; dup {
				t.Errorf("%q and %q/%q share the name %q", prev, crd, v, name)
			}
			seen[name] = crd + "/" + v

			s := NumberOrStringSpec{CRDName: crd, Version: v}
			for k, val := range s.labels() {
				if errs := validation.IsValidLabelValue(val); len(errs) != 0 {
					t.Errorf("label %s=%q (%d chars): %v", k, val, len(val), errs)
				}
				if errs := validation.IsQualifiedName(k); len(errs) != 0 {
					t.Errorf("label key %q: %v", k, errs)
				}
			}
		}
	}
}

func TestNumberOrStringNameKeepsDemoNamesReadable_897(t *testing.T) {
	for _, c := range []struct{ crd, v, prefix string }{
		{"controllerrenderservices.composition.krateo.io", "v1-11-0", "krateo-nos-controllerrenderservices-v1-11-0-"},
		{"krateoobservabilities.composition.krateo.io", "v0-1-99", "krateo-nos-krateoobservabilities-v0-1-99-"},
	} {
		name := NumberOrStringPolicyName(c.crd, c.v)
		if !strings.HasPrefix(name, c.prefix) || len(name) > 63 {
			t.Errorf("%s/%s -> %q (%d chars), want prefix %q and <= 63", c.crd, c.v, name, len(name), c.prefix)
		}
	}
}

func TestNumberOrStringNameTwoLongCRDsDoNotCollide_897(t *testing.T) {
	// Same first 200 characters, so any truncation of the name alone would give one name.
	a := strings.Repeat("p", 200) + "a.composition.krateo.io"
	b := strings.Repeat("p", 200) + "b.composition.krateo.io"
	if NumberOrStringPolicyName(a, "v1") == NumberOrStringPolicyName(b, "v1") {
		t.Error("two CRDs that share a long prefix got the same policy name")
	}
	sa, sb := NumberOrStringSpec{CRDName: a}, NumberOrStringSpec{CRDName: b}
	if sa.labels()[CRDLabel] == sb.labels()[CRDLabel] {
		t.Error("two long CRDs got the same CRD label value")
	}
	// The same plural and version under two groups must differ too.
	if NumberOrStringPolicyName("x.a.io", "v1") == NumberOrStringPolicyName("x.b.io", "v1") {
		t.Error("same plural in two groups shares a name")
	}
}

func TestNumberOrStringLabelKeepsShortCRDNameAsIs_897(t *testing.T) {
	// A CRD of 63 characters or fewer keeps its old label value: that is what finds old objects.
	for _, n := range []string{"nsqs.composition.krateo.io", crdOfLen(63)} {
		if got := (NumberOrStringSpec{CRDName: n}).labels()[CRDLabel]; got != n {
			t.Errorf("label for %q = %q, want the name unchanged", n, got)
		}
	}
	if got := (NumberOrStringSpec{CRDName: crdOfLen(64)}).labels()[CRDLabel]; len(got) > 63 || got == crdOfLen(64) {
		t.Errorf("label for a 64-char CRD = %q", got)
	}
}

func TestNumberOrStringObjectsRecordFullNames_897(t *testing.T) {
	s := specFor(t, oneUnion, "v1")
	s.CRDName = crdOfLen(253)
	p, b := NumberOrStringObjects(s)
	for _, o := range []client.Object{p, b} {
		if o.GetAnnotations()[crdNameAnnotation] != s.CRDName || o.GetAnnotations()[versionAnnotation] != "v1" {
			t.Errorf("%s annotations = %v, want the full CRD name and version", o.GetName(), o.GetAnnotations())
		}
	}
	if p.GetName() != b.GetName() {
		t.Errorf("policy %q and binding %q must share one name", p.GetName(), b.GetName())
	}
}

func setBindingPolicyName(b *unstructured.Unstructured, name string) error {
	return unstructured.SetNestedField(b.Object, name, "spec", "policyName")
}

// oldNamed writes what the release before this one wrote for s: the unbounded name and the old
// labels. kinds says which of the pair exist (an orphan has only the binding).
func oldNamed(t *testing.T, c client.Client, s NumberOrStringSpec, kinds ...string) string {
	t.Helper()
	old := "krateo-nos-" + s.CRDName + "-" + s.Version
	p, b := NumberOrStringObjects(s)
	for _, o := range []client.Object{p, b} {
		o.SetName(old)
		o.SetAnnotations(map[string]string{digestAnnotation: "old"})
	}
	if err := setBindingPolicyName(b, old); err != nil {
		t.Fatal(err)
	}
	for _, o := range []client.Object{p, b} {
		o.SetLabels(map[string]string{ManagedByLabel: managedByValue, CRDLabel: s.CRDName, VersionLabel: s.Version})
		want := false
		for _, k := range kinds {
			want = want || k == o.GetObjectKind().GroupVersionKind().Kind
		}
		if !want {
			continue
		}
		if err := c.Create(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	return old
}

func TestEnsureReplacesOldNamedObjects_897(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().Build()
	s := specFor(t, oneUnion, "v1")
	old := oldNamed(t, c, s, policyKind, bindingKind)
	// Another owner's object with our name family but not our label, and ours for another version.
	foreign := emptyOf(policyKind)
	foreign.SetName("krateo-nos-nsqs.composition.krateo.io-v1-foreign")
	if err := c.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	other := specFor(t, oneUnion, "v2")
	otherOld := oldNamed(t, c, other, policyKind, bindingKind)

	if in, err := NumberOrStringInSync(ctx, c, s); err != nil || in {
		t.Fatalf("old-named objects left must read as out of sync: in=%v err=%v", in, err)
	}
	if err := EnsureNumberOrString(ctx, c, s); err != nil {
		t.Fatal(err)
	}
	name := NumberOrStringPolicyName(s.CRDName, s.Version)
	for _, kind := range []string{policyKind, bindingKind} {
		if _, err := getNOS(t, c, kind, name); err != nil {
			t.Errorf("new %s missing: %v", kind, err)
		}
		if _, err := getNOS(t, c, kind, old); !apierrors.IsNotFound(err) {
			t.Errorf("old-named %s survived: %v", kind, err)
		}
		if _, err := getNOS(t, c, kind, otherOld); err != nil {
			t.Errorf("the old-named %s of another version was removed: %v", kind, err)
		}
	}
	if _, err := getNOS(t, c, policyKind, foreign.GetName()); err != nil {
		t.Errorf("an object without our label was deleted: %v", err)
	}
	if in, err := NumberOrStringInSync(ctx, c, s); err != nil || !in {
		t.Errorf("in sync after the replacement = %v, %v", in, err)
	}
}

func TestEnsureWithNoPathsRemovesOldNamedObjects_897(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().Build()
	s := specFor(t, oneUnion, "v1")
	old := oldNamed(t, c, s, policyKind, bindingKind)
	none := NumberOrStringSpec{CRDName: s.CRDName, Group: s.Group, Version: "v1", Resource: "nsqs"}
	if in, _ := NumberOrStringInSync(ctx, c, none); in {
		t.Fatal("an old-named object of ours with no paths wanted must read as out of sync")
	}
	if err := EnsureNumberOrString(ctx, c, none); err != nil {
		t.Fatal(err)
	}
	if _, err := getNOS(t, c, bindingKind, old); !apierrors.IsNotFound(err) {
		t.Errorf("old-named binding survived: %v", err)
	}
}

func TestSweepRemovesAnOrphanBinding_897(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().Build()
	crd := "nsqs.composition.krateo.io"
	for _, v := range []string{"v1", "v2"} {
		if err := EnsureNumberOrString(ctx, c, specFor(t, oneUnion, v)); err != nil {
			t.Fatal(err)
		}
	}
	// v2's policy is already gone; only its binding is left.
	pol, err := getNOS(t, c, policyKind, NumberOrStringPolicyName(crd, "v2"))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, pol); err != nil {
		t.Fatal(err)
	}
	if err := SweepNumberOrString(ctx, c, crd, map[string]bool{"v1": true}); err != nil {
		t.Fatal(err)
	}
	if _, err := getNOS(t, c, bindingKind, NumberOrStringPolicyName(crd, "v2")); !apierrors.IsNotFound(err) {
		t.Errorf("the orphan binding survived the sweep: %v", err)
	}
	if _, err := getNOS(t, c, bindingKind, NumberOrStringPolicyName(crd, "v1")); err != nil {
		t.Errorf("a kept version's binding was swept: %v", err)
	}
}

func TestDeleteCRDRemovesOldAndNewLabelled_897(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().Build()
	s := specFor(t, oneUnion, "v1")
	old := oldNamed(t, c, s, policyKind, bindingKind)
	s2 := specFor(t, oneUnion, "v2")
	if err := EnsureNumberOrString(ctx, c, s2); err != nil {
		t.Fatal(err)
	}
	long := specFor(t, oneUnion, "v1")
	long.CRDName = crdOfLen(253)
	if err := EnsureNumberOrString(ctx, c, long); err != nil {
		t.Fatal(err)
	}
	if err := DeleteNumberOrStringCRD(ctx, c, s.CRDName); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{policyKind, bindingKind} {
		if _, err := getNOS(t, c, kind, old); !apierrors.IsNotFound(err) {
			t.Errorf("old-named %s survived DeleteNumberOrStringCRD: %v", kind, err)
		}
		if _, err := getNOS(t, c, kind, NumberOrStringPolicyName(s2.CRDName, "v2")); !apierrors.IsNotFound(err) {
			t.Errorf("new-named %s survived DeleteNumberOrStringCRD: %v", kind, err)
		}
		if _, err := getNOS(t, c, kind, NumberOrStringPolicyName(long.CRDName, "v1")); err != nil {
			t.Errorf("another CRD's %s was deleted: %v", kind, err)
		}
	}
	if err := DeleteNumberOrStringCRD(ctx, c, long.CRDName); err != nil {
		t.Fatal(err)
	}
	if _, err := getNOS(t, c, policyKind, NumberOrStringPolicyName(long.CRDName, "v1")); !apierrors.IsNotFound(err) {
		t.Errorf("a 253-char CRD's policy survived its delete: %v", err)
	}
}

// The new pair is complete and current, and an old-named pair of ours is still there (its delete
// failed): that must read as out of sync, or the Ready condition says "checked" while the 65-character
// binding still breaks Kyverno. The new pair being present is what makes this the leftover check's
// own case: without it, the missing new objects alone give false.
func TestInSyncIsFalseWhileAnOldNamedPairIsLeft_897(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().Build()
	s := specFor(t, oneUnion, "v1")
	if err := EnsureNumberOrString(ctx, c, s); err != nil {
		t.Fatal(err)
	}
	if in, err := NumberOrStringInSync(ctx, c, s); err != nil || !in {
		t.Fatalf("control: in sync after Ensure = %v, %v", in, err)
	}
	old := oldNamed(t, c, s, policyKind, bindingKind)
	if in, err := NumberOrStringInSync(ctx, c, s); err != nil || in {
		t.Fatalf("new pair present and an old-named pair left: in sync = %v, %v, want false", in, err)
	}
	if err := EnsureNumberOrString(ctx, c, s); err != nil {
		t.Fatal(err)
	}
	if in, err := NumberOrStringInSync(ctx, c, s); err != nil || !in {
		t.Errorf("after Ensure removed the old pair: in sync = %v, %v, want true", in, err)
	}
	if _, err := getNOS(t, c, bindingKind, old); !apierrors.IsNotFound(err) {
		t.Errorf("old-named binding survived: %v", err)
	}
}
