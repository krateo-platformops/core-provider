package compositiondefinitions

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/chart"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// core-provider#909: the chart render of a definition sees the served API versions of the cluster the
// definition deploys to; a discovery that fails in part is recorded, and one that fails in full leaves
// the previous record untouched.

// gatedTemplate renders a Deployment only where monitoring.coreos.com/v1 is served.
const gatedTemplate = `{{- if .Capabilities.APIVersions.Has "monitoring.coreos.com/v1" }}
apiVersion: apps/v1
kind: Deployment
metadata:
  name: exporter
spec:
  template:
    spec:
      containers:
        - name: exporter
          image: reg/exporter:909
{{- end }}
`

// scriptedDiscovery answers the two calls the capabilities make, over the fake clientset's discovery
// (so every other discovery call Observe makes still works).
type scriptedDiscovery struct {
	discovery.DiscoveryInterfaces
	groups    []*metav1.APIGroup
	resources []*metav1.APIResourceList
	err       error
}

func (s *scriptedDiscovery) ServerGroupsAndResources() ([]*metav1.APIGroup, []*metav1.APIResourceList, error) {
	return s.groups, s.resources, s.err
}

type scriptedClient struct {
	kubernetes.Interface
	d *scriptedDiscovery
}

func (c scriptedClient) Discovery() discovery.DiscoveryInterfaces { return c.d }

func servedDiscovery(withMonitoring bool, err error) *scriptedDiscovery {
	gv := []metav1.GroupVersionForDiscovery{{GroupVersion: "v1"}}
	if withMonitoring {
		gv = append(gv, metav1.GroupVersionForDiscovery{GroupVersion: "monitoring.coreos.com/v1"})
	}
	return &scriptedDiscovery{
		DiscoveryInterfaces: k8sfake.NewSimpleClientset().Discovery(),
		groups:              []*metav1.APIGroup{{Versions: gv}},
		resources:           []*metav1.APIResourceList{{GroupVersion: "v1", APIResources: []metav1.APIResource{{Kind: "Pod"}}}},
		err:                 err,
	}
}

func observeWithDiscovery(t *testing.T, d *scriptedDiscovery, prev *compositiondefinitionsv1alpha1.ChartContents,
	prevImages *compositiondefinitionsv1alpha1.ChartImages) (*compositiondefinitionsv1alpha1.CompositionDefinition, error) {
	t.Helper()
	tgz := contentsChartTGZ(t, "0.9.0", gatedTemplate)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(tgz) }))
	t.Cleanup(srv.Close)
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	cd.SetName("contents")
	cd.SetNamespace("krateo-system")
	cd.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: srv.URL + "/contents-0.9.0.tgz", Version: "0.9.0"}
	cd.Status.Contents = prev
	cd.Status.ChartImages = prevImages
	kc := clientfake.NewClientBuilder().WithScheme(scheme(t)).WithObjects(cd).WithStatusSubresource(cd).Build()
	e := &external{
		kube: kc, mgmt: kc, apiReader: kc,
		mgmtDynamic:  dynfake.NewSimpleDynamicClient(scheme(t)),
		client:       scriptedClient{Interface: k8sfake.NewSimpleClientset(), d: d},
		capabilities: chart.NewCapabilitiesCache(),
		log:          logging.NewNopLogger(),
		pluralizer:   notFoundPluralizer{},
	}
	_, err := e.Observe(context.Background(), cd)
	return cd, err
}

