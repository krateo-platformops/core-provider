package compositiondefinitions

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/controllers/compositiondefinitions/helpers/getters"
	"github.com/krateo-platformops/core-provider/internal/tools/clusterkube"
	"github.com/krateo-platformops/core-provider/internal/tools/rbacgrant"
	"github.com/krateo-platformops/plumbing/labels"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// The RBAC granter, SHADOW mode (#812 stage 2, PR 2).
//
// Design: core-provider, not each composition-dynamic-controller (cdc), will create a composition's
// <release>-krateo-rbac roles and bindings, from chart-inspector's output. This is the first step: it
// computes what that grant WOULD be and compares it with what each cdc has self-granted, and writes
// NOTHING (no Role, binding, marker annotation or Lease). The comparison is the measurement the design
// asked for before any write: it is the adoption plan, and it counts the clamp refusals.
//
// THE WATCH. One metadata-only watch per generated Kind and version, started the first time a deployed,
// local definition of that Kind is seen. It is the same PartialObjectMetadata source the apiRef Roles
// reconciler and the scale-to-zero wake watch use. The manager's cache keys metadata informers by GVK
// (controller-runtime pkg/cache/internal/informers.go: tracker.Metadata is a map[GroupVersionKind]),
// so a third source on a Kind that already has one adds no watch to the apiserver; and the composition
// read below is a cached metadata Get on that same informer, so it starts no new cache either. (Read
// from the library, and asserted against a real apiserver by the envtest.)
//
// THE TRIGGER carries no values. The queue key is the composition's identity (GVK, namespace, name);
// chart-inspector itself reads the composition and renders its values, so nothing a cdc could shape
// reaches the granter.
//
// REMOTE TARGETS ARE SKIPPED (Diego, 2026-12-05): they keep the cdc self-grant behind a per-target
// switch. A remote definition starts no watch and a composition attributed to one is counted
// skipped_remote and costs no chart-inspector call.

// grantRequest is the queue key. It is a typed request because a plain reconcile.Request cannot say
// which Kind the object is.
type grantRequest struct {
	GVK       schema.GroupVersionKind
	Namespace string
	Name      string
}

const (
	// rbacGranterWorkers bounds the renders in flight: a restart would otherwise render every
	// composition at once (design section 8: 2 to 4 workers).
	rbacGranterWorkers = 2
	// rbacGranterResync is how often a composition is looked at again with nothing having changed.
	rbacGranterResync = 30 * time.Minute
	// rbacGranterLiveAbsentRetry is the look-again delay when the live objects do not exist yet: a
	// composition's cdc writes them after the composition is created, so the first look is early.
	rbacGranterLiveAbsentRetry = 5 * time.Minute
	rbacGranterUnreachable     = 30 * time.Second
)

// Results of one pass, the `result` label of the shadow metric and the `result` of the log line.
const (
	granterResultMatch              = "match"
	granterResultMissing            = "missing"
	granterResultExtra              = "extra"
	granterResultMissingExtra       = "missing_extra"
	granterResultSkippedRemote      = "skipped_remote"
	granterResultNoRelease          = "no_release_name"
	granterResultNoDefinition       = "no_definition"
	granterResultTerminating        = "terminating"
	granterResultInspectorDown      = "inspector_unreachable"
	granterResultInspectorRefused   = "inspector_refused"
	granterResultInspectorError     = "inspector_error"
	granterMeterScope               = "github.com/krateo-platformops/core-provider/rbacgranter"
	MetricRBACGranterShadow         = "core_provider_rbac_granter_shadow_total"
	MetricRBACGranterClamp          = "core_provider_rbac_granter_clamp_total"
	MetricRBACGranterAtoms          = "core_provider_rbac_granter_shadow_atoms_total"
	MetricRBACGranterRenderDuration = "core_provider_rbac_granter_render_duration_seconds"
)

type granterMetrics struct {
	shadow metric.Int64Counter
	clamp  metric.Int64Counter
	atoms  metric.Int64Counter
	render metric.Float64Histogram
}

