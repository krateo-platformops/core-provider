//go:build envtest

package compositiondefinitions

import (
	"context"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/krateo-platformops/core-provider/internal/envtestreap"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/core-provider/internal/tools/health"
	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// The hub's id is read with the manager's UNCACHED API reader (the first remote CompositionDefinition on
// S10, 2.13.157). The chart grants the core `namespaces` kind get only; a cached Get of a kind with no
// informer starts a cluster-wide Namespace informer, which needs list and watch, so it never syncs: the
// Get times out ("failed waiting for *v1.Namespace Informer to sync") and the readiness probe
// (health.CacheSynced, which covers every informer the cache has started) fails for the whole pod.
//
// The client runs as a user whose only grant is namespaces get, against a real apiserver.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use 1.36.0 -p path) \
//	go test -tags envtest ./internal/controllers/compositiondefinitions/ -run HubIDGetOnly -v
func TestHubIDGetOnlyRBACEnvtest(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("KUBEBUILDER_ASSETS is not set: this test exists to run against a real apiserver, and a skip would read as a pass")
	}
	env := &envtest.Environment{}
	cfg, err := envtestreap.Start(env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = envtestreap.Stop(env) })
	ctx := context.Background()
	adminKube := kubernetes.NewForConfigOrDie(cfg)

	// The reference id, read as admin: an independent source.
	adminNS, err := adminKube.CoreV1().Namespaces().Get(ctx, "kube-system", metav1.GetOptions{})
	if err != nil || adminNS.UID == "" {
		t.Fatalf("control: admin read of kube-system = %v, %v", adminNS, err)
	}
	wantID := string(adminNS.UID)

	const user = "core-provider-getonly"
	u, err := env.AddUser(envtest.User{Name: user}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adminKube.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: user},
		Rules: []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"namespaces"}, Verbs: []string{"get"}}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := adminKube.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: user},
		Subjects: []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: user}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	// The grant reaches the authorizer after an informer round: wait for get, then assert list and watch
	// are refused, so the run is under the S10 grant.
	userKube := kubernetes.NewForConfigOrDie(u.Config())
	review := func(verb string) (bool, error) {
		r, err := userKube.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{
			Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &authorizationv1.ResourceAttributes{Resource: "namespaces", Verb: verb}}}, metav1.CreateOptions{})
		if err != nil {
			return false, err
		}
		return r.Status.Allowed, nil
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if ok, err := review("get"); err == nil && ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("namespaces get never became allowed for the user")
		}
	}
	for _, verb := range []string{"list", "watch"} {
		if ok, err := review(verb); err != nil || ok {
			t.Fatalf("control: user %s namespaces = allowed %v (err %v), want refused: the test must run under the S10 grant", verb, ok, err)
		}
	}

	// core-provider's two readers, from a cluster built as the manager builds them.
	cl, err := cluster.New(u.Config(), func(o *cluster.Options) { o.Scheme = clientgoscheme.Scheme })
	if err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	go func() { _ = cl.Start(cctx) }()
	if !cl.GetCache().WaitForCacheSync(cctx) {
		t.Fatal("the empty cache did not start")
	}
	// ready is the readiness probe as main.go registers it.
	ready := func() bool {
		return health.CacheSynced(cl.GetCache(), time.Second)(httptest.NewRequest("GET", "/readyz", nil)) == nil
	}
	if !ready() {
		t.Fatal("control: the readiness check is not green before any read")
	}

	// (a) the API reader: the UID, and no informer started, so readiness is untouched.
	got, err := deploy.HubClusterID(ctx, cl.GetAPIReader())
	if err != nil || got != wantID {
		t.Fatalf("HubClusterID(API reader) = %q, %v; want %q", got, err, wantID)
	}
	if !ready() {
		t.Fatal("the readiness check went red after reading the hub id with the API reader: an informer was started")
	}

	// (c) the remote seed path: external.apiReader is what reaches HubClusterID; mgmt is the cached client.
	var seededHub string
	hooks := wiringHooks()
	hooks.hubID = nil // the real HubClusterID
	hooks.seedTarget = func(_ context.Context, _ client.Client, _ dynamic.Interface, o deploy.RemoteSeedOptions) error {
		seededHub = o.HubID
		return nil
	}
	e := &external{mgmt: cl.GetClient(), kube: cl.GetClient(), apiReader: cl.GetAPIReader(),
		mgmtDynamic: wiringFake(), dynamic: wiringFake(), remoteHooks: hooks}
	sctx, scancel := context.WithTimeout(ctx, 20*time.Second)
	defer scancel()
	if err := e.seedRemoteTargetIfNeeded(sctx, wiringCD(true, false), schema.GroupVersionResource{}, schema.GroupVersionKind{}); err != nil {
		t.Fatalf("seedRemoteTargetIfNeeded under get-only RBAC: %v", err)
	}
	if seededHub != wantID {
		t.Fatalf("the seed got hub id %q, want %q", seededHub, wantID)
	}
	if !ready() {
		t.Fatal("the readiness check went red after the remote seed path")
	}

	// (b) CONTROL: the cached client under the same RBAC. This is S10: the Get cannot be served and the
	// readiness check goes red. Without this arm (a) and (c) could pass on a harness that cannot fail.
	bctx, bcancel := context.WithTimeout(ctx, 5*time.Second)
	defer bcancel()
	if id, err := deploy.HubClusterID(bctx, cl.GetClient()); err == nil {
		t.Fatalf("control: the CACHED client read the hub id (%q) under get-only RBAC; the test does not reproduce S10", id)
	}
	if ready() {
		t.Fatal("control: the readiness check stayed green after a cached Namespace Get; the test does not reproduce S10")
	}
}
