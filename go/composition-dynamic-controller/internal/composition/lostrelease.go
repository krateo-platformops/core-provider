package composition

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/auditrec"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/metrics"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/rbac"
	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

var definitionsGVR = schema.GroupVersionResource{Group: "core.krateo.io", Version: "v1alpha1", Resource: "compositiondefinitions"}

// Helm's own ownership annotations: the only evidence, once the release is gone, that an object is this
// composition's. The name alone is not: another application may have an object of the same name.
const (
	helmReleaseNameAnnotation      = "meta.helm.sh/release-name"
	helmReleaseNamespaceAnnotation = "meta.helm.sh/release-namespace"
	helmResourcePolicyAnnotation   = "helm.sh/resource-policy"
)

// helmKeeps reports whether Helm's uninstall leaves an object with these annotations. It compares "keep" without
// regard to case and surrounding space, and it leaves an object with any other value too (filterManifestsToKeep puts
// it in neither list). So the annotation alone decides: what Helm would leave is never deleted here.
func helmKeeps(annotations map[string]string) bool {
	_, ok := annotations[helmResourcePolicyAnnotation]
	return ok
}

// recordedChild is one entry of status.managed.
type recordedChild struct {
	gvr             schema.GroupVersionResource
	namespace, name string
}

func (c recordedChild) String() string {
	id := c.gvr.Resource
	if c.gvr.Group != "" {
		id += "." + c.gvr.Group
	}
	if c.namespace != "" {
		return id + " " + c.namespace + "/" + c.name
	}
	return id + " " + c.name
}

// recordedChildren reads status.managed. Absent is an empty list: nothing was ever installed, or nothing was
// recorded. An entry that cannot be read is an error, never one child fewer.
func recordedChildren(mg *unstructured.Unstructured) ([]recordedChild, error) {
	managed, _, err := unstructured.NestedSlice(mg.Object, "status", "managed")
	if err != nil {
		return nil, fmt.Errorf("reading status.managed: %w", err)
	}
	out := make([]recordedChild, 0, len(managed))
	for i, m := range managed {
		ref, _ := m.(map[string]any)
		gv, err := schema.ParseGroupVersion(stringField(ref, "apiVersion"))
		c := recordedChild{gvr: gv.WithResource(stringField(ref, "resource")), namespace: stringField(ref, "namespace"), name: stringField(ref, "name")}
		if err != nil || gv.Version == "" || c.gvr.Resource == "" || c.name == "" {
			return nil, fmt.Errorf("reading status.managed: entry %d names no object", i)
		}
		out = append(out, c)
	}
	return out, nil
}

// lostChild is a recorded child as it is in the cluster now.
type lostChild struct {
	recordedChild
	obj *unstructured.Unstructured
}

// lostChildren is what a teardown without a release found.
type lostChildren struct {
	ours    []lostChild   // carries this release's ownership marks
	kept    []string      // ours, and Helm leaves it (helmKeeps)
	notOurs []string      // the name is taken, by another release's object or by one without marks
	unread  []unreadChild // could not be read, which is not "gone"
}

type unreadChild struct {
	id  string
	err error
}

func ids(unread []unreadChild) (out []string) {
	for _, u := range unread {
		out = append(out, u.id)
	}
	return out
}

// findLostChildren reads every recorded child. Children in the composition's own namespace are left out when
// that namespace is being deleted: Kubernetes deletes them, and the rights to read them may be gone already.
func (h *handler) findLostChildren(ctx context.Context, dyn dynamic.Interface, mg *unstructured.Unstructured, releaseName string, children []recordedChild) (lostChildren, error) {
	ending, err := namespaceEnding(ctx, dyn, mg.GetNamespace())
	if err != nil {
		return lostChildren{}, err
	}
	var out lostChildren
	for _, c := range children {
		if ending && c.namespace == mg.GetNamespace() {
			continue
		}
		obj, gvr, err := h.readLostChild(ctx, dyn, c)
		if err != nil {
			out.unread = append(out.unread, unreadChild{id: c.String(), err: err})
			continue
		}
		if obj == nil {
			continue
		}
		c.gvr = gvr
		a := obj.GetAnnotations()
		switch {
		case a[helmReleaseNameAnnotation] != releaseName || a[helmReleaseNamespaceAnnotation] != mg.GetNamespace():
			out.notOurs = append(out.notOurs, c.String())
		case helmKeeps(a):
			out.kept = append(out.kept, c.String())
		default:
			out.ours = append(out.ours, lostChild{recordedChild: c, obj: obj})
		}
	}
	return out, nil
}

