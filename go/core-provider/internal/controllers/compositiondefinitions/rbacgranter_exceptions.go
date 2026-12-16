package compositiondefinitions

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/krateo-platformops/core-provider/internal/tools/rbacgrant"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

// The exception grant's objects (#942). See rbacgrant/exceptionsobjects.go for why they exist apart from
// <release>-krateo-rbac: the shared objects carry one provenance claim per composition, written by both the
// granter and the cdc, so a rule only the granter adds there is removed and re-added on every pass once
// pruning is on.
//
// What this file does, per release, in write mode:
//
//   - WRITES EXACTLY the current grant (rbacgrant.Exceptions.Grant), never a union: the grant is a pure
//     function of the configured exception list, and only the granter writes these objects, so nothing else
//     can hold a rule this pass does not know of. A removed exception removes its rule on the next pass.
//   - DELETES every exception object the grant no longer needs: the whole set when the grant is empty, and a
//     namespace's Role and RoleBinding when the grant no longer reaches that namespace.
//   - LABELS them with the exception owner key of the composition, not the shared owner key, so the shared
//     revoke and #814's settle (which select by the shared key and by OwnedName) never see them.
//   - WRITES NO PROVENANCE annotation, ever.
//   - REFUSES an object of that name it did not write: one helm owns, or one without any exception owner
//     key. The shared objects are adopted by union; these are overwritten exactly, so adopting a foreign
//     object here would erase its rules.
//   - Is called BEFORE the commit marker, so the marker the cdc's wait path reads is written only after the
//     exception grant is in place (the marker's digest does not cover the exception list: see
//     docs/design/rbac-grant-contract.md).

// guardExceptionObject refuses an existing object of an exception name that the granter did not write.
func guardExceptionObject(u *unstructured.Unstructured) error {
	if err := helmOwned(u); err != nil {
		return err
	}
	if !rbacgrant.HasExceptionsOwner(u.GetLabels()) {
		return &grantRefusal{msg: fmt.Sprintf("%s %s exists and was not written by the granter (it has no %s<uid> label), so it is not overwritten",
			u.GetKind(), describeObject(u.GetNamespace(), u.GetName()), rbacgrant.ExceptionsOwnerLabelPrefix)}
	}
	return nil
}

// applyExceptionRole creates the Role or ClusterRole, or makes the one that exists hold EXACTLY rules.
func (w *grantWriter) applyExceptionRole(ctx context.Context, clusterScoped bool, ns, name string, lbls map[string]string, rules []rbacv1.PolicyRule) (changed bool, err error) {
	gvr, kind := rolesGVR, "Role"
	if clusterScoped {
		gvr, kind, ns = clusterRolesGVR, "ClusterRole", ""
	}
	cli := w.resource(gvr, ns)
	cur, err := cli.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		meta := metav1.ObjectMeta{Name: name, Namespace: ns, Labels: lbls}
		var obj any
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
	if err := guardExceptionObject(cur); err != nil {
		return false, err
	}
	curRules, err := rulesOfObject(cur)
	if err != nil {
		return false, fmt.Errorf("reading %s %s: %w", kind, describeObject(ns, name), err)
	}
	mergedLabels, labelChanged := rbacgrant.UnionLabels(cur.GetLabels(), lbls)
	if sameRuleList(curRules, rules) && !labelChanged {
		return false, nil
	}
	upd := cur.DeepCopy()
	if err := setObjectRules(upd, rules); err != nil {
		return false, err
	}
	upd.SetLabels(mergedLabels)
	if _, err := cli.Update(ctx, upd, metav1.UpdateOptions{FieldManager: rbacgrant.FieldManager}); err != nil {
		return false, fmt.Errorf("updating %s %s: %w", kind, describeObject(ns, name), err)
	}
	w.wrote(ctx, kind, "update")
	return true, nil
}

// applyExceptionBinding binds the exception role to the controller's subject. Subjects are added, never
// removed, as for the shared binding (a release name shared by two compositions of different Kinds names two
// controllers); a subject of a retired controller is a ServiceAccount that no longer exists, and the dangling
// binding sweep (danglingrbac.go) retires a binding whose every subject is one.
func (w *grantWriter) applyExceptionBinding(ctx context.Context, clusterScoped bool, ns, name string, lbls map[string]string, ref rbacv1.RoleRef, subject rbacv1.Subject) (bool, error) {
	gvr := roleBindingsGVR
	if clusterScoped {
		gvr, ns = clusterRoleBindingsGVR, ""
	}
	cur, err := w.resource(gvr, ns).Get(ctx, name, metav1.GetOptions{})
	switch {
	case err == nil:
		if err := guardExceptionObject(cur); err != nil {
			return false, err
		}
	case !apierrors.IsNotFound(err):
		return false, fmt.Errorf("getting binding %s: %w", describeObject(ns, name), err)
	}
	return w.applyBinding(ctx, clusterScoped, ns, name, lbls, ref, []rbacv1.Subject{subject})
}

