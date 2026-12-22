//go:build envtest

package deploy

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/envtestreap"
	"github.com/krateo-platformops/core-provider/internal/tools/spokerbac"
	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// The documented remote-target role (docs/how-to/remote-target-rbac.yaml) against a REAL apiserver, for the
// remote seed and teardown and the credential and pull-secret projections.
//
// An envtest apiserver is the spoke; a ServiceAccount is bound to the role and core-provider's real
// functions run through a client that impersonates it (the same typed and dynamic clients
// clusterkube.Remote builds, impersonating, so RBAC authorizes every request). The hub side is a fake
// dynamic client holding the source Secrets. Run: SeedRemoteTarget (namespace, compositiondefinitions CRD,
// shadow CompositionDefinition and its status; a second run updates it), ProjectChartCredential and
// ProjectPullSecret (create, then update when the hub Secret changed), then DeleteProjectedChartCredential,
// DeleteProjectedPullSecret and TeardownRemoteSeed (last one out: the CRD goes too).
//
//   - Control: the role as documented at 2.13.159 has no core.krateo.io rule, so the seed must fail with a
//     Forbidden on compositiondefinitions.
//   - Mutants: each verb of the rules these paths use is removed in turn (see mutants below); the path
//     that uses it must fail with a Forbidden naming that verb and resource. A mutant that changed no
//     rule fails the test.
//
// Not run here: Deploy, Undeploy and ProjectChartInspector (they need the chart's RBAC assets and the hub's
// chart-inspector objects), the CRD version-prune, the admission policies; they are covered only by the
// table test TestEverySpokeCallIsGranted, which maps each enumerated call to a rule and is WEAKER: it
// proves the role names the verb, not that the code sends it.
func TestDocumentedRoleLetsTheSeedAndProjectionsRun(t *testing.T) {
	t.Attr("okf-feature", "remote-targets")
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("KUBEBUILDER_ASSETS is not set: this test exists to run against a real apiserver, and a skip would read as a pass")
	}
	env := &envtest.Environment{}
	cfg, err := envtestreap.Start(env)
	if err != nil {
		t.Fatalf("start envtest apiserver: %v", err)
	}
	t.Cleanup(func() { _ = envtestreap.Stop(env) })

	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = apiextensionsv1.AddToScheme(scheme)
	admin, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}

	docs, err := spokerbac.DocsRole()
	if err != nil {
		t.Fatal(err)
	}
	old, err := spokerbac.OldRole()
	if err != nil {
		t.Fatal(err)
	}

	n := 0
	run := func(role *rbacv1.ClusterRole) error {
		n++
		cleanSeededSpoke(t, ctx, admin, cfg)
		spokeCfg, err := spokerbac.Install(ctx, admin, cfg, role, fmt.Sprintf("seed-%d", n))
		if err != nil {
			t.Fatal(err)
		}
		return exerciseSeedAndProjections(ctx, spokeCfg, scheme, n)
	}

	t.Run("the documented role: no Forbidden on any seed, projection or teardown path", func(t *testing.T) {
		if err := run(docs); err != nil {
			t.Fatalf("seed and projections against the documented role: %v", err)
		}
	})

	t.Run("control: the role documented at 2.13.159 is refused on the shadow CompositionDefinition", func(t *testing.T) {
		err := run(old)
		if err == nil {
			t.Fatal("the 2.13.159 role let the seed run: the check cannot tell a role without core.krateo.io from one with it")
		}
		if !strings.Contains(err.Error(), `compositiondefinitions.core.krateo.io is forbidden`) {
			t.Errorf("error %q does not name a Forbidden on compositiondefinitions.core.krateo.io", err)
		}
	})

	// Each is a verb the documented role grants and these paths send. The expected Forbidden is on the
	// resource the verb is removed from.
	mutants := []struct{ group, resource, verb string }{
		{"core.krateo.io", "compositiondefinitions", "get"},
		{"core.krateo.io", "compositiondefinitions", "create"},
		{"core.krateo.io", "compositiondefinitions", "update"},
		{"core.krateo.io", "compositiondefinitions", "list"},
		{"core.krateo.io", "compositiondefinitions", "delete"},
		{"core.krateo.io", "compositiondefinitions/status", "update"},
		{"", "namespaces", "get"},
		{"", "namespaces", "create"},
		{"", "secrets", "get"},
		{"", "secrets", "create"},
		{"", "secrets", "update"},
		{"", "secrets", "list"},
		{"", "secrets", "delete"},
		{"apiextensions.k8s.io", "customresourcedefinitions", "create"},
		{"apiextensions.k8s.io", "customresourcedefinitions", "get"},
		{"apiextensions.k8s.io", "customresourcedefinitions", "delete"},
	}
	for _, m := range mutants {
		t.Run(fmt.Sprintf("mutant: %s/%s without %s", m.group, m.resource, m.verb), func(t *testing.T) {
			mutant, changed := spokerbac.Without(docs, m.group, m.resource, m.verb)
			if changed == 0 {
				t.Fatalf("the documented role has no %q on %s/%s to remove", m.verb, m.group, m.resource)
			}
			err := run(mutant)
			if err == nil {
				t.Fatalf("the seed and projection paths passed without %q on %s/%s: that verb is not exercised", m.verb, m.group, m.resource)
			}
			res := m.resource
			if want := fmt.Sprintf(`cannot %s resource "%s"`, m.verb, res); !strings.Contains(err.Error(), want) {
				t.Errorf("without %s on %s the failure was %q, want a Forbidden containing %q", m.verb, m.resource, err, want)
			}
		})
	}
}