// readLostChild reads one child, at the version recorded or, when the cluster no longer serves that one, at a
// version it serves. A nil object is one the API server says does not exist, or whose kind it does not have.
func (h *handler) readLostChild(ctx context.Context, dyn dynamic.Interface, c recordedChild) (*unstructured.Unstructured, schema.GroupVersionResource, error) {
	obj, err := childInterface(dyn, c.gvr, c.namespace).Get(ctx, c.name, metav1.GetOptions{})
	if err == nil || !apierrors.IsNotFound(err) {
		return obj, c.gvr, err
	}
	if !pathNotServed(err) {
		return nil, c.gvr, nil
	}
	// The version is not served, which says nothing about the object. Ask the API server, not the cache.
	apimeta.MaybeResetRESTMapper(h.mapper)
	served, merr := h.mapper.ResourceFor(schema.GroupVersionResource{Group: c.gvr.Group, Resource: c.gvr.Resource})
	switch {
	case apimeta.IsNoMatchError(merr):
		return nil, c.gvr, nil // the kind is gone, and its objects with it
	case merr != nil:
		return nil, c.gvr, merr
	case served == c.gvr:
		return nil, c.gvr, err // served again since; the next pass reads it
	}
	obj, err = childInterface(dyn, served, c.namespace).Get(ctx, c.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) && !pathNotServed(err) {
		return nil, served, nil
	}
	return obj, served, err
}

// pathNotServed reports whether a 404 is about the path and not about the object. A 404 about an object names
// it. One about the path is plain text, which client-go marks as unexpected and gives the requested name, or a
// Status without a name, depending on the API server's version.
func pathNotServed(err error) bool {
	if _, ok := apierrors.StatusCause(err, metav1.CauseTypeUnexpectedServerResponse); ok {
		return true
	}
	var s apierrors.APIStatus
	return !errors.As(err, &s) || s.Status().Details == nil || s.Status().Details.Name == ""
}

func childInterface(dyn dynamic.Interface, gvr schema.GroupVersionResource, namespace string) dynamic.ResourceInterface {
	if namespace == "" {
		return dyn.Resource(gvr)
	}
	return dyn.Resource(gvr).Namespace(namespace)
}

// namespaceEnding reports whether ns is being deleted or gone.
func namespaceEnding(ctx context.Context, dyn dynamic.Interface, ns string) (bool, error) {
	o, err := dyn.Resource(corev1.SchemeGroupVersion.WithResource("namespaces")).Get(ctx, ns, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading whether namespace %s is being deleted: %w", ns, err)
	}
	return o.GetDeletionTimestamp() != nil, nil
}

