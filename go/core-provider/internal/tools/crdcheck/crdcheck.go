// Package crdcheck is the offline `crdcheck` subcommand of the core-provider binary: it generates a
// chart's composition CRD and validates it exactly as the CompositionDefinition controller does, with
// no cluster, no kubeconfig and no controller manager.
//
// Fidelity. The chart is read through the controller's own readers (chartfs, chart.SpecSchema), the
// GVK comes from chartfs.GroupVersionKind, and the CRD from crdutils.GeneratedFromChart, the same
// function the controller calls at every site that generates a CRD. crdgen validates its output with
// the apiserver's own CRD validation, CEL cost estimate included, so an error here is the error the
// definition would report as Synced=False on a cluster.
//
// A chart is untrusted data: it is only ever read (files, archive entries); nothing in it is run.
package crdcheck

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/chart"
	"github.com/krateo-platformops/core-provider/internal/tools/chart/chartfs"
	crdutils "github.com/krateo-platformops/core-provider/internal/tools/crd/generation"
	"github.com/krateo-platformops/plumbing/helm/getter"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Exit codes.
const (
	ExitOK      = 0 // the CRD was generated and passed the in-process validation
	ExitInvalid = 1 // generation or validation failed
	ExitUsage   = 2 // usage or input error: chart unreadable, no values.schema.json, fetch failure
)

// Name is the subcommand's name on the command line.
const Name = "crdcheck"

// maxChartBytes bounds a downloaded archive read into memory.
const maxChartBytes = 64 << 20

// Warning is one crdgen warning.
type Warning struct {
	Path    string `json:"path"`
	Kind    string `json:"kind"`
	Message string `json:"message"`
}

// Rule is one x-kubernetes-validations rule of the generated CRD.
type Rule struct {
	Path    string `json:"path"`
	Rule    string `json:"rule"`
	Message string `json:"message,omitempty"`
}

// DefinitionResult says whether a --definition was applied and how many statusDataTemplate entries were
// injected into the CRD. Always present: {"applied": false, "statusFields": 0} without --definition.
type DefinitionResult struct {
	Applied      bool `json:"applied"`
	StatusFields int  `json:"statusFields"`
}

// Options are the inputs of a check.
type Options struct {
	Chart               string // directory, .tgz, oci:// or https:// reference
	Version             string // chart version for a remote reference
	Definition          string // optional CompositionDefinition YAML file (local)
	CoreProviderVersion string // the running binary's build version
}

// GVK is the group, version and kind derived from the chart.
type GVK struct {
	Group   string `json:"group"`
	Version string `json:"version"`
	Kind    string `json:"kind"`
}

// Result is what a run reports; --output json prints it as the one object on stdout.
type Result struct {
	CoreProviderVersion string           `json:"coreProviderVersion"`
	CRD                 string           `json:"crd"`
	GVK                 GVK              `json:"gvk"`
	Definition          DefinitionResult `json:"definition"`
	Warnings            []Warning        `json:"warnings"`
	// SchemaDefaults is status.schemaDefaults as the controller would publish it for this chart, from the
	// same function (crdutils.SchemaDefaultsReport / SchemaDefaultsStatusOf), but the FULL list: not cut
	// at 10, so dropped is 0. Always present: {"differ": [], "dropped": 0} when the schema's defaults and
	// values.yaml agree (the status omits the field then) and when the check failed before the lists
	// existed. Informational: it never changes the exit code.
	SchemaDefaults *v1alpha1.SchemaDefaultsStatus `json:"schemaDefaults"`
	Rules          []Rule                         `json:"rules"`
	Error          string                         `json:"error,omitempty"`
	ExitCode       int                            `json:"-"`
}

