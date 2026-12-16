package rbacgrant

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// provenance.go is the same block of code in the cdc (go/composition-dynamic-controller/internal/tools/rbac,
// package rbac) and here (package rbacgrant): identical but for the package clause. The modules import neither
// each other nor a shared package, so this test reads the other copy by repo-relative path, as
// TestOwnerLabelMatchesTheCDC does, and fails when they differ. The cdc carries the mirror test.
func TestProvenanceIsTheCDCsCopy(t *testing.T) {
	mine, err := os.ReadFile("provenance.go")
	require.NoError(t, err)
	theirs, err := os.ReadFile("../../../../composition-dynamic-controller/internal/tools/rbac/provenance.go")
	require.NoError(t, err)
	norm := func(b []byte) string {
		return strings.Replace(string(b), "package rbacgrant\n", "package rbac\n", 1)
	}
	require.Equal(t, string(theirs), norm(mine), "provenance.go differs from the composition-dynamic-controller's copy: change both")
}
