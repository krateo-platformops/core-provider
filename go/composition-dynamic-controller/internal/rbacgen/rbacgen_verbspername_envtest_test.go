//go:build envtest

// The derived role against a real API server, used by an identity that holds nothing else: what each object
// name allows, and a helm install, upgrade and uninstall with only these rights.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use -p path 1.36.0) \
//	go test -tags envtest ./internal/rbacgen/ -run Envtest_VerbsPerName -v
package rbacgen

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	helmv3 "github.com/krateo-platformops/plumbing/helm/v3"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/chartinspector"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/envtestreap"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/rbac"
)

// namesEnv is an API server with an administrator (admin) and the identity the derived role is bound to (as),
// the ServiceAccount sa-ns/sa.
type namesEnv struct {
	ctx   context.Context
	cfg   *rest.Config // the identity's
	admin kubernetes.Interface
	as    kubernetes.Interface
	inst  *rbac.RBACInstaller
}

func startNames(t *testing.T) *namesEnv {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS unset")
	}
	env := &envtest.Environment{}
	cfg, err := envtestreap.Start(env)
	require.NoError(t, err)
	t.Cleanup(func() { _ = envtestreap.Stop(env) })
	as := rest.CopyConfig(cfg)
	as.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:sa-ns:sa"}
	inst := rbac.NewRBACInstaller(dynamic.NewForConfigOrDie(cfg))
	inst.Prune = &rbac.PruneConfig{Mode: rbac.PruneOn, Ref: "g/r/ns/c", Digest: "d"} // its Owner: see apply
	return &namesEnv{ctx: context.Background(), cfg: as, admin: kubernetes.NewForConfigOrDie(cfg), as: kubernetes.NewForConfigOrDie(as), inst: inst}
}

// namespace creates ns and lets the identity keep helm's release records there: Secrets, which no chart of
// these tests has, so this grant cannot stand in for a right the derived role lacks. It returns once the
// grant works, so what is refused from then on is refused to an identity the API server knows.
func (e *namesEnv) namespace(t *testing.T, ns string) {
	t.Helper()
	_, err := e.admin.CoreV1().Namespaces().Create(e.ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = e.admin.RbacV1().Roles(ns).Create(e.ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "release-records"},
		Rules: []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"*"}}}}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = e.admin.RbacV1().RoleBindings(ns).Create(e.ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "release-records"},
		RoleRef:  rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: "release-records"},
		Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: "sa", Namespace: "sa-ns"}}}, metav1.CreateOptions{})
	require.NoError(t, err)
	e.waitCan(t, ns, "list", "secrets", "", true)
}

func (e *namesEnv) configMap(t *testing.T, ns, name string) {
	t.Helper()
	_, err := e.admin.CoreV1().ConfigMaps(ns).Create(e.ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{})
	require.NoError(t, err)
}

func (e *namesEnv) exists(t *testing.T, ns, name string) bool {
	t.Helper()
	_, err := e.admin.CoreV1().ConfigMaps(ns).Get(e.ctx, name, metav1.GetOptions{})
	if !apierrors.IsNotFound(err) {
		require.NoError(t, err)
	}
	return err == nil
}

// waitCan waits until the API server has seen the last write of a role: it then answers want.
func (e *namesEnv) waitCan(t *testing.T, ns, verb, resource, name string, want bool) {
	t.Helper()
	require.Eventuallyf(t, func() bool {
		r, err := e.as.AuthorizationV1().SelfSubjectAccessReviews().Create(e.ctx, &authorizationv1.SelfSubjectAccessReview{
			Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace: ns, Verb: verb, Resource: resource, Name: name}}}, metav1.CreateOptions{})
		return err == nil && r.Status.Allowed == want
	}, 20*time.Second, 100*time.Millisecond, "%s %s/%s allowed=%v", verb, resource, name, want)
}

