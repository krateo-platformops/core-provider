package pullsecret

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync/atomic"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
)

// Which Secrets a CompositionDefinition and a KubernetesTarget may name. Two rules, each with its own setting:
//
//   - NamespaceRule: the Secret is in the namespace of the object that names it. No annotation is read for it.
//   - ServerRule: a credential goes only to the server its Secret names, over a verified connection.
//
// They do not depend on each other. A reference that breaks both is refused by NamespaceRule, without a read of the
// Secret. This file holds the rules; every reader of such a Secret asks them.

// Mode is what is done with a reference that a rule refuses.
type Mode string

const (
	// ModeOff: the rule is not applied.
	ModeOff Mode = "off"
	// ModeReport: the rule is not applied, and core-provider says which references ModeOn would refuse.
	ModeReport Mode = "report"
	// ModeOn: a reference the rule refuses is not used.
	ModeOn Mode = "on"
)

// ParseMode reads a setting. Empty is off; anything else unknown is an error, so that a typing mistake
// stops the program instead of leaving the rule off.
func ParseMode(s string) (Mode, error) {
	switch m := Mode(s); m {
	case "":
		return ModeOff, nil
	case ModeOff, ModeReport, ModeOn:
		return m, nil
	}
	return "", fmt.Errorf("%q is not one of %s, %s, %s", s, ModeOff, ModeReport, ModeOn)
}

// Rule is one of the two rules, with the mode it has in this process. The mode is process-wide, not a parameter of
// every reader, so that no path to a Secret can forget to pass it.
type Rule struct {
	// Setting is the chart value, and Env the variable that the chart sets from it in core-provider,
	// chart-inspector and every composition controller.
	Setting, Env string
	mode         atomic.Value
}

var (
	// NamespaceRule: a Secret is used only in the namespace of the object that names it.
	NamespaceRule = &Rule{Setting: "secretReferences.namespace", Env: "SECRET_REFERENCES_NAMESPACE"}
	// ServerRule: a credential is sent only to the server its Secret names.
	ServerRule = &Rule{Setting: "secretReferences.server", Env: "SECRET_REFERENCES_SERVER"}
)

// Rules are both, in the order in which they are asked.
func Rules() []*Rule { return []*Rule{NamespaceRule, ServerRule} }

// Configure sets both rules from the environment. main calls it once, before anything reads a Secret. An unknown
// value is an error that names the variable, and main stops.
func Configure(getenv func(string) string) error {
	for _, r := range Rules() {
		m, err := ParseMode(getenv(r.Env))
		if err != nil {
			return fmt.Errorf("invalid %s: %w", r.Env, err)
		}
		r.Set(m)
	}
	return nil
}

// Set sets the mode of the rule in this process.
func (r *Rule) Set(m Mode) { r.mode.Store(m) }

// Mode is the mode of the rule in this process: off until Set.
func (r *Rule) Mode() Mode {
	if m, ok := r.mode.Load().(Mode); ok {
		return m
	}
	return ModeOff
}

// On reports whether a reference that the rule refuses must not be used.
func (r *Rule) On() bool { return r.Mode() == ModeOn }

// Reporting reports whether core-provider says what the rule would refuse.
func (r *Rule) Reporting() bool { return r.Mode() == ModeReport }

const (
	// ChartRegistryAnnotation on a Secret named by passwordRef is the registry the password is for: the exact
	// host[:port] of the chart url, no wildcard.
	ChartRegistryAnnotation = "core.krateo.io/chart-registry"
	// AuthnHostAnnotation on a KubernetesTarget's kubeconfig Secret is the host[:port] of the authn that
	// spec.authnUrl may point at, no wildcard.
	AuthnHostAnnotation = "core.krateo.io/authn-host"
)

// The references the rules are about, as a person finds them in the object.
const (
	RefPassword   = "spec.chart.credentials.passwordRef"
	RefPullSecret = "spec.chart.credentials.pullSecretRef"
	RefKubeconfig = "spec.kubeconfigRef"
	RefAuthnURL   = "spec.authnUrl"
)

// Refusal is a reference a rule refuses. It names the reference and the conditions that do not hold, and
// never a value of the Secret, nor what its annotation says.
type Refusal struct {
	// Rule is the rule that refuses it; nil when only core-provider's verdict is known.
	Rule       *Rule
	Reference  string
	Conditions []string
	// Advice is what to use instead, when there is something.
	Advice string
}

func (r *Refusal) Error() string {
	s := r.Reference + " is refused"
	if r.Rule != nil {
		s += " by " + r.Rule.Setting
	}
	s += ": " + strings.Join(r.Conditions, "; ")
	if r.Advice != "" {
		s += ". " + r.Advice
	}
	return s
}

// IfOn is the refusal when its rule is on, and nil otherwise. A nil refusal stays nil.
func (r *Refusal) IfOn() *Refusal {
	if r == nil || !r.Rule.On() {
		return nil
	}
	return r
}

// AsRefusal is the Refusal in err's chain, and nil when there is none.
func AsRefusal(err error) *Refusal {
	var r *Refusal
	if errors.As(err, &r) {
		return r
	}
	return nil
}

const usePullSecret = "Prefer " + RefPullSecret + ": such a Secret names its registries itself"

