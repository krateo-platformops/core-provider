//go:build envtest

// core-provider#697 step (c), against a real apiserver: on a steady pass the whole Observe read path
// (hc.Reconcile, then the health rollup) makes exactly ONE GET per child, and a Changed pass makes the
// rollup GET every child.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use -p path 1.36.0) \
//	go test -tags envtest ./internal/composition/ -run Envtest_RollupReads -v
package composition

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/envtestreap"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/helm/v3"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chartutil"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// requestLog records every GET (not watches) and every write the client sends.
type requestLog struct {
	mu     sync.Mutex
	gets   map[string]int
	writes []string
}

func (l *requestLog) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.gets, l.writes = map[string]int{}, nil
}

func (l *requestLog) snapshot() (map[string]int, []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	g := map[string]int{}
	for k, v := range l.gets {
		g[k] = v
	}
	return g, append([]string(nil), l.writes...)
}

type countingRT struct {
	next http.RoundTripper
	log  *requestLog
}

func (c countingRT) RoundTrip(r *http.Request) (*http.Response, error) {
	c.log.mu.Lock()
	switch {
	case r.Method == http.MethodGet && r.URL.Query().Get("watch") == "":
		c.log.gets[r.URL.Path]++
	case r.Method != http.MethodGet:
		c.log.writes = append(c.log.writes, r.Method+" "+r.URL.Path)
	}
	c.log.mu.Unlock()
	return c.next.RoundTrip(r)
}

// perChild splits a GET log into the four children's counts and everything else (the fixed overhead).
func perChild(gets map[string]int) (children map[string]int, overhead map[string]int) {
	children = map[string]int{"web": 0, "cfg": 0, "w1": 0, "cr1": 0}
	overhead = map[string]int{}
	for p, n := range gets {
		matched := false
		for name := range children {
			if strings.HasSuffix(p, "/"+name) {
				children[name] += n
				matched = true
			}
		}
		if !matched {
			overhead[p] += n
		}
	}
	return children, overhead
}

func sortedKeys(m map[string]int) string {
	var ks []string
	for k, v := range m {
		ks = append(ks, fmt.Sprintf("%s x%d", k, v))
	}
	sort.Strings(ks)
	return strings.Join(ks, "; ")
}

func rollupFixtureChart(t *testing.T) string {
	t.Helper()
	ch := &chart.Chart{Metadata: &chart.Metadata{APIVersion: chart.APIVersionV1, Name: "rollupreads", Version: "0.1.0"}}
	add := func(name, body string) {
		ch.Templates = append(ch.Templates, &chart.File{Name: "templates/" + name, Data: []byte(body)})
	}
	// No metadata.namespace on the namespaced children: they inherit the release's, as populateManagedResources assumes.
	add("deploy.yaml", `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
spec:
  replicas: 1
  selector:
    matchLabels: {app: web}
  template:
    metadata:
      labels: {app: web}
    spec:
      containers:
      - name: c
        image: example.invalid/c:1
`)
	add("cm.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cfg\ndata:\n  k: v\n")
	add("cr.yaml", "apiVersion: example.org/v1\nkind: Widget\nmetadata:\n  name: w1\nspec:\n  size: 1\n")
	add("clusterrole.yaml", "apiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRole\nmetadata:\n  name: cr1\nrules:\n- apiGroups: ['']\n  resources: [configmaps]\n  verbs: [get]\n")
	path, err := chartutil.Save(ch, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return serveChart(t, path)
}

func widgetCRD() *apiextensionsv1.CustomResourceDefinition {
	preserve := true
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "widgets.example.org"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "example.org",
			Names: apiextensionsv1.CustomResourceDefinitionNames{Kind: "Widget", Plural: "widgets", Singular: "widget", ListKind: "WidgetList"},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", XPreserveUnknownFields: &preserve,
				}},
			}},
		},
	}
}

