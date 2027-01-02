// Package inspectorkinds keeps the ClusterRole that lets chart-inspector read the kinds of the cluster's CRDs.
//
// With chartInspector.kinds.mode "on" the chart gives chart-inspector the kinds of Kubernetes itself, by name. Which CRDs
// a cluster has the chart can't know, so core-provider writes them into a second role: one rule for each API group, with
// the plural names of its CRDs, for get, list and watch. Nothing else ever stands in it.
//
// The chart brings the binding, not the role, and the binding is the role's owner: when Helm removes it (mode off, an
// older chart, an uninstall) Kubernetes removes the role as well. With the role in the chart, each Helm upgrade would
// have a say about its rules.
package inspectorkinds

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/krateo-platformops/audit"
	"github.com/krateo-platformops/core-provider/internal/tools/auditrec"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// Mode is the chart value chartInspector.kinds.mode.
type Mode string

const (
	// Off: chart-inspector reads every kind, and nothing here runs.
	Off Mode = "off"
	// Report: chart-inspector still reads every kind. The role is kept already, so that a switch to On leaves no gap.
	Report Mode = "report"
	// On: chart-inspector reads the kinds of CRDs through this role only.
	On Mode = "on"
)

// ParseMode refuses anything that is not a mode, so that a typing error stops the start.
func ParseMode(s string) (Mode, error) {
	switch m := Mode(s); m {
	case "":
		return Off, nil
	case Off, Report, On:
		return m, nil
	}
	return "", fmt.Errorf("chartInspector.kinds.mode is %q, want off, report or on", s)
}

const (
	// RoleLabel marks the roles and bindings of chart-inspector that this mode adds; the chart's binding carries it too.
	RoleLabel = "core.krateo.io/chart-inspector-role"
	// RoleLabelCRDs is its value on this role and on the binding to it.
	RoleLabelCRDs = "crds"

	// gather is how long the first change waits for others: an operator or a whole platform brings its CRDs in one go,
	// and that is to be one write.
	gather = time.Second
	// resync looks again with nothing having changed.
	resync = 10 * time.Minute

	// MetricWrites counts the writes of the role by result: written or error.
	MetricWrites = "core_provider_inspector_kinds_role_writes_total"
)

var (
	rolesGVR    = schema.GroupVersionResource{Group: rbacv1.GroupName, Version: "v1", Resource: "clusterroles"}
	bindingsGVR = schema.GroupVersionResource{Group: rbacv1.GroupName, Version: "v1", Resource: "clusterrolebindings"}
	crdGVR      = apiextensionsv1.SchemeGroupVersion.WithResource("customresourcedefinitions")
	crdGVK      = apiextensionsv1.SchemeGroupVersion.WithKind("CustomResourceDefinition")

	verbs = []string{"get", "list", "watch"}
)

// kinds is a set of kinds by group and plural name.
type kinds = sets.Set[schema.GroupResource]

// Keeper keeps the role. The nil Keeper is mode off.
type Keeper struct {
	mode Mode
	// name is the name of the role, and of the chart's binding to it.
	name string
	// seen reads the CRDs, by metadata only, and this one role.
	seen   client.Reader
	dyn    dynamic.Interface
	meta   metadata.Interface
	audit  *auditrec.Recorder
	log    logging.Logger
	writes metric.Int64Counter

	// one write at a time: a definition that needs its kind and the events of the CRDs.
	mu sync.Mutex
}

// Options of Setup.
type Options struct {
	Mode Mode
	// Role is the name of the ClusterRole and of the chart's binding to it.
	Role  string
	Audit *auditrec.Recorder
	// SkipNameValidation is for tests that start several managers in one process.
	SkipNameValidation *bool
}

