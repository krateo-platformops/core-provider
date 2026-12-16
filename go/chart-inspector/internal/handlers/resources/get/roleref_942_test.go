package resources

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/krateo-platformops/chart-inspector/internal/handlers/resources"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
)

// #942: the granter needs each binding's roleRef, which only the rendered manifest holds.
const bindingsManifest = `
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: to-role
  namespace: demo
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: some-role
subjects: []
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: to-clusterrole
  namespace: demo
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: some-clusterrole
subjects: []
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: cluster-wide
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: wide-clusterrole
subjects: []
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: plain
  namespace: demo
data:
  roleRef: nope
`

func TestRoleRefIsReportedForBindingsOnly(t *testing.T) {
	rendered, err := renderedObjects(bindingsManifest, "demo", fakePluralizer{})
	if err != nil {
		t.Fatal(err)
	}
	const g = "rbac.authorization.k8s.io"
	observed := []resources.Resource{
		{Group: g, Resource: "rolebindings", Namespace: "demo", Name: "to-role", Verbs: []string{"*"}},
		{Group: g, Resource: "rolebindings", Namespace: "demo", Name: "to-clusterrole", Verbs: []string{"*"}},
		{Group: g, Resource: "clusterrolebindings", Namespace: "", Name: "cluster-wide", Verbs: []string{"*"}},
		{Group: "", Resource: "configmaps", Namespace: "demo", Name: "plain", Verbs: []string{"*"}},
		// observed but not rendered (a lookup): nothing is known about it
		{Group: g, Resource: "rolebindings", Namespace: "demo", Name: "looked-up", Verbs: []string{"get"}},
	}
	attachRoleRefs(observed, rendered)
	want := []*resources.RoleRef{
		{APIGroup: g, Kind: "Role", Name: "some-role"},
		{APIGroup: g, Kind: "ClusterRole", Name: "some-clusterrole"},
		{APIGroup: g, Kind: "ClusterRole", Name: "wide-clusterrole"},
		nil, nil,
	}
	for i, r := range observed {
		if !reflect.DeepEqual(r.RoleRef, want[i]) {
			t.Errorf("%s/%s: roleRef %+v, want %+v", r.Resource, r.Name, r.RoleRef, want[i])
		}
	}
}

// A non-binding carries no roleRef key at all in the JSON, and a binding carries kind and name.
func TestRoleRefJSONShapeIsAdditive(t *testing.T) {
	b, _ := json.Marshal(resources.Resource{Resource: "configmaps", Name: "x"})
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if _, ok := m["roleRef"]; ok {
		t.Errorf("a non-binding serialized a roleRef: %s", b)
	}
	b, _ = json.Marshal(resources.Resource{Resource: "rolebindings", RoleRef: &resources.RoleRef{APIGroup: "g", Kind: "Role", Name: "n"}})
	if string(b) == "" || !reflect.DeepEqual(func() any { _ = json.Unmarshal(b, &m); return m["roleRef"] }(),
		map[string]any{"apiGroup": "g", "kind": "Role", "name": "n"}) {
		t.Errorf("roleRef shape: %s", b)
	}
}

// An incomplete roleRef is unknown, not a guess.
func TestIncompleteRoleRefIsUnknown(t *testing.T) {
	m := `
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: b, namespace: demo}
roleRef: {kind: Role}
`
	rendered, _ := renderedObjects(m, "demo", fakePluralizer{})
	obs := []resources.Resource{{Group: "rbac.authorization.k8s.io", Resource: "rolebindings", Namespace: "demo", Name: "b"}}
	attachRoleRefs(obs, rendered)
	if obs[0].RoleRef != nil {
		t.Errorf("roleRef %+v for a roleRef without a name", obs[0].RoleRef)
	}
}

// A binding rendered by a lifecycle hook carries its roleRef too.
func TestHookBindingCarriesRoleRef(t *testing.T) {
	res, _, _ := hookObjects([]helmconfig.Hook{{Name: "h", Kind: "RoleBinding", Path: "t.yaml", Events: []string{"pre-delete"},
		Manifest: hookBinding}}, "demo", fakePluralizer{})
	if len(res) == 0 || res[0].RoleRef == nil || res[0].RoleRef.Name != "some-role" {
		t.Fatalf("hook binding resources %+v", res)
	}
}

const hookBinding = `
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: hb, namespace: demo}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: some-role}
`