// refused makes the identity get, update, patch and delete the existing ConfigMap and returns the verbs the API
// server refuses. The writes are dry runs: they are authorized like any other and change nothing.
func (e *namesEnv) refused(t *testing.T, ns, name string) []string {
	t.Helper()
	cms, dry := e.as.CoreV1().ConfigMaps(ns), []string{metav1.DryRunAll}
	out := []string{}
	for _, c := range []struct {
		verb string
		do   func() error
	}{
		{"get", func() error { _, err := cms.Get(e.ctx, name, metav1.GetOptions{}); return err }},
		{"update", func() error {
			_, err := cms.Update(e.ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.UpdateOptions{DryRun: dry})
			return err
		}},
		{"patch", func() error {
			_, err := cms.Patch(e.ctx, name, types.MergePatchType, []byte(`{"data":{"k":"v"}}`), metav1.PatchOptions{DryRun: dry})
			return err
		}},
		{"delete", func() error { return cms.Delete(e.ctx, name, metav1.DeleteOptions{DryRun: dry}) }},
	} {
		err := c.do()
		if apierrors.IsForbidden(err) {
			out = append(out, c.verb)
			continue
		}
		require.NoErrorf(t, err, "%s %s", c.verb, name)
	}
	return out
}

var (
	everyVerb  = []string{"get", "update", "patch", "delete"}
	writeVerbs = []string{"update", "patch", "delete"}
)

// apply derives the role of release from what chart-inspector answers and applies it, as a pass does before helm.
// Each release has an owner of its own, which a Settle that follows prunes for.
func (e *namesEnv) apply(t *testing.T, release, ns string, answer ...chartinspector.Resource) *rbac.RBAC {
	t.Helper()
	mi := new(MockChartInspector)
	mi.On("Resources", mock.Anything, mock.Anything).Return(answer, nil)
	p, err := NewRBACGen("sa", "sa-ns", mi).WithBaseName(release).Generate(e.ctx, Parameters{CompositionName: release, CompositionNamespace: ns})
	require.NoError(t, err)
	e.inst.Prune.Owner = types.UID("uid-" + release)
	p.SetOwner(e.inst.Prune.Owner)
	_, err = e.inst.ApplyRBAC(context.Background(), p.DeepCopy())
	require.NoError(t, err)
	return p
}

func readCM(ns, name string) chartinspector.Resource {
	return chartinspector.Resource{Version: "v1", Resource: "configmaps", Namespace: ns, Name: name, Verbs: []string{"get", "list", "watch"}}
}

func writtenCM(ns, name string) chartinspector.Resource {
	return chartinspector.Resource{Version: "v1", Resource: "configmaps", Namespace: ns, Name: name, Verbs: []string{"*"}}
}

func TestEnvtest_VerbsPerName_ReadAndWritten(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac")
	e := startNames(t)
	const ns = "app"
	e.namespace(t, ns)
	for _, name := range []string{"read", "written", "both", "other"} {
		e.configMap(t, ns, name)
		require.Equal(t, everyVerb, e.refused(t, ns, name), "premise: without the derived role the identity has no right on %s", name)
	}

	e.apply(t, "rel", ns, readCM(ns, "read"), writtenCM(ns, "written"), readCM(ns, "both"), writtenCM(ns, "both"))
	e.waitCan(t, ns, "delete", "configmaps", "written", true)

	require.Equal(t, writeVerbs, e.refused(t, ns, "read"), "a name that is only read allows get")
	require.Empty(t, e.refused(t, ns, "written"), "a written name allows everything")
	require.Empty(t, e.refused(t, ns, "both"), "a name both read and written allows everything")
	require.Equal(t, everyVerb, e.refused(t, ns, "other"), "a name nothing observed allows nothing")
	_, err := e.as.CoreV1().ConfigMaps(ns).Create(e.ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "new"}}, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
	require.NoError(t, err, "create carries no name")
}

// namesChart serves a chart with one template.
func namesChart(t *testing.T, version, template string) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range [][2]string{
		{"names/Chart.yaml", "apiVersion: v2\nname: names\nversion: " + version + "\n"},
		{"names/templates/all.yaml", template},
	} {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: f[0], Mode: 0o644, Size: int64(len(f[1]))}))
		_, err := tw.Write([]byte(f[1]))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	tgz := buf.Bytes()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(tgz) }))
	t.Cleanup(srv.Close)
	return fmt.Sprintf("%s/%x/names-%s.tgz", srv.URL, sha256.Sum256(tgz), version)
}

func cmTemplate(name, v string) string {
	return "---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\n  namespace: {{ .Release.Namespace }}\ndata:\n  v: " + v + "\n"
}

