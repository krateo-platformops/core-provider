package rbacgrant

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"
)

// Grant is the rule set the composition-dynamic-controller writes for one composition today: one
// ClusterRole's rules and, per namespace, one Role's rules. It is the cdc's rbacgen.Generate
// derivation (go/composition-dynamic-controller/internal/rbacgen), without the objects, which shadow
// mode never creates. The derivation is duplicated (derive.go in each module) and pinned by one table.
type Grant struct {
	Cluster    []rbacv1.PolicyRule
	Namespaced map[string][]rbacv1.PolicyRule
}

// Compute derives the rules for chart-inspector's resources exactly as the cdc does, by the same
// derivation (derive.go, #923): per (group, resource, namespace) one unscoped rule for collection reads
// and for create, plus resourceNames-scoped rules for named observations, one per verb set; an older inspector that
// sends no verbs, or a collection read carrying "*", keeps today's single unscoped ["*"] rule. Rules are
// sorted; comparison does not depend on order. The parity of the two writers is pinned by
// TestDerivationMatchesTheParityTable and the cdc's twin of it, over docs/design/rbac-derivation-parity.json.
func Compute(resources []Resource) Grant {
	obs := make([]observation, 0, len(resources))
	for _, r := range resources {
		obs = append(obs, observation{group: r.Group, resource: r.Resource, namespace: r.Namespace, name: r.Name, verbs: r.Verbs})
	}
	g := Grant{Namespaced: map[string][]rbacv1.PolicyRule{}}
	for _, d := range deriveRules(obs) {
		if d.key.namespace == "" {
			g.Cluster = append(g.Cluster, d.rule)
			continue
		}
		g.Namespaced[d.key.namespace] = append(g.Namespaced[d.key.namespace], d.rule)
	}
	return g
}

// The two API groups whose wildcard the clamp refuses: the RBAC kinds themselves and the composition
// Kinds. They are the groups the ValidatingAdmissionPolicy of #813 clause 2 names.
const (
	GroupRBAC        = "rbac.authorization.k8s.io"
	GroupComposition = "composition.krateo.io"
)

// Exceptions is the approved exception list: the SAME entries as the chart value
// cdcRBACPolicy.exceptions that the ValidatingAdmissionPolicy renders. Each is
// "<Kind>/<namespace>/<name>/<release>" (Role, ClusterRole; namespace empty for a ClusterRole), the
// release being the helm release that renders the object. For a granter-written object the name is
// "<release>-krateo-rbac" and the release is the composition's release name, so an exception is that
// one object of that one release and not a general allowance.
type Exceptions map[string]struct{}

// ParseExceptions reads the JSON array the chart renders into CORE_PROVIDER_RBAC_GRANTER_EXCEPTIONS.
// Empty input is no exceptions. Anything that is not a JSON array of strings is an error: a malformed
// list must not be read as an empty one by a process that would then refuse, nor as a wildcard.
func ParseExceptions(raw string) (Exceptions, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return Exceptions{}, nil
	}
	var list []string
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, fmt.Errorf("the rbac granter exceptions are not a JSON array of strings: %w", err)
	}
	out := make(Exceptions, len(list))
	for _, e := range list {
		out[e] = struct{}{}
	}
	return out, nil
}

// Admits reports whether the exact object of the exact release is excepted.
func (e Exceptions) Admits(kind, namespace, name, release string) bool {
	_, ok := e[kind+"/"+namespace+"/"+name+"/"+release]
	return ok
}

// The RBAC verbs an exception grants (#942).
const (
	VerbEscalate = "escalate"
	VerbBind     = "bind"
)