// exerciseSeedAndProjections runs the paths through a client that impersonates the role's ServiceAccount and
// returns every error joined. Namespaces carry the run number so a run never meets another run's namespace.
func exerciseSeedAndProjections(ctx context.Context, spokeCfg *rest.Config, scheme *runtime.Scheme, n int) error {
	kube, err := client.New(spokeCfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	dyn := dynamic.NewForConfigOrDie(spokeCfg)

	const hubID = "hub-uid-for-rbac-test"
	cdNS, secNS, pullNS := fmt.Sprintf("rbac-cd-%d", n), fmt.Sprintf("rbac-cred-%d", n), fmt.Sprintf("rbac-pull-%d", n)
	// The two credential forms are mutually exclusive on a CompositionDefinition (the CRD refuses both), so the
	// definition that is seeded carries the password reference and the pull-secret projection is driven with
	// its own chart spec.
	chart := &compositiondefinitionsv1alpha1.ChartInfo{
		Url: "oci://example/chart", Version: "1.0.0",
		Credentials: &compositiondefinitionsv1alpha1.Credentials{
			Username:    "u",
			PasswordRef: &rtv1.SecretKeySelector{Reference: rtv1.Reference{Namespace: secNS, Name: "chart-cred"}, Key: "password"},
		},
	}
	pullChart := &compositiondefinitionsv1alpha1.ChartInfo{
		Url: "oci://example/chart", Version: "1.0.0",
		Credentials: &compositiondefinitionsv1alpha1.Credentials{
			PullSecretRef: &compositiondefinitionsv1alpha1.PullSecretReference{Namespace: pullNS, Name: "pull"},
		},
	}
	hubSecrets := func(password string) *dynamicfake.FakeDynamicClient {
		cred := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": "Secret",
			"metadata": map[string]interface{}{"namespace": secNS, "name": "chart-cred"},
			"data":     map[string]interface{}{"password": rbacB64(password)},
		}}
		pull := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1", "kind": "Secret",
			"metadata": map[string]interface{}{"namespace": pullNS, "name": "pull",
				"annotations": map[string]interface{}{pullsecret.AllowedNamespacesAnnotation: cdNS}},
			"type": "kubernetes.io/dockerconfigjson",
			"data": map[string]interface{}{".dockerconfigjson": rbacB64(`{"auths":{"example":{"auth":"` + rbacB64("u:"+password) + `"}}}`)},
		}}
		return dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), cred, pull)
	}

	opts := func(c *compositiondefinitionsv1alpha1.ChartInfo) RemoteSeedOptions {
		o := seedOpts(hubID)
		o.Namespace, o.CDName, o.Chart = cdNS, "app", c
		return o
	}
	var errs []error
	add := func(what string, err error) {
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", what, err))
		}
	}
	add("seed", SeedRemoteTarget(ctx, kube, dyn, opts(chart)))
	add("project credential", ProjectChartCredential(ctx, hubSecrets("one"), dyn, chart))
	add("project pull secret", ProjectPullSecret(ctx, hubSecrets("one"), dyn, cdNS, "app", pullChart))
	// A changed chart and changed hub Secrets: the shadow is updated, the copies are updated.
	changed := chart.DeepCopy()
	changed.Version = "1.0.1"
	add("seed again", SeedRemoteTarget(ctx, kube, dyn, opts(changed)))
	add("project credential again", ProjectChartCredential(ctx, hubSecrets("two"), dyn, changed))
	add("project pull secret again", ProjectPullSecret(ctx, hubSecrets("two"), dyn, cdNS, "app", pullChart))

	add("delete credential", DeleteProjectedChartCredential(ctx, dyn, cdNS, "app", changed))
	add("delete pull secret", DeleteProjectedPullSecret(ctx, dyn, cdNS, "app", pullChart))
	add("teardown", TeardownRemoteSeed(ctx, kube, dyn, RemoteSeedTeardownOptions{
		Namespace: cdNS, CDName: "app", HubID: hubID,
		ChartInspector: ChartInspectorCoords{Name: "chart-inspector", Namespace: "krateo-system", Port: 8081},
	}))
	return errors.Join(errs...)
}

// cleanSeededSpoke returns the shared apiserver to a clean slate with the admin identity: no shadow
// definitions, no compositiondefinitions CRD. Namespaces are not reused (each run has its own).
func cleanSeededSpoke(t *testing.T, ctx context.Context, admin client.Client, cfg *rest.Config) {
	t.Helper()
	dyn := dynamic.NewForConfigOrDie(cfg)
	if list, err := dyn.Resource(compositionDefinitionGVR).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{}); err == nil {
		for _, it := range list.Items {
			if err := dyn.Resource(compositionDefinitionGVR).Namespace(it.GetNamespace()).Delete(ctx, it.GetName(), metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				t.Fatal(err)
			}
		}
	}
	crd := &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: compositionDefinitionGVR.Resource + "." + compositionDefinitionGVR.Group}}
	if err := admin.Delete(ctx, crd); err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		err := admin.Get(ctx, client.ObjectKeyFromObject(crd), &apiextensionsv1.CustomResourceDefinition{})
		if apierrors.IsNotFound(err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the compositiondefinitions CRD would not go: %v", err)
		}
	}
}

func rbacB64(s string) string {
	return base64.StdEncoding.EncodeToString([]byte(s))
}
