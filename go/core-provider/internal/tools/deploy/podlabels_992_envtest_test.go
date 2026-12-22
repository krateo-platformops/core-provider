//go:build envtest

package deploy

import (
	"context"
	"maps"
	"os"
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/internal/envtestreap"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// #992: an API server accepts the rendered Deployments, a dedicated controller's at the longest name the
// templates allow and a pool's, and keeps the pod template's labels as rendered.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use 1.36.0 -p path) \
//	go test -tags envtest ./internal/tools/deploy/ -run PodLabelsEnvtest -v
func TestPodLabelsEnvtest_AnAPIServerAcceptsTheRenderedDeployments(t *testing.T) {
	t.Attr("okf-feature", "per-version-controller")
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("KUBEBUILDER_ASSETS is not set: this test exists to run against a real apiserver, and a skip would read as a pass")
	}
	env := &envtest.Environment{}
	cfg, err := envtestreap.Start(env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = envtestreap.Stop(env) })
	kube, err := client.New(cfg, client.Options{Scheme: clientgoscheme.Scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := kube.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "krateo-system"}}); err != nil {
		t.Fatal(err)
	}

	version := "v" + strings.Repeat("1", 9)
	longResource := strings.Repeat("a", 51-len(version))
	cases := map[string]appsv1.Deployment{
		"ordinary":            renderShippedDedicatedDeployment(t, schema.GroupVersionResource{Group: "composition.krateo.io", Version: "v0-13-23", Resource: "kubernetesclusters"}),
		"at the length limit": renderShippedDedicatedDeployment(t, schema.GroupVersionResource{Group: "composition.krateo.io", Version: version, Resource: longResource}),
		"pool":                renderShippedPoolDeployment(t, "general"),
	}
	for name, dep := range cases {
		t.Run(name, func(t *testing.T) {
			rendered := dep.DeepCopy()
			if err := kube.Create(ctx, &dep); err != nil {
				t.Fatalf("the API server refused the rendered Deployment %s: %v", rendered.Name, err)
			}
			var got appsv1.Deployment
			if err := kube.Get(ctx, types.NamespacedName{Namespace: dep.Namespace, Name: dep.Name}, &got); err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(got.Spec.Template.Labels, rendered.Spec.Template.Labels) {
				t.Errorf("the stored pod labels %v differ from the rendered %v", got.Spec.Template.Labels, rendered.Spec.Template.Labels)
			}
			checkPodLabels(t, got)
		})
	}
}
