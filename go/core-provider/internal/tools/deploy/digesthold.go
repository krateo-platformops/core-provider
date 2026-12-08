package deploy

import (
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// DigestHoldAnnotation is set on a controller Deployment (metadata, not the pod template) while
// core-provider holds it at zero replicas because the image it runs cannot enforce a chart pinned by
// digest (#846). Its value is the IMAGE the hold was decided for: the hold applies to that image only, so
// a rollout to another image (a new template) releases it without anyone clearing a flag.
const DigestHoldAnnotation = "core.krateo.io/chart-digest-hold"

// TemplateImage is the first container's image of a Deployment object, "" if it has none.
func TemplateImage(dep *unstructured.Unstructured) string {
	cs, found, err := unstructured.NestedSlice(dep.Object, "spec", "template", "spec", "containers")
	if err != nil || !found || len(cs) == 0 {
		return ""
	}
	c, ok := cs[0].(map[string]any)
	if !ok {
		return ""
	}
	img, _ := c["image"].(string)
	return img
}

// keepDigestHold is the objectclient FromCurrent hook of a definition that pins its chart by digest: when
// the live Deployment is held for exactly the image the desired template carries, the apply keeps it held
// (replicas 0 and the annotation), so an unrelated Update cannot wake an image that cannot enforce the pin.
// For any other image, or no hold, the desired object is left as rendered: that is the release, the new
// template rolls at the chart's replicas and drops the annotation with it.
func keepDigestHold(current, desired *unstructured.Unstructured) error {
	held := current.GetAnnotations()[DigestHoldAnnotation]
	if held == "" || held != TemplateImage(desired) {
		return nil
	}
	if err := unstructured.SetNestedField(desired.Object, int64(0), "spec", "replicas"); err != nil {
		return err
	}
	an := desired.GetAnnotations()
	if an == nil {
		an = map[string]string{}
	}
	an[DigestHoldAnnotation] = held
	desired.SetAnnotations(an)
	return nil
}
