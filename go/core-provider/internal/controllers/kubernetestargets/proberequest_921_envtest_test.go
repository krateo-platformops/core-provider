//go:build envtest

// core-provider#921 against a real apiserver, through the controller wiring Setup builds: an
// annotation-only update of a KubernetesTarget (no generation change) reconciles and probes it, and the
// probe echoes the annotation in status.lastProbeRequest. A GenerationChangedPredicate on the For() in
// Setup makes this fail: the update would not enqueue, and the next probe is the 30s down retry.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use 1.36.0 -p path) \
//	go test -tags envtest ./internal/controllers/kubernetestargets/ -run ProbeRequestEnvtest -v
package kubernetestargets

import (
	"context"
	"os"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/envtestreap"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/controller"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

func TestProbeRequestEnvtest(t *testing.T) {
	t.Attr("okf-feature", "target-probe")
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("KUBEBUILDER_ASSETS is not set: this test exists to run against a real apiserver, and a skip would read as a pass")
	}
	env := &envtest.Environment{CRDDirectoryPaths: []string{"../../../crds"}, ErrorIfCRDPathMissing: true}
	cfg, err := envtestreap.Start(env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = envtestreap.Stop(env) })

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := compositiondefinitionsv1alpha1.SchemeBuilder.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kube, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := kube.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "krateo-system"}}); err != nil {
		t.Fatal(err)
	}

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		t.Fatal(err)
	}
	// The real wiring: Setup's For(), Watches() and predicates, not a hand-built controller.
	if err := Setup(mgr, Options{ControllerOptions: controller.Options{Logger: logging.NewNopLogger()}}); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = mgr.Start(ctx) }()
	t.Cleanup(func() { cancel(); <-done })

	// A target whose kubeconfig Secret does not exist is recorded Down by every probe, with no
	// target cluster needed. A Down target is re-probed only every downRetryInterval (30s), far past
	// the wait below, so a probe inside it was triggered by an event, not by the poll.
	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "spoke", Namespace: "krateo-system"},
		Spec: compositiondefinitionsv1alpha1.KubernetesTargetSpec{
			KubeconfigRef: rtv1.SecretKeySelector{Reference: rtv1.Reference{Name: "spoke-kubeconfig", Namespace: "krateo-system"}, Key: "kubeconfig"},
		},
	}
	if err := kube.Create(ctx, kt); err != nil {
		t.Fatal(err)
	}
	key := client.ObjectKeyFromObject(kt)
	get := func() *compositiondefinitionsv1alpha1.KubernetesTarget {
		got := &compositiondefinitionsv1alpha1.KubernetesTarget{}
		if err := kube.Get(ctx, key, got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	// downRetryInterval is 30s: waiting less proves the probe came from the update.
	const within = 15 * time.Second
	if err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, within, true, func(context.Context) (bool, error) {
		return get().Status.LastProbeTime != nil, nil
	}); err != nil {
		t.Fatalf("the created target was never probed: %v", err)
	}
	first := get()
	if first.Status.LastProbeRequest != "" {
		t.Fatalf("control: status.lastProbeRequest = %q before any request", first.Status.LastProbeRequest)
	}

	// An annotation-only update: metadata.generation does not move.
	const token = "req-921-not-a-timestamp"
	gen := first.Generation
	patch := client.MergeFrom(first.DeepCopy())
	first.Annotations = map[string]string{ProbeRequestedAtAnnotation: token}
	if err := kube.Patch(ctx, first, patch); err != nil {
		t.Fatal(err)
	}
	if got := get(); got.Generation != gen {
		t.Fatalf("control: the annotation update moved metadata.generation %d -> %d, so it is not annotation-only", gen, got.Generation)
	}
	if err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, within, true, func(context.Context) (bool, error) {
		return get().Status.LastProbeRequest == token, nil
	}); err != nil {
		t.Fatalf("an annotation-only update did not trigger a probe that echoes it within %v (status.lastProbeRequest = %q): %v", within, get().Status.LastProbeRequest, err)
	}
	// lastProbeTime is serialised to whole seconds, so it is not compared: the echo is written by
	// record() in the same write as lastProbeTime, and only a probe writes it.
	after := get()
	if after.Status.LastProbeTime == nil {
		t.Fatal("the echo is set but lastProbeTime is not")
	}

	// Removing the annotation clears the echo on the next probe.
	patch = client.MergeFrom(after.DeepCopy())
	after.Annotations = nil
	if err := kube.Patch(ctx, after, patch); err != nil {
		t.Fatal(err)
	}
	if err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, within, true, func(context.Context) (bool, error) {
		return get().Status.LastProbeRequest == "", nil
	}); err != nil {
		t.Fatalf("removing the annotation did not clear status.lastProbeRequest (%q): %v", get().Status.LastProbeRequest, err)
	}
}
