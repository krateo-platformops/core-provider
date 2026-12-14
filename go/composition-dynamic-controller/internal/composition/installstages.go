package composition

import (
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// statusFirstInstallStartedTime is status.firstInstallStartedTime (#925): when the controller first
// started a helm INSTALL for this composition (RFC3339), written once, in the same status write that
// records status.helmOperation with phase install. Never set by an upgrade or any other path.
//
// statusFirstInstalledTime is status.firstInstalledTime (#925): when the first install returned
// successfully (RFC3339), written once, in the same status write that records status.managed after
// the install.
//
// Both are write-once and carry no backfill: absent means "the first install predates tracking",
// which a reader renders as such. Like firstReadyTime they live in the status object itself, which
// every status write starts from, so no later write drops them. Both are reserved baseline status
// keys (core-provider's statusfields.go).
const (
	statusFirstInstallStartedTime = "firstInstallStartedTime"
	statusFirstInstalledTime      = "firstInstalledTime"
)

// stampOnce sets status.<field> to at (RFC3339, UTC) unless it is already set. It never overwrites.
func stampOnce(mg *unstructured.Unstructured, field string, at time.Time) {
	if v, found, _ := unstructured.NestedString(mg.Object, "status", field); found && v != "" {
		return
	}
	_ = unstructured.SetNestedField(mg.Object, at.UTC().Format(time.RFC3339), "status", field)
}

// stampFirstInstallStarted records when the first helm install started. Call it only on the path
// that starts a first install (no release exists yet), in memory, before the write that records
// status.helmOperation.
func stampFirstInstallStarted(mg *unstructured.Unstructured, at time.Time) {
	stampOnce(mg, statusFirstInstallStartedTime, at)
}

// stampFirstInstalled records when the first helm install returned successfully. Call it only after
// an install (never an upgrade) succeeded, in memory, before the write that records status.managed.
func stampFirstInstalled(mg *unstructured.Unstructured, at time.Time) {
	stampOnce(mg, statusFirstInstalledTime, at)
}

// stampInstallStart is Create's decision for status.firstInstallStartedTime, taken before the write
// that records helmOperation. Only a first install stamps it: a release that already exists is
// upgraded, not installed, and a retry of a failed first install (retry) is not the first start. It
// returns the time it stamped, zero when this path does not stamp.
func stampInstallStart(mg *unstructured.Unstructured, releaseExists, retry bool, started time.Time) time.Time {
	if releaseExists || retry {
		return time.Time{}
	}
	stampFirstInstallStarted(mg, started)
	return started
}

// stampInstallReturned is Create's decision for status.firstInstalledTime, taken once the install
// returned without error and before the write that records status.managed. installedHere is false for
// an upgrade, which stamps nothing. firstStarted is this pass's own start (zero when it did not start
// the install), re-applied write-once in case a status patch replaced mg with a stored copy without it.
func stampInstallReturned(mg *unstructured.Unstructured, installedHere bool, firstStarted, at time.Time) {
	if !installedHere {
		return
	}
	if !firstStarted.IsZero() {
		stampFirstInstallStarted(mg, firstStarted)
	}
	stampFirstInstalled(mg, at)
}
