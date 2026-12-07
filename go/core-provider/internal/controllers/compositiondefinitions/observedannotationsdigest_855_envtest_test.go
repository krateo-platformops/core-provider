//go:build envtest

package compositiondefinitions

import (
	"context"
	"errors"
	"strings"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/plumbing/conditions"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// core-provider#855 through provider-runtime's own reconciler and the real connector (the harness of
// #644): status.observedGeneration and status.observedAnnotationsDigest are what the runtime wrote in
// the same status write as Ready, and Observe's ExternalObservation.GenerationNotObserved decides only
// whether the generation is recorded.

// digestOf is the digest stamped on the definition, and the digest of its live annotations.
func (d *cd644) digestOf() (stamped, live string) {
	d.t.Helper()
	cd := d.cd()
	return cd.Status.ObservedAnnotationsDigest, conditions.JudgedAnnotationsDigest(cd.GetAnnotations())
}

// wantJudged asserts a pass the runtime counted as judged: the generation recorded and the digest of the
// annotations the pass read stamped.
func (d *cd644) wantJudged(when string, ready string) {
	d.t.Helper()
	gen := d.cd().Generation
	d.want(when, gen, gen, ready)
	if stamped, live := d.digestOf(); stamped == "" || stamped != live {
		d.t.Errorf("%s: observedAnnotationsDigest %q, want the digest of the live annotations %q", when, stamped, live)
	}
}

// refuseCRDReads makes every read of a CustomResourceDefinition through the manager's client fail.
func refuseCRDReads(k *kube644) {
	k.onGet(func(o client.Object) error {
		if _, ok := o.(*apiextensionsv1.CustomResourceDefinition); ok {
			return errors.New("crd read refused")
		}
		return nil
	})
}

// The five Observe paths that refuse with a Ready of their own and return it through ReadyAssessed, an
// Observe ERROR: provider-runtime before v1.34.0 recorded nothing on one, and core-provider wrote the
// field itself. Each must still end with observedGeneration == metadata.generation (the #644 regression
// check) and the digest stamped, in the status the apiserver SERVED.
func TestEnvtest_855_RefusalPathsAreJudged(t *testing.T) {
	e := start644(t)
	for _, tc := range []struct {
		name, chart string
		to          func(*cd644)
		ready       string
	}{
		{"observeWithoutChart: never reconciled, chart unreadable", "", nil, "False/ChartUnreadable"},
		{"observeWithoutChart: CRD unreadable, chart unreadable", "crdunread855", func(d *cd644) {
			refuseCRDReads(e.kube)
			d.repoint("9.9.9")
		}, "False/ChartUnreadable"},
		{"valuesSchemaMissing", "schemaless855", func(d *cd644) { d.bump("2.0.0", noSchema644) }, "False/ValuesSchemaMissing"},
		{"schemaContradiction", "contradict855", func(d *cd644) { d.bump("2.0.0", contradicting644) }, "False/SchemaDefaultContradiction"},
		{"derivedNameRefusal", "derivedname855", func(d *cd644) {
			d.bump("2.0.0-"+strings.Repeat("a", 45), `{"type":"object"}`)
		}, "False/DerivedNameTooLong"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer e.kube.onGet(nil)
			if tc.to == nil {
				// A definition that never reconciled: nothing on status, and a chart the registry 404s.
				d := e.define(t, "never855", "never855", nil)
				for i := 0; i < 2; i++ {
					_, _ = d.pass()
				}
				d.wantJudged("refused", tc.ready)
				return
			}
			d := e.settled(t, tc.chart)
			d.wantJudged("at rest", "True/Available")
			tc.to(d)
			d.want("edited, not reconciled", 2, 1, "True/Available")
			_, _ = d.pass()
			d.wantJudged("refused", tc.ready)
		})
	}
}

