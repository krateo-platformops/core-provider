package v1alpha1

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// The portal builds its forms from the generated CRDs and shows each description as help text, so a
// description is text for the person who sets or reads the field. Notes for developers stay in the Go
// comment, below a line that holds only "---": controller-gen stops reading the description there.
//
// This test reads the CRDs as GENERATED (crds/), every field of every kind, and fails on what a
// developer note carries into them: a person, a date, an issue number, a file path, a Go tag.

// maxSpecDescription is the longest description of a spec field. A form shows it as help text.
const maxSpecDescription = 400

// longSpecDescriptions lists the spec paths allowed to be longer than maxSpecDescription, with the
// reason. It is empty on purpose: a text that needs more than 400 characters is two fields' worth.
var longSpecDescriptions = map[string]string{}

// repositoryNames are the other Krateo repositories and components that a description must not name.
// A reader of the form does not know them, and a name that is renamed leaves a wrong text behind.
// "authn" is not listed: it is also the name of a Service that a KubernetesTarget's authnUrl default
// names, which a person setting that field has to know.
var repositoryNames = []string{
	"snowplow", "plumbing", "provider-runtime", "oasgen-provider", "installer", "frontend",
	"rest-dynamic-controller", "composition-dynamic-controller", "chart-inspector", "cloud-tools",
	"krateo-platformops",
}

type descriptionRule struct {
	name string
	re   *regexp.Regexp
}

var descriptionRules = []descriptionRule{
	{"a person's name", regexp.MustCompile(`\bDiego\b`)},
	{"a date", regexp.MustCompile(`\b20[0-9]{2}-[0-9]{2}-[0-9]{2}\b`)},
	{"an issue or pull request number", regexp.MustCompile(`#[0-9]+`)},
	{"a path into docs/", regexp.MustCompile(`docs/`)},
	{"gofmt", regexp.MustCompile(`gofmt`)},
	{"a Go struct tag", regexp.MustCompile("json:\"")},
	{"controller-gen", regexp.MustCompile(`controller-gen`)},
	{"a section sign", regexp.MustCompile(`§`)},
	{"the name of another repository", regexp.MustCompile(`(?i)\b(` + strings.Join(repositoryNames, "|") + `)\b`)},
	{"a Go package name", regexp.MustCompile(`\b(rtv1|metav1|corev1|apiextensionsv1)\b`)},
}

// exemptDescription reports whether the description at path comes from a Kubernetes or provider-runtime
// type, not from this repository: the object's own apiVersion, kind and metadata, the conditions, the
// container resources (a Kubernetes ResourceRequirements; the field itself is ours) and the key, name
// and namespace of a Secret reference.
func exemptDescription(path string) bool {
	switch {
	case path == "apiVersion", path == "kind", path == "metadata", strings.HasPrefix(path, "metadata."):
		return true
	case path == "status.conditions", strings.HasPrefix(path, "status.conditions"):
		return true
	case strings.HasPrefix(path, "spec.controller.resources."), strings.HasPrefix(path, "spec.controller.resources["):
		return true
	}
	for _, ref := range []string{"passwordRef", "kubeconfigRef"} {
		for _, f := range []string{"key", "name", "namespace"} {
			if strings.HasSuffix(path, "."+ref+"."+f) {
				return true
			}
		}
	}
	return false
}

// checkDescription returns what is wrong with the description at path (empty: nothing). kind is the
// object's Kind and name the JSON name of the field the description belongs to (for a list item, the
// list's).
func checkDescription(kind, path, name, desc string) []string {
	var bad []string
	isSpec := path == "spec" || strings.HasPrefix(path, "spec.")
	if strings.TrimSpace(desc) == "" {
		if isSpec {
			bad = append(bad, "a spec field has no description")
		}
		return bad
	}
	for _, r := range descriptionRules {
		if loc := r.re.FindStringIndex(desc); loc != nil {
			bad = append(bad, fmt.Sprintf("contains %s (%q)", r.name, desc[loc[0]:loc[1]]))
		}
	}
	// "ForPath is the dotted path": a text that starts with a Go name says nothing to the person who
	// fills the form. The field's name, or the Kind for the object itself, then ":" or "is"/"are".
	for _, goName := range []string{name, kind} {
		if goName == "" {
			continue
		}
		if m := regexp.MustCompile(`(?i)^` + regexp.QuoteMeta(goName) + `(:| (is|are)\b)`).FindString(desc); m != "" {
			bad = append(bad, fmt.Sprintf("begins with its Go name (%q)", m))
		}
	}
	// Any CamelCase Go identifier followed by ":" or "is": a type name leaking in from a type comment.
	if m := regexp.MustCompile(`^[A-Z][a-z0-9]+([A-Z][A-Za-z0-9]*)+(:| (is|are)\b)`).FindString(desc); m != "" {
		bad = append(bad, fmt.Sprintf("begins with a Go name (%q)", m))
	}
	if isSpec && len(desc) > maxSpecDescription {
		if _, ok := longSpecDescriptions[path]; !ok {
			bad = append(bad, fmt.Sprintf("is %d characters long, the limit for a spec description is %d", len(desc), maxSpecDescription))
		}
	}
	return bad
}

type schemaWalk struct {
	kind    string
	visited int
	spec    int
	bad     []string
	paths   map[string]string
}

