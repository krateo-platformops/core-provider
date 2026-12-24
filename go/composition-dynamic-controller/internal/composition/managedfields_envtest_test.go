//go:build envtest

package composition

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/envtestreap"
	"github.com/krateo-platformops/plumbing/kubeutil/event"
	apixv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// A composition created at one chart version and moved to the next can be applied with server-side apply again
// after one pass, and everybody still owns what they owned. Once with the old version still served but without a
// field the new one brings, once with the old version removed. The API server refuses both before that pass.
//
// The composition is gracefully paused, so the pass is the real Observe and does nothing else.
func TestEnvtest_AMovedCompositionCanBeApplied(t *testing.T) {
	str := apixv1.JSONSchemaProps{Type: "string"}
	version := func(name string, storage bool, fields ...string) apixv1.CustomResourceDefinitionVersion {
		spec := apixv1.JSONSchemaProps{Type: "object", Properties: map[string]apixv1.JSONSchemaProps{}}
		for _, f := range fields {
			spec.Properties[f] = str
		}
		return apixv1.CustomResourceDefinitionVersion{Name: name, Served: true, Storage: storage,
			Subresources: &apixv1.CustomResourceSubresources{Status: &apixv1.CustomResourceSubresourceStatus{}},
			Schema: &apixv1.CustomResourceValidation{OpenAPIV3Schema: &apixv1.JSONSchemaProps{Type: "object", Properties: map[string]apixv1.JSONSchemaProps{
				"spec": spec, "status": {Type: "object", Properties: map[string]apixv1.JSONSchemaProps{"seen": str}}}}}}
	}
	for _, c := range []struct {
		name    string
		remove  bool
		refusal string
	}{
		{"the old version lacks a field", false, "field not declared in schema"},
		{"the old version is removed", true, "invalid group/version"},
	} {
		t.Run(c.name, func(t *testing.T) {
			env := &envtest.Environment{}
			cfg, err := envtestreap.Start(env)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = envtestreap.Stop(env) })
			ctx := context.Background()
			crds := apiextclient.NewForConfigOrDie(cfg).ApiextensionsV1().CustomResourceDefinitions()
			crd := &apixv1.CustomResourceDefinition{
				ObjectMeta: metav1.ObjectMeta{Name: "moves.composition.krateo.io"},
				Spec: apixv1.CustomResourceDefinitionSpec{Group: "composition.krateo.io", Scope: apixv1.NamespaceScoped,
					Names: apixv1.CustomResourceDefinitionNames{Plural: "moves", Singular: "move", Kind: "Move", ListKind: "MoveList"},
					Versions: []apixv1.CustomResourceDefinitionVersion{
						version("v1-0-0", false, "a", "theirs"), version("v2-0-0", true, "a", "theirs", "added")}},
			}
			if _, err := crds.Create(ctx, crd, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			dyn := dynamic.NewForConfigOrDie(cfg)
			at := func(v string) dynamic.ResourceInterface {
				return dyn.Resource(schema.GroupVersionResource{Group: "composition.krateo.io", Version: v, Resource: "moves"}).Namespace("default")
			}
			until := func(what string, ok func() bool) {
				t.Helper()
				for i := 0; i < 150; i++ {
					if ok() {
						return
					}
					time.Sleep(100 * time.Millisecond)
				}
				t.Fatalf("never: %s", what)
			}
			apply := func(v, manager, rest string) (*unstructured.Unstructured, error) {
				body := `{"apiVersion":"composition.krateo.io/` + v + `","kind":"Move","metadata":{"name":"m","namespace":"default"` + rest + `}`
				return at(v).Patch(ctx, "m", types.ApplyPatchType, []byte(body), metav1.PatchOptions{FieldManager: manager})
			}
			const paused = `,"annotations":{"krateo.io/gracefully-paused":"true","krateo.io/gracefully-paused-time":"2026-10-29T23:08:23Z"}}`
			until("both versions are served", func() bool {
				_, err1 := at("v1-0-0").List(ctx, metav1.ListOptions{})
				_, err2 := at("v2-0-0").List(ctx, metav1.ListOptions{})
				return err1 == nil && err2 == nil
			})
			if _, err := apply("v1-0-0", "git", paused+`,"spec":{"a":"1"}`); err != nil {
				t.Fatal(err)
			}
			if _, err := apply("v1-0-0", "someone", `},"spec":{"theirs":"y"}`); err != nil {
				t.Fatal(err)
			}
			if _, err := at("v1-0-0").Patch(ctx, "m", types.MergePatchType, []byte(`{"status":{"seen":"yes"}}`), metav1.PatchOptions{FieldManager: "controller"}, "status"); err != nil {
				t.Fatal(err)
			}
			if c.remove {
				cur, err := crds.Get(ctx, crd.Name, metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				cur.Spec.Versions = cur.Spec.Versions[1:]
				if _, err := crds.Update(ctx, cur, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
				until("the old version is gone", func() bool {
					_, err := at("v1-0-0").Get(ctx, "m", metav1.GetOptions{})
					return err != nil
				})
			}
			change := paused + `,"spec":{"a":"2","added":"z"}`
			if _, err := apply("v2-0-0", "git", change); err == nil || !strings.Contains(err.Error(), c.refusal) {
				t.Fatalf("control: the API server's answer to an apply at the new version: %v, want %q", err, c.refusal)
			}

			h := &handler{kubeconfig: cfg, pluralizer: pluralizer419{}, eventRecorder: *event.NewAPIRecorder(events.NewFakeRecorder(10))}
			observe := func() string {
				t.Helper()
				mg, err := at("v2-0-0").Get(ctx, "m", metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := h.Observe(ctx, mg); err != nil {
					t.Fatal(err)
				}
				after, err := at("v2-0-0").Get(ctx, "m", metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				return after.GetResourceVersion()
			}
			if first, second := observe(), observe(); first != second {
				t.Errorf("the second pass wrote again: %s, then %s", first, second)
			}

			live, err := apply("v2-0-0", "git", change)
			if err != nil {
				t.Fatalf("after the pass: %v", err)
			}
			if want := map[string]any{"a": "2", "added": "z", "theirs": "y"}; !reflect.DeepEqual(live.Object["spec"], want) {
				t.Errorf("spec %v, want %v", live.Object["spec"], want)
			}
			if seen, _, _ := unstructured.NestedString(live.Object, "status", "seen"); seen != "yes" {
				t.Errorf("the status is %v", live.Object["status"])
			}
			// Ownership is unchanged: an apply without the field removes it, for the one and for the other.
			if live, err = apply("v2-0-0", "someone", `},"spec":{}`); err != nil {
				t.Fatal(err)
			}
			if live, err = apply("v2-0-0", "git", paused+`,"spec":{"added":"z"}`); err != nil {
				t.Fatal(err)
			}
			if want := map[string]any{"added": "z"}; !reflect.DeepEqual(live.Object["spec"], want) {
				t.Errorf("after both gave a field up: spec %v, want %v", live.Object["spec"], want)
			}
		})
	}
}
