//go:build integration
// +build integration

package deploy

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/plumbing/e2e"
	xenv "github.com/krateo-platformops/plumbing/env"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/e2e-framework/klient/k8s/resources"
	"sigs.k8s.io/e2e-framework/pkg/env"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/envfuncs"
	"sigs.k8s.io/e2e-framework/pkg/features"
	"sigs.k8s.io/e2e-framework/support/kind"
)

var (
	testenv     env.Environment
	clusterName string
	namespace   string
)

// integrationLeaseTimings are the controllers' Lease timings these tests run the deploy options with
// (#660): zero is refused by design, so every UndeployOptions and PoolOptions here names a real set.
var integrationLeaseTimings = OwnershipLeaseTimings{Duration: 15 * time.Second, RenewDeadline: 10 * time.Second, RetryPeriod: 2 * time.Second}

func TestMain(m *testing.M) {
	xenv.SetTestMode(true)

	// Every cluster-starting suite pins KUBECONFIG first: kind writes to AND switches
	// ~/.kube/config otherwise, and DestroyCluster then removes that context again, leaving the
	// developer pointed at nothing. Invisible on CI, where there is no kubeconfig worth
	// clobbering. See e2e.PinKubeconfig.
	restore := e2e.PinKubeconfig("cp-deploy")

	namespace = "test-deploy"
	clusterName = "krateo"
	testenv = env.New()

	testenv.Setup(
		envfuncs.CreateCluster(kind.NewProvider(), clusterName),
		e2e.CreateNamespace(namespace),

		func(ctx context.Context, cfg *envconf.Config) (context.Context, error) {
			r, err := resources.New(cfg.Client().RESTConfig())
			if err != nil {
				return ctx, err
			}
			r.WithNamespace(namespace)

			return ctx, nil
		},
	).Finish(
		envfuncs.DeleteNamespace(namespace),
		envfuncs.DestroyCluster(clusterName),
	)

	code := testenv.Run(m)
	restore() // not deferred: os.Exit does not run defers
	os.Exit(code)
}

