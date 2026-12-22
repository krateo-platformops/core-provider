//go:build envtest

package compositiondefinitions

import (
	"context"
	"strings"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const digest534 = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// spec.chart.digest is validated by the generated CRD on a real apiserver: the pattern, and the rule
// that it is valid only with an oci:// url. The controls are the accepted cases, so a refusal below
// is the rule firing and not a CRD that refuses every definition.
func TestEnvtest_534_ChartDigestAdmission(t *testing.T) {
	t.Attr("okf-feature", "chart-digest-pin")
	e := start644(t)
	mk := func(name, url, digest string) error {
		cd := &compositiondefinitionsv1alpha1.CompositionDefinition{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: self642CDNS}}
		cd.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: url, Version: "1.0.0", Digest: digest}
		return e.c.cl.Create(context.Background(), cd)
	}
	if err := mk("ok-oci", "oci://registry.example.com/charts/pinned", digest534); err != nil {
		t.Fatalf("control: an oci:// url with a well-formed digest was refused: %v", err)
	}
	if err := mk("no-digest-https", "https://example.com/pinned-1.0.0.tgz", ""); err != nil {
		t.Fatalf("control: a non-OCI url without a digest was refused: %v", err)
	}
	for name, c := range map[string]struct{ url, digest, want string }{
		"https-with-digest": {"https://example.com/pinned-1.0.0.tgz", digest534, "valid only with an oci:// url"},
		"short":             {"oci://registry.example.com/charts/pinned", "sha256:abc", "sha256:[a-f0-9]{64}"},
		"uppercase":         {"oci://registry.example.com/charts/pinned", "sha256:" + strings.Repeat("A", 64), "sha256:[a-f0-9]{64}"},
		"other-algorithm":   {"oci://registry.example.com/charts/pinned", "sha512:" + strings.Repeat("a", 64), "sha256:[a-f0-9]{64}"},
	} {
		err := mk(name, c.url, c.digest)
		if err == nil {
			t.Errorf("%s: accepted, want refused", name)
		} else if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: refused with %q, want a message containing %q", name, err, c.want)
		}
	}
}
