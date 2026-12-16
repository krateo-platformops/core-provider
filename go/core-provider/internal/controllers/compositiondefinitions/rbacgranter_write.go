package compositiondefinitions

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/controllers/compositiondefinitions/helpers/getters"
	"github.com/krateo-platformops/core-provider/internal/tools/clusterkube"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/core-provider/internal/tools/rbacgrant"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

// The RBAC granter, WRITE mode (#812 stage 2, PR 3).
//
// What it does, per composition, after the shadow pass has computed what to grant and compared it:
//
//   - ADOPTS by union-only Update. The cdc wrote <release>-krateo-rbac first, with the same names, so the
//     granter finds the object and ADDS what is missing: rules, subjects, owner label. It never removes a
//     rule, a subject or a label (removing stale rules is #814, behind rbacGranter.prune and the deployed
//     stamp: rbacgranter_prune.go). A rule only the cdc holds survives.
//   - LABELS everything it writes with the owner key of the composition (#402), the cdc's own label.
//   - WRITES THE MARKER LAST, on the ClusterRole, after every Role and binding exists: the commit the
//     cdc's wait path (#821) reads. A refused grant writes only the marker (state Refused), never a rule.
//   - REVOKES by owner label when the composition is gone (revoke.go), never while it exists.
//   - RE-SUBJECTS as part of the same reconcile: the subject it ensures is the ServiceAccount that
//     serves the composition's Kind and version (the pool's, or the per-version one), added to the
//     binding's subjects beside any existing one.
//
// WHAT IT WILL NOT DO. It does not create Namespaces (the cdc creates those for a chart that names one,
// with rules about foreign owners; a Role into a namespace that does not exist yet is "not yet", no marker,
// a retry). It does not write for a remote definition (decision 1): the caller skips those before any
// call here. It does not write when it cannot read: a failed read is an error and writes nothing.

// grantRefusal is a refusal the granter itself reached while writing: an object it must not touch.
type grantRefusal struct{ msg string }

func (e *grantRefusal) Error() string { return e.msg }

// namespacePending is a Role that could not be created because its namespace does not exist (yet).
type namespacePending struct{ namespaces []string }

func (e *namespacePending) Error() string {
	return "namespace not found, so its Role cannot be granted yet: " + strings.Join(e.namespaces, ", ")
}

var (
	clusterRoleBindingsGVR = schema.GroupVersionResource{Group: rbacv1.GroupName, Version: "v1", Resource: "clusterrolebindings"}
	roleBindingsGVR        = schema.GroupVersionResource{Group: rbacv1.GroupName, Version: "v1", Resource: "rolebindings"}
)

// grantWriter performs the granter's writes through a dynamic client.
type grantWriter struct {
	dyn dynamic.Interface
	// onWrite is told of every object persisted, by kind and verb (a metric); may be nil.
	onWrite func(ctx context.Context, kind, verb string)
	// prune is #814's provenance and stale-rule removal; nil, or mode off, is the union-only writer as before.
	prune *granterPrune
}

func (w *grantWriter) resource(gvr schema.GroupVersionResource, ns string) dynamic.ResourceInterface {
	if ns == "" {
		return w.dyn.Resource(gvr)
	}
	return w.dyn.Resource(gvr).Namespace(ns)
}

func (w *grantWriter) wrote(ctx context.Context, kind, verb string) {
	if w.onWrite != nil {
		w.onWrite(ctx, kind, verb)
	}
}

func helmOwned(u *unstructured.Unstructured) error {
	if rel := u.GetAnnotations()[rbacgrant.HelmReleaseAnnotation]; rel != "" {
		return &grantRefusal{msg: fmt.Sprintf("%s %s is owned by helm release %q, so anything written there would be reverted by that release's next apply",
			u.GetKind(), describeObject(u.GetNamespace(), u.GetName()), rel)}
	}
	return nil
}

func describeObject(ns, name string) string {
	if ns == "" {
		return name
	}
	return ns + "/" + name
}

