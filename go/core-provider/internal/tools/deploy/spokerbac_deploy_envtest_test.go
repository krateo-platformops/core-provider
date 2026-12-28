//go:build envtest

package deploy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/core-provider/internal/envtestreap"
	crdclient "github.com/krateo-platformops/core-provider/internal/tools/crd"
	crdutils "github.com/krateo-platformops/core-provider/internal/tools/crd/generation"
	"github.com/krateo-platformops/core-provider/internal/tools/policy"
	"github.com/krateo-platformops/core-provider/internal/tools/spokerbac"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// The documented remote-target role against a REAL apiserver for the biggest spoke paths: Deploy, Lookup and
// Undeploy (the cdc Deployment, ConfigMaps, Service, ServiceAccount and the RBAC it runs as, rendered from the
// SHIPPED templates), the generated CRD and its version add, the CRD prune's storedVersions write
// (DropVersions), ProjectChartInspector and its delete, the composition-version MutatingAdmissionPolicy and
// the number|string ValidatingAdmissionPolicy. They run through a client impersonating a ServiceAccount bound
// to docs/how-to/remote-target-rbac.yaml.
//
// Not a silent pass: after each step the objects are read back as admin. Deploy must have created the
// Deployment, ServiceAccount and ClusterRole; Undeploy must have removed them AND the CRD. That matters for
// one verb in particular: Undeploy tolerates a Forbidden pods list (deploy.go, ErrDrainUnobservable) and
// returns success having left the controller's identity behind, so the test asserts the identity is gone.
//
// What cannot be reached here, and how it is handled:
//   - There is no kubelet and no deployment controller, so the Deployment would never be ready and Deploy's
//     readiness wait (a watch, which is the verb under test) would time out. A goroutine plays the deployment
//     controller as admin: it marks the Deployment available once it exists. The watch is still core-provider's.
//   - RBAC escalation: the Roles and ClusterRoles Deploy creates carry the shipped chart's permissions. The
//     identity holds `bind` and `escalate` (that is the point of those verbs), so the creates succeed; the
//     mutants that remove them must fail, which proves the shipped RBAC is not a subset of the role. A tiny
//     chart whose RBAC fits inside the role was NOT needed.
//
// Control: the role documented at 2.13.159 must fail where its table says it does: the stored-versions write
// (no customresourcedefinitions/status) and the identity left behind by Undeploy (no pods list).
func TestDocumentedRoleLetsDeployUndeployAndTheChartInspectorRun(t *testing.T) {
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
	for _, ns := range []string{"krateo-system", "tenant-a", "creds"} {
		if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
			t.Fatal(err)
		}
	}
	root := mountShipped(t, nil)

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
		spokeCfg, err := spokerbac.Install(ctx, admin, cfg, role, fmt.Sprintf("deploy-%d", n))
		if err != nil {
			t.Fatal(err)
		}
		return exerciseDeployPaths(ctx, cfg, admin, spokeCfg, scheme, root, n)
	}

	t.Run("the documented role: Deploy, Undeploy, the prune and the chart-inspector run with no Forbidden", func(t *testing.T) {
		if err := run(docs); err != nil {
			t.Fatalf("against the documented role: %v", err)
		}
	})

	t.Run("control: the role documented at 2.13.159 fails the prune and leaves the identity behind", func(t *testing.T) {
		err := run(old)
		if err == nil {
			t.Fatal("the 2.13.159 role ran every Deploy and Undeploy path: the check cannot tell it from the documented one (the table says customresourcedefinitions/status and pods list are missing)")
		}
		t.Logf("the 2.13.159 role fails with: %.600s", err)
		for _, want := range []string{
			`cannot update resource "customresourcedefinitions/status"`,
			`still exists after Undeploy`,
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the 2.13.159 role: error does not contain %q:\n%v", want, err)
			}
		}
	})

	without := func(group string, resources []string, verb string) *rbacv1.ClusterRole {
		out := docs
		for _, r := range resources {
			var changed int
			out, changed = spokerbac.Without(out, group, r, verb)
			if changed == 0 {
				t.Fatalf("the documented role has no %q on %s/%s to remove", verb, group, r)
			}
		}
		return out
	}
	for _, m := range []struct {
		name  string
		role  *rbacv1.ClusterRole
		wants []string // any one of these must appear in the failure
	}{
		{"rbac bind", without("rbac.authorization.k8s.io", []string{"roles"}, "bind"), []string{"not currently held", "cannot bind"}},
		{"rbac escalate", without("rbac.authorization.k8s.io", []string{"roles"}, "escalate"), []string{"not currently held", "cannot escalate"}},
		{"deployments watch", without("apps", []string{"deployments"}, "watch"), []string{`cannot watch resource "deployments"`}},
		{"customresourcedefinitions/status update", without("apiextensions.k8s.io", []string{"customresourcedefinitions/status"}, "update"), []string{`cannot update resource "customresourcedefinitions/status"`}},
		{"pods list", without("", []string{"pods"}, "list"), []string{`still exists after Undeploy`}},
	} {
		t.Run("mutant: without "+m.name, func(t *testing.T) {
			err := run(m.role)
			if err == nil {
				t.Fatalf("Deploy, Undeploy and the prune passed without %s: that verb is not exercised by a real path", m.name)
			}
			t.Logf("without %s the paths fail with: %.600s", m.name, err)
			for _, w := range m.wants {
				if strings.Contains(err.Error(), w) {
					return
				}
			}
			t.Errorf("without %s the failure did not contain any of %q:\n%v", m.name, m.wants, err)
		})
	}
}

