package cdreason

import (
	"testing"

	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
)

// ReadyVerdict is how a consumer outside this package (the "definition refused" log line) reads a
// reason's class. A reason string written under two writers must carry one verdict, or the lookup
// would have no answer for it; every listed Ready reason must be found, with its own verdict.
func TestReadyReasonVerdictIsUnambiguous(t *testing.T) {
	ready := 0
	for _, r := range Table() {
		if r.Type() != rtv1.TypeReady {
			continue
		}
		ready++
		got, ok := ReadyVerdict(r.String())
		if !ok || got != r.ParentVerdict() {
			t.Errorf("ReadyVerdict(%q) = %q, %v; the registry row says %q", r.String(), got, ok, r.ParentVerdict())
		}
	}
	if ready == 0 {
		t.Fatal("no Ready reasons were visited")
	}
	if v, ok := ReadyVerdict(ReasonValuesSchemaMissing); !ok || v != Failed {
		t.Errorf("ValuesSchemaMissing = %q, %v; want failed", v, ok)
	}
	if v, ok := ReadyVerdict(string(rtv1.ReasonCreating)); !ok || v != Converging {
		t.Errorf("Creating = %q, %v; want converging", v, ok)
	}
	if _, ok := ReadyVerdict("NoSuchReason"); ok {
		t.Error("an unlisted reason has a verdict")
	}
	if _, ok := ReadyVerdict(string(rtv1.ReasonReconcileSuccess)); ok {
		t.Error("a Synced reason has a Ready verdict")
	}
}
