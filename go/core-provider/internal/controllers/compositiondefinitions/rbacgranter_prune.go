package compositiondefinitions

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sort"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/rbacgrant"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// The granter's half of #814 (#923 phase 2b): per-owner provenance on every Role and ClusterRole it writes,
// and the removal of stale rules. The decisions are rbacgrant.Plan's (provenance.go), the same code the cdc
// carries (docs/design/rbac-prune-parity.json pins them together); this file is the granter's object I/O,
// the counterpart of go/composition-dynamic-controller/internal/tools/rbac/prune.go.
//
// THE GRANTER PRUNES ONLY AGAINST A STAMP. The cdc records status.rbacDeployedDigest when it leaves a
// release deployed. The granter's marker digest is the digest of the inputs it computed the grant from
// (composition generation, definition, chart). Equal means the release the cdc has deployed is the one
// this grant describes, so the rules no longer in the grant are not needed by it. One unstructured GET of
// the composition at prune time; a missing or different stamp holds.
//
// The digest does not cover what a template looks up, so equal digests can still go with a release that holds
// an object the grant no longer lets anyone delete. status.managed, in the same GET, names the release's
// objects: while one of them is not deletable under the grant, the prune holds. The list only ever holds a
// prune; it never adds a rule.

// ownerRef is the composition a write is made for.
type ownerRef struct {
	uid types.UID
	ref string // CompositionRef
}

// The results the prune outcome is told of (the same words as the cdc's).
const (
	pruneRemoved     = "removed"
	pruneWouldRemove = "would_remove"
	pruneHeld        = "held"
	pruneReleased    = "released"
)

// granterPrune is the prune configuration of a grantWriter. nil, or mode off, is the granter as before.
type granterPrune struct {
	mode     rbacgrant.PruneMode
	liveness rbacgrant.Liveness
	// outcome is told of every result (result, reason, rules); may be nil.
	outcome func(ctx context.Context, result, reason string, n int)
}

func (p *granterPrune) provenanceOn() bool { return p != nil && p.mode == rbacgrant.PruneOn }
func (p *granterPrune) computes() bool     { return p != nil && p.mode.Computes() }
func (p *granterPrune) writes() bool       { return p != nil && p.mode.Writes() }

func (p *granterPrune) tell(ctx context.Context, result, reason string, n int) {
	if p != nil && p.outcome != nil {
		p.outcome(ctx, result, reason, n)
	}
}

// newLiveness proves an owner dead with a live GET of its composition, at the version that serves its resource
// (discovery; every composition Kind serves its own version in the one group).
func newLiveness(dyn dynamic.Interface, cfg *rest.Config) rbacgrant.Liveness {
	return rbacgrant.NewLiveness(dyn, func(group, resource string) (string, error) {
		if cfg == nil {
			return "", fmt.Errorf("no rest config to resolve %q", group)
		}
		dc, err := discovery.NewDiscoveryClientForConfig(cfg)
		if err != nil {
			return "", err
		}
		return rbacgrant.ResolveServedVersion(dc, group, resource)
	})
}