// applyRole creates the Role or ClusterRole, or unions into the one that exists. changed reports a
// persisted write. A failed GET other than NotFound is returned and NOTHING is created: an unreadable
// object is not an absent one.
func (w *grantWriter) applyRole(ctx context.Context, clusterScoped bool, ns, name string, lbls map[string]string, rules []rbacv1.PolicyRule, own *ownerRef) (changed bool, err error) {
	gvr, kind := rolesGVR, "Role"
	if clusterScoped {
		gvr, kind, ns = clusterRolesGVR, "ClusterRole", ""
	}
	cli := w.resource(gvr, ns)
	cur, err := cli.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		var obj any
		meta := metav1.ObjectMeta{Name: name, Namespace: ns, Labels: lbls}
		w.withProvenance(&meta, own, rules) // #814
		if clusterScoped {
			obj = &rbacv1.ClusterRole{TypeMeta: metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: kind}, ObjectMeta: meta, Rules: rules}
		} else {
			obj = &rbacv1.Role{TypeMeta: metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: kind}, ObjectMeta: meta, Rules: rules}
		}
		m, cerr := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
		if cerr != nil {
			return false, cerr
		}
		if _, err := cli.Create(ctx, &unstructured.Unstructured{Object: m}, metav1.CreateOptions{FieldManager: rbacgrant.FieldManager}); err != nil {
			return false, wrapCreate(kind, ns, name, err)
		}
		w.wrote(ctx, kind, "create")
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("getting %s %s: %w", kind, describeObject(ns, name), err)
	}
	if err := helmOwned(cur); err != nil {
		return false, err
	}

	var curRules []rbacv1.PolicyRule
	if clusterScoped {
		var cr rbacv1.ClusterRole
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(cur.Object, &cr); err != nil {
			return false, fmt.Errorf("reading ClusterRole %s: %w", name, err)
		}
		curRules = cr.Rules
	} else {
		var r rbacv1.Role
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(cur.Object, &r); err != nil {
			return false, fmt.Errorf("reading Role %s: %w", describeObject(ns, name), err)
		}
		curRules = r.Rules
	}
	merged, ruleChanged := rbacgrant.UnionRules(curRules, rules)
	mergedLabels, labelChanged := rbacgrant.UnionLabels(cur.GetLabels(), lbls)
	var newAnn map[string]string
	annChanged := false
	if w.prune.provenanceOn() && own != nil {
		// #814, monotone: existing rules plus computed, the owner's claim as previous union new.
		plan := rbacgrant.Plan(ctx, rbacgrant.PlanInput{
			Self: string(own.uid), Ref: own.ref, Labels: cur.GetLabels(), Annotations: cur.GetAnnotations(),
			Rules: curRules, Computed: rules,
		})
		if plan.Held != "" {
			w.prune.tell(ctx, pruneHeld, plan.Held, 1)
		}
		merged, ruleChanged = plan.Rules, !sameRuleList(plan.Rules, curRules)
		mergedLabels, labelChanged = rbacgrant.UnionLabels(plan.Labels, lbls)
		labelChanged = labelChanged || !sameMap(mergedLabels, cur.GetLabels())
		newAnn, annChanged = plan.Annotations, !sameMap(plan.Annotations, cur.GetAnnotations())
	}
	if !ruleChanged && !labelChanged && !annChanged {
		return false, nil
	}
	upd := cur.DeepCopy()
	if annChanged {
		upd.SetAnnotations(newAnn)
	}
	if ruleChanged {
		list := make([]any, 0, len(merged))
		for _, r := range merged {
			m, cerr := runtime.DefaultUnstructuredConverter.ToUnstructured(&r)
			if cerr != nil {
				return false, cerr
			}
			list = append(list, m)
		}
		if err := unstructured.SetNestedSlice(upd.Object, list, "rules"); err != nil {
			return false, err
		}
	}
	upd.SetLabels(mergedLabels)
	if _, err := cli.Update(ctx, upd, metav1.UpdateOptions{FieldManager: rbacgrant.FieldManager}); err != nil {
		return false, fmt.Errorf("updating %s %s: %w", kind, describeObject(ns, name), err)
	}
	w.wrote(ctx, kind, "update")
	return true, nil
}

