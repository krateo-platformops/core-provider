//go:build envtest

// An external test package: the moves go through the real migration (getters), which imports this package.
package policy_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/core-provider/internal/controllers/compositiondefinitions/helpers/getters"
	"github.com/krateo-platformops/core-provider/internal/envtestreap"
	"github.com/krateo-platformops/core-provider/internal/tools/policy"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/restmapper"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

const (
	group1125 = "composition.krateo.io"
	label1125 = "krateo.io/composition-version"
	older     = "v0-1-9"
	newer     = "v0-2-0"
	newest    = "v0-3-0"
	// before1125 is the mutation of the releases before #1125, written out: it is what existing targets have.
	before1125 = `has(object.metadata.labels) ? [JSONPatch{op: "add", path: "/metadata/labels/" + jsonpatch.escapeKey("krateo.io/composition-version"), value: request.requestKind.version}] : [JSONPatch{op: "add", path: "/metadata/labels", value: {"krateo.io/composition-version": request.requestKind.version}}]`
)

type cluster1125 struct {
	t    *testing.T
	ctx  context.Context
	cl   client.Client
	dyn  dynamic.Interface
	disc discovery.DiscoveryInterface
}

func (c *cluster1125) at(version string) dynamic.ResourceInterface {
	return c.dyn.Resource(schema.GroupVersionResource{Group: group1125, Version: version, Resource: "widgets"}).Namespace("default")
}

func (c *cluster1125) create(version, name string, labels map[string]string, finalizers ...string) {
	c.t.Helper()
	u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": group1125 + "/" + version, "kind": "Widget", "spec": map[string]any{"a": "b"}}}
	u.SetName(name)
	u.SetLabels(labels)
	u.SetFinalizers(finalizers)
	c.eventually("creating "+name, func() error {
		_, err := c.at(version).Create(c.ctx, u.DeepCopy(), metav1.CreateOptions{})
		return err
	})
}

// patch is a merge patch through version, as kubectl annotate, label and patch send it.
func (c *cluster1125) patch(version, name string, body map[string]any) {
	c.t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		c.t.Fatal(err)
	}
	c.warm(fmt.Sprintf("patching %s through %s", name, version), func() error {
		_, err := c.at(version).Patch(c.ctx, name, types.MergePatchType, b, metav1.PatchOptions{})
		return err
	})
}

func (c *cluster1125) annotate(version, name string) {
	c.t.Helper()
	c.patch(version, name, map[string]any{"metadata": map[string]any{"annotations": map[string]any{"example.com/touched": time.Now().String()}}})
}

// move is core-provider's own migration of every composition labelled from.
func (c *cluster1125) move(from, to string, known ...string) {
	c.t.Helper()
	gvr := schema.GroupVersionResource{Group: group1125, Version: to, Resource: "widgets"}
	n := 0
	c.warm(fmt.Sprintf("moving from %s to %s", from, to), func() (err error) {
		n, err = getters.UpdateCompositionsVersion(c.ctx, c.dyn, gvr, from, to, getters.DefinitionRef{}, getters.MigrationOptions{KnownVersions: known})
		return err
	})
	if n == 0 {
		c.t.Fatalf("moving from %s to %s moved nothing", from, to)
	}
}

func (c *cluster1125) want(name, version, why string) *unstructured.Unstructured {
	c.t.Helper()
	u, err := c.at(newer).Get(c.ctx, name, metav1.GetOptions{})
	if err != nil {
		c.t.Fatal(err)
	}
	if got := u.GetLabels()[label1125]; got != version {
		c.t.Errorf("%s: %s is labelled %q, want %q", why, name, got, version)
	}
	return u
}

// versionless is the version a client gets that names only the resource.
func (c *cluster1125) versionless(kind string) string {
	c.t.Helper()
	groups, err := restmapper.GetAPIGroupResources(c.disc)
	if err != nil {
		c.t.Fatal(err)
	}
	m, err := restmapper.NewDiscoveryRESTMapper(groups).RESTMapping(schema.GroupKind{Group: group1125, Kind: kind})
	if err != nil {
		c.t.Fatal(err)
	}
	return m.Resource.Version
}

// warm repeats f only while the apiserver has not learned the new Kind for a policy that was just written.
func (c *cluster1125) warm(what string, f func() error) {
	c.t.Helper()
	c.eventually(what, func() error {
		err := f()
		if err != nil && !strings.Contains(err.Error(), "There can be a delay") {
			c.t.Fatalf("%s: %v", what, err)
		}
		return err
	})
}

func (c *cluster1125) eventually(what string, f func() error) {
	c.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		err := f()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("%s: %v", what, err)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// crd serves versions in the given order beside the unserved storage version, like a generated one.
func (c *cluster1125) crd(kind, plural string, versions ...string) {
	c.t.Helper()
	preserve := true
	crd := &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: plural + "." + group1125}}
	crd.Spec = apiextensionsv1.CustomResourceDefinitionSpec{Group: group1125, Scope: apiextensionsv1.NamespaceScoped,
		Names: apiextensionsv1.CustomResourceDefinitionNames{Kind: kind, ListKind: kind + "List", Plural: plural}}
	for _, v := range append(versions, "vacuum") {
		crd.Spec.Versions = append(crd.Spec.Versions, apiextensionsv1.CustomResourceDefinitionVersion{Name: v, Served: v != "vacuum", Storage: v == "vacuum",
			Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: &preserve}}})
	}
	if err := c.cl.Create(c.ctx, crd); err != nil {
		c.t.Fatal(err)
	}
}

