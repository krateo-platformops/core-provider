//go:build envtest

package compositionmirror

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/internal/envtestreap"
	"github.com/krateo-platformops/core-provider/internal/tools/spokerbac"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// The documented remote-target role (docs/how-to/remote-target-rbac.yaml) against a REAL apiserver,
// as the identity core-provider acts as on a spoke.
//
// An envtest apiserver is the spoke. A ServiceAccount is bound to the role and the spoke client is built
// as that identity (the same dynamic client core-provider builds through clusterkube.Remote, here
// impersonating the ServiceAccount, so every request is authorized by RBAC). The hub is a fake client:
// the hub's own permissions are not under test. core-provider's real mirror code then runs against the
// spoke: reflectInstances (mirrorDown create and update, the spoke status read-back, garbageCollect's
// list and delete) and the teardown's garbageCollectWhere, plus spokeServes (the discovery question
// asked on a 404).
//
//   - Control: the role as documented at 2.13.159 (get/list/watch/delete on composition.krateo.io) must
//     produce the Forbidden the S10 run hit. Without it a pass here could mean "nothing was enforced".
//   - Mutants: each verb of the composition.krateo.io rule is removed in turn; the path that uses it must
//     fail with a Forbidden naming that verb. A mutant that changed no rule fails the test.
//
// What this does NOT run: reconcileDelete itself (it needs the hub's CompositionDefinition client and the
// hub Compositions' owner labels; the teardown's spoke call, garbageCollectWhere, is run directly).
func TestDocumentedRoleLetsTheMirrorWriteOnTheSpoke(t *testing.T) {
	t.Attr("okf-feature", "composition-mirror")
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
	rbacInstallPortalCRD(t, ctx, admin)
	if err := admin.Create(ctx, rbacNamespaceObj(testNamespace)); err != nil {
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
		spokeCfg, err := spokerbac.Install(ctx, admin, cfg, role, fmt.Sprintf("spoke-%d", n))
		if err != nil {
			t.Fatal(err)
		}
		rbacCleanSpoke(t, ctx, cfg)
		return exerciseMirror(ctx, spokeCfg)
	}

	t.Run("the documented role: no Forbidden on any mirror path", func(t *testing.T) {
		if err := run(docs); err != nil {
			t.Fatalf("the mirror paths against the documented role: %v", err)
		}
	})

	t.Run("control: the role documented at 2.13.159 reproduces the S10 Forbidden", func(t *testing.T) {
		err := run(old)
		if err == nil {
			t.Fatal("the 2.13.159 role let the mirror write: the check cannot tell a role without create/update from one with it")
		}
		for _, want := range []string{`portals.composition.krateo.io is forbidden`, `cannot create resource "portals"`} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not contain %q", err, want)
			}
		}
	})

	for _, verb := range []string{"create", "update", "get", "list", "delete"} {
		t.Run("mutant: composition.krateo.io without "+verb, func(t *testing.T) {
			mutant, changed := spokerbac.Without(docs, "composition.krateo.io", "*", verb)
			if changed == 0 {
				t.Fatalf("the documented role has no %q on composition.krateo.io to remove", verb)
			}
			err := run(mutant)
			if err == nil {
				t.Fatalf("the mirror paths passed without %q on composition.krateo.io: that verb is not exercised", verb)
			}
			if want := fmt.Sprintf(`cannot %s resource "portals"`, verb); !strings.Contains(err.Error(), want) {
				t.Errorf("without %q the failure was %q, want a Forbidden containing %q", verb, err, want)
			}
		})
	}

	t.Run("discovery on a 404 is answered under the documented role", func(t *testing.T) {
		spokeCfg, err := spokerbac.Install(ctx, admin, cfg, docs, "spoke-discovery")
		if err != nil {
			t.Fatal(err)
		}
		disc := discovery.NewDiscoveryClientForConfigOrDie(spokeCfg)
		if served, err := spokeServes(disc, testGVR); err != nil || !served {
			t.Fatalf("spokeServes(portals) = %v, %v; want true, nil", served, err)
		}
	})
}

// exerciseMirror runs core-provider's mirror against the spoke reachable with spokeCfg and returns every
// error joined. The sequence uses each spoke verb the mirror sends: create (no mirror yet), get and update
// (the hub spec changed), list and delete (the hub instance is gone, so garbageCollect removes the mirror),
// and then the teardown's garbageCollectWhere on a fresh mirror.
func exerciseMirror(ctx context.Context, spokeCfg *rest.Config) error {
	spoke := dynamic.NewForConfigOrDie(spokeCfg)
	labels := map[string]string{"krateo.io/composition-version": "v1-0-0"}
	hubInst := func(replicas int64) *unstructured.Unstructured {
		return withLabels(portal("portal-a", map[string]interface{}{"replicas": replicas}, false), labels)
	}
	var errs []error
	pass := func(hub dynamic.Interface) {
		errs = append(errs, reflectInstances(ctx, reflectParams{
			hub: hub, resolveSpoke: staticResolver(spoke), defaultTarget: "spoke", gvr: testGVR,
			apiVersion: testAPIVersion, kind: testKind, namespace: testNamespace, log: logging.NewNopLogger(),
		}))
	}
	pass(newFakeDyn(hubInst(2))) // create
	pass(newFakeDyn(hubInst(5))) // update (spec drifted)
	pass(newFakeDyn())           // the hub instance is gone: garbageCollect lists and deletes the mirror

	// Teardown: a mirror exists again, and the definition's teardown removes what it owns.
	pass(newFakeDyn(hubInst(2)))
	errs = append(errs, garbageCollectWhere(ctx, spoke.Resource(testGVR).Namespace(testNamespace), testGVR, nil,
		func(*unstructured.Unstructured) bool { return true }, logging.NewNopLogger()))
	return errors.Join(errs...)
}

func rbacInstallPortalCRD(t *testing.T, ctx context.Context, admin client.Client) {
	t.Helper()
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "portals.composition.krateo.io"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "composition.krateo.io",
			Names: apiextensionsv1.CustomResourceDefinitionNames{Kind: "Portal", ListKind: "PortalList", Plural: "portals", Singular: "portal"},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1-0-0", Served: true, Storage: true,
				Subresources: &apiextensionsv1.CustomResourceSubresources{Status: &apiextensionsv1.CustomResourceSubresourceStatus{}},
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", XPreserveUnknownFields: rbacBoolPtr(true),
				}},
			}},
		},
	}
	if err := admin.Create(ctx, crd); err != nil {
		t.Fatal(err)
	}
	waitPortalsServed(t, ctx, admin)
}

func rbacBoolPtr(b bool) *bool { return &b }

// waitPortalsServed waits until the portals API answers a list.
func waitPortalsServed(t *testing.T, ctx context.Context, admin client.Client) {
	t.Helper()
	for i := 0; i < 100; i++ {
		l := &unstructured.UnstructuredList{}
		l.SetAPIVersion(testAPIVersion)
		l.SetKind("PortalList")
		if err := admin.List(ctx, l, client.InNamespace("default")); err == nil {
			return
		}
		rbacSleepShort()
	}
	t.Fatal("the portals CRD never became served")
}

func rbacCleanSpoke(t *testing.T, ctx context.Context, cfg *rest.Config) {
	t.Helper()
	dyn := dynamic.NewForConfigOrDie(cfg)
	res := dyn.Resource(testGVR).Namespace(testNamespace)
	list, err := res.List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range list.Items {
		if err := res.Delete(ctx, it.GetName(), metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
	}
}
