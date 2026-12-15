package rbacgrant

import (
	"cmp"
	"maps"
	"slices"

	rbacv1 "k8s.io/api/rbac/v1"
)

// ---- name-scoped derivation (#923, phase 2a) ----
//
// This block is IDENTICAL in go/composition-dynamic-controller/internal/rbacgen/derive.go and
// go/core-provider/internal/tools/rbacgrant/derive.go (the two modules import neither each other nor a
// shared package). Both are pinned to docs/design/rbac-derivation-parity.json by a test that asserts the
// exact rules, so the two writers cannot drift (a drift reads as a shadow-comparison mismatch on every
// scoped composition).
//
// Per (group, resource, namespace) each chart-inspector observation is one of:
//  1. no verbs (an older inspector): legacy, unscoped "*", as before;
//  2. Name != "" and verbs ["*"] (the tracer's named observation): Name joins the named set N and the key
//     needs an unscoped create;
//  3. Name != "" with explicit non-"*" verbs: those verbs, scoped to Name;
//  4. Name == "" (a collection read): unscoped verbs U, as before.
//
// Per key the output is
//   - ONE unscoped ["*"] rule when U or a legacy observation holds "*" (today's behaviour; it absorbs all);
//   - otherwise rule A, unscoped: U plus create when a name needs it (create cannot be name-scoped, the
//     POST carries no name); and rule B, named: resourceNames N with {get, list, watch, update, patch,
//     delete} for case-2 names plus case-3's explicit verbs, minus U.
//
// Verb justification (measured on kind v1.37 through the cdc's real helm path, 0 forbidden calls across
// install, hook, upgrade, steady and drift reconcile, child reads and uninstall): get and patch are the
// three-way-merge lookups and the server-side-apply patch of every pass; delete is uninstall and the
// hook delete policy; list and watch are helm's hook wait (a fieldSelector on metadata.name, which a
// resourceNames rule matches; without them the wait fails with 403 "timed out waiting for the
// condition"); create is install and hooks. update was NOT observed: unmeasured, kept for the
// client-side path (named, so low risk).

type observation struct {
	group, resource, namespace, name string
	verbs                            []string
}

type derivedKey struct{ group, resource, namespace string }

type derivedRule struct {
	key  derivedKey
	rule rbacv1.PolicyRule
}

// namedVerbs are the verbs a case-2 named observation receives, scoped to its name.
var namedVerbs = []string{"get", "list", "watch", "update", "patch", "delete"}

func deriveRules(obs []observation) []derivedRule {
	type acc struct {
		unscoped    map[string]struct{} // U, plus legacy
		named       map[string]struct{} // N
		namedVerbs  map[string]struct{}
		needsCreate bool
	}
	byKey := map[derivedKey]*acc{}
	for _, o := range obs {
		k := derivedKey{o.group, o.resource, o.namespace}
		a, ok := byKey[k]
		if !ok {
			a = &acc{unscoped: map[string]struct{}{}, named: map[string]struct{}{}, namedVerbs: map[string]struct{}{}}
			byKey[k] = a
		}
		switch {
		case len(o.verbs) == 0:
			a.unscoped["*"] = struct{}{}
		case o.name == "":
			for _, v := range o.verbs {
				a.unscoped[v] = struct{}{}
			}
		case slices.Contains(o.verbs, "*"):
			a.named[o.name] = struct{}{}
			a.needsCreate = true
			for _, v := range namedVerbs {
				a.namedVerbs[v] = struct{}{}
			}
		default:
			a.named[o.name] = struct{}{}
			for _, v := range o.verbs {
				if v == "create" {
					a.needsCreate = true // create cannot carry a resourceName
					continue
				}
				a.namedVerbs[v] = struct{}{}
			}
		}
	}
	keys := make([]derivedKey, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(x, y derivedKey) int {
		return cmp.Or(cmp.Compare(x.namespace, y.namespace), cmp.Compare(x.group, y.group), cmp.Compare(x.resource, y.resource))
	})
	var out []derivedRule
	for _, k := range keys {
		a := byKey[k]
		mk := func(names, verbs []string) rbacv1.PolicyRule {
			r := rbacv1.PolicyRule{APIGroups: []string{k.group}, Resources: []string{k.resource}, Verbs: verbs}
			if len(names) > 0 {
				r.ResourceNames = names
			}
			return r
		}
		if _, all := a.unscoped["*"]; all {
			out = append(out, derivedRule{k, mk(nil, []string{"*"})})
			continue
		}
		u := maps.Clone(a.unscoped)
		if a.needsCreate {
			u["create"] = struct{}{}
		}
		if len(u) > 0 {
			out = append(out, derivedRule{k, mk(nil, slices.Sorted(maps.Keys(u)))})
		}
		var nv []string
		for v := range a.namedVerbs {
			if _, inU := a.unscoped[v]; !inU {
				nv = append(nv, v)
			}
		}
		if len(a.named) > 0 && len(nv) > 0 {
			slices.Sort(nv)
			out = append(out, derivedRule{k, mk(slices.Sorted(maps.Keys(a.named)), nv)})
		}
	}
	return out
}
