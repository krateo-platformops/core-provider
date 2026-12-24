package compositiondefinitions

import (
	"fmt"
	"reflect"
	"strings"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/core-provider/internal/tools/chart"
)

// recordChartImages sets cr.Status.ChartImages and the ChartImagesRecorded condition from the images of
// the render recordChartContents just recorded (core-provider#534). digest is the OCI manifest digest of
// the fetch that render used, "" for a chart not fetched from an OCI registry.
//
// The list is recorded whole or not at all. Over the fixed cap (v1alpha1.ChartImagesMax, a constant, not
// configurable), or when the chart does not render at its defaults, NOTHING is recorded: a list from an
// earlier chart version is CLEARED, never kept, because a stale list beside TooManyImages would read as
// a truncation or as this chart's images. An unchanged chart writes no status change: the field and the
// condition message are functions of the render and the digest only. Ready is never touched.
func recordChartImages(cr *compositiondefinitionsv1alpha1.CompositionDefinition, r chart.ImagesResult, digest string) {
	switch {
	case r.Unknown != "":
		cr.Status.ChartImages = nil
		cr.SetConditions(cdreason.ChartImagesNotRendered.WithMessage(r.Unknown))
	case r.TooMany():
		cr.Status.ChartImages = nil
		cr.SetConditions(cdreason.ChartImagesTooMany.WithMessage(fmt.Sprintf(
			"the chart renders %d distinct images%s, over the fixed cap of %d: nothing is recorded, status.chartImages is absent (a truncated list would be read as complete)",
			r.Distinct, renderedAt(r), compositiondefinitionsv1alpha1.ChartImagesMax)))
	default:
		want := chart.BuildChartImages(r, digest)
		keepAPIVersionsDigest(cr.Status.ChartImages, want)
		if cr.Status.ChartImages == nil || !reflect.DeepEqual(*cr.Status.ChartImages, *want) {
			cr.Status.ChartImages = want
		}
		msg := fmt.Sprintf("%d distinct image(s) rendered%s", len(want.Images), renderedAt(r))
		if c := want.Capabilities; c != nil && len(c.UnavailableGroups) > 0 {
			msg += fmt.Sprintf("; discovery failed for %s, so objects gated on those APIs may be missing from the list",
				strings.Join(c.UnavailableGroups, ", "))
		}
		if want.ChartDigest != "" {
			msg += ", chart manifest " + want.ChartDigest
		}
		cr.SetConditions(cdreason.ChartImagesRecordedOK.WithMessage(msg))
	}
}

// keepAPIVersionsDigest carries the stored apiVersionsDigest into want when that digest is all that
// differs. The digest covers every API the cluster serves, so any CRD that comes, goes or changes a
// version moved it, and each time all definitions were written and all their watchers woken for a list
// that was the same. The stored digest stays true: a render that saw those APIs gave this list.
func keepAPIVersionsDigest(stored, want *compositiondefinitionsv1alpha1.ChartImages) {
	if stored == nil || stored.Capabilities == nil || want.Capabilities == nil {
		return
	}
	same := want.DeepCopy()
	same.Capabilities.APIVersionsDigest = stored.Capabilities.APIVersionsDigest
	if reflect.DeepEqual(stored, same) {
		*want = *same
	}
}

// renderedAt says what the render used, for the Recorded and TooMany messages (core-provider#909): the
// chart's defaults, the render values file when one was applied, and the API versions the templates
// saw as .Capabilities. The images are what the chart renders under those, not a list valid for every
// cluster or every composition.
func renderedAt(r chart.ImagesResult) string {
	s := " at the chart's defaults"
	if r.RenderedWith == chart.ChartImagesRenderedWithRenderValues {
		s += " with its render values (" + r.RenderValues + ")"
	}
	if r.Capabilities != nil && r.Capabilities.Source == compositiondefinitionsv1alpha1.RenderCapabilitiesSourceCluster {
		return s + " and the cluster's API versions"
	}
	return s + " and helm's default API versions (no cluster was asked)"
}

// recordChartContents sets cr.Status.Contents to c when it differs, so an unchanged chart writes no
// status change (the reconciler writes status once per pass, and an identical value is a no-op).
func recordChartContents(cr *compositiondefinitionsv1alpha1.CompositionDefinition, c compositiondefinitionsv1alpha1.ChartContents) {
	if cr.Status.Contents != nil && reflect.DeepEqual(*cr.Status.Contents, c) {
		return
	}
	cr.Status.Contents = &c
}

// recordChartInfo sets cr.Status.Chart to c when it differs, so an unchanged Chart.yaml writes no
// status change (core-provider#671). It is set on the in-memory object the pass already writes.
func recordChartInfo(cr *compositiondefinitionsv1alpha1.CompositionDefinition, c *compositiondefinitionsv1alpha1.ChartStatus) {
	if c == nil || (cr.Status.Chart != nil && reflect.DeepEqual(*cr.Status.Chart, *c)) {
		return
	}
	cr.Status.Chart = c
}
