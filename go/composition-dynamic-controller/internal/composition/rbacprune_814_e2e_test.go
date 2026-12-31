//go:build integration
// +build integration

package composition

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/archive"
	mapper "github.com/krateo-platformops/composition-dynamic-controller/internal/tools/dynamic"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/rbac"
	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/plumbing/kubeutil/eventrecorder"
	xcontext "github.com/krateo-platformops/unstructured-runtime/pkg/context"
	"github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/repo"
	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/e2e-framework/klient/decoder"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
)

// core-provider#814 (#923 phase 2b): stale derived-RBAC rules are removed, and only when it is safe.
//
// WHAT THIS PROVES. The cdc's real handler (Observe, Create, Update, Delete: the real rbacgen, the real RBAC
// installer, the real helm client) runs on kind UNDER A SERVICE ACCOUNT whose only grants are a copy of the
// static cdc ClusterRole plus what the cdc itself derives, with COMPOSITION_CONTROLLER_RBAC_PRUNE=on
// (HandlerOptions.RBACPrune). The chart renders either a ConfigMap (which=a) or a ServiceAccount (which=b) and
// a post-install/post-upgrade hook Job whose duration and outcome the spec sets; chart-inspector (a stub) names
// what the chart renders, per composition. Asserted, one scenario each:
//
//  1. an object seeded with an old wildcard, an owner label and NO provenance converges to exactly the scoped
//     set (its claim equals its rules), and install, upgrade and uninstall still work under it;
//  2. a SHARED object keeps another live owner's rules, loses the rule nobody claims, and reaps the other owner
//     (its label, claim and exclusive rules) once its composition is proven gone;
//  3. a chart-inspector failure removes nothing; the same stale rule goes the moment it answers (the control);
//  4. MID-FLIGHT: a watch on the role is open BEFORE an upgrade that swaps one kind for another, a hook holds the
//     upgrade open, and on EVERY event until the release is deployed the old set is still in the role;
//  5. a failed upgrade followed by a rollback never loses the old set (every event);
//  6. report mode changes nothing on the cluster and says what it would remove.
//
// WHAT IT DOES NOT PROVE. chart-inspector's tracer is not run; the granter's prune is covered by its own tests
// (rbacgranter_prune_test.go in core-provider); a second cdc process racing this one is not run (the Update
// carries the resourceVersion, a conflict holds: unit-tested).
//
// Run: go test -tags integration ./internal/composition/ -run TestRBACPrune814 -v
const (
	pr8NS       = "prune-814"
	pr8Kind     = "Pruner"
	pr8Resource = "pruners"
	pr8Version  = "v0-1-0"
	pr8SA       = "prune-cdc"
	pr8Static   = "prune-814-static"
)

type pr8Stub struct {
	mu   sync.Mutex
	kind map[string]string // composition name -> "a" | "b"
	fail map[string]bool   // composition name -> chart-inspector answers 500
}

func (s *pr8Stub) set(comp, which string, fail bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kind[comp], s.fail[comp] = which, fail
}