// applyBinding creates the binding, or unions its subjects and labels into the one that exists. The
// roleRef is immutable: an existing binding that names another role is a refusal, not an overwrite.
func (w *grantWriter) applyBinding(ctx context.Context, clusterScoped bool, ns, name string, lbls map[string]string, ref rbacv1.RoleRef, subjects []rbacv1.Subject) (changed bool, err error) {
	gvr, kind := roleBindingsGVR, "RoleBinding"
	if clusterScoped {
		gvr, kind, ns = clusterRoleBindingsGVR, "ClusterRoleBinding", ""
	}
	cli := w.resource(gvr, ns)
	cur, err := cli.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		meta := metav1.ObjectMeta{Name: name, Namespace: ns, Labels: lbls}
		var obj any
		if clusterScoped {
			obj = &rbacv1.ClusterRoleBinding{TypeMeta: metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: kind}, ObjectMeta: meta, RoleRef: ref, Subjects: subjects}
		} else {
			obj = &rbacv1.RoleBinding{TypeMeta: metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: kind}, ObjectMeta: meta, RoleRef: ref, Subjects: subjects}
		}
		m, cerr := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
		if cerr != nil {
			return false, cerr
		}
		if _, err := cli.Create(ctx, &unstructured.Unstructured{Object: m}, metav1.CreateOptions{FieldManager: rbacgrant.FieldManager}); err != nil {
			return false, wrapCreate(kind, ns, name, err)
		}
		w.wrote(ctx, kind, "create")
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("getting %s %s: %w", kind, describeObject(ns, name), err)
	}
	if err := helmOwned(cur); err != nil {
		return false, err
	}
	curRef, _, _ := unstructured.NestedMap(cur.Object, "roleRef")
	if curRef["kind"] != ref.Kind || curRef["name"] != ref.Name || curRef["apiGroup"] != ref.APIGroup {
		return false, &grantRefusal{msg: fmt.Sprintf("%s %s names role %v/%v, not %s/%s, and a roleRef cannot be changed",
			kind, describeObject(ns, name), curRef["kind"], curRef["name"], ref.Kind, ref.Name)}
	}
	var curSubjects []rbacv1.Subject
	if raw, found, _ := unstructured.NestedSlice(cur.Object, "subjects"); found {
		for _, s := range raw {
			m, ok := s.(map[string]any)
			if !ok {
				return false, fmt.Errorf("%s %s has a subject that is not an object", kind, describeObject(ns, name))
			}
			var sub rbacv1.Subject
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(m, &sub); err != nil {
				return false, fmt.Errorf("reading a subject of %s %s: %w", kind, describeObject(ns, name), err)
			}
			curSubjects = append(curSubjects, sub)
		}
	}
	merged, subChanged := rbacgrant.UnionSubjects(curSubjects, subjects)
	mergedLabels, labelChanged := rbacgrant.UnionLabels(cur.GetLabels(), lbls)
	if !subChanged && !labelChanged {
		return false, nil
	}
	upd := cur.DeepCopy()
	if subChanged {
		list := make([]any, 0, len(merged))
		for _, s := range merged {
			m, cerr := runtime.DefaultUnstructuredConverter.ToUnstructured(&s)
			if cerr != nil {
				return false, cerr
			}
			list = append(list, m)
		}
		if err := unstructured.SetNestedSlice(upd.Object, list, "subjects"); err != nil {
			return false, err
		}
	}
	upd.SetLabels(mergedLabels)
	if _, err := cli.Update(ctx, upd, metav1.UpdateOptions{FieldManager: rbacgrant.FieldManager}); err != nil {
		return false, fmt.Errorf("updating %s %s: %w", kind, describeObject(ns, name), err)
	}
	w.wrote(ctx, kind, "update")
	return true, nil
}

// terminatingNamespace is the apiserver's refusal to create content in a namespace being deleted. The
// grant there is moot, as for the cdc (#357): skipped, not failed.
type terminatingNamespace struct{ kind, ns, name string }

func (e *terminatingNamespace) Error() string {
	return fmt.Sprintf("namespace %s is terminating; %s %s not granted", e.ns, e.kind, e.name)
}