// A chart version writes the ConfigMap "shared"; the next one only looks it up, or does not name it any more.
// The derived rules of the next version give no write on that name, and the upgrade still deletes the object:
// the rules of the deployed release stay in the role until the prune, which runs after the upgrade.
func TestEnvtest_VerbsPerName_UpgradeAndUninstall(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac")
	e := startNames(t)
	install := func(t *testing.T, ns string) helmconfig.Client {
		t.Helper()
		e.namespace(t, ns)
		for _, name := range []string{"owned", "shared"} {
			e.configMap(t, ns, name)
			require.Equal(t, everyVerb, e.refused(t, ns, name), "premise: without the derived role the identity has no right on %s", name)
			require.NoError(t, e.admin.CoreV1().ConfigMaps(ns).Delete(e.ctx, name, metav1.DeleteOptions{}))
		}
		e.apply(t, ns, ns, writtenCM(ns, "owned"), writtenCM(ns, "shared"))
		e.waitCan(t, ns, "delete", "configmaps", "shared", true)
		hc, err := helmv3.NewClient(e.cfg, helmv3.WithNamespace(ns))
		require.NoError(t, err)
		t.Cleanup(func() { _ = hc.Close() })
		_, err = hc.Install(e.ctx, ns, namesChart(t, "1.0.0", cmTemplate("owned", "one")+cmTemplate("shared", "one")),
			&helmconfig.InstallConfig{Namespace: ns, ActionConfig: &helmconfig.ActionConfig{}})
		require.NoError(t, err)
		require.True(t, e.exists(t, ns, "shared"), "premise: the first version writes the object")
		return hc
	}
	const looksUp = "{{- $_ := lookup \"v1\" \"ConfigMap\" .Release.Namespace \"shared\" }}\n"

	for _, c := range []struct {
		ns, template string
		answer       func(ns string) []chartinspector.Resource
		refused      []string // on "shared", once the upgrade is done and the role is pruned
	}{
		{"only-reads", looksUp + cmTemplate("owned", "two"), func(ns string) []chartinspector.Resource {
			return []chartinspector.Resource{writtenCM(ns, "owned"), readCM(ns, "shared")}
		}, writeVerbs},
		{"names-no-more", cmTemplate("owned", "two"), func(ns string) []chartinspector.Resource {
			return []chartinspector.Resource{writtenCM(ns, "owned")}
		}, everyVerb},
	} {
		t.Run(c.ns, func(t *testing.T) {
			hc := install(t, c.ns)
			next := e.apply(t, c.ns, c.ns, c.answer(c.ns)...)
			_, err := hc.Reconcile(e.ctx, c.ns, namesChart(t, "2.0.0", c.template), &helmconfig.UpgradeConfig{ActionConfig: &helmconfig.ActionConfig{}})
			require.NoError(t, err)
			owned, err := e.admin.CoreV1().ConfigMaps(c.ns).Get(e.ctx, "owned", metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, "two", owned.Data["v"], "premise: the upgrade ran")
			// helm only logs a deletion that fails, so the object itself is what tells.
			require.False(t, e.exists(t, c.ns, "shared"), "the upgrade did not delete the object the new version does not write")

			require.NoError(t, e.inst.Settle(e.ctx, next))
			e.waitCan(t, c.ns, "delete", "configmaps", "shared", false)
			e.configMap(t, c.ns, "shared") // somebody else's now
			require.Equal(t, c.refused, e.refused(t, c.ns, "shared"))
			require.Empty(t, e.refused(t, c.ns, "owned"))

			_, err = hc.Uninstall(e.ctx, c.ns, &helmconfig.UninstallConfig{})
			require.NoError(t, err)
			require.False(t, e.exists(t, c.ns, "owned"), "the uninstall did not delete the release's object")
			require.True(t, e.exists(t, c.ns, "shared"), "the uninstall deleted an object the release does not hold")
		})
	}

	// The control: pruned before the upgrade, the role no longer deletes the object. So the deletions above come
	// from the rule the prune removes, and a prune has to wait for them.
	t.Run("pruned-too-early", func(t *testing.T) {
		const ns = "pruned-too-early"
		hc := install(t, ns)
		require.NoError(t, e.inst.Settle(e.ctx, e.apply(t, ns, ns, writtenCM(ns, "owned"), readCM(ns, "shared"))))
		e.waitCan(t, ns, "delete", "configmaps", "shared", false)
		_, err := hc.Reconcile(e.ctx, ns, namesChart(t, "2.0.0", looksUp+cmTemplate("owned", "two")), &helmconfig.UpgradeConfig{ActionConfig: &helmconfig.ActionConfig{}})
		t.Logf("the upgrade returned: %v", err)
		require.True(t, e.exists(t, ns, "shared"))
	})
}
