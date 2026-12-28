// Package pullsecret resolves a chart registry credential from a kubernetes.io/dockerconfigjson
// Secret (spec.chart.credentials.pullSecretRef), so a chart and the images it deploys share the
// cluster's one pull secret.
//
// THIS FILE EXISTS IN TWO MODULES, byte for byte: go/core-provider/pkg/pullsecret (core-provider and
// chart-inspector) and go/composition-dynamic-controller/internal/tools/pullsecret (the cdc, which
// shares no module with core-provider). A test in the cdc fails if they differ.
//
// The rules, each one a refusal rather than a guess (the reviewed threat model):
//
//   - the registry host is the chart URL's host, and only oci:// and https:// are served;
//   - an auths key matches only when it EQUALS that host after its scheme and trailing slash are
//     dropped. There is no wildcard, no suffix match, no default entry and no docker.io alias. A key
//     with a path ("ghcr.io/org") does not match: it was scoped to a path, and sending it for the
//     whole host would widen it;
//   - a Secret in a namespace other than the definition's own is usable only when it lists the
//     definition's namespace in AllowedNamespacesAnnotation, and never while NamespaceRule is on (reference.go);
//   - an unverified endpoint (insecureSkipVerifyTLS) never receives the credential;
//   - no error returned here carries a credential value: only the registry host, the Secret's
//     namespace/name, the auths KEYS and the entry's FIELD NAMES.
package pullsecret

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// AllowedNamespacesAnnotation is set on a pull Secret to let CompositionDefinitions of other
// namespaces use it: a comma-separated list of namespaces, exact names, no wildcard.
const AllowedNamespacesAnnotation = "core.krateo.io/chart-credential-allowed-namespaces"

// SecretType is the only Secret type accepted.
const SecretType = string(corev1.SecretTypeDockerConfigJson)

var secretGVR = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

// Ref names the pull Secret.
type Ref struct {
	Name      string
	Namespace string
}

// Credential is a registry username and password, the only shape the chart getter accepts.
type Credential struct {
	Username string
	Password string
}

// ErrTokenShape is returned for an entry that carries only an identitytoken or registrytoken. The
// chart getter (plumbing helm/getter) takes a username and password, and nothing else.
var ErrTokenShape = errors.New("token credentials are not supported by the chart getter")

// RegistryHost returns the registry host a chart URL points at, lower-cased, port included, and
// refuses what a credential must not be sent to: plain http, any scheme but oci and https.
func RegistryHost(chartURL string) (string, error) {
	u, err := url.Parse(chartURL)
	if err != nil {
		return "", errors.New("the chart url cannot be parsed, so no registry host can be derived for the pull secret")
	}
	switch strings.ToLower(u.Scheme) {
	case "oci", "https":
	case "http":
		return "", errors.New(`a pull secret is never sent over plain http: the chart url scheme is "http"; use oci:// or https://`)
	default:
		return "", fmt.Errorf("a pull secret is only used for oci:// and https:// charts; the chart url scheme is %q", u.Scheme)
	}
	if u.Hostname() == "" {
		return "", errors.New("the chart url has no host, so no registry host can be derived for the pull secret")
	}
	return strings.ToLower(u.Host), nil
}

// NormalizeKey reduces an auths key to a bare host. ok is false for a key that carries a path (or is
// empty): such a key never matches.
func NormalizeKey(key string) (host string, ok bool) {
	k := strings.TrimSpace(key)
	lower := strings.ToLower(k)
	switch {
	case strings.HasPrefix(lower, "https://"):
		k = k[len("https://"):]
	case strings.HasPrefix(lower, "http://"):
		k = k[len("http://"):]
	}
	k = strings.TrimRight(k, "/")
	if k == "" || strings.Contains(k, "/") {
		return "", false
	}
	return strings.ToLower(k), true
}

// AllowedIn reports whether the Secret, living in secretNamespace, may be used by a definition of
// cdNamespace: always for its own namespace, otherwise only when the annotation lists cdNamespace.
func AllowedIn(secretNamespace, cdNamespace string, annotations map[string]string) bool {
	if secretNamespace == cdNamespace {
		return true
	}
	for _, ns := range strings.Split(annotations[AllowedNamespacesAnnotation], ",") {
		if ns = strings.TrimSpace(ns); ns != "" && ns == cdNamespace {
			return true
		}
	}
	return false
}

