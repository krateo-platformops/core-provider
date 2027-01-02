//go:build envtest

package inspectorkinds

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/core-provider/internal/envtestreap"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

const roleName = "cp-chart-inspector-krateo-system-crds"

type world struct {
	*testing.T
	cfg  *rest.Config
	kube client.Client
	keep *Keeper
}

func apiServer(t *testing.T) *world {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("KUBEBUILDER_ASSETS is not set: this test exists to run against a real apiserver, and a skip would read as a pass")
	}
	env := &envtest.Environment{}
	cfg, err := envtestreap.Start(env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = envtestreap.Stop(env) })
	s := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(s)
	_ = apiextensionsv1.AddToScheme(s)
	kube, err := client.New(cfg, client.Options{Scheme: s})
	if err != nil {
		t.Fatal(err)
	}
	return &world{T: t, cfg: cfg, kube: kube}
}

// start runs a core-provider with the keeper, until stop.
func (w *world) start(mode Mode) (stop func()) {
	w.Helper()
	mgr, err := ctrl.NewManager(w.cfg, ctrl.Options{Scheme: w.kube.Scheme(), Metrics: metricsserver.Options{BindAddress: "0"}})
	if err != nil {
		w.Fatal(err)
	}
	w.keep, err = Setup(mgr, Options{Mode: mode, Role: roleName, SkipNameValidation: ptr.To(true)}, logging.NewNopLogger())
	if err != nil {
		w.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	return func() {
		cancel()
		if err := <-done; err != nil {
			w.Errorf("manager: %v", err)
		}
	}
}

func (w *world) bind() *rbacv1.ClusterRoleBinding {
	w.Helper()
	b := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: roleName, Labels: map[string]string{RoleLabel: RoleLabelCRDs, "app.kubernetes.io/instance": "cp", "app.kubernetes.io/managed-by": "Helm", "helm.sh/chart": "core-provider-2.13.207"}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: roleName},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "chart-inspector", Namespace: "krateo-system"}},
	}
	if err := w.kube.Create(context.Background(), b); err != nil {
		w.Fatal(err)
	}
	return b
}

func crd(plural, group string) *apiextensionsv1.CustomResourceDefinition {
	kind := strings.ToUpper(plural[:1]) + plural[1:]
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: plural + "." + group},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: group, Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: plural, Singular: strings.ToLower(kind), Kind: kind, ListKind: kind + "List"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: ptr.To(true)}}}},
		},
	}
}

func (w *world) create(o client.Object) {
	w.Helper()
	if err := w.kube.Create(context.Background(), o); err != nil {
		w.Fatal(err)
	}
}

func (w *world) delete(o client.Object) {
	w.Helper()
	if err := w.kube.Delete(context.Background(), o); err != nil {
		w.Fatal(err)
	}
}

// role is the live role, nil if there is none.
func (w *world) role() *rbacv1.ClusterRole {
	w.Helper()
	r := &rbacv1.ClusterRole{}
	err := w.kube.Get(context.Background(), client.ObjectKey{Name: roleName}, r)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		w.Fatal(err)
	}
	return r
}

func (w *world) kinds() string {
	w.Helper()
	r := w.role()
	if r == nil {
		return "no role"
	}
	var out []string
	for _, rule := range r.Rules {
		for _, res := range rule.Resources {
			out = append(out, res+"."+rule.APIGroups[0])
		}
	}
	return strings.Join(out, " ")
}

