package compositiondefinitions

import (
	"reflect"
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/core-provider/internal/tools/chart"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const imgDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func recordedList() chart.ImagesResult {
	return chart.ImagesResult{Images: []v1alpha1.ChartImage{{Ref: "reg/a:1"}, {Ref: "reg/b@" + imgDigest, Digest: imgDigest}}, Distinct: 2}
}

func chartImagesCond(cr *v1alpha1.CompositionDefinition) (reason string, status metav1.ConditionStatus, msg string) {
	c := cr.GetCondition(cdreason.TypeChartImagesRecorded)
	return string(c.Reason), c.Status, c.Message
}

// Recorded: the field and the condition, with the chart's manifest digest.
func TestRecordChartImages_Recorded(t *testing.T) {
	t.Attr("okf-feature", "definition-contents")
	cr := &v1alpha1.CompositionDefinition{}
	recordChartImages(cr, recordedList(), imgDigest)
	ci := cr.Status.ChartImages
	if ci == nil || ci.ChartDigest != imgDigest || ci.RenderedWith != "defaults" || len(ci.Images) != 2 {
		t.Fatalf("status.chartImages = %+v", ci)
	}
	if reason, status, _ := chartImagesCond(cr); reason != "Recorded" || status != metav1.ConditionTrue {
		t.Errorf("condition = %s/%s", reason, status)
	}
	// a chart not fetched from an OCI registry has no manifest digest, and the field says none
	recordChartImages(cr, recordedList(), "")
	if cr.Status.ChartImages.ChartDigest != "" {
		t.Errorf("chartDigest = %q for a non-OCI chart", cr.Status.ChartImages.ChartDigest)
	}
}

// An unchanged chart writes nothing: the condition's transition time and the field survive a repeat.
func TestRecordChartImages_UnchangedWritesNothing(t *testing.T) {
	cr := &v1alpha1.CompositionDefinition{}
	recordChartImages(cr, recordedList(), imgDigest)
	first := cr.Status.ChartImages
	_, _, msg1 := chartImagesCond(cr)
	recordChartImages(cr, recordedList(), imgDigest)
	if cr.Status.ChartImages != first {
		t.Error("an identical render replaced the field (a status change on every pass)")
	}
	if _, _, msg2 := chartImagesCond(cr); msg1 != msg2 {
		t.Errorf("message changed between identical passes: %q / %q", msg1, msg2)
	}
}

// Recorded -> TooManyImages: the old list is CLEARED, not kept, and the message names the fixed cap.
func TestRecordChartImages_TooManyClearsTheOldList(t *testing.T) {
	cr := &v1alpha1.CompositionDefinition{}
	recordChartImages(cr, recordedList(), imgDigest)
	if cr.Status.ChartImages == nil {
		t.Fatal("setup: not recorded")
	}
	recordChartImages(cr, chart.ImagesResult{Distinct: v1alpha1.ChartImagesMax + 1}, imgDigest)
	if cr.Status.ChartImages != nil {
		t.Fatalf("status.chartImages kept beside TooManyImages: %+v", cr.Status.ChartImages)
	}
	reason, status, msg := chartImagesCond(cr)
	if reason != "TooManyImages" || status != metav1.ConditionFalse {
		t.Errorf("condition = %s/%s", reason, status)
	}
	if !strings.Contains(msg, "256") || !strings.Contains(msg, "fixed cap") {
		t.Errorf("message does not carry the fixed cap value: %q", msg)
	}
	// and back under the cap: recorded again
	recordChartImages(cr, recordedList(), imgDigest)
	if cr.Status.ChartImages == nil {
		t.Error("not recorded again after the chart came back under the cap")
	}
}

// Recorded -> NotRendered: the old list is CLEARED too.
func TestRecordChartImages_NotRenderedClearsTheOldList(t *testing.T) {
	cr := &v1alpha1.CompositionDefinition{}
	recordChartImages(cr, recordedList(), imgDigest)
	recordChartImages(cr, chart.ImagesResult{Unknown: "the chart does not render at its default values: boom"}, imgDigest)
	if cr.Status.ChartImages != nil {
		t.Fatalf("status.chartImages kept beside NotRendered: %+v", cr.Status.ChartImages)
	}
	if reason, status, _ := chartImagesCond(cr); reason != "NotRendered" || status != metav1.ConditionUnknown {
		t.Errorf("condition = %s/%s", reason, status)
	}
}

// It never touches Ready.
func TestRecordChartImages_NeverTouchesReady(t *testing.T) {
	cr := &v1alpha1.CompositionDefinition{}
	cr.SetConditions(cdreason.Available.Condition())
	before := cr.GetCondition("Ready")
	recordChartImages(cr, chart.ImagesResult{Distinct: 999}, "")
	if after := cr.GetCondition("Ready"); after.Reason != before.Reason || after.Status != before.Status {
		t.Errorf("Ready changed: %+v -> %+v", before, after)
	}
}

// A CRD that comes or goes anywhere in the cluster changes the digest of the served APIs. As long as the
// render gives the same list, that is no reason to write every definition again.
func TestRecordChartImages_OtherAPIsServedWritesNothing(t *testing.T) {
	seen := func(digest string, change func(*chart.ImagesResult)) chart.ImagesResult {
		r := recordedList()
		r.Capabilities = &v1alpha1.RenderCapabilities{Source: "cluster", KubeVersion: "v1.36.4", APIVersionsDigest: "sha256:" + strings.Repeat(digest, 64)}
		if change != nil {
			change(&r)
		}
		return r
	}
	for name, tc := range map[string]struct {
		change func(*chart.ImagesResult)
		want   string
	}{
		"same list":          {nil, "a"},
		"another image":      {func(r *chart.ImagesResult) { r.Images = r.Images[:1]; r.Distinct = 1 }, "b"},
		"another Kubernetes": {func(r *chart.ImagesResult) { r.Capabilities.KubeVersion = "v1.37.0" }, "b"},
		"a group failed":     {func(r *chart.ImagesResult) { r.Capabilities.UnavailableGroups = []string{"x/v1"} }, "b"},
	} {
		t.Run(name, func(t *testing.T) {
			cr := &v1alpha1.CompositionDefinition{}
			recordChartImages(cr, seen("a", nil), imgDigest)
			first := cr.Status.DeepCopy()
			recordChartImages(cr, seen("b", tc.change), imgDigest)
			if got := cr.Status.ChartImages.Capabilities.APIVersionsDigest; got != "sha256:"+strings.Repeat(tc.want, 64) {
				t.Errorf("apiVersionsDigest = %s, want %q repeated", got, tc.want)
			}
			if unchanged := reflect.DeepEqual(*first, cr.Status); unchanged != (tc.change == nil) {
				t.Errorf("status unchanged = %v", unchanged)
			}
		})
	}
	// A list recorded before core-provider knew capabilities gets them.
	cr := &v1alpha1.CompositionDefinition{}
	recordChartImages(cr, recordedList(), imgDigest)
	recordChartImages(cr, seen("b", nil), imgDigest)
	if cr.Status.ChartImages.Capabilities == nil {
		t.Error("the capabilities were not added to an older record")
	}
}
