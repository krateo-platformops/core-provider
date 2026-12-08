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

// The grant contract has exactly two sides, and this guard names both.
//
//   - The READER and the only emitter of a grant reason is the cdc's wait path
//     (internal/composition/grantwait.go). A reason named anywhere else, a second emitter, or an emission
//     added to the self-grant path fails here.
//   - The WRITER of the marker, the heartbeat Lease and the field manager is core-provider's granter
//     (PR 3 of #812 stage 2): go/core-provider/internal/tools/rbacgrant/write.go. It may name the
//     marker keys and the granter's literals; it may NOT name a reason, because the granter emits no
//     condition (it writes a state, and the cdc turns the state into a reason).
//
// Every other file, in either module, fails for either kind of name. The allow-list is a function
// (grantGuardAllows) so that TestGrantGuardRejectsAThirdFile can calibrate it.
const (
	grantRegistry = "go/composition-dynamic-controller/internal/conditionreason/conditionreason.go"
	grantWaitPath = "go/composition-dynamic-controller/internal/composition/grantwait.go"
	grantFlagMain = "go/composition-dynamic-controller/main.go"
	// the cdc's own child rollup READS a child's Ready=Unknown/GrantNotSettled (it emits nothing).
	grantRollup = "go/composition-dynamic-controller/internal/composition/childhealth.go"
	// core-provider's mirror of the contract constants may name the marker keys, the Lease and the cdc
	// package path (it says it mirrors it). It may NOT name a reason.
	grantMirror = "go/core-provider/internal/tools/rbacgrant/contract.go"
	// core-provider's granter write path (PR 3): the one file that names the field manager
	// "core-provider-rbac-granter" and the marker keys it writes. It may NOT name a reason.
	grantWriter = "go/core-provider/internal/tools/rbacgrant/write.go"
	grantPkgDir = "go/composition-dynamic-controller/internal/rbacgrant/"
)

var (
	grantReasonNeedles = []string{
		"RBACGrantPending", "RBACGrantRefused", "RBACGrantorUnavailable",
		"ReasonRBACGrant", `"GrantPending"`, `"GrantRefused"`, `"GrantorUnavailable"`,
		"GrantNotSettled",
	}
	grantContractNeedles = []string{"rbac.krateo.io/grant-", "core-provider-rbac-granter", "internal/rbacgrant"}
)

// grantGuardAllows reports whether the file rel (slash-separated, from the repository root) may name
// needle; isReason is whether needle is one of grantReasonNeedles (else a contract literal).
func grantGuardAllows(rel, needle string, isReason bool) bool {
	switch {
	case rel == grantRegistry:
		return isReason
	case strings.HasPrefix(rel, grantPkgDir):
		return true
	case rel == grantWaitPath:
		return true
	case rel == grantFlagMain:
		return !isReason && needle == "internal/rbacgrant"
	case rel == grantRollup:
		return isReason && needle == "GrantNotSettled"
	case rel == grantMirror, rel == grantWriter:
		return !isReason
	}
	return false
}

// TestGrantGuardRejectsAThirdFile is the calibration of the guard below: its allow-list says yes to the
// two sides of the contract and no to anything else, for a reason and for the marker.
func TestGrantGuardRejectsAThirdFile(t *testing.T) {
	const third = "go/core-provider/internal/controllers/compositiondefinitions/anything.go"
	for _, n := range grantContractNeedles {
		if grantGuardAllows(third, n, false) {
			t.Errorf("a third file may name the contract literal %q", n)
		}
		if grantGuardAllows(grantWriter, n, false) != true || grantGuardAllows(grantWaitPath, n, false) != true {
			t.Errorf("the writer and the wait path must be allowed to name %q", n)
		}
	}
	for _, n := range grantReasonNeedles {
		if grantGuardAllows(third, n, true) {
			t.Errorf("a third file may name the reason %q", n)
		}
		if grantGuardAllows(grantWriter, n, true) {
			t.Errorf("the granter's write file may name the reason %q: it emits no condition", n)
		}
		if grantGuardAllows(grantMirror, n, true) {
			t.Errorf("the contract mirror may name the reason %q", n)
		}
	}
	// A sibling of the writer, and of the wait path, in the same directory is a third file.
	for _, rel := range []string{
		"go/core-provider/internal/tools/rbacgrant/other.go",
		"go/composition-dynamic-controller/internal/composition/grantwait2.go",
		"go/core-provider/internal/controllers/compositiondefinitions/rbacgranter_write.go",
	} {
		if grantGuardAllows(rel, "rbac.krateo.io/grant-", false) {
			t.Errorf("%s may name the marker", rel)
		}
	}
}

func TestGrantReasonsAreEmittedOnlyFromTheWaitPath(t *testing.T) {
	reasons, contract := grantReasonNeedles, grantContractNeedles
	registry, waitPath, mirror, pkgDir := grantRegistry, grantWaitPath, grantMirror, grantPkgDir
	allowed := grantGuardAllows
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
						t.Errorf("%s names %q: only the wait path (%s) may emit a grant reason or read the marker, and only the granter's write file (%s) may write it", rel, n, waitPath, grantWriter)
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
