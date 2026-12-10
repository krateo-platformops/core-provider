package policy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"

	crdutils "github.com/krateo-platformops/core-provider/internal/tools/crd/generation"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// A number|string field of a generated composition CRD is untyped (#776), so the CRD admits any
// value there. This file is the ValidatingAdmissionPolicy that narrows it back to a number or a
// string, one policy and one binding per CRD version that has such fields.
//
// Blast radius: the policy is failurePolicy Fail and a wrong one blocks every create and update of
// that kind. Two things follow. The binding's actions are configurable (ActionsEnv), so an operator
// can start with Warn or Warn,Audit. And the policy matches the main resource only: `resources:
// [plural]` does not match `plural/status`, so a controller's own status write is never refused.

const (
	// ActionsEnv sets the binding's validationActions: "Deny" (the default), "Warn" or "Warn,Audit".
	ActionsEnv = "COMPOSITION_TYPE_POLICY_ACTIONS"

	// ManagedByLabel and CRDLabel find exactly the objects this file wrote.
	ManagedByLabel = "krateo.io/managed-by"
	managedByValue = "core-provider-number-or-string"
	CRDLabel       = "krateo.io/number-or-string-crd"
	VersionLabel   = "krateo.io/number-or-string-version"

	// digestAnnotation is the hash of what the object was built from, so "is it current" does not
	// depend on what the apiserver defaults into the spec.
	digestAnnotation = "krateo.io/number-or-string-digest"

	// crdNameAnnotation and versionAnnotation record the full CRD name and version the object is
	// for. The name and the CRD label value are bounded and can be shortened, so these are the
	// lossless record.
	crdNameAnnotation = "krateo.io/number-or-string-crd-name"
	versionAnnotation = "krateo.io/number-or-string-version-name"

	// maxNameLen is the longest name or label segment Kyverno accepts: it puts every
	// ValidatingAdmissionPolicyBinding name into a label KEY name segment, which is capped at 63.
	maxNameLen = 63
	// hashLen is the hex characters of the hash in a policy name. 10 hex digits are 40 bits, so two
	// distinct (CRD, version) pairs sharing a truncated prefix collide with probability ~1e-12 each.
	hashLen = 10
	// maxVersionLen bounds the version part of a name, so a 63-character version cannot crowd the
	// plural out. Versions in practice are a few characters ("v1", "v1-11-0").
	maxVersionLen = 14

	policyKind  = "ValidatingAdmissionPolicy"
	bindingKind = "ValidatingAdmissionPolicyBinding"
)

// NumberOrStringSpec is what one CRD version needs.
type NumberOrStringSpec struct {
	// CRDName is the CRD's metadata.name (plural.group).
	CRDName  string
	Group    string
	Version  string
	Resource string // the plural
	Paths    []crdutils.NumberOrStringPath
	// Actions are the binding's validationActions; empty means ActionsFromEnv().
	Actions []string
}

// ValidActions are the validationActions a binding may carry from ActionsEnv.
var validActions = map[string]bool{"Deny": true, "Warn": true, "Audit": true}

// ActionsFromEnv reads ActionsEnv: a comma list of Deny, Warn and Audit, default Deny. An unknown
// word is an error and not a fallback to Deny or to nothing: both would change what is enforced
// without anyone asking.
func ActionsFromEnv() ([]string, error) {
	return ParseActions(os.Getenv(ActionsEnv))
}

// ParseActions is ActionsFromEnv for a given value.
func ParseActions(v string) ([]string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return []string{"Deny"}, nil
	}
	var out []string
	for _, a := range strings.Split(v, ",") {
		a = strings.TrimSpace(a)
		if !validActions[a] {
			return nil, fmt.Errorf("%s: %q is not one of Deny, Warn, Audit", ActionsEnv, a)
		}
		out = append(out, a)
	}
	return out, nil
}

