package v1alpha1

import (
	"os"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

func strp(s string) *string { return &s }
func int32p(n int32) *int32 { return &n }

func goMem(size string, from GoMemLimitFrom) ControllerProfileSpec {
	g := &GoMemLimit{}
	if size != "" {
		g.Size = &size
	}
	if from != "" {
		g.From = &from
	}
	return ControllerProfileSpec{Runtime: &ControllerProfileRuntime{GoMemLimit: g}}
}

// runtime.goMemLimit is Go's syntax, never a Kubernetes quantity, and exactly one of from and size.
func TestGoMemLimitValidation(t *testing.T) {
	for _, c := range []struct {
		name string
		spec ControllerProfileSpec
		ok   bool
	}{
		{"from request", goMem("", GoMemLimitFromRequest), true},
		{"from limit", goMem("", GoMemLimitFromLimit), true},
		{"size 384MiB", goMem("384MiB", ""), true},
		{"size 1GiB", goMem("1GiB", ""), true},
		{"size in bytes", goMem("536870912B", ""), true},
		{"size 128Mi is a quantity", goMem("128Mi", ""), false},
		{"size 1Gi is a quantity", goMem("1Gi", ""), false},
		{"size foo", goMem("foo", ""), false},
		{"size request is not a size", goMem("request", ""), false},
		{"size with no unit", goMem("128", ""), false},
		{"size zero", goMem("0MiB", ""), false},
		{"size empty", goMem("", ""), false},
		{"from foo", goMem("", "foo"), false},
		{"both from and size", goMem("1GiB", GoMemLimitFromLimit), false},
		{"neither", ControllerProfileSpec{Runtime: &ControllerProfileRuntime{GoMemLimit: &GoMemLimit{}}}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if err := c.spec.Validate(); (err == nil) != c.ok {
				t.Fatalf("Validate = %v, want ok=%v", err, c.ok)
			}
		})
	}
}

func TestProfileValidation(t *testing.T) {
	t.Attr("okf-feature", "controller-profile")
	for _, c := range []struct {
		name string
		spec ControllerProfileSpec
		ok   bool
	}{
		{"empty", ControllerProfileSpec{}, true},
		{"a full profile", ControllerProfileSpec{
			Helm:      &ControllerProfileHelm{Timeout: strp("1h30m"), MaxHistory: int32p(2)},
			Reconcile: &ControllerProfileReconcile{ResyncInterval: strp("5m")}}, true},
		{"maxHistory 1", ControllerProfileSpec{Helm: &ControllerProfileHelm{MaxHistory: int32p(1)}}, false},
		{"maxHistory 0", ControllerProfileSpec{Helm: &ControllerProfileHelm{MaxHistory: int32p(0)}}, false},
		{"timeout 0s", ControllerProfileSpec{Helm: &ControllerProfileHelm{Timeout: strp("0s")}}, false},
		{"timeout no unit", ControllerProfileSpec{Helm: &ControllerProfileHelm{Timeout: strp("15")}}, false},
		{"timeout negative", ControllerProfileSpec{Helm: &ControllerProfileHelm{Timeout: strp("-5m")}}, false},
		{"resync garbage", ControllerProfileSpec{Reconcile: &ControllerProfileReconcile{ResyncInterval: strp("often")}}, false},
		{"resync 0s", ControllerProfileSpec{Reconcile: &ControllerProfileReconcile{ResyncInterval: strp("0s")}}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if err := c.spec.Validate(); (err == nil) != c.ok {
				t.Fatalf("Validate = %v, want ok=%v", err, c.ok)
			}
		})
	}
}

func TestProcessWideFields(t *testing.T) {
	all := ControllerProfileSpec{
		Helm:      &ControllerProfileHelm{Timeout: strp("1m"), MaxHistory: int32p(3)},
		Runtime:   &ControllerProfileRuntime{GoMemLimit: &GoMemLimit{Size: strp("1GiB")}},
		Reconcile: &ControllerProfileReconcile{ResyncInterval: strp("5m")},
	}
	got := strings.Join(all.ProcessWideFields(), ",")
	if got != "helm.timeout,helm.maxHistory,runtime.goMemLimit" {
		t.Errorf("ProcessWideFields = %q; resyncInterval is per member and must not be listed", got)
	}
	if n := len((ControllerProfileSpec{Reconcile: all.Reconcile}).ProcessWideFields()); n != 0 {
		t.Errorf("a profile with only resyncInterval has %d process-wide fields", n)
	}
}

func loadProfileCRD(t *testing.T) apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	raw, err := os.ReadFile("../../../crds/core.krateo.io_controllerprofiles.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	return crd
}

// The generated schema is closed, has no defaults, and its goMemLimit pattern is the one Validate uses.
func TestControllerProfileSchemaIsClosedAndDefaultless(t *testing.T) {
	crd := loadProfileCRD(t)
	if crd.Spec.Scope != apiextensionsv1.ClusterScoped {
		t.Errorf("scope = %s, want Cluster", crd.Spec.Scope)
	}
	raw, _ := yaml.Marshal(crd.Spec.Versions[0].Schema)
	for _, banned := range []string{"default:", "x-kubernetes-preserve-unknown-fields"} {
		if strings.Contains(string(raw), banned) {
			t.Errorf("the schema contains %q", banned)
		}
	}
	spec := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	size := spec.Properties["runtime"].Properties["goMemLimit"].Properties["size"]
	if size.Pattern != GoMemLimitSizePattern {
		t.Errorf("the CRD's goMemLimit.size pattern %q is not Validate's %q", size.Pattern, GoMemLimitSizePattern)
	}
	rules := spec.Properties["runtime"].Properties["goMemLimit"].XValidations
	if len(rules) != 1 || !strings.Contains(rules[0].Rule, "has(self.from)") || !strings.Contains(rules[0].Rule, "has(self.size)") {
		t.Errorf("goMemLimit CEL = %+v, want the exactly-one rule", rules)
	}
	if got := spec.Properties["helm"].Properties["maxHistory"].Minimum; got == nil || *got != 2 {
		t.Errorf("helm.maxHistory minimum = %v, want 2", got)
	}
}
