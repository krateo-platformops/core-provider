//go:build envtest

// unstructured-runtime v1.34.0 (#130): a create the handler classified as NOT COMMITTED is no longer
// retried blindly. processItem first asks the handler's ExistenceChecker whether the external resource
// now exists; on a definite yes it stamps krateo.io/external-create-succeeded and does NOT create
// again; on an absent answer or an erroring check it retries exactly as before.
//
// This drives that through the REAL unstructured-runtime controller loop (builder.Build, as main.go
// builds it) with the cdc's REAL handler: the real Create, whose refusal before the helm call is the
// real controller.CreateNotCommitted classification, and the real helm-backed Exists. The helm
// releases are written to helm's own storage (Secrets) in the envtest apiserver. The only stubs are
// the chart getter (so the create is refused before helm) and Observe (so the test, not a chart
// render, says whether the composition's release exists).
//
// It pins the cost too: how many helm-storage reads (Secrets GET and LIST) one refused retry now makes.
//
//	Run: KUBEBUILDER_ASSETS=$(setup-envtest use -p path 1.36.0) \
//	go test -tags envtest ./internal/composition/ -run Envtest_RefusedCreate -v
package composition

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/envtestreap"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/archive"
	"github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	"github.com/krateo-platformops/unstructured-runtime/pkg/controller/builder"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/release"
	"helm.sh/helm/v3/pkg/storage"
	"helm.sh/helm/v3/pkg/storage/driver"
	corev1 "k8s.io/api/core/v1"
	apixv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	urmeta "github.com/krateo-platformops/unstructured-runtime/pkg/meta"
)

// refusedGetter fails before any helm call, so the real Create returns a CreateNotCommitted error.
type refusedGetter struct{}

func (refusedGetter) Get(*unstructured.Unstructured) (*archive.Info, error) {
	return nil, errors.New("chart repository refused the request (a 4xx, nothing was created)")
}
func (refusedGetter) Locate(*unstructured.Unstructured) (*archive.Info, error) {
	return nil, errors.New("not used")
}
func (g refusedGetter) WithLogger(logging.Logger) archive.Getter { return g }

// storageReads counts the requests that reach helm's storage (Secrets) through the handler's
// kubeconfig: a GET of one release record, and a LIST of them.
type storageReads struct{ get, list atomic.Int64 }

func (s *storageReads) wrap(rt http.RoundTripper) http.RoundTripper {
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/secrets") {
			if strings.HasSuffix(r.URL.Path, "/secrets") {
				s.list.Add(1)
			} else {
				s.get.Add(1)
			}
		}
		return rt.RoundTrip(r)
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// refusedLoop wraps the real handler with the counting the cases assert on. Create and Exists
// delegate to the real implementations; Observe is the one stub.
type refusedLoop struct {
	h          *handler
	st         *storage.Storage
	reads      *storageReads
	existsErr  bool                             // (c): the check cannot answer
	afterFirst func(*unstructured.Unstructured) // runs once, after the first refused create

	mu         sync.Mutex
	log        []string // "create", "exists:true|false|err", "observe", in order
	creates    int
	exists     int
	obs        int
	existsErrs []error  // every error Exists returned, in order
	perCall    []string // helm-storage reads made by each Exists call
}

func (l *refusedLoop) record(s string) { l.mu.Lock(); l.log = append(l.log, s); l.mu.Unlock() }

func (l *refusedLoop) snapshot() (log []string, creates, exists, obs int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.log...), l.creates, l.exists, l.obs
}

// Observe says the composition exists only if helm's storage holds a release named for it whose
// recorded objects carry its identity. It does not touch the handler's helm reads, so the Exists
// counts are Exists's alone.
func (l *refusedLoop) Observe(_ context.Context, mg *unstructured.Unstructured) (controller.ExternalObservation, error) {
	l.mu.Lock()
	l.obs++
	l.log = append(l.log, "observe")
	l.mu.Unlock()
	rel, err := l.st.Last(mg.GetName())
	owned := err == nil && rel != nil &&
		strings.Contains(rel.Manifest, "krateo.io/composition-resource: fireworks") &&
		strings.Contains(rel.Manifest, "krateo.io/composition-name: "+mg.GetName())
	return controller.ExternalObservation{ResourceExists: owned, ResourceUpToDate: owned}, nil
}