func (w *schemaWalk) walk(path, name string, s apiextensionsv1.JSONSchemaProps) {
	if !exemptDescription(path) {
		w.visited++
		isSpec := path == "spec" || strings.HasPrefix(path, "spec.")
		if isSpec {
			w.spec++
		}
		for _, b := range checkDescription(w.kind, path, name, s.Description) {
			w.bad = append(w.bad, fmt.Sprintf("%s %s: %s", w.kind, path, b))
		}
		w.paths[path] = s.Description
	}
	for n, c := range s.Properties {
		p := n
		if path != "" {
			p = path + "." + n
		}
		w.walk(p, n, c)
	}
	if s.Items != nil && s.Items.Schema != nil {
		w.walk(path+"[]", name, *s.Items.Schema)
	}
	if s.AdditionalProperties != nil && s.AdditionalProperties.Schema != nil {
		w.walk(path+"{}", name, *s.AdditionalProperties.Schema)
	}
}

func TestGeneratedCRDDescriptionsAreForThePersonUsingThem(t *testing.T) {
	t.Attr("okf-feature", "chart-to-crd")
	files, err := filepath.Glob("../../../crds/*.yaml")
	if err != nil || len(files) < 3 {
		t.Fatalf("want the three generated CRDs in crds/, found %v (%v)", files, err)
	}
	sort.Strings(files)
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(raw, &crd); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if len(crd.Spec.Versions) == 0 {
			t.Fatalf("%s has no versions", f)
		}
		for _, v := range crd.Spec.Versions {
			w := &schemaWalk{kind: crd.Spec.Names.Kind, paths: map[string]string{}}
			w.walk("", "", *v.Schema.OpenAPIV3Schema)
			// The walk must reach the fields: a CRD that no longer parses into a schema would pass
			// with zero checks.
			if w.spec < 2 || w.visited < 10 {
				t.Errorf("%s %s: only %d descriptions (%d under spec) were checked; the walk does not reach the schema", f, v.Name, w.visited, w.spec)
			}
			for _, b := range w.bad {
				t.Errorf("%s %s: %s", filepath.Base(f), v.Name, b)
			}
		}
	}
}

// TestCRDDescriptionRulesFire proves each rule against a text that breaks it, and that the texts the
// rules are meant to allow pass: the walk above can only be as good as these.
func TestCRDDescriptionRulesFire(t *testing.T) {
	t.Attr("okf-feature", "chart-to-crd")
	cases := []struct {
		name, path, field, desc string
		want                    string // a part of the expected complaint; empty: no complaint
	}{
		{"person", "spec.a", "a", "Decided by Diego.", "a person's name"},
		{"date", "spec.a", "a", "Since 2026-11-11 this is refused.", "a date"},
		{"issue", "spec.a", "a", "Refused, see #393.", "issue or pull request number"},
		{"docs path", "spec.a", "a", "Read docs/design/x.md.", "docs/"},
		{"gofmt", "spec.a", "a", "gofmt rewrites it.", "gofmt"},
		{"go tag", "spec.a", "a", "rtv1.ManagedSpec `json:\",inline\"`", "struct tag"},
		{"controller-gen", "spec.a", "a", "controller-gen stops here.", "controller-gen"},
		{"section sign", "spec.a", "a", "See §5c.", "section sign"},
		{"repository", "spec.a", "a", "Resolved by snowplow.", "another repository"},
		{"repository, upper case", "spec.a", "a", "Sent to Plumbing.", "another repository"},
		{"go package", "spec.a", "a", "Same as rtv1 does.", "Go package"},
		{"field name and colon", "spec.chart.url", "url", "Url: oci or tgz full url", "Go name"},
		{"field name and is", "spec.forPath", "forPath", "ForPath is the dotted path.", "Go name"},
		{"item uses the list's name", "spec.list[]", "list", "List is what it holds.", "Go name"},
		{"kind and is", "", "", "CompositionDefinition is a definition type.", "Go name"},
		{"type name and is", "status.row", "row", "ApiRefClusterWideRow is one read.", "Go name"},
		{"missing on spec", "spec.a", "a", "", "no description"},
		{"missing on spec itself", "spec", "spec", "  ", "no description"},
		{"too long on spec", "spec.a", "a", strings.Repeat("word ", 81), "characters long"},
		{"missing on status is allowed", "status.a", "a", "", ""},
		{"long on status is allowed", "status.a", "a", strings.Repeat("word ", 90), ""},
		{"plain text", "spec.chart.url", "url", "Where to fetch the chart from. Required.", ""},
		{"a word that only contains a name", "spec.a", "a", "Install the chart; the installation's value is used.", ""},
		{"authn is a Service name, not a repository", "spec.authnUrl", "authnUrl", "Default http://authn.krateo-system.svc.cluster.local:8082.", ""},
		{"a hash sign without a number", "spec.a", "a", "Use # to comment.", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := checkDescription("CompositionDefinition", c.path, c.field, c.desc)
			if c.want == "" {
				if len(got) != 0 {
					t.Fatalf("%q must pass, got %v", c.desc, got)
				}
				return
			}
			if !strings.Contains(strings.Join(got, "; "), c.want) {
				t.Fatalf("%q must fail with %q, got %v", c.desc, c.want, got)
			}
		})
	}

	for _, p := range []string{
		"apiVersion", "kind", "metadata.name", "status.conditions", "status.conditions[].message",
		"spec.controller.resources.limits", "spec.controller.resources.claims[].name",
		"spec.chart.credentials.passwordRef.key", "spec.kubeconfigRef.namespace",
		"status.managed.versionInfo[].chart.credentials.passwordRef.name",
	} {
		if !exemptDescription(p) {
			t.Errorf("%s comes from a Kubernetes or provider-runtime type and must be exempt", p)
		}
	}
	for _, p := range []string{
		"spec", "spec.controller", "spec.controller.resources", "spec.chart.credentials.passwordRef",
		"spec.chart.credentials.username", "status.chart", "status.kubeconfigSecretResourceVersion",
	} {
		if exemptDescription(p) {
			t.Errorf("%s is our own text and must not be exempt", p)
		}
	}
}