func TestDeploy(t *testing.T) {
	t.Attr("okf-feature", "per-version-controller")
	os.Setenv("DEBUG", "1")

	f := features.New("Setup").
		Setup(func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			return ctx
		}).Assess("Deploy", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
		cli, err := client.New(cfg.Client().RESTConfig(), client.Options{})
		if err != nil {
			t.Fatalf("failed to create client: %v", err)
			return ctx
		}
		dyn := dynamic.NewForConfigOrDie(cfg.Client().RESTConfig())
		opts := DeployOptions{
			DiscoveryClient:        memory.NewMemCacheClient(discovery.NewDiscoveryClientForConfigOrDie(cfg.Client().RESTConfig())),
			RBACFolderPath:         "testdata",
			DeploymentTemplatePath: "testdata/deploy.yaml",
			ConfigmapTemplatePath:  "testdata/cm.yaml",
			JsonSchemaTemplatePath: "testdata/configmap_jsonschema.yaml",
			JsonSchemaBytes:        []byte(`{"type": "object", "properties": {"key": {"type": "string"}}}`),
			ServiceTemplatePath:    "testdata/service.yaml",
			KubeClient:             cli,
			DynClient:              dyn,
			Namespace:              namespace,
			ControllerNamespace:    namespace,
			GVR: schema.GroupVersionResource{
				Group:    "compositions.krateo.io",
				Version:  "v1alpha1",
				Resource: "fireworksapps",
			},
			Spec: &v1alpha1.ChartInfo{
				Version: "1.1.10",
				Repo:    "fireworks-app",
				Url:     "https://charts.krateo.io",
			},
		}

		dig, err := Deploy(context.Background(), cli, opts)
		assert.NoError(t, err)
		assert.NotNil(t, dig)

		// cdc-pooling step 2: the controller's lease grant is applied beside its ServiceAccount.
		for _, gvr := range []schema.GroupVersionResource{roleGVR, roleBindingGVR} {
			_, err := dyn.Resource(gvr).Namespace(namespace).Get(context.Background(), "fireworksapps-v1alpha1-lease", metav1.GetOptions{})
			assert.NoError(t, err, "the controller's lease %s after Deploy", gvr.Resource)
		}

		return ctx
	}).Assess("Undeploy", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
		cli, err := client.New(cfg.Client().RESTConfig(), client.Options{})
		if err != nil {
			t.Fatalf("failed to create client: %v", err)
			return ctx
		}

		opts := UndeployOptions{
			LeaseTimings:           integrationLeaseTimings,
			DiscoveryClient:        memory.NewMemCacheClient(discovery.NewDiscoveryClientForConfigOrDie(cfg.Client().RESTConfig())),
			RBACFolderPath:         "testdata",
			DeploymentTemplatePath: "testdata/deploy.yaml",
			ConfigmapTemplatePath:  "testdata/cm.yaml",
			JsonSchemaTemplatePath: "testdata/configmap_jsonschema.yaml",
			ServiceTemplatePath:    "testdata/service.yaml",
			JsonSchemaBytes:        []byte(`{"type": "object", "properties": {"key": {"type": "string"}}}`),
			KubeClient:             cli,
			Namespace:              namespace,
			ControllerNamespace:    namespace,
			Spec: &v1alpha1.ChartInfo{
				InsecureSkipVerifyTLS: true,
				Version:               "1.1.10",
				Repo:                  "fireworks-app",
				Url:                   "https://charts.krateo.io",
				Credentials: &v1alpha1.Credentials{
					Username: "admin",
					PasswordRef: &rtv1.SecretKeySelector{
						Key: "password",
						Reference: rtv1.Reference{
							Name:      "test",
							Namespace: "default",
						},
					},
				},
			},
			SkipCRD:       true,
			DynamicClient: dynamic.NewForConfigOrDie(cfg.Client().RESTConfig()),
			GVR: schema.GroupVersionResource{
				Group:    "compositions.krateo.io",
				Version:  "v1alpha1",
				Resource: "fireworksapps",
			},
		}

		err = Undeploy(context.Background(), opts.KubeClient, opts)
		assert.NoError(t, err)

		for _, gvr := range []schema.GroupVersionResource{roleGVR, roleBindingGVR} {
			_, err := opts.DynamicClient.Resource(gvr).Namespace(namespace).Get(context.Background(), "fireworksapps-v1alpha1-lease", metav1.GetOptions{})
			assert.True(t, apierrors.IsNotFound(err), "the controller's lease %s must be gone after Undeploy: %v", gvr.Resource, err)
		}

		return ctx
	},
	).Feature()

	testenv.Test(t, f)
}
func TestLookup(t *testing.T) {
	t.Attr("okf-feature", "per-version-controller")
	os.Setenv("DEBUG", "1")

	f := features.New("Lookup").
		Setup(func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			return ctx
		}).Assess("Lookup Deployment State", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
		cli, err := client.New(cfg.Client().RESTConfig(), client.Options{})
		if err != nil {
			t.Fatalf("failed to create client: %v", err)
			return ctx
		}
		dyn := dynamic.NewForConfigOrDie(cfg.Client().RESTConfig())

		opts := DeployOptions{
			DiscoveryClient:        memory.NewMemCacheClient(discovery.NewDiscoveryClientForConfigOrDie(cfg.Client().RESTConfig())),
			RBACFolderPath:         "testdata",
			DeploymentTemplatePath: "testdata/deploy.yaml",
			ConfigmapTemplatePath:  "testdata/cm.yaml",
			JsonSchemaTemplatePath: "testdata/configmap_jsonschema.yaml",
			ServiceTemplatePath:    "testdata/service.yaml",
			JsonSchemaBytes:        []byte(`{"type": "object", "properties": {"key": {"type": "string"}}}`),
			KubeClient:             cli,
			DynClient:              dyn,
			Namespace:              namespace,
			ControllerNamespace:    namespace,
			GVR: schema.GroupVersionResource{
				Group:    "compositions.krateo.io",
				Version:  "v1alpha1",
				Resource: "fireworksapps",
			},
			Spec: &v1alpha1.ChartInfo{
				InsecureSkipVerifyTLS: true,
				Version:               "1.1.10",
				Repo:                  "fireworks-app",
				Url:                   "https://charts.krateo.io",
				Credentials: &v1alpha1.Credentials{
					Username: "admin",
					PasswordRef: &rtv1.SecretKeySelector{
						Key: "password",
						Reference: rtv1.Reference{
							Name:      "test-secret",
							Namespace: "default",
						},
					},
				},
			},
		}

		// Deploy first to ensure resources exist for lookup
		ddig, err := Deploy(context.Background(), cli, opts)
		assert.NoError(t, err)
		assert.NotEmpty(t, ddig)

		// Perform the lookup
		digest, err := Lookup(context.Background(), cli, opts)
		assert.NoError(t, err)
		assert.NotEmpty(t, digest)

		assert.Equal(t, ddig, digest)

		// docs/design/cdc-pooling.md §5c: the same Kind x version joins pool "general". Deploy hashes
		// the pool's ServiceAccount (it applies none) and re-points the controller's bindings to it, and
		// Lookup must reach the same digest by the same path, or Observe would report a member
		// permanently out of date. Joining also retires the dedicated controller (cutoverToPool).
		member := opts
		member.Pool = "general"
		// What the controller passes for every local definition (compositiondefinitions.poolOptions):
		// the pools of the controller's namespace, rendered from the shipped chart's own assets.
		manifests := renderShippedChart(t, nil)
		member.Pools = &PoolOptions{Namespace: namespace, DynClient: dyn, KubeClient: cli, LeaseTimings: integrationLeaseTimings, Assets: PoolAssets{
			SizingPath:             mountedTemplate(t, manifests, "cdc-deployment.yaml", "pool-sizing.json"),
			ConfigmapTemplatePath:  mountedTemplate(t, manifests, "cdc-configmap.yaml", "pool-configmap.yaml"),
			DeploymentTemplatePath: mountedTemplate(t, manifests, "cdc-deployment.yaml", "pool-deployment.yaml"),
			AuthnURL:               "http://authn.krateo-system.svc:8082",
		}}
		defer func() {
			// The suite shares this cluster: the pool this test made goes with it.
			if err := DeletePool(context.Background(), *member.Pools, "general"); err != nil {
				t.Errorf("removing the pool this test created: %v", err)
			}
		}()
		mdig, err := Deploy(context.Background(), cli, member)
		assert.NoError(t, err)
		assert.NotEqual(t, ddig, mdig, "joining a pool changes the controller's RBAC subject, so the digest must move")
		mlook, err := Lookup(context.Background(), cli, member)
		assert.NoError(t, err)
		assert.Equal(t, mdig, mlook, "Lookup disagrees with Deploy for a pool member")

		dedicated := resourceNamer(opts.GVR.Resource, opts.GVR.Version)
		_, err = dyn.Resource(deploymentGVR).Namespace(namespace).Get(context.Background(), getCDCDeploymentNN(types.NamespacedName{Name: dedicated}).Name, metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(err), "the dedicated Deployment survived joining the pool: %v", err)
		pool := PoolServiceAccount("general", namespace)
		_, err = dyn.Resource(deploymentGVR).Namespace(namespace).Get(context.Background(), PoolNames("general").Workload, metav1.GetOptions{})
		assert.NoError(t, err, "joining a pool did not ensure the pool's Deployment")
		rb, err := dyn.Resource(roleBindingGVR).Namespace(namespace).Get(context.Background(), dedicated, metav1.GetOptions{})
		if assert.NoError(t, err) {
			subjects, _, _ := unstructured.NestedSlice(rb.Object, "subjects")
			for _, s := range subjects {
				m := s.(map[string]any)
				if m["kind"] == "ServiceAccount" {
					assert.Equal(t, pool.Name, m["name"], "the controller's RoleBinding still names %v", m)
				}
			}
		}

		return ctx
	}).Feature()

	testenv.Test(t, f)
}

