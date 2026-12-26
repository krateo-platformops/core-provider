package resources

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"syscall"
	"testing"

	"github.com/krateo-platformops/chart-inspector/internal/checkedcharts"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/helm/getter"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Each class of a failed render, as others read it: exactly this text, never the planted value, and the original
// error still in the chain.
func TestPublicInstallErrorPerClass(t *testing.T) {
	const planted, chart = "PLANTED-value-7Q", "oci://ghcr.io/example/charts/web"
	list, errs := checkedcharts.Parse([]string{chart + " >=1.0.0 <=9.0.0"})
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	refused := func(s string) error {
		return fmt.Errorf("install failed: %w: %w", helmconfig.ErrTemplateExecution, errors.New("execution error at (web/templates/cm.yaml:3:4): "+s))
	}
	noKind := func(kind string) error {
		return fmt.Errorf("install failed: %w", &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "example.io", Kind: kind}, SearchedVersions: []string{"v1"}})
	}
	fetching := func(err error) error {
		return fmt.Errorf("fetching %s: %w", planted, &url.Error{Op: "Get", URL: "https://" + planted, Err: err})
	}
	for _, tc := range []struct {
		name, version string
		err           error
		want          string // the whole text; a trailing … means: begins with
	}{
		{"schema", "1.0.0", fmt.Errorf("install failed: %w: '%s' does not match", helmconfig.ErrValuesSchema, planted), checkedcharts.SchemaRefused + ". " + krateoGlobalNote},
		{"sentence, listed", "1.0.0", refused("choose a size"), "The blueprint refused these values: choose a size (web/templates/cm.yaml:3)"},
		{"sentence, not listed", "0.9.0", refused(planted), "The blueprint refused these values, in web/templates/cm.yaml:3; its own text is not shown here"},
		{"too large", "1.0.0", fmt.Errorf("fetching %s: %w", planted, getter.ErrResponseTooLarge), fmt.Sprintf("the chart is larger than the %d MiB a chart may have", getter.MaxResponseSize>>20)},
		{"kind not served", "1.0.0", noKind("Widget"), "the chart renders a kind this cluster does not serve: Widget.example.io"},
		{"kind that is no name", "1.0.0", noKind(planted + " {{ x }}"), "rendering the chart…"},
		// What a dashboard counts by has to stay apart: a chart that did not come in time, and a server that is not there.
		{"in no time", "1.0.0", fetching(context.DeadlineExceeded), "rendering the chart: deadline exceeded"},
		{"nobody answers", "1.0.0", fetching(syscall.ECONNREFUSED), "rendering the chart: connection refused"},
		{"no such host", "1.0.0", fetching(&net.DNSError{Err: "no such host", Name: planted, IsNotFound: true}), "rendering the chart: DNS lookup failed"},
		{"anything else", "1.0.0", errors.New("no idea: " + planted), "rendering the chart…"},
	} {
		_, reason := installFailureStatus(tc.err)
		got := publicInstallError(tc.err, reason, chartIdentity{url: chart, version: tc.version}, list)
		if want, prefix := strings.CutSuffix(tc.want, "…"); got.Error() != want && (!prefix || !strings.HasPrefix(got.Error(), want)) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
		if strings.Contains(fmt.Sprintf("%v %+v", got, got), "PLANTED") {
			t.Errorf("%s: the text repeats the value: %v", tc.name, got)
		}
		if !errors.Is(got, errors.Unwrap(tc.err)) && errors.Unwrap(tc.err) != nil {
			t.Errorf("%s: the original is not in the chain", tc.name)
		}
	}
}

// The messages about a pull secret are kept, because they say what to correct; an answer of the API server is not.
func TestPublicPullSecretError(t *testing.T) {
	own := errors.New(`no auth for registry "ghcr.io" in pull secret ns/s (auths keys present: "docker.io")`)
	if got := publicPullSecretError(own); got.Error() != "reading the chart's pull secret: "+own.Error() || !errors.Is(got, own) {
		t.Errorf("%v", got)
	}
	api := fmt.Errorf("reading pull secret ns/s: %w", &apierrors.StatusError{ErrStatus: metav1.Status{Status: "Failure", Code: 403, Reason: metav1.StatusReasonForbidden, Message: "PLANTED"}})
	got := publicPullSecretError(api)
	if strings.Contains(got.Error(), "PLANTED") || !strings.HasPrefix(got.Error(), "reading the chart's pull secret") || !apierrors.IsForbidden(got) {
		t.Errorf("%v", got)
	}
}