// PasswordNamespace is NamespaceRule for passwordRef.
func PasswordNamespace(secretNamespace, definitionNamespace string) *Refusal {
	if secretNamespace == definitionNamespace {
		return nil
	}
	return &Refusal{Rule: NamespaceRule, Reference: RefPassword, Conditions: []string{"the Secret must be in the definition's own namespace"}}
}

func passwordServer(conditions ...string) *Refusal {
	if len(conditions) == 0 {
		return nil
	}
	return &Refusal{Rule: ServerRule, Reference: RefPassword, Conditions: conditions, Advice: usePullSecret}
}

// PasswordAddress is the part of ServerRule for passwordRef that needs no Secret: where the password would be sent. It
// is asked before the Secret is read.
func PasswordAddress(chartURL string, insecureSkipVerifyTLS bool) *Refusal {
	var c []string
	if _, err := RegistryHost(chartURL); err != nil {
		c = append(c, "spec.chart.url must start with oci:// or https:// and name a host")
	}
	if insecureSkipVerifyTLS {
		c = append(c, "spec.chart.insecureSkipVerifyTLS must be false")
	}
	return passwordServer(c...)
}

// PasswordRegistry is the part of ServerRule for passwordRef that the Secret answers: it names the registry the chart is on.
func PasswordRegistry(annotations map[string]string, chartURL string) *Refusal {
	host, err := RegistryHost(chartURL)
	if err != nil {
		return passwordServer("spec.chart.url must start with oci:// or https:// and name a host")
	}
	if !names(annotations, ChartRegistryAnnotation, host) {
		return passwordServer(fmt.Sprintf("the Secret's annotation %s must be the host of spec.chart.url, %q", ChartRegistryAnnotation, host))
	}
	return nil
}

// PullSecretNamespace is NamespaceRule for pullSecretRef. ServerRule has nothing to add: such a Secret names its
// registries itself, and Resolve asks for the rest in every mode.
func PullSecretNamespace(secretNamespace, definitionNamespace string) *Refusal {
	if secretNamespace == definitionNamespace {
		return nil
	}
	return &Refusal{Rule: NamespaceRule, Reference: RefPullSecret, Conditions: []string{"the Secret must be in the definition's own namespace"}}
}

// KubeconfigNamespace is NamespaceRule for kubeconfigRef. The kubeconfig holds its server itself.
func KubeconfigNamespace(secretNamespace, targetNamespace string) *Refusal {
	if secretNamespace == targetNamespace {
		return nil
	}
	return &Refusal{Rule: NamespaceRule, Reference: RefKubeconfig, Conditions: []string{"the Secret must be in the target's namespace"}}
}

// AuthnURL is ServerRule for authnUrl. annotations are the kubeconfig Secret's. An empty url is never refused.
func AuthnURL(authnURL string, annotations map[string]string) *Refusal {
	if authnURL == "" {
		return nil
	}
	u, err := url.Parse(authnURL)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" {
		return &Refusal{Rule: ServerRule, Reference: RefAuthnURL, Conditions: []string{"it must start with https:// and name a host"}}
	}
	if host := strings.ToLower(u.Host); !names(annotations, AuthnHostAnnotation, host) {
		return &Refusal{Rule: ServerRule, Reference: RefAuthnURL, Conditions: []string{
			fmt.Sprintf("the annotation %s of the Secret in %s must be its host, %q", AuthnHostAnnotation, RefKubeconfig, host)}}
	}
	return nil
}

// names reports whether the annotation is exactly host. An absent or empty one names nothing.
func names(annotations map[string]string, key, host string) bool {
	v := strings.ToLower(strings.TrimSpace(annotations[key]))
	return v != "" && v == host
}

// PasswordUse is a passwordRef together with what its password is for.
type PasswordUse struct {
	Ref                   Ref
	Key                   string
	DefinitionNamespace   string
	ChartURL              string
	InsecureSkipVerifyTLS bool
}

// Password reads the password of a passwordRef under both rules. plain is the caller's read without a rule; it is what
// answers while ServerRule is not on.
//
// A Secret of another namespace is refused before the read, so whether it exists is not said. Under ServerRule the
// Secret is read once: the annotation that is judged and the password that is returned come from the same version of it.
func Password(ctx context.Context, dyn dynamic.Interface, use PasswordUse, plain func() (string, error)) (string, error) {
	ref := use.Ref
	if r := PasswordNamespace(ref.Namespace, use.DefinitionNamespace).IfOn(); r != nil {
		return "", r
	}
	if !ServerRule.On() {
		return plain()
	}
	if r := PasswordAddress(use.ChartURL, use.InsecureSkipVerifyTLS); r != nil {
		return "", r
	}
	u, err := dyn.Resource(secretGVR).Namespace(ref.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("reading Secret %s/%s: %w", ref.Namespace, ref.Name, err)
	}
	if r := PasswordRegistry(u.GetAnnotations(), use.ChartURL); r != nil {
		return "", r
	}
	sec := &corev1.Secret{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, sec); err != nil {
		return "", fmt.Errorf("decoding Secret %s/%s", ref.Namespace, ref.Name)
	}
	v, ok := sec.Data[use.Key]
	if !ok {
		return "", fmt.Errorf("the Secret %s/%s has no key %q", ref.Namespace, ref.Name, use.Key)
	}
	return string(v), nil
}
