package rbacgrant

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"
)

// Grant is the rule set the composition-dynamic-controller writes for one composition today: one
// ClusterRole's rules and, per namespace, one Role's rules. It is the cdc's rbacgen.Generate
// aggregation (go/composition-dynamic-controller/internal/rbacgen), without the objects, which shadow
// mode never creates.
type Grant struct {
	Cluster    []rbacv1.PolicyRule
	Namespaced map[string][]rbacv1.PolicyRule
}

// Compute aggregates chart-inspector's resources into ONE rule per (group, resource, namespace),
// unioning verbs, exactly as the cdc does: a collection read carries [get list watch], a named
// observation ["*"], a GVR seen both ways unions to ["*"], and an older inspector that sends no verbs is
// read as ["*"]. Rule order is the order of first appearance, as the cdc's; comparison does not depend
// on it.
func Compute(resources []Resource) Grant {
	type key struct{ group, resource, namespace string }
	order := make([]key, 0, len(resources))
	verbsByKey := map[key]map[string]struct{}{}
	for _, r := range resources {
		k := key{r.Group, r.Resource, r.Namespace}
		if _, ok := verbsByKey[k]; !ok {
			verbsByKey[k] = map[string]struct{}{}
			order = append(order, k)
		}
		verbs := r.Verbs
		if len(verbs) == 0 {
			verbs = []string{"*"}
		}
		for _, v := range verbs {
			verbsByKey[k][v] = struct{}{}
		}
	}
	g := Grant{Namespaced: map[string][]rbacv1.PolicyRule{}}
	for _, k := range order {
		rule := rbacv1.PolicyRule{APIGroups: []string{k.group}, Resources: []string{k.resource}, Verbs: collapseVerbs(verbsByKey[k])}
		if k.namespace == "" {
			g.Cluster = append(g.Cluster, rule)
			continue
		}
		g.Namespaced[k.namespace] = append(g.Namespaced[k.namespace], rule)
	}
	return g
}

func collapseVerbs(set map[string]struct{}) []string {
	if _, ok := set["*"]; ok {
		return []string{"*"}
	}
	out := make([]string, 0, len(set))
	for v := range set {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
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
}

// Compare compares the computed grant with the live objects, rules as SETS of atoms: the order of
// rules, the grouping of several resources or verbs into one rule, and a duplicated rule do not
// matter, and a wildcard is a literal ("*" does not subsume "get": a role holding "*" where the
// granter would grant [get list] reports both as missing and "*" as extra, which is the signal that the
// two writers disagree about the verbs). It reads nothing and writes nothing.
func Compare(want Grant, live Live) Diff {
	var d Diff
	d.Scopes = append(d.Scopes, diffScope(Scope{Kind: "ClusterRole"}, live.ClusterRoleFound, want.Cluster, live.ClusterRole))
	seen := map[string]bool{}
	for _, ns := range sortedKeys(want.Namespaced) {
		seen[ns] = true
		liveRules, found := live.Roles[ns]
		d.Scopes = append(d.Scopes, diffScope(Scope{Kind: "Role", Namespace: ns}, found, want.Namespaced[ns], liveRules))
	}
	// A live Role in a namespace the granter would not grant anything in: all of it is extra.
	for _, ns := range sortedKeys(live.Roles) {
		if !seen[ns] {
			d.Scopes = append(d.Scopes, diffScope(Scope{Kind: "Role", Namespace: ns}, true, nil, live.Roles[ns]))
		}
	}
	return d
}

func diffScope(s Scope, found bool, want, live []rbacv1.PolicyRule) ScopeDiff {
	w, l := atoms(want), atoms(live)
	out := ScopeDiff{Scope: s, Found: found}
	for a := range w {
		if _, ok := l[a]; !ok {
			out.MissingInLive = append(out.MissingInLive, a)
		}
	}
	for a := range l {
		if _, ok := w[a]; !ok {
			out.ExtraInLive = append(out.ExtraInLive, a)
		}
	}
	sort.Strings(out.MissingInLive)
	sort.Strings(out.ExtraInLive)
	return out
}

// atoms explodes rules into "<apiGroup>/<resource>:<verb>" (and the resourceNames and nonResourceURLs
// a live rule may carry, which the granter never emits, so they always read as extra).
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
