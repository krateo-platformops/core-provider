package pullsecret

import (
	"bytes"
	"os"
	"testing"
)

// This package is a byte-for-byte twin of go/core-provider/pkg/pullsecret (the two modules share no
// code, and the cdc image builds without core-provider). The host-matching and namespace-opt-in rules
// are a security boundary: a copy that drifts is a copy whose rule differs. The test files are twins
// too, so a rule is tested identically on both sides.
func TestTwinOfCoreProviderPullsecret(t *testing.T) {
	for _, f := range []string{"pullsecret.go", "pullsecret_test.go", "reference.go", "reference_test.go"} {
		mine, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		theirs, err := os.ReadFile("../../../../core-provider/pkg/pullsecret/" + f)
		if err != nil {
			t.Fatalf("the core-provider twin of %s cannot be read: %v", f, err)
		}
		if !bytes.Equal(mine, theirs) {
			t.Errorf("%s differs from go/core-provider/pkg/pullsecret/%s; they must be identical (copy one over the other)", f, f)
		}
	}
}
