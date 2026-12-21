package crdcheck

import (
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/chart"
	"github.com/krateo-platformops/core-provider/internal/tools/chart/chartfs"
	"github.com/krateo-platformops/core-provider/internal/tools/chart/chartmeta"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextinstall "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/install"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"
)

const maxDefinitionBytes = 4 << 20

// ReadDefinition reads a CompositionDefinition from a local YAML file. A file that does not parse, or is
// not a core.krateo.io/v1alpha1 CompositionDefinition, is an input error.
func ReadDefinition(file string) (*v1alpha1.CompositionDefinition, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, fmt.Errorf("reading --definition: %w", err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxDefinitionBytes))
	if err != nil {
		return nil, fmt.Errorf("reading --definition: %w", err)
	}
	var meta struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
	}
	if err := yaml.Unmarshal(b, &meta); err != nil {
		return nil, fmt.Errorf("--definition %s does not parse: %w", file, err)
	}
	if meta.APIVersion != v1alpha1.SchemeGroupVersion.String() || meta.Kind != v1alpha1.CompositionDefinitionKind {
		return nil, fmt.Errorf("--definition %s is not a CompositionDefinition (want apiVersion %s kind %s, got apiVersion %q kind %q)",
			file, v1alpha1.SchemeGroupVersion, v1alpha1.CompositionDefinitionKind, meta.APIVersion, meta.Kind)
	}
	var cd v1alpha1.CompositionDefinition
	if err := yaml.UnmarshalStrict(b, &cd); err != nil {
		return nil, fmt.Errorf("--definition %s does not parse as a CompositionDefinition: %w", file, err)
	}
	return &cd, nil
}

// VerifyDefinitionMatchesChart refuses a --definition that does not name the chart it is checked with:
// a CRD built from one chart's schema and another definition's statusDataTemplate answers nothing.
// It never passes silently: a name or version that cannot be determined is an error too.
func VerifyDefinitionMatchesChart(cd *v1alpha1.CompositionDefinition, pkg *chartfs.ChartFS) error {
	ci := cd.Spec.Chart
	if ci == nil {
		return fmt.Errorf("cannot verify --definition matches --chart: the definition has no spec.chart")
	}
	name, version, err := chartYAMLNameVersion(pkg)
	if err != nil {
		return fmt.Errorf("cannot verify --definition matches --chart: %w", err)
	}

	if ci.Version == "" {
		return fmt.Errorf("cannot verify --definition matches --chart: spec.chart.version is empty, so the controller resolves the version from the registry (chart is %s %s)", name, version)
	}
	if !chart.SameChartVersion(ci.Version, version) {
		return fmt.Errorf("--definition does not match --chart: spec.chart.version is %q, the chart's Chart.yaml version is %q", ci.Version, version)
	}

	want, err := ChartNameOf(ci)
	if err != nil {
		return fmt.Errorf("cannot verify --definition matches --chart: %w", err)
	}
	if want != name {
		return fmt.Errorf("--definition does not match --chart: spec.chart names chart %q, the chart's Chart.yaml name is %q", want, name)
	}
	return nil
}

// ChartNameOf is the chart name a spec.chart refers to, derived the way the chart getter resolves it:
// spec.chart.repo is the chart's name in a helm repository index and the repository path under an oci://
// url; otherwise an oci:// url ends in the chart's name, and a .tgz url is <name>-<version>.tgz.
// Anything else (a helm repository url without repo) has no name to read and is an error.
func ChartNameOf(ci *v1alpha1.ChartInfo) (string, error) {
	last := func(s string) string { return path.Base(strings.TrimRight(s, "/")) }
	if ci.Repo != "" {
		return last(ci.Repo), nil
	}
	u := ci.Url
	switch {
	case strings.HasPrefix(u, "oci://"):
		ref := strings.TrimPrefix(u, "oci://")
		if i := strings.Index(ref, "@"); i >= 0 {
			ref = ref[:i]
		}
		n := last(ref)
		if i := strings.Index(n, ":"); i >= 0 {
			n = n[:i]
		}
		if n == "" || n == "." {
			return "", fmt.Errorf("no chart name in spec.chart.url %q", u)
		}
		return n, nil
	case strings.HasSuffix(u, ".tgz"):
		base := strings.TrimSuffix(last(u), ".tgz")
		if ci.Version != "" && strings.HasSuffix(base, "-"+ci.Version) {
			return strings.TrimSuffix(base, "-"+ci.Version), nil
		}
		return "", fmt.Errorf("spec.chart.url %q is not <name>-<spec.chart.version>.tgz, so it names no chart", u)
	}
	return "", fmt.Errorf("spec.chart.url %q is a repository URL with no spec.chart.repo, so it names no chart", u)
}

func chartYAMLNameVersion(pkg *chartfs.ChartFS) (name, version string, err error) {
	f, err := pkg.Open(pkg.RootDir() + "/Chart.yaml")
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		return "", "", err
	}
	res := map[string]any{}
	if err := yaml.Unmarshal(b, &res); err != nil {
		return "", "", err
	}
	if name, err = chartmeta.StringField(res, "name", "Chart.yaml"); err != nil {
		return "", "", err
	}
	if version, err = chartmeta.StringField(res, "version", "Chart.yaml"); err != nil {
		return "", "", err
	}
	return name, version, nil
}

// ValidateFinal runs the CRD, status fields included, through the apiserver's own CRD validation (the
// check crdgen runs on its output and the apiserver runs on every CRD write), CEL cost estimate included.
func ValidateFinal(crd *apiextensionsv1.CustomResourceDefinition) error {
	scheme := runtime.NewScheme()
	apiextinstall.Install(scheme)
	var internal apiextensions.CustomResourceDefinition
	if err := scheme.Convert(crd, &internal, nil); err != nil {
		return fmt.Errorf("v1 -> internal conversion: %w", err)
	}
	for _, v := range internal.Spec.Versions {
		if v.Storage {
			internal.Status.StoredVersions = []string{v.Name}
		}
	}
	errs := validation.ValidateCustomResourceDefinition(context.TODO(), &internal)
	if len(errs) == 0 {
		return nil
	}
	msgs := make([]string, 0, len(errs))
	for _, e := range errs {
		msgs = append(msgs, e.Error())
	}
	return fmt.Errorf("the CRD with the definition's statusDataTemplate fields failed the apiserver's own validation: %d error(s): %s", len(errs), strings.Join(msgs, "; "))
}
