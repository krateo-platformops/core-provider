package rbac

import (
	"context"
	"fmt"
	"reflect"
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

// The cdc's half of #814: how the installer writes provenance on the apply paths and removes stale rules at
// settle. The decisions are Plan's (provenance.go, identical in core-provider's granter); this file only
// reads and writes objects.

// ownedNameSuffix is what every object the platform derives is named by: "<release>-krateo-rbac". The
// release of an object the new set no longer mentions is only ever touched under this name.
const ownedNameSuffix = "-krateo-rbac"

// The results an Outcome is told of.
const (
	OutcomeRemoved     = "removed"      // rules were pruned (written)
	OutcomeWouldRemove = "would_remove" // report mode: rules that would be pruned, nothing written
	OutcomeHeld        = "held"         // nothing removed; the reason says why
	OutcomeReleased    = "released"     // an object this owner no longer needs was released or deleted
)

// PruneConfig turns the installer's prune behaviour on for one composition. A nil config, or Mode off, is
// the installer exactly as before #814.
type PruneConfig struct {
	Mode PruneMode
	// Owner is the composition's UID, Ref its "c" (CompositionRef), Digest the grant digest recorded as
	// "settled".
	Owner  types.UID
	Ref    string
	Digest string
	// Liveness proves another owner dead. nil: no owner is ever proven dead.
	Liveness Liveness
	// Remaining finds the objects a stale rule may still be needed for (#1047). nil: none is looked for.
	Remaining Remaining
	// ServiceAccountNamespace and ServiceAccountName are the subject of a binding that is kept for such an object.
	// The apply binds the computed objects to it, and this one is not among them.
	ServiceAccountNamespace, ServiceAccountName string
	// Outcome is told of every result with its reason and the number of rules (1 for a hold); may be nil.
	Outcome func(result, reason string, n int)
}

func (c *PruneConfig) tell(result, reason string, n int) {
	if c != nil && c.Outcome != nil {
		c.Outcome(result, reason, n)
	}
}

func (i *RBACInstaller) pruneMode() PruneMode {
	if i.Prune == nil {
		return PruneOff
	}
	return i.Prune.Mode
}

// provenanceOn: the apply paths write provenance only in mode on, and only for a known owner.
func (i *RBACInstaller) provenanceOn() bool {
	return i.Prune != nil && i.Prune.Mode == PruneOn && i.Prune.Owner != ""
}

// planApply is the monotone path of applyRole/applyClusterRole in mode on: the existing rules plus the
// computed ones, the owner label, and the owner's claim as previous union new. It returns the new rules,
// labels and annotations.
func (i *RBACInstaller) planApply(ctx context.Context, labels, annotations map[string]string, existing, computed []rbacv1.PolicyRule) PlanResult {
	res := Plan(ctx, PlanInput{
		Self: string(i.Prune.Owner), Ref: i.Prune.Ref,
		Labels: labels, Annotations: annotations, Rules: existing, Computed: computed,
	})
	if res.Held != "" {
		i.Prune.tell(OutcomeHeld, res.Held, 1)
	}
	return res
}

// withCreateProvenance sets the provenance annotation on an object this apply is about to CREATE.
func (i *RBACInstaller) withCreateProvenance(u *unstructured.Unstructured, rules []rbacv1.PolicyRule) {
	if !i.provenanceOn() {
		return
	}
	ann := u.GetAnnotations()
	if ann == nil {
		ann = map[string]string{}
	}
	ann[ProvenanceKey(string(i.Prune.Owner))] = Provenance{C: i.Prune.Ref, Rules: RuleSet(rules)}.Marshal()
	u.SetAnnotations(ann)
}

var (
	pruneGVRClusterRoles        = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}
	pruneGVRRoles               = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"}
	pruneGVRClusterRoleBindings = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterrolebindings"}
	pruneGVRRoleBindings        = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"}
)

func (i *RBACInstaller) client(gvr schema.GroupVersionResource, ns string) dynamic.ResourceInterface {
	if ns == "" {
		return i.DynamicClient.Resource(gvr)
	}
	return i.DynamicClient.Resource(gvr).Namespace(ns)
}