// Paused with a spec change pending: the runtime writes Ready=Unknown/ReconcilePaused and records the
// generation in the same write (the pause is that spec's verdict); the digest names the annotations.
// Resumed, the next passes judge the spec and Ready returns to True.
func TestEnvtest_855_PausedWithASpecChangePending(t *testing.T) {
	e := start644(t)
	d := e.settled(t, "paused855")
	d.wantJudged("at rest", "True/Available")
	d.annotate(map[string]string{"krateo.io/paused": "true"})
	d.bump("2.0.0", `{"type":"object"}`)
	if _, err := d.pass(); err != nil {
		t.Fatal(err)
	}
	d.wantJudged("paused, spec edited", "Unknown/ReconcilePaused")
	if got := d.cond("Synced"); got != "False/ReconcilePaused" {
		t.Errorf("Synced = %s, want False/ReconcilePaused", got)
	}
	d.annotate(map[string]string{"krateo.io/paused": ""})
	d.rest(6)
	d.wantJudged("resumed", "True/Available")
}

// Paused with NO spec change pending keeps Ready as it was (the verdict still describes the spec), says
// ReconcilePaused on Synced, and stamps the digest of the annotations the pause was judged with.
func TestEnvtest_855_PausedWithNoEditKeepsReady(t *testing.T) {
	e := start644(t)
	d := e.settled(t, "pausedkeep855")
	d.annotate(map[string]string{"krateo.io/paused": "true"})
	for i := 0; i < 2; i++ {
		if _, err := d.pass(); err != nil {
			t.Fatal(err)
		}
		d.wantJudged("paused, nothing pending", "True/Available")
		if got := d.cond("Synced"); got != "False/ReconcilePaused" {
			t.Fatalf("premise: Synced = %s, want False/ReconcilePaused", got)
		}
	}
	d.annotate(map[string]string{"krateo.io/paused": ""})
	d.rest(5)
	d.wantJudged("resumed", "True/Available")
}

// An invalid policy annotation: Ready=False with the reason of the policy report, stamped; fixed, the
// runtime retracts its own reason and the next Observe sets Ready.
func TestEnvtest_855_InvalidPolicies(t *testing.T) {
	e := start644(t)
	for _, tc := range []struct{ name, chart, key, ready string }{
		{"management policy", "policymgmt855", "krateo.io/management-policy", "False/ManagementPolicyInvalid"},
		{"deletion policy", "policydel855", "krateo.io/deletion-policy", "False/DeletionPolicyInvalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := e.settled(t, tc.chart)
			d.annotate(map[string]string{tc.key: "not-a-policy"})
			if _, err := d.pass(); err != nil {
				t.Fatal(err)
			}
			d.wantJudged("invalid", tc.ready)
			d.annotate(map[string]string{tc.key: ""})
			d.rest(6)
			d.wantJudged("fixed", "True/Available")
		})
	}
}

// A Ready that changed without a verdict clears the stamp (the stored one would describe a Ready that
// is gone); the next judged pass stamps again.
func TestEnvtest_855_ReadyWithoutAVerdictClearsTheDigest(t *testing.T) {
	e := start644(t)
	d := e.settled(t, "cleared855")
	d.wantJudged("at rest", "True/Available")
	refuseCRDReads(e.kube)
	if _, err := d.pass(); err == nil {
		t.Fatal("premise: the pass must fail")
	}
	e.kube.onGet(nil)
	if got := d.cond("Ready"); got != "Unknown/NotObserved" {
		t.Fatalf("premise: Ready = %s (%q), want Unknown/NotObserved", got, d.message("Ready"))
	}
	if stamped, _ := d.digestOf(); stamped != "" {
		t.Errorf("observedAnnotationsDigest = %q after a Ready that changed without a verdict, want it cleared", stamped)
	}
	d.rest(6)
	d.wantJudged("recovered", "True/Available")
}

