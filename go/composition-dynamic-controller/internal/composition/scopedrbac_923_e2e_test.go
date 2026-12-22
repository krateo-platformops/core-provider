//go:build integration
// +build integration

package composition

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/archive"
	mapper "github.com/krateo-platformops/composition-dynamic-controller/internal/tools/dynamic"
	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/plumbing/kubeutil/eventrecorder"
	xcontext "github.com/krateo-platformops/unstructured-runtime/pkg/context"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/repo"
	authnv1 "k8s.io/api/authentication/v1"
	authv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/e2e-framework/klient/decoder"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
)

// core-provider#923 (phase 2a): the derived RBAC is name-scoped.
//
// WHAT THIS PROVES. It runs the cdc's real handler (Observe, Create, Update, Delete: the real rbacgen,
// the real RBAC installer, the real helm client) on kind, UNDER A SERVICE ACCOUNT, not the cluster admin.
// That ServiceAccount's only grants are (i) the static cdc ClusterRole's rules (copied below, minus its
// read-only grants on configmaps and jobs, so the derived role is the only grant on the chart's objects:
// the real static role holds no verb on admission policies) and (ii) whatever the cdc
// itself writes as "<release>-krateo-rbac". The chart renders a ValidatingAdmissionPolicy and its binding,
// a ConfigMap and a post-install/post-upgrade hook Job; chart-inspector (a stub here, it is a separate
// service) reports them the way its tracer does: named, verbs ["*"]. So install, a values upgrade that
// changes an object, and uninstall can only succeed if the NAME-SCOPED derived role carries everything
// helm needs. Asserted:
//   - install, upgrade and uninstall complete under that role;
//   - the derived ClusterRole and Role hold no wildcard on those kinds and name the chart's objects;
//   - the ServiceAccount cannot patch or delete a FOREIGN admission policy, binding or configmap (a
//     SubjectAccessReview and a real attempt, each), while it can patch and delete its own, and create.
//
// WHAT IT DOES NOT PROVE. chart-inspector's tracer is not run (its verbs are asserted by its own
// repository); the static ClusterRole is a copy, kept in step by eye. The real hook wait is exercised, but
// a Job that never completes is not. `update` is not exercised on a path that needs it (unmeasured).
func TestScopedDerivedRBACIsEnoughForInstallUpgradeUninstall(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac")
	t.Attr("okf-feature", "composition-helm-release")
	const (
		scNS       = "scoped-923"
		scKind     = "Scoped"
		scResource = "scopeds"
		scVersion  = "v0-1-0"
		scRelease  = "scoped-1"
		scSA       = "scoped-cdc"
		vapName    = "scoped-vap"
		vapbName   = "scoped-vapb"
		cmName     = "scoped-cm"
		jobName    = "scoped-hook"
		staticName = "scoped-923-static"
		derived    = scRelease + "-krateo-rbac"
	)
	vapGVR := schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicies"}
	vapbGVR := schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicybindings"}

	f := features.New("ScopedDerivedRBAC").Assess("name-scoped derived RBAC carries install, upgrade and uninstall", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
		admin := cfg.Client().RESTConfig()
		dyn := dynamic.NewForConfigOrDie(admin)
		kube := kubernetes.NewForConfigOrDie(admin)
		bg := context.Background()

		crdGVR := schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
		var createdCRDs []string
		t.Cleanup(func() {
			for _, name := range createdCRDs {
				_ = dyn.Resource(crdGVR).Delete(bg, name, metav1.DeleteOptions{})
			}
			for _, name := range createdCRDs {
				waitFor(t, 120*time.Second, "CRD "+name+" to be deleted", func() bool {
					_, err := dyn.Resource(crdGVR).Get(bg, name, metav1.GetOptions{})
					return apierrors.IsNotFound(err)
				})
			}
			_ = kube.CoreV1().Namespaces().Delete(bg, scNS, metav1.DeleteOptions{})
			for _, n := range []string{staticName, derived} {
				_ = kube.RbacV1().ClusterRoles().Delete(bg, n, metav1.DeleteOptions{})
				_ = kube.RbacV1().ClusterRoleBindings().Delete(bg, n, metav1.DeleteOptions{})
			}
			for _, n := range []string{vapName, "foreign-vap", "probe-vap"} {
				_ = dyn.Resource(vapGVR).Delete(bg, n, metav1.DeleteOptions{})
			}
			for _, n := range []string{vapbName, "foreign-vapb"} {
				_ = dyn.Resource(vapbGVR).Delete(bg, n, metav1.DeleteOptions{})
			}
		})
		createCRD := func(crd *unstructured.Unstructured, what string) {
			t.Helper()
			_, err := dyn.Resource(crdGVR).Create(ctx, crd, metav1.CreateOptions{})
			switch {
			case err == nil:
				createdCRDs = append(createdCRDs, crd.GetName())
			case apierrors.IsAlreadyExists(err):
			default:
				t.Fatalf("%s: %v", what, err)
			}
		}
		if _, err := kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: scNS}}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatal(err)
		}
		var cdCRD unstructured.Unstructured
		if err := decoder.DecodeFile(os.DirFS(filepath.Join(testdataPath, "crds", "core")), "core.krateo.io_compositiondefinitions.yaml", &cdCRD); err != nil {
			t.Fatal(err)
		}
		createCRD(&cdCRD, "CompositionDefinition CRD")

		// 1. The ServiceAccount, with the STATIC cdc ClusterRole only (helm/core-provider/assets/cdc/rbac/clusterrole.yaml).
		// It holds no verb on admission policies, configmaps or jobs (see below).
		if _, err := kube.CoreV1().ServiceAccounts(scNS).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: scSA, Namespace: scNS}}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatal(err)
		}
		ro := []string{"get", "list", "watch"}
		static := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: staticName}, Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"apiextensions.k8s.io"}, Resources: []string{"customresourcedefinitions"}, Verbs: ro},
			{APIGroups: []string{"composition.krateo.io"}, Resources: []string{"*"}, Verbs: []string{"*"}},
			{APIGroups: []string{"rbac.authorization.k8s.io"}, Resources: []string{"roles", "rolebindings", "clusterroles", "clusterrolebindings"}, Verbs: []string{"*"}},
			{APIGroups: []string{""}, Resources: []string{"namespaces"}, Verbs: []string{"get", "list", "watch", "create", "update", "patch"}},
			{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get", "list", "create", "delete", "update"}},
			{APIGroups: []string{""}, Resources: []string{"services"}, Verbs: ro},
			{APIGroups: []string{"core.krateo.io"}, Resources: []string{"compositiondefinitions", "compositiondefinitions/status"}, Verbs: ro},
			{APIGroups: []string{"events.k8s.io", ""}, Resources: []string{"events"}, Verbs: []string{"create", "patch", "update"}},
			{APIGroups: []string{"apps"}, Resources: []string{"deployments", "statefulsets", "daemonsets", "replicasets"}, Verbs: ro},
			// The static role also holds get/list/watch on batch jobs and on configmaps (child-health reads). They
			// are LEFT OUT here, stricter than production, so the derived role is the ONLY grant on the chart's
			// objects: with them in, helm's hook wait would pass on the static list/watch and the derived
			// list/watch would go unproven (a mutant that drops them survived the first version of this test).
			{APIGroups: []string{""}, Resources: []string{"pods", "persistentvolumeclaims"}, Verbs: ro},
		}}
		if _, err := kube.RbacV1().ClusterRoles().Create(ctx, static, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatal(err)
		}
		if _, err := kube.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: staticName},
			RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: staticName},
			Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: scSA, Namespace: scNS}},
		}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatal(err)
		}
		tok, err := kube.CoreV1().ServiceAccounts(scNS).CreateToken(ctx, scSA, &authnv1.TokenRequest{Spec: authnv1.TokenRequestSpec{ExpirationSeconds: ptrInt64(7200)}}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		saCfg := rest.AnonymousClientConfig(admin)
		saCfg.BearerToken = tok.Status.Token
		saDyn := dynamic.NewForConfigOrDie(saCfg)
		saUser := "system:serviceaccount:" + scNS + ":" + scSA

		// 2. Foreign objects the chart does not render: they are the other tenants' objects.
		vap := func(name string) *unstructured.Unstructured {
			return &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "admissionregistration.k8s.io/v1", "kind": "ValidatingAdmissionPolicy",
				"metadata": map[string]any{"name": name},
				"spec": map[string]any{"failurePolicy": "Fail",
					"matchConstraints": map[string]any{"resourceRules": []any{map[string]any{"apiGroups": []any{"apps"}, "apiVersions": []any{"v1"}, "operations": []any{"CREATE"}, "resources": []any{"deployments"}}}},
					"validations":      []any{map[string]any{"expression": "true"}}}}}
		}
		if _, err := dyn.Resource(vapGVR).Create(ctx, vap("foreign-vap"), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := dyn.Resource(vapbGVR).Create(ctx, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "admissionregistration.k8s.io/v1", "kind": "ValidatingAdmissionPolicyBinding",
			"metadata": map[string]any{"name": "foreign-vapb"},
			"spec":     map[string]any{"policyName": "foreign-vap", "validationActions": []any{"Audit"}}}}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := kube.CoreV1().ConfigMaps(scNS).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "foreign-cm", Namespace: scNS}, Data: map[string]string{"a": "b"}}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}

		// 3. The chart: a policy and its binding, a configmap carrying a value, a hook Job.
		chartDir, repoDir := t.TempDir(), t.TempDir()
		files := map[string]string{
			"Chart.yaml":  "apiVersion: v2\nname: scoped\nversion: 0.1.0\n",
			"values.yaml": "v: one\n",
			"templates/all.yaml": `apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: ` + vapName + `
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
    - apiGroups: ["apps"]
      apiVersions: ["v1"]
      operations: ["CREATE"]
      resources: ["deployments"]
  validations:
  - expression: "true"
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: ` + vapbName + `
spec:
  policyName: ` + vapName + `
  validationActions: [Audit]
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: ` + cmName + `
data:
  v: {{ .Values.v | quote }}
---
apiVersion: batch/v1
kind: Job
metadata:
  name: ` + jobName + `
  annotations:
    helm.sh/hook: post-install,post-upgrade
    helm.sh/hook-delete-policy: before-hook-creation,hook-succeeded
spec:
  template:
    spec:
      restartPolicy: Never
      containers:
      - name: c
        image: busybox:1.36
        command: ["true"]
`,
		}
		for name, body := range files {
			p := filepath.Join(chartDir, name)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		chartSrv := httptest.NewServer(http.FileServer(http.Dir(repoDir)))
		t.Cleanup(chartSrv.Close)
		ch, err := loader.LoadDir(chartDir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := chartutil.Save(ch, repoDir); err != nil {
			t.Fatal(err)
		}
		idx, err := repo.IndexDirectory(repoDir, chartSrv.URL)
		if err != nil {
			t.Fatal(err)
		}
		if err := idx.WriteFile(filepath.Join(repoDir, "index.yaml"), 0o644); err != nil {
			t.Fatal(err)
		}

		// 4. chart-inspector (stub): every rendered object, named, verbs ["*"], as the tracer reports a named observation.
		ciMux := http.NewServeMux()
		ciMux.HandleFunc("/resources", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			adm := "admissionregistration.k8s.io"
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"group": adm, "version": "v1", "resource": "validatingadmissionpolicies", "name": vapName, "namespace": "", "verbs": []string{"*"}},
				{"group": adm, "version": "v1", "resource": "validatingadmissionpolicybindings", "name": vapbName, "namespace": "", "verbs": []string{"*"}},
				{"group": "", "version": "v1", "resource": "configmaps", "name": cmName, "namespace": scNS, "verbs": []string{"*"}},
				{"group": "batch", "version": "v1", "resource": "jobs", "name": jobName, "namespace": scNS, "verbs": []string{"*"}},
			})
		})
		ciSrv := httptest.NewServer(ciMux)
		t.Cleanup(ciSrv.Close)

		// 5. The composition kind and the CompositionDefinition.
		createCRD(&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
			"metadata": map[string]any{"name": scResource + ".composition.krateo.io"},
			"spec": map[string]any{
				"group": "composition.krateo.io", "scope": "Namespaced",
				"names": map[string]any{"kind": scKind, "plural": scResource, "singular": "scoped", "listKind": scKind + "List"},
				"versions": []any{map[string]any{
					"name": scVersion, "served": true, "storage": true,
					"subresources": map[string]any{"status": map[string]any{}},
					"schema": map[string]any{"openAPIV3Schema": map[string]any{
						"type": "object", "x-kubernetes-preserve-unknown-fields": true}},
				}},
			}}}, "composition CRD")
		compGVR := schema.GroupVersionResource{Group: "composition.krateo.io", Version: scVersion, Resource: scResource}
		waitFor(t, 60*time.Second, "the composition CRD to serve", func() bool {
			_, err := dyn.Resource(compGVR).Namespace(scNS).List(ctx, metav1.ListOptions{})
			return err == nil
		})
		cdGVR := schema.GroupVersionResource{Group: "core.krateo.io", Version: "v1alpha1", Resource: "compositiondefinitions"}
		waitFor(t, 60*time.Second, "the CompositionDefinition CRD to serve", func() bool {
			_, err := dyn.Resource(cdGVR).Namespace(scNS).Create(ctx, &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "core.krateo.io/v1alpha1", "kind": "CompositionDefinition",
				"metadata": map[string]any{"name": "scoped", "namespace": scNS},
				"spec":     map[string]any{"chart": map[string]any{"url": chartSrv.URL, "repo": "scoped", "version": "0.1.0"}},
			}}, metav1.CreateOptions{})
			return err == nil || apierrors.IsAlreadyExists(err)
		})
		if _, err := dyn.Resource(cdGVR).Namespace(scNS).Patch(ctx, "scoped", types.MergePatchType,
			[]byte(`{"status":{"apiVersion":"composition.krateo.io/`+scVersion+`","kind":"`+scKind+`"}}`), metav1.PatchOptions{}, "status"); err != nil {
			t.Fatalf("CompositionDefinition status: %v", err)
		}

		// 6. The handler runs AS THE SERVICE ACCOUNT.
		lines := &[]string{}
		var linesMu sync.Mutex
		lctx := xcontext.BuildContext(ctx, xcontext.WithLogger(syncCapturingLogger{mu: &linesMu, lines: lines}))
		rec, err := eventrecorder.Create(ctx, saCfg, "test-scoped", nil)
		if err != nil {
			t.Fatal(err)
		}
		mp, err := mapper.NewRESTMapper(saCfg)
		if err != nil {
			t.Fatal(err)
		}
		pig, err := archive.Dynamic(saCfg, FakePluralizer{})
		if err != nil {
			t.Fatal(err)
		}
		h := NewHandler(&HandlerOptions{
			Kubeconfig: saCfg, PackageInfoGetter: pig, EventRecorder: *event.NewAPIRecorder(rec),
			Pluralizer: FakePluralizer{}, ChartInspectorUrl: ciSrv.URL, SaName: scSA, SaNamespace: scNS,
			SafeReleaseName: true, Mapper: mp,
		})
		comp := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "composition.krateo.io/" + scVersion, "kind": scKind,
			"metadata": map[string]any{"name": "scoped", "namespace": scNS, "labels": map[string]any{
				"krateo.io/release-name":                            scRelease,
				"krateo.io/composition-version":                     scVersion,
				compositionMeta.CompositionDefinitionGroupLabel:     "core.krateo.io",
				compositionMeta.CompositionDefinitionVersionLabel:   "v1alpha1",
				compositionMeta.CompositionDefinitionResourceLabel:  "compositiondefinitions",
				compositionMeta.CompositionDefinitionNameLabel:      "scoped",
				compositionMeta.CompositionDefinitionNamespaceLabel: scNS,
			}},
			"spec": map[string]any{"v": "one"},
		}}
		cli := dyn.Resource(compGVR).Namespace(scNS)
		if _, err := cli.Create(ctx, comp, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatalf("composition: %v", err)
		}
		pass := func() {
			t.Helper()
			u, err := cli.Get(ctx, "scoped", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			obs, err := h.Observe(lctx, u)
			if err != nil {
				t.Logf("observe: %v", err)
				return
			}
			if obs.ResourceExists && obs.ResourceUpToDate {
				return
			}
			if u, err = cli.Get(ctx, "scoped", metav1.GetOptions{}); err != nil {
				t.Fatal(err)
			}
			if _, err := handleObservation(t, lctx, h, obs, u); err != nil && !apierrors.IsConflict(err) {
				t.Logf("handling the observation: %v", err)
			}
		}
		revision := func() int {
			l, err := kube.CoreV1().Secrets(scNS).List(ctx, metav1.ListOptions{LabelSelector: "owner=helm"})
			if err != nil {
				t.Fatal(err)
			}
			max := 0
			for _, s := range l.Items {
				if v, err := strconv.Atoi(s.Labels["version"]); err == nil && v > max {
					max = v
				}
			}
			return max
		}
		cmValue := func() string {
			c, err := kube.CoreV1().ConfigMaps(scNS).Get(ctx, cmName, metav1.GetOptions{})
			if err != nil {
				return ""
			}
			return c.Data["v"]
		}

		// 7. INSTALL under the derived role.
		waitFor(t, 300*time.Second, "install: the configmap and the policy exist and the release is at revision 1", func() bool {
			pass()
			_, verr := dyn.Resource(vapGVR).Get(ctx, vapName, metav1.GetOptions{})
			return cmValue() == "one" && verr == nil && revision() >= 1
		})

		// 8. The derived role is name-scoped.
		cr, err := kube.RbacV1().ClusterRoles().Get(ctx, derived, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("the derived ClusterRole %s: %v", derived, err)
		}
		role, err := kube.RbacV1().Roles(scNS).Get(ctx, derived, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("the derived Role %s/%s: %v", scNS, derived, err)
		}
		t.Logf("derived ClusterRole rules: %+v", cr.Rules)
		t.Logf("derived Role rules: %+v", role.Rules)
		for _, r := range append(slices.Clone(cr.Rules), role.Rules...) {
			if slices.Contains(r.Verbs, "*") || slices.Contains(r.Resources, "*") {
				t.Errorf("#923: the derived role carries a wildcard: %+v", r)
			}
		}
		named := func(rules []rbacv1.PolicyRule, resource, name string) (patch, del bool) {
			for _, r := range rules {
				if slices.Contains(r.Resources, resource) && slices.Contains(r.ResourceNames, name) {
					patch = patch || slices.Contains(r.Verbs, "patch")
					del = del || slices.Contains(r.Verbs, "delete")
				}
			}
			return
		}
		for _, c := range []struct {
			rules          []rbacv1.PolicyRule
			resource, name string
		}{
			{cr.Rules, "validatingadmissionpolicies", vapName},
			{cr.Rules, "validatingadmissionpolicybindings", vapbName},
			{role.Rules, "configmaps", cmName},
			{role.Rules, "jobs", jobName},
		} {
			if p, d := named(c.rules, c.resource, c.name); !p || !d {
				t.Errorf("#923: no named rule gives patch and delete on %s/%s (patch=%v delete=%v)", c.resource, c.name, p, d)
			}
		}
		for _, r := range append(slices.Clone(cr.Rules), role.Rules...) {
			if len(r.ResourceNames) == 0 && !slices.Equal(r.Verbs, []string{"create"}) {
				t.Errorf("#923: an unscoped rule carries more than create: %+v", r)
			}
		}

		// 9. The ServiceAccount cannot reach a foreign object: a SubjectAccessReview and a real attempt each.
		sar := func(verb string, gvr schema.GroupVersionResource, ns, name string) bool {
			t.Helper()
			r, err := kube.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authv1.SubjectAccessReview{Spec: authv1.SubjectAccessReviewSpec{
				User:               saUser,
				ResourceAttributes: &authv1.ResourceAttributes{Namespace: ns, Verb: verb, Group: gvr.Group, Version: gvr.Version, Resource: gvr.Resource, Name: name},
			}}, metav1.CreateOptions{})
			if err != nil {
				t.Fatal(err)
			}
			return r.Status.Allowed
		}
		cmGVR := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
		foreign := []struct {
			gvr  schema.GroupVersionResource
			ns   string
			name string
		}{{vapGVR, "", "foreign-vap"}, {vapbGVR, "", "foreign-vapb"}, {cmGVR, scNS, "foreign-cm"}}
		mergePatch := []byte(`{"metadata":{"annotations":{"s923":"x"}}}`)
		for _, o := range foreign {
			for _, verb := range []string{"patch", "delete", "update"} {
				if sar(verb, o.gvr, o.ns, o.name) {
					t.Errorf("#923 SAR: the ServiceAccount may %s the FOREIGN %s %s", verb, o.gvr.Resource, o.name)
				}
			}
			ri := saDyn.Resource(o.gvr)
			var err error
			if o.ns != "" {
				_, err = ri.Namespace(o.ns).Patch(ctx, o.name, types.MergePatchType, mergePatch, metav1.PatchOptions{})
			} else {
				_, err = ri.Patch(ctx, o.name, types.MergePatchType, mergePatch, metav1.PatchOptions{})
			}
			if !apierrors.IsForbidden(err) {
				t.Errorf("#923: a real PATCH of foreign %s %s by the ServiceAccount: want Forbidden, got %v", o.gvr.Resource, o.name, err)
			}
			if o.ns != "" {
				err = ri.Namespace(o.ns).Delete(ctx, o.name, metav1.DeleteOptions{})
			} else {
				err = ri.Delete(ctx, o.name, metav1.DeleteOptions{})
			}
			if !apierrors.IsForbidden(err) {
				t.Errorf("#923: a real DELETE of foreign %s %s by the ServiceAccount: want Forbidden, got %v", o.gvr.Resource, o.name, err)
			}
		}
		// Its own objects: patch is allowed (SAR and a real attempt); create is allowed (unscoped, by design).
		if !sar("patch", vapGVR, "", vapName) || !sar("delete", vapbGVR, "", vapbName) || !sar("patch", cmGVR, scNS, cmName) {
			t.Errorf("#923 SAR: the ServiceAccount may not patch/delete its OWN objects")
		}
		if _, err := saDyn.Resource(vapGVR).Patch(ctx, vapName, types.MergePatchType, mergePatch, metav1.PatchOptions{}); err != nil {
			t.Errorf("#923: a real PATCH of the chart's own policy: %v", err)
		}
		if !sar("create", vapGVR, "", "") {
			t.Errorf("#923 SAR: the ServiceAccount may not create an admission policy (install needs it)")
		}
		if _, err := saDyn.Resource(vapGVR).Create(ctx, vap("probe-vap"), metav1.CreateOptions{}); err != nil {
			t.Errorf("#923: a real CREATE of an admission policy by the ServiceAccount: %v", err)
		}
		// Create is the one unscoped verb, so the object it just made is NOT patchable by name: only the chart's own are.
		if _, err := saDyn.Resource(vapGVR).Patch(ctx, "probe-vap", types.MergePatchType, mergePatch, metav1.PatchOptions{}); !apierrors.IsForbidden(err) {
			t.Errorf("#923: a PATCH of an unnamed policy by the ServiceAccount: want Forbidden, got %v", err)
		}
		_ = dyn.Resource(vapGVR).Delete(ctx, "probe-vap", metav1.DeleteOptions{})

		// 10. UPGRADE: a values change changes the configmap and re-runs the hook.
		rev := revision()
		if _, err := cli.Patch(ctx, "scoped", types.MergePatchType, []byte(`{"spec":{"v":"two"}}`), metav1.PatchOptions{}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, 300*time.Second, "upgrade: the configmap carries the new value and the revision grew", func() bool {
			pass()
			return cmValue() == "two" && revision() > rev
		})

		// 11. UNINSTALL: the chart's objects go; the foreign ones stay.
		u, err := cli.Get(ctx, "scoped", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Delete(lctx, u); err != nil {
			t.Errorf("#923: uninstall under the derived role: %v", err)
		}
		waitFor(t, 120*time.Second, "uninstall: the chart's policy, binding and configmap are gone", func() bool {
			_, e1 := dyn.Resource(vapGVR).Get(ctx, vapName, metav1.GetOptions{})
			_, e2 := dyn.Resource(vapbGVR).Get(ctx, vapbName, metav1.GetOptions{})
			return apierrors.IsNotFound(e1) && apierrors.IsNotFound(e2) && cmValue() == ""
		})
		for _, o := range foreign {
			var err error
			var got *unstructured.Unstructured
			if o.ns != "" {
				got, err = dyn.Resource(o.gvr).Namespace(o.ns).Get(ctx, o.name, metav1.GetOptions{})
			} else {
				got, err = dyn.Resource(o.gvr).Get(ctx, o.name, metav1.GetOptions{})
			}
			if err != nil {
				t.Errorf("#923: the foreign %s %s did not survive: %v", o.gvr.Resource, o.name, err)
			} else if _, ok := got.GetAnnotations()["s923"]; ok {
				t.Errorf("#923: the foreign %s %s was modified", o.gvr.Resource, o.name)
			}
		}
		_ = cli.Delete(ctx, "scoped", metav1.DeleteOptions{})
		_ = dyn.Resource(cdGVR).Namespace(scNS).Delete(ctx, "scoped", metav1.DeleteOptions{})
		return ctx
	}).Feature()
	testenv.Test(t, f)
}

func ptrInt64(v int64) *int64 { return &v }