func rulesOf(u *unstructured.Unstructured) ([]rbacv1.PolicyRule, error) {
	// An empty `rules` is stored and read back as null (a ClusterRole the platform creates before it has a
	// rule): that is no rules, not an unreadable object.
	if v, ok := u.Object["rules"]; !ok || v == nil {
		return nil, nil
	}
	raw, _, err := unstructured.NestedSlice(u.Object, "rules")
	if err != nil {
		return nil, err
	}
	out := make([]rbacv1.PolicyRule, 0, len(raw))
	for _, r := range raw {
		m, ok := r.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("a rule is not an object")
		}
		var pr rbacv1.PolicyRule
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(m, &pr); err != nil {
			return nil, err
		}
		out = append(out, pr)
	}
	return out, nil
}

func setRules(u *unstructured.Unstructured, rules []rbacv1.PolicyRule) error {
	list := make([]any, 0, len(rules))
	for i := range rules {
		m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&rules[i])
		if err != nil {
			return err
		}
		list = append(list, m)
	}
	return unstructured.SetNestedSlice(u.Object, list, "rules")
}

func sameStrings(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

func sameRules(a, b []rbacv1.PolicyRule) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !reflect.DeepEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

// Settle is the prune: the caller has PROVEN, before calling, that the release that needs the computed set
// is deployed, that nothing is in flight, that the set came from a successful chart-inspector call for
// that release, and that the management policy allows an update (the cdc's gates, composition.go). It then:
//
//   - for each computed Role and ClusterRole, plans the object with Plan(Settle=true) and, in mode on,
//     writes the result in one conditional Update (the resourceVersion it was read at: a conflict means
//     retry next pass); in mode report it only tells what it would remove;
//   - for each owned object the computed set no longer mentions, releases this owner (Plan with Departing)
//     and deletes the object only when no owner remains, with UID and resourceVersion preconditions;
//   - keeps, of what it would remove, the right to delete an object of the release that is still there (#1047).
//
// ANY error stops the settle having removed nothing further and is counted as a hold: nothing is removed on
// a read it could not complete.
func (i *RBACInstaller) Settle(ctx context.Context, computed *RBAC) error {
	c := i.Prune
	if c == nil || !c.Mode.Computes() || c.Owner == "" || computed == nil {
		return nil
	}
	mentioned := map[string]struct{}{}
	key := func(gvr schema.GroupVersionResource, ns, name string) string {
		return gvr.Resource + "|" + ns + "|" + name
	}
	if computed.ClusterRole != nil {
		mentioned[key(pruneGVRClusterRoles, "", computed.ClusterRole.Name)] = struct{}{}
		if err := i.settleRole(ctx, pruneGVRClusterRoles, "", computed.ClusterRole.Name, computed.ClusterRole.Rules, computed); err != nil {
			return err
		}
	}
	if computed.ClusterRoleBinding != nil {
		mentioned[key(pruneGVRClusterRoleBindings, "", computed.ClusterRoleBinding.Name)] = struct{}{}
	}
	for _, ns := range sortedNamespaces(computed.Namespaced) {
		n := computed.Namespaced[ns]
		if n.Role != nil {
			mentioned[key(pruneGVRRoles, n.Role.Namespace, n.Role.Name)] = struct{}{}
			if err := i.settleRole(ctx, pruneGVRRoles, n.Role.Namespace, n.Role.Name, n.Role.Rules, computed); err != nil {
				return err
			}
		}
		if n.RoleBinding != nil {
			mentioned[key(pruneGVRRoleBindings, n.RoleBinding.Namespace, n.RoleBinding.Name)] = struct{}{}
		}
	}
	return i.releaseUnmentioned(ctx, computed, func(gvr schema.GroupVersionResource, ns, name string) bool {
		_, ok := mentioned[key(gvr, ns, name)]
		return ok
	})
}

func sortedNamespaces(m map[string]Namespaced) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	// insertion sort: tiny, and keeps this file free of another import
	for a := 1; a < len(out); a++ {
		for b := a; b > 0 && out[b] < out[b-1]; b-- {
			out[b], out[b-1] = out[b-1], out[b]
		}
	}
	return out
}

func (i *RBACInstaller) hold(reason string, err error) error {
	i.Prune.tell(OutcomeHeld, reason, 1)
	return fmt.Errorf("stale-rule prune held (%s): %w", reason, err)
}

func (i *RBACInstaller) settleRole(ctx context.Context, gvr schema.GroupVersionResource, ns, name string, rules []rbacv1.PolicyRule, computed *RBAC) error {
	c := i.Prune
	u, err := i.client(gvr, ns).Get(ctx, name, metav1.GetOptions{})
	if errors.IsNotFound(err) {
		return nil // nothing to prune in an object that does not exist
	}
	if err != nil {
		return i.hold("read_error", fmt.Errorf("reading %s %s: %w", gvr.Resource, describe(ns, name), err))
	}
	if errIfHelmOwned(u, gvr.Resource) != nil {
		c.tell(OutcomeHeld, "helm_owned", 1)
		return nil
	}
	return i.settleObject(ctx, gvr, u, rules, computed)
}

