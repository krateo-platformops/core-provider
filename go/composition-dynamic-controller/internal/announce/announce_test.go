package announce

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

const (
	ns   = "krateo-system"
	name = "v1-0-0.fireworksapps.composition.krateo.io"
	img  = "ghcr.io/krateo-platformops/composition-dynamic-controller:2.13.170"
)

func lease(holder string, annotations map[string]string) *unstructured.Unstructured {
	l := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "coordination.k8s.io/v1", "kind": "Lease",
		"metadata": map[string]any{"name": name, "namespace": ns},
		"spec":     map[string]any{"holderIdentity": holder},
	}}
	if annotations != nil {
		l.SetAnnotations(annotations)
	}
	return l
}

func client(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{leaseGVR: "LeaseList", roleGVR: "RoleList"}, objs...)
}

func writes(c *dynamicfake.FakeDynamicClient) int {
	n := 0
	for _, a := range c.Actions() {
		if a.GetVerb() == "update" {
			n++
		}
	}
	return n
}

// The keys and the capability are a contract with core-provider (cdcannouncement.go), pinned there too.
func TestContractLiterals(t *testing.T) {
	for got, want := range map[string]string{
		AnnotationImage:        "core.krateo.io/cdc-image",
		AnnotationBuild:        "core.krateo.io/cdc-build",
		AnnotationCapabilities: "core.krateo.io/cdc-capabilities",
		CapabilityChartDigest:  "chart-digest",
	} {
		if got != want {
			t.Errorf("contract literal %q, want %q", got, want)
		}
	}
}

func TestOnce_TheHolderWritesTheAnnouncementOnce(t *testing.T) {
	c := client(lease("pod-1", nil))
	a := Current(img, "2.13.170")
	if err := Once(context.Background(), c, ns, name, "pod-1", a); err != nil {
		t.Fatal(err)
	}
	got, err := c.Resource(leaseGVR).Namespace(ns).Get(context.Background(), name, metaGet())
	if err != nil {
		t.Fatal(err)
	}
	an := got.GetAnnotations()
	if an[AnnotationImage] != img || an[AnnotationBuild] != "2.13.170" || an[AnnotationCapabilities] != "chart-digest" {
		t.Errorf("annotations = %v", an)
	}
	if err := Once(context.Background(), c, ns, name, "pod-1", a); err != nil {
		t.Fatal(err)
	}
	if n := writes(c); n != 1 {
		t.Errorf("%d writes after two attempts, want 1: an unchanged announcement is not rewritten", n)
	}
}

// A pod waiting for the Lease must not annotate the previous holder's.
func TestOnce_NotTheHolderWritesNothing(t *testing.T) {
	c := client(lease("pod-2", nil))
	if err := Once(context.Background(), c, ns, name, "pod-1", Current(img, "2.13.170")); err != nil {
		t.Fatal(err)
	}
	if n := writes(c); n != 0 {
		t.Errorf("%d writes by a pod that does not hold the Lease", n)
	}
}

func TestOnce_NoLeaseYetIsNotAnError(t *testing.T) {
	if err := Once(context.Background(), client(), ns, name, "pod-1", Current(img, "x")); err != nil {
		t.Errorf("err = %v", err)
	}
}

// A new image replaces the announcement of the previous one, keeping other annotations.
func TestOnce_ANewImageReplacesTheOldAnnouncement(t *testing.T) {
	c := client(lease("pod-1", map[string]string{AnnotationImage: "old", AnnotationBuild: "1", AnnotationCapabilities: "x", "keep": "me"}))
	if err := Once(context.Background(), c, ns, name, "pod-1", Current(img, "2.13.170")); err != nil {
		t.Fatal(err)
	}
	got, _ := c.Resource(leaseGVR).Namespace(ns).Get(context.Background(), name, metaGet())
	an := got.GetAnnotations()
	if an[AnnotationImage] != img || an["keep"] != "me" {
		t.Errorf("annotations = %v", an)
	}
}

// A failed read or write is returned (and logged by Run), never swallowed as "nothing to do".
func TestOnce_FailuresAreReturned(t *testing.T) {
	c := client(lease("pod-1", nil))
	c.PrependReactor("get", "leases", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(leaseGVR.GroupResource(), name, errors.New("denied"))
	})
	if err := Once(context.Background(), c, ns, name, "pod-1", Current(img, "x")); err == nil || !apierrors.IsForbidden(errors.Unwrap(err)) {
		t.Errorf("a denied read returned %v", err)
	}
	c = client(lease("pod-1", nil))
	c.PrependReactor("update", "leases", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(leaseGVR.GroupResource(), name, errors.New("denied"))
	})
	if err := Once(context.Background(), c, ns, name, "pod-1", Current(img, "x")); err == nil || !strings.Contains(err.Error(), "writing the announcement") {
		t.Errorf("a denied write returned %v", err)
	}
}

