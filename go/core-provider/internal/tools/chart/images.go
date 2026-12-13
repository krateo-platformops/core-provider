package chart

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"sigs.k8s.io/yaml"
)

// ChartImagesRenderedWith is ChartImages.RenderedWith: the render uses the chart's own defaults only.
const ChartImagesRenderedWith = "defaults"

// ChartImagesRenderedWithRenderValues is ChartImages.RenderedWith when the render also used the
// render values file the chart's Chart.yaml names (core-provider#906).
const ChartImagesRenderedWithRenderValues = "defaults+render-values"

// ImagesResult is what the images of one render are. It is a pure function of the rendered documents,
// so it is memoised with the render (see Render): the chart is rendered once, and its images come from
// that same render, never from a second fetch or a second render.
//
// Exactly one of these holds: Images is the complete list (possibly empty: the chart renders no pod),
// or Distinct is above v1alpha1.ChartImagesMax and Images is nil (the list is refused, never
// truncated), or Unknown says why the images cannot be read.
type ImagesResult struct {
	// Images is every distinct image reference, as rendered, sorted by reference.
	Images []v1alpha1.ChartImage
	// Distinct is the number of distinct references found. Set when it is over the cap; otherwise it
	// equals len(Images).
	Distinct int
	// Unknown, when set, says why the images cannot be read: the chart does not render at its defaults,
	// or a reference in it cannot be recorded.
	Unknown string
	// RenderedWith is ChartImages.RenderedWith for this render; empty means ChartImagesRenderedWith.
	RenderedWith string
	// RenderValues is the render values path the render used (bounded), when RenderedWith is
	// ChartImagesRenderedWithRenderValues; the condition message names it.
	RenderValues string
	// Capabilities is the .Capabilities the render used (core-provider#909); nil when not known.
	Capabilities *v1alpha1.RenderCapabilities
}

// TooMany reports whether the chart renders more distinct images than the cap.
func (r ImagesResult) TooMany() bool { return r.Distinct > v1alpha1.ChartImagesMax }

// sha256Pinned is a reference's pin: `@sha256:` and 64 lowercase hex digits, at the end.
var sha256Pinned = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// podSpec is the part of a pod spec whose images are recorded. ephemeralContainers is deliberately not
// read: a chart never renders one (they are added to a running pod by a person debugging it), and an
// image run that way is not an image the chart approves.
type podSpec struct {
	Containers     []imageHolder `json:"containers"`
	InitContainers []imageHolder `json:"initContainers"`
	// Volumes are read for image volumes (KEP-4639, spec.volumes[].image.reference): the kubelet pulls
	// that image though it is in neither container list.
	Volumes []struct {
		Image struct {
			Reference string `json:"reference"`
		} `json:"image"`
	} `json:"volumes"`
}

type imageHolder struct {
	Image string `json:"image"`
}

