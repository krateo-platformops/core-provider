package rbacgrant

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
)

// Per-owner provenance of derived RBAC rules (#814, #923 phase 2b).
//
// THIS FILE IS THE SAME BLOCK OF CODE IN TWO MODULES, identical but for the package clause:
//
//	go/composition-dynamic-controller/internal/tools/rbac/provenance.go   (package rbac)
//	go/core-provider/internal/tools/rbacgrant/provenance.go               (package rbacgrant)
//
// The modules import neither each other nor a shared package, so docs/design/rbac-prune-parity.json is
// what keeps them one: a hash vector table and a prune decision table, asserted in both modules by
// TestPruneMatchesTheParityTable. Change one copy and the other, or the table, or a test fails.
//
// WHY. Both writers of a composition's <release>-krateo-rbac roles are append-only (a union), so a rule an
// older chart version needed stays forever. Removing one safely needs to know WHICH OWNER claims WHICH
// rule, because an object can be shared (two compositions can render the same name). Each owner records,
// on every Role/ClusterRole it writes, an annotation provenance.rbac.krateo.io/<uid>:
//
//	{"v":1,"c":"<group>/<resource>/<ns>/<name>","rules":["<16 hex>",...],"settled":"<grant digest or empty>"}
//
// "rules" are truncated sha256 hashes of the canonical rule (RuleHash). "c" is the composition, so a
// reader can prove an owner dead with a live GET. "settled" is the digest the set was last made exact for.
//
// MONOTONE UNTIL SETTLED. On the grant/apply paths the owner's claim only GROWS: previous union new, and
// the rules on the object are the existing ones union the computed ones (Settle=false). Only at settle
// (the writer has proof the release that needs these rules is deployed, and nothing is in flight) does a
// claim shrink to exactly the current set and unclaimed rules go. Plan is the one function that decides.

const (
	// ProvenanceAnnotationPrefix + the owner's UID is the annotation key of that owner's provenance.
	ProvenanceAnnotationPrefix = "provenance.rbac.krateo.io/"
	// ProvenanceVersion is the "v" of the annotation value.
	ProvenanceVersion = 1
	// MaxAnnotationBytes is the size past which a write holds instead of growing the object's annotations
	// (the apiserver's limit is 256 KiB in total). It never truncates a claim.
	MaxAnnotationBytes = 200 * 1024
)

// PruneMode is the stale-rule removal switch of one writer: off, report or on.
type PruneMode string

const (
	// PruneOff is today's behaviour exactly: union-only, no provenance written, nothing computed.
	PruneOff PruneMode = "off"
	// PruneReport computes what would be removed, logs and counts it, and writes NO prune and NO provenance.
	PruneReport PruneMode = "report"
	// PruneOn writes provenance and prunes.
	PruneOn PruneMode = "on"
)

// ParsePruneMode maps a configured string to a PruneMode. The empty string is off (an unset variable);
// anything else that is not one of the three is an ERROR, so a typo can never be read as "on".
func ParsePruneMode(s string) (PruneMode, error) {
	switch PruneMode(s) {
	case "", PruneOff:
		return PruneOff, nil
	case PruneReport:
		return PruneReport, nil
	case PruneOn:
		return PruneOn, nil
	}
	return PruneOff, fmt.Errorf("rbac prune mode %q is not one of: off, report, on", s)
}

// Writes reports whether the mode persists provenance and prunes. An allow-list: only "on".
func (m PruneMode) Writes() bool { return m == PruneOn }

// Computes reports whether the mode computes a prune plan at all (report and on).
func (m PruneMode) Computes() bool { return m == PruneReport || m == PruneOn }

// Provenance is one owner's claim on one object.
type Provenance struct {
	V       int      `json:"v"`
	C       string   `json:"c"`
	Rules   []string `json:"rules"`
	Settled string   `json:"settled"`
}

// ProvenanceKey is the annotation key holding uid's provenance.
func ProvenanceKey(uid string) string { return ProvenanceAnnotationPrefix + uid }

// CompositionRef is the "c" of a provenance: group/resource/namespace/name.
func CompositionRef(group, resource, namespace, name string) string {
	return group + "/" + resource + "/" + namespace + "/" + name
}

// Marshal is the annotation value. The rules are sorted and unique; the field order is fixed.
func (p Provenance) Marshal() string {
	q := p
	q.V = ProvenanceVersion
	q.Rules = sortedUnique(p.Rules)
	b, _ := json.Marshal(q) // a struct of strings and ints cannot fail to marshal
	return string(b)
}

