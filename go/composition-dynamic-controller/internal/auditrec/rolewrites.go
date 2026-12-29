package auditrec

import (
	"context"
	"errors"

	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/plumbing/kubeutil/content"
	"github.com/krateo-platformops/plumbing/kubeutil/observedclient"
	"github.com/krateo-platformops/plumbing/kubeutil/rbacdiff"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// The action literals of the writes to the roles and bindings that the controller derives for a composition. They are
// core-provider's, whose granter writes the same objects: one literal per controller action, whoever performs it.
const (
	ActionRBACApply  = "rbac.apply"
	ActionRBACDelete = "rbac.delete"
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

// RoleClient returns dyn with every write to a role or a binding recorded, caused by mg. Make one for each use: it
// holds a copy of the roles it reads. A nil Recorder returns dyn.
func (r *Recorder) RoleClient(dyn dynamic.Interface, mg *unstructured.Unstructured) dynamic.Interface {
	if r == nil {
		return dyn
	}
	cause := CauseOf(mg, r.resource)
	return observedclient.New(dyn, func(ctx context.Context, w observedclient.Write) { r.recordRoleWrite(ctx, w, cause) },
		rbacResource("roles"), rbacResource("rolebindings"), rbacResource("clusterroles"), rbacResource("clusterrolebindings"))
}

// recordRoleWrite writes one record for a write that changed what the object holds, or was refused.
//
//	stored nothing, or only metadata changed    counted unchanged, metadata_only
//	409 (also a create of an existing object)   counted conflict_retried: the next pass repeats it
//	404 on an update or a delete                counted already_gone
//	other errors                                failure, with the API server's status code
func (r *Recorder) recordRoleWrite(ctx context.Context, w observedclient.Write, cause audit.CauseRef) {
	action := ActionRBACApply
	if w.Verb == "delete" || w.Verb == "deletecollection" {
		action = ActionRBACDelete
	}
	switch {
	case apierrors.IsConflict(w.Err) || apierrors.IsAlreadyExists(w.Err):
		r.count(ctx, action, ExcludedConflictRetried, 1)
		return
	case apierrors.IsNotFound(w.Err) && w.Verb != "create": // on a create it is the namespace that is missing
		r.count(ctx, action, ExcludedAlreadyGone, 1)
		return
	case w.Unchanged:
		r.count(ctx, action, ExcludedUnchanged, 1)
		return
	}
	if w.Err == nil && w.Before != nil && w.After != nil {
		// A comparison that can't be made is a write whose effect is unknown, and is recorded.
		if changed, err := content.DiffersWith(w.Before, w.After, content.Keys{
			Annotations: audit.AuthorizationAnnotations(), Labels: audit.AuthorizationLabels()}); err == nil && !changed {
			r.count(ctx, action, ExcludedMetadataOnly, 1)
			return
		}
	}
	ev := audit.Event{
		Action: action, Verb: w.Verb, HTTPMethod: httpMethod(w.Verb), Outcome: audit.OutcomeSuccess,
		Group: w.Resource.Group, Version: w.Resource.Version, Resource: w.Resource.Resource, Kind: roleKinds[w.Resource],
		Namespace: w.Namespace, ObjectName: w.Name,
		Preview: r.preview(ctx, map[string]audit.Preview{}, w.Namespace), Cause: cause,
	}
	object := w.After
	if object == nil {
		object = w.Before
	}
	if object != nil {
		ev.ObjectUID = string(object.GetUID())
	}
	if w.Err != nil {
		ev.Outcome = audit.OutcomeFailure
		var st apierrors.APIStatus
		if errors.As(w.Err, &st) {
			ev.StatusCode = int(st.Status().Code)
		}
	} else {
		var rules *rbacdiff.Difference
		switch {
		case w.Verb == "create" && w.After != nil:
			rules = rbacdiff.OfObjects(nil, w.After)
		case w.Verb == "delete" && w.Before != nil:
			rules = rbacdiff.OfObjects(w.Before, nil)
		case w.Before != nil && w.After != nil:
			rules = rbacdiff.OfObjects(w.Before, w.After)
		}
		setRules(&ev, rules)
		if w.After != nil {
			ev.ObjectGeneration, ev.ObjectResourceVersion = w.After.GetGeneration(), w.After.GetResourceVersion()
		}
	}
	r.emitter.Emit(ctx, ev)
	r.written.Add(ctx, 1, metric.WithAttributes(attribute.String("action", ev.Action), attribute.String("outcome", ev.Outcome)))
}

// setRules puts what a write to a role gave and took into the record; when it is not known, the record marks it.
func setRules(ev *audit.Event, d *rbacdiff.Difference) {
	if d == nil {
		return
	}
	ev.AccessRulesAdded, ev.AccessRulesRemoved, ev.AccessRuleNamesChanged = d.Added, d.Removed, d.NamesChanged
	ev.AccessBasis = "result"
}
