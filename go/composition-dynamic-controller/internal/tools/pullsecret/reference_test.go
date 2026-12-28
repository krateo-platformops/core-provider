package pullsecret

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

const refValue = "planted-reference-value"

// withRules sets both rules for one test.
func withRules(t *testing.T, namespace, server Mode) {
	t.Helper()
	NamespaceRule.Set(namespace)
	ServerRule.Set(server)
	t.Cleanup(func() {
		NamespaceRule.Set(ModeOff)
		ServerRule.Set(ModeOff)
	})
}

func withMode(t *testing.T, m Mode) {
	t.Helper()
	withRules(t, m, m)
}

func passwordSecret(ns string, annotations map[string]any) *unstructured.Unstructured {
	md := map[string]any{"namespace": ns, "name": "pw"}
	if annotations != nil {
		md["annotations"] = annotations
	}
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Secret", "metadata": md,
		"data": map[string]any{"token": base64.StdEncoding.EncodeToString([]byte(refValue))}}}
}

func TestParseMode(t *testing.T) {
	for in, want := range map[string]Mode{"": ModeOff, "off": ModeOff, "report": ModeReport, "on": ModeOn} {
		if got, err := ParseMode(in); err != nil || got != want {
			t.Errorf("ParseMode(%q) = %q, %v, want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"On", "true", "enforce", " on"} {
		if got, err := ParseMode(in); err == nil {
			t.Errorf("ParseMode(%q) = %q, want an error: the program must not start with it", in, got)
		}
	}
}

// Each rule has its own variable and its own mode, and an unknown value of either is an error that names it.
func TestConfigure(t *testing.T) {
	withMode(t, ModeOff)
	set := func(namespace, server string) error {
		return Configure(func(k string) string {
			return map[string]string{"SECRET_REFERENCES_NAMESPACE": namespace, "SECRET_REFERENCES_SERVER": server}[k]
		})
	}
	if err := set("", ""); err != nil || NamespaceRule.Mode() != ModeOff || ServerRule.Mode() != ModeOff {
		t.Errorf("nothing set: %v, %s, %s; want off", err, NamespaceRule.Mode(), ServerRule.Mode())
	}
	if err := set("on", "report"); err != nil || !NamespaceRule.On() || ServerRule.On() || !ServerRule.Reporting() || NamespaceRule.Reporting() {
		t.Errorf("on and report: %v, %s, %s", err, NamespaceRule.Mode(), ServerRule.Mode())
	}
	if err := set("off", "on"); err != nil || NamespaceRule.On() || !ServerRule.On() {
		t.Errorf("off and on: %v, %s, %s", err, NamespaceRule.Mode(), ServerRule.Mode())
	}
	for _, r := range Rules() {
		err := Configure(func(k string) string {
			if k == r.Env {
				return "yes"
			}
			return "on"
		})
		if err == nil || !strings.Contains(err.Error(), r.Env) {
			t.Errorf("an unknown value of %s: %v, want an error that names it", r.Env, err)
		}
	}
}

func noPlain(t *testing.T) func() (string, error) {
	return func() (string, error) {
		t.Error("the read without a rule was used")
		return "", nil
	}
}

// passwordRef under every combination of the two settings: a reference is refused exactly when a rule that it breaks is
// on, by the namespace rule first, and that one without a read. In particular a Secret of the own namespace without an
// annotation, for a chart on http, is used as before while only the namespace rule is on.
func TestPassword_EveryCombination(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	for _, namespace := range []Mode{ModeOff, ModeReport, ModeOn} {
		for _, server := range []Mode{ModeOff, ModeReport, ModeOn} {
			for _, tc := range []struct {
				name, ns, url         string
				insecure              bool
				annotations           map[string]any
				noNamespace, noServer bool // breaks the rule
			}{
				{"holds both", "team", "oci://registry.example/c", false, map[string]any{ChartRegistryAnnotation: "registry.example"}, false, false},
				{"own namespace, no annotation, http, no TLS check", "team", "http://registry.example/c.tgz", true, nil, false, true},
				{"another namespace, named", "other", "oci://registry.example/c", false, map[string]any{ChartRegistryAnnotation: "registry.example"}, true, false},
				{"breaks both", "other", "http://registry.example/c.tgz", false, nil, true, true},
			} {
				withRules(t, namespace, server)
				dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), passwordSecret(tc.ns, tc.annotations))
				plain := false
				got, err := Password(context.Background(), dyn, PasswordUse{Ref: Ref{Name: "pw", Namespace: tc.ns}, Key: "token",
					DefinitionNamespace: "team", ChartURL: tc.url, InsecureSkipVerifyTLS: tc.insecure}, func() (string, error) { plain = true; return refValue, nil })
				var want *Rule
				switch {
				case tc.noNamespace && namespace == ModeOn:
					want = NamespaceRule
				case tc.noServer && server == ModeOn:
					want = ServerRule
				}
				at := fmt.Sprintf("namespace=%s server=%s, %s", namespace, server, tc.name)
				if want == nil {
					if err != nil || got != refValue || plain != (server != ModeOn) {
						t.Errorf("%s: %q, %v, read as before: %v; want the password", at, got, err, plain)
					}
					continue
				}
				r := AsRefusal(err)
				if r == nil || r.Rule != want || !strings.Contains(err.Error(), "is refused by "+want.Setting+":") || plain || got != "" {
					t.Errorf("%s: %v, want a refusal by %s", at, err, want.Setting)
				}
				if want == NamespaceRule && len(dyn.Actions()) != 0 {
					t.Errorf("%s: the Secret was read", at)
				}
			}
		}
	}
}

