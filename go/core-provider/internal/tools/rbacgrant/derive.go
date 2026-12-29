package rbacgrant

import (
	"cmp"
	"maps"
	"slices"
	"strings"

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
//  2. Name != "" and verbs ["*"] (the tracer's named observation): {get, list, watch, update, patch,
//     delete}, scoped to Name, and the key needs an unscoped create;
//  3. Name != "" with explicit non-"*" verbs: those verbs, scoped to Name;
//  4. Name == "" (a collection read): unscoped verbs U, as before.
//
// Per key the output is
//   - ONE unscoped ["*"] rule when U or a legacy observation holds "*" (today's behaviour; it absorbs all);
//   - otherwise rule A, unscoped: U plus create when a name needs it (create cannot be name-scoped, the
//     POST carries no name); and rules B, named: each name has the union of the verbs of its own
//     observations, minus U. Names with the same verbs share one rule, so there is one rule per verb
//     set, in the order of the sorted verbs.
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
		unscoped    map[string]struct{}            // U, plus legacy
		named       map[string]map[string]struct{} // name -> its verbs
		needsCreate bool
	}
	byKey := map[derivedKey]*acc{}
	for _, o := range obs {
		k := derivedKey{o.group, o.resource, o.namespace}
		a, ok := byKey[k]
		if !ok {
			a = &acc{unscoped: map[string]struct{}{}, named: map[string]map[string]struct{}{}}
			byKey[k] = a
		}
		if o.name != "" && a.named[o.name] == nil {
			a.named[o.name] = map[string]struct{}{}
		}
		switch {
		case len(o.verbs) == 0:
			a.unscoped["*"] = struct{}{}
		case o.name == "":
			for _, v := range o.verbs {
				a.unscoped[v] = struct{}{}
			}
		case slices.Contains(o.verbs, "*"):
			a.needsCreate = true
			for _, v := range namedVerbs {
				a.named[o.name][v] = struct{}{}
			}
		default:
			for _, v := range o.verbs {
				if v == "create" {
					a.needsCreate = true // create cannot carry a resourceName
					continue
				}
				a.named[o.name][v] = struct{}{}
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
		byVerbs := map[string][]string{} // sorted verbs, joined -> the names that have exactly these
		for _, name := range slices.Sorted(maps.Keys(a.named)) {
			var nv []string
			for _, v := range slices.Sorted(maps.Keys(a.named[name])) {
				if _, inU := a.unscoped[v]; !inU {
					nv = append(nv, v)
				}
			}
			if len(nv) > 0 {
				set := strings.Join(nv, ",")
				byVerbs[set] = append(byVerbs[set], name)
			}
		}
		for _, set := range slices.Sorted(maps.Keys(byVerbs)) {
			out = append(out, derivedRule{k, mk(byVerbs[set], strings.Split(set, ","))})
		}
	}
	return out
}
