package generation

import (
	"sort"
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"
)

// plumbing#252. crdgen used to write the zero value of CustomResourceDefinition.Status into every
// manifest (acceptedNames/conditions/storedVersions), a block that belongs to the apiserver. The
// manifest core-provider generates through its real path (generateCRD, whose bytes GenerateCRD then
// decodes into a typed CRD, where the old block decoded to the zero Status and so hid the
// difference) must carry no top-level `status` key.
func TestGeneratedManifestHasNoTopLevelStatus(t *testing.T) {
	gvk := schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v9-9-9", Kind: "NoStatusProbe"}
	spec := []byte(`{"type":"object","properties":{"a":{"type":"string"}}}`)

	res, fresh, err := generateCRD(spec, nil, gvk, false)
	if err != nil {
		t.Fatal(err)
	}
	if !fresh {
		t.Fatal("setup: the render was a cache hit, so this test would not read crdgen's own output")
	}
	var top map[string]interface{}
	if err := yaml.Unmarshal(res.manifest, &top); err != nil {
		t.Fatalf("the manifest is not YAML: %v", err)
	}
	keys := make([]string, 0, len(top))
	for k := range top {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	// Control: the document is a CRD, so the absence below is not an empty parse.
	for _, want := range []string{"apiVersion", "kind", "metadata", "spec"} {
		if _, ok := top[want]; !ok {
			t.Fatalf("setup: top-level keys %v lack %q, so the manifest was not parsed as a CRD", keys, want)
		}
	}
	if _, ok := top["status"]; ok {
		t.Errorf("the generated manifest carries a top-level `status`; keys: %v", keys)
	}
}
