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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/archive"
	mapper "github.com/krateo-platformops/composition-dynamic-controller/internal/tools/dynamic"
	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/plumbing/kubeutil/eventrecorder"
	xcontext "github.com/krateo-platformops/unstructured-runtime/pkg/context"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/repo"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/e2e-framework/klient/decoder"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
)

// syncCapturingLogger is capturingLogger (managedsetlog_test.go) made safe for the helm client's
// goroutines: it records Info lines as "msg key=value ...".
type syncCapturingLogger struct {
	mu    *sync.Mutex
	lines *[]string
}

func (c syncCapturingLogger) Info(msg string, kv ...any) {
	parts := []string{msg}
	for i := 0; i+1 < len(kv); i += 2 {
		parts = append(parts, fmt.Sprintf("%v=%v", kv[i], kv[i+1]))
	}
	c.mu.Lock()
	*c.lines = append(*c.lines, strings.Join(parts, " "))
	c.mu.Unlock()
}
func (c syncCapturingLogger) Debug(msg string, kv ...any)            {}
func (c syncCapturingLogger) Warn(msg string, kv ...any)             {}
func (c syncCapturingLogger) Error(err error, msg string, kv ...any) {}
func (c syncCapturingLogger) WithValues(kv ...any) logging.Logger    { return c }
func (c syncCapturingLogger) WithName(name string) logging.Logger    { return c }