func (l *refusedLoop) CreateWithResult(ctx context.Context, mg *unstructured.Unstructured) (controller.CreateResult, error) {
	l.mu.Lock()
	l.creates++
	n := l.creates
	l.log = append(l.log, "create")
	l.mu.Unlock()
	res, err := l.h.CreateWithResult(ctx, mg)
	if err == nil || !errors.Is(err, controller.ErrCreateNotCommitted) {
		return res, fmt.Errorf("the create was not refused before helm, so the test is not on the path it names: %w", err)
	}
	if n == 1 && l.afterFirst != nil {
		l.afterFirst(mg)
	}
	return res, err
}
func (l *refusedLoop) Create(ctx context.Context, mg *unstructured.Unstructured) error {
	_, err := l.CreateWithResult(ctx, mg)
	return err
}

func (l *refusedLoop) Exists(ctx context.Context, mg *unstructured.Unstructured) (bool, error) {
	g0, l0 := l.reads.get.Load(), l.reads.list.Load()
	var ok bool
	var err error
	if l.existsErr {
		err = errors.New("simulated: the existence check cannot answer")
	} else {
		ok, err = l.h.Exists(ctx, mg)
	}
	l.mu.Lock()
	l.exists++
	l.perCall = append(l.perCall, fmt.Sprintf("GET=%d LIST=%d", l.reads.get.Load()-g0, l.reads.list.Load()-l0))
	switch {
	case err != nil:
		l.existsErrs = append(l.existsErrs, err)
		l.log = append(l.log, "exists:err")
	case ok:
		l.log = append(l.log, "exists:true")
	default:
		l.log = append(l.log, "exists:false")
	}
	l.mu.Unlock()
	return ok, err
}
func (l *refusedLoop) Update(context.Context, *unstructured.Unstructured) error { return nil }
func (l *refusedLoop) Delete(context.Context, *unstructured.Unstructured) error { return nil }

var (
	_ controller.ExistenceChecker = (*refusedLoop)(nil)
	_ controller.ResultCreator    = (*refusedLoop)(nil)
)

// releaseFor writes a deployed release named name into helm's storage whose recorded manifest carries
// the identity plumbing's post-renderer stamps, for the composition (resource, crName) in ns.
func releaseFor(t *testing.T, st *storage.Storage, ns, name, resource, crName string) {
	t.Helper()
	manifest := fmt.Sprintf(`apiVersion: v1
kind: ConfigMap
metadata:
  name: %s
  namespace: %s
  labels:
    krateo.io/composition-group: composition.krateo.io
    krateo.io/composition-resource: %s
    krateo.io/composition-name: %s
    krateo.io/composition-namespace: %s
data:
  k: v
`, name, ns, resource, crName, ns)
	if err := st.Create(&release.Release{
		Name: name, Namespace: ns, Version: 1,
		Info:     &release.Info{Status: release.StatusDeployed},
		Chart:    &chart.Chart{Metadata: &chart.Metadata{Name: "fw", Version: "0.1.0"}},
		Manifest: manifest,
	}); err != nil {
		t.Fatalf("install release %s: %v", name, err)
	}
}