// settleObject makes one role hold rules, plus the rules of others and what is still needed (stillNeeded).
func (i *RBACInstaller) settleObject(ctx context.Context, gvr schema.GroupVersionResource, u *unstructured.Unstructured, rules []rbacv1.PolicyRule, computed *RBAC) error {
	c, ns, name := i.Prune, u.GetNamespace(), u.GetName()
	cli := i.client(gvr, ns)
	existing, err := rulesOf(u)
	if err != nil {
		return i.hold("unreadable_object", fmt.Errorf("reading the rules of %s %s: %w", gvr.Resource, describe(ns, name), err))
	}
	in := PlanInput{
		Self: string(c.Owner), Ref: c.Ref, Labels: u.GetLabels(), Annotations: u.GetAnnotations(),
		Rules: existing, Computed: rules, Settle: true, Digest: c.Digest, Liveness: c.Liveness,
	}
	res := Plan(ctx, in)
	if keep, why := c.stillNeeded(ctx, ns, without(existing, res.Rules), computed); len(keep) > 0 {
		in.Computed = unionRules(rules, keep) // claimed like a computed rule, so the next apply leaves it as it is
		res = Plan(ctx, in)
		for _, reason := range why {
			c.tell(OutcomeHeld, reason, 1)
		}
	}
	if res.Held != "" {
		c.tell(OutcomeHeld, res.Held, 1)
	}
	changed := !sameRules(res.Rules, existing) || !sameStrings(res.Labels, u.GetLabels()) || !sameStrings(res.Annotations, u.GetAnnotations())
	if res.Removed > 0 && !c.Mode.Writes() {
		c.tell(OutcomeWouldRemove, "", res.Removed)
	}
	if !changed || !c.Mode.Writes() {
		return nil
	}
	upd := u.DeepCopy()
	if err := setRules(upd, res.Rules); err != nil {
		return i.hold("unwritable_object", err)
	}
	upd.SetLabels(res.Labels)
	upd.SetAnnotations(res.Annotations)
	if _, err := cli.Update(ctx, upd, metav1.UpdateOptions{}); err != nil {
		reason := "update_error"
		if errors.IsConflict(err) {
			reason = "update_conflict"
		}
		return i.hold(reason, fmt.Errorf("updating %s %s: %w", gvr.Resource, describe(ns, name), err))
	}
	if res.Removed > 0 {
		c.tell(OutcomeRemoved, "", res.Removed)
	}
	return nil
}

// releaseUnmentioned releases this owner from every object it owns that the computed set no longer
// mentions: it computes an empty set for them. The owned objects are found by LIST on the owner label, as
// UninstallOwned does, and only platform-named ones (<release>-krateo-rbac) are touched.
func (i *RBACInstaller) releaseUnmentioned(ctx context.Context, computed *RBAC, mentioned func(schema.GroupVersionResource, string, string) bool) error {
	c := i.Prune
	ownerKey := OwnerLabelKey(c.Owner)
	type owned struct {
		gvr schema.GroupVersionResource
		u   *unstructured.Unstructured
	}
	var unmentioned []owned
	kept := map[string]bool{} // the roles that stay; the binding of one has its name and stays too
	for _, res := range ownedRBACResources {
		list, err := i.client(res.gvr, metav1.NamespaceAll).List(ctx, metav1.ListOptions{LabelSelector: ownerKey})
		if err != nil {
			return i.hold("list_error", fmt.Errorf("listing %s owned by %s: %w", res.gvr.Resource, c.Owner, err))
		}
		for idx := range list.Items {
			u := &list.Items[idx]
			if !strings.HasSuffix(u.GetName(), ownedNameSuffix) || mentioned(res.gvr, u.GetNamespace(), u.GetName()) {
				continue
			}
			if _, mine := u.GetLabels()[ownerKey]; !mine || errIfHelmOwned(u, res.gvr.Resource) != nil {
				continue
			}
			unmentioned = append(unmentioned, owned{res.gvr, u})
			if res.gvr == pruneGVRRoles || res.gvr == pruneGVRClusterRoles {
				rules, err := rulesOf(u)
				if err != nil {
					return i.hold("unreadable_object", fmt.Errorf("reading the rules of %s %s: %w", res.gvr.Resource, describe(u.GetNamespace(), u.GetName()), err))
				}
				if keep, _ := c.stillNeeded(ctx, u.GetNamespace(), rules, computed); len(keep) > 0 {
					kept[describe(u.GetNamespace(), u.GetName())] = true
				}
			}
		}
	}
	for _, o := range unmentioned {
		var err error
		switch isRole := o.gvr == pruneGVRRoles || o.gvr == pruneGVRClusterRoles; {
		case !kept[describe(o.u.GetNamespace(), o.u.GetName())]:
			err = i.releaseOne(ctx, o.gvr, o.u, c.Owner, c.Ref, c.Liveness, c.Mode.Writes(), c)
		case isRole:
			err = i.settleObject(ctx, o.gvr, o.u, nil, computed)
		}
		if err != nil {
			return err
		}
	}
	if len(kept) > 0 && c.Mode.Writes() && c.ServiceAccountName != "" {
		// A controller of another version has another ServiceAccount.
		if _, err := i.RebindOwned(ctx, c.Owner, c.ServiceAccountNamespace, c.ServiceAccountName); err != nil {
			return i.hold("update_error", err)
		}
	}
	return nil
}

