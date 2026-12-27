package composition

import (
	"hash/maphash"
	"sync"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
)

// identityCacheSize bounds the decoded-identity cache. One entry per (release, revision) a pass has
// looked at; a controller manages tens to a few thousand releases, and an entry is a handful of
// strings, so the bound is about memory discipline, not hit rate.
const identityCacheSize = 4096

// identityKey names ONE stored manifest. Namespace, name and revision are the key the decode is
// cached under; the manifest's own hash joins them because a revision number alone is not immutable
// across the life of a release NAME: uninstall then install under the same name restarts at revision
// 1 with a different manifest, which is exactly the "whose release is this" flip this cache must not
// answer from the past. The hash is maphash over the manifest the caller already holds (no helm
// read), a small fraction of the cost of the decode it avoids. The identity in the values joins them
// for the same reason: the manifests of all hooks-only releases are equal, namely empty (#1098).
type identityKey struct {
	namespace, name string
	revision        int
	manifest        uint64
	values          compositionIdentity
}

var identitySeed = maphash.MakeSeed()

type identityCache struct {
	mu      sync.Mutex
	entries map[identityKey]releaseCandidate
	decodes int // how many times the decode ran, for tests
}

var recordedIdentities = &identityCache{entries: map[identityKey]releaseCandidate{}}

// candidate returns rel's recorded identities, decoding its manifest only on a miss.
func (c *identityCache) candidate(rel *helmconfig.Release) releaseCandidate {
	fromValues, _ := identityFromValues(rel.Values)
	k := identityKey{rel.Namespace, rel.Name, rel.Revision, maphash.String(identitySeed, rel.Manifest), fromValues}
	c.mu.Lock()
	if cand, ok := c.entries[k]; ok {
		c.mu.Unlock()
		return cand
	}
	c.mu.Unlock()

	cand := candidateFromRelease(rel)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.decodes++
	if len(c.entries) >= identityCacheSize {
		for old := range c.entries { // arbitrary victim: the bound matters, the policy does not
			delete(c.entries, old)
			break
		}
	}
	c.entries[k] = cand
	return cand
}