// teardownWithoutRelease deletes what a composition installed when its Helm release is gone. Reading "no
// release" as "nothing to uninstall" left everything outside the composition's namespace behind for good.
//
// The same state is left by our own uninstall when the pass ended before the finalizer was removed. Then
// nothing of ours is found, and this returns without needing the definition.
//
// It deletes what still carries this release's ownership marks, with the uid it read as a precondition. A
// child it cannot read or delete fails the pass, so the finalizer stays: that is not "gone". stay is true when
// the objects belong to a successor, and then nothing more is to be torn down.
func (h *handler) teardownWithoutRelease(ctx context.Context, mg *unstructured.Unstructured, dyn dynamic.Interface, hc helmconfig.Client, releaseName string, children []recordedChild, log logging.Logger) (stay bool, err error) {
	found, err := h.findLostChildren(ctx, dyn, mg, releaseName, children)
	if err != nil {
		return false, err
	}
	report := lostReport{kept: found.kept, notOurs: found.notOurs}
	forbidden := func(u unreadChild) bool { return apierrors.IsForbidden(u.err) }
	if slices.ContainsFunc(found.unread, forbidden) {
		// The grants go last, so without any the children were dealt with by an earlier pass, which ended
		// before the finalizer was removed. Nothing will ever read what is forbidden now; any other failure
		// may pass, and is asked again.
		owns, err := rbac.NewRBACInstaller(dyn).Owns(ctx, mg.GetUID())
		if err != nil {
			return false, err
		}
		if !owns {
			var again []unreadChild
			for _, u := range found.unread {
				if forbidden(u) {
					report.unchecked = append(report.unchecked, u.id)
				} else {
					again = append(again, u)
				}
			}
			found.unread = again
		}
	}
	report.unread = ids(found.unread)
	if len(found.ours) > 0 {
		why, unsure, err := h.lostChildrenStay(ctx, mg, dyn, hc, releaseName, log)
		if err != nil {
			return false, err
		}
		if why != "" {
			// What could not be read stays too, whatever it is: it is named and not waited for.
			stayed := lostReport{successor: why, unsure: unsure, left: slices.Concat(ids(found.unread), report.unchecked)}
			for _, c := range found.ours {
				stayed.left = append(stayed.left, c.String())
			}
			h.reportLost(ctx, mg, dyn, stayed, log)
			return true, nil
		}
	}

	waiting, failed, cause := h.deleteLost(ctx, dyn, mg, found.ours, &report, log)
	switch {
	case len(waiting) > 0:
		err = waitingForChildrenErr(waiting, drainedFor(waiting, time.Now()))
	case len(failed) > 0:
		err = fmt.Errorf("the Helm release %s is gone, and %d object(s) it installed could not be deleted (%s): %w", releaseName, len(failed), joinCap(failed, 3), cause)
	case len(found.unread) > 0:
		err = fmt.Errorf("the Helm release %s is gone, and %d object(s) it installed could not be read (%s): %w", releaseName, len(found.unread), joinCap(ids(found.unread), 3), found.unread[0].err)
	}
	report.unread = append(report.unread, failed...)
	if report.deleted > 0 || len(report.notOurs)+len(report.unread)+len(report.unfinished)+len(report.unchecked) > 0 {
		h.reportLost(ctx, mg, dyn, report, log)
	}
	return false, err
}

// lostChildrenStay says why the children must not be deleted, or "" when they may be: another composition
// holds the same release name, or the parent brings this composition back or replaces it. unsure is true when
// that is only what the versions say, and nobody can be asked.
func (h *handler) lostChildrenStay(ctx context.Context, mg *unstructured.Unstructured, dyn dynamic.Interface, hc helmconfig.Client, releaseName string, log logging.Logger) (why string, unsure bool, err error) {
	gvr, err := h.pluralizer.GVKtoGVR(mg.GroupVersionKind())
	if err != nil {
		return "", false, fmt.Errorf("resolving the composition's resource: %w", err)
	}
	same, err := dyn.Resource(gvr).Namespace(mg.GetNamespace()).List(ctx, metav1.ListOptions{LabelSelector: compositionMeta.ReleaseNameLabel + "=" + releaseName})
	if err != nil {
		return "", false, fmt.Errorf("looking for another composition with the release name %s: %w", releaseName, err)
	}
	for i := range same.Items {
		if o := &same.Items[i]; o.GetUID() != mg.GetUID() && o.GetDeletionTimestamp() == nil {
			return fmt.Sprintf("composition %s has the same release name", o.GetName()), false, nil
		}
	}
	pkg, err := h.locateForTeardown(log, mg)
	if err != nil {
		return "", false, err
	}
	next, why := h.successorOf(ctx, mg, pkg, hc, releaseName, log)
	switch next {
	case successorNone:
		return "", false, nil
	case successorUnsettled:
		return "", false, h.waitForParent(mg, why)
	default:
		return why, next == successorUnknown || next == successorGone, nil
	}
}

