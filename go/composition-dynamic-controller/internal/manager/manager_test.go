package manager

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/ownership"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
)

func testProcess() Process {
	return Process{
		Config:                  &rest.Config{Host: "http://127.0.0.1:1"},
		Log:                     logging.NewNopLogger(),
		ProviderName:            "composition-dynamic-controller",
		ResyncInterval:          time.Minute,
		MinErrorRetryInterval:   time.Second,
		MaxErrorRetryInterval:   time.Minute,
		MaxErrorRetries:         5,
		GracefulShutdownTimeout: time.Second,
		Workers:                 1,
		// The timings every envtest here was written against (unstructured-runtime's defaults before
		// #660 made them a value); a test that asserts the timings sets its own.
		OwnershipTimings: ownership.Timings{LeaseDuration: 15 * time.Second, RenewDeadline: 10 * time.Second, RetryPeriod: 2 * time.Second},
	}
}

var (
	fireworks = schema.GroupVersionResource{Group: "composition.krateo.io", Version: "v1-0-0", Resource: "fireworksapps"}
	portals   = schema.GroupVersionResource{Group: "composition.krateo.io", Version: "v0-3-0", Resource: "portals"}
)

// A process hosting nothing, or one Kind x version twice, is refused before anything runs: two
// members for one Kind x version would reconcile it twice in one process, which is what the
// ownership Lease prevents across processes.
func TestBuild_RefusesNoMemberAndADuplicate(t *testing.T) {
	if _, err := Build(context.Background(), testProcess(), nil); err == nil {
		t.Fatal("no member: want an error")
	}
	_, err := Build(context.Background(), testProcess(), []Member{{GVR: fireworks}, {GVR: fireworks}})
	if err == nil || !strings.Contains(err.Error(), "hosted twice") {
		t.Fatalf("a duplicate member: want 'hosted twice', got %v", err)
	}
}

// Two members build two controllers, one per Kind x version (control for the duplicate arm above).
func TestBuild_OneControllerPerMember(t *testing.T) {
	t.Attr("okf-feature", "controller-pools")
	built, err := Build(context.Background(), testProcess(), []Member{{GVR: fireworks}, {GVR: portals}})
	if err != nil {
		t.Fatal(err)
	}
	if len(built) != 2 || built[0].Member.GVR != fireworks || built[1].Member.GVR != portals || built[0].Controller == built[1].Controller {
		t.Fatalf("want two distinct controllers for fireworksapps and portals, got %+v", built)
	}
}

// /readyz for the process is ready only when EVERY member is, and names the one that is not. Built
// controllers that have not run have not listed, so the first member is reported.
func TestReadiness_NamesTheMemberNotReady(t *testing.T) {
	built, err := Build(context.Background(), testProcess(), []Member{{GVR: fireworks}, {GVR: portals}})
	if err != nil {
		t.Fatal(err)
	}
	err = Readiness(built).ReadyzCheck(nil)
	if err == nil || !strings.Contains(err.Error(), fireworks.String()) {
		t.Fatalf("not-listed members: want an error naming %s, got %v", fireworks, err)
	}
}

// Run waits for its members no longer than they may take to drain and to release their Leases, so that the exit after
// it keeps its share of the pod's grace period. A negative drain waits for ever, as it always did.
func TestStopWait(t *testing.T) {
	t.Attr("okf-feature", "per-version-controller")
	for drain, want := range map[time.Duration]time.Duration{30 * time.Second: 40 * time.Second, 0: 10 * time.Second, -time.Second: -1} {
		if got := (Process{GracefulShutdownTimeout: drain}).stopWait(); got != want {
			t.Errorf("drain %s: stopWait = %s, want %s", drain, got, want)
		}
	}
}