func newGranterMetrics(mp metric.MeterProvider) (*granterMetrics, error) {
	m := mp.Meter(granterMeterScope)
	shadow, err := m.Int64Counter(MetricRBACGranterShadow,
		metric.WithDescription("Shadow passes of the RBAC granter by result: match, missing, extra, missing_extra, or why none was made (skipped_remote, no_release_name, no_definition, terminating, inspector_unreachable, inspector_refused, inspector_error)."))
	if err != nil {
		return nil, err
	}
	clamp, err := m.Int64Counter(MetricRBACGranterClamp,
		metric.WithDescription("The clamp's verdict on a shadow pass: allowed, excepted or refused."))
	if err != nil {
		return nil, err
	}
	atoms, err := m.Int64Counter(MetricRBACGranterAtoms,
		metric.WithDescription("Rule atoms (apiGroup, resource, verb) that differ between the grant the granter would write and the live roles, by class: missing_in_live or extra_in_live."))
	if err != nil {
		return nil, err
	}
	render, err := m.Float64Histogram(MetricRBACGranterRenderDuration,
		metric.WithDescription("Duration of the granter's chart-inspector call."), metric.WithUnit("s"))
	if err != nil {
		return nil, err
	}
	return &granterMetrics{shadow: shadow, clamp: clamp, atoms: atoms, render: render}, nil
}

// rbacGranterSkipNameValidation is nil in production; the envtests, which start several managers in one
// process, set it.
var rbacGranterSkipNameValidation *bool

// rbacGranterReconciler is the shadow granter.
type rbacGranterReconciler struct {
	kube       client.Client     // the manager's client: cached metadata composition reads, definitions
	dyn        dynamic.Interface // LIVE reads of the roles the cdc wrote: a cached read would start an informer
	cache      cache.Cache
	log        logging.Logger
	inspector  rbacgrant.Inspector
	exceptions rbacgrant.Exceptions
	mode       rbacgrant.Mode
	met        *granterMetrics

	ctrl    controller.TypedController[grantRequest]
	watched sync.Map // schema.GroupVersionKind -> struct{}
}

var (
	rolesGVR        = schema.GroupVersionResource{Group: rbacv1.GroupName, Version: "v1", Resource: "roles"}
	clusterRolesGVR = schema.GroupVersionResource{Group: rbacv1.GroupName, Version: "v1", Resource: "clusterroles"}
	cdGVR           = compositiondefinitionsv1alpha1.SchemeGroupVersion.WithResource("compositiondefinitions")
)

