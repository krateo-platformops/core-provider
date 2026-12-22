package pullsecret

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

const planted = "planted-xxxxxxxxxxxx"

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// cfgJSON builds a .dockerconfigjson with the given auths entries.
func cfgJSON(t *testing.T, auths map[string]map[string]any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"auths": auths})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func secretU(ns, name, typ string, ann map[string]any, cfg string) *unstructured.Unstructured {
	md := map[string]any{"namespace": ns, "name": name}
	if ann != nil {
		md["annotations"] = ann
	}
	data := map[string]any{}
	if cfg != "" {
		data[".dockerconfigjson"] = b64(cfg)
	}
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Secret", "metadata": md, "type": typ, "data": data}}
}

func fake(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), objs...)
}

func authEntry(user, pass string) map[string]any {
	return map[string]any{"auth": b64(user + ":" + pass)}
}

func resolve(t *testing.T, auths map[string]map[string]any, chartURL string) (Credential, error) {
	t.Helper()
	dyn := fake(secretU("ns", "pull", SecretType, nil, cfgJSON(t, auths)))
	return Resolve(context.Background(), dyn, Ref{Name: "pull", Namespace: "ns"}, "ns", chartURL, false)
}

// Requirement 2: the host must EQUAL an auths key. A suffix or a parent domain does not match.
func TestResolve_ExactHostOnly(t *testing.T) {
	t.Attr("okf-feature", "chart-credentials")
	auths := map[string]map[string]any{"ghcr.io": authEntry("u", "p")}
	if c, err := resolve(t, auths, "oci://ghcr.io/org/chart"); err != nil || c.Username != "u" || c.Password != "p" {
		t.Fatalf("exact host: cred=%+v err=%v", c, err)
	}
	for _, u := range []string{
		"oci://evilghcr.io/org/chart",  // key is a suffix of the host
		"oci://ghcr.io.evil.com/chart", // key is a prefix of the host
		"oci://registry.ghcr.io/chart", // key is a parent domain
		"oci://ghcr.io:5000/org/chart", // same name, another port
	} {
		if c, err := resolve(t, auths, u); err == nil {
			t.Fatalf("%s matched key ghcr.io: %+v", u, c)
		}
	}
}

