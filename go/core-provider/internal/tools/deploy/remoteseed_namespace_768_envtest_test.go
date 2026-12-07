//go:build envtest

// core-provider#768 against a real apiserver: the seed leaves an existing namespace's metadata and
// resourceVersion alone, and labels the one it creates.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use 1.36.0 -p path) \
//	go test -tags envtest ./internal/tools/deploy/ -run RemoteSeedNamespaceEnvtest -v
package deploy

import (
	"context"
	"os"
	"testing"

	"github.com/krateo-platformops/core-provider/internal/envtestreap"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func TestRemoteSeedNamespaceEnvtest(t *testing.T) {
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
	dyn := dynamic.NewForConfigOrDie(cfg)
	ctx := context.Background()

	existing := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:        "team-a",
		Labels:      map[string]string{"pod-security.kubernetes.io/enforce": "restricted"},
		Annotations: map[string]string{"argocd.argoproj.io/tracking-id": "x"},
	}}
	if err := kube.Create(ctx, existing); err != nil {
		t.Fatal(err)
	}
	rv := existing.ResourceVersion
	if rv == "" {
		t.Fatal("control: the namespace has no resourceVersion")
	}

	opts := seedOpts("another-hub")
	if err := SeedRemoteTarget(ctx, kube, dyn, opts); err != nil {
		t.Fatal(err)
	}
	got := &corev1.Namespace{}
	if err := kube.Get(ctx, client.ObjectKey{Name: "team-a"}, got); err != nil {
		t.Fatal(err)
	}
	if got.Labels["pod-security.kubernetes.io/enforce"] != "restricted" || got.Annotations["argocd.argoproj.io/tracking-id"] != "x" {
		t.Fatalf("the seed changed an existing namespace: labels=%v annotations=%v", got.Labels, got.Annotations)
	}
	if got.ResourceVersion != rv {
		t.Fatalf("resourceVersion moved %s -> %s", rv, got.ResourceVersion)
	}

	// (b) absent: created, labelled.
	opts.Namespace, opts.CDName = "team-b", "app-b"
	if err := SeedRemoteTarget(ctx, kube, dyn, opts); err != nil {
		t.Fatal(err)
	}
	created := &corev1.Namespace{}
	if err := kube.Get(ctx, client.ObjectKey{Name: "team-b"}, created); err != nil {
		t.Fatal(err)
	}
	if created.Labels[SeededByHubLabel] != "another-hub" {
		t.Fatalf("labels = %v, want %s=another-hub", created.Labels, SeededByHubLabel)
	}
}