func (c *cluster1125) install() {
	c.t.Helper()
	if err := policy.EnsureCompositionVersionPolicy(c.ctx, c.cl); err != nil {
		c.t.Fatal(err)
	}
}

func (c *cluster1125) policy() *unstructured.Unstructured {
	c.t.Helper()
	p := &unstructured.Unstructured{}
	p.SetAPIVersion("admissionregistration.k8s.io/v1")
	p.SetKind("MutatingAdmissionPolicy")
	if err := c.cl.Get(c.ctx, client.ObjectKey{Name: policy.PolicyName}, p); err != nil {
		c.t.Fatal(err)
	}
	return p
}

// #1125: a write that names no version must not hand a composition back to the version that core-provider moved
// it away from, and every other write through a version keeps its meaning.
func TestVersionFallback1125Envtest(t *testing.T) {
	t.Attr("okf-feature", "composition-version-label")
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("KUBEBUILDER_ASSETS is not set: this test exists to run against a real apiserver, and a skip would read as a pass")
	}
	env := &envtest.Environment{}
	cfg, err := envtestreap.Start(env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = envtestreap.Stop(env) })
	sc := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(sc)
	_ = apiextensionsv1.AddToScheme(sc)
	c := &cluster1125{t: t, ctx: context.Background()}
	if c.cl, err = client.New(cfg, client.Options{Scheme: sc}); err != nil {
		t.Fatal(err)
	}
	if c.dyn, err = dynamic.NewForConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if c.disc, err = discovery.NewDiscoveryClientForConfig(cfg); err != nil {
		t.Fatal(err)
	}

	// Why the order of the versions is no way out: it is one order for the whole group, by name, whatever the
	// CRDs' own order is. For Widget the older version comes first, for Gadget the newer one.
	c.crd("Widget", "widgets", newest, newer, older)
	c.crd("Gadget", "gadgets", "v0-9-0", "v0-10-0")
	c.eventually("the group's versions", func() error {
		groups, err := c.disc.ServerGroups()
		if err != nil {
			return err
		}
		for _, g := range groups.Groups {
			var got []string
			for _, v := range g.Versions {
				got = append(got, v.Version)
			}
			if want := []string{older, "v0-10-0", newer, newest, "v0-9-0"}; g.Name == group1125 && slices.Equal(got, want) {
				return nil
			} else if g.Name == group1125 {
				err = fmt.Errorf("the group serves %v, want %v", got, want)
			}
		}
		if err == nil {
			err = fmt.Errorf("the group is not served")
		}
		return err
	})
	if got := c.versionless("Widget"); got != older {
		t.Fatalf("a client that names no version writes widgets through %s, want %s: the test would prove nothing", got, older)
	}
	if got := c.versionless("Gadget"); got != "v0-10-0" {
		t.Errorf("a client that names no version writes gadgets through %s, want v0-10-0", got)
	}

	// Before there is a policy: the two labels that only its absence can leave.
	c.create(older, "unlabelled", nil)
	c.create(older, "removed-version", map[string]string{label1125: "v0-0-1"})

	// The fault, with the mutation of the earlier releases. The binding comes from the installer itself.
	c.install()
	old := c.policy()
	if err := unstructured.SetNestedSlice(old.Object, []any{map[string]any{"patchType": "JSONPatch", "jsonPatch": map[string]any{"expression": before1125}}}, "spec", "mutations"); err != nil {
		t.Fatal(err)
	}
	if err := c.cl.Update(c.ctx, old); err != nil {
		t.Fatal(err)
	}
	c.create(older, "probe", nil)
	c.waitForProbe(older) // the earlier mutation is in force once the write through the older version takes the label back

	// The installer of a remote target replaces exactly that mutation.
	c.install()
	c.waitForProbe(newer)

	const manager = "krateo.io/test"
	t.Run("the older controller's late writes", func(t *testing.T) {
		c := c.with(t)
		c.create(older, "late", nil)
		c.move(older, newer)
		// A whole-object write and an apply.
		u, err := c.at(older).Get(c.ctx, "late", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		u.SetFinalizers([]string{manager})
		if _, err := c.at(older).Update(c.ctx, u, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		c.want("late", newer, "update through the older version")
		apply := &unstructured.Unstructured{Object: map[string]any{"apiVersion": group1125 + "/" + older, "kind": "Widget", "spec": map[string]any{"c": "d"}}}
		apply.SetName("late")
		if _, err := c.at(older).Apply(c.ctx, "late", apply, metav1.ApplyOptions{FieldManager: "t", Force: true}); err != nil {
			t.Fatal(err)
		}
		c.want("late", newer, "apply through the older version")
		// A write that loses the label gets it back.
		c.patch(older, "late", map[string]any{"metadata": map[string]any{"labels": nil}})
		c.want("late", newer, "a write that drops all labels")
	})

	t.Run("deleted in the middle of a move", func(t *testing.T) {
		c := c.with(t)
		c.create(older, "deleting", nil, manager, manager+"2")
		if err := c.at(older).Delete(c.ctx, "deleting", metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		c.move(older, newer)
		c.patch(older, "deleting", map[string]any{"metadata": map[string]any{"finalizers": []string{manager}}})
		c.want("deleting", newer, "a finalizer removed through the older version")
		c.patch(newer, "deleting", map[string]any{"metadata": map[string]any{"finalizers": nil}})
		if _, err := c.at(newer).Get(c.ctx, "deleting", metav1.GetOptions{}); err == nil {
			t.Error("the composition is still there after its last finalizer went")
		}
	})

	t.Run("two moves, then back", func(t *testing.T) {
		c := c.with(t)
		c.create(older, "hops", nil)
		c.move(older, newer)
		c.move(newer, newest)
		c.annotate(older, "hops")
		c.annotate(newer, "hops")
		u := c.want("hops", newest, "writes through both versions it left")
		if got := u.GetAnnotations()[policy.LeftVersionsAnnotation]; got != older+","+newer {
			t.Errorf("the versions left are %q", got)
		}
		// The definition goes back to the older version: core-provider moves its compositions there, and the
		// newer ones are the versions left. A version the CRD does not carry any more is not kept.
		c.move(newest, older, older, newest)
		u = c.want("hops", older, "a rollback")
		if got := u.GetAnnotations()[policy.LeftVersionsAnnotation]; got != newest {
			t.Errorf("after the rollback the versions left are %q, want %q", got, newest)
		}
		c.annotate(newest, "hops")
		c.want("hops", older, "a write through the version left by the rollback")
		c.annotate(older, "hops")
		c.want("hops", older, "a write through its own version")
	})

	t.Run("a rollback by an earlier core-provider", func(t *testing.T) {
		c := c.with(t)
		c.create(older, "earlier-program", nil)
		c.move(older, newer)
		// It sets the label through the version's address and knows no list.
		c.patch(older, "earlier-program", map[string]any{"metadata": map[string]any{"labels": map[string]any{label1125: older}}})
		c.want("earlier-program", older, "the label set through its own version")
	})

	t.Run("a composition that stays on the older version, and one moved ahead by hand", func(t *testing.T) {
		c := c.with(t)
		c.create(older, "held", nil)
		c.annotate(older, "held")
		c.want("held", older, "upgradePolicy Manual or Paused")
		c.patch(newer, "held", map[string]any{})
		c.want("held", newer, "the empty patch of docs/api.md")
		c.patch(older, "held", map[string]any{})
		c.want("held", older, "and back, as docs/api.md says")
	})

	t.Run("no label, and a label of a removed version", func(t *testing.T) {
		c := c.with(t)
		c.want("removed-version", "v0-0-1", "control")
		c.annotate(older, "unlabelled")
		c.want("unlabelled", older, "a composition without the label")
		c.annotate(newer, "removed-version")
		c.want("removed-version", newer, "a composition whose version is gone")
	})

	// The copy of a composition on a remote target carries the labels of the management cluster's object, which
	// may name the older version. The write goes through the definition's current version, and that decides.
	t.Run("the copy on a remote target", func(t *testing.T) {
		c := c.with(t)
		c.create(older, "copy", nil)
		c.move(older, newer)
		c.patch(newer, "copy", map[string]any{"metadata": map[string]any{"labels": map[string]any{label1125: older}}})
		c.want("copy", newer, "the older label written through the current version")
	})
}

func (c *cluster1125) with(t *testing.T) *cluster1125 {
	d := *c
	d.t = t
	return &d
}

// waitForProbe waits until "probe" is labelled want after core-provider moved it from the older to the newer
// version and a client that names no version annotated it. The policy in force changes with a short delay.
func (c *cluster1125) waitForProbe(want string) {
	c.t.Helper()
	c.eventually("the write that names no version leaves the label at "+want, func() error {
		c.patch(older, "probe", map[string]any{"metadata": map[string]any{
			"annotations": map[string]any{policy.LeftVersionsAnnotation: nil}, "labels": map[string]any{label1125: older}}})
		u, err := c.at(older).Get(c.ctx, "probe", metav1.GetOptions{})
		if err != nil {
			return err
		}
		if got := u.GetLabels()[label1125]; got != older {
			return fmt.Errorf("the probe starts at %q", got)
		}
		c.move(older, newer)
		c.annotate(c.versionless("Widget"), "probe")
		if u, err = c.at(newer).Get(c.ctx, "probe", metav1.GetOptions{}); err != nil {
			return err
		}
		if got := u.GetLabels()[label1125]; got != want {
			return fmt.Errorf("the label is %q", got)
		}
		return nil
	})
}
