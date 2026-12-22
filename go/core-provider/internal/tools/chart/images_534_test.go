package chart

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
)

const dig = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// podDoc is a workload with a pod spec at specPath, holding the given containers, initContainers and
// ephemeralContainers images.
func spec(containers, init, ephemeral []string) string {
	block := func(name string, imgs []string) string {
		if len(imgs) == 0 {
			return ""
		}
		var b strings.Builder
		b.WriteString(name + ":\n")
		for i, im := range imgs {
			fmt.Fprintf(&b, "- name: c%d\n  image: %s\n", i, im)
		}
		return b.String()
	}
	return block("containers", containers) + block("initContainers", init) + block("ephemeralContainers", ephemeral)
}

func indent(s string, n int) string {
	pad := strings.Repeat(" ", n)
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i := range lines {
		lines[i] = pad + lines[i]
	}
	return strings.Join(lines, "\n") + "\n"
}

func workloadDoc(apiVersion, kind, podSpecPath string, s string) string {
	// podSpecPath: how deep the pod spec sits below spec.
	head := "apiVersion: " + apiVersion + "\nkind: " + kind + "\nmetadata:\n  name: x\nspec:\n"
	switch podSpecPath {
	case "pod":
		return head + indent(s, 2)
	case "cron":
		return head + "  jobTemplate:\n    spec:\n      template:\n        spec:\n" + indent(s, 10)
	default:
		return head + "  template:\n    spec:\n" + indent(s, 6)
	}
}

func refs(r ImagesResult) []string {
	var out []string
	for _, i := range r.Images {
		out = append(out, i.Ref)
	}
	return out
}

// Every pod-bearing kind, containers and initContainers; an ephemeral container is not an image the
// chart runs; duplicates collapse; a ref pinned by digest carries it and a tag ref carries none.
func TestExtractImages_EveryKind(t *testing.T) {
	t.Attr("okf-feature", "definition-contents")
	docs := []string{
		workloadDoc("apps/v1", "Deployment", "tmpl", spec([]string{"reg/dep:1"}, []string{"reg/dep-init:1"}, []string{"reg/dep-eph:1"})),
		workloadDoc("apps/v1", "StatefulSet", "tmpl", spec([]string{"reg/sts:1"}, []string{"reg/sts-init:1"}, nil)),
		workloadDoc("apps/v1", "DaemonSet", "tmpl", spec([]string{"reg/ds:1"}, nil, nil)),
		workloadDoc("apps/v1", "ReplicaSet", "tmpl", spec([]string{"reg/rs:1"}, nil, nil)),
		workloadDoc("batch/v1", "Job", "tmpl", spec([]string{"reg/job:1"}, []string{"reg/job-init:1"}, nil)),
		workloadDoc("batch/v1", "CronJob", "cron", spec([]string{"reg/cron:1"}, []string{"reg/cron-init:1"}, []string{"reg/cron-eph:1"})),
		workloadDoc("v1", "Pod", "pod", spec([]string{"reg/pod:1", "reg/dep:1"}, []string{"reg/pod-init:1"}, []string{"reg/pod-eph:1"})),
		workloadDoc("apps/v1", "Deployment", "tmpl", spec([]string{"reg/pinned@" + dig, "reg/both:2@" + dig}, nil, nil)),
		// not pod-bearing, or not a Kubernetes group of that kind: nothing is read from them
		"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\ndata:\n  image: reg/cm:1\n",
		workloadDoc("example.com/v1", "Job", "tmpl", spec([]string{"reg/crd-job:1"}, nil, nil)),
		"",
	}
	r := ExtractImages(docs)
	if r.Unknown != "" || r.TooMany() {
		t.Fatalf("unexpected result %+v", r)
	}
	want := []string{
		"reg/both:2@" + dig, "reg/cron-init:1", "reg/cron:1", "reg/dep-init:1", "reg/dep:1", "reg/ds:1",
		"reg/job-init:1", "reg/job:1", "reg/pinned@" + dig, "reg/pod-init:1", "reg/pod:1", "reg/rs:1",
		"reg/sts-init:1", "reg/sts:1",
	}
	if got := refs(r); !reflect.DeepEqual(got, want) {
		t.Errorf("refs =\n%v\nwant\n%v", got, want)
	}
	for _, i := range r.Images {
		wantDigest := ""
		if strings.Contains(i.Ref, "@") {
			wantDigest = dig
		}
		if i.Digest != wantDigest {
			t.Errorf("%s: digest = %q, want %q", i.Ref, i.Digest, wantDigest)
		}
	}
}

// A List's items are read, and an image that is not a sha256 pin gets no digest.
func TestExtractImages_ListAndOddPins(t *testing.T) {
	list := "apiVersion: v1\nkind: List\nitems:\n" +
		"- apiVersion: apps/v1\n  kind: Deployment\n  spec:\n    template:\n      spec:\n        containers:\n" +
		"        - image: reg/a@sha512:abc\n        - image: reg/b@sha256:short\n        - image: reg/c:3\n        - name: noimage\n"
	r := ExtractImages([]string{list})
	if got, want := refs(r), []string{"reg/a@sha512:abc", "reg/b@sha256:short", "reg/c:3"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("refs = %v, want %v", got, want)
	}
	for _, i := range r.Images {
		if i.Digest != "" {
			t.Errorf("%s: digest %q on a ref that is not pinned by sha256", i.Ref, i.Digest)
		}
	}
}