// Grant returns what the approved exceptions of release add to the composition controller's grant (#942).
// An object on the list is approved for BOTH readers: the admission policy lets the object through, and
// this makes the controller able to write it. Name scoped to exactly the excepted object and nothing else:
//
//   - a Role on the list gives `escalate` on that one Role, in the controller's Role of its namespace;
//   - a ClusterRole on the list gives `escalate` on that one ClusterRole, in the controller's ClusterRole;
//   - a RoleBinding or ClusterRoleBinding on the list gives `bind` on the role its roleRef names (below).
//
// The permissions a role CONTAINS are never granted: that is the point of the rule (the contained
// rules can be far wider than the controller needs, and a role whose rules another identity computes
// holds more than the controller does). Entries of another release, of another kind and malformed
// entries add nothing.
//
// BINDINGS. The apiserver refuses to create or update a binding to a role whose rules the writer does
// not hold, unless the writer holds `bind` on that role. Kubernetes' BindingAuthorized
// (pkg/registry/rbac/escalation_check.go) asks for verb bind, group = roleRef.apiGroup, resource
// clusterroles (roleRef ClusterRole) or roles (roleRef Role), name = roleRef.name, and the namespace of
// the BINDING, empty for a ClusterRoleBinding. So the rule is placed in the scope that namespace selects:
//
//   - ClusterRoleBinding to a ClusterRole: `bind` on clusterroles in the controller's ClusterRole;
//   - RoleBinding to a Role: `bind` on roles in the controller's Role of the binding's namespace;
//   - RoleBinding to a ClusterRole: `bind` on clusterroles in the controller's Role of the binding's
//     namespace (the check carries the binding's namespace, not the role's, which has none).
//
// The roleRef is data the granter cannot see by itself: it comes from chart-inspector's answer
// (Resource.RoleRef), from the entry of that exact binding. A binding with no roleRef there (an older
// inspector), one whose roleRef is not a Role or ClusterRole of the rbac group, and one whose entries
// disagree about the roleRef get nothing: the granter does not guess.
//
// Where it is written: NOT into the shared <release>-krateo-rbac objects, and not in derive.go. Both
// writers keep one provenance claim per composition on those objects (#814), and at settle a single-owner
// object's rules become exactly the settling writer's set. The cdc's derivation has no escalate or bind
// rule, so a rule added there by the granter would be removed by the cdc and added back, every pass. The
// grant is returned as a Grant of its own and written to objects only the granter writes
// (ExceptionsObjectName, exceptionsobjects.go), exactly, one rule list per scope. Escalate rules come before
// bind rules within a scope, so the order is deterministic.
func (e Exceptions) Grant(release string, resources []Resource) Grant {
	// scope key: "" is the controller's ClusterRole, a namespace is its Role there. resource -> names.
	type scopeRules map[string]map[string]map[string]struct{}
	add := func(m scopeRules, scope, resource, name string) {
		if m[scope] == nil {
			m[scope] = map[string]map[string]struct{}{}
		}
		if m[scope][resource] == nil {
			m[scope][resource] = map[string]struct{}{}
		}
		m[scope][resource][name] = struct{}{}
	}
	escalate, bind := scopeRules{}, scopeRules{}
	for entry := range e {
		parts := strings.Split(entry, "/")
		if len(parts) != 4 || parts[3] != release || parts[2] == "" {
			continue
		}
		kind, ns, name := parts[0], parts[1], parts[2]
		switch {
		case kind == "ClusterRole" && ns == "":
			add(escalate, "", "clusterroles", name)
		case kind == "Role" && ns != "":
			add(escalate, ns, "roles", name)
		case kind == "ClusterRoleBinding" && ns == "":
			if ref := roleRefOf(resources, "clusterrolebindings", "", name); ref != nil && ref.Kind == "ClusterRole" {
				add(bind, "", "clusterroles", ref.Name)
			}
		case kind == "RoleBinding" && ns != "":
			if ref := roleRefOf(resources, "rolebindings", ns, name); ref != nil {
				add(bind, ns, map[string]string{"ClusterRole": "clusterroles", "Role": "roles"}[ref.Kind], ref.Name)
			}
		}
	}
	g := Grant{Namespaced: map[string][]rbacv1.PolicyRule{}}
	build := func(m scopeRules, verb string) {
		for scope, byResource := range m {
			for _, resource := range slices.Sorted(maps.Keys(byResource)) {
				r := rbacv1.PolicyRule{APIGroups: []string{GroupRBAC}, Resources: []string{resource},
					ResourceNames: slices.Sorted(maps.Keys(byResource[resource])), Verbs: []string{verb}}
				if scope == "" {
					g.Cluster = append(g.Cluster, r)
				} else {
					g.Namespaced[scope] = append(g.Namespaced[scope], r)
				}
			}
		}
	}
	build(escalate, VerbEscalate)
	build(bind, VerbBind)
	// Deterministic order: escalate before bind, then by resource (built in sorted order per scope).
	return g
}

