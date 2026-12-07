//go:build envtest

package compositionmirror

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/krateo-platformops/core-provider/internal/envtestreap"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// status.placement against a REAL apiserver (docs/design/placement-status.md, decision Q3 and section 7).
//
//  1. A Kind the server does not serve and an object it does not have are both a 404 to the dynamic
//     client. spokeServes (discovery) must tell them apart, and classify must act on that, never on the
//     error text.
//  2. The merge patch of status.placement lands on a CRD that declares it (the generated CRD does: this
//     fixture declares the same shape), clears message with a null, and is PRUNED by a CRD that does not
//     declare it, which the writer must notice from the response.
//
// Needs KUBEBUILDER_ASSETS; without it the test fails rather than skips, so a skip cannot read as a pass.
func TestPlacementAgainstAnAPIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("KUBEBUILDER_ASSETS is not set: this test exists to run against a real apiserver, and a skip would read as a pass")
	}
	env := &envtest.Environment{}
	cfg, err := envtestreap.Start(env)
	if err != nil {
		t.Fatalf("start envtest apiserver: %v", err)
	}
	t.Cleanup(func() { _ = envtestreap.Stop(env) })

	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = apiextensionsv1.AddToScheme(scheme)
	kc, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	dyn := dynamic.NewForConfigOrDie(cfg)
	disc := discovery.NewDiscoveryClientForConfigOrDie(cfg)

	portals := schema.GroupVersionResource{Group: "composition.krateo.io", Version: "v1-0-0", Resource: "portals"}
	gadgets := schema.GroupVersionResource{Group: "composition.krateo.io", Version: "v1-0-0", Resource: "gadgets"}

	// 1a. Nothing installed: the group-version is not served at all.
	served := func(gvr schema.GroupVersionResource) bool {
		ok, err := spokeServes(disc, gvr)
		if err != nil {
			t.Fatalf("spokeServes(%s): %v", gvr, err)
		}
		return ok
	}
	if served(portals) {
		t.Fatal("before the CRD exists, spokeServes(portals) = true")
	}
	// The raw dynamic client says 404 for the missing KIND, exactly as it does for a missing object.
	_, missingKind := dyn.Resource(portals).Namespace("default").Get(ctx, "portal-a", metav1.GetOptions{})
	if !apierrors.IsNotFound(missingKind) {
		t.Fatalf("Get on a Kind the server does not serve = %v, want a 404", missingKind)
	}
	state, msg := classify(ctx, missingKind, "spoke", portals, func(_ context.Context, _ string, gvr schema.GroupVersionResource) (bool, error) {
		return spokeServes(disc, gvr)
	})
	if state != PlacementTargetNotSeeded {
		t.Errorf("missing Kind: state = %s (%s), want TargetNotSeeded", state, msg)
	}

	// 1b. CONTROL: install the CRD. The same Get is still a 404 (object absent), and discovery now says served.
	install(t, ctx, kc, "portals", "Portal", true)
	waitServed(t, disc, portals)
	_, missingObject := dyn.Resource(portals).Namespace("default").Get(ctx, "portal-a", metav1.GetOptions{})
	if !apierrors.IsNotFound(missingObject) {
		t.Fatalf("Get of an absent object on a served Kind = %v, want a 404", missingObject)
	}
	if !served(portals) {
		t.Fatal("after the CRD is established, spokeServes(portals) = false: the control failed, so the first arm measured nothing")
	}
	state, msg = classify(ctx, missingObject, "spoke", portals, func(_ context.Context, _ string, gvr schema.GroupVersionResource) (bool, error) {
		return spokeServes(disc, gvr)
	})
	if state == PlacementTargetNotSeeded {
		t.Errorf("missing object on a served Kind classified as TargetNotSeeded (%s): the two 404s are not told apart", msg)
	}

	// 2a. The merge patch lands, with every field, on a CRD that declares placement.
	hubRes := dyn.Resource(portals).Namespace("default")
	inst := createInstance(t, ctx, hubRes, portals, "portal-a")
	w := newPlacementWriter(logging.NewNopLogger())
	t0 := time.Now().UTC().Truncate(time.Second)
	w.now = func() time.Time { return t0 }
	w.record(ctx, hubRes, portals, inst, "spoke", PlacementPlaced, "")
	got := readPlacement(t, ctx, hubRes, "portal-a")
	if got == nil || got["state"] != "Placed" || got["mode"] != "Remote" || got["target"] != "spoke" || got["lastMirroredAt"] != t0.Format(time.RFC3339) {
		t.Fatalf("placement on the apiserver = %v, want Placed/Remote/spoke/lastMirroredAt", got)
	}
	if g, _ := got["observedGeneration"].(int64); g != inst.GetGeneration() {
		t.Errorf("observedGeneration = %v, want %d", got["observedGeneration"], inst.GetGeneration())
	}
	if _, pruned := w.pruned[portals]; pruned {
		t.Error("a landed placement was recorded as pruned")
	}

	// 2b. A failure sets message and keeps lastMirroredAt; recovery deletes message (merge-patch null).
	inst = readObject(t, ctx, hubRes, "portal-a")
	w.record(ctx, hubRes, portals, inst, "spoke", PlacementMirrorFailing, "refused")
	got = readPlacement(t, ctx, hubRes, "portal-a")
	if got["state"] != "MirrorFailing" || got["message"] != "refused" || got["lastMirroredAt"] != t0.Format(time.RFC3339) {
		t.Errorf("after a failure placement = %v, want MirrorFailing, message, lastMirroredAt kept", got)
	}
	inst = readObject(t, ctx, hubRes, "portal-a")
	w.record(ctx, hubRes, portals, inst, "spoke", PlacementPlaced, "")
	got = readPlacement(t, ctx, hubRes, "portal-a")
	if _, has := got["message"]; got["state"] != "Placed" || has {
		t.Errorf("after recovery placement = %v, want Placed with no message", got)
	}

	// 2c. A CRD that predates the field prunes the write; the writer must see that in the response.
	install(t, ctx, kc, "gadgets", "Gadget", false)
	waitServed(t, disc, gadgets)
	gRes := dyn.Resource(gadgets).Namespace("default")
	old := createInstance(t, ctx, gRes, gadgets, "gadget-a")
	w.record(ctx, gRes, gadgets, old, "spoke", PlacementPlaced, "")
	if p := readPlacement(t, ctx, gRes, "gadget-a"); p != nil {
		t.Fatalf("the CRD without placement kept it: %v (the fixture is not an old CRD)", p)
	}
	if _, pruned := w.pruned[gadgets]; !pruned {
		t.Error("a pruned placement was not detected from the patch response")
	}
}

