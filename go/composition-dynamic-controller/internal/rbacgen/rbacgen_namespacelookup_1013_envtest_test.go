//go:build envtest

// #1013 against a real API server: the chart-inspector answer for a Namespace the chart only looks up
// (get, list, watch) must not make the controller create it, label it, or annotate it; one the chart
// renders (`*`) is still adopted.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use -p path 1.36.0) \
//	go test -tags envtest ./internal/rbacgen/ -run Envtest_1013 -v
package rbacgen

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/chartinspector"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/envtestreap"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/rbac"
)

type env1013 struct {
	ctx  context.Context
	kube kubernetes.Interface
	inst *rbac.RBACInstaller
}

func start1013(t *testing.T) *env1013 {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS unset")
	}
	env := &envtest.Environment{}
	cfg, err := envtestreap.Start(env)
	require.NoError(t, err)
	t.Cleanup(func() { _ = envtestreap.Stop(env) })
	return &env1013{ctx: context.Background(), kube: kubernetes.NewForConfigOrDie(cfg), inst: rbac.NewRBACInstaller(dynamic.NewForConfigOrDie(cfg))}
}

// pass is one reconcile of the derived RBAC for a release: what chart-inspector answers, then Generate,
// then ApplyRBAC.
func (e *env1013) pass(t *testing.T, release string, answer []chartinspector.Resource) {
	t.Helper()
	mi := new(MockChartInspector)
	mi.On("Resources", mock.Anything, mock.Anything).Return(answer, nil)
	g := NewRBACGen("sa", "sa-ns", mi).WithBaseName(release)
	p, err := g.Generate(e.ctx, Parameters{CompositionName: release, CompositionNamespace: "krateo-system"})
	require.NoError(t, err)
	_, err = e.inst.ApplyRBAC(context.Background(), p)
	require.NoError(t, err)
}

func lookedUp(name string) []chartinspector.Resource {
	return []chartinspector.Resource{{Version: "v1", Resource: "namespaces", Name: name, Verbs: []string{"get", "list", "watch"}}}
}

func (e *env1013) create(t *testing.T, name string, labels map[string]string) {
	t.Helper()
	_, err := e.kube.CoreV1().Namespaces().Create(e.ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}, metav1.CreateOptions{})
	require.NoError(t, err)
}

func TestEnvtest_1013_LookedUpMissingNamespaceIsNotCreated(t *testing.T) {
	e := start1013(t)
	for i := 0; i < 3; i++ {
		e.pass(t, "rel-a", lookedUp("ghost-ns"))
	}
	_, err := e.kube.CoreV1().Namespaces().Get(e.ctx, "ghost-ns", metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "a chart that only asks whether the Namespace exists created it: %v", err)
}

func TestEnvtest_1013_LookedUpExistingNamespaceIsNotWritten(t *testing.T) {
	e := start1013(t)
	e.create(t, "existing-ns", nil)
	before, err := e.kube.CoreV1().Namespaces().Get(e.ctx, "existing-ns", metav1.GetOptions{})
	require.NoError(t, err)
	for i := 0; i < 3; i++ {
		e.pass(t, "rel-a", lookedUp("existing-ns"))
	}
	after, err := e.kube.CoreV1().Namespaces().Get(e.ctx, "existing-ns", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, before.Labels, after.Labels)
	require.Equal(t, before.Annotations, after.Annotations)
	require.Equal(t, before.ResourceVersion, after.ResourceVersion, "the Namespace was written")
}

// Two compositions that look up the same Namespace: before, each wrote its own release name into it on
// every pass.
func TestEnvtest_1013_TwoCompositionsLookingUpOneNamespaceDoNotWriteToIt(t *testing.T) {
	e := start1013(t)
	e.create(t, "shared-ns", nil)
	before, err := e.kube.CoreV1().Namespaces().Get(e.ctx, "shared-ns", metav1.GetOptions{})
	require.NoError(t, err)
	for i := 0; i < 4; i++ {
		e.pass(t, "rel-a", lookedUp("shared-ns"))
		e.pass(t, "rel-b", lookedUp("shared-ns"))
	}
	after, err := e.kube.CoreV1().Namespaces().Get(e.ctx, "shared-ns", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, before.ResourceVersion, after.ResourceVersion, "labels now %v annotations %v", after.Labels, after.Annotations)
}

// A system Namespace is looked up all the time ("is this cluster ...").
func TestEnvtest_1013_LookedUpSystemNamespaceIsNotLabelled(t *testing.T) {
	e := start1013(t)
	before, err := e.kube.CoreV1().Namespaces().Get(e.ctx, "kube-system", metav1.GetOptions{})
	require.NoError(t, err)
	e.pass(t, "rel-a", lookedUp("kube-system"))
	after, err := e.kube.CoreV1().Namespaces().Get(e.ctx, "kube-system", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, before.ResourceVersion, after.ResourceVersion)
	require.NotContains(t, after.Labels, "app.kubernetes.io/managed-by")
}

