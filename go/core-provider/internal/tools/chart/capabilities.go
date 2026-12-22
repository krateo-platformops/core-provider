package chart

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"helm.sh/helm/v3/pkg/chartutil"
	"k8s.io/apimachinery/pkg/version"
	"k8s.io/client-go/discovery"
)

// core-provider#909: a chart template can gate an object on .Capabilities.APIVersions.Has
// "<group>/<version>" (a ServiceMonitor, a Certificate), so a render that does not know the cluster's
// served APIs silently drops that object, and its image, from status.chartImages and status.contents
// while ChartImagesRecorded reads True. The render therefore takes the capabilities of the cluster the
// definition deploys to, the way `helm install` does, and records which ones it used.

// Capabilities is the .Capabilities one render sees, and what is recorded of it.
type Capabilities struct {
	// Source is RenderCapabilities.Source.
	Source string
	// KubeVersion is .Capabilities.KubeVersion.
	KubeVersion chartutil.KubeVersion
	// APIVersions is .Capabilities.APIVersions, sorted: "group/version" and "group/version/Kind".
	APIVersions []string
	// UnavailableGroups is the group-versions whose discovery failed, sorted (see
	// RenderCapabilities.UnavailableGroups).
	UnavailableGroups []string
}

// contentsKubeVersion is the cluster version a render without a cluster assumes for .Capabilities: the
// chart floor of core-provider itself (helm/core-provider/Chart.yaml kubeVersion).
var contentsKubeVersion = chartutil.KubeVersion{Version: "v1.36.0", Major: "1", Minor: "36"}

// DefaultCapabilities is the capabilities of a render with no cluster to ask: helm's built-in list of
// Kubernetes' built-in APIs and a fixed Kubernetes version. Source is "default", and that is what is
// recorded, so a reader knows an object gated on a custom resource is absent.
func DefaultCapabilities() Capabilities {
	return newCapabilities(v1alpha1.RenderCapabilitiesSourceDefault, contentsKubeVersion,
		append([]string(nil), chartutil.DefaultCapabilities.APIVersions...), nil)
}

func newCapabilities(source string, kube chartutil.KubeVersion, apiVersions, unavailable []string) Capabilities {
	sort.Strings(apiVersions)
	sort.Strings(unavailable)
	return Capabilities{Source: source, KubeVersion: kube, APIVersions: apiVersions, UnavailableGroups: unavailable}
}