func install(t *testing.T, ctx context.Context, kc client.Client, plural, kind string, withPlacement bool) {
	t.Helper()
	status := map[string]apiextensionsv1.JSONSchemaProps{"ready": {Type: "boolean"}}
	if withPlacement {
		i64 := "int64"
		status["placement"] = apiextensionsv1.JSONSchemaProps{Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{
			"mode":               {Type: "string", Enum: jsonEnum("Local", "Remote")},
			"target":             {Type: "string"},
			"state":              {Type: "string", Enum: jsonEnum("Placed", "Pending", "TargetNotSeeded", "TargetNotFound", "TargetUnreachable", "MirrorFailing", "AnnotationIgnored")},
			"message":            {Type: "string", MaxLength: ptr(int64(512))},
			"lastMirroredAt":     {Type: "string", Format: "date-time"},
			"observedGeneration": {Type: "integer", Format: i64},
		}}
	}
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: plural + ".composition.krateo.io"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "composition.krateo.io",
			Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: plural, Singular: plural[:len(plural)-1], Kind: kind, ListKind: kind + "List"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1-0-0", Served: true, Storage: true,
				Subresources: &apiextensionsv1.CustomResourceSubresources{Status: &apiextensionsv1.CustomResourceSubresourceStatus{}},
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object",
					Properties: map[string]apiextensionsv1.JSONSchemaProps{
						"spec":   {Type: "object", XPreserveUnknownFields: ptr(true)},
						"status": {Type: "object", Properties: status},
					},
				}},
			}},
		},
	}
	if err := kc.Create(ctx, crd); err != nil {
		t.Fatalf("create CRD %s: %v", plural, err)
	}
}

func jsonEnum(vals ...string) []apiextensionsv1.JSON {
	out := make([]apiextensionsv1.JSON, 0, len(vals))
	for _, v := range vals {
		out = append(out, apiextensionsv1.JSON{Raw: []byte(`"` + v + `"`)})
	}
	return out
}

func ptr[T any](v T) *T { return &v }

func waitServed(t *testing.T, disc discovery.DiscoveryInterface, gvr schema.GroupVersionResource) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if ok, _ := spokeServes(disc, gvr); ok {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("%s never became served", gvr)
}

func createInstance(t *testing.T, ctx context.Context, res dynamic.ResourceInterface, gvr schema.GroupVersionResource, name string) *unstructured.Unstructured {
	t.Helper()
	u := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": gvr.GroupVersion().String(),
		"kind":       map[string]string{"portals": "Portal", "gadgets": "Gadget"}[gvr.Resource],
		"metadata":   map[string]interface{}{"name": name, "namespace": "default"},
		"spec":       map[string]interface{}{"replicas": int64(1)},
	}}
	out, err := res.Create(ctx, u, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	return out
}

func readObject(t *testing.T, ctx context.Context, res dynamic.ResourceInterface, name string) *unstructured.Unstructured {
	t.Helper()
	o, err := res.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get %s: %v", name, err)
	}
	return o
}

func readPlacement(t *testing.T, ctx context.Context, res dynamic.ResourceInterface, name string) map[string]interface{} {
	t.Helper()
	p, _, _ := unstructured.NestedMap(readObject(t, ctx, res, name).Object, "status", "placement")
	return p
}
