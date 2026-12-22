package deploy

import (
	"strings"
	"testing"

	definitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/objects/templates"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

// renderedController is the Deployment and the env ConfigMap a definition's options render to, through
// the production value functions and the shipped chart's templates (#901).
func renderedController(t *testing.T, chartValues map[string]any, o DeployOptions) (appsv1.Deployment, corev1.ConfigMap) {
	t.Helper()
	cms := templateConfigMaps(t, renderShippedChart(t, chartValues))
	render := func(asset, file string, extra []any) []byte {
		vals := baseKeys()
		for i := 0; i < len(extra); i += 2 {
			vals[extra[i].(string)] = extra[i+1]
		}
		out, err := templates.Template(cms[asset].Data[file]).Render(vals)
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		return out
	}
	depValues, err := cdcDeploymentValues("sa", o, map[string]string{"A": "b"})
	if err != nil {
		t.Fatal(err)
	}
	var dep appsv1.Deployment
	// Strict: a duplicate key in either document is an error.
	if err := yaml.UnmarshalStrict(render("cdc-deployment", "deployment.yaml", depValues), &dep); err != nil {
		t.Fatalf("the Deployment does not decode: %v", err)
	}
	var cm corev1.ConfigMap
	if err := yaml.UnmarshalStrict(render("cdc-configmap", "configmap.yaml", envConfigMapValues("sa", "ns", o)), &cm); err != nil {
		t.Fatalf("the ConfigMap does not decode (a duplicate key?): %v", err)
	}
	return dep, cm
}

func goMemLimitOf(dep appsv1.Deployment) (corev1.EnvVar, bool) {
	for _, e := range dep.Spec.Template.Spec.Containers[0].Env {
		if e.Name == "GOMEMLIMIT" {
			return e, true
		}
	}
	return corev1.EnvVar{}, false
}

func resyncArg(dep appsv1.Deployment) string {
	for _, a := range dep.Spec.Template.Spec.Containers[0].Args {
		if v, ok := strings.CutPrefix(a, "-resync-interval="); ok {
			return v
		}
	}
	return ""
}

func str(s string) *string { return &s }

func TestProfileGoMemLimitReachesTheDeployment(t *testing.T) {
	for _, c := range []struct {
		name  string
		chart map[string]any
		p     definitionsv1alpha1.ControllerProfileApplied
		value string // "" with fromRes: a resourceFieldRef
		from  string
		none  bool
	}{
		{name: "a size beats the chart's request", p: definitionsv1alpha1.ControllerProfileApplied{GoMemLimitSize: "384MiB"}, value: "384MiB"},
		{name: "from limit beats the chart's request", p: definitionsv1alpha1.ControllerProfileApplied{GoMemLimitFrom: "limit"}, from: "limits.memory"},
		{name: "from request beats the chart's literal", chart: map[string]any{"cdc": map[string]any{"goMemLimit": "192MiB"}}, p: definitionsv1alpha1.ControllerProfileApplied{GoMemLimitFrom: "request"}, from: "requests.memory"},
		{name: "a size where the chart sets none", chart: map[string]any{"cdc": map[string]any{"goMemLimit": ""}}, p: definitionsv1alpha1.ControllerProfileApplied{GoMemLimitSize: "1GiB"}, value: "1GiB"},
		{name: "a profile without it leaves the chart's", chart: map[string]any{"cdc": map[string]any{"goMemLimit": "192MiB"}}, p: definitionsv1alpha1.ControllerProfileApplied{ResyncInterval: "9m"}, value: "192MiB"},
		{name: "a profile without it leaves the chart's none", chart: map[string]any{"cdc": map[string]any{"goMemLimit": ""}}, p: definitionsv1alpha1.ControllerProfileApplied{ResyncInterval: "9m"}, none: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := c.p
			dep, _ := renderedController(t, c.chart, DeployOptions{Profile: &p})
			e, ok := goMemLimitOf(dep)
			if c.none {
				if ok {
					t.Fatalf("GOMEMLIMIT = %+v, want none", e)
				}
				return
			}
			if !ok {
				t.Fatal("no GOMEMLIMIT")
			}
			if c.from != "" {
				if e.ValueFrom == nil || e.ValueFrom.ResourceFieldRef == nil || e.ValueFrom.ResourceFieldRef.Resource != c.from {
					t.Fatalf("GOMEMLIMIT = %+v, want resourceFieldRef %s", e, c.from)
				}
				return
			}
			if e.Value != c.value || e.ValueFrom != nil {
				t.Fatalf("GOMEMLIMIT = %+v, want value %q", e, c.value)
			}
		})
	}
}