// Reconcile computes and compares one composition. It never writes.
func (r *rbacGranterReconciler) Reconcile(ctx context.Context, req grantRequest) (reconcile.Result, error) {
	comp := &metav1.PartialObjectMetadata{}
	comp.SetGroupVersionKind(req.GVK)
	if err := r.kube.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: req.Name}, comp); err != nil {
		// Gone: shadow mode revokes nothing.
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	log := r.log.WithValues("controller", "rbacgranter", "mode", string(r.mode), "gvk", req.GVK.String(),
		"composition", req.Namespace+"/"+req.Name)
	if comp.GetDeletionTimestamp() != nil {
		r.count(ctx, granterResultTerminating)
		return reconcile.Result{}, nil
	}

	cd, err := r.definitionOf(ctx, comp, req.GVK)
	if err != nil {
		return reconcile.Result{}, err
	}
	if cd == nil {
		r.count(ctx, granterResultNoDefinition)
		log.Info("rbac granter shadow: no definition serves this composition; nothing compared", "result", granterResultNoDefinition)
		return reconcile.Result{RequeueAfter: rbacGranterResync}, nil
	}
	log = log.WithValues("definition", cd.Namespace+"/"+cd.Name)
	if clusterkube.IsRemote(cd.Spec.Deploy) {
		r.count(ctx, granterResultSkippedRemote)
		log.Debug("rbac granter shadow: remote target keeps the cdc self-grant; skipped", "result", granterResultSkippedRemote)
		return reconcile.Result{}, nil
	}
	release := comp.GetLabels()[ReleaseNameLabel]
	if release == "" {
		// The adoption path (#303): the label is absent until the cdc persists it. Re-deriving it here
		// would be a guess about what the cdc resolves; the design has the cdc persist it.
		r.count(ctx, granterResultNoRelease)
		log.Info("rbac granter shadow: the composition has no release-name label yet; nothing compared", "result", granterResultNoRelease)
		return reconcile.Result{RequeueAfter: rbacGranterLiveAbsentRetry}, nil
	}

	params := rbacgrant.Parameters{
		CompositionName: req.Name, CompositionNamespace: req.Namespace,
		CompositionGroup: req.GVK.Group, CompositionVersion: req.GVK.Version, CompositionResource: cd.Status.Resource,
		CompositionDefinitionName: cd.Name, CompositionDefinitionNamespace: cd.Namespace,
		CompositionDefinitionGroup: cdGVR.Group, CompositionDefinitionVersion: cdGVR.Version, CompositionDefinitionResource: cdGVR.Resource,
		ReleaseName: release,
	}
	start := time.Now()
	resources, err := r.inspector.Resources(ctx, params)
	r.met.render.Record(ctx, time.Since(start).Seconds())
	if err != nil {
		return r.inspectorFailure(ctx, log, err)
	}
	want := rbacgrant.Compute(resources)
	verdict, refusals := rbacgrant.Clamp(want, release, r.exceptions)
	r.met.clamp.Add(ctx, 1, metric.WithAttributes(attribute.String("verdict", string(verdict))))

	live, err := r.readLive(ctx, release)
	if err != nil {
		return reconcile.Result{}, err
	}
	diff := rbacgrant.Compare(want, live)
	r.met.atoms.Add(ctx, int64(diff.Missing()), metric.WithAttributes(attribute.String("class", "missing_in_live")))
	r.met.atoms.Add(ctx, int64(diff.Extra()), metric.WithAttributes(attribute.String("class", "extra_in_live")))
	result := diff.Class()
	r.count(ctx, result)

	digest := rbacgrant.Digest(rbacgrant.DigestInputs{
		CompositionUID: string(comp.GetUID()), CompositionGeneration: comp.GetGeneration(), ReleaseName: release,
		DefinitionUID: string(cd.UID), DefinitionGeneration: cd.Generation,
		ChartURL: chartURL(cd), ChartVersion: chartVersion(cd), ChartDigest: chartDigest(cd),
	})
	log.Info("rbac granter shadow: compared the grant it would write with what the cdc wrote; nothing written",
		"result", result, "clamp", string(verdict), "release", release, "digest", digest,
		"wouldGrantClusterRules", len(want.Cluster), "wouldGrantNamespaces", len(want.Namespaced),
		"missingInLive", diff.Missing(), "extraInLive", diff.Extra(),
		"missingSample", sample(diff, true), "extraSample", sample(diff, false),
		"liveAbsent", absentScopes(diff), "refusals", refusalStrings(refusals))

	if len(absentScopes(diff)) > 0 {
		return reconcile.Result{RequeueAfter: rbacGranterLiveAbsentRetry}, nil
	}
	return reconcile.Result{RequeueAfter: rbacGranterResync}, nil
}

// ReleaseNameLabel is the label that carries a composition's helm release name. It is the cdc's
// (go/composition-dynamic-controller/pkg/meta ReleaseNameLabel); the two are pinned by a test.
const ReleaseNameLabel = "krateo.io/release-name"

func (r *rbacGranterReconciler) count(ctx context.Context, result string) {
	r.met.shadow.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))
}