func wrapCreate(kind, ns, name string, err error) error {
	switch {
	case apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause):
		return &terminatingNamespace{kind: kind, ns: ns, name: name}
	case ns != "" && apierrors.IsNotFound(err):
		// A Create can only be NotFound because its namespace is.
		return &namespacePending{namespaces: []string{ns}}
	}
	return fmt.Errorf("creating %s %s: %w", kind, describeObject(ns, name), err)
}

// setMarker annotates the ClusterRole with the commit marker. The ClusterRole must exist (it is written
// first, even empty). It writes only when the annotations differ.
func (w *grantWriter) setMarker(ctx context.Context, name string, m rbacgrant.Marker) (changed bool, err error) {
	if err := m.Validate(); err != nil {
		return false, err
	}
	cli := w.dyn.Resource(clusterRolesGVR)
	cur, err := cli.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("getting ClusterRole %s to write its marker: %w", name, err)
	}
	if err := helmOwned(cur); err != nil {
		return false, err
	}
	ann, ch := rbacgrant.ApplyMarker(cur.GetAnnotations(), m)
	if !ch {
		return false, nil
	}
	upd := cur.DeepCopy()
	upd.SetAnnotations(ann)
	if _, err := cli.Update(ctx, upd, metav1.UpdateOptions{FieldManager: rbacgrant.FieldManager}); err != nil {
		return false, fmt.Errorf("writing the marker of ClusterRole %s: %w", name, err)
	}
	w.wrote(ctx, "ClusterRole", "marker")
	return true, nil
}

// grantInput is everything one write pass needs, all decided before the first write.
type grantInput struct {
	release string
	uid     types.UID
	want    rbacgrant.Grant
	// exceptions is what the approved exceptions of the release grant (#942, Exceptions.Grant). It is NOT part
	// of want: it is written to objects of its own (rbacgranter_exceptions.go), exactly, and the marker is
	// written after them.
	exceptions rbacgrant.Grant
	subject    rbacv1.Subject
	digest     string
	// ref is the composition's "<group>/<resource>/<namespace>/<name>", recorded in its provenance (#814).
	ref string
}

func (in grantInput) owner() *ownerRef { return &ownerRef{uid: in.uid, ref: in.ref} }

func (in grantInput) ownerLabels() map[string]string {
	return map[string]string{rbacgrant.OwnerLabelKey(in.uid): "true"}
}

// grant writes the Granted state: ClusterRole, ClusterRoleBinding, every Role and RoleBinding, and the
// marker last. A namespace that does not exist yet stops the marker, not the other namespaces. The
// result says what happened; err is non-nil when the marker was NOT written because something failed.
func (w *grantWriter) grant(ctx context.Context, in grantInput) (written int, err error) {
	name := rbacgrant.ObjectName(in.release)
	lbl := in.ownerLabels()
	count := func(ch bool) {
		if ch {
			written++
		}
	}

	ch, err := w.applyRole(ctx, true, "", name, lbl, in.want.Cluster, in.owner())
	count(ch)
	if err != nil {
		return written, err
	}
	ch, err = w.applyBinding(ctx, true, "", name, lbl,
		rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name}, []rbacv1.Subject{in.subject})
	count(ch)
	if err != nil {
		return written, err
	}

	var pending []string
	nss := make([]string, 0, len(in.want.Namespaced))
	for ns := range in.want.Namespaced {
		nss = append(nss, ns)
	}
	sort.Strings(nss)
	for _, ns := range nss {
		ch, err = w.applyRole(ctx, false, ns, name, lbl, in.want.Namespaced[ns], in.owner())
		count(ch)
		if err == nil {
			ch, err = w.applyBinding(ctx, false, ns, name, lbl,
				rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name}, []rbacv1.Subject{in.subject})
			count(ch)
		}
		var np *namespacePending
		var tn *terminatingNamespace
		switch {
		case err == nil:
		case errors.As(err, &np):
			pending = append(pending, np.namespaces...)
		case errors.As(err, &tn):
			// moot, as for the cdc: nothing to grant in a namespace that is going away
		default:
			return written, err
		}
	}
	// The exception grant, in objects of its own, before the marker: the marker is the commit the cdc's wait
	// path reads, so it must not appear before the grant the cdc waits for is complete (#942).
	n, excPending, err := w.applyExceptions(ctx, in.release, in.uid, in.exceptions, in.subject)
	written += n
	if err != nil {
		return written, err
	}
	for _, ns := range excPending {
		if !slices.Contains(pending, ns) {
			pending = append(pending, ns)
		}
	}
	if len(pending) > 0 {
		return written, &namespacePending{namespaces: pending}
	}
	ch, err = w.setMarker(ctx, name, rbacgrant.Marker{State: rbacgrant.GrantStateGranted, Digest: in.digest})
	count(ch)
	return written, err
}