// Main runs the subcommand with args (everything after "crdcheck") and returns the process exit code.
func Main(args []string, stdout, stderr io.Writer, coreProviderVersion string) int {
	fl := flag.NewFlagSet("manager "+Name, flag.ContinueOnError)
	fl.SetOutput(stderr)
	chartRef := fl.String("chart", "", "the chart: a directory, a .tgz file, or an oci:// or https:// reference (required)")
	version := fl.String("version", "", "the chart version, for an oci:// or https:// reference that needs one")
	definition := fl.String("definition", "", "a CompositionDefinition YAML file (local): its spec.statusDataTemplate is injected into the CRD as the controller does, and the final CRD is validated")
	output := fl.String("output", "text", "output format: text or json")
	fl.Usage = func() {
		fmt.Fprintf(stderr, `Usage: manager %s --chart <dir | .tgz | oci://... | https://...> [--version <v>] [--output text|json] [--definition <file>]

Generates the chart's composition CRD and validates it exactly as the CompositionDefinition controller
does (the same code path, including the apiserver's own CRD validation and its CEL cost estimate), with
no cluster and no kubeconfig. Run it with the core-provider version your installer pins.

Exit codes: 0 generated and valid; 1 generation or validation failed; 2 usage or input error.

Remote charts are fetched anonymously: credentials are not supported. The chart is only read, never run.
Without --definition the CRD has no statusDataTemplate fields; with it they are injected and cost-checked. The
definition must name this chart (name and version), or the run is a usage error. In a container the files
must be readable by UID 65532.

`, Name)
		fl.PrintDefaults()
	}
	if err := fl.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if fl.NArg() > 0 || *chartRef == "" || (*output != "text" && *output != "json") {
		if fl.NArg() > 0 {
			fmt.Fprintf(stderr, "unexpected argument %q\n", fl.Arg(0))
		} else if *chartRef == "" {
			fmt.Fprintln(stderr, "--chart is required")
		} else {
			fmt.Fprintf(stderr, "--output must be text or json, got %q\n", *output)
		}
		fl.Usage()
		return ExitUsage
	}

	res, _ := CheckCRDWith(context.Background(), Options{Chart: *chartRef, Version: *version, Definition: *definition, CoreProviderVersion: coreProviderVersion})
	if *output == "json" {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
	} else {
		writeText(stdout, res)
	}
	return res.ExitCode
}

// Check generates and validates the chart's CRD.
func Check(ctx context.Context, chartRef, version string) Result {
	res, _ := CheckCRD(ctx, chartRef, version)
	return res
}

// CheckCRD is Check that also returns the generated CRD (nil when the check failed).
func CheckCRD(ctx context.Context, chartRef, version string) (Result, *apiextensionsv1.CustomResourceDefinition) {
	return CheckCRDWith(ctx, Options{Chart: chartRef, Version: version})
}

// CheckCRDWith is CheckCRD with every option.
func CheckCRDWith(ctx context.Context, o Options) (Result, *apiextensionsv1.CustomResourceDefinition) {
	res := Result{CoreProviderVersion: o.CoreProviderVersion, Warnings: []Warning{}, Rules: []Rule{},
		SchemaDefaults: &v1alpha1.SchemaDefaultsStatus{Differ: []v1alpha1.SchemaDefaultDifference{}}}
	fail := func(code int, err error) (Result, *apiextensionsv1.CustomResourceDefinition) {
		res.ExitCode, res.Error = code, err.Error()
		return res, nil
	}

	// The definition is read first: an unreadable or wrong-kind file is an input error whatever the chart.
	var cd *v1alpha1.CompositionDefinition
	if o.Definition != "" {
		var err error
		if cd, err = ReadDefinition(o.Definition); err != nil {
			return fail(ExitUsage, err)
		}
	}

	pkg, err := Open(ctx, o.Chart, o.Version)
	if err != nil {
		return fail(ExitUsage, fmt.Errorf("reading chart: %w", err))
	}
	gvk, err := chartfs.GroupVersionKind(pkg)
	if err != nil {
		return fail(ExitUsage, fmt.Errorf("deriving GVK from chart: %w", err))
	}
	res.GVK = GVK{Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind}
	if cd != nil {
		if err := VerifyDefinitionMatchesChart(cd, pkg); err != nil {
			return fail(ExitUsage, err)
		}
	}

	// The controller's own read of the spec schema. Never inferred here: a chart with no authored
	// values.schema.json is refused by the controller (ValuesSchemaMissing), so it is an input error.
	spec, err := chart.SpecSchema(pkg.FS(), pkg.RootDir(), false)
	if err != nil {
		return fail(ExitUsage, fmt.Errorf("getting spec schema: %w", err))
	}

	g, invalid, err := Generate(spec, gvk)
	if err != nil {
		return fail(ExitInvalid, err)
	}
	// The controller's own list (the one status.schemaDefaults is cut from), whole.
	diffs := crdutils.SchemaDefaultsReport(spec, invalid)
	res.SchemaDefaults = crdutils.SchemaDefaultsStatusOf(diffs, len(diffs))
	for _, w := range g.Warnings {
		res.Warnings = append(res.Warnings, Warning{Path: w.Path, Kind: string(w.Kind), Message: w.Message})
	}
	if cd != nil {
		// The controller's own step (crdutils.ApplyDeclaredStatusFields), then the apiserver's validation
		// of the FINAL CRD: a CEL rule in a statusDataTemplate schema counts toward the CRD's cost, and
		// crdgen validated the CRD before these fields existed.
		fields := InjectedStatusFields(cd)
		if err := ApplyStatus(g.CRD, fields); err != nil {
			return fail(ExitInvalid, err)
		}
		res.Definition = DefinitionResult{Applied: true, StatusFields: len(fields)}
		if err := ValidateFinal(g.CRD); err != nil {
			return fail(ExitInvalid, err)
		}
	}
	res.Rules = rules(g.CRD)
	res.CRD = g.CRD.Name
	return res, g.CRD
}

