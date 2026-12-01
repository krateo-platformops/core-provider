package chartrepo

import (
	"bytes"
	"os"
	"testing"
)

// This package is a byte-for-byte twin of go/core-provider/pkg/chartrepo (the two modules share no
// code, and the cdc image builds without core-provider). The host-matching and namespace-opt-in rules
// are a security boundary: a copy that drifts is a copy whose rule differs. The test files are twins
// too, so a rule is tested identically on both sides.
func TestTwinOfCoreProviderPullsecret(t *testing.T) {
	for _, f := range []string{"chartrepo.go", "chartrepo_test.go"} {
		mine, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		theirs, err := os.ReadFile("../../../../core-provider/pkg/chartrepo/" + f)
		if err != nil {
			t.Fatalf("the core-provider twin of %s cannot be read: %v", f, err)
		}
		if !bytes.Equal(mine, theirs) {
			t.Errorf("%s differs from go/core-provider/pkg/chartrepo/%s; they must be identical (copy one over the other)", f, f)
		}
	}
}