// refuse writes the Refused state and NOTHING else of the grant: it makes sure the ClusterRole exists
// (empty if the cdc has not written it yet, because the marker lives on it) and annotates it. No rule,
// no binding, no Role.
func (w *grantWriter) refuse(ctx context.Context, release string, uid types.UID, digest, message string) (written int, err error) {
	name := rbacgrant.ObjectName(release)
	ch, err := w.applyRole(ctx, true, "", name, map[string]string{rbacgrant.OwnerLabelKey(uid): "true"}, nil, nil)
	if ch {
		written++
	}
	if err != nil {
		return written, err
	}
	ch, err = w.setMarker(ctx, name, rbacgrant.Marker{State: rbacgrant.GrantStateRefused, Digest: digest, Message: message})
	if ch {
		written++
	}
	return written, err
}

// refusalMessage names the rules the clamp refused, for the marker. The wording is for people; a reader
// branches on grant-state (docs/design/rbac-grant-contract.md).
func refusalMessage(release string, refusals []rbacgrant.Refusal) string {
	var parts []string
	for _, r := range refusals {
		if !r.Excepted {
			parts = append(parts, r.String())
		}
	}
	return fmt.Sprintf("release %s: the chart renders a wildcard on the rbac or composition API group and no approved exception names it (cdcRBACPolicy.exceptions): %s",
		release, strings.Join(parts, "; "))
}

// controllerSubject is the ServiceAccount that serves the composition's Kind and version: the pool's
// when the definition that runs the controller is in a pool, else <resource>-<version>, in the namespace
// the controller runs in. It is computed from the same functions the deploy path uses. Any failure to
// decide is an error: the granter writes no binding for a subject it cannot name.
func (r *rbacGranterReconciler) controllerSubject(ctx context.Context, cd *compositiondefinitionsv1alpha1.CompositionDefinition, gvk schema.GroupVersionKind) (rbacv1.Subject, error) {
	cds, err := getters.GetCompositionDefinitionsWithVersion(ctx, r.kube, gvk)
	if err != nil {
		return rbacv1.Subject{}, err
	}
	runner := cd
	if owner := electControllerOwner(cd, cds); owner != nil {
		runner = owner
	}
	if clusterkube.IsRemote(runner.Spec.Deploy) {
		return rbacv1.Subject{}, fmt.Errorf("definition %s/%s runs on a remote target; the granter does not name its controller", runner.Namespace, runner.Name)
	}
	ns := controllerNamespace(runner)
	if ns == "" {
		return rbacv1.Subject{}, errNoManagementNamespace
	}
	if p := poolOf(runner); p != "" {
		sa := deploy.PoolServiceAccount(p, ns)
		return rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: sa.Name, Namespace: sa.Namespace}, nil
	}
	res := runner.Status.Resource
	if res == "" {
		res = cd.Status.Resource
	}
	if res == "" {
		return rbacv1.Subject{}, errors.New("the definition has no status.resource yet, so the controller's ServiceAccount cannot be named")
	}
	return rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Namespace: ns,
		Name: deploy.ControllerServiceAccountName(gvk.GroupVersion().WithResource(res))}, nil
}

// ---- revocation -------------------------------------------------------------------------------------

var ownedRBACKinds = []struct {
	gvr        schema.GroupVersionResource
	namespaced bool
	kind       string
}{
	{clusterRoleBindingsGVR, false, "ClusterRoleBinding"},
	{clusterRolesGVR, false, "ClusterRole"},
	{roleBindingsGVR, true, "RoleBinding"},
	{rolesGVR, true, "Role"},
}