func TestEnvtest_RefusedCreate_RuntimeConfirmsViaExists(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS unset")
	}
	env := &envtest.Environment{}
	cfg, err := envtestreap.Start(env)
	if err != nil {
		t.Fatalf("start envtest apiserver: %v", err)
	}
	defer func() { _ = envtestreap.Stop(env) }()
	ctx := context.Background()

	gvr := schema.GroupVersionResource{Group: "composition.krateo.io", Version: "v1-0-0", Resource: "fireworks"}
	preserve := true
	if _, err := apiextclient.NewForConfigOrDie(cfg).ApiextensionsV1().CustomResourceDefinitions().Create(ctx, &apixv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: gvr.Resource + "." + gvr.Group},
		Spec: apixv1.CustomResourceDefinitionSpec{
			Group: gvr.Group,
			Names: apixv1.CustomResourceDefinitionNames{Plural: gvr.Resource, Singular: "firework", Kind: "Firework", ListKind: "FireworkList"},
			Scope: apixv1.NamespaceScoped,
			Versions: []apixv1.CustomResourceDefinitionVersion{{
				Name: gvr.Version, Served: true, Storage: true,
				Schema:       &apixv1.CustomResourceValidation{OpenAPIV3Schema: &apixv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: &preserve}},
				Subresources: &apixv1.CustomResourceSubresources{Status: &apixv1.CustomResourceSubresourceStatus{}},
			}},
		},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := waitServed(cfg, gvr); err != nil {
		t.Fatal(err)
	}
	kube := kubernetes.NewForConfigOrDie(cfg)
	dyn := dynamic.NewForConfigOrDie(cfg)

	inspector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"group":"","version":"v1","resource":"configmaps","verbs":["get"]}]`))
	}))
	defer inspector.Close()

	type arm struct {
		name      string
		existsErr bool
		// before runs after the CR exists and before the controller starts; after runs once, after the
		// first refused create.
		before func(t *testing.T, st *storage.Storage, ns, cr string)
		after  func(t *testing.T, st *storage.Storage, ns, cr string)
		// labelled stamps krateo.io/release-name on the CR, the state a first Create leaves it in.
		labelled bool
		// adopts is whether the runtime must stop at the confirm.
		adopts bool
		// wantErr, when set, is the error family every Exists answer must be.
		wantErr error
	}
	arms := []arm{
		{name: "a-release-exists-on-the-retry-is-adopted", adopts: true,
			after: func(t *testing.T, st *storage.Storage, ns, cr string) { releaseFor(t, st, ns, cr, "fireworks", cr) }},
		{name: "b-no-release-the-create-is-retried"},
		{name: "c-existence-check-errors-the-create-is-retried", existsErr: true,
			after: func(t *testing.T, st *storage.Storage, ns, cr string) { releaseFor(t, st, ns, cr, "fireworks", cr) }},
		// (d1) another composition (a different kind, the same name) already holds this composition's
		// release name, and this CR has no release-name label yet: Exists resolves the name through
		// resolveReleaseName, which refuses (ErrReleaseNameTaken), so the check errors and nothing is adopted.
		{name: "d1-another-compositions-release-unlabelled-cr-is-not-adopted", wantErr: ErrReleaseNameTaken,
			before: func(t *testing.T, st *storage.Storage, ns, cr string) { releaseFor(t, st, ns, cr, "postgreses", cr) }},
		// (d2) Once krateo.io/release-name is on the CR (Create writes it before it asks for the chart,
		// so a refused create leaves it there), a release of ANOTHER composition holding that name must
		// not read as this create having landed (core-provider#710): Exists compares the release's
		// recorded identity and answers ErrReleaseNameTaken, so the runtime's confirm errors and it
		// retries as classified, and the other composition's release is left exactly as it was.
		{name: "d2-another-compositions-release-labelled-cr-is-not-adopted", labelled: true, wantErr: ErrReleaseNameTaken,
			before: func(t *testing.T, st *storage.Storage, ns, cr string) { releaseFor(t, st, ns, cr, "postgreses", cr) }},
	}

	for i, tc := range arms {
		t.Run(tc.name, func(t *testing.T) {
			ns := fmt.Sprintf("refused-%d", i)
			cr := fmt.Sprintf("fw%d", i)
			if _, err := kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			st := storage.Init(driver.NewSecrets(kube.CoreV1().Secrets(ns)))
			obj := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": gvr.Group + "/" + gvr.Version, "kind": "Firework",
				"metadata": map[string]any{"name": cr, "namespace": ns},
				"spec":     map[string]any{"replicas": int64(1)},
			}}
			if tc.labelled {
				obj.SetLabels(map[string]string{compositionMeta.ReleaseNameLabel: cr})
			}
			if _, err := dyn.Resource(gvr).Namespace(ns).Create(ctx, obj, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			if tc.before != nil {
				tc.before(t, st, ns, cr)
			}
			// The release another composition holds, as it is before the controller starts.
			var foreign *release.Release
			if tc.wantErr != nil {
				if foreign, err = st.Last(cr); err != nil {
					t.Fatal(err)
				}
			}

			reads := &storageReads{}
			hcfg := rest.CopyConfig(cfg)
			hcfg.Wrap(reads.wrap)
			plural := assessedPluralizer{gvr}
			loop := &refusedLoop{
				h: &handler{kubeconfig: hcfg, pluralizer: plural, packageInfoGetter: refusedGetter{},
					chartInspectorUrl: inspector.URL, saName: "cdc", saNamespace: ns},
				st: st, reads: reads, existsErr: tc.existsErr,
			}
			if tc.after != nil {
				loop.afterFirst = func(*unstructured.Unstructured) { tc.after(t, st, ns, cr) }
			}

			// The adoption ENDS the retry series (the runtime returns nil), so what Observes next is the
			// next resync or a watch event, not a requeue. The adopting arm gets a short resync to see it;
			// the others keep an hour so no resync Observe lands between the refusal and the retry.
			resync := time.Hour
			if tc.adopts {
				resync = 10 * time.Second
			}
			c, err := builder.Build(ctx, builder.Configuration{Config: cfg, GVR: gvr, ProviderName: "composition-dynamic-controller"},
				builder.WithNamespace(ns), builder.WithPluralizer(plural), builder.WithResyncInterval(resync),
				builder.WithMaxRetries(1000), builder.WithGracefulShutdownTimeout(2*time.Second))
			if err != nil {
				t.Fatal(err)
			}
			c.SetExternalClient(loop)
			runCtx, stop := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() { done <- c.Run(runCtx, 1) }()
			defer func() { stop(); <-done }()

			annotations := func() map[string]string {
				u, err := dyn.Resource(gvr).Namespace(ns).Get(ctx, cr, metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				return u.GetAnnotations()
			}
			summary := func() string {
				log, creates, exists, obs := loop.snapshot()
				loop.mu.Lock()
				per := append([]string(nil), loop.perCall...)
				loop.mu.Unlock()
				return fmt.Sprintf("creates=%d exists=%d observes=%d sequence=%v helm-storage reads per Exists call=%v", creates, exists, obs, log, per)
			}
			succeeded := func() bool { _, ok := annotations()[urmeta.AnnotationKeyExternalCreateSucceeded]; return ok }

			if tc.adopts {
				waitUntil(t, "the runtime to adopt the release instead of creating again", 90*time.Second, succeeded)
				// The next pass (the resync) Observes and reconciles normally, and nothing creates again.
				_, _, _, obs0 := loop.snapshot()
				waitUntil(t, "the resync after the adoption to Observe", 60*time.Second, func() bool {
					_, _, _, obs := loop.snapshot()
					return obs > obs0
				})
				time.Sleep(5 * time.Second)
				log, creates, exists, _ := loop.snapshot()
				t.Logf("%s", summary())
				if creates != 1 {
					t.Fatalf("Create ran %d times, want exactly 1: the confirm found the release, so no second create. %s", creates, summary())
				}
				if exists < 1 {
					t.Fatalf("the runtime never asked Exists before the retry: %s", summary())
				}
				// The order that matters: refusal, then the confirm, then the adoption's observe.
				if len(log) < 3 || log[0] != "observe" || log[1] != "create" || log[2] != "exists:true" {
					t.Errorf("sequence = %v, want observe, create, exists:true, ...", log)
				}
				ann := annotations()
				for _, k := range []string{urmeta.AnnotationKeyExternalCreatePending, urmeta.AnnotationKeyExternalCreateFailed, urmeta.AnnotationKeyExternalCreateSucceeded} {
					if ann[k] == "" {
						t.Errorf("annotation %s is not on the stored object: %v", k, ann)
					}
				}
				return
			}

			waitUntil(t, "the refused create to be retried", 90*time.Second, func() bool {
				_, creates, _, _ := loop.snapshot()
				return creates >= 2
			})
			log, creates, exists, _ := loop.snapshot()
			t.Logf("%s", summary())
			if succeeded() {
				t.Errorf("external-create-succeeded was stamped, but the create did not land: %s", summary())
			}
			// On v1.34.0+ the runtime asks Exists exactly once between the refusal and the retry.
			// Before that nothing asked: this is the cost measured.
			second := -1
			seen := 0
			for i, e := range log {
				if e == "create" {
					if seen++; seen == 2 {
						second = i
						break
					}
				}
			}
			asked := 0
			for _, e := range log[:second] {
				if strings.HasPrefix(e, "exists:") {
					asked++
				}
			}
			if asked != 1 {
				t.Errorf("Exists was asked %d times between the first create and the second, want 1 (the confirm); creates=%d exists=%d: %v", asked, creates, exists, log)
			}
			if tc.wantErr != nil {
				loop.mu.Lock()
				errs := append([]error(nil), loop.existsErrs...)
				loop.mu.Unlock()
				if len(errs) == 0 {
					t.Errorf("Exists never errored: %s", summary())
				}
				for _, e := range errs {
					if !errors.Is(e, tc.wantErr) {
						t.Errorf("Exists answered %v, want the %v family", e, tc.wantErr)
					}
				}
			}
			if foreign != nil {
				now, err := st.Last(cr)
				if err != nil || now.Version != foreign.Version || now.Manifest != foreign.Manifest || now.Info.Status != foreign.Info.Status {
					t.Errorf("the other composition's release was touched: before rev %d, after %+v (err %v)", foreign.Version, now, err)
				}
			}
			want := "exists:false"
			if tc.existsErr || tc.wantErr != nil {
				want = "exists:err"
			}
			if second > 0 && log[second-1] != want {
				t.Errorf("the confirm answered %q before the retry, want %q: %v", log[second-1], want, log)
			}
		})
	}
}