// roleRefOf returns the roleRef the inspector reported for the one binding (group rbac, resource,
// namespace, name), or nil when no entry carries one, the entries disagree, or it is not a Role or
// ClusterRole of the rbac group.
func roleRefOf(resources []Resource, resource, namespace, name string) *RoleRef {
	var found *RoleRef
	for _, r := range resources {
		if r.Group != GroupRBAC || r.Resource != resource || r.Namespace != namespace || r.Name != name || r.RoleRef == nil {
			continue
		}
		if found != nil && *found != *r.RoleRef {
			return nil
		}
		ref := *r.RoleRef
		found = &ref
	}
	if found == nil || found.Name == "" || (found.APIGroup != "" && found.APIGroup != GroupRBAC) {
		return nil
	}
	if found.Kind != "Role" && found.Kind != "ClusterRole" {
		return nil
	}
	return found
}

// Empty reports whether g holds no rule at all, cluster or namespaced.
func (g Grant) Empty() bool {
	if len(g.Cluster) > 0 {
		return false
	}
	for _, rules := range g.Namespaced {
		if len(rules) > 0 {
			return false
		}
	}
	return true
}

// Verdict is the clamp's answer for one composition.
type Verdict string

const (
	// VerdictAllowed: no rule carries a wildcard on the rbac or composition groups.
	VerdictAllowed Verdict = "allowed"
	// VerdictExcepted: there are such rules and every one is on an object the exception list names.
	VerdictExcepted Verdict = "excepted"
	// VerdictRefused: at least one such rule is not excepted. The granter would write GrantRefused.
	VerdictRefused Verdict = "refused"
)

// Refusal is one rule the clamp would refuse, with the object it would have been written on.
type Refusal struct {
	Kind      string // ClusterRole or Role
	Namespace string // empty for a ClusterRole
	Name      string
	Release   string
	Rule      rbacv1.PolicyRule
	Excepted  bool
}

func (r Refusal) String() string {
	return fmt.Sprintf("%s/%s/%s/%s: %s", r.Kind, r.Namespace, r.Name, r.Release, ruleString(r.Rule))
}

// wildcardOnGuardedGroup is clause 2 of the policy: a `*` in resources or verbs on the rbac or
// composition groups. A `*` apiGroups rule is the policy's clause 3 and not the clamp's; the tracer
// never emits one.
func wildcardOnGuardedGroup(r rbacv1.PolicyRule) bool {
	if !slices.ContainsFunc(r.APIGroups, func(g string) bool { return g == GroupRBAC || g == GroupComposition }) {
		return false
	}
	return slices.Contains(r.Resources, "*") || slices.Contains(r.Verbs, "*")
}