// #485 through the real Deploy on a real cluster: a chart schema over the 1 MiB ConfigMap limit
// pretty-printed (installer 0.3.635's size) deploys, and the ConfigMap the cluster stores carries
// it compact. Before #485 this Deploy failed with "Too long: may not be more than 1048576 bytes".
func TestDeployStoresTheSchemaCompact(t *testing.T) {
	f := features.New("Deploy a schema over the ConfigMap limit pretty-printed").
		Assess("Deploy", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			cli, err := client.New(cfg.Client().RESTConfig(), client.Options{})
			if err != nil {
				t.Fatalf("failed to create client: %v", err)
			}
			in := prettySchema(1059606)
			if len(in) <= configMapDataLimit {
				t.Fatalf("premise: the fixture must exceed the ConfigMap limit pretty-printed, it is %d B", len(in))
			}
			var want bytes.Buffer
			if err := json.Compact(&want, in); err != nil {
				t.Fatal(err)
			}
			opts := DeployOptions{
				DiscoveryClient:        memory.NewMemCacheClient(discovery.NewDiscoveryClientForConfigOrDie(cfg.Client().RESTConfig())),
				RBACFolderPath:         "testdata",
				DeploymentTemplatePath: "testdata/deploy.yaml",
				ConfigmapTemplatePath:  "testdata/cm.yaml",
				JsonSchemaTemplatePath: "testdata/configmap_jsonschema.yaml",
				JsonSchemaBytes:        in,
				ServiceTemplatePath:    "testdata/service.yaml",
				KubeClient:             cli,
				DynClient:              dynamic.NewForConfigOrDie(cfg.Client().RESTConfig()),
				Namespace:              namespace,
				ControllerNamespace:    namespace,
				GVR:                    schema.GroupVersionResource{Group: "compositions.krateo.io", Version: "v1alpha1", Resource: "bigschemas"},
				Spec:                   &v1alpha1.ChartInfo{Version: "1.1.10", Repo: "fireworks-app", Url: "https://charts.krateo.io"},
			}
			if _, err := Deploy(context.Background(), cli, opts); err != nil {
				t.Fatalf("Deploy with a %d B pretty-printed schema: %v", len(in), err)
			}

			var cms corev1.ConfigMapList
			if err := cli.List(context.Background(), &cms, client.InNamespace(namespace)); err != nil {
				t.Fatal(err)
			}
			found := 0
			for _, cm := range cms.Items {
				s, ok := cm.Data["values.schema.json"]
				if !ok || !strings.Contains(s, "field000000") {
					continue
				}
				found++
				if s != want.String() {
					t.Errorf("ConfigMap %s stores %d B, want json.Compact of the chart's file (%d B)", cm.Name, len(s), want.Len())
				}
			}
			if found != 1 {
				t.Errorf("found %d ConfigMaps carrying this schema in %s (of %d), want 1", found, namespace, len(cms.Items))
			}
			return ctx
		}).Feature()

	testenv.Test(t, f)
}