func TestProfileHelmSettingsReachTheConfigMap(t *testing.T) {
	t.Attr("okf-feature", "controller-profile")
	p := definitionsv1alpha1.ControllerProfileApplied{HelmTimeout: "45m", HelmMaxHistory: 7}
	for name, chart := range map[string]map[string]any{
		"cdc.env does not set HELM_MAX_HISTORY": nil,
		"cdc.env sets HELM_MAX_HISTORY":         {"cdc": map[string]any{"env": map[string]any{"HELM_MAX_HISTORY": "5", "COMPOSITION_CONTROLLER_DEBUG": "true"}}},
	} {
		t.Run(name, func(t *testing.T) {
			_, cm := renderedController(t, chart, DeployOptions{Profile: &p})
			if got := cm.Data["COMPOSITION_CONTROLLER_HELM_TIMEOUT"]; got != "45m" {
				t.Errorf("helm timeout = %q, want 45m", got)
			}
			if got := cm.Data["HELM_MAX_HISTORY"]; got != "7" {
				t.Errorf("HELM_MAX_HISTORY = %q, want 7", got)
			}
			if _, ok := chart["cdc"]; ok && cm.Data["COMPOSITION_CONTROLLER_DEBUG"] != "true" {
				t.Errorf("the other cdc.env keys are lost: %v", cm.Data)
			}
		})
	}
	t.Run("a profile without them leaves the chart's", func(t *testing.T) {
		q := definitionsv1alpha1.ControllerProfileApplied{ResyncInterval: "9m"}
		_, cm := renderedController(t, map[string]any{"cdc": map[string]any{"helmTimeout": "30m", "env": map[string]any{"HELM_MAX_HISTORY": "5"}}}, DeployOptions{Profile: &q})
		if cm.Data["COMPOSITION_CONTROLLER_HELM_TIMEOUT"] != "30m" || cm.Data["HELM_MAX_HISTORY"] != "5" {
			t.Errorf("the chart's values were not kept: %v", cm.Data)
		}
	})
}

// A field set on the definition beats the profile, which beats the chart.
func TestProfilePrecedence(t *testing.T) {
	t.Attr("okf-feature", "controller-profile")
	chart := map[string]any{"cdc": map[string]any{"resyncInterval": "30m"}}
	profile := &definitionsv1alpha1.ControllerProfileApplied{ResyncInterval: "10m"}
	cd := &definitionsv1alpha1.ControllerConfig{ResyncInterval: str("2m")}
	for _, c := range []struct {
		name string
		o    DeployOptions
		want string
	}{
		{"definition over profile over chart", DeployOptions{Controller: cd, Profile: profile}, "2m"},
		{"profile over chart", DeployOptions{Profile: profile}, "10m"},
		{"chart alone", DeployOptions{}, "30m"},
		{"definition over chart", DeployOptions{Controller: cd}, "2m"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dep, _ := renderedController(t, chart, c.o)
			if got := resyncArg(dep); got != c.want {
				t.Errorf("-resync-interval = %q, want %q", got, c.want)
			}
		})
	}
	t.Run("a pool member's key follows the same order", func(t *testing.T) {
		for _, c := range []struct {
			o    DeployOptions
			want string
		}{
			{DeployOptions{Pool: "p", Controller: cd, Profile: profile}, "2m"},
			{DeployOptions{Pool: "p", Profile: profile}, "10m"},
			{DeployOptions{Pool: "p"}, ""},
		} {
			_, cm := renderedController(t, chart, c.o)
			if got := cm.Data["KRATEO_POOL_MEMBER_RESYNC_INTERVAL"]; got != c.want {
				t.Errorf("KRATEO_POOL_MEMBER_RESYNC_INTERVAL = %q, want %q (%+v)", got, c.want, c.o.Profile)
			}
		}
	})
}

// A pool member is rendered only the per-member field; the process-wide ones are not applied, whatever the
// caller passed.
func TestPoolMemberIsNotRenderedProcessWideProfileFields(t *testing.T) {
	all := &definitionsv1alpha1.ControllerProfileApplied{
		HelmTimeout: "45m", HelmMaxHistory: 7, GoMemLimitSize: "384MiB", ResyncInterval: "10m",
	}
	chart := map[string]any{"cdc": map[string]any{"helmTimeout": "30m"}}
	_, cm := renderedController(t, chart, DeployOptions{Pool: "p", Profile: all})
	if got := cm.Data["COMPOSITION_CONTROLLER_HELM_TIMEOUT"]; got != "30m" {
		t.Errorf("a pool member's helm timeout = %q, want the chart's 30m", got)
	}
	if v, ok := cm.Data["HELM_MAX_HISTORY"]; ok {
		t.Errorf("a pool member has HELM_MAX_HISTORY=%q", v)
	}
	if got := cm.Data["KRATEO_POOL_MEMBER_RESYNC_INTERVAL"]; got != "10m" {
		t.Errorf("a pool member's resync = %q, want the profile's 10m", got)
	}
	if got := profileGoMemLimit(DeployOptions{Pool: "p", Profile: all}); got != "" {
		t.Errorf("a pool member's GOMEMLIMIT value = %q, want none", got)
	}
	if got := profileGoMemLimit(DeployOptions{Profile: all}); got != "384MiB" {
		t.Errorf("a dedicated controller's GOMEMLIMIT value = %q, want 384MiB", got)
	}
}