// exerciseDeployPaths runs the paths as the identity behind spokeCfg and returns every error joined,
// including failed read-backs.
func exerciseDeployPaths(ctx context.Context, cfg *rest.Config, admin client.Client, spokeCfg *rest.Config, scheme *runtime.Scheme, root string, n int) error {
	kube, err := client.New(spokeCfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	dyn := dynamic.NewForConfigOrDie(spokeCfg)
	adminDyn := dynamic.NewForConfigOrDie(cfg)
	disc := memory.NewMemCacheClient(kubernetes.NewForConfigOrDie(spokeCfg).Discovery())

	var errs []error
	add := func(what string, err error) {
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", what, err))
		}
	}

	// --- the composition-version policy, the generated CRD (created, then a second version added), and the
	// number|string policy ---
	add("version policy", policy.EnsureCompositionVersionPolicy(ctx, kube))

	const numberOrString = `{"type":"object","properties":{"threshold":{"anyOf":[{"type":"number"},{"type":"string"}]}}}`
	kind := fmt.Sprintf("Spokerbac%c", 'a'+rune(n%26))
	gen := func(version string) *apiextensionsv1.CustomResourceDefinition {
		c, err := crdutils.GenerateCRD([]byte(numberOrString), schema.GroupVersionKind{Group: "composition.krateo.io", Version: version, Kind: kind})
		if err != nil {
			panic(err)
		}
		return c
	}
	crd1 := gen("v1-8-127")
	gvr, err := crdclient.ApplyOrUpdateCRD(ctx, kube, dyn, crd1)
	add("create the generated CRD", err)
	if _, err := crdclient.ApplyOrUpdateCRD(ctx, kube, dyn, gen("v1-8-128")); err != nil {
		add("add a version to the generated CRD", err)
	}
	crdName := crd1.Name
	if got := &(apiextensionsv1.CustomResourceDefinition{}); admin.Get(ctx, client.ObjectKey{Name: crdName}, got) != nil || len(got.Spec.Versions) < 2 {
		errs = append(errs, fmt.Errorf("after the CRD create and the version add, %s does not carry both versions", crdName))
	}

	paths, _ := crdutils.NumberOrStringPaths([]byte(numberOrString))
	nos := policy.NumberOrStringSpec{CRDName: crdName, Group: gvr.Group, Version: gvr.Version, Resource: gvr.Resource, Paths: paths}
	add("number|string policy", policy.EnsureNumberOrString(ctx, kube, nos))
	if ok, err := policy.NumberOrStringInSync(ctx, kube, nos); err != nil || !ok {
		errs = append(errs, fmt.Errorf("number|string policy in sync = %v, %v", ok, err))
	}
	_, err = policy.TypeCheckWarnings(ctx, kube, crdName, gvr.Version)
	add("number|string type check", err)
	add("number|string sweep", policy.SweepNumberOrString(ctx, kube, crdName, map[string]bool{gvr.Version: true}))
	if p := policyObject("ValidatingAdmissionPolicy", "admissionregistration.k8s.io/v1", policy.NumberOrStringPolicyName(crdName, gvr.Version)); admin.Get(ctx, client.ObjectKey{Name: p.GetName()}, p) != nil {
		errs = append(errs, fmt.Errorf("the number|string policy was not created"))
	}

	// --- the CRD prune's storedVersions write ---
	add("prune (DropVersions)", exercisePrune(ctx, admin, kube, n))

	// --- Deploy, Lookup ---
	nn, _ := controllerObjectName("krateo-system", gvr)
	sa, clusterrole, _, _, _, rerr := createRBACResources(gvr, getCDCrbacNN(nn), getCDCrbacNN(types.NamespacedName{Namespace: "tenant-a", Name: nn.Name}), filepath.Join(root, "cdc-rbac"))
	if rerr != nil {
		return rerr
	}
	dopts := contractDeployOptions(root, nil)
	dopts.GVR, dopts.DynClient, dopts.HubDynClient, dopts.KubeClient, dopts.DiscoveryClient = gvr, dyn, adminDyn, kube, disc
	dopts.DryRunServer = false
	dopts.AuthnSupport, err = AuthnMappingSupport(ctx, dyn)
	add("authn mapping support", err)

	stop := make(chan struct{})
	go playDeploymentController(ctx, admin, nn, stop)
	_, err = Deploy(ctx, kube, dopts)
	close(stop)
	add("Deploy", err)
	if _, err := Lookup(ctx, kube, dopts); err != nil {
		add("Lookup", err)
	}
	expect := func(what string, obj client.Object, key client.ObjectKey, want bool) {
		err := admin.Get(ctx, key, obj)
		switch {
		case want && err != nil:
			errs = append(errs, fmt.Errorf("%s: expected to exist: %v", what, err))
		case !want && err == nil:
			errs = append(errs, fmt.Errorf("%s still exists after Undeploy", what))
		case !want && !apierrors.IsNotFound(err):
			errs = append(errs, fmt.Errorf("%s: reading it back: %v", what, err))
		}
	}
	expect("the controller Deployment", &appsv1.Deployment{}, client.ObjectKey{Namespace: "krateo-system", Name: nn.Name + "-controller"}, true)
	expect("the controller ServiceAccount", &corev1.ServiceAccount{}, client.ObjectKey{Namespace: sa.Namespace, Name: sa.Name}, true)
	expect("the controller ClusterRole", &rbacv1.ClusterRole{}, client.ObjectKey{Name: clusterrole.Name}, true)

	// --- Undeploy, with the CRD ---
	uopts := UndeployOptions{
		GVR: gvr, Namespace: "tenant-a", ControllerNamespace: "krateo-system", Spec: dopts.Spec, DynamicClient: dyn, HubDynamicClient: adminDyn,
		KubeClient: kube, DiscoveryClient: disc, RBACFolderPath: dopts.RBACFolderPath, DeploymentTemplatePath: dopts.DeploymentTemplatePath,
		ConfigmapTemplatePath: dopts.ConfigmapTemplatePath, JsonSchemaTemplatePath: dopts.JsonSchemaTemplatePath,
		ServiceTemplatePath: dopts.ServiceTemplatePath, JsonSchemaBytes: dopts.JsonSchemaBytes, DrainTimeout: 5 * time.Second,
	}
	add("Undeploy", Undeploy(ctx, kube, uopts))
	expect("the controller Deployment", &appsv1.Deployment{}, client.ObjectKey{Namespace: "krateo-system", Name: nn.Name + "-controller"}, false)
	// The identity: Undeploy tolerates a Forbidden pods list and then leaves these behind with no error.
	expect("the controller ServiceAccount", &corev1.ServiceAccount{}, client.ObjectKey{Namespace: sa.Namespace, Name: sa.Name}, false)
	expect("the controller ClusterRole", &rbacv1.ClusterRole{}, client.ObjectKey{Name: clusterrole.Name}, false)
	// Undeploy asks for the CRD's deletion and returns; the apiserver finalizes it asynchronously.
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		err := admin.Get(ctx, client.ObjectKey{Name: crdName}, &apiextensionsv1.CustomResourceDefinition{})
		if apierrors.IsNotFound(err) {
			break
		}
		if time.Now().After(deadline) {
			errs = append(errs, fmt.Errorf("the generated CRD still exists after Undeploy (last read: %v)", err))
			break
		}
	}
	add("number|string delete", policy.DeleteNumberOrStringCRD(ctx, kube, crdName))

	// --- the chart-inspector projection and its delete ---
	errs = append(errs, exerciseChartInspector(ctx, admin, kube, dyn, n)...)
	return errors.Join(errs...)
}

