//go:build envtest

package compositiondefinitions

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"strings"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// core-provider#534 on a real apiserver, through provider-runtime's own reconciler and the real
// connector, with the generated CRD: a definition's status.chartImages is the images its chart renders
// at its default values, and a chart over the cap, or one that does not render, leaves NOTHING recorded.

// addChartTemplates serves chart name at version with the given templates.
func (s *charts644) addChartTemplates(t *testing.T, name, version string, templates map[string]string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	files := map[string]string{
		"Chart.yaml":         "apiVersion: v2\nname: " + name + "\nversion: " + version + "\n",
		"values.yaml":        "{}\n",
		"values.schema.json": `{"type":"object"}`,
	}
	for p, b := range templates {
		files["templates/"+p] = b
	}
	for f, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name + "/" + f, Mode: 0o644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tgz["/"+name+"-"+version+".tgz"] = buf.Bytes()
}

const (
	deploy534 = "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: d\nspec:\n  template:\n    spec:\n      initContainers:\n      - name: i\n        image: reg/init:1\n      containers:\n      - name: a\n        image: reg/app:2\n      - name: b\n        image: reg/pinned@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\n"
	cron534   = "apiVersion: batch/v1\nkind: CronJob\nmetadata:\n  name: c\nspec:\n  jobTemplate:\n    spec:\n      template:\n        spec:\n          containers:\n          - name: j\n            image: reg/cron:3\n"
)

// storedChartImages is status.chartImages as the apiserver stored it (after the CRD's pruning).
func storedChartImages(t *testing.T, d *cd644) (map[string]any, bool) {
	t.Helper()
	u, err := d.e.c.dyn.Resource(cdGVR644).Namespace(self642CDNS).Get(t.Context(), d.key.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	m, found, err := unstructured.NestedMap(u.Object, "status", "chartImages")
	if err != nil {
		t.Fatal(err)
	}
	return m, found
}

func TestEnvtest_534_ChartImagesFromTheChart(t *testing.T) {
	t.Attr("okf-feature", "definition-contents")
	e := start644(t)
	e.charts.addChartTemplates(t, "imgs", "1.0.0", map[string]string{"deploy.yaml": deploy534, "cron.yaml": cron534})
	d := e.define(t, "imgs", "imgs", nil)
	d.rest(6)

	got := d.cd().Status.ChartImages
	if got == nil {
		t.Fatalf("status.chartImages absent; condition %s: %s", d.cond(string(cdreason.TypeChartImagesRecorded)), d.message(string(cdreason.TypeChartImagesRecorded)))
	}
	want := []compositiondefinitionsv1alpha1.ChartImage{
		{Ref: "reg/app:2"},
		{Ref: "reg/cron:3"},
		{Ref: "reg/init:1"},
		{Ref: "reg/pinned@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", Digest: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
	}
	if fmt.Sprint(got.Images) != fmt.Sprint(want) {
		t.Errorf("images = %+v\nwant     %+v", got.Images, want)
	}
	if got.RenderedWith != "defaults" {
		t.Errorf("renderedWith = %q", got.RenderedWith)
	}
	// the chart is served over plain http: no OCI manifest, so no chartDigest, and the key is absent
	if got.ChartDigest != "" {
		t.Errorf("chartDigest = %q for a chart not fetched from an OCI registry", got.ChartDigest)
	}
	stored, found := storedChartImages(t, d)
	if !found {
		t.Fatal("the apiserver pruned status.chartImages: the CRD does not declare it")
	}
	if _, has := stored["chartDigest"]; has {
		t.Errorf("the stored status.chartImages has a chartDigest key: %v", stored)
	}
	if c := d.cd().GetCondition(cdreason.TypeChartImagesRecorded); !cdreason.ChartImagesRecordedOK.Is(c) {
		t.Errorf("condition = %s/%s (%s)", c.Type, c.Reason, c.Message)
	}
	if d.cd().GetCondition(rtv1.TypeReady).Status != metav1.ConditionTrue {
		t.Error("Ready is not True: the image list must not affect it")
	}
}

// Recorded -> TooManyImages -> back: over the cap the stored list is CLEARED, never kept or cut.
func TestEnvtest_534_OverTheCapClearsTheList(t *testing.T) {
	e := start644(t)
	e.charts.addChartTemplates(t, "capd", "1.0.0", map[string]string{"deploy.yaml": deploy534})
	d := e.define(t, "capd", "capd", nil)
	d.rest(6)
	if d.cd().Status.ChartImages == nil {
		t.Fatal("setup: not recorded")
	}

	var many strings.Builder
	many.WriteString("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: many\nspec:\n  template:\n    spec:\n      containers:\n")
	for i := 0; i <= compositiondefinitionsv1alpha1.ChartImagesMax; i++ {
		fmt.Fprintf(&many, "      - name: c%d\n        image: reg/app-%03d:1\n", i, i)
	}
	e.charts.addChartTemplates(t, "capd", "2.0.0", map[string]string{"deploy.yaml": many.String()})
	d.repoint("2.0.0")
	d.rest(8)
	if _, found := storedChartImages(t, d); found {
		t.Fatalf("a list is stored beside TooManyImages: %+v", d.cd().Status.ChartImages)
	}
	c := d.cd().GetCondition(cdreason.TypeChartImagesRecorded)
	if !cdreason.ChartImagesTooMany.Is(c) || !strings.Contains(c.Message, "256") {
		t.Errorf("condition = %s/%s/%s: %q", c.Type, c.Reason, c.Status, c.Message)
	}

	// back under the cap: recorded again
	e.charts.addChartTemplates(t, "capd", "3.0.0", map[string]string{"deploy.yaml": deploy534})
	d.repoint("3.0.0")
	// Not rest(): adding a third served version waits out the grace of the vacated one (#484), and the
	// definition stays behind for minutes; the images are recorded from the chart read on every pass.
	for i := 0; i < 3; i++ {
		if _, err := d.pass(); err != nil {
			t.Fatal(err)
		}
	}
	if d.cd().Status.ChartImages == nil {
		t.Error("not recorded again once the chart is back under the cap")
	}
}

// Recorded -> NotRendered: the list is CLEARED.
func TestEnvtest_534_NotRenderedClearsTheList(t *testing.T) {
	e := start644(t)
	e.charts.addChartTemplates(t, "nr", "1.0.0", map[string]string{"deploy.yaml": deploy534})
	d := e.define(t, "nr", "nr", nil)
	d.rest(6)
	if d.cd().Status.ChartImages == nil {
		t.Fatal("setup: not recorded")
	}
	e.charts.addChartTemplates(t, "nr", "2.0.0", map[string]string{"deploy.yaml": "{{ fail \"requires a value\" }}"})
	d.repoint("2.0.0")
	d.rest(8)
	if _, found := storedChartImages(t, d); found {
		t.Fatalf("a list is stored beside NotRendered: %+v", d.cd().Status.ChartImages)
	}
	if c := d.cd().GetCondition(cdreason.TypeChartImagesRecorded); !cdreason.ChartImagesNotRendered.Is(c) {
		t.Errorf("condition = %s/%s/%s: %q", c.Type, c.Reason, c.Status, c.Message)
	}
}