// applyExceptions makes the exception objects of release hold exactly exc. pending lists namespaces whose
// Role could not be created because the namespace does not exist yet (no marker then, as for the shared Roles).
func (w *grantWriter) applyExceptions(ctx context.Context, release string, uid types.UID, exc rbacgrant.Grant, subject rbacv1.Subject) (written int, pending []string, err error) {
	name := rbacgrant.ExceptionsObjectName(release)
	lbl := map[string]string{rbacgrant.ExceptionsOwnerLabelKey(uid): "true"}
	count := func(ch bool) {
		if ch {
			written++
		}
	}

	if len(exc.Cluster) > 0 {
		ch, err := w.applyExceptionRole(ctx, true, "", name, lbl, exc.Cluster)
		count(ch)
		if err != nil {
			return written, nil, err
		}
		ch, err = w.applyExceptionBinding(ctx, true, "", name, lbl, rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name}, subject)
		count(ch)
		if err != nil {
			return written, nil, err
		}
	}
	wanted := map[string]struct{}{}
	nss := make([]string, 0, len(exc.Namespaced))
	for ns, rules := range exc.Namespaced {
		if len(rules) > 0 {
			nss = append(nss, ns)
			wanted[ns] = struct{}{}
		}
	}
	sort.Strings(nss)
	for _, ns := range nss {
		ch, err := w.applyExceptionRole(ctx, false, ns, name, lbl, exc.Namespaced[ns])
		count(ch)
		if err == nil {
			ch, err = w.applyExceptionBinding(ctx, false, ns, name, lbl, rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name}, subject)
			count(ch)
		}
		var np *namespacePending
		var tn *terminatingNamespace
		switch {
		case err == nil:
		case errors.As(err, &np):
			pending = append(pending, np.namespaces...)
		case errors.As(err, &tn):
		default:
			return written, pending, err
		}
	}

	// What the grant no longer needs. A failed list is an error: it is not "nothing stale".
	del, err := w.deleteStaleExceptionObjects(ctx, name, len(exc.Cluster) > 0, wanted)
	written += del
	return written, pending, err
}

// deleteStaleExceptionObjects deletes the release's exception objects that the grant no longer needs: the
// cluster pair unless keepCluster, and every namespaced pair outside keepNS.
func (w *grantWriter) deleteStaleExceptionObjects(ctx context.Context, name string, keepCluster bool, keepNS map[string]struct{}) (int, error) {
	deleted := 0
	for _, k := range ownedRBACKinds {
		var list *unstructured.UnstructuredList
		var err error
		if k.namespaced {
			list, err = w.dyn.Resource(k.gvr).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{FieldSelector: "metadata.name=" + name})
		} else {
			list, err = w.dyn.Resource(k.gvr).List(ctx, metav1.ListOptions{FieldSelector: "metadata.name=" + name})
		}
		if err != nil {
			return deleted, fmt.Errorf("listing %s named %s: %w", k.gvr.Resource, name, err)
		}
		for i := range list.Items {
			u := &list.Items[i]
			if u.GetName() != name {
				continue // a list that ignores the field selector
			}
			if k.namespaced {
				if _, keep := keepNS[u.GetNamespace()]; keep {
					continue
				}
			} else if keepCluster {
				continue
			}
			ok, err := w.deleteExceptionObject(ctx, k.gvr, k.kind, u)
			if err != nil {
				return deleted, err
			}
			if ok {
				deleted++
			}
		}
	}
	return deleted, nil
}

// deleteExceptionObject deletes one exception object, only when it is the granter's: a generated name, an
// exception owner key, not helm's. The delete carries the UID and resourceVersion it was decided on.
func (w *grantWriter) deleteExceptionObject(ctx context.Context, gvr schema.GroupVersionResource, kind string, u *unstructured.Unstructured) (bool, error) {
	if !rbacgrant.OwnedExceptionsName(u.GetName()) || !rbacgrant.HasExceptionsOwner(u.GetLabels()) || helmOwned(u) != nil {
		return false, nil
	}
	uid, rv := u.GetUID(), u.GetResourceVersion()
	err := w.resource(gvr, u.GetNamespace()).Delete(ctx, u.GetName(), metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}})
	if err != nil && !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("deleting %s %s: %w", kind, describeObject(u.GetNamespace(), u.GetName()), err)
	}
	w.wrote(ctx, kind, "delete")
	return true, nil
}

