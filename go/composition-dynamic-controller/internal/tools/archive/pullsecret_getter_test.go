package archive

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

const plantedToken = "planted-xxxxxxxxxxxx"

// captureLogger records every line at every level, values included.
type captureLogger struct {
	mu    *sync.Mutex
	lines *[]string
}

func newCapture() captureLogger { return captureLogger{mu: &sync.Mutex{}, lines: &[]string{}} }

func (c captureLogger) rec(level, msg string, kv ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	*c.lines = append(*c.lines, level+" "+msg+" "+fmt.Sprint(kv...))
}
func (c captureLogger) Info(msg string, kv ...any)  { c.rec("info", msg, kv...) }
func (c captureLogger) Debug(msg string, kv ...any) { c.rec("debug", msg, kv...) }
func (c captureLogger) Warn(msg string, kv ...any)  { c.rec("warn", msg, kv...) }
func (c captureLogger) Error(err error, msg string, kv ...any) {
	c.rec("error", msg+" "+err.Error(), kv...)
}
func (c captureLogger) WithValues(kv ...any) logging.Logger { return c }
func (c captureLogger) WithName(string) logging.Logger      { return c }
func (c captureLogger) all() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(*c.lines, "\n")
}

func dockerSecret(ns, name string, ann map[string]any, auths map[string]map[string]any) *unstructured.Unstructured {
	cfg, _ := json.Marshal(map[string]any{"auths": auths})
	md := map[string]any{"namespace": ns, "name": name}
	if ann != nil {
		md["annotations"] = ann
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Secret", "metadata": md, "type": "kubernetes.io/dockerconfigjson",
		"data": map[string]any{".dockerconfigjson": base64.StdEncoding.EncodeToString(cfg)},
	}}
}

// pullGetter builds a getter over a definition (demo-system/fireworks-app, chart url chartURL) whose
// credentials are pullSecretRef, and a composition it owns.
func pullGetter(t *testing.T, chartURL string, ref map[string]string, insecure bool, log logging.Logger, secrets ...runtime.Object) (*dynamicGetter, *unstructured.Unstructured) {
	t.Helper()
	cd := &unstructured.Unstructured{}
	cd.SetAPIVersion("core.krateo.io/v1alpha1")
	cd.SetKind("CompositionDefinition")
	cd.SetName("fireworks-app")
	cd.SetNamespace("demo-system")
	_ = unstructured.SetNestedField(cd.Object, chartURL, "spec", "chart", "url")
	_ = unstructured.SetNestedField(cd.Object, "2.0.4", "spec", "chart", "version")
	_ = unstructured.SetNestedField(cd.Object, insecure, "spec", "chart", "insecureSkipVerifyTLS")
	_ = unstructured.SetNestedStringMap(cd.Object, ref, "spec", "chart", "credentials", "pullSecretRef")
	_ = unstructured.SetNestedField(cd.Object, "composition.krateo.io/v2-0-4", "status", "apiVersion")
	_ = unstructured.SetNestedField(cd.Object, "FireworksApp", "status", "kind")

	objs := append([]runtime.Object{cd}, secrets...)
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		cdGVR: "CompositionDefinitionList",
		{Group: "", Version: "v1", Resource: "secrets"}: "SecretList",
	}, objs...)
	g := &dynamicGetter{dynamicClient: dyn, logger: log, pluralizer: locatePluralizer{}}

	comp := &unstructured.Unstructured{}
	comp.SetAPIVersion("composition.krateo.io/v2-0-4")
	comp.SetKind("FireworksApp")
	comp.SetName("probe")
	comp.SetNamespace("demo-system")
	comp.SetLabels(map[string]string{
		compositionMeta.CompositionDefinitionGroupLabel:     cdGVR.Group,
		compositionMeta.CompositionDefinitionVersionLabel:   cdGVR.Version,
		compositionMeta.CompositionDefinitionResourceLabel:  cdGVR.Resource,
		compositionMeta.CompositionDefinitionNameLabel:      "fireworks-app",
		compositionMeta.CompositionDefinitionNamespaceLabel: "demo-system",
		compositionMeta.CompositionVersionLabel:             "v2-0-4",
	})
	return g, comp
}