// A drift path that has no earlier Ready to keep says Ready=False/Creating "update pending": a Ready that
// is not a judgment of the spec, so Observe sets GenerationNotObserved and the generation stays behind,
// although the runtime's own rule (Ready is not True) would have recorded it. The digest is stamped.
func TestEnvtest_855_UpdatePendingWithNoEarlierReadyRecordsNoGeneration(t *testing.T) {
	e := start644(t)
	d := e.settled(t, "pending855")
	cd := d.cd()
	var kept []rtv1.Condition
	for _, c := range cd.Status.Conditions {
		if c.Type != rtv1.TypeReady {
			kept = append(kept, c)
		}
	}
	cd.Status.Conditions = kept
	if err := e.c.cl.Status().Update(context.Background(), cd); err != nil {
		t.Fatal(err)
	}
	d.edit(func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
		n := int32(9)
		cd.Spec.Controller = &compositiondefinitionsv1alpha1.ControllerConfig{Workers: &n}
	})
	if _, err := d.pass(); err != nil {
		t.Fatal(err)
	}
	d.want("update pending, no earlier Ready", 2, 1, "False/Creating")
	if stamped, live := d.digestOf(); stamped != live {
		t.Errorf("observedAnnotationsDigest %q, want %q: the digest is stamped whether or not the generation is", stamped, live)
	}
	d.rest(6)
	d.wantJudged("applied", "True/Available")
}

// The regression for the v1.34.0 bump, with every resourceVersion named: Observe's live re-read must not
// change the resourceVersion or the generation of the object the runtime holds (provider-runtime#192,
// Decision 2026-12-07; DELIBERATE contract change from the characterization this test was, which pinned
// the opposite: the live resourceVersion reached the write, the write succeeded, and a verdict about
// generation 2 was stored beside observedGeneration 1; stored r267 g2 observedGeneration 1 from cache r237 g1).
//
// The stalled cache object is a deep copy of a REAL old read (resourceVersion r1, generation 1), as in
// production. The pass does not hold the live object, so Observe judges nothing and writes nothing
// externally: it returns a Conflict, which the runtime turns into a requeue with no status write (provider-runtime
// v1.34.0 reconciler.go:1405-1408). The stored object keeps its resourceVersion and status (no mismatch is
// persisted, nothing ahead, the CRD v2-0-0 is not applied by it), and the pass from a caught-up cache
// records the live generation.
func TestEnvtest_855_LaggingCacheStatusWriteCarriesTheLiveResourceVersion(t *testing.T) {
	e := start644(t)
	d := e.settled(t, "lagrv855")
	stale := d.cd()
	d.bump("2.0.0", `{"type":"object"}`)
	live := d.cd()
	if stale.ResourceVersion == live.ResourceVersion || stale.Generation == live.Generation {
		t.Fatalf("premise: the cache object must be an older read: r%s g%d vs live r%s g%d",
			stale.ResourceVersion, stale.Generation, live.ResourceVersion, live.Generation)
	}
	e.kube.lag(stale)
	_, err := d.pass()
	e.kube.lag(nil)
	after := d.cd()
	t.Logf("cache r%s g%d, live before r%s g%d, stored after r%s g%d observedGeneration %d, pass error: %v",
		stale.ResourceVersion, stale.Generation, live.ResourceVersion, live.Generation, after.ResourceVersion, after.Generation, after.Status.ObservedGeneration, err)
	if err != nil {
		t.Fatalf("the pass from the stale cache r%s ends in the runtime's requeue, not an error: %v", stale.ResourceVersion, err)
	}
	if after.ResourceVersion != live.ResourceVersion {
		t.Errorf("the stored object moved r%s -> r%s: the conflicting pass persisted something", live.ResourceVersion, after.ResourceVersion)
	}
	if after.Status.ObservedGeneration != stale.Generation || after.Status.ObservedGeneration > after.Generation {
		t.Errorf("stored observedGeneration = %d, want it unchanged at %d, beside generation %d", after.Status.ObservedGeneration, stale.Generation, after.Generation)
	}
	if got := after.Status.ApiVersion; strings.HasSuffix(got, "/v2-0-0") {
		t.Errorf("status.apiVersion = %s: a verdict about the live spec was persisted beside the old generation", got)
	}
	d.rest(4)
	d.want("caught up", live.Generation, live.Generation, "True/Available")
	if got := d.cd().Status.ApiVersion; !strings.HasSuffix(got, "/v2-0-0") {
		t.Errorf("status.apiVersion = %s after the caught-up pass", got)
	}
}