func policyObject(kind, apiVersion, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(apiVersion)
	u.SetKind(kind)
	u.SetName(name)
	return u
}

// playDeploymentController marks the controller Deployment available once it exists, as the deployment
// controller would; envtest has none. It stops when stop is closed.
func playDeploymentController(ctx context.Context, admin client.Client, nn types.NamespacedName, stop <-chan struct{}) {
	key := client.ObjectKey{Namespace: nn.Namespace, Name: nn.Name + "-controller"}
	for {
		select {
		case <-stop:
			return
		case <-time.After(100 * time.Millisecond):
		}
		d := &appsv1.Deployment{}
		if err := admin.Get(ctx, key, d); err != nil {
			continue
		}
		replicas := int32(1)
		if d.Spec.Replicas != nil {
			replicas = *d.Spec.Replicas
		}
		d.Status.Replicas, d.Status.ReadyReplicas, d.Status.AvailableReplicas = replicas, replicas, replicas
		d.Status.ObservedGeneration = d.Generation
		d.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue, Reason: "test", LastUpdateTime: metav1.Now(), LastTransitionTime: metav1.Now()}}
		if admin.Status().Update(ctx, d) == nil {
			return
		}
	}
}

// exercisePrune sets up a CRD whose status.storedVersions names a version that was once a storage version
// (admin moves storage from "a" to "b"), then runs core-provider's DropVersions for "a" as the identity. The
// apiserver only accepts the spec write that removes "a" after storedVersions is trimmed, which is the
// status write under test; storedVersions is read back as admin.
func exercisePrune(ctx context.Context, admin client.Client, kube client.Client, n int) error {
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("prunes%d.prune.example.io", n)},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "prune.example.io",
			Names: apiextensionsv1.CustomResourceDefinitionNames{Kind: fmt.Sprintf("Prune%d", n), ListKind: fmt.Sprintf("Prune%dList", n), Plural: fmt.Sprintf("prunes%d", n), Singular: fmt.Sprintf("prune%d", n)},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
				{Name: "a", Served: true, Storage: true, Schema: preserve()},
				{Name: "b", Served: true, Storage: false, Schema: preserve()},
			},
		},
	}
	if err := admin.Create(ctx, crd); err != nil {
		return fmt.Errorf("prune setup: %w", err)
	}
	// Storage moves to b: storedVersions becomes [a b].
	for i := 0; i < 100; i++ {
		live := &apiextensionsv1.CustomResourceDefinition{}
		if err := admin.Get(ctx, client.ObjectKeyFromObject(crd), live); err != nil {
			return err
		}
		if len(live.Status.StoredVersions) > 0 {
			live.Spec.Versions[0].Storage, live.Spec.Versions[1].Storage = false, true
			if err := admin.Update(ctx, live); err != nil {
				if apierrors.IsConflict(err) {
					continue // the apiserver wrote status meanwhile: read again
				}
				return fmt.Errorf("prune setup, moving storage: %w", err)
			}
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	live := &apiextensionsv1.CustomResourceDefinition{}
	if err := admin.Get(ctx, client.ObjectKeyFromObject(crd), live); err != nil {
		return err
	}
	if got := strings.Join(live.Status.StoredVersions, ","); got != "a,b" {
		return fmt.Errorf("prune setup: storedVersions = %q, want a,b (the control that the write has something to trim)", got)
	}

	// The apiserver may write the CRD's status in between. core-provider ends such a pass and reads again in
	// the next one, so only a conflict is tried again here (#1110).
	changed := false
	if err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		as := &apiextensionsv1.CustomResourceDefinition{}
		if err := kube.Get(ctx, client.ObjectKeyFromObject(crd), as); err != nil {
			return fmt.Errorf("reading the CRD: %w", err)
		}
		dropped, err := crdclient.DropVersions(ctx, kube, as, map[string]bool{"a": true})
		changed = changed || dropped
		return err
	}); err != nil {
		return fmt.Errorf("prune: %w", err)
	}
	if !changed {
		return fmt.Errorf("prune: DropVersions reported no change for a served version it was asked to drop")
	}
	after := &apiextensionsv1.CustomResourceDefinition{}
	if err := admin.Get(ctx, client.ObjectKeyFromObject(crd), after); err != nil {
		return err
	}
	if got := strings.Join(after.Status.StoredVersions, ","); got != "b" {
		return fmt.Errorf("prune: storedVersions after DropVersions = %q, want b", got)
	}
	return nil
}