// deleteLost deletes objs: first those a provider has to finish (#108), because they may need the Secrets and
// accounts among the others, and the rest once they are gone or their grace is over. Within a pass it goes
// through the recorded order backwards, as helm does.
func (h *handler) deleteLost(ctx context.Context, dyn dynamic.Interface, mg *unstructured.Unstructured, objs []lostChild, report *lostReport, log logging.Logger) (waiting []pendingChild, failed []string, cause error) {
	background := metav1.DeletePropagationBackground
	remove := func(c lostChild) (asked bool) {
		uid := c.obj.GetUID()
		ri := childInterface(dyn, c.gvr, c.namespace)
		err := ri.Delete(ctx, c.name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}, PropagationPolicy: &background})
		if apierrors.IsConflict(err) && replaced(ctx, ri, c.name, uid) {
			h.audit.CountExcluded(ctx, auditrec.ActionUninstall, auditrec.ExcludedConflictRetried, 1)
		} else {
			h.audit.RecordChildDelete(ctx, auditrec.ActionUninstall, c.gvr, c.obj, err, mg)
		}
		if err == nil {
			report.deleted++
			return true
		}
		if !apierrors.IsNotFound(err) {
			failed = append(failed, c.String())
			if cause == nil {
				cause = err
			}
		}
		return false
	}

	var rest []lostChild
	for _, c := range objs {
		if !hasProviderFinalizer(c.obj.GetFinalizers()) || c.obj.GetAnnotations()[compositionMeta.AnnotationKeyTeardown] == compositionMeta.TeardownWithRelease {
			rest = append(rest, c)
			continue
		}
		p := pendingChild{id: c.String(), since: time.Now(), hasSince: true}
		if ts := c.obj.GetDeletionTimestamp(); ts != nil {
			p.since = ts.Time
		} else if !remove(c) {
			continue
		}
		waiting = append(waiting, p)
	}
	if len(waiting) > 0 {
		if drainedFor(waiting, time.Now()) < childTeardownGrace {
			return waiting, failed, cause
		}
		log.Info("Managed children did not finalize within the grace period; deleting the rest anyway, their remote state may be left behind",
			"pending", len(waiting), "children", pendingIDs(waiting), "grace", childTeardownGrace.String())
		for _, p := range waiting {
			report.unfinished = append(report.unfinished, p.id)
		}
	}
	for i := len(rest) - 1; i >= 0; i-- {
		if rest[i].obj.GetDeletionTimestamp() == nil {
			remove(rest[i])
		}
	}
	return nil, failed, cause
}

// rebindRBAC gives a composition that is being deleted its recorded grants back when they still name the
// ServiceAccount of an earlier controller. A chart that is refused, or cannot be read, does not give an answer to
// derive them from, and without them nothing outside the namespace can be read or deleted: the deletion never ended.
// A failure is only logged: the grants may be in place all the same, and what follows says what is missing.
func (h *handler) rebindRBAC(ctx context.Context, mg *unstructured.Unstructured, dyn dynamic.Interface, log logging.Logger) {
	if h.grant != nil {
		return // core-provider's granter writes them (#812)
	}
	n, err := rbac.NewRBACInstaller(h.audit.RoleClient(dyn, mg)).RebindOwned(ctx, mg.GetUID(), h.saNamespace, h.saName)
	if err != nil {
		log.Info("Could not rebind the recorded RBAC before teardown", "error", err.Error())
	}
	if n > 0 {
		log.Info("Rebound the recorded RBAC to this controller's ServiceAccount", "bindings", n)
	}
}

// releaseOwnedRBAC releases the RBAC objects that record this composition as an owner.
func (h *handler) releaseOwnedRBAC(ctx context.Context, mg *unstructured.Unstructured, dyn dynamic.Interface) error {
	if _, err := rbac.NewRBACInstaller(h.audit.RoleClient(dyn, mg)).UninstallOwned(ctx, mg.GetUID()); err != nil {
		return fmt.Errorf("releasing rbac owned by %s/%s: %w", mg.GetNamespace(), mg.GetName(), err)
	}
	return nil
}

// lostReport is what one pass of a teardown without a release did.
type lostReport struct {
	deleted    int
	kept       []string
	notOurs    []string
	unread     []string // not read or not deleted; asked again
	unchecked  []string // the rights to read them are released already, so an earlier pass had come to its end
	unfinished []string // being deleted, past the grace
	successor  string   // why all the objects stay
	left       []string // which, with successor
	unsure     bool     // the successor is only what the versions say
}

