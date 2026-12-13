package chart

import (
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"helm.sh/helm/v3/pkg/chartutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/version"
	"k8s.io/client-go/discovery"
)

// core-provider#909: a render sees the cluster's served API versions, not helm's defaults.

func clusterCaps(apiVersions ...string) Capabilities {
	return newCapabilities(v1alpha1.RenderCapabilitiesSourceCluster,
		chartutil.KubeVersion{Version: "v1.33.2", Major: "1", Minor: "33"}, apiVersions, nil)
}

func renderGated(t *testing.T, caps Capabilities) Rendered {
	t.Helper()
	return RenderWith(os.DirFS("testdata"), "capabilitygated-909", caps)
}

func TestRenderWith_GatedObjectFollowsTheClusterCapabilities(t *testing.T) {
	for _, tc := range []struct {
		name string
		caps Capabilities
		want []string
	}{
		{"CRD group not served", clusterCaps("v1", "apps/v1"), []string{"reg/base:1"}},
		{"group-version served", clusterCaps("v1", "monitoring.coreos.com/v1"), []string{"reg/base:1", "reg/exporter:1"}},
		// the Kind-level entry (group/version/Kind), without the group-version entry
		{"Kind served", clusterCaps("v1", "monitoring.coreos.com/v1/ServiceMonitor"), []string{"reg/base:1", "reg/kindgated:1"}},
		{"both", clusterCaps("monitoring.coreos.com/v1", "monitoring.coreos.com/v1/ServiceMonitor"),
			[]string{"reg/base:1", "reg/exporter:1", "reg/kindgated:1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := renderGated(t, tc.caps)
			if r.Images.Unknown != "" {
				t.Fatalf("not rendered: %s", r.Images.Unknown)
			}
			if got := refs(r.Images); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("images = %v, want %v", got, tc.want)
			}
			ci := BuildChartImages(r.Images, "")
			if ci.Capabilities == nil || ci.Capabilities.Source != "cluster" || ci.Capabilities.KubeVersion != "v1.33.2" ||
				ci.Capabilities.APIVersionsDigest != tc.caps.Digest() {
				t.Errorf("recorded capabilities = %+v", ci.Capabilities)
			}
		})
	}
}

func TestRender_DefaultCapabilitiesRecordSourceDefault(t *testing.T) {
	r := Render(os.DirFS("testdata"), "capabilitygated-909")
	if got := refs(r.Images); !reflect.DeepEqual(got, []string{"reg/base:1"}) {
		t.Errorf("images = %v", got)
	}
	if c := BuildChartImages(r.Images, "").Capabilities; c == nil || c.Source != "default" || c.KubeVersion != "v1.36.0" {
		t.Errorf("capabilities = %+v", c)
	}
}

func TestRenderWith_CacheKeyCarriesTheCapabilitySet(t *testing.T) {
	fsys, dir := os.DirFS("testdata"), "capabilitygated-909"
	_, filesKey, err := chartFiles(fsys, dir)
	if err != nil {
		t.Fatal(err)
	}
	// distinct from every other test's sets so the shared memo cannot already hold them
	a := clusterCaps("v1", "cachekey.909.example/v1")
	b := clusterCaps("v1", "cachekey.909.example/v1", "monitoring.coreos.com/v1")
	keyOf := func(c Capabilities) string { return filesKey + "\n" + c.key() }

	if _, ok := contentsCache.get(keyOf(a)); ok {
		t.Fatal("premise: set a already memoised")
	}
	ra := RenderWith(fsys, dir, a)
	if _, ok := contentsCache.get(keyOf(a)); !ok {
		t.Fatal("render with set a was not memoised under its key")
	}
	if _, ok := contentsCache.get(keyOf(b)); ok {
		t.Fatal("set b is memoised before it was rendered: the key does not carry the capability set")
	}
	rb := RenderWith(fsys, dir, b)
	if reflect.DeepEqual(refs(ra.Images), refs(rb.Images)) {
		t.Errorf("the same chart bytes under a different capability set must re-render to a different result; both %v", refs(ra.Images))
	}
	if _, ok := contentsCache.get(keyOf(b)); !ok {
		t.Error("render with set b was not memoised")
	}
	// the same set again is a memo hit: it returns without a second entry
	n := len(contentsCache.items)
	if again := RenderWith(fsys, dir, a); !reflect.DeepEqual(refs(again.Images), refs(ra.Images)) {
		t.Error("same set, different result")
	}
	if len(contentsCache.items) != n {
		t.Error("the same set rendered a second memo entry")
	}
	// a different Kubernetes version alone is a different render too
	c := clusterCaps("v1", "cachekey.909.example/v1")
	c.KubeVersion.Version = "v1.34.0"
	if keyOf(c) == keyOf(a) {
		t.Error("the Kubernetes version is not in the cache key")
	}
}

