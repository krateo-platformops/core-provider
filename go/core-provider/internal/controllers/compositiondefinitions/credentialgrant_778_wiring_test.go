package compositiondefinitions

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/events"
)

// #778: every DeployOptions and UndeployOptions this package builds names the definition, so the grant it
// marks (and releases) is identified. Without it deploy marks nothing and revokes nothing marked.
func TestEveryDeployAndUndeployOptionsNamesTheDefinition(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			sel, ok := lit.Type.(*ast.SelectorExpr)
			if !ok || (sel.Sel.Name != "DeployOptions" && sel.Sel.Name != "UndeployOptions") {
				return true
			}
			seen[sel.Sel.Name]++
			for _, el := range lit.Elts {
				if kv, ok := el.(*ast.KeyValueExpr); ok {
					if id, ok := kv.Key.(*ast.Ident); ok && id.Name == "DefinitionName" {
						return true
					}
				}
			}
			t.Errorf("%s: a deploy.%s literal does not set DefinitionName", f, sel.Sel.Name)
			return true
		})
	}
	if seen["DeployOptions"] < 3 || seen["UndeployOptions"] < 3 {
		t.Fatalf("control: found %v literals, the guard is not reading the code (3 Deploy and 3 Undeploy at the time of writing; Delete's two calls share deleteUndeployOptions since #885 b)", seen)
	}
}

// The sibling answer is asked about the Secret the DROPPED grant was for, which the asking definition's spec
// no longer names: a sibling naming it still needs the grant.
func TestCredentialGrantNeededElsewhereAnswersForTheNamedSecret(t *testing.T) {
	gvk := schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v1-0-0", Kind: "FireworksApp"}
	secretGVR := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	mk := func(ns, name string, withPull bool) compositiondefinitionsv1alpha1.CompositionDefinition {
		cd := ownerCD(ns, name, 0)
		cd.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: "oci://example/fw", Version: "1.0.0"}
		if withPull {
			cd.Spec.Chart.Credentials = &compositiondefinitionsv1alpha1.Credentials{
				PullSecretRef: &compositiondefinitionsv1alpha1.PullSecretReference{Namespace: "creds", Name: "ghcr-pull"}}
		}
		return cd
	}
	self := mk("tenant-a", "fw", false) // dropped its credential
	sibling := mk("tenant-b", "fw", true)
	objs := []runtime.Object{&unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]any{"namespace": "creds", "name": "ghcr-pull", "annotations": map[string]any{pullsecret.AllowedNamespacesAnnotation: "tenant-b"}}}}}
	for _, cd := range []compositiondefinitionsv1alpha1.CompositionDefinition{self, sibling} {
		u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&cd)
		if err != nil {
			t.Fatal(err)
		}
		o := &unstructured.Unstructured{Object: u}
		o.SetGroupVersionKind(schema.GroupVersionKind{Group: compositionDefinitionsGVR.Group, Version: compositionDefinitionsGVR.Version, Kind: "CompositionDefinition"})
		objs = append(objs, o)
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		compositionDefinitionsGVR: "CompositionDefinitionList", secretGVR: "SecretList"}, objs...)
	needed := (&external{mgmtDynamic: dyn}).credentialGrantNeededElsewhere(&self, gvk)
	if got, err := needed(context.Background(), "creds", "ghcr-pull"); err != nil || !got {
		t.Fatalf("a sibling naming the dropped Secret was not counted as needing it (got=%v err=%v)", got, err)
	}
	if got, err := needed(context.Background(), "creds", "another"); err != nil || got {
		t.Fatalf("control: a Secret no sibling names was counted as needed (got=%v err=%v)", got, err)
	}
}

// A deferred cleanup is a Warning Event on the definition, with its own reason (not a condition reason).
func TestCredentialGrantCleanupDeferredEmitsAWarningEvent(t *testing.T) {
	cr := ownerCD("tenant-a", "fw", 0)
	rec := events.NewFakeRecorder(4)
	(&external{rec: rec}).credentialGrantCleanupDeferred(&cr)("listing the Roles marked for this definition", errors.New("apiserver unavailable"))
	if len(rec.Events) != 1 {
		t.Fatalf("got %d events, want 1", len(rec.Events))
	}
	got := <-rec.Events
	for _, want := range []string{"Warning", "CredentialGrantCleanupDeferred", "listing the Roles marked for this definition", "apiserver unavailable"} {
		if !strings.Contains(got, want) {
			t.Errorf("the event %q does not contain %q", got, want)
		}
	}
	(&external{}).credentialGrantCleanupDeferred(&cr)("x", errors.New("y")) // no recorder: no panic
}