// A pod core-provider did not render cannot say which image it runs, and announces nothing.
func TestRun_EmptyImageAnnouncesNothing(t *testing.T) {
	c := client(lease("pod-1", nil))
	Run(context.Background(), c, ns, name, "pod-1", Current("", "x"), 0, logging.NewNopLogger())
	if len(c.Actions()) != 0 {
		t.Errorf("an empty image still touched the API: %v", c.Actions())
	}
}

func role(uid string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role",
		"metadata": map[string]any{"name": "fireworksapps-v1-0-0-lease", "namespace": ns, "uid": uid},
	}}
}

// core-provider#1076: the Lease is owned by the Role that grants it, so that it goes with it.
func TestOnce_TheRoleOwnsTheLease(t *testing.T) {
	a := Current(img, "x")
	a.Role = RoleName(schema.GroupVersionResource{Group: "composition.krateo.io", Version: "v1-0-0", Resource: "fireworksapps"})
	mine := metav1.OwnerReference{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "Role", Name: "fireworksapps-v1-0-0-lease", UID: "u1"}
	other := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "x", UID: "u2"}
	reads := func(c *dynamicfake.FakeDynamicClient) (n int) {
		for _, x := range c.Actions() {
			if x.GetResource() == roleGVR {
				n++
			}
		}
		return n
	}
	for _, tc := range []struct {
		what      string
		announced bool
		owners    []metav1.OwnerReference
	}{
		{"a new Lease", false, nil},
		{"one an earlier controller announced on", true, nil},
		{"another owner stays", true, []metav1.OwnerReference{other}},
	} {
		l := lease("pod-1", nil)
		if tc.announced {
			l.SetAnnotations(a.Annotations())
		}
		l.SetOwnerReferences(tc.owners)
		c := client(l, role("u1"))
		for range 3 {
			if err := Once(context.Background(), c, ns, name, "pod-1", a); err != nil {
				t.Fatal(err)
			}
		}
		got, err := c.Resource(leaseGVR).Namespace(ns).Get(context.Background(), name, metaGet())
		if err != nil {
			t.Fatal(err)
		}
		if want := append(slices.Clone(tc.owners), mine); !reflect.DeepEqual(got.GetOwnerReferences(), want) || got.GetAnnotations()[AnnotationImage] != img {
			t.Errorf("%s: owners %+v, want %+v; annotations %v", tc.what, got.GetOwnerReferences(), want, got.GetAnnotations())
		}
		if w, r := writes(c), reads(c); w != 1 || r != 1 {
			t.Errorf("%s: three attempts made %d writes and read the Role %d times, want 1 and 1", tc.what, w, r)
		}
	}

	c := client(lease("pod-2", nil), role("u1"))
	if err := Once(context.Background(), c, ns, name, "pod-1", a); err != nil || writes(c) != 0 {
		t.Errorf("a pod that does not hold the Lease: error %v, %d writes", err, writes(c))
	}
}

// The announcement does not depend on the owner.
func TestOnce_WithoutTheRoleTheAnnouncementIsStillMade(t *testing.T) {
	a := Current(img, "x")
	a.Role = "fireworksapps-v1-0-0-lease"
	for _, denied := range []bool{false, true} {
		c := client(lease("pod-1", nil))
		if denied {
			c.PrependReactor("get", "roles", func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewForbidden(roleGVR.GroupResource(), a.Role, errors.New("denied"))
			})
		}
		if err := Once(context.Background(), c, ns, name, "pod-1", a); (err != nil) != denied {
			t.Errorf("denied %v: error %v", denied, err)
		}
		got, err := c.Resource(leaseGVR).Namespace(ns).Get(context.Background(), name, metaGet())
		if err != nil || got.GetAnnotations()[AnnotationImage] != img || len(got.GetOwnerReferences()) != 0 {
			t.Errorf("denied %v: %v, annotations %v, owners %v", denied, err, got.GetAnnotations(), got.GetOwnerReferences())
		}
	}
}

func metaGet() metav1.GetOptions { return metav1.GetOptions{} }