// inspectorFailure classifies a failed render. An unreachable chart-inspector says nothing about the
// composition and is retried soon; a refusal is chart-inspector's answer about this composition and is
// recorded as such.
func (r *rbacGranterReconciler) inspectorFailure(ctx context.Context, log logging.Logger, err error) (reconcile.Result, error) {
	var se *rbacgrant.StatusError
	switch {
	case rbacgrant.IsUnreachable(err):
		r.count(ctx, granterResultInspectorDown)
		log.Info("rbac granter shadow: chart-inspector unreachable; nothing compared", "result", granterResultInspectorDown, "error", err.Error())
		return reconcile.Result{RequeueAfter: rbacGranterUnreachable}, nil
	case errors.As(err, &se) && se.Code >= 400 && se.Code < 500:
		r.count(ctx, granterResultInspectorRefused)
		log.Info("rbac granter shadow: chart-inspector refused the composition; nothing compared", "result", granterResultInspectorRefused, "status", se.Code)
		return reconcile.Result{RequeueAfter: rbacGranterResync}, nil
	}
	r.count(ctx, granterResultInspectorError)
	log.Info("rbac granter shadow: chart-inspector failed; nothing compared", "result", granterResultInspectorError, "error", err.Error())
	return reconcile.Result{}, fmt.Errorf("asking chart-inspector for the composition's resources: %w", err)
}

// definitionOf finds the definition that serves the composition: the one its labels name, else the
// oldest live one of the Kind and version (the controller owner).
func (r *rbacGranterReconciler) definitionOf(ctx context.Context, comp *metav1.PartialObjectMetadata, gvk schema.GroupVersionKind) (*compositiondefinitionsv1alpha1.CompositionDefinition, error) {
	lbl := comp.GetLabels()
	if name, ns := lbl[labels.CompositionDefinitionNameLabel], lbl[labels.CompositionDefinitionNamespaceLabel]; name != "" && ns != "" {
		var cd compositiondefinitionsv1alpha1.CompositionDefinition
		err := r.kube.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &cd)
		switch {
		case err == nil:
			return &cd, nil
		case !apierrors.IsNotFound(err):
			return nil, err
		}
	}
	cds, err := getters.GetCompositionDefinitionsWithVersion(ctx, r.kube, gvk)
	if err != nil {
		return nil, err
	}
	cds = slices.DeleteFunc(cds, func(cd compositiondefinitionsv1alpha1.CompositionDefinition) bool {
		return cd.GetDeletionTimestamp() != nil
	})
	if len(cds) == 0 {
		return nil, nil
	}
	// Deterministic, and LOCAL first: the cache lists in no stable order, and a remote sibling of the
	// same Kind must not capture an unlabelled composition (that would skip a local one). A Kind served
	// only by remote definitions yields a remote one, which the caller skips.
	sort.SliceStable(cds, func(i, j int) bool {
		li, lj := !clusterkube.IsRemote(cds[i].Spec.Deploy), !clusterkube.IsRemote(cds[j].Spec.Deploy)
		if li != lj {
			return li
		}
		if !cds[i].CreationTimestamp.Equal(&cds[j].CreationTimestamp) {
			return cds[i].CreationTimestamp.Before(&cds[j].CreationTimestamp)
		}
		return cds[i].Namespace+"/"+cds[i].Name < cds[j].Namespace+"/"+cds[j].Name
	})
	return &cds[0], nil
}