// core-provider#889 (plumbing#302). The cdc's reconcile merge used to self-heal the `.rules` of an
// AGGREGATED ClusterRole (one with an aggregationRule) back to the chart's `rules: []`, while
// kube-controller-manager's clusterrole-aggregation-controller filled them from the matching plain
// roles. Each side undid the other: a helm revision every reconcile and the rules flapping N -> 0 -> N.
//
// This runs on kind, so the aggregation controller is the REAL one; nothing here simulates it.
// The chart renders (i) an aggregated ClusterRole (aggregationRule, rules: []) and (ii) a plain
// ClusterRole carrying the selected label. The cdc's Observe/Update are driven on a fixed cadence
// for a window, the way the runtime requeues them. Asserted over that window:
//   - the helm release revision does not grow;
//   - a WATCH on the aggregated ClusterRole (not a poll, which can miss a short 0) sees no event
//     with zero rules;
//   - the cdc logs no "self-healed" line.
//
// The positive control: a plain ClusterRole's rules edited out of band ARE healed, so the fix did
// not turn drift repair off.
func TestAggregatedClusterRoleIsNotSelfHealed(t *testing.T) {
	const (
		agNS       = "aggregated-system"
		agKind     = "Aggregated"
		agResource = "aggregateds"
		agVersion  = "v0-1-0"
		agRelease  = "aggregated-1"
		aggRole    = "aggregated-1-agg"
		plainRole  = "aggregated-1-plain"
		aggLabel   = "rbac.krateo.io/aggregate-to-aggregated-1"
	)
	window := 90 * time.Second
	if v := os.Getenv("AGG889_WINDOW"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			window = d
		}
	}
	f := features.New("AggregatedClusterRole").Assess("an aggregated ClusterRole's rules are left to the aggregation controller; a plain one is still healed", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
		admin := cfg.Client().RESTConfig()
		dyn := dynamic.NewForConfigOrDie(admin)
		kube := kubernetes.NewForConfigOrDie(admin)

		// The test leaves the cluster as it found it (TestController shares it).
		crdGVR := schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
		var createdCRDs []string
		t.Cleanup(func() {
			bg := context.Background()
			for _, name := range createdCRDs {
				_ = dyn.Resource(crdGVR).Delete(bg, name, metav1.DeleteOptions{})
			}
			for _, name := range createdCRDs {
				waitFor(t, 120*time.Second, "CRD "+name+" to be deleted", func() bool {
					_, err := dyn.Resource(crdGVR).Get(bg, name, metav1.GetOptions{})
					return apierrors.IsNotFound(err)
				})
			}
			_ = kube.CoreV1().Namespaces().Delete(bg, agNS, metav1.DeleteOptions{})
			_ = kube.RbacV1().ClusterRoles().Delete(bg, aggRole, metav1.DeleteOptions{})
			_ = kube.RbacV1().ClusterRoles().Delete(bg, plainRole, metav1.DeleteOptions{})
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
		if _, err := kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: agNS}}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatal(err)
		}
		var cdCRD unstructured.Unstructured
		if err := decoder.DecodeFile(os.DirFS(filepath.Join(testdataPath, "crds", "core")), "core.krateo.io_compositiondefinitions.yaml", &cdCRD); err != nil {
			t.Fatal(err)
		}
		createCRD(&cdCRD, "CompositionDefinition CRD")

		// 1. The chart: an aggregated ClusterRole (rules: []) and a plain one carrying the label.
		chartDir, repoDir := t.TempDir(), t.TempDir()
		files := map[string]string{
			"Chart.yaml": "apiVersion: v2\nname: aggregated\nversion: 0.1.0\n",
			"templates/roles.yaml": `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: ` + aggRole + `
aggregationRule:
  clusterRoleSelectors:
  - matchLabels:
      ` + aggLabel + `: "true"
rules: []
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: ` + plainRole + `
  labels:
    ` + aggLabel + `: "true"
rules:
- apiGroups: [""]
  resources: ["configmaps"]
  verbs: ["get", "list"]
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

		// 2. chart-inspector: the two cluster-scoped children.
		ciMux := http.NewServeMux()
		ciMux.HandleFunc("/resources", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]string{
				{"group": "rbac.authorization.k8s.io", "version": "v1", "resource": "clusterroles", "name": aggRole, "namespace": ""},
				{"group": "rbac.authorization.k8s.io", "version": "v1", "resource": "clusterroles", "name": plainRole, "namespace": ""},
			})
		})
		ciSrv := httptest.NewServer(ciMux)
		t.Cleanup(ciSrv.Close)

		// 3. The composition kind's CRD and the CompositionDefinition.
		compCRD := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
			"metadata": map[string]any{"name": agResource + ".composition.krateo.io"},
			"spec": map[string]any{
				"group": "composition.krateo.io", "scope": "Namespaced",
				"names": map[string]any{"kind": agKind, "plural": agResource, "singular": "aggregated", "listKind": agKind + "List"},
				"versions": []any{map[string]any{
					"name": agVersion, "served": true, "storage": true,
					"subresources": map[string]any{"status": map[string]any{}},
					"schema": map[string]any{"openAPIV3Schema": map[string]any{
						"type": "object", "x-kubernetes-preserve-unknown-fields": true}},
				}},
			}}}
		createCRD(compCRD, "composition CRD")
		compGVR := schema.GroupVersionResource{Group: "composition.krateo.io", Version: agVersion, Resource: agResource}
		waitFor(t, 60*time.Second, "the composition CRD to serve", func() bool {
			_, err := dyn.Resource(compGVR).Namespace(agNS).List(ctx, metav1.ListOptions{})
			return err == nil
		})
		cdGVR := schema.GroupVersionResource{Group: "core.krateo.io", Version: "v1alpha1", Resource: "compositiondefinitions"}
		cd := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "core.krateo.io/v1alpha1", "kind": "CompositionDefinition",
			"metadata": map[string]any{"name": "aggregated", "namespace": agNS},
			"spec":     map[string]any{"chart": map[string]any{"url": chartSrv.URL, "repo": "aggregated", "version": "0.1.0"}},
		}}
		waitFor(t, 60*time.Second, "the CompositionDefinition CRD to serve", func() bool {
			_, err := dyn.Resource(cdGVR).Namespace(agNS).Create(ctx, cd, metav1.CreateOptions{})
			return err == nil || apierrors.IsAlreadyExists(err)
		})
		if _, err := dyn.Resource(cdGVR).Namespace(agNS).Patch(ctx, "aggregated", types.MergePatchType,
			[]byte(`{"status":{"apiVersion":"composition.krateo.io/`+agVersion+`","kind":"`+agKind+`"}}`), metav1.PatchOptions{}, "status"); err != nil {
			t.Fatalf("CompositionDefinition status: %v", err)
		}

		// 4. The handler, with a logger whose lines this test can read.
		lines := &[]string{}
		var linesMu sync.Mutex
		lctx := xcontext.BuildContext(ctx, xcontext.WithLogger(syncCapturingLogger{mu: &linesMu, lines: lines}))
		rec, err := eventrecorder.Create(ctx, admin, "test-aggregated", nil)
		if err != nil {
			t.Fatal(err)
		}
		mp, err := mapper.NewRESTMapper(admin)
		if err != nil {
			t.Fatal(err)
		}
		pig, err := archive.Dynamic(admin, FakePluralizer{})
		if err != nil {
			t.Fatal(err)
		}
		h := NewHandler(&HandlerOptions{
			Kubeconfig: admin, PackageInfoGetter: pig, EventRecorder: *event.NewAPIRecorder(rec),
			Pluralizer: FakePluralizer{}, ChartInspectorUrl: ciSrv.URL, SaName: "test-sa", SaNamespace: altNamespace,
			SafeReleaseName: true, Mapper: mp,
		})

		comp := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "composition.krateo.io/" + agVersion, "kind": agKind,
			"metadata": map[string]any{"name": "aggregated", "namespace": agNS, "labels": map[string]any{
				"krateo.io/release-name":                            agRelease,
				"krateo.io/composition-version":                     agVersion,
				compositionMeta.CompositionDefinitionGroupLabel:     "core.krateo.io",
				compositionMeta.CompositionDefinitionVersionLabel:   "v1alpha1",
				compositionMeta.CompositionDefinitionResourceLabel:  "compositiondefinitions",
				compositionMeta.CompositionDefinitionNameLabel:      "aggregated",
				compositionMeta.CompositionDefinitionNamespaceLabel: agNS,
			}},
			"spec": map[string]any{},
		}}
		cli := dyn.Resource(compGVR).Namespace(agNS)
		if _, err := cli.Create(ctx, comp, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatalf("composition: %v", err)
		}

		// pass is one reconcile, as the runtime's worker does it: Observe, then act on what it says.
		pass := func() {
			t.Helper()
			u, err := cli.Get(ctx, "aggregated", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			obs, err := h.Observe(lctx, u)
			if err != nil {
				t.Fatalf("observe: %v", err)
			}
			if obs.ResourceExists && obs.ResourceUpToDate {
				return
			}
			if u, err = cli.Get(ctx, "aggregated", metav1.GetOptions{}); err != nil {
				t.Fatal(err)
			}
			if _, err := handleObservation(t, lctx, h, obs, u); err != nil && !apierrors.IsConflict(err) {
				t.Fatalf("handling the observation: %v", err)
			}
		}
		// revision is the highest helm release revision stored for the composition.
		revision := func() int {
			t.Helper()
			l, err := kube.CoreV1().Secrets(agNS).List(ctx, metav1.ListOptions{LabelSelector: "owner=helm"})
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
		clusterRoles := kube.RbacV1().ClusterRoles()

		// Calibration of the log capture, so "no line" below cannot be a wiring failure.
		xcontext.Logger(lctx).Info("calibration")
		linesMu.Lock()
		if len(*lines) != 1 {
			linesMu.Unlock()
			t.Fatalf("the logger does not route to this test's capture (%d lines)", len(*lines))
		}
		linesMu.Unlock()

		// 5. Install, then reach steady state: the REAL aggregation controller has filled the
		// aggregated role's rules from the plain one, and the cdc has had passes to settle.
		for i := 0; i < 4; i++ {
			pass()
		}
		var agg0 int
		waitFor(t, 120*time.Second, "the aggregation controller to fill "+aggRole, func() bool {
			pass()
			r, err := clusterRoles.Get(ctx, aggRole, metav1.GetOptions{})
			if err != nil {
				return false
			}
			agg0 = len(r.Rules)
			return agg0 > 0
		})
		if pr, err := clusterRoles.Get(ctx, plainRole, metav1.GetOptions{}); err != nil || len(pr.Rules) != 1 {
			t.Fatalf("precondition: %s must carry its chart rules: %v %v", plainRole, err, pr)
		}
		t.Logf("steady state reached: %s has %d rules (filled by the aggregation controller), release revision %d", aggRole, agg0, revision())

		// 6. The window. A watch (not a poll) on the aggregated role from now on.
		cur, err := clusterRoles.Get(ctx, aggRole, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		w, err := clusterRoles.Watch(ctx, metav1.ListOptions{FieldSelector: "metadata.name=" + aggRole, ResourceVersion: cur.ResourceVersion})
		if err != nil {
			t.Fatal(err)
		}
		var evMu sync.Mutex
		var events, zeroEvents int
		done := make(chan struct{})
		go func() {
			defer close(done)
			for e := range w.ResultChan() {
				cr, ok := e.Object.(*rbacv1.ClusterRole)
				if !ok {
					continue
				}
				evMu.Lock()
				events++
				if len(cr.Rules) == 0 {
					zeroEvents++
				}
				evMu.Unlock()
			}
		}()
		rev0 := revision()
		linesMu.Lock()
		*lines = (*lines)[:0]
		linesMu.Unlock()
		start := time.Now()
		passes := 0
		for time.Since(start) < window {
			pass()
			passes++
			time.Sleep(3 * time.Second)
		}
		w.Stop()
		<-done
		rev1 := revision()
		evMu.Lock()
		ev, zev := events, zeroEvents
		evMu.Unlock()
		linesMu.Lock()
		var selfHealed []string
		for _, l := range *lines {
			if strings.Contains(l, "Composition drift detected and self-healed") {
				selfHealed = append(selfHealed, l)
			}
		}
		linesMu.Unlock()
		t.Logf("WINDOW %s, %d passes: revision %d -> %d; watch events on %s: %d (with 0 rules: %d); self-healed log lines: %d",
			window, passes, rev0, rev1, aggRole, ev, zev, len(selfHealed))
		if rev1 != rev0 {
			t.Errorf("#889: the helm release revision grew %d -> %d in a steady state: the cdc is fighting the aggregation controller", rev0, rev1)
		}
		if zev != 0 {
			t.Errorf("#889: the aggregated ClusterRole %s was seen with ZERO rules %d time(s) by the watch", aggRole, zev)
		}
		for _, l := range selfHealed {
			if strings.Contains(l, aggRole) {
				t.Errorf("#889: a self-heal line names the aggregated role: %s", l)
			}
		}
		if len(selfHealed) != 0 {
			t.Errorf("#889: %d self-heal line(s) in a steady state; first: %s", len(selfHealed), selfHealed[0])
		}

		// 7. Positive control: an out-of-band edit of the PLAIN role's rules is still healed.
		patch := []byte(`[{"op":"replace","path":"/rules","value":[{"apiGroups":[""],"resources":["secrets"],"verbs":["delete"]}]}]`)
		if _, err := clusterRoles.Patch(ctx, plainRole, types.JSONPatchType, patch, metav1.PatchOptions{}); err != nil {
			t.Fatal(err)
		}
		if edited, err := clusterRoles.Get(ctx, plainRole, metav1.GetOptions{}); err != nil || len(edited.Rules) != 1 || edited.Rules[0].Resources[0] != "secrets" {
			t.Fatalf("control: the out-of-band edit did not land: %v %v", err, edited)
		}
		waitFor(t, 120*time.Second, "the cdc to heal the plain ClusterRole's rules", func() bool {
			pass()
			r, err := clusterRoles.Get(ctx, plainRole, metav1.GetOptions{})
			return err == nil && len(r.Rules) == 1 && r.Rules[0].Resources[0] == "configmaps"
		})
		t.Logf("CONTROL: the out-of-band edit of %s was healed back to the chart's rules", plainRole)

		// Cleanup: uninstall through the handler, then release the objects.
		if u, err := cli.Get(ctx, "aggregated", metav1.GetOptions{}); err == nil {
			_ = h.Delete(lctx, u)
			u, _ = cli.Get(ctx, "aggregated", metav1.GetOptions{})
			if u != nil {
				u.SetFinalizers(nil)
				_, _ = cli.Update(ctx, u, metav1.UpdateOptions{})
			}
			_ = cli.Delete(ctx, "aggregated", metav1.DeleteOptions{})
		}
		_ = dyn.Resource(cdGVR).Namespace(agNS).Delete(ctx, "aggregated", metav1.DeleteOptions{})
		return ctx
	}).Feature()
	testenv.Test(t, f)
}