// ParseProvenance reads an annotation value. An empty string is "no provenance" (nil, nil). Anything that
// is present and unreadable is an error: it is never read as empty, because an empty claim would let a
// rule the owner needs look unclaimed.
func ParseProvenance(raw string) (*Provenance, error) {
	if raw == "" {
		return nil, nil
	}
	var p Provenance
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return nil, fmt.Errorf("unreadable provenance annotation: %w", err)
	}
	if p.V != ProvenanceVersion {
		return nil, fmt.Errorf("provenance annotation has version %d, this writer reads %d", p.V, ProvenanceVersion)
	}
	for _, h := range p.Rules {
		if len(h) != 16 {
			return nil, fmt.Errorf("provenance annotation holds %q, which is not a 16-character rule hash", h)
		}
	}
	return &p, nil
}

// canonicalRule is the JSON the hash is taken over. The field ORDER is part of the contract
// (docs/design/rbac-prune-parity.json): apiGroups, resources, resourceNames, verbs, nonResourceURLs, each
// list sorted, an absent list as [].
type canonicalRule struct {
	APIGroups       []string `json:"apiGroups"`
	Resources       []string `json:"resources"`
	ResourceNames   []string `json:"resourceNames"`
	Verbs           []string `json:"verbs"`
	NonResourceURLs []string `json:"nonResourceURLs"`
}

func sortedCopy(in []string) []string {
	out := make([]string, len(in))
	copy(out, in)
	sort.Strings(out)
	return out
}

func sortedUnique(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]struct{}{}
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// CanonicalRuleJSON is the canonical encoding of a rule.
func CanonicalRuleJSON(r rbacv1.PolicyRule) string {
	b, _ := json.Marshal(canonicalRule{
		APIGroups:       sortedCopy(r.APIGroups),
		Resources:       sortedCopy(r.Resources),
		ResourceNames:   sortedCopy(r.ResourceNames),
		Verbs:           sortedCopy(r.Verbs),
		NonResourceURLs: sortedCopy(r.NonResourceURLs),
	})
	return string(b)
}

// RuleHash is the first 16 hex characters (8 bytes) of the sha256 of CanonicalRuleJSON.
func RuleHash(r rbacv1.PolicyRule) string {
	sum := sha256.Sum256([]byte(CanonicalRuleJSON(r)))
	return hex.EncodeToString(sum[:8])
}

// RuleSet is the sorted unique hashes of rules.
func RuleSet(rules []rbacv1.PolicyRule) []string {
	hs := make([]string, 0, len(rules))
	for _, r := range rules {
		hs = append(hs, RuleHash(r))
	}
	return sortedUnique(hs)
}

// Liveness answers, with a LIVE read, whether the composition c still exists under uid. A false answer is
// a proof (NotFound, or another UID at that name); an error is "could not tell" and never a proof of death.
type Liveness func(ctx context.Context, c, uid string) (alive bool, err error)

// ResolveServedVersion names the version of group that SERVES resource, by discovery. Every composition Kind
// shares one API group and serves its own version, so the group's preferred version says nothing about a given
// resource: a GET at another Kind's version answers NotFound for an object that exists. No served version
// having the resource is an error (never "absent").
func ResolveServedVersion(d discovery.DiscoveryInterface, group, resource string) (string, error) {
	groups, err := d.ServerGroups()
	if err != nil {
		return "", err
	}
	var lastErr error
	for _, g := range groups.Groups {
		if g.Name != group {
			continue
		}
		for _, v := range g.Versions {
			list, err := d.ServerResourcesForGroupVersion(v.GroupVersion)
			if err != nil {
				lastErr = err
				continue
			}
			for _, r := range list.APIResources {
				if r.Name == resource {
					return v.Version, nil
				}
			}
		}
	}
	if lastErr != nil {
		return "", fmt.Errorf("no version of %q was found serving %q (a version could not be read: %w)", group, resource, lastErr)
	}
	return "", fmt.Errorf("no version of %q serves %q", group, resource)
}