// fakeDisc answers discovery from fixed values.
type fakeDisc struct {
	groups    []*metav1.APIGroup
	resources []*metav1.APIResourceList
	err       error
	versionEr error
	calls     int
}

func (f *fakeDisc) ServerGroups() (*metav1.APIGroupList, error) { return nil, nil }
func (f *fakeDisc) ServerResourcesForGroupVersion(string) (*metav1.APIResourceList, error) {
	return nil, nil
}
func (f *fakeDisc) ServerGroupsAndResources() ([]*metav1.APIGroup, []*metav1.APIResourceList, error) {
	f.calls++
	return f.groups, f.resources, f.err
}
func (f *fakeDisc) ServerPreferredResources() ([]*metav1.APIResourceList, error) { return nil, nil }
func (f *fakeDisc) ServerPreferredNamespacedResources() ([]*metav1.APIResourceList, error) {
	return nil, nil
}
func (f *fakeDisc) ServerVersion() (*version.Info, error) {
	if f.versionEr != nil {
		return nil, f.versionEr
	}
	return &version.Info{GitVersion: "v1.33.2", Major: "1", Minor: "33"}, nil
}

func monitoringDisc() *fakeDisc {
	return &fakeDisc{
		groups: []*metav1.APIGroup{{Versions: []metav1.GroupVersionForDiscovery{{GroupVersion: "v1"}, {GroupVersion: "monitoring.coreos.com/v1"}}}},
		resources: []*metav1.APIResourceList{
			{GroupVersion: "v1", APIResources: []metav1.APIResource{{Kind: "Pod"}, {Kind: "Pod"}}},
			{GroupVersion: "monitoring.coreos.com/v1", APIResources: []metav1.APIResource{{Kind: "ServiceMonitor"}}},
		},
	}
}

func TestFromDiscovery_HelmGetVersionSetSemantics(t *testing.T) {
	c, err := FromDiscovery(monitoringDisc())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"monitoring.coreos.com/v1", "monitoring.coreos.com/v1/ServiceMonitor", "v1", "v1/Pod"}
	if !reflect.DeepEqual(c.APIVersions, want) {
		t.Errorf("api versions = %v, want %v (a Kind listed twice is once)", c.APIVersions, want)
	}
	if c.Source != "cluster" || c.KubeVersion.Version != "v1.33.2" || len(c.UnavailableGroups) != 0 {
		t.Errorf("capabilities = %+v", c)
	}
	if !chartutil.VersionSet(c.APIVersions).Has("monitoring.coreos.com/v1/ServiceMonitor") {
		t.Error("the Kind-level entry is not visible through helm's VersionSet.Has")
	}
}