func rulesOfObject(u *unstructured.Unstructured) ([]rbacv1.PolicyRule, error) {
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

func setObjectRules(u *unstructured.Unstructured, rules []rbacv1.PolicyRule) error {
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

func sameMap(a, b map[string]string) bool {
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

func sameRuleList(a, b []rbacv1.PolicyRule) bool {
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

// withProvenance sets the owner's claim on a Role or ClusterRole about to be CREATED.
func (w *grantWriter) withProvenance(meta *metav1.ObjectMeta, own *ownerRef, rules []rbacv1.PolicyRule) {
	if !w.prune.provenanceOn() || own == nil {
		return
	}
	if meta.Annotations == nil {
		meta.Annotations = map[string]string{}
	}
	meta.Annotations[rbacgrant.ProvenanceKey(string(own.uid))] = rbacgrant.Provenance{C: own.ref, Rules: rbacgrant.RuleSet(rules)}.Marshal()
}

// settleInput is one settle pass of the granter, after its grant was committed.
type settleInput struct {
	release string
	own     ownerRef
	want    rbacgrant.Grant
	digest  string
	// inputs are what digest was computed from (the cached generation, definition and chart), and cdNamespace
	// and cdName name the definition: the stamp gate recomputes the digest from the LIVE composition and
	// definition (#814), so a spec change since this pass read them holds the prune.
	inputs              rbacgrant.DigestInputs
	cdNamespace, cdName string
}

// settle removes the stale rules of one composition's roles. The caller has already checked the stamp. See
// the cdc's RBACInstaller.Settle for the model: computed Roles and ClusterRole are planned with
// Plan(Settle=true); owned objects the grant no longer mentions are released.
func (w *grantWriter) settle(ctx context.Context, in settleInput) error {
	p := w.prune
	if !p.computes() {
		return nil
	}
	name := rbacgrant.ObjectName(in.release)
	mentioned := map[string]struct{}{}
	key := func(gvr schema.GroupVersionResource, ns, n string) string { return gvr.Resource + "|" + ns + "|" + n }
	mentioned[key(clusterRolesGVR, "", name)] = struct{}{}
	mentioned[key(clusterRoleBindingsGVR, "", name)] = struct{}{}
	if err := w.settleRole(ctx, clusterRolesGVR, "", name, in.want.Cluster, in); err != nil {
		return err
	}
	nss := make([]string, 0, len(in.want.Namespaced))
	for ns := range in.want.Namespaced {
		nss = append(nss, ns)
	}
	sort.Strings(nss)
	for _, ns := range nss {
		mentioned[key(rolesGVR, ns, name)] = struct{}{}
		mentioned[key(roleBindingsGVR, ns, name)] = struct{}{}
		if err := w.settleRole(ctx, rolesGVR, ns, name, in.want.Namespaced[ns], in); err != nil {
			return err
		}
	}
	ownerKey := rbacgrant.OwnerLabelKey(in.own.uid)
	for _, k := range ownedRBACKinds {
		list, err := w.resource(k.gvr, metav1.NamespaceAll).List(ctx, metav1.ListOptions{LabelSelector: ownerKey})
		if err != nil {
			return w.hold(ctx, "list_error", fmt.Errorf("listing %s owned by %s: %w", k.gvr.Resource, in.own.uid, err))
		}
		for i := range list.Items {
			u := &list.Items[i]
			if !rbacgrant.OwnedName(u.GetName()) || helmOwned(u) != nil {
				continue
			}
			if _, mine := u.GetLabels()[ownerKey]; !mine {
				continue
			}
			if _, ok := mentioned[key(k.gvr, u.GetNamespace(), u.GetName())]; ok {
				continue
			}
			if err := w.releaseOne(ctx, k.gvr, k.kind, u, in.own, p.liveness, p.writes()); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *grantWriter) hold(ctx context.Context, reason string, err error) error {
	w.prune.tell(ctx, pruneHeld, reason, 1)
	return fmt.Errorf("stale-rule prune held (%s): %w", reason, err)
}

func (w *grantWriter) settleRole(ctx context.Context, gvr schema.GroupVersionResource, ns, name string, computed []rbacv1.PolicyRule, in settleInput) error {
	p := w.prune
	cli := w.resource(gvr, ns)
	u, err := cli.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return w.hold(ctx, "read_error", fmt.Errorf("reading %s %s: %w", gvr.Resource, describeObject(ns, name), err))
	}
	if helmOwned(u) != nil {
		p.tell(ctx, pruneHeld, "helm_owned", 1)
		return nil
	}
	existing, err := rulesOfObject(u)
	if err != nil {
		return w.hold(ctx, "unreadable_object", err)
	}
	res := rbacgrant.Plan(ctx, rbacgrant.PlanInput{
		Self: string(in.own.uid), Ref: in.own.ref, Labels: u.GetLabels(), Annotations: u.GetAnnotations(),
		Rules: existing, Computed: computed, Settle: true, Digest: in.digest, Liveness: p.liveness,
	})
	if res.Held != "" {
		p.tell(ctx, pruneHeld, res.Held, 1)
	}
	changed := !sameRuleList(res.Rules, existing) || !sameMap(res.Labels, u.GetLabels()) || !sameMap(res.Annotations, u.GetAnnotations())
	if res.Removed > 0 && !p.writes() {
		p.tell(ctx, pruneWouldRemove, "", res.Removed)
	}
	if !changed || !p.writes() {
		return nil
	}
	upd := u.DeepCopy()
	if err := setObjectRules(upd, res.Rules); err != nil {
		return w.hold(ctx, "unwritable_object", err)
	}
	upd.SetLabels(res.Labels)
	upd.SetAnnotations(res.Annotations)
	if _, err := cli.Update(ctx, upd, metav1.UpdateOptions{FieldManager: rbacgrant.FieldManager}); err != nil {
		reason := "update_error"
		if apierrors.IsConflict(err) {
			reason = "update_conflict"
		}
		return w.hold(ctx, reason, fmt.Errorf("updating %s %s: %w", gvr.Resource, describeObject(ns, name), err))
	}
	w.wrote(ctx, kindOf(gvr), "prune")
	if res.Removed > 0 {
		p.tell(ctx, pruneRemoved, "", res.Removed)
	}
	return nil
}

func kindOf(gvr schema.GroupVersionResource) string {
	switch gvr.Resource {
	case "clusterroles":
		return "ClusterRole"
	case "roles":
		return "Role"
	case "clusterrolebindings":
		return "ClusterRoleBinding"
	}
	return "RoleBinding"
}

// releaseOne releases own from an object it owns: the owner label always; on a Role or ClusterRole also
// the owner's annotation and the rules only it claimed; the object is deleted, with UID and resourceVersion
// preconditions, only when no owner remains. write false only tells what it would remove.
func (w *grantWriter) releaseOne(ctx context.Context, gvr schema.GroupVersionResource, kind string, u *unstructured.Unstructured,
	own ownerRef, live rbacgrant.Liveness, write bool) error {
	p := w.prune
	cli := w.resource(gvr, u.GetNamespace())
	isRole := gvr.Resource == "roles" || gvr.Resource == "clusterroles"
	ownerKey := rbacgrant.OwnerLabelKey(own.uid)
	labels := map[string]string{}
	for k, v := range u.GetLabels() {
		if k != ownerKey {
			labels[k] = v
		}
	}
	ann := u.GetAnnotations()
	var rules []rbacv1.PolicyRule
	removed := 0
	noOwner := rbacgrant.OtherOwners(u.GetLabels(), own.uid) == 0
	if isRole {
		existing, err := rulesOfObject(u)
		if err != nil {
			return w.hold(ctx, "unreadable_object", err)
		}
		res := rbacgrant.Plan(ctx, rbacgrant.PlanInput{
			Self: string(own.uid), Ref: own.ref, Labels: u.GetLabels(), Annotations: u.GetAnnotations(),
			Rules: existing, Departing: true, Settle: true, Liveness: live,
		})
		if res.Held != "" {
			p.tell(ctx, pruneHeld, res.Held, 1)
		}
		labels, ann, rules, removed, noOwner = res.Labels, res.Annotations, res.Rules, res.Removed, res.NoOwnerLeft
	}
	if removed > 0 && !write {
		p.tell(ctx, pruneWouldRemove, "", removed)
	}
	if !write {
		return nil
	}
	if noOwner {
		uidStr, rv := u.GetUID(), u.GetResourceVersion()
		err := cli.Delete(ctx, u.GetName(), metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uidStr, ResourceVersion: &rv}})
		if err != nil && !apierrors.IsNotFound(err) {
			return w.hold(ctx, "delete_error", fmt.Errorf("deleting %s %s: %w", kind, describeObject(u.GetNamespace(), u.GetName()), err))
		}
		w.wrote(ctx, kind, "delete")
		p.tell(ctx, pruneReleased, "deleted", 1)
		return nil
	}
	upd := u.DeepCopy()
	upd.SetLabels(labels)
	if isRole {
		if err := setObjectRules(upd, rules); err != nil {
			return w.hold(ctx, "unwritable_object", err)
		}
		upd.SetAnnotations(ann)
	}
	if _, err := cli.Update(ctx, upd, metav1.UpdateOptions{FieldManager: rbacgrant.FieldManager}); err != nil && !apierrors.IsNotFound(err) {
		reason := "update_error"
		if apierrors.IsConflict(err) {
			reason = "update_conflict"
		}
		return w.hold(ctx, reason, fmt.Errorf("releasing %s %s: %w", kind, describeObject(u.GetNamespace(), u.GetName()), err))
	}
	w.wrote(ctx, kind, "release")
	if removed > 0 {
		p.tell(ctx, pruneRemoved, "", removed)
	}
	p.tell(ctx, pruneReleased, "label", 1)
	return nil
}

// deployedStamp reads status.rbacDeployedDigest of the composition with ONE unstructured GET at prune time,
// and recomputes the grant digest from that LIVE composition (its generation) and the live definition (its
// UID, generation, chart). It returns the stamp and that live digest, or a reason when the stamp cannot be
// trusted: the composition is unreadable, is another object than the one the grant was computed for (UID),
// carries no stamp, its definition is unreadable, or its release holds an object the grant cannot delete.
//
// The digest the grant was computed for comes from a cached read. If the user has bumped the composition to
// generation N+1 since, the cdc may already have unioned N+1's rules while the stamp still names N; settling
// to N's rules then would remove them mid-upgrade. Requiring stamp == live digest == grant digest closes it.
func (r *rbacGranterReconciler) deployedStamp(ctx context.Context, gvr schema.GroupVersionResource, ns, name string, uid types.UID, in settleInput) (stamp, liveDigest, reason string) {
	u, err := r.dyn.Resource(gvr).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", "", "stamp_unreadable"
	}
	if u.GetUID() != uid {
		return "", "", "stamp_other_object"
	}
	v, _, _ := unstructured.NestedString(u.Object, "status", "rbacDeployedDigest")
	if v == "" {
		return "", "", "stamp_missing"
	}
	if !deletesManaged(in.want, u) {
		return "", "", "release_holds_object"
	}
	inputs := in.inputs
	inputs.CompositionGeneration = u.GetGeneration()
	if in.cdName != "" {
		cdu, err := r.dyn.Resource(cdGVR).Namespace(in.cdNamespace).Get(ctx, in.cdName, metav1.GetOptions{})
		if err != nil {
			return "", "", "definition_unreadable"
		}
		var cd compositiondefinitionsv1alpha1.CompositionDefinition
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(cdu.Object, &cd); err != nil {
			return "", "", "definition_unreadable"
		}
		inputs.DefinitionUID, inputs.DefinitionGeneration = string(cdu.GetUID()), cdu.GetGeneration()
		inputs.ChartURL, inputs.ChartVersion, inputs.ChartDigest = chartURL(&cd), chartVersion(&cd), chartDigest(&cd)
	}
	return v, rbacgrant.Digest(inputs), ""
}

// deletesManaged reports whether want allows deleting every object in the status.managed of the composition u. An
// entry that cannot be read counts as not covered.
func deletesManaged(want rbacgrant.Grant, u *unstructured.Unstructured) bool {
	managed, _, err := unstructured.NestedSlice(u.Object, "status", "managed")
	if err != nil {
		return false
	}
	for _, m := range managed {
		o, ok := m.(map[string]any)
		if !ok {
			return false
		}
		apiVersion, _ := o["apiVersion"].(string)
		resource, _ := o["resource"].(string)
		namespace, _ := o["namespace"].(string)
		name, _ := o["name"].(string)
		gv, err := schema.ParseGroupVersion(apiVersion)
		if err != nil {
			return false
		}
		deletes := func(r rbacv1.PolicyRule) bool {
			has := func(list []string, v string) bool { return slices.Contains(list, v) || slices.Contains(list, "*") }
			return has(r.APIGroups, gv.Group) && has(r.Resources, resource) && has(r.Verbs, "delete") &&
				(len(r.ResourceNames) == 0 || slices.Contains(r.ResourceNames, name))
		}
		if !slices.ContainsFunc(want.Cluster, deletes) && (namespace == "" || !slices.ContainsFunc(want.Namespaced[namespace], deletes)) {
			return false
		}
	}
	return true
}