// Setup starts the keeper with mgr. nil with mode off: no controller, no watch, no call.
func Setup(mgr ctrl.Manager, o Options, log logging.Logger) (*Keeper, error) {
	if o.Mode == Off || o.Mode == "" {
		return nil, nil
	}
	if o.Role == "" {
		return nil, fmt.Errorf("chartInspector.kinds.mode is %q and the name of the ClusterRole is not set", o.Mode)
	}
	// A cache of its own: the manager's holds no ClusterRole, and this one holds a single role and a single binding.
	one := cache.ByObject{Field: fields.OneTermEqualSelector("metadata.name", o.Role)}
	crds := crdMetadata()
	c, err := cache.New(mgr.GetConfig(), cache.Options{
		Scheme: mgr.GetScheme(), Mapper: mgr.GetRESTMapper(), HTTPClient: mgr.GetHTTPClient(),
		ByObject: map[client.Object]cache.ByObject{
			&rbacv1.ClusterRole{}:        one,
			&rbacv1.ClusterRoleBinding{}: one,
			crds:                         {Transform: nameOnly},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("building the cache of CRDs: %w", err)
	}
	if err := mgr.Add(c); err != nil {
		return nil, err
	}
	dyn, err := dynamic.NewForConfig(mgr.GetConfig())
	if err != nil {
		return nil, err
	}
	meta, err := metadata.NewForConfig(mgr.GetConfig())
	if err != nil {
		return nil, err
	}
	writes, err := otel.GetMeterProvider().Meter("github.com/krateo-platformops/core-provider/inspectorkinds").Int64Counter(MetricWrites,
		metric.WithDescription("Writes of the ClusterRole with the kinds of CRDs that chart-inspector may read, by result: written or error."))
	if err != nil {
		return nil, err
	}
	k := &Keeper{mode: o.Mode, name: o.Role, seen: c, dyn: dyn, meta: meta, audit: o.Audit, writes: writes,
		log: log.WithValues("controller", "inspectorkinds", "mode", string(o.Mode), "role", o.Role)}

	err = ctrl.NewControllerManagedBy(mgr).
		Named("inspectorkinds").
		WithOptions(controller.Options{MaxConcurrentReconciles: 1, SkipNameValidation: o.SkipNameValidation}).
		// A CRD's name never changes and nothing else of it is used, so its updates say nothing.
		WatchesRawSource(source.Kind[client.Object](c, crds, k.onChange(false))).
		WatchesRawSource(source.Kind[client.Object](c, &rbacv1.ClusterRole{}, k.onChange(true))).
		WatchesRawSource(source.Kind[client.Object](c, &rbacv1.ClusterRoleBinding{}, k.onChange(true))).
		Complete(k)
	if err != nil {
		return nil, err
	}
	k.log.Info("keeping the ClusterRole with the kinds of CRDs that chart-inspector may read")
	return k, nil
}

func crdMetadata() *metav1.PartialObjectMetadata {
	m := &metav1.PartialObjectMetadata{}
	m.SetGroupVersionKind(crdGVK)
	return m
}

// nameOnly drops what the cache would hold for nothing: the annotations of a CRD can be as large as the CRD.
func nameOnly(in any) (any, error) {
	if m, ok := in.(*metav1.PartialObjectMetadata); ok {
		m.ManagedFields, m.Annotations, m.Labels = nil, nil, nil
	}
	return in, nil
}

// onChange asks for one pass, whatever changed, after gather: the changes of that time share it.
func (k *Keeper) onChange(updates bool) handler.EventHandler {
	type queue = workqueue.TypedRateLimitingInterface[reconcile.Request]
	ask := func(q queue) {
		q.AddAfter(reconcile.Request{NamespacedName: types.NamespacedName{Name: k.name}}, gather)
	}
	h := handler.Funcs{
		CreateFunc: func(_ context.Context, _ event.CreateEvent, q queue) { ask(q) },
		DeleteFunc: func(_ context.Context, _ event.DeleteEvent, q queue) { ask(q) },
	}
	if updates {
		h.UpdateFunc = func(_ context.Context, _ event.UpdateEvent, q queue) { ask(q) }
	}
	return h
}

// Reconcile makes the role hold the kinds of the CRDs there are.
func (k *Keeper) Reconcile(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
	return reconcile.Result{RequeueAfter: resync}, k.sync(ctx, nil)
}

// Ensure returns once the role holds kind, whose CRD was just written: a controller that is started now has its charts
// rendered by a chart-inspector that may read it. With Report a failure is only logged, because chart-inspector still
// reads every kind.
func (k *Keeper) Ensure(ctx context.Context, kind schema.GroupResource) error {
	if k == nil {
		return nil
	}
	var role rbacv1.ClusterRole
	if err := k.seen.Get(ctx, client.ObjectKey{Name: k.name}, &role); err == nil && kindsOf(role.Rules).Has(kind) {
		return nil
	}
	err := k.sync(ctx, &kind)
	if err != nil && k.mode != On {
		k.log.Info("chart-inspector's ClusterRole could not be written; with mode on no controller would be started for this kind", "kind", kind.String(), "error", err.Error())
		return nil
	}
	return err
}

// sync writes the role if it differs from what it should be. needed is a kind whose CRD the cache may not show yet.
func (k *Keeper) sync(ctx context.Context, needed *schema.GroupResource) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	err := retry.OnError(retry.DefaultRetry, func(err error) bool { return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) },
		func() error { return k.syncOnce(ctx, needed) })
	if err != nil {
		k.writes.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "error")))
		return fmt.Errorf("keeping ClusterRole %s with the kinds chart-inspector may read: %w", k.name, err)
	}
	return nil
}

