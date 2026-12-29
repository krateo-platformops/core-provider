package deploy

import (
	"maps"
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/internal/tools/objects"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
)

// #992: a composition controller's pods carry the labels of their Deployment, so a pod can be selected
// by resource, version or component without parsing its name. Rendered through both stages, as the
// cluster gets it.

// renderDedicatedDeployment renders the per-Kind Deployment of gvr from the shipped chart.
func renderShippedDedicatedDeployment(t *testing.T, gvr schema.GroupVersionResource) appsv1.Deployment {
	t.Helper()
	manifests := renderShippedChart(t, nil)
	nn := types.NamespacedName{Namespace: "krateo-system", Name: resourceNamer(gvr.Resource, gvr.Version)}
	var dep appsv1.Deployment
	if err := objects.CreateK8sObject(&dep, gvr, getCDCDeploymentNN(nn),
		mountedTemplate(t, manifests, "cdc-deployment.yaml", "deployment.yaml"),
		deploymentIdentityValues(nn.Name, "")...); err != nil {
		t.Fatalf("rendering the Deployment: %v", err)
	}
	return dep
}

// renderPoolDeployment renders pool's Deployment from the shipped chart.
func renderShippedPoolDeployment(t *testing.T, pool string) appsv1.Deployment {
	t.Helper()
	manifests := renderShippedChart(t, nil)
	path := mountedTemplate(t, manifests, "cdc-deployment.yaml", "pool-deployment.yaml")
	po := PoolOptions{Namespace: "krateo-system", Assets: PoolAssets{AuthnURL: "http://authn"}}
	var dep appsv1.Deployment
	if err := objects.CreateK8sObject(&dep, schema.GroupVersionResource{}, types.NamespacedName{Namespace: po.Namespace, Name: PoolNames(pool).Workload},
		path, poolDeploymentValues(po, pool, `{"limits":{}}`, map[string]string{"A": "b"})...); err != nil {
		t.Fatalf("rendering the pool Deployment: %v", err)
	}
	return dep
}

// controllerVersionLabel says which core-provider version rendered the pod.
const controllerVersionLabel = "krateo.io/controller-version"

// checkPodLabels is the contract: the pod template's labels contain the selector and equal the
// Deployment's own labels, apart from the version label, which only the pod carries.
func checkPodLabels(t *testing.T, dep appsv1.Deployment) {
	t.Helper()
	podLabels := dep.Spec.Template.Labels
	if dep.Spec.Selector == nil || len(dep.Spec.Selector.MatchLabels) == 0 {
		t.Fatal("the Deployment has no selector")
	}
	for k, v := range dep.Spec.Selector.MatchLabels {
		if podLabels[k] != v {
			t.Errorf("the pod template does not carry the selector label %s=%s (it has %q)", k, v, podLabels[k])
		}
	}
	if podLabels[controllerVersionLabel] == "" {
		t.Errorf("the pod template carries no %s: %v", controllerVersionLabel, podLabels)
	}
	for where, l := range map[string]map[string]string{"the Deployment": dep.Labels, "the selector": dep.Spec.Selector.MatchLabels} {
		if _, ok := l[controllerVersionLabel]; ok {
			t.Errorf("%s carries %s, which belongs to the pod only", where, controllerVersionLabel)
		}
	}
	shared := maps.Clone(podLabels)
	delete(shared, controllerVersionLabel)
	if !maps.Equal(shared, dep.Labels) {
		t.Errorf("pod template labels differ from the Deployment's:\n  pod:        %v\n  deployment: %v", podLabels, dep.Labels)
	}
	for k, v := range podLabels {
		if errs := validation.IsQualifiedName(k); len(errs) > 0 {
			t.Errorf("label key %q: %v", k, errs)
		}
		if errs := validation.IsValidLabelValue(v); len(errs) > 0 {
			t.Errorf("label %s=%q: %v", k, v, errs)
		}
	}
}

