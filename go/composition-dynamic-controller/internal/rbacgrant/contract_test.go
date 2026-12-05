package rbacgrant

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	repoRoot = "../../../.."
	docPath  = repoRoot + "/docs/design/rbac-grant-contract.md"
)

// The document is the shared source (core-provider mirrors it later), so every literal here must be
// on its page.
func TestContractMatchesTheDocument(t *testing.T) {
	raw, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	for _, lit := range []string{
		AnnotationGrantDigest, AnnotationGrantState, AnnotationGrantMessage,
		GrantStateGranted, GrantStateRefused, HeartbeatLeaseName, MarkerClusterRoleSuffix,
		"grant-digest", "64 characters",
	} {
		if !strings.Contains(doc, lit) {
			t.Errorf("%q is not in %s", lit, docPath)
		}
	}
	// Control: the check can fail.
	if strings.Contains(doc, "rbac.krateo.io/not-a-real-key") {
		t.Fatal("control: an absent literal was found, so the scan proves nothing")
	}
}

func TestDigestAndStateFormat(t *testing.T) {
	good := strings.Repeat("ab01", 16)
	for s, want := range map[string]bool{
		good: true, "": false, strings.ToUpper(good): false, good[:63]: false, good + "0": false,
		"sha256:" + good: false,
	} {
		if got := ValidDigest(s); got != want {
			t.Errorf("ValidDigest(%q) = %v, want %v", s, got, want)
		}
	}
	if !ValidState("Granted") || !ValidState("Refused") || ValidState("granted") || ValidState("") {
		t.Error("ValidState accepts or rejects the wrong values")
	}
}

// TestNoGrantEmitterYet makes PR 1's claim true and keeps it true: no non-test Go source in either
// module writes the grant reasons or the marker. conditionreason.go (the registry) and this package are
// the only files allowed to name them. PR 4 (the wait path) changes this test on purpose.
func TestNoGrantEmitterYet(t *testing.T) {
	needles := []string{
		"RBACGrantPending", "RBACGrantRefused", "RBACGrantorUnavailable",
		"ReasonRBACGrant", `"GrantPending"`, `"GrantRefused"`, `"GrantorUnavailable"`,
		"rbac.krateo.io/grant-", "core-provider-rbac-granter", "internal/rbacgrant",
	}
	allowed := map[string]bool{
		"go/composition-dynamic-controller/internal/conditionreason/conditionreason.go": true,
	}
	scanned, controlHits := 0, 0
	for _, mod := range []string{"go/composition-dynamic-controller", "go/core-provider"} {
		root := filepath.Join(repoRoot, mod)
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if n := d.Name(); n == "vendor" || n == "testdata" || n == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, _ := filepath.Rel(repoRoot, path)
			rel = filepath.ToSlash(rel)
			scanned++
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			var hit []string
			for _, n := range needles {
				if strings.Contains(string(b), n) {
					hit = append(hit, n)
				}
			}
			if rel == "go/composition-dynamic-controller/internal/rbacgrant/contract.go" {
				controlHits += len(hit)
				return nil
			}
			// PR 2 (the granter in shadow mode): core-provider's mirror of the contract constants may
			// name the marker keys, the Lease and the cdc package path (it says it mirrors it). It may NOT
			// name a reason: shadow mode emits no condition.
			if rel == "go/core-provider/internal/tools/rbacgrant/contract.go" {
				controlHits += len(hit)
				for _, n := range needles[:7] {
					if strings.Contains(string(b), n) {
						t.Errorf("%s names the reason %q: shadow mode emits no condition", rel, n)
					}
				}
				return nil
			}
			if allowed[rel] {
				controlHits += len(hit)
				return nil
			}
			if len(hit) > 0 {
				t.Errorf("%s names %v: nothing may emit the grant reasons or the marker until #812 PR 4", rel, hit)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if scanned < 100 {
		t.Fatalf("scanned only %d files: the walk is not measuring both modules", scanned)
	}
	if controlHits == 0 {
		t.Fatal("control: the needles matched nothing in the two files that declare them, so a zero elsewhere says nothing")
	}
}
