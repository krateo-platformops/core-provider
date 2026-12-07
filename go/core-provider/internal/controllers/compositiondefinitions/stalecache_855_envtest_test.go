//go:build envtest

package compositiondefinitions

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// provider-runtime#192 (Decision 2026-12-07), core-provider#855: Observe acts only on the object the
// runtime holds. Observe's live read compares the live resourceVersion with the pass-start one, and a
// pass that does not hold the live object makes no judgment and no external write: Observe returns a
// Conflict, which provider-runtime v1.34.0 (reconciler.go:1405-1408) turns into a rate-limited requeue
// with no Create, Update or Delete call, no condition, no stamp, no Warning event and no status write.
//
// The case that matters is a restriction (a pause, a management policy) that only the live object
// carries. Before this, Observe re-read the definition and judged the live spec, but Create and Update
// ran on the pass-start annotations, so a restriction seen only live did not stop their external writes
// (the CRD, the Deployment, the RBAC, the authn mapping), which happen before the runtime's own status
// write conflicts.
//
// Each case starts from a SETTLED definition (a never-reconciled one would conflict on the runtime's own
// first write, before Observe, and prove nothing about Observe) whose generated controller is then deleted,
// so a pass that is allowed to act has work to do on the CACHED object too: it re-applies the Deployment, the
// RBAC and the mapping. Without that work in the cached object, a stale pass that judged nothing new would
// also write nothing, and the test could not tell Observe's check from an idle pass. CONTROL in each: lifting
// the restriction makes the next pass write, so the silence was the restriction's and the counter counts.
func TestEnvtest_855_StaleCacheMakesNoJudgment(t *testing.T) {
	for _, tc := range []struct{ name, key, value string }{
		{"paused", "krateo.io/paused", "true"},
		{"observe-only", "krateo.io/management-policy", "observe"},
		{"create and update withheld", "krateo.io/management-policy", "observe,delete"},
		{"a policy that does not parse", "krateo.io/management-policy", "obsreve"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := start642(t)
			c.installAuthnCRD(t, true)
			b := newBench642(t, c, c)
			b.settle(5)
			cached := b.cd()
			lag := b.lagging()
			b.annotate(map[string]string{tc.key: tc.value})
			live := b.cd()
			if cached.ResourceVersion == live.ResourceVersion || cached.GetAnnotations()[tc.key] != "" {
				t.Fatalf("premise: the cache must be an older read without the annotation: r%s vs r%s", cached.ResourceVersion, live.ResourceVersion)
			}
			c.deleteMapping(t, self642Name)
			if err := c.cl.DeleteAllOf(context.Background(), &appsv1.Deployment{}, client.InNamespace(self642NS)); err != nil {
				t.Fatal(err)
			}
			c.takeAll()

			lag.lag(cached)
			if _, err := b.pass(); err != nil {
				t.Fatalf("the stale pass ends in the runtime's requeue, not an error: %v", err)
			}
			if lag.served == 0 {
				t.Fatal("premise: the runtime never read the definition from the lagging cache")
			}
			if w := c.takeAll(); len(w) != 0 {
				t.Errorf("the pass from a stale cache wrote externally: %v", w)
			}
			if got := b.cd(); got.ResourceVersion != live.ResourceVersion {
				t.Errorf("the definition moved r%s -> r%s: the stale pass persisted something (a condition, a stamp, a finalizer)", live.ResourceVersion, got.ResourceVersion)
			}

			// The pass from a cache that has caught up sees the restriction.
			lag.lag(nil)
			for i := 0; i < 2; i++ {
				_, _ = b.pass()
			}
			if w := c.takeAll(); len(w) != 0 {
				t.Errorf("the restricted definition wrote externally on a caught-up pass: %v", w)
			}

			// CONTROL: lifted, the same definition writes.
			b.annotate(map[string]string{tc.key: ""})
			for i := 0; i < 3; i++ {
				_, _ = b.pass()
			}
			if w := c.takeAll(); len(w) == 0 {
				t.Fatal("control: nothing was written once the restriction was lifted, so the silence above proved nothing")
			}
		})
	}
}
