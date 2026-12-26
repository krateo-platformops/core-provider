package resources

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/krateo-platformops/chart-inspector/internal/checkedcharts"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/helm/getter"
	"github.com/krateo-platformops/plumbing/http/response"
	"github.com/krateo-platformops/plumbing/kubeutil/errortext"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/util/validation"
)

// chartIdentity is what the list of checked charts is asked about.
type chartIdentity struct {
	url, repo, version string
	values             map[string]any
}

// chartAddressForTest replaces the chart's address towards the list in a test, whose charts come from a plain
// web server. Empty in the program.
var chartAddressForTest string

// publicInstallError words the error of a failed render: what happened and where. Conditions, events and logs
// of the composition's controller carry the same text, and so does this service's own log. The original stays reachable for errors.Is and errors.As.
//
// Classify on the ORIGINAL error (installFailureStatus): one of the classes is recognised by its text.
func publicInstallError(err error, reason response.StatusReason, c chartIdentity, list *checkedcharts.List) error {
	switch {
	case reason == ReasonValuesSchemaViolation:
		// The text is worded here, for a checked chart as well: the list is about the sentences its author wrote.
		return errortext.NewError(checkedcharts.SchemaRefused+". "+krateoGlobalNote, err)
	case reason == ReasonTemplateRefused:
		url, repo := c.url, c.repo
		if chartAddressForTest != "" {
			url, repo = chartAddressForTest, ""
		}
		return errortext.NewError(list.TemplateRefused(err, url, repo, c.version, c.values), err)
	case errors.Is(err, getter.ErrResponseTooLarge):
		return errortext.NewError(fmt.Sprintf("the chart is larger than the %d MiB a chart may have", getter.MaxResponseSize>>20), err)
	}
	var noKind *meta.NoKindMatchError
	if errors.As(err, &noKind) && plainName(noKind.GroupKind.Kind) && (noKind.GroupKind.Group == "" || plainName(noKind.GroupKind.Group)) {
		return errortext.NewError("the chart renders a kind this cluster does not serve: "+noKind.GroupKind.String(), err)
	}
	return errortext.With(errortext.Wrap(err, errortext.Object{}, ""), "rendering the chart")
}

// refusedValues are the fields that the chart's schema refused (#1085), for the composition's status: each cause is a JSON
// pointer into the values and the kind of fault. nil when none can be named.
//
// Nothing about `global` is in it. InjectGlobalValues replaces that key on every render, and Helm hands it on to the
// subcharts, so it is never what somebody wrote. The text says so (krateoGlobalNote).
func refusedValues(err error) *response.StatusDetails {
	var refused *helmconfig.ValuesSchemaError
	if !errors.As(err, &refused) {
		return nil
	}
	d := &response.StatusDetails{}
	for _, f := range refused.Fields {
		if !slices.Contains(strings.Split(f.Path, "/"), "global") {
			d.Causes = append(d.Causes, response.StatusCause{Type: response.CauseType(f.Fault), Field: f.Path})
		}
	}
	if len(d.Causes) == 0 {
		return nil
	}
	return d
}

// publicPullSecretError: the messages of pkg/pullsecret are written to be read (the host, the Secret's name, the
// auths keys, never a value), and they are what tells a person which of a dozen things to correct. An answer
// of the API server inside goes through the package like any other.
func publicPullSecretError(err error) error {
	if s := apierrors.APIStatus(nil); errors.As(err, &s) {
		return errortext.With(errortext.Wrap(err, errortext.Object{Kind: "Secret"}, ""), "reading the chart's pull secret")
	}
	return errortext.NewError("reading the chart's pull secret: "+err.Error(), err)
}

// plainName keeps a kind or a group that a template built from a value out of the text unless it has the form
// of a name.
func plainName(s string) bool {
	return len(s) <= validation.DNS1123SubdomainMaxLength && plainNameForm.MatchString(s)
}

var plainNameForm = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9.-]*$`)