func TestEnvtest_RollupReads_OneGETPerChildAtSteadyState(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS unset")
	}
	env := &envtest.Environment{CRDs: []*apiextensionsv1.CustomResourceDefinition{widgetCRD()}}
	cfg, err := envtestreap.Start(env)
	if err != nil {
		t.Fatalf("start envtest apiserver: %v", err)
	}
	defer func() { _ = envtestreap.Stop(env) }()
	ctx := context.Background()

	cs := kubernetes.NewForConfigOrDie(cfg)
	if _, err := cs.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	chartURL := rollupFixtureChart(t)

	// Production shape: one shared discovery (handler.cachedClients), built from the uncounted config.
	cached, err := helm.NewCachedClients(cfg)
	if err != nil {
		t.Fatal(err)
	}
	upgrade := func(collect bool) *helmconfig.UpgradeConfig {
		return &helmconfig.UpgradeConfig{
			ActionConfig: &helmconfig.ActionConfig{ChartVersion: "0.1.0", TakeOwnership: true},
			MaxHistory:   10,
			CollectReads: collect,
		}
	}

	setup, err := helm.NewClient(cfg, helm.WithCachedClients(&cached), helm.WithNamespace("ns"))
	if err != nil {
		t.Fatal(err)
	}
	defer setup.Close()
	if _, err := setup.Install(ctx, "rr", chartURL, &helmconfig.InstallConfig{Namespace: "ns", ActionConfig: &helmconfig.ActionConfig{ChartVersion: "0.1.0"}}); err != nil {
		t.Fatalf("install: %v", err)
	}
	// One uncounted settling pass, so the counted one is the steady state the fleet pays 60 times an hour.
	if res, err := setup.Reconcile(ctx, "rr", chartURL, upgrade(false)); err != nil {
		t.Fatalf("settling reconcile: %v", err)
	} else if res.Changed {
		if res, err = setup.Reconcile(ctx, "rr", chartURL, upgrade(false)); err != nil || res.Changed {
			t.Fatalf("release does not settle: changed=%v err=%v", res != nil && res.Changed, err)
		}
	}

	rlog := &requestLog{gets: map[string]int{}}
	counted := rest.CopyConfig(cfg)
	counted.WrapTransport = func(rt http.RoundTripper) http.RoundTripper { return countingRT{next: rt, log: rlog} }
	hc, err := helm.NewClient(counted, helm.WithCachedClients(&cached), helm.WithNamespace("ns"))
	if err != nil {
		t.Fatal(err)
	}
	defer hc.Close()
	dyn := dynamic.NewForConfigOrDie(counted)
	mg := managedFor(t)

	observe := func(label string, collect, reuse bool) (res *helmconfig.ReconcileResult, rollupGets map[string]int) {
		t.Helper()
		rlog.reset()
		res, err := hc.Reconcile(ctx, "rr", chartURL, upgrade(collect))
		if err != nil {
			t.Fatalf("%s: reconcile: %v", label, err)
		}
		recGets, recWrites := rlog.snapshot()
		rlog.reset()
		var reads *childReads
		if reuse {
			reads = reconcileReadsOf(res, nil)
		}
		v := (&handler{}).rollupManagedChildrenFrom(ctx, dyn, mg, reads)
		rollupGets, _ = rlog.snapshot()

		rc, ro := perChild(recGets)
		lc, _ := perChild(rollupGets)
		whole := map[string]int{}
		for k := range rc {
			whole[k] = rc[k] + lc[k]
		}
		t.Logf("%s: Changed=%v writes-in-reconcile=%d  GETs per child: reconcile=%v rollup=%v WHOLE PASS=%v  rollup tally(reused/get)=%s  verdict ready=%v",
			label, res.Changed, len(recWrites), rc, lc, whole, tally(reads), v.ready)
		t.Logf("%s: fixed overhead (non-child GETs in Reconcile): %s", label, sortedKeys(ro))
		return res, rollupGets
	}

	// Baseline on this plumbing: Reconcile reads each child once, the rollup reads each once more.
	_, base := observe("steady, rollup GETs (CollectReads off)", false, false)
	if c, _ := perChild(base); c["web"] != 1 || c["cfg"] != 1 || c["w1"] != 1 || c["cr1"] != 1 {
		t.Fatalf("control: a rollup that GETs must make 1 per child, got %v", c)
	}

	// The change.
	res, rollupGets := observe("steady, rollup reuses Reads", true, true)
	if res.Changed || len(res.Reads) != 4 {
		t.Fatalf("setup: want a steady pass with 4 Reads, got Changed=%v Reads=%d", res.Changed, len(res.Reads))
	}
	if n := len(rollupGets); n != 0 {
		t.Fatalf("the rollup made GETs on a steady pass: %v", rollupGets)
	}

	// The whole-pass count is the assertion: exactly 1 per child.
	rlog.reset()
	res2, err := hc.Reconcile(ctx, "rr", chartURL, upgrade(true))
	if err != nil {
		t.Fatal(err)
	}
	_ = (&handler{}).rollupManagedChildrenFrom(ctx, dyn, mg, reconcileReadsOf(res2, nil))
	gets, writes := rlog.snapshot()
	children, overhead := perChild(gets)
	for name, n := range children {
		if n != 1 {
			t.Errorf("child %s: %d GETs in the whole Observe pass, want exactly 1 (all GETs: %s)", name, n, sortedKeys(gets))
		}
	}
	if len(writes) != 0 {
		t.Errorf("a steady pass wrote: %v", writes)
	}
	t.Logf("AFTER (this change): whole Observe pass GETs per child = %v; fixed overhead (not per child) = [%s]", children, sortedKeys(overhead))

	// A Changed pass: a child drifted (deleted). Reads predates the real Upgrade, so the rollup GETs every child
	// and rolls up the healed state.
	if err := cs.CoreV1().ConfigMaps("ns").Delete(ctx, "cfg", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	rlog.reset()
	res3, err := hc.Reconcile(ctx, "rr", chartURL, upgrade(true))
	if err != nil {
		t.Fatal(err)
	}
	if !res3.Changed {
		t.Fatalf("setup: deleting a child did not make the pass Changed")
	}
	reads := reconcileReadsOf(res3, nil)
	if reads != nil {
		t.Fatalf("a Changed pass is reusable: %v", reads)
	}
	rlog.reset()
	v := (&handler{}).rollupManagedChildrenFrom(ctx, dyn, mg, reads)
	cg, _ := rlog.snapshot()
	lc, _ := perChild(cg)
	if lc["web"] != 1 || lc["cfg"] != 1 || lc["w1"] != 1 || lc["cr1"] != 1 {
		t.Errorf("a Changed pass: rollup GETs per child = %v, want 1 each", lc)
	}
	if len(v.absent) != 0 {
		t.Errorf("the rollup saw the pre-heal state: absent=%v", v.absent)
	}
	if _, err := cs.CoreV1().ConfigMaps("ns").Get(ctx, "cfg", metav1.GetOptions{}); err != nil {
		t.Errorf("the child was not healed: %v", err)
	}
	t.Logf("CHANGED pass: Changed=%v, rollup GETs per child = %v, absent=%v", res3.Changed, lc, v.absent)
}

func tally(r *childReads) string {
	if r == nil {
		return "n/a"
	}
	return fmt.Sprintf("%d/%d", r.reused, r.gotten)
}
