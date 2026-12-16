package rbac

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// provenance.go is the same block of code here (package rbac) and in core-provider's granter
// (go/core-provider/internal/tools/rbacgrant, package rbacgrant): identical but for the package clause. The
// modules import neither each other nor a shared package, so this test reads the other copy by repo-relative
// path and fails when they differ. core-provider carries the mirror test.
func TestProvenanceIsTheGranterCopy(t *testing.T) {
	mine, err := os.ReadFile("provenance.go")
	require.NoError(t, err)
	theirs, err := os.ReadFile("../../../../core-provider/internal/tools/rbacgrant/provenance.go")
	require.NoError(t, err)
	norm := func(b []byte) string {
		return strings.Replace(string(b), "package rbacgrant\n", "package rbac\n", 1)
	}
	require.Equal(t, norm(theirs), string(mine), "provenance.go differs from core-provider's copy: change both")
}
