//go:build envtest

// core-provider#885 against a real apiserver: a chart-version change whose apiRef reads are unchanged.
// The Roles reconciler ran while the definition's status still named the OLD version and applied the
// old version's Roles; when the definition's own pass later observed the NEW version, the applied
// record (a digest of the rows, which did not change) said nothing was owed, so the new version's
// Roles were never written.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use 1.36.0 -p path) \
//	go test -tags envtest ./internal/controllers/compositiondefinitions/ -run ApiRefRoles885 -v
package compositiondefinitions

import (
	"context"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/core-provider/internal/tools/restactionrbac"
	"github.com/krateo-platformops/plumbing/labels"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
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
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/event"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

func TestApiRefRoles885Envtest(t *testing.T) {
	oldNS := ManagementNamespace
	t.Cleanup(func() { ManagementNamespace = oldNS })
	e := startStzEnv(t)
	ctx := context.Background()
	sp := newRBAC691Snowplow(t)
	oldURL := SnowplowURL
	SnowplowURL = sp.srv.URL
	t.Cleanup(func() { SnowplowURL = oldURL })

	const newVersion = "v1-0-1"
	newGVR := schema.GroupVersionResource{Group: stzGVR.Group, Version: newVersion, Resource: stzGVR.Resource}
	dyn := dynamic.NewForConfigOrDie(e.cfg.Config)

	// The Kind now serves both versions, as it does while a chart-version change rolls out.
	crdGVR := schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
	crdU, err := dyn.Resource(crdGVR).Get(ctx, "fireworksapps.composition.krateo.io", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	vers, _, _ := unstructured.NestedSlice(crdU.Object, "spec", "versions")
	vers = append(vers, map[string]any{"name": newVersion, "served": true, "storage": false,
		"schema": map[string]any{"openAPIV3Schema": map[string]any{"type": "object", "x-kubernetes-preserve-unknown-fields": true}}})
	if err := unstructured.SetNestedSlice(crdU.Object, vers, "spec", "versions"); err != nil {
		t.Fatal(err)
	}
	if _, err := dyn.Resource(crdGVR).Update(ctx, crdU, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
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
	if err := e.kube.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-a"}}); err != nil {
		t.Fatal(err)
	}
	eventually691(t, "the RESTAction CRD is served", func() bool {
		ra := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "templates.krateo.io/v1", "kind": "RESTAction",
			"metadata": map[string]any{"name": "ra", "namespace": "krateo-system"}, "spec": map[string]any{}}}
		err := e.kube.Create(ctx, ra)
		return err == nil || apierrors.IsAlreadyExists(err)
	})

	// The definition at the OLD version, with the bindings Deploy writes for both versions.
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "d"}}
	cd.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: "oci://example/charts/fireworks", Version: "1.0.0"}
	cd.Spec.ApiRef = &compositiondefinitionsv1alpha1.ApiReference{Name: "ra", Namespace: "krateo-system"}
	if err := e.kube.Create(ctx, cd); err != nil {
		t.Fatal(err)
	}
	cd.Status.ApiVersion, cd.Status.Kind, cd.Status.Resource = stzGVK.GroupVersion().String(), stzGVK.Kind, stzGVR.Resource
	cd.SetConditions(rtv1.Available())
	if err := e.kube.Status().Update(ctx, cd); err != nil {
		t.Fatal(err)
	}
	oldName, newName := deploy.ApiRefRBACName(stzGVR), deploy.ApiRefRBACName(newGVR)
	if oldName == newName {
		t.Fatalf("the RBAC name must encode the version: %s", oldName)
	}
	for _, n := range []string{oldName, newName} {
		crb := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: n},
			Subjects: []rbacv1.Subject{{Kind: rbacv1.GroupKind, Name: "krateo:cdc:fireworksapps", APIGroup: rbacv1.GroupName}},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: n}}
		if err := e.kube.Create(ctx, crb); err != nil {
			t.Fatal(err)
		}
	}

	mgr, err := ctrl.NewManager(e.cfg.Config, ctrl.Options{Scheme: scheme885b(t), Metrics: metricsserver.Options{BindAddress: "0"},
		// Another envtest in the package registers a controller of this name in the same process.
		Controller: config.Controller{SkipNameValidation: ptr.To(true)}})
	if err != nil {
		t.Fatal(err)
	}
	planner := newAPIRefPlanner(dyn, func() *restactionrbac.Client { return restactionrbac.New(sp.srv.URL) })
	kicks := make(chan event.GenericEvent, 8)
	planner.kick = func(k types.NamespacedName) {
		kicks <- event.GenericEvent{Object: &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Namespace: k.Namespace, Name: k.Name}}}
	}
	if err := setupApiRefRoles(mgr, dyn, planner, kicks, logging.NewNopLogger()); err != nil {
		t.Fatal(err)
	}
	mctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { _ = mgr.Start(mctx) }()

	roleIn := func(ns, name string) bool {
		err := e.kube.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &rbacv1.Role{})
		if err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		return err == nil
	}

	// A composition appears; the Roles reconciler runs on the status it has (the old version) and
	// writes the old version's Role.
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(stzGVK)
	u.SetNamespace("team-a")
	u.SetName("c1")
	u.SetLabels(map[string]string{labels.CompositionVersionLabel: stzVersion})
	if err := e.kube.Create(ctx, u); err != nil {
		t.Fatal(err)
	}
	eventually691(t, "the old version's Role in team-a", func() bool { return roleIn("team-a", oldName) })

	// The chart-version changes: A -> B, then B -> A -> B (a revert and a second bump), each time with
	// the reads unchanged. A step migrates the composition's label (an update wakes nothing), moves the
	// definition's status (a status write: no generation bump, so the Roles reconciler is not woken by
	// it) and runs the definition's own pass, as Observe does. After each step the CURRENT version's
	// Role must exist; the other version's Role is then removed, as retiring a version does, so the
	// next step proves the Role is written rather than found left over.
	step := func(label, version string, gvr schema.GroupVersionResource, name, other string) {
		t.Helper()
		gvk := gvr.GroupVersion().WithKind(stzGVK.Kind)
		mig := &unstructured.Unstructured{}
		mig.SetGroupVersionKind(gvk)
		if err := e.kube.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "c1"}, mig); err != nil {
			t.Fatal(err)
		}
		mig.SetLabels(map[string]string{labels.CompositionVersionLabel: version})
		if err := e.kube.Update(ctx, mig); err != nil {
			t.Fatal(err)
		}
		live := &compositiondefinitionsv1alpha1.CompositionDefinition{}
		if err := e.kube.Get(ctx, types.NamespacedName{Namespace: "default", Name: "d"}, live); err != nil {
			t.Fatal(err)
		}
		live.Status.ApiVersion = gvk.GroupVersion().String()
		if err := e.kube.Status().Update(ctx, live); err != nil {
			t.Fatal(err)
		}
		opts := deploy.DeployOptions{}
		if err := (&external{planner: planner}).planApiRef(ctx, live, gvr, &opts); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(30 * time.Second)
		for !roleIn("team-a", name) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: the Role %s was never written in team-a: an applied record for another version (or an earlier pass of this one) satisfied this observe", label, name)
			}
			time.Sleep(100 * time.Millisecond)
		}
		if err := e.kube.Delete(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: other}}); err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
	}
	step("A->B", newVersion, newGVR, newName, oldName)
	step("B->A", stzVersion, stzGVR, oldName, newName)
	step("A->B again", newVersion, newGVR, newName, oldName)
}
