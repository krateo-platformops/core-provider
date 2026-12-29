package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/auditrec"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/manager"
)

// The kubelet ends the process cdc.terminationGracePeriodSeconds after SIGTERM. The drain the chart sets, the release
// of the Leases and every limit of the exit must fit into it, and the audit records are given 15 seconds. A dedicated
// controller and a pool run with the same limits and the same values.
func TestExitFitsIntoTheGracePeriod(t *testing.T) {
	t.Attr("okf-feature", "audit-records")
	raw, err := os.ReadFile(filepath.Join("..", "..", "helm", "core-provider", "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		CDC struct {
			TerminationGracePeriodSeconds int               `json:"terminationGracePeriodSeconds"`
			Env                           map[string]string `json:"env"`
		} `json:"cdc"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	drain, err := time.ParseDuration(values.CDC.Env["COMPOSITION_CONTROLLER_GRACEFUL_SHUTDOWN_TIMEOUT"])
	if err != nil {
		t.Fatalf("the chart sets no drain: %v", err)
	}
	limits := auditrec.DefaultExitLimits
	grace := time.Duration(values.CDC.TerminationGracePeriodSeconds) * time.Second
	if need := drain + manager.StopMargin + limits.Total(); grace <= need {
		t.Errorf("cdc.terminationGracePeriodSeconds is %s, and the exit takes up to %s (drain %s, leases %s, exit %s)",
			grace, need, drain, manager.StopMargin, limits.Total())
	}
	if limits.Audit != 15*time.Second || limits.Settle <= 0 || limits.Signal <= 0 {
		t.Errorf("limits %+v, want 15s for the audit records and a limit for every other step", limits)
	}
}