// NumberOrStringPolicyName is the policy's and the binding's name for a CRD version:
//
//	krateo-nos-<plural>-<version>-<hash>
//
// It is at most 63 characters for any CRD name (up to 253) and any version (up to 63), because
// Kyverno puts the binding's name into a label key (see maxNameLen). The shape keeps the name
// readable (the plural and the version are what an operator looks for) and puts the uniqueness in
// the hash: <hash> is the first hashLen hex digits of sha256(crdName NUL version), so truncating the
// plural or the version never makes two CRD versions share a name. The plural is the CRD name up to
// its first dot (a CRD is plural.group); the group is dropped from the name because the hash and the
// crd-name annotation carry it. The name is a pure function of its inputs: the same CRD version
// always gets the same name. The full CRD name and version are in annotations on both objects.
func NumberOrStringPolicyName(crdName, version string) string {
	sum := sha256.Sum256([]byte(crdName + "\x00" + version))
	hash := hex.EncodeToString(sum[:])[:hashLen]

	plural, _, _ := strings.Cut(crdName, ".")
	ver := trimNonAlnum(truncate(version, maxVersionLen))
	// "krateo-nos-" + plural + "-" + ver + "-" + hash
	fixed := len("krateo-nos-") + 1 + len(ver) + 1 + hashLen
	pl := trimNonAlnum(truncate(plural, maxNameLen-fixed))
	parts := []string{"krateo-nos"}
	for _, p := range []string{pl, ver, hash} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, "-")
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// trimNonAlnum removes the '-' and '.' a truncation can leave at either end, which a DNS name may
// not start or end with.
func trimNonAlnum(s string) string { return strings.Trim(s, "-.") }

// crdLabelValue is the CRDLabel value for a CRD. A label value is capped at 63 characters and a CRD
// name at 253, so a name that fits is used as is (readable, and the same value a release before
// this wrote, which is what lets those objects be found and replaced) and a longer one is replaced
// by "sha256-" and 40 hex digits of its hash. The hashed form has no dot, and a CRD name always has
// one (plural.group), so it can never equal a real CRD name.
func crdLabelValue(crdName string) string {
	if len(crdName) <= maxNameLen {
		return crdName
	}
	sum := sha256.Sum256([]byte(crdName))
	return "sha256-" + hex.EncodeToString(sum[:])[:40]
}

func (s NumberOrStringSpec) actions() []string {
	if len(s.Actions) > 0 {
		return s.Actions
	}
	return []string{"Deny"}
}

func (s NumberOrStringSpec) digest() string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00%v", s.CRDName, s.Group, s.Version, s.Resource, s.actions())
	for _, v := range crdutils.NumberOrStringValidations(s.Paths) {
		fmt.Fprintf(h, "\x00%s\x00%s", v.Expression, v.Message)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (s NumberOrStringSpec) labels() map[string]string {
	return map[string]string{ManagedByLabel: managedByValue, CRDLabel: crdLabelValue(s.CRDName), VersionLabel: s.Version}
}

func (s NumberOrStringSpec) annotations() map[string]string {
	return map[string]string{digestAnnotation: s.digest(), crdNameAnnotation: s.CRDName, versionAnnotation: s.Version}
}

// versionSelector selects every object of ours for one CRD version, whatever its name: the label
// value of a CRD of 63 characters or fewer is unchanged, so this also finds objects written under
// the old unbounded name.
func versionSelector(crdName, version string) client.MatchingLabels {
	return client.MatchingLabels{ManagedByLabel: managedByValue, CRDLabel: crdLabelValue(crdName), VersionLabel: version}
}

func crdSelector(crdName string) client.MatchingLabels {
	return client.MatchingLabels{ManagedByLabel: managedByValue, CRDLabel: crdLabelValue(crdName)}
}

// listOurs lists the policies and bindings that carry sel, nothing when the API is absent.
func listOurs(ctx context.Context, kube client.Client, sel client.MatchingLabels) ([]unstructured.Unstructured, error) {
	var out []unstructured.Unstructured
	for _, kind := range []string{bindingKind, policyKind} {
		list := &unstructured.UnstructuredList{}
		list.SetAPIVersion(policyAPIVersion)
		list.SetKind(kind + "List")
		if err := kube.List(ctx, list, sel); err != nil {
			if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
				continue // the API is absent on this cluster: nothing of ours can be there
			}
			return nil, fmt.Errorf("listing %s: %w", kind, err)
		}
		out = append(out, list.Items...)
	}
	return out, nil
}