// readLive reads, with LIVE reads (a cached read of Roles would start a cluster-wide informer), the
// ClusterRole and every Role named <release>-krateo-rbac. A failed read is an error, never an empty
// result: an unreadable role must not be reported as "the cdc wrote nothing".
func (r *rbacGranterReconciler) readLive(ctx context.Context, release string) (rbacgrant.Live, error) {
	name := rbacgrant.ObjectName(release)
	live := rbacgrant.Live{Roles: map[string][]rbacv1.PolicyRule{}}

	cru, err := r.dyn.Resource(clusterRolesGVR).Get(ctx, name, metav1.GetOptions{})
	switch {
	case err == nil:
		var cr rbacv1.ClusterRole
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(cru.Object, &cr); err != nil {
			return live, fmt.Errorf("reading ClusterRole %s: %w", name, err)
		}
		live.ClusterRoleFound, live.ClusterRole = true, cr.Rules
	case !apierrors.IsNotFound(err):
		return live, fmt.Errorf("getting ClusterRole %s: %w", name, err)
	}
	roles, err := r.dyn.Resource(rolesGVR).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{FieldSelector: "metadata.name=" + name})
	if err != nil {
		return live, fmt.Errorf("listing Roles named %s: %w", name, err)
	}
	for i := range roles.Items {
		var ro rbacv1.Role
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(roles.Items[i].Object, &ro); err != nil {
			return live, fmt.Errorf("reading Role %s/%s: %w", roles.Items[i].GetNamespace(), name, err)
		}
		live.Roles[ro.Namespace] = ro.Rules
	}
	return live, nil
}

func chartURL(cd *compositiondefinitionsv1alpha1.CompositionDefinition) string {
	if cd.Spec.Chart == nil {
		return ""
	}
	return cd.Spec.Chart.Url
}

// chartDigest is spec.chart.digest, "" when unset: an input of the grant digest the cdc computes too
// (rbacgrant.DigestInputs.ChartDigest), so the two sides name the same grant (#846).
func chartDigest(cd *compositiondefinitionsv1alpha1.CompositionDefinition) string {
	if cd.Spec.Chart == nil {
		return ""
	}
	return cd.Spec.Chart.Digest
}

func chartVersion(cd *compositiondefinitionsv1alpha1.CompositionDefinition) string {
	if cd.Spec.Chart == nil {
		return ""
	}
	return cd.Spec.Chart.Version
}

func absentScopes(d rbacgrant.Diff) []string {
	var out []string
	for _, s := range d.Scopes {
		if !s.Found {
			out = append(out, s.Scope.String())
		}
	}
	return out
}

// sample is the first few differing atoms across scopes, for the log line (the metric carries counts).
func sample(d rbacgrant.Diff, missing bool) []string {
	const max = 8
	var out []string
	for _, s := range d.Scopes {
		list := s.ExtraInLive
		if missing {
			list = s.MissingInLive
		}
		for _, a := range list {
			if len(out) == max {
				return out
			}
			out = append(out, s.Scope.String()+" "+a)
		}
	}
	return out
}

func refusalStrings(rs []rbacgrant.Refusal) []string {
	var out []string
	for _, r := range rs {
		s := r.String()
		if r.Excepted {
			s += " (excepted)"
		}
		out = append(out, s)
	}
	return out
}

// ensureWatch starts, once per Kind and version, a metadata-only watch on the Kind's compositions that
// enqueues a composition when it is created or its generation changes. Delete is not a trigger: shadow
// revokes nothing.
func (r *rbacGranterReconciler) ensureWatch(gvk schema.GroupVersionKind) error {
	if _, loaded := r.watched.LoadOrStore(gvk, struct{}{}); loaded {
		return nil
	}
	obj := &metav1.PartialObjectMetadata{}
	obj.SetGroupVersionKind(gvk)
	src := source.TypedKind[client.Object, grantRequest](r.cache, obj,
		handler.TypedEnqueueRequestsFromMapFunc[client.Object, grantRequest](func(_ context.Context, o client.Object) []grantRequest {
			return []grantRequest{{GVK: gvk, Namespace: o.GetNamespace(), Name: o.GetName()}}
		}),
		predicate.Funcs{
			CreateFunc: func(event.CreateEvent) bool { return true },
			DeleteFunc: func(event.DeleteEvent) bool { return false },
			// metadata.generation moves with the composition's spec (the CRD has a status subresource, so a
			// status write does not move it).
			UpdateFunc:  func(e event.UpdateEvent) bool { return e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() },
			GenericFunc: func(event.GenericEvent) bool { return false },
		})
	if err := r.ctrl.Watch(src); err != nil {
		r.watched.Delete(gvk) // let the next definition event try again
		return fmt.Errorf("starting the rbac granter composition watch on %s: %w", gvk.String(), err)
	}
	return nil
}