func TestObserve_909_RendersWithTheClusterCapabilities(t *testing.T) {
	without, err := observeWithDiscovery(t, servedDiscovery(false, nil), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ci := without.Status.ChartImages; ci == nil || len(ci.Images) != 0 || ci.Capabilities == nil || ci.Capabilities.Source != "cluster" {
		t.Fatalf("a cluster without the CRD group: chartImages = %+v", ci)
	}
	with, err := observeWithDiscovery(t, servedDiscovery(true, nil), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ci := with.Status.ChartImages
	if ci == nil || len(ci.Images) != 1 || ci.Images[0].Ref != "reg/exporter:909" {
		t.Fatalf("a cluster serving the CRD group: chartImages = %+v", ci)
	}
	if ci.Capabilities.APIVersionsDigest == without.Status.ChartImages.Capabilities.APIVersionsDigest {
		t.Error("the recorded digest does not differ between the two API surfaces")
	}
	if msg := with.GetCondition("ChartImagesRecorded").Message; !strings.Contains(msg, "rendered at the chart's defaults and the cluster's API versions") {
		t.Errorf("message = %q", msg)
	}
}

func TestObserve_909_PartialDiscoveryIsRecordedSorted(t *testing.T) {
	d := servedDiscovery(false, &discovery.ErrGroupDiscoveryFailed{Groups: map[schema.GroupVersion]error{
		{Group: "metrics.k8s.io", Version: "v1beta1"}: errors.New("not found"),
		{Group: "a.example.com", Version: "v1"}:       errors.New("503"),
	}})
	cd, err := observeWithDiscovery(t, d, nil, nil)
	if err != nil {
		t.Fatalf("a partial discovery must not fail the pass: %v", err)
	}
	ci := cd.Status.ChartImages
	if ci == nil || ci.Capabilities == nil {
		t.Fatalf("chartImages = %+v", ci)
	}
	if want := []string{"a.example.com/v1", "metrics.k8s.io/v1beta1"}; !reflect.DeepEqual(ci.Capabilities.UnavailableGroups, want) {
		t.Errorf("unavailableGroups = %v, want %v", ci.Capabilities.UnavailableGroups, want)
	}
	if msg := cd.GetCondition("ChartImagesRecorded").Message; !strings.Contains(msg, "discovery failed for a.example.com/v1, metrics.k8s.io/v1beta1") {
		t.Errorf("a partial discovery must not read as complete; message = %q", msg)
	}
}

func TestObserve_909_TotalDiscoveryFailureLeavesTheRecordUntouched(t *testing.T) {
	prev := &compositiondefinitionsv1alpha1.ChartContents{ChartVersion: "0.8.0", Values: "default",
		Kinds: []compositiondefinitionsv1alpha1.ChartContentsKind{{APIVersion: "apps/v1", Kind: "Deployment", Count: 3}}}
	prevImages := &compositiondefinitionsv1alpha1.ChartImages{RenderedWith: "defaults",
		Images: []compositiondefinitionsv1alpha1.ChartImage{{Ref: "reg/old:1"}},
		Capabilities: &compositiondefinitionsv1alpha1.RenderCapabilities{Source: "cluster", KubeVersion: "v1.33.0",
			APIVersionsDigest: "sha256:" + strings.Repeat("a", 64)}}
	cd, err := observeWithDiscovery(t, servedDiscovery(true, errors.New("connection refused")), prev.DeepCopy(), prevImages.DeepCopy())
	if err == nil {
		t.Fatal("a discovery that failed in full must fail the pass, not render with default capabilities")
	}
	if !reflect.DeepEqual(cd.Status.Contents, prev) || !reflect.DeepEqual(cd.Status.ChartImages, prevImages) {
		t.Errorf("the previous record changed: contents=%+v chartImages=%+v", cd.Status.Contents, cd.Status.ChartImages)
	}
}

func TestRenderedAt_Messages(t *testing.T) {
	cluster := &compositiondefinitionsv1alpha1.RenderCapabilities{Source: "cluster"}
	for _, tc := range []struct {
		r    chart.ImagesResult
		want string
	}{
		{chart.ImagesResult{RenderedWith: chart.ChartImagesRenderedWith, Capabilities: cluster},
			" at the chart's defaults and the cluster's API versions"},
		{chart.ImagesResult{RenderedWith: chart.ChartImagesRenderedWithRenderValues, RenderValues: "ci/values.yaml", Capabilities: cluster},
			" at the chart's defaults with its render values (ci/values.yaml) and the cluster's API versions"},
		{chart.ImagesResult{RenderedWith: chart.ChartImagesRenderedWith},
			" at the chart's defaults and helm's default API versions (no cluster was asked)"},
	} {
		if got := renderedAt(tc.r); got != tc.want {
			t.Errorf("renderedAt = %q, want %q", got, tc.want)
		}
	}
}
