//go:build envtest

// core-provider#885 (b) against a real apiserver: a version bump vN -> vN+1 of a definition with an
// apiRef. The retired version's Roles are the only grant the group has until the new version's exist
// with the plan's digest in every planned namespace; they are then removed by the Roles reconciler, and
// a version still in the CRD (held) keeps its own. The group is checked with SubjectAccessReviews
// sampled continuously, and on every Role and RoleBinding event, from before the bump to after the
// prune: not one may be denied.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use 1.36.0 -p path) \
//	go test -tags envtest ./internal/controllers/compositiondefinitions/ -run ApiRefRoles885b -v
package compositiondefinitions

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/core-provider/internal/tools/restactionrbac"
	"github.com/krateo-platformops/plumbing/labels"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	authzv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func TestApiRefRoles885bEnvtest(t *testing.T) {
	oldNS := ManagementNamespace
	t.Cleanup(func() { ManagementNamespace = oldNS })
	e := startStzEnv(t)
	ctx := context.Background()
	sp := newRBAC691Snowplow(t)
	oldURL := SnowplowURL
	SnowplowURL = sp.srv.URL
	t.Cleanup(func() { SnowplowURL = oldURL })

	const (
		heldVersion = "v0-9-0" // the version being retired; served, never the storage version
		group       = "krateo:cdc:fireworksapps"
	)
	oldGVR := schema.GroupVersionResource{Group: stzGVR.Group, Version: heldVersion, Resource: stzGVR.Resource}
	newGVR := stzGVR
	oldName, newName := deploy.ApiRefRBACName(oldGVR), deploy.ApiRefRBACName(newGVR)
	dyn := dynamic.NewForConfigOrDie(e.cfg.Config)

	// The Kind serves both versions while the bump rolls out.
	crdGVR := schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
	setCRDVersions := func(withOld bool) {
		t.Helper()
		u, err := dyn.Resource(crdGVR).Get(ctx, "fireworksapps.composition.krateo.io", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		vers, _, _ := unstructured.NestedSlice(u.Object, "spec", "versions")
		var kept []any
		for _, v := range vers {
			if v.(map[string]any)["name"] != heldVersion {
				kept = append(kept, v)
			}
		}
		if withOld {
			kept = append(kept, map[string]any{"name": heldVersion, "served": true, "storage": false,
				"schema": map[string]any{"openAPIV3Schema": map[string]any{"type": "object", "x-kubernetes-preserve-unknown-fields": true}}})
		}
		if err := unstructured.SetNestedSlice(u.Object, kept, "spec", "versions"); err != nil {
			t.Fatal(err)
		}
		if _, err := dyn.Resource(crdGVR).Update(ctx, u, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	setCRDVersions(true)
	raCRD := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "restactions.templates.krateo.io"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "templates.krateo.io", Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "restactions", Singular: "restaction", Kind: "RESTAction", ListKind: "RESTActionList"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: ptr.To(true)}}}},
		},
	}
	if _, err := envtest.InstallCRDs(e.cfg.Config, envtest.CRDInstallOptions{CRDs: []*apiextensionsv1.CustomResourceDefinition{raCRD}}); err != nil {
		t.Fatal(err)
	}
	for _, ns := range []string{"team-a", "team-b"} {
		if err := e.kube.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
			t.Fatal(err)
		}
	}
	eventually691(t, "the RESTAction CRD is served", func() bool {
		ra := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "templates.krateo.io/v1", "kind": "RESTAction",
			"metadata": map[string]any{"name": "ra", "namespace": "krateo-system"}, "spec": map[string]any{}}}
		err := e.kube.Create(ctx, ra)
		return err == nil || apierrors.IsAlreadyExists(err)
	})

	// The definition, at the version being retired, and the bindings Deploy writes for both versions.
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "d"}}
	cd.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: "oci://example/charts/fireworks", Version: "1.0.0"}
	cd.Spec.ApiRef = &compositiondefinitionsv1alpha1.ApiReference{Name: "ra", Namespace: "krateo-system"}
	if err := e.kube.Create(ctx, cd); err != nil {
		t.Fatal(err)
	}
	setStatusVersion := func(gvr schema.GroupVersionResource) {
		t.Helper()
		live := &compositiondefinitionsv1alpha1.CompositionDefinition{}
		if err := e.kube.Get(ctx, client.ObjectKeyFromObject(cd), live); err != nil {
			t.Fatal(err)
		}
		live.Status.ApiVersion, live.Status.Kind, live.Status.Resource = gvr.GroupVersion().String(), stzGVK.Kind, gvr.Resource
		live.SetConditions(rtv1.Available())
		if err := e.kube.Status().Update(ctx, live); err != nil {
			t.Fatal(err)
		}
	}
	setStatusVersion(oldGVR)
	for _, n := range []string{oldName, newName} {
		crb := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: n},
			Subjects: []rbacv1.Subject{{Kind: rbacv1.GroupKind, Name: group, APIGroup: rbacv1.GroupName}},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: n}}
		if err := e.kube.Create(ctx, crb); err != nil {
			t.Fatal(err)
		}
	}
	relabel := func(version string) {
		t.Helper()
		for _, c := range []types.NamespacedName{{Namespace: "team-a", Name: "c-a"}, {Namespace: "team-b", Name: "c-b"}} {
			u := &unstructured.Unstructured{}
			u.SetGroupVersionKind(stzGVK)
			u.SetNamespace(c.Namespace)
			u.SetName(c.Name)
			err := e.kube.Get(ctx, c, u)
			switch {
			case apierrors.IsNotFound(err):
				u.SetLabels(map[string]string{labels.CompositionVersionLabel: version})
				if err := e.kube.Create(ctx, u); err != nil {
					t.Fatal(err)
				}
			case err != nil:
				t.Fatal(err)
			default:
				u.SetLabels(map[string]string{labels.CompositionVersionLabel: version})
				if err := e.kube.Update(ctx, u); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	relabel(heldVersion)

	// The Roles reconciler, driven by hand so each step is observed, with the watch registrations the
	// manager would make already in place.
	mgr, err := ctrl.NewManager(e.cfg.Config, ctrl.Options{Scheme: e.kube.Scheme(), Metrics: metricsserver.Options{BindAddress: "0"}})
	if err != nil {
		t.Fatal(err)
	}
	planner := newAPIRefPlanner(dyn, func() *restactionrbac.Client { return restactionrbac.New(sp.srv.URL) })
	// The manager's client knows the CRD type, as production's does; the harness's does not.
	rkube, err := client.New(e.cfg.Config, client.Options{Scheme: scheme885b(t)})
	if err != nil {
		t.Fatal(err)
	}
	r := &apiRefRolesReconciler{kube: rkube, dyn: dyn, cache: mgr.GetCache(), log: logging.NewNopLogger(), planner: planner}
	for _, gvr := range []schema.GroupVersionResource{oldGVR, newGVR} {
		_ = watchesFor(r.cache).Ensure(gvr.GroupVersion().WithKind(stzGVK.Kind), watchSubscriberApiRefRoles, func() error { return nil })
	}
	reconcileOnce := func() {
		t.Helper()
		if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cd)}); err != nil {
			t.Fatal(err)
		}
	}
	has := func(ns, name string) bool {
		t.Helper()
		_, rerr := dyn.Resource(roleGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		_, berr := dyn.Resource(roleBindingGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		if (rerr != nil && !apierrors.IsNotFound(rerr)) || (berr != nil && !apierrors.IsNotFound(berr)) {
			t.Fatal(rerr, berr)
		}
		return rerr == nil && berr == nil
	}
	condition := func() (string, string) {
		t.Helper()
		live := &compositiondefinitionsv1alpha1.CompositionDefinition{}
		if err := e.kube.Get(ctx, client.ObjectKeyFromObject(cd), live); err != nil {
			t.Fatal(err)
		}
		gvr, _ := statusGVR(live)
		ext := &external{planner: planner, kube: e.kube}
		opts := deploy.DeployOptions{}
		if err := ext.planApiRef(ctx, live, gvr, &opts); err != nil {
			t.Fatal(err)
		}
		ext.recordApiRef(live, nil)
		c := live.GetCondition(conditionTypeApiRefRBACComplete)
		return string(c.Reason), string(c.Status)
	}

	// SubjectAccessReview as the cdc's identity: may the group list pods in ns?
	allowed := func(g, ns string) bool {
		t.Helper()
		sar := &authzv1.SubjectAccessReview{Spec: authzv1.SubjectAccessReviewSpec{User: "cdc", Groups: []string{g},
			ResourceAttributes: &authzv1.ResourceAttributes{Namespace: ns, Verb: "list", Resource: "pods"}}}
		if err := e.kube.Create(ctx, sar); err != nil {
			t.Fatal(err)
		}
		return sar.Status.Allowed
	}

	// 1. The old version's Roles, by the Roles reconciler.
	reconcileOnce()
	for _, ns := range []string{"team-a", "team-b"} {
		if !has(ns, oldName) {
			t.Fatalf("setup: the old version's Role and RoleBinding in %s were not written", ns)
		}
	}
	// CALIBRATION: the apiserver enforces RBAC, so an "allowed" below means a Role granted it. A group
	// with no Role is denied, and so is the group in a namespace no Role names.
	if !allowed(group, "team-a") {
		t.Fatal("control: the group must be allowed by the old version's Role")
	}
	if allowed("krateo:someone-else", "team-a") {
		t.Fatal("control: a group with no Role was ALLOWED: this apiserver does not enforce RBAC and every SAR below would be vacuous")
	}

	// 2. Sample the group continuously, and on every Role and RoleBinding event, for the whole bump.
	var samples, denied, eventSamples atomic.Int64
	var firstDenied atomic.Value
	sample := func() {
		for _, ns := range []string{"team-a", "team-b"} {
			samples.Add(1)
			if !allowed(group, ns) {
				denied.Add(1)
				firstDenied.CompareAndSwap(nil, ns+" at "+time.Now().Format(time.RFC3339Nano))
			}
		}
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				sample()
			}
		}
	}()
	go func() {
		defer wg.Done()
		for _, gvr := range []schema.GroupVersionResource{roleGVR, roleBindingGVR} {
			w, werr := dyn.Resource(gvr).Namespace(metav1.NamespaceAll).Watch(ctx, metav1.ListOptions{})
			if werr != nil {
				t.Error(werr)
				return
			}
			defer w.Stop()
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					case _, ok := <-w.ResultChan():
						if !ok {
							return
						}
						eventSamples.Add(1)
						sample()
					}
				}
			}()
		}
		<-stop
	}()

	// 3. The bump: the compositions move to the new version, the status names it, the old controller is
	// retired (which no longer touches the Roles), and the Roles reconciler has not run yet. The
	// condition reports what exists: nothing for the new version.
	relabel(stzVersion)
	setStatusVersion(newGVR)
	if reason, status := condition(); reason != "RolesPending" || status != "Unknown" {
		t.Fatalf("the new version has no Role yet: condition = %s/%s, want RolesPending/Unknown", status, reason)
	}
	// A pass that is not the Roles reconciler's must not remove the retired version's Roles.
	if !has("team-a", oldName) || !has("team-b", oldName) {
		t.Fatal("the old version's Roles were removed before the new version's exist")
	}

	// 4. The Roles reconciler runs. The old version is still in the CRD (held): its Roles stay, and the
	// new version's now exist.
	reconcileOnce()
	for _, ns := range []string{"team-a", "team-b"} {
		if !has(ns, newName) {
			t.Fatalf("the new version's Roles in %s were not written", ns)
		}
		if !has(ns, oldName) {
			t.Fatalf("v0-9-0 is still in the CRD (held): its Roles in %s must stay", ns)
		}
	}
	if reason, status := condition(); reason != "ReadSetResolved" || status != "True" {
		t.Fatalf("all the new version's Roles exist: condition = %s/%s, want True/ReadSetResolved", status, reason)
	}

	// 5. The version leaves the CRD (the served-version prune), and the Roles reconciler is woken.
	setCRDVersions(false)
	reconcileOnce()
	for _, ns := range []string{"team-a", "team-b"} {
		if has(ns, oldName) {
			t.Errorf("the retired version's Roles in %s must be pruned once the new version's are confirmed and it has left the CRD", ns)
		}
		if !has(ns, newName) {
			t.Errorf("the new version's Roles in %s must survive the prune", ns)
		}
	}

	close(stop)
	wg.Wait()
	if samples.Load() < 50 || eventSamples.Load() < 4 {
		t.Fatalf("the samplers barely ran (%d continuous samples, %d on Role events): the assertion below would be vacuous", samples.Load(), eventSamples.Load())
	}
	if n := denied.Load(); n != 0 {
		t.Fatalf("the group was DENIED %d of %d times during the bump (first: %v): a window with neither version's Roles", n, samples.Load(), firstDenied.Load())
	}
	t.Logf("the group was allowed in all %d SubjectAccessReviews (%d taken on Role/RoleBinding events)", samples.Load(), eventSamples.Load())
}