// NewLiveness builds a Liveness over a dynamic client. versionOf names the version that serves the resource
// (ResolveServedVersion); an error from it is "could not tell". Only an object-level NotFound, on a version
// that serves the resource, or another UID, proves death. c is "<group>/<resource>/<namespace>/<name>".
func NewLiveness(dyn dynamic.Interface, versionOf func(group, resource string) (string, error)) Liveness {
	return func(ctx context.Context, c, uid string) (bool, error) {
		parts := strings.Split(c, "/")
		if len(parts) != 4 || parts[1] == "" || parts[3] == "" {
			return false, fmt.Errorf("composition reference %q is not <group>/<resource>/<namespace>/<name>", c)
		}
		v, err := versionOf(parts[0], parts[1])
		if err != nil {
			return false, fmt.Errorf("resolving the version serving %s.%s: %w", parts[1], parts[0], err)
		}
		gvr := schema.GroupVersionResource{Group: parts[0], Version: v, Resource: parts[1]}
		var cli dynamic.ResourceInterface = dyn.Resource(gvr)
		if parts[2] != "" {
			cli = dyn.Resource(gvr).Namespace(parts[2])
		}
		u, err := cli.Get(ctx, parts[3], metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return string(u.GetUID()) == uid, nil
	}
}

// The reasons a prune is held. A hold removes nothing and is counted by reason.
const (
	HoldUnreadableAnnotation = "unreadable_annotation"
	HoldAnnotationSize       = "annotation_size"
	HoldZeroOwners           = "zero_owners"
	HoldUnresolvedOwner      = "unresolved_owner"
	HoldLivenessError        = "liveness_error"
	HoldNoProvenance         = "no_provenance"
)

// PlanInput is one object and one writer.
type PlanInput struct {
	// Self is the writer's owner UID, Ref its composition ("c").
	Self, Ref string
	// Labels, Annotations and Rules are the object as read.
	Labels, Annotations map[string]string
	Rules               []rbacv1.PolicyRule
	// Computed is the writer's own current rule set for this object (nil for a departing owner).
	Computed []rbacv1.PolicyRule
	// Departing releases Self: its label and annotation go, and the rules only it claimed.
	Departing bool
	// Settle is true only when the writer has proof that the release that needs Computed is deployed and
	// nothing is in flight. False is the monotone path: union only.
	Settle bool
	// Digest is the grant digest recorded as "settled".
	Digest string
	// Liveness proves another owner dead; nil treats every owner that has a provenance as alive.
	Liveness Liveness
}

// PlanResult is what the object should become. Compare it with the input to know whether to write.
type PlanResult struct {
	Rules               []rbacv1.PolicyRule
	Labels, Annotations map[string]string
	// Removed counts rules the result drops that the input held.
	Removed int
	// Reaped lists owners proven dead and released.
	Reaped []string
	// Held is why a prune did not happen ("" when it did, or when there was nothing to decide).
	Held string
	// NoOwnerLeft is set for a departing owner that was the last: the caller deletes the object.
	NoOwnerLeft bool
}

func cloneMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func cloneRules(in []rbacv1.PolicyRule) []rbacv1.PolicyRule {
	out := make([]rbacv1.PolicyRule, len(in))
	for i := range in {
		out[i] = *in[i].DeepCopy()
	}
	return out
}

func provRuleHeld(rules []rbacv1.PolicyRule, r rbacv1.PolicyRule) bool {
	for _, e := range rules {
		if reflect.DeepEqual(e, r) {
			return true
		}
	}
	return false
}

// unionRules appends the rules of want that rules does not already hold; it never removes or edits one.
func unionRules(rules, want []rbacv1.PolicyRule) []rbacv1.PolicyRule {
	out := cloneRules(rules)
	for _, w := range want {
		if !provRuleHeld(out, w) {
			out = append(out, *w.DeepCopy())
		}
	}
	return out
}

func ownerUIDs(labels map[string]string) []string {
	var out []string
	for k := range labels {
		if strings.HasPrefix(k, OwnerLabelPrefix) {
			out = append(out, strings.TrimPrefix(k, OwnerLabelPrefix))
		}
	}
	sort.Strings(out)
	return out
}

func annotationBytes(a map[string]string) int {
	n := 0
	for k, v := range a {
		n += len(k) + len(v)
	}
	return n
}

// resolveOthers reads every owner but self: each must have a readable provenance and, when a Liveness is
// given, be proven alive or dead by a live read. It returns the union of the live owners' claims, the dead
// owners, and a hold reason ("" when every owner is resolved).
func resolveOthers(ctx context.Context, in PlanInput, others []string) (claimed map[string]struct{}, dead []string, hold string) {
	claimed = map[string]struct{}{}
	for _, o := range others {
		raw, has := in.Annotations[ProvenanceKey(o)]
		if !has || raw == "" {
			return nil, nil, HoldUnresolvedOwner
		}
		p, err := ParseProvenance(raw)
		if err != nil || p == nil {
			return nil, nil, HoldUnreadableAnnotation
		}
		if in.Liveness != nil && p.C != "" {
			alive, lerr := in.Liveness(ctx, p.C, o)
			if lerr != nil {
				return nil, nil, HoldLivenessError
			}
			if !alive {
				dead = append(dead, o)
				continue
			}
		}
		for _, h := range p.Rules {
			claimed[h] = struct{}{}
		}
	}
	return claimed, dead, ""
}

// Plan decides what one object becomes for one writer. See the file comment for the model.
//
// Settle=false (the grant and apply paths): rules = existing union Computed, the owner's label is added,
// and its claim becomes previous union new. Never a removal.
//
// Settle=true: a single-owner object's rules become exactly Computed, with the claim exact and "settled" =
// Digest. On a shared object only rules no owner claims are removed, and only when every other owner is
// resolved (has a readable provenance, and is alive or proven dead); otherwise the claim of this owner is
// made exact and the rules stay. An object with no owner label is never pruned.
//
// Departing: the owner's label and annotation go, and the rules only it claimed (when every remaining
// owner has a readable provenance); with no owner left, NoOwnerLeft says the object is to be deleted.
func Plan(ctx context.Context, in PlanInput) PlanResult {
	res := PlanResult{Rules: cloneRules(in.Rules), Labels: cloneMap(in.Labels), Annotations: cloneMap(in.Annotations)}
	selfLabel, selfProv := OwnerLabelPrefix+in.Self, ProvenanceKey(in.Self)
	prev, perr := ParseProvenance(in.Annotations[selfProv])
	mine := RuleSet(in.Computed)

	if in.Departing {
		delete(res.Labels, selfLabel)
		delete(res.Annotations, selfProv)
		others := ownerUIDs(res.Labels)
		if len(others) == 0 {
			res.NoOwnerLeft = true
			return res
		}
		if perr != nil {
			res.Held = HoldUnreadableAnnotation
			return res
		}
		if prev == nil {
			res.Held = HoldNoProvenance
			return res
		}
		claimed, _, hold := resolveOthers(ctx, in, others)
		if hold != "" {
			res.Held = hold
			return res
		}
		res.Rules = res.Rules[:0]
		for _, r := range in.Rules {
			h := RuleHash(r)
			_, byOthers := claimed[h]
			if !byOthers && containsString(prev.Rules, h) {
				res.Removed++
				continue
			}
			res.Rules = append(res.Rules, *r.DeepCopy())
		}
		return res
	}

	res.Labels[selfLabel] = "true"
	if len(ownerUIDs(in.Labels)) == 0 && in.Settle {
		// No owner label as READ: never pruned, however the object got its rules.
		res.Rules = unionRules(in.Rules, in.Computed)
		res.Held = HoldZeroOwners
		return res
	}
	if perr != nil {
		res.Rules = unionRules(in.Rules, in.Computed)
		res.Held = HoldUnreadableAnnotation
		return res
	}

	setOwn := func(p Provenance) {
		res.Annotations[selfProv] = p.Marshal()
	}
	guard := func() bool {
		if annotationBytes(res.Annotations) > MaxAnnotationBytes {
			res.Annotations = cloneMap(in.Annotations)
			res.Held = HoldAnnotationSize
			return false
		}
		return true
	}

	if !in.Settle {
		res.Rules = unionRules(in.Rules, in.Computed)
		claim := mine
		settled := ""
		if prev != nil {
			claim = sortedUnique(append(append([]string{}, prev.Rules...), mine...))
			if len(claim) == len(sortedUnique(prev.Rules)) {
				settled = prev.Settled
			}
		}
		setOwn(Provenance{C: in.Ref, Rules: claim, Settled: settled})
		guard()
		return res
	}

	exact := Provenance{C: in.Ref, Rules: mine, Settled: in.Digest}
	others := []string{}
	for _, o := range ownerUIDs(in.Labels) {
		if o != in.Self {
			others = append(others, o)
		}
	}
	if len(others) == 0 {
		// A single-owner object: its rules are exactly this owner's set.
		res.Rules = cloneRules(in.Computed)
		res.Removed = len(in.Rules) - countHeld(in.Rules, res.Rules)
		setOwn(exact)
		if !guard() {
			res.Rules, res.Removed = unionRules(in.Rules, in.Computed), 0
		}
		return res
	}

	claimed, dead, hold := resolveOthers(ctx, in, others)
	setOwn(exact)
	if hold != "" {
		res.Rules = unionRules(in.Rules, in.Computed)
		res.Held = hold
		guard()
		return res
	}
	for _, h := range mine {
		claimed[h] = struct{}{}
	}
	res.Rules = res.Rules[:0]
	for _, r := range in.Rules {
		if _, ok := claimed[RuleHash(r)]; !ok {
			res.Removed++
			continue
		}
		res.Rules = append(res.Rules, *r.DeepCopy())
	}
	res.Rules = unionRules(res.Rules, in.Computed)
	for _, d := range dead {
		delete(res.Labels, OwnerLabelPrefix+d)
		delete(res.Annotations, ProvenanceKey(d))
		res.Reaped = append(res.Reaped, d)
	}
	if !guard() {
		res.Rules, res.Removed, res.Reaped, res.Labels = unionRules(in.Rules, in.Computed), 0, nil, cloneMap(in.Labels)
		res.Labels[selfLabel] = "true"
	}
	return res
}

func countHeld(existing, now []rbacv1.PolicyRule) int {
	n := 0
	for _, r := range existing {
		if provRuleHeld(now, r) {
			n++
		}
	}
	return n
}

func containsString(list []string, s string) bool {
	for _, e := range list {
		if e == s {
			return true
		}
	}
	return false
}