// The same documents in any order give the same list, and the order is by ref, over enough refs that a
// map's random iteration order would show.
func TestExtractImages_DeterministicOrder(t *testing.T) {
	var imgs []string
	for i := 0; i < 60; i++ {
		imgs = append(imgs, fmt.Sprintf("reg/app-%02d:1", (i*37)%60))
	}
	doc := workloadDoc("apps/v1", "Deployment", "tmpl", spec(imgs, nil, nil))
	first := refs(ExtractImages([]string{doc}))
	for i := 0; i < 30; i++ {
		if got := refs(ExtractImages([]string{doc})); !reflect.DeepEqual(got, first) {
			t.Fatalf("run %d differs:\n%v\n%v", i, got, first)
		}
	}
	for i := 1; i < len(first); i++ {
		if first[i-1] >= first[i] {
			t.Fatalf("not sorted and distinct at %d: %q, %q", i, first[i-1], first[i])
		}
	}
}

// At the cap the list is complete; one over it nothing is returned but the count: refused, not cut.
func TestExtractImages_OverCapIsRefusedNotTruncated(t *testing.T) {
	mk := func(n int) []string {
		var imgs []string
		for i := 0; i < n; i++ {
			imgs = append(imgs, fmt.Sprintf("reg/app-%03d:1", i))
		}
		return imgs
	}
	at := ExtractImages([]string{workloadDoc("apps/v1", "Deployment", "tmpl", spec(mk(v1alpha1.ChartImagesMax), nil, nil))})
	if at.TooMany() || len(at.Images) != v1alpha1.ChartImagesMax {
		t.Fatalf("at the cap: tooMany=%v images=%d", at.TooMany(), len(at.Images))
	}
	over := ExtractImages([]string{workloadDoc("apps/v1", "Deployment", "tmpl", spec(mk(v1alpha1.ChartImagesMax+1), nil, nil))})
	if !over.TooMany() || over.Images != nil || over.Distinct != v1alpha1.ChartImagesMax+1 {
		t.Fatalf("over the cap: tooMany=%v images=%d distinct=%d", over.TooMany(), len(over.Images), over.Distinct)
	}
	if BuildChartImages(over, dig) != nil {
		t.Error("an over-cap result built a status field")
	}
	// duplicates do not count towards the cap
	dup := ExtractImages([]string{workloadDoc("apps/v1", "Deployment", "tmpl", spec(append(mk(v1alpha1.ChartImagesMax), mk(10)...), nil, nil))})
	if dup.TooMany() {
		t.Error("duplicates were counted towards the cap")
	}
}

func TestExtractImages_UnreadableIsUnknown(t *testing.T) {
	if r := ExtractImages([]string{"kind: [unterminated"}); r.Unknown == "" {
		t.Error("an unparseable object was not Unknown")
	}
	long := "reg/" + strings.Repeat("a", v1alpha1.ChartImageRefMaxLength)
	r := ExtractImages([]string{workloadDoc("apps/v1", "Deployment", "tmpl", spec([]string{long}, nil, nil))})
	if r.Unknown == "" || r.Images != nil {
		t.Errorf("a reference over %d bytes was recorded: %+v", v1alpha1.ChartImageRefMaxLength, r)
	}
}

func TestBuildChartImages(t *testing.T) {
	r := ExtractImages([]string{workloadDoc("apps/v1", "Deployment", "tmpl", spec([]string{"reg/a:1"}, nil, nil))})
	got := BuildChartImages(r, dig)
	if got == nil || got.ChartDigest != dig || got.RenderedWith != "defaults" || len(got.Images) != 1 {
		t.Fatalf("got %+v", got)
	}
	if got := BuildChartImages(r, ""); got.ChartDigest != "" {
		t.Errorf("a non-OCI chart carries digest %q", got.ChartDigest)
	}
	if BuildChartImages(ImagesResult{Unknown: "x"}, dig) != nil {
		t.Error("an unreadable render built a field")
	}
}

// Through the real render: the images come from the same render as the contents, hooks included, and
// a chart that does not render has Unknown on both.
func TestRender_ImagesFromTheSameRender(t *testing.T) {
	files := map[string]string{
		"values.yaml": "tag: \"7\"\n",
		"templates/deploy.yaml": workloadDoc("apps/v1", "Deployment", "tmpl",
			"containers:\n- name: a\n  image: reg/a:{{ .Values.tag }}\n"),
		"templates/hook.yaml": "apiVersion: batch/v1\nkind: Job\nmetadata:\n  name: h\n  annotations:\n    helm.sh/hook: pre-install\nspec:\n  template:\n    spec:\n      containers:\n      - name: h\n        image: reg/hook:1\n",
	}
	r := Render(fixture(files), "c")
	if r.Contents.Unknown != "" || r.Images.Unknown != "" {
		t.Fatalf("unknown: %q / %q", r.Contents.Unknown, r.Images.Unknown)
	}
	if got, want := refs(r.Images), []string{"reg/a:7", "reg/hook:1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("refs = %v, want %v (the hook's image is run by the chart)", got, want)
	}
	if strings.Contains(kinds(r.Contents), "Job") {
		t.Errorf("the hook is in the contents counts: %s", kinds(r.Contents))
	}
	// a cached answer is not shared with the caller
	r.Images.Images[0].Ref = "mutated"
	if again := Render(fixture(files), "c"); again.Images.Images[0].Ref != "reg/a:7" {
		t.Error("the memoised images were mutated through a caller's copy")
	}
	bad := Render(fixture(map[string]string{"templates/x.yaml": "{{ fail \"no\" }}"}), "c")
	if bad.Contents.Unknown == "" || bad.Images.Unknown == "" || bad.Images.Images != nil {
		t.Errorf("a chart that does not render: %+v", bad)
	}
}
