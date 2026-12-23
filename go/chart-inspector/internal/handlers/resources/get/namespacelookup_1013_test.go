package resources

import (
	"strings"
	"testing"

	"github.com/krateo-platformops/chart-inspector/internal/handlers/resources"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// core-provider#1013. The composition controller creates (and labels for Helm) a Namespace only when
// chart-inspector reports the observation with the verbs that create it. This pins what chart-inspector
// answers for the three ways a Namespace shows up, so that rule rests on a real answer:
//
//   - the chart RENDERS it (manifest): the tracer's superset survives, "*";
//   - the chart renders it as a hook (not in the manifest): the superset survives, "*";
//   - the chart only LOOKS IT UP: get, list, watch. A chart that puts objects INTO a Namespace it does
//     not render reports those objects (in that namespace), never the Namespace itself, so nothing
//     that relied on the controller creating it is reported as a Namespace observation.

type clusterScopedNamespaces struct{}

func (clusterScopedNamespaces) Namespaced(gvk schema.GroupVersionKind) (bool, error) {
	return gvk.Kind != "Namespace", nil
}

const nsManifest = `
apiVersion: v1
kind: Namespace
metadata:
  name: rendered-ns
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: cm
  namespace: not-rendered-ns
`

func TestNamespaceVerbs_RenderedLookedUpAndHook(t *testing.T) {
	rendered, err := renderedObjects(nsManifest, "demo", fakePluralizer{})
	if err != nil {
		t.Fatal(err)
	}
	hookNS := []helmconfig.Hook{{
		Name: "ns-hook", Kind: "Namespace", Path: "templates/ns-hook.yaml", Events: []string{"pre-install"},
		Manifest: "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: hook-ns\n",
	}}
	hookRes, hookKeys, _, _ := hookObjects(hookNS, "demo", fakePluralizer{}, clusterScopedNamespaces{})
	for _, k := range hookKeys {
		rendered.owned[k] = struct{}{}
	}

	observed := append([]resources.Resource{
		named("", "namespaces", "", "rendered-ns", "*"),
		named("", "namespaces", "", "looked-up-ns", "*"),
		// the chart puts an object INTO a Namespace it does not render: the object is reported, in
		// that namespace; the Namespace is not.
		named("", "configmaps", "not-rendered-ns", "cm", "*"),
	}, hookRes...)

	got, _ := narrowLookupVerbs(observed, rendered)
	verbs := map[string]string{}
	for _, r := range got {
		if r.Resource == "namespaces" {
			verbs[r.Name] = strings.Join(r.Verbs, ",")
		}
	}
	for name, want := range map[string]string{"rendered-ns": "*", "hook-ns": "*", "looked-up-ns": "get,list,watch"} {
		if verbs[name] != want {
			t.Errorf("Namespace %s: verbs %q, want %q", name, verbs[name], want)
		}
	}
	if _, ok := verbs["not-rendered-ns"]; ok {
		t.Errorf("an object placed into a Namespace the chart does not render was reported as an observation of the Namespace itself")
	}
}

// No evidence is not evidence of a lookup: with nothing parsed from the manifest, nothing is narrowed,
// so a Namespace keeps "*" and the controller still creates it, as before.
func TestNamespaceVerbs_NoManifestEvidenceKeepsTheSuperset(t *testing.T) {
	got, narrowed := narrowLookupVerbs([]resources.Resource{named("", "namespaces", "", "x", "*")}, renderedSet{})
	if narrowed != 0 || strings.Join(got[0].Verbs, ",") != "*" {
		t.Fatalf("narrowed=%d verbs=%v", narrowed, got[0].Verbs)
	}
}
