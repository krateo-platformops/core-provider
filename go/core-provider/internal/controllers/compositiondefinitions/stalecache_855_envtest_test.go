//go:build envtest

package compositiondefinitions

import (
	"context"
	"errors"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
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

// core-provider#871: no judgment without a verified-fresh object. When Observe's live read itself FAILS, the
// freshness check cannot run; before this, Observe fell back to the cached object and Create/Update acted on
// it (the CRD, the Deployment, the RBAC, the authn mapping) before the runtime's status write conflicted.
// Now Observe returns the read error, so the pass makes no external write. A definition gone from the API
// server (NotFound) is answered as the runtime's "not the live object" Conflict: a silent requeue.
//
// Same bench as above: a settled definition whose controller was deleted, so a pass that is allowed to act
// has work to do on the cached object, and the cache lags a restriction (a pause) only the live object has.
// CONTROL: with the reader healthy again and the restriction lifted, the same definition writes.
func TestEnvtest_871_FailedLiveReadMakesNoJudgment(t *testing.T) {
	notFound := apierrors.NewNotFound(schema.GroupResource{Group: "core.krateo.io", Resource: "compositiondefinitions"}, "contents")
	for _, tc := range []struct {
		name    string
		failure error
		// requeue: the runtime's silent requeue (no error, nothing persisted), not an error pass
		requeue bool
	}{
		{"the read errors", errors.New("injected live read failure"), false},
		{"the definition is gone", notFound, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := start642(t)
			c.installAuthnCRD(t, true)
			b := newBench642(t, c, c)
			b.settle(5)
			cached := b.cd()
			lag := b.lagging()
			b.annotate(map[string]string{"krateo.io/paused": "true"})
			live := b.cd()
			if cached.ResourceVersion == live.ResourceVersion || cached.GetAnnotations()["krateo.io/paused"] != "" {
				t.Fatalf("premise: the cache must be an older read without the pause: r%s vs r%s", cached.ResourceVersion, live.ResourceVersion)
			}
			c.deleteMapping(t, self642Name)
			if err := c.cl.DeleteAllOf(context.Background(), &appsv1.Deployment{}, client.InNamespace(self642NS)); err != nil {
				t.Fatal(err)
			}
			c.takeAll()

			reader := &reader644{Reader: c.cl, fail: tc.failure}
			b.ext.apiReader = reader
			lag.lag(cached)
			_, err := b.pass()
			if lag.served == 0 {
				t.Fatal("premise: the runtime never read the definition from the lagging cache")
			}
			if tc.requeue && err != nil {
				t.Errorf("a definition gone from the API server ends in the runtime's silent requeue, got %v", err)
			}
			if !tc.requeue && err == nil {
				t.Error("a failed live read is an Observe error: the runtime requeues it with backoff")
			}
			if w := c.takeAll(); len(w) != 0 {
				t.Errorf("a pass that could not verify the object was live wrote externally: %v", w)
			}
			if got := b.cd(); got.ResourceVersion != live.ResourceVersion {
				t.Errorf("the definition moved r%s -> r%s: the unverified pass persisted something", live.ResourceVersion, got.ResourceVersion)
			}

			// CONTROL: the read answers and the restriction is lifted: the same definition writes.
			reader.mu.Lock()
			reader.fail = nil
			reader.mu.Unlock()
			lag.lag(nil)
			b.annotate(map[string]string{"krateo.io/paused": ""})
			for i := 0; i < 3; i++ {
				_, _ = b.pass()
			}
			if w := c.takeAll(); len(w) == 0 {
				t.Fatal("control: nothing was written once the read answered, so the silence above proved nothing")
			}
		})
	}
}