// InjectedStatusFields is the controller's reading of a definition's statusDataTemplate.
var InjectedStatusFields = crdutils.StatusFieldsFromSpec

// ApplyStatus is the controller's step that adds the declared status fields to a generated CRD.
var ApplyStatus = crdutils.ApplyDeclaredStatusFields

// Generate is the controller's chart-to-CRD function (crdutils.GeneratedFromChart). Named here so a
// test can pin that crdcheck goes through it.
var Generate = crdutils.GeneratedFromChart

// Open reads a chart from a directory, a .tgz file or an oci:// / https:// reference, into the
// ChartFS the controller reads charts through.
func Open(ctx context.Context, ref, version string) (*chartfs.ChartFS, error) {
	if strings.HasPrefix(ref, "oci://") || strings.HasPrefix(ref, "https://") || strings.HasPrefix(ref, "http://") {
		got, err := getter.GetResolved(ctx, ref, getter.WithVersion(version))
		if err != nil {
			return nil, fmt.Errorf("fetching %s: %w", ref, err)
		}
		return chartfs.FromReader(io.LimitReader(got.Reader, maxChartBytes), ref)
	}
	st, err := os.Stat(ref)
	if err != nil {
		return nil, err
	}
	if st.IsDir() {
		abs, err := filepath.Abs(ref)
		if err != nil {
			return nil, err
		}
		return chartfs.New(os.DirFS(filepath.Dir(abs)), filepath.Base(abs), ref), nil
	}
	f, err := os.Open(ref)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return chartfs.FromReader(io.LimitReader(f, maxChartBytes), ref)
}

// rules lists every x-kubernetes-validations rule of the CRD, in a stable order.
func rules(crd *apiextensionsv1.CustomResourceDefinition) []Rule {
	out := []Rule{}
	for _, v := range crd.Spec.Versions {
		if v.Schema == nil || v.Schema.OpenAPIV3Schema == nil {
			continue
		}
		walk(v.Schema.OpenAPIV3Schema, "", &out)
	}
	return out
}

func walk(s *apiextensionsv1.JSONSchemaProps, path string, out *[]Rule) {
	for _, r := range s.XValidations {
		*out = append(*out, Rule{Path: orRoot(path), Rule: r.Rule, Message: r.Message})
	}
	keys := make([]string, 0, len(s.Properties))
	for k := range s.Properties {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		p := s.Properties[k]
		walk(&p, path+"."+k, out)
	}
	if s.Items != nil && s.Items.Schema != nil {
		walk(s.Items.Schema, path+"[*]", out)
	}
	if s.AdditionalProperties != nil && s.AdditionalProperties.Schema != nil {
		walk(s.AdditionalProperties.Schema, path+"[*]", out)
	}
}

func orRoot(p string) string {
	if p == "" {
		return "."
	}
	return p
}