// The control arm: a chart that renders the Namespace (the tracer's `*`) still has it created, and an
// existing unowned one adopted for Helm.
func TestEnvtest_1013_RenderedNamespaceIsStillCreatedAndAdopted(t *testing.T) {
	e := start1013(t)
	rendered := func(name string) []chartinspector.Resource {
		return []chartinspector.Resource{{Version: "v1", Resource: "namespaces", Name: name, Verbs: []string{"*"}}}
	}
	e.pass(t, "rel-a", rendered("new-ns"))
	got, err := e.kube.CoreV1().Namespaces().Get(e.ctx, "new-ns", metav1.GetOptions{})
	require.NoError(t, err, "a rendered Namespace must be created before Helm installs into it")
	require.Equal(t, "Helm", got.Labels["app.kubernetes.io/managed-by"])
	require.Equal(t, "rel-a", got.Annotations["meta.helm.sh/release-name"])

	e.create(t, "old-ns", nil)
	e.pass(t, "rel-a", rendered("old-ns"))
	got, err = e.kube.CoreV1().Namespaces().Get(e.ctx, "old-ns", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "Helm", got.Labels["app.kubernetes.io/managed-by"], "an unowned rendered Namespace must be adopted")
	require.Equal(t, "rel-a", got.Annotations["meta.helm.sh/release-name"])

	// An older chart-inspector sends no verbs: same as rendered.
	e.pass(t, "rel-b", []chartinspector.Resource{{Version: "v1", Resource: "namespaces", Name: "legacy-ns"}})
	_, err = e.kube.CoreV1().Namespaces().Get(e.ctx, "legacy-ns", metav1.GetOptions{})
	require.NoError(t, err)
}

// A Namespace looked up and then deleted is not brought back by the next pass.
func TestEnvtest_1013_LookedUpNamespaceDeletedIsNotRecreated(t *testing.T) {
	e := start1013(t)
	e.create(t, "short-lived", nil)
	e.pass(t, "rel-a", lookedUp("short-lived"))
	require.NoError(t, e.kube.CoreV1().Namespaces().Delete(e.ctx, "short-lived", metav1.DeleteOptions{}))
	require.Eventually(t, func() bool {
		ns, err := e.kube.CoreV1().Namespaces().Get(e.ctx, "short-lived", metav1.GetOptions{})
		return apierrors.IsNotFound(err) || (err == nil && ns.Status.Phase == corev1.NamespaceTerminating)
	}, 5*time.Second, 100*time.Millisecond)
	e.pass(t, "rel-a", lookedUp("short-lived"))
	e.pass(t, "rel-a", lookedUp("short-lived"))
	ns, err := e.kube.CoreV1().Namespaces().Get(e.ctx, "short-lived", metav1.GetOptions{})
	if err == nil {
		// envtest runs no namespace controller: the Namespace stays Terminating, which is not a re-creation.
		require.Equal(t, corev1.NamespaceTerminating, ns.Status.Phase)
		require.NotContains(t, ns.Labels, "app.kubernetes.io/managed-by")
	} else {
		require.True(t, apierrors.IsNotFound(err), "not recreated: %v", err)
	}
}

// DELETING a composition refreshes the derived RBAC through the same applyDerivedRBAC (composition.go,
// Delete) -> Generate -> ApplyRBAC pipeline, so the pass above IS the delete-path pass. Pinned here with
// a release name of a composition being deleted: a missing looked-up Namespace is not created for the
// uninstall, an existing one is not touched.
func TestEnvtest_1013_DeletePathRefreshDoesNotCreateOrLabelLookedUpNamespaces(t *testing.T) {
	e := start1013(t)
	e.create(t, "kept-ns", nil)
	before, err := e.kube.CoreV1().Namespaces().Get(e.ctx, "kept-ns", metav1.GetOptions{})
	require.NoError(t, err)
	e.pass(t, "rel-being-deleted", append(lookedUp("kept-ns"), lookedUp("never-existed")...))
	_, err = e.kube.CoreV1().Namespaces().Get(e.ctx, "never-existed", metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "the delete-path refresh created a Namespace: %v", err)
	after, err := e.kube.CoreV1().Namespaces().Get(e.ctx, "kept-ns", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, before.ResourceVersion, after.ResourceVersion)
	require.Equal(t, before.Labels, after.Labels)
	require.Equal(t, before.Annotations, after.Annotations)
}

// A template that calls `fail` when the lookup is empty: chart-inspector's dry-run render fails, it
// answers with an error and no list, Generate returns the error and ApplyRBAC is never reached.
func TestEnvtest_1013_FailingRenderCreatesNothing(t *testing.T) {
	e := start1013(t)
	mi := new(MockChartInspector)
	mi.On("Resources", mock.Anything, mock.Anything).Return([]chartinspector.Resource(nil), assertErr{})
	_, err := NewRBACGen("sa", "sa-ns", mi).WithBaseName("rel-a").Generate(e.ctx, Parameters{CompositionName: "rel-a", CompositionNamespace: "krateo-system"})
	require.Error(t, err)
	_, err = e.kube.CoreV1().Namespaces().Get(e.ctx, "ghost-ns", metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
}

type assertErr struct{}

func (assertErr) Error() string { return "render failed: namespace does not exist" }