func (k *Keeper) syncOnce(ctx context.Context, needed *schema.GroupResource) error {
	binding, err := k.dyn.Resource(bindingsGVR).Get(ctx, k.name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("reading the chart's ClusterRoleBinding to it: %w", err)
	}
	var live *rbacv1.ClusterRole
	roles := auditrec.RoleClient(k.dyn).Resource(rolesGVR)
	u, err := roles.Get(ctx, k.name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return fmt.Errorf("reading it: %w", err)
	default:
		live = &rbacv1.ClusterRole{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, live); err != nil {
			return fmt.Errorf("reading it: %w", err)
		}
		if live.Labels[RoleLabel] != RoleLabelCRDs {
			return fmt.Errorf("it exists and is not core-provider's: it has no label %s=%s; delete or rename it", RoleLabel, RoleLabelCRDs)
		}
	}

	want, err := k.seenKinds(ctx)
	if err != nil {
		return err
	}
	if needed != nil {
		want.Insert(*needed)
	}
	before := kinds{}
	if live != nil {
		before = kindsOf(live.Rules)
	}
	// The cache can lag behind the API server, and a right that is taken away too early stops applications. So a kind
	// goes only when the API server itself no longer lists its CRD.
	if missing := before.Difference(want); missing.Len() > 0 {
		there, err := k.liveKinds(ctx)
		if err != nil {
			return err
		}
		want = want.Union(missing.Intersection(there))
	}

	role := &rbacv1.ClusterRole{
		TypeMeta: metav1.TypeMeta{APIVersion: rbacv1.SchemeGroupVersion.String(), Kind: "ClusterRole"},
		ObjectMeta: metav1.ObjectMeta{Name: k.name, Labels: labelsOf(binding), OwnerReferences: []metav1.OwnerReference{{
			APIVersion: rbacv1.SchemeGroupVersion.String(), Kind: "ClusterRoleBinding", Name: binding.GetName(), UID: binding.GetUID(),
		}}},
		Rules: rulesFor(want),
	}
	if live != nil && reflect.DeepEqual(live.Rules, role.Rules) && live.AggregationRule == nil && reflect.DeepEqual(live.OwnerReferences, role.OwnerReferences) {
		return nil
	}

	ctx = k.scope(ctx, binding)
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(role)
	if err != nil {
		return err
	}
	if live == nil {
		_, err = roles.Create(ctx, &unstructured.Unstructured{Object: obj}, metav1.CreateOptions{})
	} else {
		out := &unstructured.Unstructured{Object: obj}
		out.SetResourceVersion(live.ResourceVersion)
		_, err = roles.Update(ctx, out, metav1.UpdateOptions{})
	}
	if err != nil {
		return fmt.Errorf("writing it with %d kinds: %w", want.Len(), err)
	}
	k.writes.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "written")))
	k.log.Info("wrote the ClusterRole with the kinds of CRDs that chart-inspector may read", "kinds", want.Len(),
		"added", want.Difference(before).Len(), "removed", before.Difference(want).Len())
	return nil
}