// revokeResult counts what a revocation did.
type revokeResult struct{ Deleted, Released, SkippedForeign int }

// revoke releases uid's ownership of every derived RBAC object that records it: an object with no other
// owner is deleted, one other compositions also own keeps existing with only uid's key removed. It
// touches only objects that (a) carry uid's owner key and (b) have a platform-generated name
// (<release>-krateo-rbac); an object that carries the key under any other name is left alone and counted.
//
// A failed LIST is an error, never "none owned". A delete carries the resourceVersion it was decided on,
// so an owner added since turns it into a conflict and a retry, not into the loss of the new owner's RBAC.
func (w *grantWriter) revoke(ctx context.Context, uid types.UID) (revokeResult, error) {
	var res revokeResult
	if uid == "" {
		return res, errors.New("refusing to revoke for an empty composition UID: the selector would match nothing and read as \"nothing owned\"")
	}
	key := rbacgrant.OwnerLabelKey(uid)
	for _, k := range ownedRBACKinds {
		var lister dynamic.ResourceInterface = w.dyn.Resource(k.gvr)
		if k.namespaced {
			lister = w.dyn.Resource(k.gvr).Namespace(metav1.NamespaceAll)
		}
		list, err := lister.List(ctx, metav1.ListOptions{LabelSelector: key})
		if err != nil {
			return res, fmt.Errorf("listing %s owned by %s: %w", k.gvr.Resource, uid, err)
		}
		for i := range list.Items {
			u := &list.Items[i]
			if !rbacgrant.OwnedName(u.GetName()) {
				res.SkippedForeign++
				continue
			}
			if _, mine := u.GetLabels()[key]; !mine {
				// the selector matched and the object does not carry the key: a list that lies
				res.SkippedForeign++
				continue
			}
			cli := w.resource(k.gvr, u.GetNamespace())
			// #814: a Role or ClusterRole this owner leaves also loses its provenance annotation and the rules
			// only it claimed. Mode on does all of it in one Update; mode report only tells and then releases
			// as before.
			if (k.kind == "Role" || k.kind == "ClusterRole") && rbacgrant.OtherOwners(u.GetLabels(), uid) > 0 &&
				w.prune.computes() && helmOwned(u) == nil {
				if err := w.releaseOne(ctx, k.gvr, k.kind, u, ownerRef{uid: uid}, nil, w.prune.writes()); err != nil {
					return res, err
				}
				if w.prune.writes() {
					res.Released++
					continue
				}
			}
			if rbacgrant.OtherOwners(u.GetLabels(), uid) > 0 {
				lbls := u.GetLabels()
				delete(lbls, key)
				upd := u.DeepCopy()
				upd.SetLabels(lbls)
				if _, err := cli.Update(ctx, upd, metav1.UpdateOptions{FieldManager: rbacgrant.FieldManager}); err != nil && !apierrors.IsNotFound(err) {
					return res, fmt.Errorf("releasing %s %s (still owned by others): %w", k.kind, describeObject(u.GetNamespace(), u.GetName()), err)
				}
				w.wrote(ctx, k.kind, "release")
				res.Released++
				continue
			}
			uidStr, rv := u.GetUID(), u.GetResourceVersion()
			err := cli.Delete(ctx, u.GetName(), metav1.DeleteOptions{
				Preconditions: &metav1.Preconditions{UID: &uidStr, ResourceVersion: &rv},
			})
			if err != nil && !apierrors.IsNotFound(err) {
				return res, fmt.Errorf("deleting %s %s: %w", k.kind, describeObject(u.GetNamespace(), u.GetName()), err)
			}
			w.wrote(ctx, k.kind, "delete")
			res.Deleted++
		}
	}
	return res, nil
}

// compositionGone confirms, with a LIVE read, that no composition with uid exists at that name any more.
// A failed read is an error: not knowing is not "gone".
func compositionGone(ctx context.Context, dyn dynamic.Interface, gvr schema.GroupVersionResource, ns, name string, uid types.UID) (bool, error) {
	u, err := dyn.Resource(gvr).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return u.GetUID() != uid, nil
}
