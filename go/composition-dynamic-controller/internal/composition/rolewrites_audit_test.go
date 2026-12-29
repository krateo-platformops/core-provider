package composition

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Whoever makes an installer of the derived roles gives it the recording client, so no write to them goes without an
// audit record. Owns only reads.
func TestDerivedRoleWritesAreRecorded(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile(`(?m)rbac\.NewRBACInstaller\(.*$`).FindAllString(string(src), -1) {
			n++
			if !strings.HasPrefix(m, "rbac.NewRBACInstaller(h.audit.RoleClient(dyn, mg))") && !strings.HasPrefix(m, "rbac.NewRBACInstaller(dyn).Owns(") {
				t.Errorf("%s: %s", f, m)
			}
		}
	}
	if n < 6 {
		t.Errorf("found %d installers, want at least 6: the pattern no longer matches", n)
	}
}