// scope names what the write is for in its audit record: the definition whose pass it is, else the chart's binding.
func (k *Keeper) scope(ctx context.Context, binding *unstructured.Unstructured) context.Context {
	if auditrec.HasScope(ctx) {
		return ctx
	}
	return auditrec.WithScope(ctx, k.audit, audit.CauseRef{Group: bindingsGVR.Group, Version: bindingsGVR.Version, Resource: bindingsGVR.Resource,
		Name: binding.GetName(), UID: string(binding.GetUID())})
}

// labelsOf are the chart's labels, as they stand on its binding, without Helm's own: Helm doesn't manage the role.
func labelsOf(binding *unstructured.Unstructured) map[string]string {
	l := maps.Clone(binding.GetLabels())
	if l == nil {
		l = map[string]string{}
	}
	delete(l, "helm.sh/chart")
	l["app.kubernetes.io/managed-by"] = "core-provider"
	l[RoleLabel] = RoleLabelCRDs
	return l
}

func (k *Keeper) seenKinds(ctx context.Context) (kinds, error) {
	list := &metav1.PartialObjectMetadataList{}
	list.SetGroupVersionKind(crdGVK.GroupVersion().WithKind(crdGVK.Kind + "List"))
	if err := k.seen.List(ctx, list); err != nil {
		return nil, fmt.Errorf("listing the CRDs: %w", err)
	}
	return kindsOfCRDs(list.Items), nil
}

func (k *Keeper) liveKinds(ctx context.Context) (kinds, error) {
	out := kinds{}
	o := metav1.ListOptions{Limit: 500}
	for {
		page, err := k.meta.Resource(crdGVR).List(ctx, o)
		if err != nil {
			return nil, fmt.Errorf("listing the CRDs: %w", err)
		}
		out = out.Union(kindsOfCRDs(page.Items))
		if o.Continue = page.Continue; o.Continue == "" {
			return out, nil
		}
	}
}

// kindsOfCRDs reads each kind from the CRD's name, which Kubernetes requires to be <plural>.<group>.
func kindsOfCRDs(crds []metav1.PartialObjectMetadata) kinds {
	out := kinds{}
	for i := range crds {
		if kind := schema.ParseGroupResource(crds[i].Name); isName(kind) {
			out.Insert(kind)
		}
	}
	return out
}

// isName keeps out of the role what is no plain name: "*" stands for every kind, "/" for an access path below one.
func isName(kind schema.GroupResource) bool {
	return kind.Resource != "" && kind.Group != "" && !strings.ContainsAny(kind.Resource+kind.Group, "*/")
}

// kindsOf are the kinds a role's rules allow to get, list and watch.
func kindsOf(rules []rbacv1.PolicyRule) kinds {
	out := kinds{}
	for _, r := range rules {
		if !sets.New(r.Verbs...).HasAll(verbs...) || len(r.ResourceNames) > 0 {
			continue
		}
		for _, g := range r.APIGroups {
			for _, res := range r.Resources {
				if kind := (schema.GroupResource{Group: g, Resource: res}); isName(kind) {
					out.Insert(kind)
				}
			}
		}
	}
	return out
}

// rulesFor is one rule for each group, in a fixed order. Without CRDs it is nil.
func rulesFor(want kinds) []rbacv1.PolicyRule {
	groups := map[string][]string{}
	for kind := range want {
		groups[kind.Group] = append(groups[kind.Group], kind.Resource)
	}
	var rules []rbacv1.PolicyRule
	for _, g := range slices.Sorted(maps.Keys(groups)) {
		slices.Sort(groups[g])
		rules = append(rules, rbacv1.PolicyRule{APIGroups: []string{g}, Resources: groups[g], Verbs: slices.Clone(verbs)})
	}
	return rules
}