func TestControllerPodLabels_Dedicated(t *testing.T) {
	t.Attr("okf-feature", "per-version-controller")
	gvr := schema.GroupVersionResource{Group: "composition.krateo.io", Version: "v0-13-23", Resource: "kubernetesclusters"}
	dep := renderShippedDedicatedDeployment(t, gvr)
	checkPodLabels(t, dep)
	want := map[string]string{
		"app.kubernetes.io/name":       "kubernetesclusters-v0-13-23-controller",
		"app.kubernetes.io/instance":   "kubernetesclusters",
		"app.kubernetes.io/version":    "v0-13-23",
		"app.kubernetes.io/component":  "controller",
		"app.kubernetes.io/part-of":    "krateo",
		"app.kubernetes.io/managed-by": "krateo",
		controllerVersionLabel:         "0.0.0", // the app version the test renders the chart with
	}
	if got := dep.Spec.Template.Labels; !maps.Equal(got, want) {
		t.Errorf("pod labels = %v, want %v", got, want)
	}
}

// At the length limit (the Deployment name, resource-version-controller, is a label value of at most
// 63) every label is still valid, and the pod's equal the Deployment's.
func TestControllerPodLabels_AtTheLengthLimit(t *testing.T) {
	t.Attr("okf-feature", "per-version-controller")
	version := "v" + strings.Repeat("1", 9) // 10
	resource := strings.Repeat("a", 51-len(version))
	gvr := schema.GroupVersionResource{Group: "composition.krateo.io", Version: version, Resource: resource}
	name := resource + "-" + version + "-controller"
	if len(name) != 63 {
		t.Fatalf("the test's name is %d characters, want the limit 63", len(name))
	}
	dep := renderShippedDedicatedDeployment(t, gvr)
	checkPodLabels(t, dep)
	if got := dep.Spec.Template.Labels["app.kubernetes.io/name"]; got != name {
		t.Errorf("name label = %q, want %q", got, name)
	}
	if got := dep.Spec.Template.Labels["app.kubernetes.io/instance"]; got != resource {
		t.Errorf("instance label = %q, want %q", got, resource)
	}
}

func TestControllerPodLabels_Pool(t *testing.T) {
	t.Attr("okf-feature", "controller-pools")
	dep := renderShippedPoolDeployment(t, "general")
	checkPodLabels(t, dep)
	l := dep.Spec.Template.Labels
	if l["app.kubernetes.io/component"] != "controller" || l["app.kubernetes.io/managed-by"] != "krateo" || l[PoolLabel] != "general" {
		t.Errorf("pool pod labels = %v", l)
	}
	for _, k := range []string{"app.kubernetes.io/instance", "app.kubernetes.io/version"} {
		if _, ok := l[k]; ok {
			t.Errorf("a pool pod serves many Kinds and must not carry %s (got %q)", k, l[k])
		}
	}
}

// The pod labels are added to the template only: the selector is immutable on a live Deployment, and a
// selector that grew would make every existing controller's Deployment unappliable.
func TestControllerSelectorIsUnchanged(t *testing.T) {
	t.Attr("okf-feature", "per-version-controller")
	gvr := schema.GroupVersionResource{Group: "composition.krateo.io", Version: "v0-13-23", Resource: "kubernetesclusters"}
	d := renderShippedDedicatedDeployment(t, gvr)
	if got, want := d.Spec.Selector.MatchLabels, map[string]string{"app.kubernetes.io/name": "kubernetesclusters-v0-13-23-controller"}; !maps.Equal(got, want) {
		t.Errorf("dedicated selector = %v, want %v", got, want)
	}
	p := renderShippedPoolDeployment(t, "general")
	if got, want := p.Spec.Selector.MatchLabels, map[string]string{"app.kubernetes.io/name": "cdc-pool-general"}; !maps.Equal(got, want) {
		t.Errorf("pool selector = %v, want %v", got, want)
	}
}
