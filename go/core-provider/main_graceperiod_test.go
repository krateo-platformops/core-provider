package main

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	coretelemetry "github.com/krateo-platformops/core-provider/internal/tools/telemetry"
)

// leaseRelease is controller-runtime's default renew deadline, which bounds the release of the leader election Lease.
const leaseRelease = 10 * time.Second

// The kubelet ends the process terminationGracePeriodSeconds after SIGTERM. The manager's drain, the release of the
// Lease and every limit of the exit must fit into it, and the audit records are given 15 seconds.
func TestExitFitsIntoTheGracePeriod(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	raw, err := os.ReadFile(filepath.Join("..", "..", "helm", "core-provider", "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		TerminationGracePeriodSeconds int `json:"terminationGracePeriodSeconds"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	limits := coretelemetry.DefaultExitLimits
	grace := time.Duration(values.TerminationGracePeriodSeconds) * time.Second
	if need := managerDrain + leaseRelease + limits.Total(); grace <= need {
		t.Errorf("terminationGracePeriodSeconds is %s, and the exit takes up to %s (drain %s, lease %s, exit %s)",
			grace, need, managerDrain, leaseRelease, limits.Total())
	}
	if limits.Audit != 15*time.Second || limits.Settle <= 0 || limits.Signal <= 0 {
		t.Errorf("limits %+v, want 15s for the audit records and a limit for every other step", limits)
	}
}

// run sets each step of the exit up, and gives the Gate to the clients. Each step is tested where it is; that they are
// joined shows only here, because run needs a cluster.
func TestExit_RunSetsUpEveryStep(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		`(?m)^\texit := &coretelemetry\.Exit\{Limits: coretelemetry\.DefaultExitLimits, .*Gate: writegate\.Process, Logs: logsShutdown\}$`,
		`(?m)^\tdefer exit\.Run\(\)$`,
		`(?m)^\texit\.Metrics = telemetryShutdown$`,
		`(?m)^\twritegate\.Process\.Install\(cfg\)$`,
		`(?m)^\texit\.Audit = auditExport$`,
		`(?m)^\t\tGracefulShutdownTimeout: +ptr\.To\(managerDrain\),$`,
	} {
		if !regexp.MustCompile(line).Match(src) {
			t.Errorf("main.go has no line %s", line)
		}
	}
}