// Every condition of the two rules for passwordRef, alone, next to the reference that holds them all.
func TestPassword_Conditions(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	withMode(t, ModeOn)
	const ok = "oci://registry.example/charts/app"
	named := func(host string) map[string]any { return map[string]any{ChartRegistryAnnotation: host} }
	for _, tc := range []struct {
		name, secretNS, url string
		insecure            bool
		annotations         map[string]any
		want                string // "" = accepted
		read                bool
	}{
		{"accepted", "team", ok, false, named("registry.example"), "", true},
		{"accepted over https with a port", "team", "https://Registry.example:8443/charts", false, named("registry.example:8443"), "", true},
		{"another namespace", "other", ok, false, named("registry.example"), "the definition's own namespace", false},
		{"no TLS check", "team", ok, true, named("registry.example"), "insecureSkipVerifyTLS must be false", false},
		{"http", "team", "http://registry.example/app.tgz", false, named("registry.example"), "must start with oci:// or https://", false},
		{"no annotation", "team", ok, false, nil, ChartRegistryAnnotation, true},
		{"empty annotation", "team", ok, false, named(""), ChartRegistryAnnotation, true},
		{"another host", "team", ok, false, named("other.example"), ChartRegistryAnnotation, true},
		{"a longer host", "team", ok, false, named("my.registry.example"), ChartRegistryAnnotation, true},
		{"a wildcard is no host", "team", ok, false, named("*"), ChartRegistryAnnotation, true},
		{"another port", "team", "https://registry.example:8443/charts", false, named("registry.example"), ChartRegistryAnnotation, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), passwordSecret(tc.secretNS, tc.annotations))
			got, err := Password(context.Background(), dyn, PasswordUse{Ref: Ref{Name: "pw", Namespace: tc.secretNS}, Key: "token",
				DefinitionNamespace: "team", ChartURL: tc.url, InsecureSkipVerifyTLS: tc.insecure}, noPlain(t))
			if read := len(dyn.Actions()) > 0; read != tc.read {
				t.Errorf("the Secret was read: %v, want %v", read, tc.read)
			}
			if tc.want == "" {
				if err != nil || got != refValue {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			r := AsRefusal(err)
			if r == nil || got != "" {
				t.Fatalf("err = %v, want a refusal and no value", err)
			}
			if r.Reference != RefPassword || len(r.Conditions) != 1 || !strings.Contains(r.Conditions[0], tc.want) {
				t.Errorf("refusal %+v, want the one condition %q", r, tc.want)
			}
			if strings.Contains(err.Error(), "Prefer "+RefPullSecret) != (r.Rule == ServerRule) || strings.Contains(err.Error(), refValue) {
				t.Errorf("message %q: the server rule recommends pullSecretRef, and none carries a value", err)
			}
		})
	}
}

// All conditions that do not hold are said at once, so that they can be corrected in one edit.
func TestPasswordAddress_NamesEveryCondition(t *testing.T) {
	r := PasswordAddress("http://registry.example/app.tgz", true)
	if r == nil || len(r.Conditions) != 2 {
		t.Fatalf("refusal %+v, want two conditions", r)
	}
}