// Digest is the sha256 of the sorted API versions, one per line.
func (c Capabilities) Digest() string {
	h := sha256.New()
	for _, v := range c.APIVersions {
		fmt.Fprintf(h, "%s\n", v)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// key is what a memoised render depends on: everything of the capabilities that the template can see
// (the versions, the Kubernetes version) or that is recorded beside the result (the source, the failed
// groups), so a CRD that appears or disappears, an upgrade, or a group that stops answering re-renders.
func (c Capabilities) key() string {
	return fmt.Sprintf("source=%s kube=%s apiversions=%s unavailable=%s",
		c.Source, c.KubeVersion.Version, c.Digest(), strings.Join(c.UnavailableGroups, ","))
}

// helm is the chartutil form the render takes.
func (c Capabilities) helm() *chartutil.Capabilities {
	caps := chartutil.DefaultCapabilities.Copy()
	caps.KubeVersion = c.KubeVersion
	caps.APIVersions = chartutil.VersionSet(c.APIVersions)
	return caps
}

// Status is the field recorded on ChartImages.
func (c Capabilities) Status() *v1alpha1.RenderCapabilities {
	rc := &v1alpha1.RenderCapabilities{
		Source:            c.Source,
		KubeVersion:       c.KubeVersion.Version,
		APIVersionsDigest: c.Digest(),
	}
	if n := len(c.UnavailableGroups); n > 0 {
		rc.UnavailableGroups = append([]string(nil), c.UnavailableGroups...)
		if n > v1alpha1.RenderCapabilitiesMaxUnavailable {
			rc.UnavailableGroups = append(rc.UnavailableGroups[:v1alpha1.RenderCapabilitiesMaxUnavailable], "...")
		}
	}
	return rc
}

// DiscoverySource is the part of a client-go discovery client the capabilities need.
type DiscoverySource interface {
	discovery.ServerResourcesInterface
	ServerVersion() (*version.Info, error)
}

// FromDiscovery builds the capabilities of the cluster d talks to.
//
// The set of API versions is helm v3.20.2's action.GetVersionSet (pkg/action/action.go) as `helm
// install` builds it for .Capabilities: every group-version, plus every "group/version/Kind". It is
// mirrored rather than imported because helm's action package brings its SQL storage driver, kustomize
// and containerd into this binary (see checkDependencies). The differences are deliberate, and both are
// about not recording a confident list from a non-answer: helm answers an empty discovery with its
// default list, which here would be recorded as the cluster's; and an error that is not a partial
// discovery is returned, as helm's getCapabilities does.
//
// A partial discovery (discovery.ErrGroupDiscoveryFailed: an aggregated API registered but not
// answering, as v1beta1.metrics.k8s.io when metrics-server is down) is NOT an error: the render uses what was
// discovered, as helm does with a warning, and the failed group-versions are returned in
// UnavailableGroups so the record says the list may be missing objects gated on them.
//
// A total failure is an error. The caller must not fall back to DefaultCapabilities: a transient
// failure must not leave a durable, confident, wrong record.
func FromDiscovery(d DiscoverySource) (Capabilities, error) {
	kv, err := d.ServerVersion()
	if err != nil {
		return Capabilities{}, fmt.Errorf("could not get the server version from Kubernetes: %w", err)
	}
	groups, resources, err := d.ServerGroupsAndResources()
	var unavailable []string
	if err != nil {
		failed, ok := discovery.GroupDiscoveryFailedErrorGroups(err)
		if !ok {
			return Capabilities{}, fmt.Errorf("could not get apiVersions from Kubernetes: %w", err)
		}
		for gv := range failed {
			unavailable = append(unavailable, gv.String())
		}
	}
	if len(groups) == 0 && len(resources) == 0 {
		return Capabilities{}, errors.New("could not get apiVersions from Kubernetes: discovery returned no API groups")
	}

	versionMap := map[string]struct{}{}
	for _, g := range groups {
		for _, gv := range g.Versions {
			versionMap[gv.GroupVersion] = struct{}{}
		}
	}
	for _, r := range resources {
		for _, rl := range r.APIResources {
			// A Kind at a GroupVersion can show up more than once; once is enough.
			versionMap[path.Join(r.GroupVersion, rl.Kind)] = struct{}{}
		}
	}
	versions := make([]string, 0, len(versionMap))
	for k := range versionMap {
		versions = append(versions, k)
	}
	return newCapabilities(v1alpha1.RenderCapabilitiesSourceCluster,
		chartutil.KubeVersion{Version: kv.GitVersion, Major: kv.Major, Minor: kv.Minor}, versions, unavailable), nil
}

// CapabilitiesCache is a shared, bounded-lifetime cache of the capabilities of the clusters definitions
// deploy to, so discovery is not called on every reconcile of every definition (a full discovery is a
// request per served group-version).
//
// A time bound, not CRD events: this reconciler does not watch CustomResourceDefinitions or
// APIServices, and the cluster's served set changes through both (and through aggregated APIs that
// come and go with no event this process sees). Starting a CRD informer for a status field would add a
// cluster-wide list+watch, and would still miss an APIService turning unavailable. A change of the
// set is therefore seen within TTL, and it changes the render's cache key (Capabilities.key), so the
// next pass re-renders. Entries are per cluster (the caller's key), so a remote target is never answered
// with another cluster's set.
type CapabilitiesCache struct {
	// TTL is how long a complete discovery is reused.
	TTL time.Duration
	// PartialTTL is how long a partial one is reused: shorter, so a recovered aggregated API is seen
	// sooner.
	PartialTTL time.Duration
	now        func() time.Time

	mu      sync.Mutex
	entries map[string]*capEntry
}

type capEntry struct {
	mu      sync.Mutex // held across the discovery, so concurrent passes for one cluster discover once
	caps    Capabilities
	expires time.Time
}

// NewCapabilitiesCache is the cache with the production bounds: five minutes, one for a partial discovery.
func NewCapabilitiesCache() *CapabilitiesCache {
	return &CapabilitiesCache{TTL: 5 * time.Minute, PartialTTL: time.Minute, now: time.Now}
}

// Get returns the capabilities of the cluster identified by key, discovering through d when none is
// cached or the cached one has expired. A failed discovery is returned as an error and is not cached,
// and an expired entry is not served in its place: stale capabilities are a confident wrong record.
func (c *CapabilitiesCache) Get(key string, d DiscoverySource) (Capabilities, error) {
	c.mu.Lock()
	if c.entries == nil {
		c.entries = map[string]*capEntry{}
	}
	e, ok := c.entries[key]
	if !ok {
		e = &capEntry{}
		c.entries[key] = e
	}
	c.mu.Unlock()

	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now
	if c.now != nil {
		now = c.now
	}
	if e.caps.Source != "" && now().Before(e.expires) {
		return e.caps, nil
	}
	caps, err := FromDiscovery(d)
	if err != nil {
		e.caps = Capabilities{}
		return Capabilities{}, err
	}
	ttl := c.TTL
	if len(caps.UnavailableGroups) > 0 {
		ttl = c.PartialTTL
	}
	e.caps, e.expires = caps, now().Add(ttl)
	return caps, nil
}