// Clamp refuses, for release, every rule of g that carries a wildcard on the rbac or composition
// groups unless that exact object of that release is on the exception list. The returned verdict is
// refused when any refusal is not excepted; refusals lists every offending rule, excepted or not.
func Clamp(g Grant, release string, ex Exceptions) (Verdict, []Refusal) {
	name := ObjectName(release)
	var refusals []Refusal
	add := func(kind, ns string, rules []rbacv1.PolicyRule) {
		for _, r := range rules {
			if wildcardOnGuardedGroup(r) {
				refusals = append(refusals, Refusal{Kind: kind, Namespace: ns, Name: name, Release: release, Rule: r,
					Excepted: ex.Admits(kind, ns, name, release)})
			}
		}
	}
	add("ClusterRole", "", g.Cluster)
	for _, ns := range sortedKeys(g.Namespaced) {
		add("Role", ns, g.Namespaced[ns])
	}
	verdict := VerdictAllowed
	for _, r := range refusals {
		if !r.Excepted {
			return VerdictRefused, refusals
		}
		verdict = VerdictExcepted
	}
	return verdict, refusals
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// DigestInputs are the inputs the granter's digest is taken over: what the composition-dynamic-
// controller can compute for itself (the identity and generations of the composition and its
// definition, the release, the chart), so a reader can compare its own digest to the marker's without
// asking the granter. The ORDER of the fields, their encoding and the hash are defined on the contract
// page (docs/design/rbac-grant-contract.md, "The digest"), with golden vectors, and
// TestDigestMatchesTheDocumentsVectors computes them from that page.
//
// A change of the composition's values bumps its generation, so it changes the digest and forces a
// regrant before an upgrade proceeds. That is intended: the rules a chart renders can depend on values.
type DigestInputs struct {
	CompositionUID        string
	CompositionGeneration int64
	ReleaseName           string
	DefinitionUID         string
	DefinitionGeneration  int64
	ChartURL              string
	ChartVersion          string
	// ChartDigest is spec.chart.digest; "" when the field is unset (it is optional).
	ChartDigest string
}

// Digest is the lowercase hexadecimal SHA-256 of the canonical preimage: one line "<name>=<value>\n" per
// input, in the declared order, integers in decimal, an absent optional input as an empty value (its
// line is still present).
func Digest(in DigestInputs) string {
	pre := "compositionUID=" + in.CompositionUID + "\n" +
		"compositionGeneration=" + strconv.FormatInt(in.CompositionGeneration, 10) + "\n" +
		"releaseName=" + in.ReleaseName + "\n" +
		"definitionUID=" + in.DefinitionUID + "\n" +
		"definitionGeneration=" + strconv.FormatInt(in.DefinitionGeneration, 10) + "\n" +
		"chartURL=" + in.ChartURL + "\n" +
		"chartVersion=" + in.ChartVersion + "\n" +
		"chartDigest=" + in.ChartDigest + "\n"
	sum := sha256.Sum256([]byte(pre))
	return hex.EncodeToString(sum[:])
}

// ruleString is a rule in a stable, readable form for logs.
func ruleString(r rbacv1.PolicyRule) string {
	return fmt.Sprintf("apiGroups=%v resources=%v verbs=%v", r.APIGroups, r.Resources, r.Verbs)
}

// Scope is one RBAC object the comparison looks at.
type Scope struct {
	Kind      string // ClusterRole or Role
	Namespace string
}

func (s Scope) String() string {
	if s.Kind == "ClusterRole" {
		return "ClusterRole"
	}
	return "Role/" + s.Namespace
}

// ScopeDiff is the comparison of one object's rules, as sets of (apiGroup, resource, verb) atoms.
type ScopeDiff struct {
	Scope Scope
	// Found is whether the live object exists. A missing one is all MissingInLive.
	Found bool
	// MissingInLive are atoms the granter would grant and the live object does not hold.
	MissingInLive []string
	// ExtraInLive are atoms the live object holds and the granter would not grant.
	ExtraInLive []string
}

// Match reports whether the live object holds exactly the computed atoms.
func (d ScopeDiff) Match() bool {
	return d.Found && len(d.MissingInLive) == 0 && len(d.ExtraInLive) == 0
}

// Diff is the comparison across the ClusterRole and every Role of one release.
type Diff struct {
	Scopes []ScopeDiff
}

// Missing and Extra count atoms across all scopes.
func (d Diff) Missing() (n int) {
	for _, s := range d.Scopes {
		n += len(s.MissingInLive)
	}
	return n
}
func (d Diff) Extra() (n int) {
	for _, s := range d.Scopes {
		n += len(s.ExtraInLive)
	}
	return n
}

// Class is the one word the metric and the log carry: match, missing, extra, or missing_extra.
//
// A live object that does not exist counts as missing even when it would hold no rules: the
// <release>-krateo-rbac ClusterRole is the object the marker will live on, and the cdc always creates it.
func (d Diff) Class() string {
	absent := false
	for _, s := range d.Scopes {
		absent = absent || !s.Found
	}
	switch m, e := d.Missing() > 0 || absent, d.Extra() > 0; {
	case m && e:
		return "missing_extra"
	case m:
		return "missing"
	case e:
		return "extra"
	}
	return "match"
}

// Live is what the cluster holds under "<release>-krateo-rbac": the ClusterRole's rules (nil with
// ClusterRoleFound false when absent) and each namespace's Role rules.
type Live struct {
	ClusterRoleFound bool
	ClusterRole      []rbacv1.PolicyRule
	Roles            map[string][]rbacv1.PolicyRule

	// Self is the owner UID the comparison is made for, and the annotations are the objects' (#814): a live
	// rule that ANOTHER owner's provenance claims and this owner's does not is that owner's, not an extra of
	// this grant, so it is left out of ExtraInLive. Empty Self (or no provenance) changes nothing.
	Self                   string
	ClusterRoleAnnotations map[string]string
	RoleAnnotations        map[string]map[string]string
}

// Compare compares the computed grant with the live objects, rules as SETS of atoms: the order of
// rules, the grouping of several resources or verbs into one rule, and a duplicated rule do not
// matter, and a wildcard is a literal ("*" does not subsume "get": a role holding "*" where the
// granter would grant [get list] reports both as missing and "*" as extra, which is the signal that the
// two writers disagree about the verbs). It reads nothing and writes nothing.
func Compare(want Grant, live Live) Diff {
	var d Diff
	d.Scopes = append(d.Scopes, diffScope(Scope{Kind: "ClusterRole"}, live.ClusterRoleFound, want.Cluster, live.ClusterRole, live.Self, live.ClusterRoleAnnotations))
	seen := map[string]bool{}
	for _, ns := range sortedKeys(want.Namespaced) {
		seen[ns] = true
		liveRules, found := live.Roles[ns]
		d.Scopes = append(d.Scopes, diffScope(Scope{Kind: "Role", Namespace: ns}, found, want.Namespaced[ns], liveRules, live.Self, live.RoleAnnotations[ns]))
	}
	// A live Role in a namespace the granter would not grant anything in: all of it is extra.
	for _, ns := range sortedKeys(live.Roles) {
		if !seen[ns] {
			d.Scopes = append(d.Scopes, diffScope(Scope{Kind: "Role", Namespace: ns}, true, nil, live.Roles[ns], live.Self, live.RoleAnnotations[ns]))
		}
	}
	return d
}

func diffScope(s Scope, found bool, want, live []rbacv1.PolicyRule, self string, annotations map[string]string) ScopeDiff {
	w, l := atoms(want), atoms(live)
	// Extras are read over the live rules that are not another owner's alone (#814); what is MISSING is read
	// over all of them, because a rule another owner claimed still satisfies this grant's need.
	lx := atoms(unclaimedByOthers(live, self, annotations))
	out := ScopeDiff{Scope: s, Found: found}
	for a := range w {
		if _, ok := l[a]; !ok {
			out.MissingInLive = append(out.MissingInLive, a)
		}
	}
	for a := range lx {
		if _, ok := w[a]; !ok {
			out.ExtraInLive = append(out.ExtraInLive, a)
		}
	}
	sort.Strings(out.MissingInLive)
	sort.Strings(out.ExtraInLive)
	return out
}

// atoms explodes rules into "<apiGroup>/<resource>:<verb>", with the sorted resourceNames appended in
// braces when the rule has them (#923: the granter now emits resourceNames, so a named atom and an
// unscoped atom of the same verb are different atoms, and so are two different name sets), and
// "nonResourceURL:<url>:<verb>" for non-resource rules, which the granter never emits, so they always
// read as extra.
func atoms(rules []rbacv1.PolicyRule) map[string]struct{} {
	out := map[string]struct{}{}
	for _, r := range rules {
		for _, v := range r.Verbs {
			for _, g := range r.APIGroups {
				for _, res := range r.Resources {
					a := g + "/" + res + ":" + v
					if len(r.ResourceNames) > 0 {
						a += "{" + strings.Join(slices.Sorted(slices.Values(r.ResourceNames)), ",") + "}"
					}
					out[a] = struct{}{}
				}
			}
			for _, u := range r.NonResourceURLs {
				out["nonResourceURL:"+u+":"+v] = struct{}{}
			}
		}
	}
	return out
}

// unclaimedByOthers returns the rules of live that no OTHER owner's provenance claims, or that self's own
// provenance claims too. A rule claimed only by another owner is that owner's: this grant neither wants nor
// owns it, so it is not an extra of this grant (#814). An unreadable annotation claims nothing (it only
// ever makes MORE rules read as extra, the conservative direction for a comparison).
func unclaimedByOthers(live []rbacv1.PolicyRule, self string, annotations map[string]string) []rbacv1.PolicyRule {
	if self == "" || len(annotations) == 0 {
		return live
	}
	others := map[string]struct{}{}
	mine := map[string]struct{}{}
	for k, v := range annotations {
		uid, ok := strings.CutPrefix(k, ProvenanceAnnotationPrefix)
		if !ok {
			continue
		}
		p, err := ParseProvenance(v)
		if err != nil || p == nil {
			continue
		}
		target := others
		if uid == self {
			target = mine
		}
		for _, h := range p.Rules {
			target[h] = struct{}{}
		}
	}
	out := make([]rbacv1.PolicyRule, 0, len(live))
	for _, r := range live {
		h := RuleHash(r)
		_, byOther := others[h]
		_, byMe := mine[h]
		if byOther && !byMe {
			continue
		}
		out = append(out, r)
	}
	return out
}
