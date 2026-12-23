package secretstatus

import (
	"bytes"
	"os"
	"testing"
)

// This package is a byte-for-byte twin of go/core-provider and go/chart-inspector internal/tools/secretstatus (the modules
// share no code, and the cdc image builds without core-provider). A copy that drifts is a copy whose
// rules differ. The test files are twins too.
func TestTwinOfCoreProviderSecretstatus(t *testing.T) {
	for _, f := range []string{"secretstatus.go", "secretstatus_test.go", "wrapguard_test.go"} {
		mine, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, dir := range []string{"../../../../core-provider/internal/tools/secretstatus/", "../../../../chart-inspector/internal/tools/secretstatus/"} {
			theirs, err := os.ReadFile(dir + f)
			if err != nil {
				t.Fatalf("the twin of %s cannot be read: %v", f, err)
			}
			if !bytes.Equal(mine, theirs) {
				t.Errorf("%s differs from %s%s; they must be identical (copy one over the other)", f, dir, f)
			}
		}
	}
}