func preserve() *apiextensionsv1.CustomResourceValidation {
	t := true
	return &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: &t}}
}

// exerciseChartInspector projects a chart-inspector (read from a fake hub) onto the spoke through the
// identity and deletes it again, reading the projected objects back as admin in between.
func exerciseChartInspector(ctx context.Context, admin client.Client, kube client.Client, dyn dynamic.Interface, n int) []error {
	coords := ChartInspectorCoords{Name: "ci", Namespace: fmt.Sprintf("ci-ns-%d", n), Port: 8081}
	const hubID = "hub-uid-for-rbac-test"
	role := fmt.Sprintf("ci-role-%d", n)
	meta := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Namespace: coords.Namespace, Name: name} }
	one := int32(1)
	hub := clientfake.NewClientBuilder().WithObjects(
		&corev1.ServiceAccount{ObjectMeta: meta("ci")},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: role}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get", "list"}}}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: role}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
			Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: coords.Namespace, Name: "ci"}}},
		&corev1.ConfigMap{ObjectMeta: meta("ci"), Data: map[string]string{"k": "v"}},
		&corev1.Service{ObjectMeta: meta("ci"), Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 8081}}, Selector: map[string]string{"app": "ci"}}},
		&appsv1.Deployment{ObjectMeta: meta("ci"), Spec: appsv1.DeploymentSpec{
			Replicas: &one, Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "ci"}},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "ci"}}, Spec: corev1.PodSpec{
				ServiceAccountName: "ci",
				Containers:         []corev1.Container{{Name: "ci", Image: "example/ci:1", EnvFrom: []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "ci"}}}}}},
			}}}},
	).Build()

	var errs []error
	if err := ProjectChartInspector(ctx, hub, kube, dyn, coords, hubID); err != nil {
		errs = append(errs, fmt.Errorf("ProjectChartInspector: %w", err))
	}
	for what, c := range map[string]struct {
		obj client.Object
		key client.ObjectKey
	}{
		"the Deployment":     {&appsv1.Deployment{}, client.ObjectKey{Namespace: coords.Namespace, Name: "ci"}},
		"the Service":        {&corev1.Service{}, client.ObjectKey{Namespace: coords.Namespace, Name: "ci"}},
		"the ConfigMap":      {&corev1.ConfigMap{}, client.ObjectKey{Namespace: coords.Namespace, Name: "ci"}},
		"the ServiceAccount": {&corev1.ServiceAccount{}, client.ObjectKey{Namespace: coords.Namespace, Name: "ci"}},
		"the ClusterRole":    {&rbacv1.ClusterRole{}, client.ObjectKey{Name: role}},
	} {
		if err := admin.Get(ctx, c.key, c.obj); err != nil {
			errs = append(errs, fmt.Errorf("chart-inspector %s was not projected: %v", what, err))
		}
	}
	if err := DeleteProjectedChartInspector(ctx, kube, coords, hubID); err != nil {
		errs = append(errs, fmt.Errorf("DeleteProjectedChartInspector: %w", err))
	}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: coords.Namespace, Name: "ci"}, &appsv1.Deployment{}); err == nil {
		errs = append(errs, fmt.Errorf("the chart-inspector Deployment still exists after DeleteProjectedChartInspector"))
	}
	return errs
}