// Resolve reads the pull Secret and returns the credential for chartURL's registry host.
func Resolve(ctx context.Context, dyn dynamic.Interface, ref Ref, cdNamespace, chartURL string, insecureSkipVerifyTLS bool) (Credential, error) {
	host, err := RegistryHost(chartURL)
	if err != nil {
		return Credential{}, err
	}
	if insecureSkipVerifyTLS {
		return Credential{}, errors.New("a pull secret is never sent to an endpoint whose TLS is not verified: spec.chart.insecureSkipVerifyTLS must be false")
	}
	if ref.Name == "" || ref.Namespace == "" {
		return Credential{}, errors.New("pullSecretRef needs a name and a namespace")
	}
	// Before the read: see reference.go. The annotation then opens no other namespace.
	if r := PullSecretNamespace(ref.Namespace, cdNamespace).IfOn(); r != nil {
		return Credential{}, r
	}

	u, err := dyn.Resource(secretGVR).Namespace(ref.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	if err != nil {
		return Credential{}, fmt.Errorf("reading pull secret %s/%s: %w", ref.Namespace, ref.Name, err)
	}
	sec := &corev1.Secret{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, sec); err != nil {
		return Credential{}, fmt.Errorf("decoding pull secret %s/%s", ref.Namespace, ref.Name)
	}
	if !AllowedIn(ref.Namespace, cdNamespace, sec.Annotations) {
		return Credential{}, fmt.Errorf("pull secret %s/%s is in another namespace than the CompositionDefinition (%s) and does not list it in the annotation %s",
			ref.Namespace, ref.Name, cdNamespace, AllowedNamespacesAnnotation)
	}
	return FromSecret(sec, host)
}

// FromSecret picks the credential for host out of a pull Secret.
func FromSecret(sec *corev1.Secret, host string) (Credential, error) {
	where := sec.Namespace + "/" + sec.Name
	if string(sec.Type) != SecretType {
		return Credential{}, fmt.Errorf("pull secret %s has type %q, want %q", where, sec.Type, SecretType)
	}
	raw, ok := sec.Data[corev1.DockerConfigJsonKey]
	if !ok {
		return Credential{}, fmt.Errorf("pull secret %s has no %s key", where, corev1.DockerConfigJsonKey)
	}
	var cfg struct {
		Auths map[string]map[string]any `json:"auths"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		// json's own message can quote input, so it is not forwarded.
		return Credential{}, fmt.Errorf("pull secret %s: %s is not valid dockerconfigjson", where, corev1.DockerConfigJsonKey)
	}

	keys := make([]string, 0, len(cfg.Auths))
	var matched []string
	for k := range cfg.Auths {
		keys = append(keys, k)
		if h, ok := NormalizeKey(k); ok && h == host {
			matched = append(matched, k)
		}
	}
	sort.Strings(keys)
	sort.Strings(matched)

	switch len(matched) {
	case 0:
		quoted := make([]string, len(keys))
		for i, k := range keys {
			quoted[i] = fmt.Sprintf("%q", k)
		}
		list := strings.Join(quoted, ", ")
		if list == "" {
			list = "none"
		}
		return Credential{}, fmt.Errorf("no auth for registry %q in pull secret %s (auths keys present: %s; a key with a path is not matched)", host, where, list)
	case 1:
	default:
		return Credential{}, fmt.Errorf("pull secret %s has %d auths keys for registry %q (%s); keep one", where, len(matched), host, quotedJoin(matched))
	}
	return entryCredential(cfg.Auths[matched[0]], host, where)
}

func quotedJoin(ss []string) string {
	q := make([]string, len(ss))
	for i, s := range ss {
		q[i] = fmt.Sprintf("%q", s)
	}
	return strings.Join(q, ", ")
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

// entryCredential maps one auths entry. Shapes: auth (base64 user:password), username + password,
// identitytoken / registrytoken (refused: ErrTokenShape). It reports field NAMES, never values.
func entryCredential(e map[string]any, host, where string) (Credential, error) {
	var user, pass string
	if a := str(e, "auth"); a != "" {
		dec, err := base64.StdEncoding.DecodeString(a)
		if err != nil {
			return Credential{}, fmt.Errorf("pull secret %s, registry %q: field auth is not valid base64", where, host)
		}
		u, p, found := strings.Cut(string(dec), ":")
		if !found || u == "" {
			return Credential{}, fmt.Errorf("pull secret %s, registry %q: field auth does not decode to user:password", where, host)
		}
		user, pass = u, p
	}
	if eu, ep := str(e, "username"), str(e, "password"); eu != "" || ep != "" {
		if eu == "" || ep == "" {
			return Credential{}, fmt.Errorf("pull secret %s, registry %q: fields username and password must be set together", where, host)
		}
		if user != "" && (user != eu || pass != ep) {
			return Credential{}, fmt.Errorf("pull secret %s, registry %q: fields auth and username/password disagree", where, host)
		}
		user, pass = eu, ep
	}
	if user != "" && pass != "" {
		return Credential{Username: user, Password: pass}, nil
	}
	if user != "" {
		return Credential{}, fmt.Errorf("pull secret %s, registry %q: field auth carries no password", where, host)
	}

	var tokens []string
	for _, f := range []string{"identitytoken", "registrytoken"} {
		if str(e, f) != "" {
			tokens = append(tokens, f)
		}
	}
	if len(tokens) > 0 {
		return Credential{}, fmt.Errorf("pull secret %s, registry %q: field %s present: %w", where, host, strings.Join(tokens, ", "), ErrTokenShape)
	}

	names := make([]string, 0, len(e))
	for k := range e {
		names = append(names, k)
	}
	sort.Strings(names)
	return Credential{}, fmt.Errorf("pull secret %s, registry %q: the entry has an unsupported shape (fields present: %s; want auth, or username and password)", where, host, quotedJoin(names))
}

// OnlyHost returns a dockerconfigjson document holding ONLY the auths entry that serves host, for a
// copy that leaves this cluster: the Secret's other registries' credentials stay where they are.
// The entry is validated first, with FromSecret, so what is projected is what a pull would use.
func OnlyHost(sec *corev1.Secret, host string) ([]byte, error) {
	if _, err := FromSecret(sec, host); err != nil {
		return nil, err
	}
	var cfg struct {
		Auths map[string]json.RawMessage `json:"auths"`
	}
	if err := json.Unmarshal(sec.Data[corev1.DockerConfigJsonKey], &cfg); err != nil {
		return nil, fmt.Errorf("pull secret %s/%s: %s is not valid dockerconfigjson", sec.Namespace, sec.Name, corev1.DockerConfigJsonKey)
	}
	for k, raw := range cfg.Auths {
		if h, ok := NormalizeKey(k); ok && h == host {
			return json.Marshal(map[string]any{"auths": map[string]json.RawMessage{k: raw}})
		}
	}
	return nil, fmt.Errorf("no auth for registry %q in pull secret %s/%s", host, sec.Namespace, sec.Name)
}