// staleOurs are the objects of ours for s's CRD version whose name is not the current one: what an
// earlier release wrote under the unbounded name.
func staleOurs(ctx context.Context, kube client.Client, s NumberOrStringSpec) ([]unstructured.Unstructured, error) {
	all, err := listOurs(ctx, kube, versionSelector(s.CRDName, s.Version))
	if err != nil {
		return nil, err
	}
	name := NumberOrStringPolicyName(s.CRDName, s.Version)
	var out []unstructured.Unstructured
	for _, it := range all {
		if it.GetName() != name {
			out = append(out, it)
		}
	}
	return out, nil
}

// NumberOrStringObjects returns the policy and the binding for s, nil when s has no paths to check.
func NumberOrStringObjects(s NumberOrStringSpec) (*unstructured.Unstructured, *unstructured.Unstructured) {
	vals := crdutils.NumberOrStringValidations(s.Paths)
	if len(vals) == 0 {
		return nil, nil
	}
	name := NumberOrStringPolicyName(s.CRDName, s.Version)
	validations := make([]any, 0, len(vals))
	for _, v := range vals {
		validations = append(validations, map[string]any{"expression": v.Expression, "message": v.Message})
	}
	p := &unstructured.Unstructured{}
	p.SetAPIVersion(policyAPIVersion)
	p.SetKind(policyKind)
	p.SetName(name)
	p.SetLabels(s.labels())
	p.SetAnnotations(s.annotations())
	p.Object["spec"] = map[string]any{
		"failurePolicy": "Fail",
		"matchConstraints": map[string]any{
			// Exact: a request at another served version is judged by that version's own policy.
			"matchPolicy": "Exact",
			"resourceRules": []any{map[string]any{
				"apiGroups":   []any{s.Group},
				"apiVersions": []any{s.Version},
				"operations":  []any{"CREATE", "UPDATE"},
				// The main resource only: `<plural>/status` is a different resource and is not matched.
				"resources": []any{s.Resource},
			}},
		},
		"validations": validations,
	}
	actions := make([]any, 0, len(s.actions()))
	for _, a := range s.actions() {
		actions = append(actions, a)
	}
	b := &unstructured.Unstructured{}
	b.SetAPIVersion(policyAPIVersion)
	b.SetKind(bindingKind)
	b.SetName(name)
	b.SetLabels(s.labels())
	b.SetAnnotations(s.annotations())
	b.Object["spec"] = map[string]any{"policyName": name, "validationActions": actions}
	return p, b
}

func emptyOf(kind string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(policyAPIVersion)
	u.SetKind(kind)
	return u
}

// EnsureNumberOrString makes the policy and binding for s exist and be current: created when absent,
// replaced when their digest differs, and removed when s has no paths. Idempotent.
func EnsureNumberOrString(ctx context.Context, kube client.Client, s NumberOrStringSpec) error {
	p, b := NumberOrStringObjects(s)
	if p == nil {
		// Nothing wanted. Read before deleting, so a definition with no number|string field costs two
		// reads and works on a cluster that has no ValidatingAdmissionPolicy API at all.
		if inSync, err := NumberOrStringInSync(ctx, kube, s); err != nil || inSync {
			return err
		}
		return DeleteNumberOrStringVersion(ctx, kube, s.CRDName, s.Version)
	}
	// The policy before the binding: the binding names it.
	for _, want := range []*unstructured.Unstructured{p, b} {
		cur := emptyOf(want.GetKind())
		err := kube.Get(ctx, client.ObjectKey{Name: want.GetName()}, cur)
		switch {
		case apierrors.IsNotFound(err):
			if err := kube.Create(ctx, want); err != nil && !apierrors.IsAlreadyExists(err) {
				return fmt.Errorf("creating %s %s: %w", want.GetKind(), want.GetName(), err)
			}
		case err != nil:
			return fmt.Errorf("reading %s %s: %w", want.GetKind(), want.GetName(), err)
		case cur.GetAnnotations()[digestAnnotation] != s.digest() || cur.GetLabels()[ManagedByLabel] != managedByValue:
			want.SetResourceVersion(cur.GetResourceVersion())
			if err := kube.Update(ctx, want); err != nil {
				return fmt.Errorf("updating %s %s: %w", want.GetKind(), want.GetName(), err)
			}
		}
	}
	// Only now that the new policy and binding exist: remove what an earlier release wrote under the
	// old name, so enforcement never has a gap. Bindings go first, as in deleteOurs.
	stale, err := staleOurs(ctx, kube, s)
	if err != nil {
		return err
	}
	return deleteItems(ctx, kube, stale)
}