func (s *pr8Stub) handler(w http.ResponseWriter, r *http.Request) {
	comp := r.URL.Query().Get("compositionName")
	s.mu.Lock()
	which, fail := s.kind[comp], s.fail[comp]
	s.mu.Unlock()
	if fail {
		http.Error(w, "chart-inspector is down", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	obj := map[string]any{"group": "", "version": "v1", "resource": "configmaps", "name": "kind-a", "namespace": pr8NS, "verbs": []string{"*"}}
	if which == "b" {
		obj = map[string]any{"group": "", "version": "v1", "resource": "serviceaccounts", "name": "kind-b", "namespace": pr8NS, "verbs": []string{"*"}}
	}
	_ = json.NewEncoder(w).Encode([]map[string]any{
		obj,
		{"group": "batch", "version": "v1", "resource": "jobs", "name": "hold-hook", "namespace": pr8NS, "verbs": []string{"*"}},
	})
}

// roleSnapshot is one state of the derived Role, from the watch.
type pr8Event struct {
	seq   int
	rules []rbacv1.PolicyRule
}

type pr8Watch struct {
	mu     sync.Mutex
	events []pr8Event
	stop   func()
}

// pr8Logger records Info and Debug lines (syncCapturingLogger drops Debug), for the diagnosis of a timeout.
type pr8Logger struct {
	mu    *sync.Mutex
	lines *[]string
}

func (c pr8Logger) add(level, msg string, kv []any) {
	parts := []string{level, msg}
	for i := 0; i+1 < len(kv); i += 2 {
		parts = append(parts, fmt.Sprintf("%v=%v", kv[i], kv[i+1]))
	}
	c.mu.Lock()
	*c.lines = append(*c.lines, strings.Join(parts, " "))
	c.mu.Unlock()
}
func (c pr8Logger) Info(msg string, kv ...any)             { c.add("INFO", msg, kv) }
func (c pr8Logger) Debug(msg string, kv ...any)            { c.add("DEBUG", msg, kv) }
func (c pr8Logger) Warn(msg string, kv ...any)             { c.add("WARN", msg, kv) }
func (c pr8Logger) Error(err error, msg string, kv ...any) { c.add("ERROR", msg+": "+err.Error(), kv) }
func (c pr8Logger) WithValues(kv ...any) logging.Logger    { return c }
func (c pr8Logger) WithName(name string) logging.Logger    { return c }

func pr8StartWatch(t *testing.T, dyn dynamic.Interface, name string) *pr8Watch {
	t.Helper()
	gvr := schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"}
	// from the CURRENT state: the list gives the first event, and the watch every change after it
	list, err := dyn.Resource(gvr).Namespace(pr8NS).List(context.Background(), metav1.ListOptions{FieldSelector: "metadata.name=" + name})
	if err != nil {
		t.Fatal(err)
	}
	w := &pr8Watch{}
	record := func(u *unstructured.Unstructured) {
		rules, _ := rulesOfUnstructured(u)
		w.mu.Lock()
		w.events = append(w.events, pr8Event{seq: len(w.events), rules: rules})
		w.mu.Unlock()
	}
	for i := range list.Items {
		record(&list.Items[i])
	}
	wi, err := dyn.Resource(gvr).Namespace(pr8NS).Watch(context.Background(), metav1.ListOptions{FieldSelector: "metadata.name=" + name, ResourceVersion: list.GetResourceVersion()})
	if err != nil {
		t.Fatal(err)
	}
	w.stop = wi.Stop
	go func() {
		for ev := range wi.ResultChan() {
			if ev.Type == watch.Added || ev.Type == watch.Modified {
				if u, ok := ev.Object.(*unstructured.Unstructured); ok {
					record(u)
				}
			}
		}
	}()
	t.Cleanup(wi.Stop)
	return w
}

func rulesOfUnstructured(u *unstructured.Unstructured) ([]rbacv1.PolicyRule, error) {
	raw, _, err := unstructured.NestedSlice(u.Object, "rules")
	if err != nil {
		return nil, err
	}
	var out []rbacv1.PolicyRule
	for _, r := range raw {
		var pr rbacv1.PolicyRule
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(r.(map[string]any), &pr); err != nil {
			return nil, err
		}
		out = append(out, pr)
	}
	return out, nil
}

func (w *pr8Watch) snapshot() []pr8Event {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.events)
}

// holdsNamed: some rule grants patch and delete on the named resource.
func pr8Holds(rules []rbacv1.PolicyRule, resource, name string) bool {
	for _, r := range rules {
		if slices.Contains(r.Resources, resource) && slices.Contains(r.ResourceNames, name) &&
			slices.Contains(r.Verbs, "patch") && slices.Contains(r.Verbs, "delete") {
			return true
		}
	}
	return false
}

func pr8HoldsA(rules []rbacv1.PolicyRule) bool { return pr8Holds(rules, "configmaps", "kind-a") }
func pr8HoldsB(rules []rbacv1.PolicyRule) bool { return pr8Holds(rules, "serviceaccounts", "kind-b") }

func pr8Wildcard(rules []rbacv1.PolicyRule) bool {
	for _, r := range rules {
		if slices.Contains(r.Verbs, "*") || slices.Contains(r.Resources, "*") {
			return true
		}
	}
	return false
}

func TestRBACPrune814(t *testing.T) {
	t.Attr("okf-feature", "derived-rbac-prune")
	f := features.New("RBACPrune814").Assess("stale derived-RBAC rules are removed only when it is safe", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
		admin := cfg.Client().RESTConfig()
		dyn := dynamic.NewForConfigOrDie(admin)
		kube := kubernetes.NewForConfigOrDie(admin)
		bg := context.Background()
		crdGVR := schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
		rolesGVR := schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"}
		crGVR := schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}
		compGVR := schema.GroupVersionResource{Group: "composition.krateo.io", Version: pr8Version, Resource: pr8Resource}
		cdGVR := schema.GroupVersionResource{Group: "core.krateo.io", Version: "v1alpha1", Resource: "compositiondefinitions"}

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
			_ = kube.CoreV1().Namespaces().Delete(bg, pr8NS, metav1.DeleteOptions{})
			_ = kube.RbacV1().ClusterRoles().Delete(bg, pr8Static, metav1.DeleteOptions{})
			_ = kube.RbacV1().ClusterRoleBindings().Delete(bg, pr8Static, metav1.DeleteOptions{})
			l, _ := kube.RbacV1().ClusterRoles().List(bg, metav1.ListOptions{})
			for _, c := range l.Items {
				if strings.HasPrefix(c.Name, "p814-") {
					_ = kube.RbacV1().ClusterRoles().Delete(bg, c.Name, metav1.DeleteOptions{})
					_ = kube.RbacV1().ClusterRoleBindings().Delete(bg, c.Name, metav1.DeleteOptions{})
				}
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
		if _, err := kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: pr8NS}}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatal(err)
		}
		var cdCRD unstructured.Unstructured
		if err := decoder.DecodeFile(os.DirFS(filepath.Join(testdataPath, "crds", "core")), "core.krateo.io_compositiondefinitions.yaml", &cdCRD); err != nil {
			t.Fatal(err)
		}
		createCRD(&cdCRD, "CompositionDefinition CRD")

		// The ServiceAccount: the static cdc grants (as in scopedrbac_923_e2e_test.go: the derived role is the only
		// grant on the chart's objects) and nothing else.
		if _, err := kube.CoreV1().ServiceAccounts(pr8NS).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: pr8SA, Namespace: pr8NS}}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatal(err)
		}
		ro := []string{"get", "list", "watch"}
		static := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: pr8Static}, Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"apiextensions.k8s.io"}, Resources: []string{"customresourcedefinitions"}, Verbs: ro},
			{APIGroups: []string{"composition.krateo.io"}, Resources: []string{"*"}, Verbs: []string{"*"}},
			{APIGroups: []string{"rbac.authorization.k8s.io"}, Resources: []string{"roles", "rolebindings", "clusterroles", "clusterrolebindings"}, Verbs: []string{"*"}},
			{APIGroups: []string{""}, Resources: []string{"namespaces"}, Verbs: []string{"get", "list", "watch", "create", "update", "patch"}},
			{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get", "list", "create", "delete", "update"}},
			{APIGroups: []string{""}, Resources: []string{"services"}, Verbs: ro},
			{APIGroups: []string{"core.krateo.io"}, Resources: []string{"compositiondefinitions", "compositiondefinitions/status"}, Verbs: ro},
			{APIGroups: []string{"events.k8s.io", ""}, Resources: []string{"events"}, Verbs: []string{"create", "patch", "update"}},
			{APIGroups: []string{"apps"}, Resources: []string{"deployments", "statefulsets", "daemonsets", "replicasets"}, Verbs: ro},
			{APIGroups: []string{""}, Resources: []string{"pods", "persistentvolumeclaims"}, Verbs: ro},
		}}
		if _, err := kube.RbacV1().ClusterRoles().Create(ctx, static, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatal(err)
		}
		if _, err := kube.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: pr8Static},
			RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: pr8Static},
			Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: pr8SA, Namespace: pr8NS}},
		}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatal(err)
		}
		tok, err := kube.CoreV1().ServiceAccounts(pr8NS).CreateToken(ctx, pr8SA, &authnv1.TokenRequest{Spec: authnv1.TokenRequestSpec{ExpirationSeconds: ptrInt64(7200)}}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		saCfg := rest.AnonymousClientConfig(admin)
		saCfg.BearerToken = tok.Status.Token

		// The chart: a ConfigMap (which=a) or a ServiceAccount (which=b), and a hook Job that sleeps `hold` seconds
		// and exits 1 when `fail` is set.
		chartDir, repoDir := t.TempDir(), t.TempDir()
		files := map[string]string{
			"Chart.yaml":  "apiVersion: v2\nname: pruner\nversion: 0.1.0\n",
			"values.yaml": "which: a\nhold: 0\nfail: false\n",
			"templates/all.yaml": `{{- if eq .Values.which "a" }}
apiVersion: v1
kind: ConfigMap
metadata:
  name: kind-a
data:
  x: "1"
{{- else }}
apiVersion: v1
kind: ServiceAccount
metadata:
  name: kind-b
{{- end }}
---
apiVersion: batch/v1
kind: Job
metadata:
  name: hold-hook
  annotations:
    helm.sh/hook: post-install,post-upgrade
    helm.sh/hook-delete-policy: before-hook-creation,hook-succeeded
spec:
  backoffLimit: 0
  template:
    spec:
      restartPolicy: Never
      containers:
      - name: c
        image: busybox:1.36
        command: ["sh", "-c", "sleep {{ .Values.hold }}; exit {{ if .Values.fail }}1{{ else }}0{{ end }}"]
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

		stub := &pr8Stub{kind: map[string]string{}, fail: map[string]bool{}}
		ciMux := http.NewServeMux()
		ciMux.HandleFunc("/resources", stub.handler)
		ciSrv := httptest.NewServer(ciMux)
		t.Cleanup(ciSrv.Close)

		createCRD(&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
			"metadata": map[string]any{"name": pr8Resource + ".composition.krateo.io"},
			"spec": map[string]any{
				"group": "composition.krateo.io", "scope": "Namespaced",
				"names": map[string]any{"kind": pr8Kind, "plural": pr8Resource, "singular": "pruner", "listKind": pr8Kind + "List"},
				"versions": []any{map[string]any{
					"name": pr8Version, "served": true, "storage": true,
					"subresources": map[string]any{"status": map[string]any{}},
					"schema":       map[string]any{"openAPIV3Schema": map[string]any{"type": "object", "x-kubernetes-preserve-unknown-fields": true}},
				}},
			}}}, "composition CRD")
		waitFor(t, 60*time.Second, "the composition CRD to serve", func() bool {
			_, err := dyn.Resource(compGVR).Namespace(pr8NS).List(ctx, metav1.ListOptions{})
			return err == nil
		})
		waitFor(t, 60*time.Second, "the CompositionDefinition CRD to serve", func() bool {
			_, err := dyn.Resource(cdGVR).Namespace(pr8NS).Create(ctx, &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "core.krateo.io/v1alpha1", "kind": "CompositionDefinition",
				"metadata": map[string]any{"name": "pruner", "namespace": pr8NS},
				"spec":     map[string]any{"chart": map[string]any{"url": chartSrv.URL, "repo": "pruner", "version": "0.1.0"}},
			}}, metav1.CreateOptions{})
			return err == nil || apierrors.IsAlreadyExists(err)
		})
		if _, err := dyn.Resource(cdGVR).Namespace(pr8NS).Patch(ctx, "pruner", types.MergePatchType,
			[]byte(`{"status":{"apiVersion":"composition.krateo.io/`+pr8Version+`","kind":"`+pr8Kind+`"}}`), metav1.PatchOptions{}, "status"); err != nil {
			t.Fatalf("CompositionDefinition status: %v", err)
		}

		rec, err := eventrecorder.Create(ctx, saCfg, "test-prune", nil)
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
		var logMu sync.Mutex
		var logLines []string
		lctx := xcontext.BuildContext(ctx, xcontext.WithLogger(pr8Logger{mu: &logMu, lines: &logLines}))
		// on a timeout, what the prune said (holds are Debug lines in production, counted by a metric)
		dumpPrune := func() {
			logMu.Lock()
			defer logMu.Unlock()
			n := 0
			for i := len(logLines) - 1; i >= 0 && n < 25; i-- {
				if strings.Contains(logLines[i], "prune") || strings.Contains(logLines[i], "Prune") {
					t.Logf("log: %s", logLines[i])
					n++
				}
			}
		}
		waitFor := func(t *testing.T, timeout time.Duration, what string, cond func() bool) {
			t.Helper()
			deadline := time.Now().Add(timeout)
			for !cond() {
				if time.Now().After(deadline) {
					dumpPrune()
					t.Fatalf("timed out waiting for %s", what)
				}
				time.Sleep(500 * time.Millisecond)
			}
		}
		newHandler := func(mode rbac.PruneMode) controller.ExternalClient {
			return NewHandler(&HandlerOptions{
				Kubeconfig: saCfg, PackageInfoGetter: pig, EventRecorder: *event.NewAPIRecorder(rec),
				Pluralizer: FakePluralizer{}, ChartInspectorUrl: ciSrv.URL, SaName: pr8SA, SaNamespace: pr8NS,
				SafeReleaseName: true, Mapper: mp, RBACPrune: mode,
			})
		}
		hOn := newHandler(rbac.PruneOn)

		cli := dyn.Resource(compGVR).Namespace(pr8NS)
		newComp := func(name string, spec map[string]any) *unstructured.Unstructured {
			t.Helper()
			stub.set(name, "a", false)
			u, err := cli.Create(ctx, &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "composition.krateo.io/" + pr8Version, "kind": pr8Kind,
				"metadata": map[string]any{"name": name, "namespace": pr8NS, "labels": map[string]any{
					"krateo.io/release-name":                            "p814-" + name,
					"krateo.io/composition-version":                     pr8Version,
					compositionMeta.CompositionDefinitionGroupLabel:     "core.krateo.io",
					compositionMeta.CompositionDefinitionVersionLabel:   "v1alpha1",
					compositionMeta.CompositionDefinitionResourceLabel:  "compositiondefinitions",
					compositionMeta.CompositionDefinitionNameLabel:      "pruner",
					compositionMeta.CompositionDefinitionNamespaceLabel: pr8NS,
				}},
				"spec": spec,
			}}, metav1.CreateOptions{})
			if err != nil {
				t.Fatalf("composition %s: %v", name, err)
			}
			return u
		}
		pass := func(h controller.ExternalClient, name string) error {
			t.Helper()
			u, err := cli.Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			obs, err := h.Observe(lctx, u)
			if err != nil {
				return err
			}
			if obs.ResourceExists && obs.ResourceUpToDate {
				return nil
			}
			if u, err = cli.Get(ctx, name, metav1.GetOptions{}); err != nil {
				t.Fatal(err)
			}
			if _, err := handleObservation(t, lctx, h, obs, u); err != nil && !apierrors.IsConflict(err) {
				return err
			}
			return nil
		}
		derivedOf := func(name string) string { return "p814-" + name + "-krateo-rbac" }
		getRole := func(name string) *unstructured.Unstructured {
			t.Helper()
			u, err := dyn.Resource(rolesGVR).Namespace(pr8NS).Get(ctx, derivedOf(name), metav1.GetOptions{})
			if err != nil {
				t.Fatalf("role %s: %v", derivedOf(name), err)
			}
			return u
		}
		roleRules := func(name string) []rbacv1.PolicyRule {
			r, _ := rulesOfUnstructured(getRole(name))
			return r
		}
		releaseStatus := func(name string) (rev int, status string) {
			l, err := kube.CoreV1().Secrets(pr8NS).List(ctx, metav1.ListOptions{LabelSelector: "owner=helm,name=p814-" + name})
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range l.Items {
				v := 0
				for _, c := range s.Labels["version"] {
					v = v*10 + int(c-'0')
				}
				if v > rev {
					rev, status = v, s.Labels["status"]
				}
			}
			return
		}
		installed := func(h controller.ExternalClient, name string) {
			t.Helper()
			waitFor(t, 300*time.Second, name+": installed and deployed", func() bool {
				if err := pass(h, name); err != nil {
					t.Logf("pass: %v", err)
				}
				_, st := releaseStatus(name)
				return st == "deployed"
			})
		}
		provOf := func(u *unstructured.Unstructured, uid types.UID) *rbac.Provenance {
			p, err := rbac.ParseProvenance(u.GetAnnotations()[rbac.ProvenanceKey(string(uid))])
			if err != nil {
				t.Fatalf("provenance: %v", err)
			}
			return p
		}
		oldWildcard := rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"*"}}
		oldVAP := rbacv1.PolicyRule{APIGroups: []string{"admissionregistration.k8s.io"}, Resources: []string{"validatingadmissionpolicies"}, Verbs: []string{"*"}}
		seedRules := func(gvr schema.GroupVersionResource, ns, name string, labels map[string]string, rules ...rbacv1.PolicyRule) {
			t.Helper()
			var rs []any
			for i := range rules {
				m, _ := runtime.DefaultUnstructuredConverter.ToUnstructured(&rules[i])
				rs = append(rs, m)
			}
			kind := "Role"
			if ns == "" {
				kind = "ClusterRole"
			}
			u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": kind,
				"metadata": map[string]any{"name": name}, "rules": rs}}
			if ns != "" {
				u.SetNamespace(ns)
			}
			u.SetLabels(labels)
			var err error
			if ns == "" {
				_, err = dyn.Resource(gvr).Create(ctx, u, metav1.CreateOptions{})
			} else {
				_, err = dyn.Resource(gvr).Namespace(ns).Create(ctx, u, metav1.CreateOptions{})
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		addRule := func(name string, r rbacv1.PolicyRule, mut func(u *unstructured.Unstructured)) {
			t.Helper()
			u := getRole(name)
			rules, _ := rulesOfUnstructured(u)
			rules = append(rules, r)
			var rs []any
			for i := range rules {
				m, _ := runtime.DefaultUnstructuredConverter.ToUnstructured(&rules[i])
				rs = append(rs, m)
			}
			_ = unstructured.SetNestedSlice(u.Object, rs, "rules")
			if mut != nil {
				mut(u)
			}
			if _, err := dyn.Resource(rolesGVR).Namespace(pr8NS).Update(ctx, u, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		}

		// ---- 1. a pre-seeded object converges; install, upgrade and uninstall still work ------------------------------
		t.Run("1 pre-seeded wildcard converges to exactly the scoped set", func(t *testing.T) {
			c1 := newComp("s1", map[string]any{"v": "one"})
			uid := c1.GetUID()
			lbl := map[string]string{rbac.OwnerLabelKey(uid): "true"}
			seedRules(rolesGVR, pr8NS, derivedOf("s1"), lbl, oldWildcard, oldVAP)
			seedRules(crGVR, "", derivedOf("s1"), lbl, oldVAP)

			installed(hOn, "s1")
			// a second pass: nothing in flight, the release deployed at the revision the set was computed for
			waitFor(t, 120*time.Second, "s1: the role converges", func() bool {
				_ = pass(hOn, "s1")
				r := roleRules("s1")
				return !pr8Wildcard(r) && pr8HoldsA(r)
			})
			role := getRole("s1")
			rules := roleRules("s1")
			p := provOf(role, uid)
			if p == nil {
				t.Fatalf("no provenance on %s: %v", role.GetName(), role.GetAnnotations())
			}
			if got, want := rbac.RuleSet(rules), p.Rules; !slices.Equal(got, want) {
				t.Errorf("the role is not exactly the owner's claim: rules %v, claim %v", got, want)
			}
			if p.Settled == "" {
				t.Errorf("the claim is not marked settled: %+v", p)
			}
			cr, _ := dyn.Resource(crGVR).Get(ctx, derivedOf("s1"), metav1.GetOptions{})
			crRules, _ := rulesOfUnstructured(cr)
			if pr8Wildcard(crRules) {
				t.Errorf("the ClusterRole still holds a wildcard: %+v", crRules)
			}
			// the stamp the granter will compare
			cu, _ := cli.Get(ctx, "s1", metav1.GetOptions{})
			if d, _, _ := unstructured.NestedString(cu.Object, "status", "rbacDeployedDigest"); d == "" {
				t.Errorf("status.rbacDeployedDigest is not written")
			}

			// upgrade still works under the pruned role
			rev, _ := releaseStatus("s1")
			if _, err := cli.Patch(ctx, "s1", types.MergePatchType, []byte(`{"spec":{"v":"two"}}`), metav1.PatchOptions{}); err != nil {
				t.Fatal(err)
			}
			waitFor(t, 300*time.Second, "s1: the upgrade is deployed", func() bool {
				_ = pass(hOn, "s1")
				r, st := releaseStatus("s1")
				return r > rev && st == "deployed"
			})
			// uninstall still works, and takes the derived objects with it
			u, _ := cli.Get(ctx, "s1", metav1.GetOptions{})
			if err := hOn.Delete(lctx, u); err != nil {
				t.Errorf("uninstall under the pruned role: %v", err)
			}
			waitFor(t, 120*time.Second, "s1: the chart's objects and the derived role are gone", func() bool {
				_, e1 := kube.CoreV1().ConfigMaps(pr8NS).Get(ctx, "kind-a", metav1.GetOptions{})
				_, e2 := dyn.Resource(rolesGVR).Namespace(pr8NS).Get(ctx, derivedOf("s1"), metav1.GetOptions{})
				return apierrors.IsNotFound(e1) && apierrors.IsNotFound(e2)
			})
		})

		// ---- 2. a shared object keeps the other owner's rules, and reaps a dead owner ------------------------------
		t.Run("2 a shared object keeps the other live owner and reaps the dead one", func(t *testing.T) {
			c2 := newComp("s2", map[string]any{"v": "one"})
			installed(hOn, "s2")
			other := newComp("s2-other", map[string]any{"v": "other"}) // exists; no handler runs it
			otherUID := other.GetUID()
			secretRule := rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{"other-secret"}, Verbs: []string{"get"}}
			addRule("s2", secretRule, func(u *unstructured.Unstructured) {
				l := u.GetLabels()
				l[rbac.OwnerLabelKey(otherUID)] = "true"
				u.SetLabels(l)
				a := u.GetAnnotations()
				a[rbac.ProvenanceKey(string(otherUID))] = rbac.Provenance{
					C: rbac.CompositionRef("composition.krateo.io", pr8Resource, pr8NS, "s2-other"), Rules: rbac.RuleSet([]rbacv1.PolicyRule{secretRule}),
				}.Marshal()
				u.SetAnnotations(a)
			})
			addRule("s2", oldVAP, nil) // claimed by nobody
			waitFor(t, 120*time.Second, "s2: the unclaimed rule goes, the other owner's stays", func() bool {
				_ = pass(hOn, "s2")
				var hasVAP, hasSecret bool
				for _, r := range roleRules("s2") {
					hasVAP = hasVAP || slices.Contains(r.Resources, "validatingadmissionpolicies")
					hasSecret = hasSecret || slices.Contains(r.ResourceNames, "other-secret")
				}
				return !hasVAP && hasSecret
			})
			role := getRole("s2")
			if _, ok := role.GetLabels()[rbac.OwnerLabelKey(otherUID)]; !ok {
				t.Errorf("the other owner's label was removed while its composition is alive")
			}
			if provOf(role, otherUID) == nil {
				t.Errorf("the other owner's annotation was removed while its composition is alive")
			}
			if !pr8HoldsA(roleRules("s2")) {
				t.Errorf("this owner's own rules were lost")
			}
			// the other composition goes: proven dead by a live GET, it is reaped with its exclusive rule
			if err := cli.Delete(ctx, "s2-other", metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			waitFor(t, 120*time.Second, "s2: the dead owner is reaped", func() bool {
				_ = pass(hOn, "s2")
				_, ok := getRole("s2").GetLabels()[rbac.OwnerLabelKey(otherUID)]
				return !ok
			})
			for _, r := range roleRules("s2") {
				if slices.Contains(r.ResourceNames, "other-secret") {
					t.Errorf("the dead owner's exclusive rule is still there: %+v", r)
				}
			}
			_ = c2
		})

		// ---- 3. a chart-inspector failure removes nothing -------------------------------------------------------------
		t.Run("3 a chart-inspector failure removes nothing", func(t *testing.T) {
			newComp("s3", map[string]any{"v": "one"})
			installed(hOn, "s3")
			waitFor(t, 60*time.Second, "s3: settled once", func() bool { _ = pass(hOn, "s3"); return len(roleRules("s3")) > 0 })
			addRule("s3", oldVAP, nil)
			// A values change moves the derived-RBAC cache key (#697), so the next pass must ASK chart-inspector;
			// with an unchanged key the cached answer is re-applied without a call, and a down chart-inspector
			// would not be in the pass at all.
			if _, err := cli.Patch(ctx, "s3", types.MergePatchType, []byte(`{"spec":{"v":"two"}}`), metav1.PatchOptions{}); err != nil {
				t.Fatal(err)
			}
			stub.set("s3", "a", true) // chart-inspector answers 500
			before := getRole("s3").GetResourceVersion()
			failed := 0
			for i := 0; i < 4; i++ {
				if err := pass(hOn, "s3"); err != nil {
					failed++
					t.Logf("pass with chart-inspector down: %v", err)
				}
			}
			if failed == 0 {
				t.Errorf("no pass failed: chart-inspector was never asked, so this case proves nothing")
			}
			hasVAP := func() bool {
				for _, r := range roleRules("s3") {
					if slices.Contains(r.Resources, "validatingadmissionpolicies") {
						return true
					}
				}
				return false
			}
			if !hasVAP() {
				t.Fatalf("the stale rule was removed while chart-inspector was failing")
			}
			if after := getRole("s3").GetResourceVersion(); after != before {
				t.Errorf("the role was written while chart-inspector was failing (resourceVersion %s -> %s)", before, after)
			}
			// the control: the same pass, with chart-inspector answering, removes it
			stub.set("s3", "a", false)
			waitFor(t, 120*time.Second, "s3: the stale rule goes once chart-inspector answers", func() bool {
				_ = pass(hOn, "s3")
				return !hasVAP()
			})
		})

		// ---- 4. mid-flight: a watch is open BEFORE an upgrade that swaps one kind for another -----------------------------
		t.Run("4 mid-flight: the old set stays in the role on every event until the release is deployed", func(t *testing.T) {
			newComp("s4", map[string]any{"which": "a", "hold": 0})
			installed(hOn, "s4")
			waitFor(t, 120*time.Second, "s4: settled on kind a", func() bool {
				_ = pass(hOn, "s4")
				r := roleRules("s4")
				return pr8HoldsA(r) && !pr8HoldsB(r)
			})
			w := pr8StartWatch(t, dyn, derivedOf("s4"))
			stub.set("s4", "b", false) // chart-inspector now renders kind b
			rev0, _ := releaseStatus("s4")
			if _, err := cli.Patch(ctx, "s4", types.MergePatchType, []byte(`{"spec":{"which":"b","hold":25}}`), metav1.PatchOptions{}); err != nil {
				t.Fatal(err)
			}
			var deployedAt atomic.Int64
			deployedAt.Store(-1)
			done := make(chan struct{})
			go func() {
				defer close(done)
				for {
					_ = pass(hOn, "s4")
					if r, st := releaseStatus("s4"); r > rev0 && st == "deployed" {
						deployedAt.Store(int64(len(w.snapshot())))
						return
					}
					time.Sleep(500 * time.Millisecond)
				}
			}()
			// while the hook holds the upgrade open the role carries BOTH sets
			waitFor(t, 120*time.Second, "s4: the upgrade is held open", func() bool {
				_, st := releaseStatus("s4")
				return st == "pending-upgrade"
			})
			r := roleRules("s4")
			if !pr8HoldsA(r) || !pr8HoldsB(r) {
				t.Errorf("mid-flight the role must hold the old and the new set: a=%v b=%v", pr8HoldsA(r), pr8HoldsB(r))
			}
			select {
			case <-done:
			case <-time.After(300 * time.Second):
				t.Fatal("the upgrade did not finish")
			}
			cut := int(deployedAt.Load())
			// every event up to the moment the release was deployed holds the old set
			evs := w.snapshot()
			if len(evs) == 0 {
				t.Fatal("the watch saw no event at all: the check below would be vacuous")
			}
			for _, e := range evs {
				if e.seq < cut && !pr8HoldsA(e.rules) {
					t.Errorf("event %d (before the release was deployed) lost the OLD set: %+v", e.seq, e.rules)
				}
			}
			// and afterwards the prune does happen
			waitFor(t, 120*time.Second, "s4: the old set is removed once the release is deployed", func() bool {
				_ = pass(hOn, "s4")
				r := roleRules("s4")
				return pr8HoldsB(r) && !pr8HoldsA(r)
			})
			for _, e := range w.snapshot() {
				if e.seq >= cut && !pr8HoldsB(e.rules) {
					t.Errorf("event %d after the deploy lost the NEW set: %+v", e.seq, e.rules)
				}
			}
		})

		// ---- 5. a failed upgrade followed by a rollback never loses the old set -------------------------------------------
		t.Run("5 a failed upgrade and its rollback never lose the old set", func(t *testing.T) {
			newComp("s5", map[string]any{"which": "a", "hold": 0})
			installed(hOn, "s5")
			waitFor(t, 120*time.Second, "s5: settled on kind a", func() bool {
				_ = pass(hOn, "s5")
				r := roleRules("s5")
				return pr8HoldsA(r) && !pr8HoldsB(r)
			})
			w := pr8StartWatch(t, dyn, derivedOf("s5"))
			stub.set("s5", "b", false)
			if _, err := cli.Patch(ctx, "s5", types.MergePatchType, []byte(`{"spec":{"which":"b","hold":2,"fail":true}}`), metav1.PatchOptions{}); err != nil {
				t.Fatal(err)
			}
			// the hook fails: the upgrade fails, and keeps failing while the spec asks for it
			for i := 0; i < 3; i++ {
				if err := pass(hOn, "s5"); err != nil {
					t.Logf("failing upgrade pass %d: %v", i, err)
				}
			}
			if r := roleRules("s5"); !pr8HoldsA(r) {
				t.Errorf("the old set was lost while the upgrade was failing: %+v", r)
			}
			// the user reverts the spec: chart-inspector renders kind a again, the release goes back to a deployed state
			stub.set("s5", "a", false)
			if _, err := cli.Patch(ctx, "s5", types.MergePatchType, []byte(`{"spec":{"which":"a","hold":0,"fail":false}}`), metav1.PatchOptions{}); err != nil {
				t.Fatal(err)
			}
			waitFor(t, 300*time.Second, "s5: deployed on kind a again", func() bool {
				_ = pass(hOn, "s5")
				_, st := releaseStatus("s5")
				return st == "deployed" && pr8HoldsA(roleRules("s5"))
			})
			// The failed upgrade created kind b, and Helm upgrades from the last deployed revision, which has no
			// kind b: nothing deletes it. The right to delete it stays until it is gone (#1047).
			sas := kube.CoreV1().ServiceAccounts(pr8NS)
			if sa, err := sas.Get(ctx, "kind-b", metav1.GetOptions{}); err != nil || sa.Annotations[helmReleaseNameAnnotation] != "p814-s5" {
				t.Fatalf("premise: the failed upgrade's object is still there and of this release: %v, %v", sa, err)
			}
			for i := 0; i < 3; i++ {
				_ = pass(hOn, "s5")
			}
			if !pr8HoldsB(roleRules("s5")) {
				t.Errorf("the right to delete an object that is still there was removed")
			}
			if err := sas.Delete(ctx, "kind-b", metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			waitFor(t, 120*time.Second, "s5: the failed upgrade's rules pruned", func() bool {
				_ = pass(hOn, "s5")
				return !pr8HoldsB(roleRules("s5"))
			})
			evs := w.snapshot()
			if len(evs) == 0 {
				t.Fatal("the watch saw no event: vacuous")
			}
			for _, e := range evs {
				if !pr8HoldsA(e.rules) {
					t.Errorf("event %d lost the old set during a failed upgrade and its rollback: %+v", e.seq, e.rules)
				}
			}
		})

		// ---- 6. report mode changes nothing -------------------------------------------------------------------------------------
		t.Run("6 report mode writes nothing and says what it would remove", func(t *testing.T) {
			hRep := newHandler(rbac.PruneReport)
			newComp("s6", map[string]any{"which": "a", "hold": 0})
			installed(hRep, "s6")
			role := getRole("s6")
			for k := range role.GetAnnotations() {
				if strings.HasPrefix(k, rbac.ProvenanceAnnotationPrefix) {
					t.Errorf("report mode wrote a provenance annotation: %s", k)
				}
			}
			addRule("s6", oldVAP, nil)
			before := getRole("s6")
			for i := 0; i < 4; i++ {
				_ = pass(hRep, "s6")
			}
			after := getRole("s6")
			if before.GetResourceVersion() != after.GetResourceVersion() {
				t.Errorf("report mode wrote to the role (resourceVersion %s -> %s)", before.GetResourceVersion(), after.GetResourceVersion())
			}
			var found bool
			for _, r := range roleRules("s6") {
				found = found || slices.Contains(r.Resources, "validatingadmissionpolicies")
			}
			if !found {
				t.Errorf("report mode removed the stale rule")
			}
			logMu.Lock()
			defer logMu.Unlock()
			var said bool
			for _, l := range logLines {
				said = said || strings.Contains(l, "RBAC prune (report)")
			}
			if !said {
				t.Errorf("report mode did not say what it would remove")
			}
		})
		return ctx
	}).Feature()
	testenv.Test(t, f)
}
