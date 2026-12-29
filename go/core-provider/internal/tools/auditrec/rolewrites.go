package auditrec

import (
	"context"

	"github.com/krateo-platformops/plumbing/kubeutil/objectclient"
	"github.com/krateo-platformops/plumbing/kubeutil/observedclient"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

func rbacResource(r string) schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: rbacv1.GroupName, Version: "v1", Resource: r}
}

// roleKinds are the resources of the derived roles, with their kinds: a refused create returns no object to read it from.
var roleKinds = map[schema.GroupVersionResource]string{
	rbacResource("roles"):               "Role",
	rbacResource("rolebindings"):        "RoleBinding",
	rbacResource("clusterroles"):        "ClusterRole",
	rbacResource("clusterrolebindings"): "ClusterRoleBinding",
}

// RoleClient returns dyn with every write to a role or a binding recorded under the scope of its context, as
// RecordApply and RecordDelete do. Make one for each use: it holds a copy of the roles it reads.
func RoleClient(dyn dynamic.Interface) dynamic.Interface {
	return observedclient.New(dyn, func(ctx context.Context, w observedclient.Write) { recordRoleWrite(ctx, dyn, w) },
		rbacResource("roles"), rbacResource("rolebindings"), rbacResource("clusterroles"), rbacResource("clusterrolebindings"))
}

func recordRoleWrite(ctx context.Context, dyn dynamic.Interface, w observedclient.Write) {
	s, ok := scopeFrom(ctx)
	if !ok {
		return
	}
	action := ActionRBACApply
	if w.Verb == "delete" {
		action = ActionRBACDelete
	}
	// Whoever writes through this client does the pass again after a conflict, and after an object it wanted to make is there.
	if apierrors.IsConflict(w.Err) || apierrors.IsAlreadyExists(w.Err) {
		s.r.count(ctx, action, ExcludedConflictRetried)
		return
	}
	t := Target{GVR: w.Resource, Kind: roleKinds[w.Resource], Namespace: w.Namespace, Name: w.Name, Namespaces: LabelsFrom(dyn)}
	switch w.Verb {
	case "create":
		s.r.Apply(ctx, action, t, objectclient.ApplyResult{Op: objectclient.ApplyCreated, After: w.After}, w.Err, s.cause)
	case "delete":
		if apierrors.IsNotFound(w.Err) { // somebody else deleted it first
			s.r.count(ctx, action, ExcludedGone)
			return
		}
		s.r.Delete(ctx, action, t, objectclient.UninstallResult{Op: objectclient.UninstallDeleted, Before: w.Before}, w.Err, s.cause)
	default: // an update, a patch
		s.r.Apply(ctx, action, t, UpdateResult(w.Before, w.After, w.Err), w.Err, s.cause)
	}
}