// definitionEvent starts the watch for a deployed, local definition's Kind. It enqueues nothing: the
// watch's own create events enqueue the compositions.
func (r *rbacGranterReconciler) definitionEvent(_ context.Context, o client.Object) []grantRequest {
	cd, ok := o.(*compositiondefinitionsv1alpha1.CompositionDefinition)
	if !ok || cd.GetDeletionTimestamp() != nil || clusterkube.IsRemote(cd.Spec.Deploy) {
		return nil
	}
	if _, ok := statusGVR(cd); !ok {
		return nil
	}
	if err := r.ensureWatch(cd.Status.CurrentGVK()); err != nil {
		r.log.Info("rbac granter shadow: could not start a composition watch; the next definition event retries",
			"definition", cd.Namespace+"/"+cd.Name, "error", err.Error())
	}
	return nil
}

// RBACGranterOptions are what SetupRBACGranter needs beyond the manager.
type RBACGranterOptions struct {
	Mode       rbacgrant.Mode
	Exceptions rbacgrant.Exceptions
	// InspectorURL is the chart-inspector every cdc is given (URL_CHART_INSPECTOR).
	InspectorURL string
	// LeaseNamespace is core-provider's namespace, where a write mode renews its heartbeat Lease.
	LeaseNamespace string
	// Inspector overrides the HTTP client (tests).
	Inspector rbacgrant.Inspector
	// MeterProvider receives the metrics; nil is a no-op provider.
	MeterProvider metric.MeterProvider
}

// SetupRBACGranter registers the granter. Mode off registers NOTHING: no controller, no watch, no
// client. Shadow registers the controller and no heartbeat.
func SetupRBACGranter(mgr ctrl.Manager, dyn dynamic.Interface, o RBACGranterOptions, log logging.Logger) error {
	if !o.Mode.Enabled() {
		return nil
	}
	return setupRBACGranter(mgr, dyn, o, log)
}

func setupRBACGranter(mgr ctrl.Manager, dyn dynamic.Interface, o RBACGranterOptions, log logging.Logger) error {
	mp := o.MeterProvider
	if mp == nil {
		return errors.New("the rbac granter needs a meter provider")
	}
	met, err := newGranterMetrics(mp)
	if err != nil {
		return err
	}
	insp := o.Inspector
	if insp == nil {
		insp = rbacgrant.NewHTTPInspector(o.InspectorURL)
	}
	r := &rbacGranterReconciler{
		kube: mgr.GetClient(), dyn: dyn, cache: mgr.GetCache(),
		log: log.WithValues("controller", "rbacgranter"), inspector: insp,
		exceptions: o.Exceptions, mode: o.Mode, met: met,
	}
	c, err := controller.NewTyped[grantRequest]("compositiondefinition-rbacgranter", mgr, controller.TypedOptions[grantRequest]{
		Reconciler:              r,
		MaxConcurrentReconciles: rbacGranterWorkers,
		// The package's envtests start more than one manager in a process.
		SkipNameValidation: rbacGranterSkipNameValidation,
	})
	if err != nil {
		return err
	}
	r.ctrl = c
	if err := c.Watch(source.TypedKind[client.Object, grantRequest](mgr.GetCache(), &compositiondefinitionsv1alpha1.CompositionDefinition{},
		handler.TypedEnqueueRequestsFromMapFunc[client.Object, grantRequest](r.definitionEvent))); err != nil {
		return err
	}
	// The heartbeat is built only in a write mode (rbacgrant.HeartbeatFor returns nil for shadow).
	hb, err := rbacgrant.HeartbeatFor(o.Mode, rbacgrant.KubeLeaseWriter{Client: mgr.GetClient()}, o.LeaseNamespace, "core-provider")
	if err != nil {
		return err
	}
	if hb != nil {
		return mgr.Add(hb)
	}
	return nil
}