// Requirement 2: key normalisation, and the explicit key-with-path decision.
func TestNormalizeKey(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
		ok   bool
	}{
		{"ghcr.io", "ghcr.io", true},
		{"https://ghcr.io/", "ghcr.io", true},
		{"https://ghcr.io", "ghcr.io", true},
		{"HTTP://GHCR.io//", "ghcr.io", true},
		{"localhost:5000", "localhost:5000", true},
		{"ghcr.io/krateo-agentiko", "", false}, // a path: never widened to the host
		{"https://ghcr.io/v1/", "", false},
		{"", "", false},
		{"/", "", false},
	} {
		got, ok := NormalizeKey(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("NormalizeKey(%q) = %q,%v want %q,%v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

// Requirement 2: both forms, end to end. The bare and the https://...-slash keys serve the host; the
// path-scoped key does NOT, and its absence is named in the error.
func TestResolve_KeyForms(t *testing.T) {
	for _, key := range []string{"ghcr.io", "https://ghcr.io/"} {
		c, err := resolve(t, map[string]map[string]any{key: authEntry("u", "p")}, "oci://ghcr.io/org/chart")
		if err != nil || c.Username != "u" {
			t.Fatalf("key %q: cred=%+v err=%v", key, c, err)
		}
	}
	_, err := resolve(t, map[string]map[string]any{"ghcr.io/krateo-agentiko": authEntry("u", planted)}, "oci://ghcr.io/krateo-agentiko/chart")
	if err == nil {
		t.Fatal("a key with a path matched the host")
	}
	if !strings.Contains(err.Error(), `"ghcr.io/krateo-agentiko"`) || strings.Contains(err.Error(), planted) {
		t.Fatalf("error must name the key and no value: %v", err)
	}
}

// Requirement 3: the exact no-match message.
func TestResolve_NoMatchNamesHostAndKeysNotValues(t *testing.T) {
	_, err := resolve(t, map[string]map[string]any{
		"quay.io":         authEntry("u", planted),
		"registry.k8s.io": {"identitytoken": planted},
	}, "oci://ghcr.io/org/chart")
	if err == nil {
		t.Fatal("no error")
	}
	want := `no auth for registry "ghcr.io" in pull secret ns/pull (auths keys present: "quay.io", "registry.k8s.io"`
	if !strings.HasPrefix(err.Error(), want) {
		t.Fatalf("error = %q, want prefix %q", err.Error(), want)
	}
	if strings.Contains(err.Error(), planted) || strings.Contains(err.Error(), b64("u:"+planted)) {
		t.Fatalf("error carries a credential value: %v", err)
	}
}

// Requirement 4: every shape, and the refusal of the rest.
func TestResolve_EntryShapes(t *testing.T) {
	host := "oci://r.example/c"
	t.Run("auth", func(t *testing.T) {
		c, err := resolve(t, map[string]map[string]any{"r.example": {"auth": b64("alice:p:with:colons")}}, host)
		if err != nil || c.Username != "alice" || c.Password != "p:with:colons" {
			t.Fatalf("%+v %v", c, err)
		}
	})
	t.Run("username+password", func(t *testing.T) {
		c, err := resolve(t, map[string]map[string]any{"r.example": {"username": "bob", "password": "pw"}}, host)
		if err != nil || c.Username != "bob" || c.Password != "pw" {
			t.Fatalf("%+v %v", c, err)
		}
	})
	t.Run("auth and username+password agreeing", func(t *testing.T) {
		c, err := resolve(t, map[string]map[string]any{"r.example": {"auth": b64("bob:pw"), "username": "bob", "password": "pw"}}, host)
		if err != nil || c.Username != "bob" {
			t.Fatalf("%+v %v", c, err)
		}
	})
	t.Run("auth and username+password disagreeing", func(t *testing.T) {
		_, err := resolve(t, map[string]map[string]any{"r.example": {"auth": b64("bob:" + planted), "username": "bob", "password": "other"}}, host)
		if err == nil || strings.Contains(err.Error(), planted) || strings.Contains(err.Error(), "other") {
			t.Fatalf("want a value-free refusal, got %v", err)
		}
	})
	t.Run("tokens are refused by name", func(t *testing.T) {
		for _, f := range []string{"identitytoken", "registrytoken"} {
			_, err := resolve(t, map[string]map[string]any{"r.example": {f: planted}}, host)
			if !errors.Is(err, ErrTokenShape) || !strings.Contains(err.Error(), f) || strings.Contains(err.Error(), planted) {
				t.Fatalf("%s: %v", f, err)
			}
		}
	})
	t.Run("unknown shape names the fields", func(t *testing.T) {
		_, err := resolve(t, map[string]map[string]any{"r.example": {"email": planted, "zzz": "x"}}, host)
		if err == nil || !strings.Contains(err.Error(), `"email", "zzz"`) || strings.Contains(err.Error(), planted) {
			t.Fatalf("%v", err)
		}
	})
	t.Run("malformed auth", func(t *testing.T) {
		for _, bad := range []string{"!!!notbase64", b64("nocolon")} {
			if _, err := resolve(t, map[string]map[string]any{"r.example": {"auth": bad}}, host); err == nil || strings.Contains(err.Error(), "nocolon") {
				t.Fatalf("%q: %v", bad, err)
			}
		}
	})
	t.Run("username without password", func(t *testing.T) {
		if _, err := resolve(t, map[string]map[string]any{"r.example": {"username": "bob"}}, host); err == nil {
			t.Fatal("accepted")
		}
	})
}

// Two keys naming one host are ambiguous, not "first wins".
func TestResolve_AmbiguousKeys(t *testing.T) {
	_, err := resolve(t, map[string]map[string]any{"ghcr.io": authEntry("a", "1"), "https://ghcr.io/": authEntry("b", "2")}, "oci://ghcr.io/x")
	if err == nil || !strings.Contains(err.Error(), "keep one") {
		t.Fatalf("%v", err)
	}
}

// Requirement 5: transport.
func TestResolve_Transport(t *testing.T) {
	auths := map[string]map[string]any{"r.example": authEntry("u", "p")}
	if _, err := resolve(t, auths, "https://r.example/charts"); err != nil {
		t.Fatalf("https: %v", err)
	}
	for _, u := range []string{"http://r.example/charts", "ftp://r.example/c", "r.example/c"} {
		if _, err := resolve(t, auths, u); err == nil {
			t.Fatalf("%s accepted", u)
		}
	}
	if _, err := resolve(t, auths, "http://r.example/charts"); err == nil || !strings.Contains(err.Error(), "plain http") {
		t.Fatalf("http refusal must be named: %v", err)
	}
	dyn := fake(secretU("ns", "pull", SecretType, nil, cfgJSON(t, auths)))
	_, err := Resolve(context.Background(), dyn, Ref{Name: "pull", Namespace: "ns"}, "ns", "oci://r.example/c", true)
	if err == nil || !strings.Contains(err.Error(), "insecureSkipVerifyTLS") {
		t.Fatalf("insecure TLS with a pull secret must be refused by name: %v", err)
	}
}

// Requirement 8: own namespace by default; another namespace only when it lists the CD's namespace.
func TestResolve_CrossNamespaceOptIn(t *testing.T) {
	t.Attr("okf-feature", "chart-credentials")
	auths := map[string]map[string]any{"r.example": authEntry("u", "p")}
	cfg := cfgJSON(t, auths)
	ref := Ref{Name: "pull", Namespace: "secrets-ns"}
	for _, tc := range []struct {
		name string
		ann  map[string]any
		ok   bool
	}{
		{"no annotation", nil, false},
		{"lists the CD namespace", map[string]any{AllowedNamespacesAnnotation: "a, cd-ns ,b"}, true},
		{"lists others", map[string]any{AllowedNamespacesAnnotation: "a,b"}, false},
		{"wildcard is not a wildcard", map[string]any{AllowedNamespacesAnnotation: "*"}, false},
		{"substring is not a match", map[string]any{AllowedNamespacesAnnotation: "cd-ns-2"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dyn := fake(secretU("secrets-ns", "pull", SecretType, tc.ann, cfg))
			_, err := Resolve(context.Background(), dyn, ref, "cd-ns", "oci://r.example/c", false)
			if (err == nil) != tc.ok {
				t.Fatalf("ok=%v err=%v", tc.ok, err)
			}
			if err != nil && !strings.Contains(err.Error(), AllowedNamespacesAnnotation) {
				t.Fatalf("the refusal must name the annotation: %v", err)
			}
		})
	}
	// Own namespace: no annotation needed.
	dyn := fake(secretU("cd-ns", "pull", SecretType, nil, cfg))
	if _, err := Resolve(context.Background(), dyn, Ref{Name: "pull", Namespace: "cd-ns"}, "cd-ns", "oci://r.example/c", false); err != nil {
		t.Fatalf("own namespace: %v", err)
	}
}

func TestResolve_SecretShape(t *testing.T) {
	cfg := cfgJSON(t, map[string]map[string]any{"r.example": authEntry("u", "p")})
	for name, sec := range map[string]*unstructured.Unstructured{
		"wrong type": secretU("ns", "pull", "Opaque", nil, cfg),
		"no key":     secretU("ns", "pull", SecretType, nil, ""),
		"not json":   secretU("ns", "pull", SecretType, nil, "{not json "+planted),
	} {
		_, err := Resolve(context.Background(), fake(sec), Ref{Name: "pull", Namespace: "ns"}, "ns", "oci://r.example/c", false)
		if err == nil || strings.Contains(err.Error(), planted) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := Resolve(context.Background(), fake(), Ref{Name: "pull", Namespace: "ns"}, "ns", "oci://r.example/c", false); err == nil {
		t.Fatal("missing Secret accepted")
	}
}

// OnlyHost keeps the one entry that serves the host, under its original key, and nothing else.
func TestOnlyHost(t *testing.T) {
	auths := map[string]map[string]any{
		"https://ghcr.io/": authEntry("u", "p"),
		"docker.io":        authEntry("hub", planted),
		"quay.io":          authEntry("q", planted),
	}
	sec := &corev1.Secret{Type: corev1.SecretTypeDockerConfigJson, Data: map[string][]byte{".dockerconfigjson": []byte(cfgJSON(t, auths))}}
	sec.Namespace, sec.Name = "ns", "pull"
	out, err := OnlyHost(sec, "ghcr.io")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Auths map[string]json.RawMessage `json:"auths"`
	}
	if err := json.Unmarshal(out, &got); err != nil || len(got.Auths) != 1 || got.Auths["https://ghcr.io/"] == nil {
		t.Fatalf("OnlyHost = %s, %v", out, err)
	}
	if strings.Contains(string(out), planted) {
		t.Fatalf("another registry's entry travelled: %s", out)
	}
	if _, err := OnlyHost(sec, "registry.example"); err == nil {
		t.Fatal("a host with no entry produced a document")
	}
}