// For a Secret of another namespace the answer is the same whether it exists or not, and nothing is read.
func TestAnotherNamespaceGivesOneAnswer(t *testing.T) {
	withMode(t, ModeOn)
	const url = "oci://registry.example/charts/app"
	answers := func(objs ...runtime.Object) (out []string) {
		dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), objs...)
		_, err := Password(context.Background(), dyn, PasswordUse{Ref: Ref{Name: "pw", Namespace: "other"}, Key: "token", DefinitionNamespace: "team", ChartURL: url}, noPlain(t))
		out = append(out, fmt.Sprint(err))
		_, err = Resolve(context.Background(), dyn, Ref{Name: "pw", Namespace: "other"}, "team", url, false)
		out = append(out, fmt.Sprint(err))
		if n := len(dyn.Actions()); n != 0 {
			t.Errorf("%d reads in the other namespace, want none", n)
		}
		return out
	}
	there, missing := answers(passwordSecret("other", map[string]any{ChartRegistryAnnotation: "registry.example"})), answers()
	for i := range there {
		if there[i] != missing[i] || there[i] == "<nil>" {
			t.Errorf("answers differ or accept: %q and %q", there[i], missing[i])
		}
	}
}

// pullSecretRef: with the namespace rule on, the annotation that names other namespaces opens none. Otherwise it works
// as before, whatever the server rule is.
func TestResolve_EveryCombination(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	secret := func(ns string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Secret", "type": SecretType,
			"metadata": map[string]any{"namespace": ns, "name": "pull", "annotations": map[string]any{AllowedNamespacesAnnotation: "team"}},
			"data": map[string]any{".dockerconfigjson": base64.StdEncoding.EncodeToString(
				[]byte(`{"auths":{"registry.example":{"username":"u","password":"` + refValue + `"}}}`))}}}
	}
	for _, namespace := range []Mode{ModeOff, ModeReport, ModeOn} {
		for _, server := range []Mode{ModeOff, ModeReport, ModeOn} {
			for _, ns := range []string{"team", "other"} {
				withRules(t, namespace, server)
				dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), secret(ns))
				got, err := Resolve(context.Background(), dyn, Ref{Name: "pull", Namespace: ns}, "team", "oci://registry.example/c", false)
				if want := ns == "other" && namespace == ModeOn; (AsRefusal(err) != nil) != want || (!want && got.Password != refValue) {
					t.Errorf("namespace=%s server=%s, Secret in %s: %v, want refused %v", namespace, server, ns, err, want)
				}
			}
		}
	}
}

func TestKubeconfigNamespace(t *testing.T) {
	if r := KubeconfigNamespace("team", "team"); r != nil {
		t.Errorf("own namespace refused: %v", r)
	}
	if r := KubeconfigNamespace("other", "team"); r == nil || r.Reference != RefKubeconfig {
		t.Errorf("another namespace: %+v, want a refusal of %s", r, RefKubeconfig)
	}
}

func TestAuthnURL(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	named := map[string]string{AuthnHostAnnotation: "authn.example"}
	for _, tc := range []struct {
		url         string
		annotations map[string]string
		want        string
	}{
		{"", nil, ""},
		{"https://authn.example", named, ""},
		{"https://AUTHN.example/path", named, ""},
		{"https://authn.example:8443", map[string]string{AuthnHostAnnotation: "authn.example:8443"}, ""},
		{"http://authn.example", named, "https://"},
		{"https://authn.example", nil, AuthnHostAnnotation},
		{"https://authn.example:8443", named, AuthnHostAnnotation},
		{"https://other.example", named, AuthnHostAnnotation},
		{"https://authn.example@other.example", named, AuthnHostAnnotation},
		{"https://", named, "https://"},
	} {
		r := AuthnURL(tc.url, tc.annotations)
		if tc.want == "" {
			if r != nil {
				t.Errorf("%q refused: %v", tc.url, r)
			}
			continue
		}
		if r == nil || !strings.Contains(r.Error(), tc.want) {
			t.Errorf("%q: %v, want a refusal with %q", tc.url, r, tc.want)
		}
	}
}

// A read that fails is not a refusal: it is tried again and revokes nothing.
func TestPassword_AFailedReadIsNoRefusal(t *testing.T) {
	withMode(t, ModeOn)
	dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	_, err := Password(context.Background(), dyn, PasswordUse{Ref: Ref{Name: "pw", Namespace: "team"}, Key: "token", DefinitionNamespace: "team", ChartURL: "oci://registry.example/c"}, noPlain(t))
	if err == nil || AsRefusal(err) != nil {
		t.Fatalf("a Secret that is not there: %v, want an error that is no refusal", err)
	}
	if AsRefusal(errors.New("x")) != nil || AsRefusal(nil) != nil {
		t.Fatal("AsRefusal found a refusal where there is none")
	}
}
