package deploy

import (
	"os"
	"strings"
	"testing"
)

// #846: the controller announces the image it runs on its ownership Lease, from
// COMPOSITION_CONTROLLER_IMAGE, and core-provider compares it with the Deployment's current image. The
// env must therefore carry exactly the container's image, in the Deployment the cluster runs (both
// render stages), and follow a cdc.image override.
func TestShippedControllerDeployment_AnnouncesItsOwnImage(t *testing.T) {
	for name, overrides := range map[string]map[string]any{
		"default tag":     nil,
		"held back image": {"cdc": map[string]any{"image": map[string]any{"tag": "2.13.100"}}},
	} {
		t.Run(name, func(t *testing.T) {
			dep, _ := renderControllerObjects(t, overrides)
			c := controllerContainer(t, dep)
			var got string
			for _, e := range c.Env {
				if e.Name == "COMPOSITION_CONTROLLER_IMAGE" {
					got = e.Value
				}
			}
			if got == "" || got != c.Image {
				t.Errorf("COMPOSITION_CONTROLLER_IMAGE = %q, container image = %q: the announcement would name an image the pod does not run", got, c.Image)
			}
		})
	}
}

// The pool's Deployment runs the same image for every member and announces it the same way. This is a
// guard on the shipped template's text (the pool render has no helper here), so it is weaker than the
// rendered check above: it fails if the env or the shared image expression is removed.
func TestShippedPoolDeployment_AnnouncesItsOwnImage(t *testing.T) {
	b, err := os.ReadFile(shippedChart + "/assets/cdc/pool-deployment.yaml")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	const expr = `include "krateo.image" (dict "img" .Values.cdc.image "global" .Values.global "defaultTag" .Chart.AppVersion) | quote`
	if !strings.Contains(s, "- name: COMPOSITION_CONTROLLER_IMAGE\n              value: {{ "+expr+" }}") {
		t.Error("pool-deployment.yaml does not set COMPOSITION_CONTROLLER_IMAGE from the container's own image expression")
	}
	if strings.Count(s, expr) != 2 {
		t.Errorf("the image expression appears %d times, want 2 (the container and the announcement)", strings.Count(s, expr))
	}
}