func b64s(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// Requirement 1 (spoke/local pull): Get resolves pullSecretRef into Info.Auth, which every pull in the
// cdc (composition.go, derivedrbacinputs.go) already reads. FAILS if the cdc ignores the field.
func TestGet_ResolvesPullSecretRef(t *testing.T) {
	t.Attr("okf-feature", "chart-credentials")
	sec := dockerSecret("demo-system", "pull", nil, map[string]map[string]any{"registry.example": {"auth": b64s("svc:" + plantedToken)}})
	g, comp := pullGetter(t, "oci://registry.example/charts/fireworks-app", map[string]string{"name": "pull", "namespace": "demo-system"}, false, logging.NewNopLogger(), sec)
	info, err := g.Get(comp)
	if err != nil {
		t.Fatal(err)
	}
	if info.Auth == nil || info.Auth.Username != "svc" || info.Auth.Password != plantedToken {
		t.Fatalf("Info.Auth = %+v, want svc/<token>", info.Auth)
	}
}

// Requirements 2, 3, 5, 8: the refusals reach Get, with the rule that triggered them.
func TestGet_PullSecretRefRefusals(t *testing.T) {
	good := map[string]map[string]any{"registry.example": {"auth": b64s("svc:" + plantedToken)}}
	for _, tc := range []struct {
		name     string
		url      string
		ref      map[string]string
		insecure bool
		sec      *unstructured.Unstructured
		want     string
	}{
		{"no entry for the host", "oci://other.example/c", map[string]string{"name": "pull", "namespace": "demo-system"}, false,
			dockerSecret("demo-system", "pull", nil, good), `no auth for registry "other.example" in pull secret demo-system/pull (auths keys present: "registry.example"`},
		{"suffix is not a match", "oci://evilregistry.example/c", map[string]string{"name": "pull", "namespace": "demo-system"}, false,
			dockerSecret("demo-system", "pull", nil, good), "no auth for registry"},
		{"plain http", "http://registry.example/c", map[string]string{"name": "pull", "namespace": "demo-system"}, false,
			dockerSecret("demo-system", "pull", nil, good), "plain http"},
		{"insecure TLS", "oci://registry.example/c", map[string]string{"name": "pull", "namespace": "demo-system"}, true,
			dockerSecret("demo-system", "pull", nil, good), "insecureSkipVerifyTLS"},
		{"another namespace without opt-in", "oci://registry.example/c", map[string]string{"name": "pull", "namespace": "krateo-system"}, false,
			dockerSecret("krateo-system", "pull", nil, good), "chart-credential-allowed-namespaces"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, comp := pullGetter(t, tc.url, tc.ref, tc.insecure, logging.NewNopLogger(), tc.sec)
			_, err := g.Get(comp)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
			if strings.Contains(err.Error(), plantedToken) {
				t.Fatalf("the error carries the token: %v", err)
			}
		})
	}
	// The opt-in works when the annotation lists the definition's namespace.
	sec := dockerSecret("krateo-system", "pull", map[string]any{"core.krateo.io/chart-credential-allowed-namespaces": "demo-system"}, good)
	g, comp := pullGetter(t, "oci://registry.example/c", map[string]string{"name": "pull", "namespace": "krateo-system"}, false, logging.NewNopLogger(), sec)
	if _, err := g.Get(comp); err != nil {
		t.Fatalf("opted-in cross-namespace pull secret refused: %v", err)
	}
}

// Requirement 7: the token is in no log line, at any level, on the success path or the failure paths.
func TestGet_PullSecretRefNeverLogsTheToken(t *testing.T) {
	log := newCapture()
	good := map[string]map[string]any{"registry.example": {"auth": b64s("svc:" + plantedToken), "identitytoken": plantedToken}}
	ref := map[string]string{"name": "pull", "namespace": "demo-system"}
	for _, url := range []string{"oci://registry.example/c", "oci://other.example/c", "http://registry.example/c"} {
		g, comp := pullGetter(t, url, ref, false, log, dockerSecret("demo-system", "pull", nil, good))
		_, _ = g.Get(comp)
		_, _ = g.Locate(comp)
	}
	g, comp := pullGetter(t, "oci://registry.example/c", ref, false, log,
		dockerSecret("demo-system", "pull", nil, map[string]map[string]any{"registry.example": {"identitytoken": plantedToken}}))
	if _, err := g.Get(comp); err == nil {
		t.Fatal("a token-only entry was accepted")
	}
	out := log.all()
	if !strings.Contains(out, "Failed to resolve the chart pull secret") {
		t.Fatalf("control: the failure path logged nothing, so the check below proves nothing:\n%s", out)
	}
	for _, leak := range []string{plantedToken, b64s("svc:" + plantedToken)} {
		if strings.Contains(out, leak) {
			t.Fatalf("a log line carries the credential %q:\n%s", leak, out)
		}
	}
}

// A pullSecretRef together with username/passwordRef is refused for a pull, but Locate (a composition's
// Delete) reads no credential and is never blocked by it.
func TestGet_PullSecretRefWithOtherFormRefusedLocateUnaffected(t *testing.T) {
	g, comp := pullGetter(t, "oci://registry.example/c", map[string]string{"name": "pull", "namespace": "demo-system"}, false, logging.NewNopLogger(),
		dockerSecret("demo-system", "pull", nil, map[string]map[string]any{"registry.example": {"auth": b64s("a:b")}}))
	cdObj, err := g.dynamicClient.Resource(cdGVR).Namespace("demo-system").Get(t.Context(), "fireworks-app", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(cdObj.Object, "u", "spec", "chart", "credentials", "username")
	if _, err := g.dynamicClient.Resource(cdGVR).Namespace("demo-system").Update(t.Context(), cdObj, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Get(comp); err == nil || !strings.Contains(err.Error(), "set one form") {
		t.Fatalf("both forms must be refused by Get: %v", err)
	}
	if _, err := g.Locate(comp); err != nil {
		t.Fatalf("Locate must not be blocked by credentials: %v", err)
	}
}
