package compositiondefinitions

import (
	"context"

	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// enqueueForApiRefRole maps an apiRef Role or RoleBinding to the definition that wrote it, named by its
// labels, so ApiRefRBACComplete follows the Roles that exist instead of waiting for the next poll
// (#885 b).
func enqueueForApiRefRole(_ context.Context, obj client.Object) []reconcile.Request {
	l := obj.GetLabels()
	name, ns := l[deploy.ApiRefRBACDefinitionLabel], l[deploy.ApiRefRBACDefinitionNamespaceLabel]
	if name == "" || ns == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}}}
}

// apiRefRolePredicate passes a create, a delete, and an update that changes the plan digest the object
// carries or the labels that name its definition; any other update (a resourceVersion bump) says nothing
// about what exists.
func apiRefRolePredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return e.ObjectOld.GetAnnotations()[deploy.ApiRefRBACDigestAnnotation] != e.ObjectNew.GetAnnotations()[deploy.ApiRefRBACDigestAnnotation] ||
				e.ObjectOld.GetLabels()[deploy.ApiRefRBACDefinitionLabel] != e.ObjectNew.GetLabels()[deploy.ApiRefRBACDefinitionLabel] ||
				e.ObjectOld.GetLabels()[deploy.ApiRefRBACDefinitionNamespaceLabel] != e.ObjectNew.GetLabels()[deploy.ApiRefRBACDefinitionNamespaceLabel]
		},
	}
}
