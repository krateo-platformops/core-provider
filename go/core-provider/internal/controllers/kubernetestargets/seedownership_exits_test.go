package kubernetestargets

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// #766. SeedOwnership names what the seed would skip, and a probe that could not get as far as scanning
// does not leave the verdict of an earlier probe standing: every exit before the scan writes Unknown.

type exitsEnv struct {
	t          *testing.T
	cl         client.Client
	r          *Reconciler
	versionBad atomic.Bool
	nsStatus   atomic.Int32
	nsUID      atomic.Value
}

func newExitsEnv(t *testing.T, funcs interceptor.Funcs, inspector func() (deploy.ChartInspectorCoords, error)) *exitsEnv {
	t.Helper()
	e := &exitsEnv{t: t}
	e.nsUID.Store("target-uid")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/version":
			if e.versionBad.Load() {
				http.Error(w, "down", http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"major":"1","minor":"36","gitVersion":"v1.36.1"}`))
		case "/api/v1/namespaces/kube-system":
			if s := e.nsStatus.Load(); s != 0 {
				http.Error(w, "nope", int(s))
				return
			}
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"kube-system","uid":"` + e.nsUID.Load().(string) + `"}}`))
		case "/apis/apps/v1/namespaces/krateo-system/deployments/ci":
			_, _ = w.Write([]byte(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"ci","namespace":"krateo-system","labels":{"core.krateo.io/seeded-by-hub":"hub-uid"}}}`))
		case "/apis/rbac.authorization.k8s.io/v1/clusterrolebindings":
			_, _ = w.Write([]byte(`{"apiVersion":"rbac.authorization.k8s.io/v1","kind":"ClusterRoleBindingList","items":[]}`))
		default:
			http.Error(w, notFound, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "spoke", Namespace: "krateo-system"},
		Spec: compositiondefinitionsv1alpha1.KubernetesTargetSpec{
			KubeconfigRef: rtv1.SecretKeySelector{Reference: rtv1.Reference{Name: "spoke-kubeconfig", Namespace: "krateo-system"}, Key: "kubeconfig"},
		},
	}
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "krateo-system"},
		Spec: compositiondefinitionsv1alpha1.CompositionDefinitionSpec{
			Deploy: &compositiondefinitionsv1alpha1.DeploymentTarget{TargetRef: &compositiondefinitionsv1alpha1.TargetReference{Name: "spoke"}},
		},
	}
	e.cl = fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(kt, cd, tokenSecret(srv.URL), hubNamespace()).
		WithStatusSubresource(&compositiondefinitionsv1alpha1.KubernetesTarget{}).WithInterceptorFuncs(funcs).Build()
	if inspector == nil {
		inspector = func() (deploy.ChartInspectorCoords, error) {
			return deploy.ChartInspectorCoords{Name: "ci", Namespace: "krateo-system"}, nil
		}
	}
	e.r = &Reconciler{client: e.cl, hub: e.cl, log: logging.NewNopLogger(), poll: defaultPollInterval, inspector: inspector}
	return e
}

// probe reconciles once and returns the SeedOwnership condition that was PERSISTED.
func (e *exitsEnv) probe() (rtv1.Condition, error) {
	e.t.Helper()
	_, err := e.r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "krateo-system", Name: "spoke"}})
	got := &compositiondefinitionsv1alpha1.KubernetesTarget{}
	if gerr := e.cl.Get(context.Background(), types.NamespacedName{Namespace: "krateo-system", Name: "spoke"}, got); gerr != nil {
		e.t.Fatal(gerr)
	}
	return seedOwnershipCondition(e.t, got), err
}

func (e *exitsEnv) wantOwned(when string) {
	e.t.Helper()
	if c, err := e.probe(); err != nil || string(c.Reason) != "SeedObjectsOwned" {
		e.t.Fatalf("%s: control: SeedOwnership = %s/%s (%q), err %v, want SeedObjectsOwned", when, c.Status, c.Reason, c.Message, err)
	}
}

func (e *exitsEnv) wantUnknown(when, step string) {
	e.t.Helper()
	c, _ := e.probe()
	if c.Status != metav1.ConditionUnknown || string(c.Reason) != "SeedOwnershipUnknown" {
		e.t.Fatalf("%s: the earlier verdict survived: SeedOwnership = %s/%s (%q), want Unknown/SeedOwnershipUnknown", when, c.Status, c.Reason, c.Message)
	}
	if !strings.Contains(c.Message, step) {
		e.t.Fatalf("%s: the message does not name the step %q: %q", when, step, c.Message)
	}
}

// Every exit before the scan, each from a True verdict.
func TestSeedOwnership_EveryEarlyExitWritesUnknown_766(t *testing.T) {
	e := newExitsEnv(t, interceptor.Funcs{}, nil)
	e.wantOwned("start")

	// the target's discovery fails
	e.versionBad.Store(true)
	e.wantUnknown("discovery", "target discovery failed")
	e.versionBad.Store(false)
	e.wantOwned("after discovery")

	// the target's kube-system Namespace cannot be read
	e.nsStatus.Store(http.StatusForbidden)
	e.wantUnknown("kube-system read", "cannot read the target's kube-system Namespace")
	e.nsStatus.Store(0)
	e.wantOwned("after kube-system read")

	// the target's kube-system Namespace has no UID
	e.nsUID.Store("")
	e.wantUnknown("empty UID", "has no UID")
	e.nsUID.Store("target-uid")
	e.wantOwned("after empty UID")

	// the target is the hub
	e.nsUID.Store("hub-uid")
	e.wantUnknown("target is the hub", "the target is the hub cluster")
	e.nsUID.Store("target-uid")
	e.wantOwned("after target is the hub")

	// the hub's id cannot be read: the reconcile errors, and the verdict is still not kept
	hub := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system"}}
	if err := e.cl.Delete(context.Background(), hub); err != nil {
		t.Fatal(err)
	}
	if c, err := e.probe(); err == nil || string(c.Reason) != "SeedOwnershipUnknown" || !strings.Contains(c.Message, "cannot identify the hub") {
		t.Fatalf("hub id unreadable: SeedOwnership = %s/%s (%q), err %v, want Unknown naming the hub", c.Status, c.Reason, c.Message, err)
	}
	if err := e.cl.Create(context.Background(), hubNamespace()); err != nil {
		t.Fatal(err)
	}
	e.wantOwned("after hub id")

	// the credentials cannot be built
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "spoke-kubeconfig", Namespace: "krateo-system"}}
	if err := e.cl.Get(context.Background(), client.ObjectKeyFromObject(sec), sec); err != nil {
		t.Fatal(err)
	}
	saved := sec.DeepCopy()
	if err := e.cl.Delete(context.Background(), sec); err != nil {
		t.Fatal(err)
	}
	e.wantUnknown("credentials", "cannot build target clients")
	saved.ResourceVersion = ""
	if err := e.cl.Create(context.Background(), saved); err != nil {
		t.Fatal(err)
	}
	e.wantOwned("after credentials")
}

// The scan's own two untested Unknown branches: the definitions using the target cannot be listed, and
// the chart-inspector's coordinates cannot be resolved. Each from a True verdict.
func TestSeedOwnership_ScanStepsThatCannotRunWriteUnknown_766(t *testing.T) {
	var failList atomic.Bool
	var failInspector atomic.Bool
	e := newExitsEnv(t, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*compositiondefinitionsv1alpha1.CompositionDefinitionList); ok && failList.Load() {
				return errors.New("injected: cannot list definitions")
			}
			return c.List(ctx, list, opts...)
		},
	}, func() (deploy.ChartInspectorCoords, error) {
		if failInspector.Load() {
			return deploy.ChartInspectorCoords{}, errors.New("injected: no cdc-configmap template")
		}
		return deploy.ChartInspectorCoords{Name: "ci", Namespace: "krateo-system"}, nil
	})
	e.wantOwned("start")

	failList.Store(true)
	e.wantUnknown("list", "cannot list the definitions using the target")
	failList.Store(false)
	e.wantOwned("after list")

	failInspector.Store(true)
	e.wantUnknown("inspector", "cannot resolve where the chart-inspector lives")
	failInspector.Store(false)
	e.wantOwned("after inspector")
}