// message is read word for word by a person, in an event of at most 1024 bytes: what stayed first, by name, and
// what to do about it. The log has all the names.
func (r lostReport) message(mg *unstructured.Unstructured) string {
	of := fmt.Sprintf("Composition %s/%s (%s)", mg.GetNamespace(), mg.GetName(), mg.GetKind())
	if r.successor != "" {
		msg := fmt.Sprintf("%s was deleted after its Helm release was gone. Its %d object(s) stay", of, len(r.left))
		if r.unsure {
			return msg + fmt.Sprintf(", because it is not known whether it was removed or replaced (%s); check whose they are, and delete them by hand if nobody needs them: %s", r.successor, joinCap(r.left, 5))
		}
		return msg + ": " + r.successor
	}
	msg := of + " was deleted after its Helm release was gone."
	if len(r.unread) > 0 {
		msg = of + " is being deleted, and its Helm release is gone."
	}
	for _, part := range []struct {
		names []string
		what  string
	}{
		{r.unread, "could not be read or deleted; this is tried again, and the composition stays until it works"},
		{r.notOurs, "stay, because they do not carry this release's marks; delete them by hand if nobody needs them"},
		{r.unfinished, "did not finish their deletion in time; check what they manage outside the cluster"},
		{r.kept, "stay, as their chart asks"},
		{r.unchecked, "could not be looked at again, because this composition's rights are released already, which is the last step of a deletion; look for them if in doubt"},
	} {
		if len(part.names) > 0 {
			msg += fmt.Sprintf(" %d object(s) %s: %s.", len(part.names), part.what, joinCap(part.names, 5))
		}
	}
	return msg + fmt.Sprintf(" %d object(s) were deleted now. The chart's delete hooks may not have run", r.deleted)
}

// reportLost writes r to the log, the metric and, as an event, on the CompositionDefinition: the composition is
// about to go, and its namespace takes no new events while it is being deleted.
func (h *handler) reportLost(ctx context.Context, mg *unstructured.Unstructured, dyn dynamic.Interface, r lostReport, log logging.Logger) {
	m := metrics.FromContext(ctx)
	m.AddTeardownWithoutRelease(ctx, "deleted", r.deleted)
	m.AddTeardownWithoutRelease(ctx, "kept", len(r.kept))
	m.AddTeardownWithoutRelease(ctx, "not_ours", len(r.notOurs))
	m.AddTeardownWithoutRelease(ctx, "failed", len(r.unread))
	m.AddTeardownWithoutRelease(ctx, "unchecked", len(r.unchecked))
	m.AddTeardownWithoutRelease(ctx, "unfinished", len(r.unfinished))
	m.AddTeardownWithoutRelease(ctx, "successor", len(r.left))
	msg := r.message(mg)
	log.Info(msg, "notOurs", strings.Join(r.notOurs, ", "), "failed", strings.Join(r.unread, ", "), "unchecked", strings.Join(r.unchecked, ", "), "unfinished", strings.Join(r.unfinished, ", "), "left", strings.Join(r.left, ", "))

	l := mg.GetLabels()
	ns, name := l[compositionMeta.CompositionDefinitionNamespaceLabel], l[compositionMeta.CompositionDefinitionNameLabel]
	if ns == "" || name == "" {
		return
	}
	cd, err := dyn.Resource(definitionsGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		log.Info("The definition cannot be read, so this is only in the log", "definition", ns+"/"+name, "error", err.Error())
		return
	}
	// Events that differ only in their text become one, with the first text. The related object keeps those of
	// the definition's other compositions apart.
	about := event.WithRelated(mg)
	if r.unsure || len(r.notOurs)+len(r.unread)+len(r.unfinished) > 0 {
		h.eventRecorder.Event(cd, event.Warning(reasonReleaseLost, "Delete", errors.New(msg), about))
		return
	}
	h.eventRecorder.Event(cd, event.Normal(reasonReleaseLost, "Delete", msg, about))
}
