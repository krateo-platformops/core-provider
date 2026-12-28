package composition

import (
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	helmutils "github.com/krateo-platformops/plumbing/helm/utils"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type mariadbs1098 struct{}

func (mariadbs1098) GVKtoGVR(gvk schema.GroupVersionKind) (schema.GroupVersionResource, error) {
	return schema.GroupVersionResource{Group: gvk.Group, Version: gvk.Version, Resource: "mariadbs"}, nil
}

// values1098 are the values this controller installs the composition with, by the function it uses. The
// spec tries to pass for another composition.
func values1098(t *testing.T, name, namespace string) map[string]any {
	t.Helper()
	v := helmutils.Values{"k": "v", "global": map[string]any{"compositionName": "from-the-spec", "imageRegistry": "r"}}
	mg := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "composition.krateo.io/v1-0-0", "kind": "Mariadb",
		"metadata": map[string]any{"name": name, "namespace": namespace, "uid": "u-1"},
	}}
	if err := v.InjectGlobalValues(mg, mariadbs1098{}, "krateo-system"); err != nil {
		t.Fatal(err)
	}
	return v
}

func without1098(values map[string]any, key string, instead any) map[string]any {
	global := map[string]any{}
	for k, v := range values["global"].(map[string]any) {
		global[k] = v
	}
	delete(global, key)
	if instead != nil {
		global[key] = instead
	}
	return map[string]any{"global": global}
}

// Whose release it is, from the manifest first and from the values second (core-provider#1098).
func TestCandidateFromRelease_TheValuesAreTheSecondSource(t *testing.T) {
	ours := values1098(t, "db", "openstack")
	const unlabelled = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n"
	const ofAnother = unlabelled + "  labels:\n    krateo.io/composition-group: composition.krateo.io\n    krateo.io/composition-resource: postgresqls\n" +
		"    krateo.io/composition-name: db\n    krateo.io/composition-namespace: openstack\n"
	another := compositionIdentity{Group: "composition.krateo.io", Resource: "postgresqls", Name: "db", Namespace: "openstack"}
	elsewhere := mariadb
	elsewhere.Namespace = "elsewhere"

	for name, tc := range map[string]struct {
		manifest string
		values   map[string]any
		want     []compositionIdentity
	}{
		"only hooks":                        {"", ours, []compositionIdentity{mariadb}},
		"only hooks, of another namespace":  {"", values1098(t, "db", "elsewhere"), []compositionIdentity{elsewhere}},
		"objects without labels":            {unlabelled, ours, []compositionIdentity{mariadb}},
		"the manifest names another":        {ofAnother, ours, []compositionIdentity{another}},
		"a manifest that cannot be decoded": {"{{ not: [yaml", ours, nil},
		"no values":                         {"", nil, nil},
		"global is not an object":           {"", map[string]any{"global": "x"}, nil},
		"no group":                          {"", without1098(ours, "compositionGroup", nil), nil},
		"no resource":                       {"", without1098(ours, "compositionResource", nil), nil},
		"no name":                           {"", without1098(ours, "compositionName", nil), nil},
		"no namespace":                      {"", without1098(ours, "compositionNamespace", nil), nil},
		"a name that is not a string":       {"", without1098(ours, "compositionName", int64(1)), nil},
	} {
		got := candidateFromRelease(&helmconfig.Release{Name: "db", Manifest: tc.manifest, Values: tc.values}).Identities
		if len(got) != len(tc.want) || (len(got) == 1 && got[0] != tc.want[0]) {
			t.Errorf("%s: identities %v, want %v", name, got, tc.want)
		}
	}
}

// Two hooks-only releases installed one after the other under one name have the same revision and the
// same, empty manifest. The second is not answered with the first one's owner.
func TestIdentityCache_TellsHooksOnlyReleasesApart(t *testing.T) {
	c := &identityCache{entries: map[identityKey]releaseCandidate{}}
	rel := func(name string) *helmconfig.Release {
		return &helmconfig.Release{Name: "r", Namespace: "openstack", Revision: 1, Values: values1098(t, name, "openstack")}
	}
	if !c.candidate(rel("db")).Owns(mariadb) || !c.candidate(rel("db")).Owns(mariadb) || c.decodes != 1 {
		t.Fatalf("control: ours and read once: decodes=%d", c.decodes)
	}
	if got := c.candidate(rel("another")); got.Owns(mariadb) || len(got.Identities) != 1 {
		t.Fatalf("the release that followed is answered with %v", got.Identities)
	}
}
