package auditrec

import (
	"context"
	"reflect"
	"testing"

	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/audit/audittest"
	"github.com/krateo-platformops/plumbing/kubeutil/objectclient"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A record of a write to a role says which permissions it gave and took. Where that is not known the record names the
// gap; it never reads as "nothing changed".
func TestRoleRules(t *testing.T) {
	type l = []string
	get, list := role("u1", "10", "get"), role("u1", "11", "list")
	named := func(n string) *unstructured.Unstructured {
		u := role("u1", "10", "get")
		_ = unstructured.SetNestedStringSlice(u.Object["rules"].([]any)[0].(map[string]any), []string{n}, "resourceNames")
		return u
	}
	owned := role("u1", "11", "get")
	owned.SetLabels(map[string]string{audit.AuthorizationLabels()[0]: "x"})
	binding := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "RoleBinding"}}
	apply := func(op objectclient.ApplyOp, before, after *unstructured.Unstructured, err error) func(*Recorder) {
		return func(r *Recorder) {
			r.Apply(context.Background(), ActionRBACApply, roleT, objectclient.ApplyResult{Op: op, Before: before, After: after}, err, cause)
		}
	}
	del := func(before *unstructured.Unstructured, err error) func(*Recorder) {
		return func(r *Recorder) {
			r.Delete(context.Background(), ActionRBACDelete, roleT, objectclient.UninstallResult{Op: objectclient.UninstallDeleted, Before: before}, err, cause)
		}
	}
	for name, c := range map[string]struct {
		do             func(*Recorder)
		added, removed l // both nil: not known
		names          bool
	}{
		"created":              {apply(objectclient.ApplyCreated, nil, get, nil), l{"get /secrets"}, l{}, false},
		"changed":              {apply(objectclient.ApplyUpdated, get, list, nil), l{"list /secrets"}, l{"get /secrets"}, false},
		"only a label":         {apply(objectclient.ApplyUpdated, get, owned, nil), l{}, l{}, false},
		"deleted":              {del(get, nil), l{}, l{"get /secrets"}, false},
		"refused":              {apply(objectclient.ApplyUpdated, get, nil, forbidden), nil, nil, false},
		"a refused delete":     {del(get, forbidden), nil, nil, false},
		"changed, old unknown": {apply(objectclient.ApplyUpdated, nil, list, nil), nil, nil, false},
		"another name":         {apply(objectclient.ApplyUpdated, named("a"), named("b"), nil), l{}, l{}, true},
		"deleted, not read":    {del(nil, nil), nil, nil, false},
		"not a role":           {apply(objectclient.ApplyCreated, nil, binding, nil), nil, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			c.do(h.r)
			r := h.rec.Only(t)
			for key, want := range map[string]l{audit.KeyAccessRulesAdded: c.added, audit.KeyAccessRulesRemoved: c.removed} {
				v, has := val(r, key)
				if has != (want != nil) || has && !(len(want) == 0 && len(v.AsStringSlice()) == 0) && !reflect.DeepEqual(v.AsStringSlice(), want) {
					t.Errorf("%s = %v (present %v), want %v", key, v.AsStringSlice(), has, want)
				}
			}
			if v, has := val(r, audit.KeyAccessBasis); has != (c.added != nil) || has && v.AsString() != "result" {
				t.Errorf("basis = %q, present %v", v.AsString(), has)
			}
			if _, has := val(r, audit.KeyAccessRuleNamesChanged); has != c.names {
				t.Errorf("rule_names_changed present: %v, want %v", has, c.names)
			}
			if c.added != nil {
				audittest.AssertConformant(t, audit.WriterController, r)
			}
		})
	}
}