// revokeExceptions releases uid's exception owner key everywhere. An exception object with no other owner is
// deleted; one that a composition of the same release also owns keeps existing without uid's key (the grant is
// the same for every owner of a release, it is a function of the release alone). It touches only objects
// that carry uid's exception key AND a generated exception name. A failed LIST is an error, never "none owned".
func (w *grantWriter) revokeExceptions(ctx context.Context, uid types.UID) (revokeResult, error) {
	var res revokeResult
	if uid == "" {
		return res, errors.New("refusing to revoke exception objects for an empty composition UID")
	}
	key := rbacgrant.ExceptionsOwnerLabelKey(uid)
	for _, k := range ownedRBACKinds {
		var lister dynamic.ResourceInterface = w.dyn.Resource(k.gvr)
		if k.namespaced {
			lister = w.dyn.Resource(k.gvr).Namespace(metav1.NamespaceAll)
		}
		list, err := lister.List(ctx, metav1.ListOptions{LabelSelector: key})
		if err != nil {
			return res, fmt.Errorf("listing %s owned (exceptions) by %s: %w", k.gvr.Resource, uid, err)
		}
		for i := range list.Items {
			u := &list.Items[i]
			if _, mine := u.GetLabels()[key]; !mine || !rbacgrant.OwnedExceptionsName(u.GetName()) || helmOwned(u) != nil {
				res.SkippedForeign++
				continue
			}
			if rbacgrant.OtherExceptionsOwners(u.GetLabels(), uid) > 0 {
				lbls := u.GetLabels()
				delete(lbls, key)
				upd := u.DeepCopy()
				upd.SetLabels(lbls)
				if _, err := w.resource(k.gvr, u.GetNamespace()).Update(ctx, upd, metav1.UpdateOptions{FieldManager: rbacgrant.FieldManager}); err != nil && !apierrors.IsNotFound(err) {
					return res, fmt.Errorf("releasing %s %s (still owned by others): %w", k.kind, describeObject(u.GetNamespace(), u.GetName()), err)
				}
				w.wrote(ctx, k.kind, "release")
				res.Released++
				continue
			}
			if _, err := w.deleteExceptionObject(ctx, k.gvr, k.kind, u); err != nil {
				return res, err
			}
			res.Deleted++
		}
	}
	return res, nil
}

// shadowExceptions reads (live reads, nothing written) the exception objects of release and says how they
// compare with exc: "match", "absent" (none exist; fine when exc is empty), or "differs".
func (r *rbacGranterReconciler) shadowExceptions(ctx context.Context, release string, exc rbacgrant.Grant) (string, error) {
	name := rbacgrant.ExceptionsObjectName(release)
	read := func(gvr schema.GroupVersionResource, ns string) ([]rbacv1.PolicyRule, bool, error) {
		var cli dynamic.ResourceInterface = r.dyn.Resource(gvr)
		if ns != "" {
			cli = r.dyn.Resource(gvr).Namespace(ns)
		}
		u, err := cli.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, fmt.Errorf("getting %s %s: %w", gvr.Resource, describeObject(ns, name), err)
		}
		rules, err := rulesOfObject(u)
		return rules, true, err
	}
	anyFound, same := false, true
	check := func(gvr schema.GroupVersionResource, ns string, want []rbacv1.PolicyRule) error {
		got, found, err := read(gvr, ns)
		if err != nil {
			return err
		}
		anyFound = anyFound || found
		same = same && found == (len(want) > 0) && (!found || sameRuleList(got, want))
		return nil
	}
	if err := check(clusterRolesGVR, "", exc.Cluster); err != nil {
		return "", err
	}
	// Namespaces with a live Role but no wanted one are found by the list, not by the wanted set.
	roles, err := r.dyn.Resource(rolesGVR).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{FieldSelector: "metadata.name=" + name})
	if err != nil {
		return "", fmt.Errorf("listing Roles named %s: %w", name, err)
	}
	seen := map[string]struct{}{}
	for i := range roles.Items {
		if roles.Items[i].GetName() == name {
			seen[roles.Items[i].GetNamespace()] = struct{}{}
		}
	}
	for ns := range exc.Namespaced {
		seen[ns] = struct{}{}
	}
	for ns := range seen {
		if err := check(rolesGVR, ns, exc.Namespaced[ns]); err != nil {
			return "", err
		}
	}
	switch {
	case same && !anyFound:
		return "absent", nil
	case same:
		return "match", nil
	}
	return "differs", nil
}
