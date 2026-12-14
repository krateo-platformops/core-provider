package composition

import (
	"context"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// #925: status.firstInstallStartedTime / status.firstInstalledTime. Create's two decisions are the
// functions stampInstallStart and stampInstallReturned; isCreatePass drives them in Create's order:
// start before the helmOperation write, return only on a successful install.

func isStage(mg *unstructured.Unstructured, field string) string {
	v, _, _ := unstructured.NestedString(mg.Object, "status", field)
	return v
}

var (
	is0 = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	is1 = is0.Add(time.Minute)
	is2 = is0.Add(2 * time.Minute)
)

func isTS(t time.Time) string { return t.Format(time.RFC3339) }

// isCreatePass is one Create pass: releaseExists/retry as Create reads them, installOK whether the helm
// call returned without error (an upgrade when releaseExists and not retry).
func isCreatePass(mg *unstructured.Unstructured, releaseExists, retry, installOK bool, start, end time.Time) {
	firstStarted := stampInstallStart(mg, releaseExists, retry, start)
	installedHere := !releaseExists || retry
	if !installOK {
		return // Create returns the error before the status write that records managed
	}
	stampInstallReturned(mg, installedHere, firstStarted, end)
}

func TestInstallStages_FirstInstallSetsStartedAtStart(t *testing.T) {
	mg := compositionWithStatus(map[string]any{})
	stampInstallStart(mg, false, false, is0)
	if got := isStage(mg, statusFirstInstallStartedTime); got != isTS(is0) {
		t.Fatalf("firstInstallStartedTime %q, want %q", got, isTS(is0))
	}
	if got := isStage(mg, statusFirstInstalledTime); got != "" {
		t.Fatalf("firstInstalledTime %q set before the install returned", got)
	}
}

func TestInstallStages_SuccessfulInstallSetsInstalled(t *testing.T) {
	mg := compositionWithStatus(map[string]any{})
	isCreatePass(mg, false, false, true, is0, is1)
	if got := isStage(mg, statusFirstInstallStartedTime); got != isTS(is0) {
		t.Errorf("started %q, want %q", got, isTS(is0))
	}
	if got := isStage(mg, statusFirstInstalledTime); got != isTS(is1) {
		t.Errorf("installed %q, want %q", got, isTS(is1))
	}
}

func TestInstallStages_FailedFirstInstallSetsStartedNotInstalled(t *testing.T) {
	mg := compositionWithStatus(map[string]any{})
	isCreatePass(mg, false, false, false, is0, is1)
	if got := isStage(mg, statusFirstInstallStartedTime); got != isTS(is0) {
		t.Errorf("started %q, want %q", got, isTS(is0))
	}
	if got := isStage(mg, statusFirstInstalledTime); got != "" {
		t.Errorf("installed %q set by a failed install", got)
	}
}

func TestInstallStages_LaterSuccessAfterFailuresSetsInstalledThen(t *testing.T) {
	mg := compositionWithStatus(map[string]any{})
	isCreatePass(mg, false, false, false, is0, is0) // the first install fails
	isCreatePass(mg, true, true, true, is1, is2)    // the retry (installAgain) succeeds
	if got := isStage(mg, statusFirstInstallStartedTime); got != isTS(is0) {
		t.Errorf("started moved to %q, want the first start %q", got, isTS(is0))
	}
	if got := isStage(mg, statusFirstInstalledTime); got != isTS(is2) {
		t.Errorf("installed %q, want the later success %q", got, isTS(is2))
	}
}

// A retry of a first install that predates tracking (no started recorded) does not invent a start.
func TestInstallStages_RetryDoesNotSetStarted(t *testing.T) {
	mg := compositionWithStatus(map[string]any{})
	isCreatePass(mg, true, true, true, is1, is2)
	if got := isStage(mg, statusFirstInstallStartedTime); got != "" {
		t.Errorf("a retry set firstInstallStartedTime %q", got)
	}
	if got := isStage(mg, statusFirstInstalledTime); got != isTS(is2) {
		t.Errorf("installed %q, want %q", got, isTS(is2))
	}
}

func TestInstallStages_UpgradeNeverSetsOrChanges(t *testing.T) {
	t.Run("absent stays absent", func(t *testing.T) {
		mg := compositionWithStatus(map[string]any{})
		isCreatePass(mg, true, false, true, is1, is2) // Create over an existing release upgrades it
		for _, f := range []string{statusFirstInstallStartedTime, statusFirstInstalledTime} {
			if got := isStage(mg, f); got != "" {
				t.Errorf("an upgrade set %s %q", f, got)
			}
		}
	})
	t.Run("present is unchanged", func(t *testing.T) {
		mg := compositionWithStatus(map[string]any{statusFirstInstallStartedTime: isTS(is0), statusFirstInstalledTime: isTS(is0)})
		isCreatePass(mg, true, false, true, is1, is2)
		for _, f := range []string{statusFirstInstallStartedTime, statusFirstInstalledTime} {
			if got := isStage(mg, f); got != isTS(is0) {
				t.Errorf("an upgrade changed %s to %q", f, got)
			}
		}
	})
}

func TestInstallStages_ExistingValuesAreNeverOverwritten(t *testing.T) {
	mg := compositionWithStatus(map[string]any{statusFirstInstallStartedTime: isTS(is0), statusFirstInstalledTime: isTS(is0)})
	isCreatePass(mg, false, false, true, is1, is2)
	isCreatePass(mg, true, true, true, is1, is2)
	for _, f := range []string{statusFirstInstallStartedTime, statusFirstInstalledTime} {
		if got := isStage(mg, f); got != isTS(is0) {
			t.Errorf("%s overwritten: %q, want %q", f, got, isTS(is0))
		}
	}
}

// A status write that rebuilds status around the install (setStatus, which Create, Update and
// Observe all run) keeps both, as it keeps firstReadyTime.
func TestInstallStages_StatusRewritesKeepBoth(t *testing.T) {
	mg := compositionWithStatus(map[string]any{})
	isCreatePass(mg, false, false, true, is0, is1)
	h := &handler{}
	for _, record := range []bool{true, false} {
		if err := h.setStatus(context.Background(), mg, &statusManagerOpts{force: true, recordManaged: record,
			message: readyMessageAvailable, conditionType: ConditionTypeCreating}); err != nil {
			t.Fatal(err)
		}
		if isStage(mg, statusFirstInstallStartedTime) != isTS(is0) || isStage(mg, statusFirstInstalledTime) != isTS(is1) {
			t.Fatalf("recordManaged=%v dropped a stage time: %v", record, mg.Object["status"])
		}
	}
}