func TestFromDiscovery_PartialRecordsTheFailedGroupsSorted(t *testing.T) {
	d := monitoringDisc()
	d.err = &discovery.ErrGroupDiscoveryFailed{Groups: map[schema.GroupVersion]error{
		{Group: "metrics.k8s.io", Version: "v1beta1"}:        errors.New("not found"),
		{Group: "a.example.com", Version: "v1"}:              errors.New("503"),
		{Group: "custom.metrics.k8s.io", Version: "v1beta2"}: errors.New("x"),
	}}
	c, err := FromDiscovery(d)
	if err != nil {
		t.Fatalf("a partial discovery is not an error: %v", err)
	}
	want := []string{"a.example.com/v1", "custom.metrics.k8s.io/v1beta2", "metrics.k8s.io/v1beta1"}
	if !reflect.DeepEqual(c.UnavailableGroups, want) {
		t.Errorf("unavailable = %v, want %v", c.UnavailableGroups, want)
	}
	if !chartutil.VersionSet(c.APIVersions).Has("monitoring.coreos.com/v1") {
		t.Error("the partial discovery's answered groups were dropped")
	}
	st := c.Status()
	if !reflect.DeepEqual(st.UnavailableGroups, want) {
		t.Errorf("recorded unavailable = %v", st.UnavailableGroups)
	}
	// the failed groups are part of the memo key: a recovered group re-renders
	ok, _ := FromDiscovery(monitoringDisc())
	if ok.key() == c.key() {
		t.Error("a partial and a complete discovery of the same APIs share a cache key")
	}
}

func TestFromDiscovery_TotalFailureIsAnError(t *testing.T) {
	for name, d := range map[string]*fakeDisc{
		"resources error":   {err: errors.New("connection refused")},
		"version error":     {versionEr: errors.New("connection refused")},
		"empty discovery":   {},
		"partial and empty": {err: &discovery.ErrGroupDiscoveryFailed{Groups: map[schema.GroupVersion]error{{Group: "x", Version: "v1"}: errors.New("e")}}},
	} {
		t.Run(name, func(t *testing.T) {
			c, err := FromDiscovery(d)
			if err == nil {
				t.Fatalf("no error; got %+v (must never fall back to a confident default)", c)
			}
			if c.Source != "" {
				t.Errorf("a failed discovery returned capabilities %+v", c)
			}
		})
	}
}

func TestCapabilitiesCache_ReusesThenExpires(t *testing.T) {
	now := time.Unix(1000, 0)
	c := &CapabilitiesCache{TTL: 5 * time.Minute, PartialTTL: time.Minute, now: func() time.Time { return now }}
	d := monitoringDisc()
	for i := 0; i < 3; i++ {
		if _, err := c.Get("local", d); err != nil {
			t.Fatal(err)
		}
	}
	if d.calls != 1 {
		t.Errorf("discovery called %d times for 3 gets within the TTL", d.calls)
	}
	// another cluster is its own entry
	if _, err := c.Get("remote/ns/t", monitoringDisc()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(6 * time.Minute)
	if _, err := c.Get("local", d); err != nil || d.calls != 2 {
		t.Errorf("expired entry: err=%v calls=%d", err, d.calls)
	}
	// a failure after expiry is an error, never the stale entry
	now = now.Add(6 * time.Minute)
	d.err = errors.New("down")
	if got, err := c.Get("local", d); err == nil {
		t.Errorf("expired entry served despite a failed discovery: %+v", got)
	}
	// a partial answer is reused for the shorter bound
	pd := monitoringDisc()
	pd.err = &discovery.ErrGroupDiscoveryFailed{Groups: map[schema.GroupVersion]error{{Group: "x", Version: "v1"}: errors.New("e")}}
	if _, err := c.Get("p", pd); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := c.Get("p", pd); err != nil || pd.calls != 2 {
		t.Errorf("partial entry past PartialTTL: err=%v calls=%d", err, pd.calls)
	}
}

func TestCapabilitiesStatus_BoundsTheUnavailableList(t *testing.T) {
	var un []string
	for i := 0; i < v1alpha1.RenderCapabilitiesMaxUnavailable+10; i++ {
		un = append(un, "g"+strings.Repeat("x", 3)+"/v1")
	}
	st := newCapabilities("cluster", chartutil.KubeVersion{Version: "v1"}, []string{"v1"}, un).Status()
	if len(st.UnavailableGroups) != v1alpha1.RenderCapabilitiesMaxUnavailable+1 || st.UnavailableGroups[len(st.UnavailableGroups)-1] != "..." {
		t.Errorf("len=%d last=%q", len(st.UnavailableGroups), st.UnavailableGroups[len(st.UnavailableGroups)-1])
	}
}
