package compositiondefinitions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/core-provider/internal/tools/writtenby"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

// The Unavailable split's invariant: a status write of THIS core-provider that carries its writtenBy
// stamp also re-asserts Ready in the same write. A reader tells the two meanings of Unavailable apart by
// status.writtenBy.version, so an older release's permanent Unavailable must never sit under a newer
// stamp. A pass that keeps the stored Ready (a held chart fetch) therefore leaves the stored stamp.

func writtenByHarness(t *testing.T, status int, expired bool, storedReady func() (reason string)) (cd *compositiondefinitionsv1alpha1.CompositionDefinition, oldStamp, newStamp compositiondefinitionsv1alpha1.WrittenBy) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	t.Cleanup(srv.Close)
	h := newGraceHarness(t)
	oldStamp = writtenby.New("2.13.100", "old")
	newStamp = writtenby.New("2.13.200", "new")
	h.cd.Spec.Chart = &compositiondefinitionsv1alpha1.ChartInfo{Url: srv.URL + "/c-1.0.0.tgz", Version: "1.0.0"}
	if err := h.kc.Update(context.Background(), h.cd); err != nil {
		t.Fatal(err)
	}
	switch storedReady() {
	case "Unavailable":
		h.cd.SetConditions(cdreason.Unavailable.WithMessage("an older release's permanent cause"))
	default:
		h.cd.SetConditions(cdreason.Available.Condition())
	}
	stamp := oldStamp
	h.cd.Status.WrittenBy = &stamp
	if err := h.kc.Status().Update(context.Background(), h.cd); err != nil {
		t.Fatal(err)
	}
	e := h.external()
	e.apiReader, e.mgmtDynamic = h.kc, dynfake.NewSimpleDynamicClient(scheme(t))
	e.client, e.log, e.pluralizer = k8sfake.NewSimpleClientset(), logging.NewNopLogger(), notFoundPluralizer{}
	e.writtenBy = newStamp
	ctx := context.Background()
	if expired {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, time.Now().Add(-time.Second))
		defer cancel()
	}
	// Connect's job: remember the stamp as stored, then stamp the object the runtime hands over.
	e.storedStamp = h.cd.Status.WrittenBy.DeepCopy()
	writtenby.Set(h.cd, newStamp)
	_, _ = e.Observe(ctx, h.cd)
	return h.cd, oldStamp, newStamp
}

func TestWrittenBy_HeldPassKeepsTheStoredStampWithTheStoredReady(t *testing.T) {
	// A retryable failure held within its grace keeps Ready as it is: Observe decides nothing about it,
	// so the stamp must stay the stored one, or an older Unavailable would carry this release's name.
	cd, oldStamp, _ := writtenByHarness(t, http.StatusOK, true, func() string { return "Unavailable" })
	if cd.Status.ChartFetch == nil {
		t.Fatalf("premise: the pass must have been a held chart fetch; chartFetch is absent, Ready = %s", readyReason(cd))
	}
	if got := readyReason(cd); got != "False/Unavailable" {
		t.Fatalf("premise: Ready = %s, want the stored False/Unavailable kept", got)
	}
	if cd.Status.WrittenBy == nil || *cd.Status.WrittenBy != oldStamp {
		t.Errorf("status.writtenBy = %+v on a pass that kept the stored Ready, want the stored %+v", cd.Status.WrittenBy, oldStamp)
	}
}

// A refused add (a held version and no room) is ServedVersionRefused, a failure, and not Unavailable,
// which now means transient.
func TestServedVersionAddReady_RefusedIsServedVersionRefused(t *testing.T) {
	cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
	servedVersionAddReady(cd, servedVersionAddPlan{tooLarge: &servedVersionAddTooLarge{}}, schema.GroupVersionResource{Version: "v2", Resource: "fireworksapps"})
	if got := readyReason(cd); got != "False/ServedVersionRefused" {
		t.Fatalf("Ready = %s, want False/ServedVersionRefused", got)
	}
}

func TestWrittenBy_APassThatAssertsReadyCarriesTheNewStamp(t *testing.T) {
	// A 404 is decided by this pass: Ready=False/ChartUnreadable is written in the same status write.
	cd, _, newStamp := writtenByHarness(t, http.StatusNotFound, false, func() string { return "Unavailable" })
	if got := readyReason(cd); got != "False/ChartUnreadable" {
		t.Fatalf("premise: Ready = %s, want False/ChartUnreadable", got)
	}
	if cd.Status.WrittenBy == nil || *cd.Status.WrittenBy != newStamp {
		t.Errorf("status.writtenBy = %+v on a pass that decided Ready, want %+v", cd.Status.WrittenBy, newStamp)
	}
}