// podTemplate is the shape of a workload's spec down to its pod spec.
type workload struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Spec       struct {
		// Pod
		podSpec `json:",inline"`
		// Deployment, StatefulSet, DaemonSet, ReplicaSet, Job
		Template struct {
			Spec podSpec `json:"spec"`
		} `json:"template"`
		// CronJob
		JobTemplate struct {
			Spec struct {
				Template struct {
					Spec podSpec `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
		} `json:"jobTemplate"`
	} `json:"spec"`
	// List
	Items []workload `json:"items"`
}

// podBearing says whether kind in apiVersion is a pod-bearing kind of Kubernetes itself. The group is
// checked as well as the kind: a custom resource that happens to be called Job is not a Job.
func podBearing(apiVersion, kind string) bool {
	group := ""
	if i := strings.Index(apiVersion, "/"); i >= 0 {
		group = apiVersion[:i]
	}
	switch kind {
	case "Pod":
		return apiVersion == "v1"
	case "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet":
		return group == "apps" || group == "extensions" // extensions/v1beta1 is long removed, but a chart may still say it
	case "Job", "CronJob":
		return group == "batch"
	}
	return false
}

// collect adds the images of w, and of w's items when it is a List, to into.
func (w *workload) collect(into map[string]struct{}) error {
	if w.Kind == "List" {
		for i := range w.Items {
			if err := w.Items[i].collect(into); err != nil {
				return err
			}
		}
		return nil
	}
	if !podBearing(w.APIVersion, w.Kind) {
		return nil
	}
	var spec podSpec
	switch w.Kind {
	case "Pod":
		spec = w.Spec.podSpec
	case "CronJob":
		spec = w.Spec.JobTemplate.Spec.Template.Spec
	default:
		spec = w.Spec.Template.Spec
	}
	imgs := make([]string, 0, len(spec.Containers)+len(spec.InitContainers)+len(spec.Volumes))
	for _, group := range [][]imageHolder{spec.Containers, spec.InitContainers} {
		for _, c := range group {
			imgs = append(imgs, c.Image)
		}
	}
	for _, v := range spec.Volumes {
		imgs = append(imgs, v.Image.Reference)
	}
	for _, img := range imgs {
		if img == "" {
			continue // a container or volume with no image renders nothing to record
		}
		if len(img) > v1alpha1.ChartImageRefMaxLength {
			return fmt.Errorf("a %s renders an image reference of %d bytes, over the %d a reference can have",
				w.Kind, len(img), v1alpha1.ChartImageRefMaxLength)
		}
		into[img] = struct{}{}
	}
	return nil
}

// ExtractImages is the images of the rendered documents, one YAML object each (a List's items are
// read too). Containers, initContainers and image volumes (volumes[].image.reference, KEP-4639: the
// kubelet pulls them) of every pod-bearing kind: Deployment, StatefulSet, DaemonSet, ReplicaSet, Job,
// CronJob (its jobTemplate) and Pod. Ephemeral containers are excluded.
//
// References are deduplicated and sorted, so the same chart always gives the same list and a status
// holding it does not change from one pass to the next. Over v1alpha1.ChartImagesMax distinct
// references nothing is returned but their number: the list is refused, not cut.
func ExtractImages(docs []string) ImagesResult {
	refs := map[string]struct{}{}
	for _, d := range docs {
		if strings.TrimSpace(d) == "" {
			continue
		}
		var w workload
		if err := yaml.Unmarshal([]byte(d), &w); err != nil {
			return ImagesResult{Unknown: capUnknown(fmt.Sprintf("a rendered object cannot be read for its images: %v", err))}
		}
		if err := w.collect(refs); err != nil {
			return ImagesResult{Unknown: capUnknown(err.Error())}
		}
	}
	if len(refs) > v1alpha1.ChartImagesMax {
		return ImagesResult{Distinct: len(refs)}
	}
	out := make([]v1alpha1.ChartImage, 0, len(refs))
	for ref := range refs {
		out = append(out, v1alpha1.ChartImage{Ref: ref, Digest: pinnedDigest(ref)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ref < out[j].Ref })
	return ImagesResult{Images: out, Distinct: len(out)}
}

// pinnedDigest is the sha256 digest the reference itself pins, or "" when it is not pinned: a tag names
// no content, so none is inferred for it.
func pinnedDigest(ref string) string {
	i := strings.LastIndex(ref, "@")
	if i < 0 {
		return ""
	}
	if d := ref[i+1:]; sha256Pinned.MatchString(d) {
		return d
	}
	return ""
}

// BuildChartImages is the status field for one render: nil when the images are not recorded (over the
// cap, or unreadable), otherwise the list with the manifest digest of the OCI chart the render came
// from ("" for a chart not fetched from an OCI registry, which is then omitted).
func BuildChartImages(r ImagesResult, chartDigest string) *v1alpha1.ChartImages {
	if r.Unknown != "" || r.TooMany() {
		return nil
	}
	renderedWith := r.RenderedWith
	if renderedWith == "" {
		renderedWith = ChartImagesRenderedWith
	}
	return &v1alpha1.ChartImages{
		ChartDigest:  chartDigest,
		RenderedWith: renderedWith,
		Capabilities: r.Capabilities.DeepCopy(),
		Images:       append([]v1alpha1.ChartImage{}, r.Images...),
	}
}
