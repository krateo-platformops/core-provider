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

// TestGrantReasonsAreEmittedOnlyFromTheWaitPath narrows PR 1's "nothing emits the grant reasons" to what
// is true since PR 4: the cdc IS the emitter, from one file. Only the wait path
// (internal/composition/grantwait.go) may name a grant reason or the marker; the registry that declares
// the reasons and this package are the definitions; main.go may import this package, to read the
// flag, and may not name a reason. A second emitter, an emission added to the self-grant path, or a
// reason named from anywhere else fails here. go/core-provider is held to the old rule until the
// granter's PR (it writes the marker, never a reason).
func TestGrantReasonsAreEmittedOnlyFromTheWaitPath(t *testing.T) {
	reasons := []string{
		"RBACGrantPending", "RBACGrantRefused", "RBACGrantorUnavailable",
		"ReasonRBACGrant", `"GrantPending"`, `"GrantRefused"`, `"GrantorUnavailable"`,
		"GrantNotSettled",
	}
	contract := []string{"rbac.krateo.io/grant-", "core-provider-rbac-granter", "internal/rbacgrant"}
	const (
		registry = "go/composition-dynamic-controller/internal/conditionreason/conditionreason.go"
		waitPath = "go/composition-dynamic-controller/internal/composition/grantwait.go"
		flagMain = "go/composition-dynamic-controller/main.go"
		// the cdc's own child rollup READS a child's Ready=Unknown/GrantNotSettled (it emits nothing).
		rollup = "go/composition-dynamic-controller/internal/composition/childhealth.go"
		// PR 2 (the granter in shadow mode): core-provider's mirror of the contract constants may name the
		// marker keys, the Lease and the cdc package path (it says it mirrors it). It may NOT name a reason:
		// shadow mode emits no condition.
		mirror = "go/core-provider/internal/tools/rbacgrant/contract.go"
		pkgDir = "go/composition-dynamic-controller/internal/rbacgrant/"
	)
	// May this file name this needle?
	allowed := func(rel, needle string, isReason bool) bool {
		switch {
		case rel == registry:
			return isReason
		case strings.HasPrefix(rel, pkgDir):
			return true
		case rel == waitPath:
			return true
		case rel == flagMain:
			return !isReason && needle == "internal/rbacgrant"
		case rel == rollup:
			return isReason && needle == "GrantNotSettled"
		case rel == mirror:
			return !isReason
		}
		return false
	}
	scanned, controlHits, emitterHits := 0, 0, map[string]bool{}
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
			for _, group := range []struct {
				needles  []string
				isReason bool
			}{{reasons, true}, {contract, false}} {
				for _, n := range group.needles {
					if !strings.Contains(string(b), n) {
						continue
					}
					if rel == registry || rel == waitPath || rel == mirror || strings.HasPrefix(rel, pkgDir) {
						controlHits++
					}
					if rel == waitPath && group.isReason {
						emitterHits[n] = true
					}
					if !allowed(rel, n, group.isReason) {
						t.Errorf("%s names %q: only the wait path (%s) may emit a grant reason or touch the marker", rel, n, waitPath)
					}
				}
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
		t.Fatal("control: the needles matched nothing in the files that declare them, so a zero elsewhere says nothing")
	}
	// The emitter exists: each of the three reasons is named in the wait path, so the guard cannot pass
	// by the wait path having been moved or emptied.
	for _, n := range []string{"RBACGrantPending", "RBACGrantRefused", "RBACGrantorUnavailable"} {
		if !emitterHits[n] {
			t.Errorf("%s is not named in %s: the emitter this test is about has moved, and the test must move with it", n, waitPath)
		}
	}
}
