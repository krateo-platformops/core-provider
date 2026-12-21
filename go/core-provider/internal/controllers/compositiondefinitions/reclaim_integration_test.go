//go:build integration
// +build integration

package compositiondefinitions

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/e2e-framework/klient/k8s/resources"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
)

// #327, against a real apiserver with the shipped templates: a per-version controller left behind
// for a version the CRD does not carry is retired without any change to its definition, the way
// 2.13.45's aborted retirements left installers-v0-3-480-controller on krateo-057.
//
// The plant uses the names the templates render for a version (resource-version for the
// ServiceAccount, plus -controller for the Deployment, plus -configmap for the ConfigMap), so what is
// asserted gone is what Undeploy targets. Replicas 0: a leaked controller's presence is the defect,
// and no pod means no image pull and nothing for the drain wait to wait on.
const (
	reclaimLeakVersion = "v1-9-9" // never a fireworksapps version
	reclaimLeakSA      = "fireworksapps-" + reclaimLeakVersion
	reclaimLeakDeploy  = reclaimLeakSA + "-controller"
	reclaimLeakCM      = reclaimLeakSA + "-configmap"

	// reclaimForeign is another provider's controller whose NAME matches this Kind's pattern
	// (fireworksapps-<x>-controller), in the management namespace, where #313 puts every composition
	// controller and where oasgen-provider's controllers also live. Its args name another group, so the
	// reclaim must leave it alone.
	reclaimForeign = "fireworksapps-v1-9-8-controller"
)

func assessReclaimLeaked(ctx context.Context, t *testing.T, _ *envconf.Config, r *resources.Resources) context.Context {
	// PRECONDITION, checked rather than assumed: the plant must be for a version the CRD does not
	// carry, or the reclaim correctly keeps it and this step would test the refusal instead.
	var crd apiextensionsv1.CustomResourceDefinition
	if err := r.Get(ctx, rehomeCRD, "", &crd); err != nil {
		t.Fatalf("reading %s: %v", rehomeCRD, err)
	}
	for _, v := range crd.Spec.Versions {
		if v.Name == reclaimLeakVersion {
			t.Fatalf("setup: %s carries %s, so a controller for it is not a leak", rehomeCRD, reclaimLeakVersion)
		}
	}

	labels := map[string]string{"app.kubernetes.io/name": reclaimLeakDeploy}
	zero := int32(0)
	plant := []client.Object{
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: reclaimLeakSA, Namespace: namespace}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: reclaimLeakCM, Namespace: namespace}},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: reclaimLeakDeploy, Namespace: namespace, Labels: labels},
			Spec: appsv1.DeploymentSpec{
				Replicas: &zero,
				Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: labels},
					// The args every cdc template passes. The reclaim retires only a Deployment whose own
					// args say it is this Kind's controller at the version in its name (#404), so a leak
					// planted without them would rightly be kept as "unidentified".
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "registry.k8s.io/pause:3.10",
						Args: []string{"-group=" + rehomeGVR.Group, "-resource=" + rehomeGVR.Resource, "-version=" + reclaimLeakVersion}}}},
				},
			},
		},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: reclaimForeign, Namespace: mgmtNamespace, Labels: map[string]string{"app.kubernetes.io/name": reclaimForeign}},
			Spec: appsv1.DeploymentSpec{
				Replicas: &zero,
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": reclaimForeign}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app.kubernetes.io/name": reclaimForeign}},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "registry.k8s.io/pause:3.10",
						Args: []string{"-group=github.krateo.io", "-resource=repoes", "-version=v1alpha1"}}}},
				},
			},
		},
	}
	for _, o := range plant {
		if err := r.Create(ctx, o); err != nil {
			t.Fatalf("planting %T %s: %v", o, o.GetName(), err)
		}
	}

	// NOTHING IS CHANGED on the definition (#977). This step used to bump spec.controller.workers to force
	// an Update, because nothing else ran the reclaim. Observe drives it now, so the leftover must go on
	// the definition's own polls (20s here); with the drive removed, this wait times out.
	var cd v1alpha1.CompositionDefinition
	if err := r.Get(ctx, rehomeCDName, namespace, &cd); err != nil {
		t.Fatal(err)
	}
	generation := cd.Generation

	gone := func(o client.Object) bool {
		err := r.Get(ctx, o.GetName(), o.GetNamespace(), o)
		return apierrors.IsNotFound(err)
	}
	rehomeEventually(t, 3*time.Minute, "the leaked v1-9-9 controller, its ServiceAccount and ConfigMap to be retired", func() bool {
		return gone(&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: reclaimLeakDeploy, Namespace: namespace}}) &&
			gone(&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: reclaimLeakSA, Namespace: namespace}}) &&
			gone(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: reclaimLeakCM, Namespace: namespace}})
	})

	// The foreign look-alike was in the same pass and must have survived it: the leak's retirement
	// above proves the reclaim ran, so its survival is the guard's decision, not a skipped pass.
	var foreign appsv1.Deployment
	if err := r.Get(ctx, reclaimForeign, mgmtNamespace, &foreign); err != nil {
		t.Fatalf("the reclaim removed another provider's controller %s/%s (name matches, args name github.krateo.io): %v", mgmtNamespace, reclaimForeign, err)
	}
	if err := r.Delete(ctx, &foreign); err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("cleanup %s: %v", reclaimForeign, err)
	}

	// The current controller is what a wrong predicate would destroy: it must still be there, and
	// so must its identity.
	// #313: the current controller lives in the management namespace; the planted leak above sits in
	// the DEFINITION's namespace, which is exactly the legacy-placement debris the reclaim must find.
	if !rehomeControllerIn(ctx, t, r, mgmtNamespace) {
		t.Fatalf("the CURRENT %s controller in %s was removed by the reclaim", rehomeVersion, mgmtNamespace)
	}
	var sa corev1.ServiceAccount
	if err := r.Get(ctx, rehomeShared, mgmtNamespace, &sa); err != nil {
		t.Fatalf("the current controller's ServiceAccount %s: %v", rehomeShared, err)
	}
	if vs := servedVersionNames(&crd); !slices.Contains(vs, rehomeVersion) {
		t.Fatalf("setup: the CRD no longer serves %s (%v)", rehomeVersion, vs)
	}

	// The spec must not have moved: an edit would have run an Update of its own, and the wait above would
	// then prove nothing about the drive.
	if err := r.Get(ctx, rehomeCDName, namespace, &cd); err != nil {
		t.Fatal(err)
	}
	if cd.Generation != generation {
		t.Fatalf("the definition's generation moved from %d to %d during this step", generation, cd.Generation)
	}
	return ctx
}

func servedVersionNames(crd *apiextensionsv1.CustomResourceDefinition) []string {
	var out []string
	for _, v := range crd.Spec.Versions {
		if v.Served {
			out = append(out, v.Name)
		}
	}
	return out
}