func writeText(w io.Writer, r Result) {
	fmt.Fprintf(w, "core-provider: %s\n", r.CoreProviderVersion)
	fmt.Fprintf(w, "definition: applied=%t statusFields=%d\n", r.Definition.Applied, r.Definition.StatusFields)
	if r.GVK.Kind != "" {
		fmt.Fprintf(w, "GVK: %s\n", schema.GroupVersionKind{Group: r.GVK.Group, Version: r.GVK.Version, Kind: r.GVK.Kind})
	}
	if r.CRD != "" {
		fmt.Fprintf(w, "CRD: %s\n", r.CRD)
	}
	fmt.Fprintf(w, "Warnings (%d):\n", len(r.Warnings))
	for _, x := range r.Warnings {
		fmt.Fprintf(w, "  path=%q kind=%s message=%s\n", x.Path, x.Kind, x.Message)
	}
	writeSchemaDefaults(w, r.SchemaDefaults)
	fmt.Fprintf(w, "x-kubernetes-validations (%d):\n", len(r.Rules))
	for _, x := range r.Rules {
		fmt.Fprintf(w, "  path=%s rule=%s message=%q\n", x.Path, x.Rule, x.Message)
	}
	if r.Error != "" {
		fmt.Fprintf(w, "ERROR: %s\n", r.Error)
		return
	}
	fmt.Fprintln(w, "OK: the CRD was generated and passed validation")
}

// writeSchemaDefaults prints a count line per kind, then its paths; a replaced default shows both values.
// Nothing is printed when the schema's defaults and values.yaml agree. The kinds are the status's.
func writeSchemaDefaults(w io.Writer, sd *v1alpha1.SchemaDefaultsStatus) {
	if sd == nil || len(sd.Differ) == 0 {
		return
	}
	heads := []struct {
		kind v1alpha1.SchemaDefaultKind
		line string
	}{
		{v1alpha1.SchemaDefaultWithoutValuesKey, "%d schema defaults do not reach the CRD (values.yaml has no such key)"},
		{v1alpha1.SchemaDefaultValueDiffers, "%d schema defaults are replaced in the CRD by the value in values.yaml"},
		{v1alpha1.SchemaDefaultValuesInvalid, "%d values.yaml values are refused by the CRD schema, so the CRD has no default for them"},
	}
	// A path whose values.yaml value is refused also carries a valueDiffers entry (as in the status). The
	// text lists it once, under the refused heading with both values: nothing replaced the schema's default.
	refused := map[string]*apiextensionsv1.JSON{}
	for _, d := range sd.Differ {
		if d.Kind == v1alpha1.SchemaDefaultValuesInvalid {
			refused[d.Path] = nil
		}
	}
	for _, d := range sd.Differ {
		if _, ok := refused[d.Path]; ok && d.Kind == v1alpha1.SchemaDefaultValueDiffers {
			refused[d.Path] = d.Schema
		}
	}
	for _, h := range heads {
		var of []v1alpha1.SchemaDefaultDifference
		for _, d := range sd.Differ {
			if _, isRefused := refused[d.Path]; isRefused && d.Kind == v1alpha1.SchemaDefaultValueDiffers {
				continue
			}
			if d.Kind == h.kind {
				of = append(of, d)
			}
		}
		if len(of) == 0 {
			continue
		}
		fmt.Fprintf(w, h.line+":\n", len(of))
		for _, d := range of {
			switch h.kind {
			case v1alpha1.SchemaDefaultValueDiffers:
				fmt.Fprintf(w, "  %s: schema=%s values.yaml=%s\n", d.Path, rawJSON(d.Schema), rawJSON(d.Values))
			case v1alpha1.SchemaDefaultValuesInvalid:
				if sc := refused[d.Path]; sc != nil {
					fmt.Fprintf(w, "  %s: schema=%s values.yaml=%s\n", d.Path, rawJSON(sc), rawJSON(d.Values))
				} else {
					fmt.Fprintf(w, "  %s: values.yaml=%s\n", d.Path, rawJSON(d.Values))
				}
			default:
				fmt.Fprintf(w, "  %s (schema default %s)\n", d.Path, rawJSON(d.Schema))
			}
		}
	}
}

func rawJSON(j *apiextensionsv1.JSON) string {
	if j == nil {
		return ""
	}
	return string(j.Raw)
}