// NumberOrStringInSync reports whether the policy and binding for s exist and are current, so a
// caller can ask for a re-apply without writing.
func NumberOrStringInSync(ctx context.Context, kube client.Client, s NumberOrStringSpec) (bool, error) {
	p, b := NumberOrStringObjects(s)
	if p == nil {
		// Nothing wanted: in sync when nothing of ours is there.
		// By label and not by name, so what an earlier release wrote under the old name counts too.
		ours, err := listOurs(ctx, kube, versionSelector(s.CRDName, s.Version))
		return len(ours) == 0, err
	}
	for _, want := range []*unstructured.Unstructured{p, b} {
		cur := emptyOf(want.GetKind())
		if err := kube.Get(ctx, client.ObjectKey{Name: want.GetName()}, cur); err != nil {
			if apierrors.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}
		if cur.GetAnnotations()[digestAnnotation] != s.digest() {
			return false, nil
		}
	}
	// An old-named object left over means the replacement has not finished.
	stale, err := staleOurs(ctx, kube, s)
	return len(stale) == 0, err
}

// DeleteNumberOrStringVersion removes the policy and binding of one CRD version, if they are ours.
func DeleteNumberOrStringVersion(ctx context.Context, kube client.Client, crdName, version string) error {
	return deleteOurs(ctx, kube, versionSelector(crdName, version))
}

// DeleteNumberOrStringCRD removes every policy and binding of a CRD, for all its versions.
func DeleteNumberOrStringCRD(ctx context.Context, kube client.Client, crdName string) error {
	return deleteOurs(ctx, kube, crdSelector(crdName))
}

// SweepNumberOrString removes the policies and bindings of a CRD whose version is not in keep: the
// versions a prune dropped, whose own delete may have failed after the CRD write succeeded.
func SweepNumberOrString(ctx context.Context, kube client.Client, crdName string, keep map[string]bool) error {
	// Policies AND bindings: a binding whose policy is already gone is otherwise never found.
	items, err := listOurs(ctx, kube, crdSelector(crdName))
	if err != nil {
		return err
	}
	gone := map[string]bool{}
	for _, it := range items {
		if v := it.GetLabels()[VersionLabel]; !keep[v] {
			gone[v] = true
		}
	}
	for v := range gone {
		if err := DeleteNumberOrStringVersion(ctx, kube, crdName, v); err != nil {
			return err
		}
	}
	return nil
}

// deleteOurs deletes the bindings and then the policies that carry the labels. Only objects with
// ManagedByLabel are listed, so another owner's policy cannot be reached.
func deleteOurs(ctx context.Context, kube client.Client, sel client.MatchingLabels) error {
	items, err := listOurs(ctx, kube, sel)
	if err != nil {
		return err
	}
	return deleteItems(ctx, kube, items)
}

// deleteItems deletes bindings before policies.
func deleteItems(ctx context.Context, kube client.Client, items []unstructured.Unstructured) error {
	for _, kind := range []string{bindingKind, policyKind} {
		for i := range items {
			if items[i].GetKind() != kind {
				continue
			}
			if err := kube.Delete(ctx, &items[i]); err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("deleting %s %s: %w", kind, items[i].GetName(), err)
			}
		}
	}
	return nil
}

// TypeCheckWarnings are the problems the apiserver's type checker reported for the policy of a CRD
// version, "" entries excluded. A policy whose expressions do not type-check can fail at admission,
// and with failurePolicy Fail that refuses every write of the kind, so these must reach the
// CompositionDefinition. Empty when the policy does not exist or has not been checked yet.
func TypeCheckWarnings(ctx context.Context, kube client.Client, crdName, version string) ([]string, error) {
	cur := emptyOf(policyKind)
	if err := kube.Get(ctx, client.ObjectKey{Name: NumberOrStringPolicyName(crdName, version)}, cur); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, err
	}
	raw, _, _ := unstructured.NestedSlice(cur.Object, "status", "typeChecking", "expressionWarnings")
	var out []string
	for _, r := range raw {
		m, ok := r.(map[string]any)
		if !ok {
			continue
		}
		w, _ := m["warning"].(string)
		fa, _ := m["fieldRef"].(string)
		if w != "" {
			out = append(out, strings.TrimSpace(fa+": "+w))
		}
	}
	return out, nil
}