// releaseOne releases uid from one object it owns: rules and bindings alike lose the owner label; a Role or
// ClusterRole also loses the owner's annotation and the rules only it claimed (Plan, Departing); an object
// with no owner left is deleted with UID and resourceVersion preconditions. write false only tells.
func (i *RBACInstaller) releaseOne(ctx context.Context, gvr schema.GroupVersionResource, u *unstructured.Unstructured, uid types.UID, ref string, live Liveness, write bool, c *PruneConfig) error {
	cli := i.client(gvr, u.GetNamespace())
	isRole := gvr.Resource == "roles" || gvr.Resource == "clusterroles"
	ownerKey := OwnerLabelKey(uid)
	labels := cloneMap(u.GetLabels())
	delete(labels, ownerKey)
	newAnn := u.GetAnnotations()
	var rules, existing []rbacv1.PolicyRule
	removed := 0
	noOwner := otherOwners(u.GetLabels(), uid) == 0
	if isRole {
		var err error
		if existing, err = rulesOf(u); err != nil {
			c.tell(OutcomeHeld, "unreadable_object", 1)
			return fmt.Errorf("reading the rules of %s %s: %w", gvr.Resource, describe(u.GetNamespace(), u.GetName()), err)
		}
		res := Plan(ctx, PlanInput{
			Self: string(uid), Ref: ref, Labels: u.GetLabels(), Annotations: u.GetAnnotations(),
			Rules: existing, Departing: true, Settle: true, Liveness: live,
		})
		if res.Held != "" {
			c.tell(OutcomeHeld, res.Held, 1)
		}
		labels, newAnn, rules, removed, noOwner = res.Labels, res.Annotations, res.Rules, res.Removed, res.NoOwnerLeft
	}
	if removed > 0 && !write {
		c.tell(OutcomeWouldRemove, "", removed)
	}
	if !write {
		return nil
	}
	if noOwner {
		uidStr, rv := u.GetUID(), u.GetResourceVersion()
		err := cli.Delete(ctx, u.GetName(), metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uidStr, ResourceVersion: &rv}})
		if err != nil && !errors.IsNotFound(err) {
			return i.hold("delete_error", fmt.Errorf("deleting %s %s: %w", gvr.Resource, describe(u.GetNamespace(), u.GetName()), err))
		}
		c.tell(OutcomeReleased, "deleted", 1)
		return nil
	}
	upd := u.DeepCopy()
	upd.SetLabels(labels)
	if isRole {
		if err := setRules(upd, rules); err != nil {
			return i.hold("unwritable_object", err)
		}
		upd.SetAnnotations(newAnn)
	}
	if _, err := cli.Update(ctx, upd, metav1.UpdateOptions{}); err != nil && !errors.IsNotFound(err) {
		reason := "update_error"
		if errors.IsConflict(err) {
			reason = "update_conflict"
		}
		return i.hold(reason, fmt.Errorf("releasing %s %s: %w", gvr.Resource, describe(u.GetNamespace(), u.GetName()), err))
	}
	if removed > 0 {
		c.tell(OutcomeRemoved, "", removed)
	}
	c.tell(OutcomeReleased, "label", 1)
	return nil
}