func (w *world) eventually(what, want string, got func() string) {
	w.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for got() != want {
		if time.Now().After(deadline) {
			w.Fatalf("%s: %q after 20 s, want %q", what, got(), want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestEnvtest_TheRoleFollowsTheCRDs(t *testing.T) {
	t.Attr("okf-feature", "chart-inspector-kinds")
	w := apiServer(t)
	w.create(crd("early", "a.example.com"))
	binding := w.bind()
	stop := w.start(On)
	w.eventually("a CRD that was there before the start", "early.a.example.com", w.kinds)

	r := w.role()
	if len(r.OwnerReferences) != 1 || r.OwnerReferences[0].UID != binding.UID || r.OwnerReferences[0].Kind != "ClusterRoleBinding" {
		t.Errorf("owner = %+v, want the chart's binding: without it nothing removes the role after a switch to off", r.OwnerReferences)
	}
	if r.Labels["app.kubernetes.io/managed-by"] != "core-provider" || r.Labels["app.kubernetes.io/instance"] != "cp" || r.Labels["helm.sh/chart"] != "" {
		t.Errorf("labels = %v", r.Labels)
	}

	// Each write of the role is an event too, and brings one more pass. Only without one does a CRD's own event count.
	quiet := func() { time.Sleep(3 * gather) }
	quiet()
	w.create(crd("later", "b.example.com"))
	w.eventually("a CRD added later", "early.a.example.com later.b.example.com", w.kinds)
	quiet()
	w.delete(crd("early", "a.example.com"))
	w.eventually("a CRD removed", "later.b.example.com", w.kinds)

	quiet()
	r = w.role()
	r.Rules = append(r.Rules, rbacv1.PolicyRule{APIGroups: []string{"*"}, Resources: []string{"*"}, Verbs: []string{"*"}})
	if err := w.kube.Update(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	w.eventually("changed by hand", "later.b.example.com", w.kinds)
	quiet()
	w.delete(r)
	w.eventually("deleted by hand", "later.b.example.com", w.kinds)

	// While core-provider is down the role stays, and the next start catches up.
	stop()
	w.create(crd("meanwhile", "c.example.com"))
	w.delete(crd("later", "b.example.com"))
	time.Sleep(1500 * time.Millisecond)
	if got := w.kinds(); got != "later.b.example.com" {
		t.Errorf("without core-provider the role changed to %q", got)
	}
	defer w.start(On)()
	w.eventually("after the restart", "meanwhile.c.example.com", w.kinds)
}

// An operator brings its CRDs in one go: a write for each would be a write of the whole role for each.
func TestEnvtest_ManyCRDsAtOnceAreFewWrites(t *testing.T) {
	w := apiServer(t)
	w.bind()
	w.create(crd("first", "a.example.com"))
	defer w.start(On)()
	w.eventually("the first", "first.a.example.com", w.kinds)
	writes := map[string]bool{}
	began := time.Now()
	for i := range 150 {
		w.create(crd(fmt.Sprintf("many%03d", i), "b.example.com"))
		writes[w.role().ResourceVersion] = true
	}
	took := time.Since(began)
	w.eventually("all 151", "151", func() string {
		r := w.role()
		writes[r.ResourceVersion] = true
		return fmt.Sprint(len(kindsOf(r.Rules)))
	})
	// At most one write in each second of the burst, and the last one.
	most := int(took/gather) + 3
	t.Logf("150 CRDs in %s: %d states of the role", took.Round(time.Millisecond), len(writes))
	if len(writes) > most {
		t.Errorf("%d states of the role for 150 CRDs in %s, want at most %d", len(writes), took, most)
	}
}

func TestEnvtest_EnsureHasTheKindInTheRoleWhenItReturns(t *testing.T) {
	t.Attr("okf-feature", "chart-inspector-kinds")
	w := apiServer(t)
	w.bind()
	w.create(crd("early", "a.example.com"))
	stop := w.start(On)
	w.eventually("the start", "early.a.example.com", w.kinds)
	stop()
	// The CRD was written a moment ago, and the cache doesn't show it yet.
	w.keep.seen = staleReader{w.kube}

	w.create(crd("fireworks", "composition.krateo.io"))
	kind := schema.GroupResource{Group: "composition.krateo.io", Resource: "fireworks"}
	if err := w.keep.Ensure(context.Background(), kind); err != nil {
		t.Fatal(err)
	}
	if got, want := w.kinds(), "early.a.example.com fireworks.composition.krateo.io"; got != want {
		t.Errorf("right after Ensure: %q, want %q", got, want)
	}
}

// Without the chart's binding the role would give nobody anything: with On no controller starts on such a promise, with
// Report nothing waits for it.
func TestEnvtest_EnsureWithoutTheBinding(t *testing.T) {
	w := apiServer(t)
	kind := schema.GroupResource{Group: "composition.krateo.io", Resource: "fireworks"}
	stop := w.start(On)
	err := w.keep.Ensure(context.Background(), kind)
	if err == nil || !strings.Contains(err.Error(), roleName) {
		t.Errorf("mode on: %v, want an error that names the role", err)
	}
	stop()
	stop = w.start(Report)
	if err := w.keep.Ensure(context.Background(), kind); err != nil {
		t.Errorf("mode report: %v, want nil", err)
	}
	stop()
	if w.role() != nil {
		t.Error("a role without a binding was written: nothing would ever remove it")
	}
	var off *Keeper
	if err := off.Ensure(context.Background(), kind); err != nil {
		t.Errorf("mode off: %v", err)
	}
}

func TestEnvtest_ARoleOfSomebodyElseIsLeftAlone(t *testing.T) {
	w := apiServer(t)
	w.bind()
	w.create(&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: roleName}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{"x.example.com"}, Resources: []string{"mine"}, Verbs: []string{"get"}}}})
	defer w.start(On)()
	err := w.keep.Ensure(context.Background(), schema.GroupResource{Group: "a.example.com", Resource: "early"})
	if err == nil || !strings.Contains(err.Error(), "is not core-provider's") {
		t.Errorf("%v, want a refusal to overwrite it", err)
	}
	if got := w.kinds(); got != "mine.x.example.com" {
		t.Errorf("the role was changed to %q", got)
	}
}

// staleReader is a cache that has seen no CRD yet.
type staleReader struct{ client.Reader }

func (staleReader) List(context.Context, client.ObjectList, ...client.ListOption) error { return nil }

func TestEnvtest_AKindGoesOnlyWhenTheAPIServerSaysSo(t *testing.T) {
	w := apiServer(t)
	w.bind()
	w.create(crd("early", "a.example.com"))
	stop := w.start(On)
	w.eventually("the start", "early.a.example.com", w.kinds)
	stop()
	w.keep.seen = staleReader{w.kube}
	if err := w.keep.sync(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if got := w.kinds(); got != "early.a.example.com" {
		t.Errorf("a cache that lags took the kind away: %q", got)
	}
	w.delete(crd("early", "a.example.com"))
	w.eventually("the CRD is gone", "true", func() string {
		return fmt.Sprint(apierrors.IsNotFound(w.kube.Get(context.Background(), client.ObjectKey{Name: "early.a.example.com"}, &apiextensionsv1.CustomResourceDefinition{})))
	})
	if err := w.keep.sync(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if got := w.kinds(); got != "" {
		t.Errorf("the kind of a CRD that is gone is still there: %q", got)
	}
}
