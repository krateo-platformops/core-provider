package composition

import (
	"fmt"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
)

func TestIdentityCache(t *testing.T) {
	c := &identityCache{entries: map[identityKey]releaseCandidate{}}
	mine := compositionIdentity{Group: "composition.krateo.io", Resource: "mariadbs", Name: "db", Namespace: "openstack"}
	rel := &helmconfig.Release{Name: "db", Namespace: "openstack", Revision: 1, Manifest: manifestOf(3)}

	if !c.candidate(rel).Owns(mine) || c.decodes != 1 {
		t.Fatalf("first read: decodes=%d, want 1 and ours", c.decodes)
	}
	if !c.candidate(rel).Owns(mine) || c.decodes != 1 {
		t.Fatalf("same revision decoded again: decodes=%d, want 1", c.decodes)
	}

	next := *rel
	next.Revision = 2
	c.candidate(&next)
	if c.decodes != 2 {
		t.Fatalf("a new revision was served from the old entry: decodes=%d, want 2", c.decodes)
	}

	// Uninstall + install under the same name restarts at revision 1 with another manifest.
	reinstalled := *rel
	reinstalled.Manifest = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n  labels:\n    krateo.io/composition-group: composition.krateo.io\n" +
		"    krateo.io/composition-resource: sparklers\n    krateo.io/composition-name: db\n    krateo.io/composition-namespace: openstack\n"
	if got := c.candidate(&reinstalled); got.Owns(mine) || c.decodes != 3 {
		t.Fatalf("a reinstalled release at the same revision answered from the past: %+v decodes=%d", got, c.decodes)
	}
}

func TestIdentityCacheIsBounded(t *testing.T) {
	c := &identityCache{entries: map[identityKey]releaseCandidate{}}
	for i := 0; i < identityCacheSize+100; i++ {
		c.candidate(&helmconfig.Release{Name: fmt.Sprintf("r%d", i), Namespace: "ns", Revision: 1, Manifest: manifestOf(1)})
	}
	if len(c.entries) > identityCacheSize {
		t.Fatalf("cache holds %d entries, bound is %d", len(c.entries), identityCacheSize)
	}
}
