package rbacgrant

import (
	"os"
	"strings"
	"testing"
)

// repoRoot is the repository root: this package is go/core-provider/internal/tools/rbacgrant.
const repoRoot = "../../../../.."

const docPath = repoRoot + "/docs/design/rbac-grant-contract.md"

// docOnPage is true when lit is on the contract page.
func docOnPage(t *testing.T, doc, lit string) bool {
	t.Helper()
	return strings.Contains(doc, lit)
}

// The page is the shared source: the cdc's TestContractMatchesTheDocument pins ITS constants to it and
// this pins core-provider's, so both modules' tests guard the one document, and so two modules cannot
// drift from each other without one of the two failing.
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
		if !docOnPage(t, doc, lit) {
			t.Errorf("%q is not in %s", lit, docPath)
		}
	}
	// Control: the check can fail.
	if docOnPage(t, doc, "rbac.krateo.io/not-a-real-key") {
		t.Fatal("control: an absent literal was found, so the scan proves nothing")
	}
}

// The two modules' literals are the same. The cdc's are read from its source, so this fails when either
// side is edited alone (the document check above would catch a drift only if the page also changed).
func TestMirrorsTheControllersConstants(t *testing.T) {
	raw, err := os.ReadFile(repoRoot + "/go/composition-dynamic-controller/internal/rbacgrant/contract.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	for _, lit := range []string{
		AnnotationGrantDigest, AnnotationGrantState, AnnotationGrantMessage,
		GrantStateGranted, GrantStateRefused, HeartbeatLeaseName, MarkerClusterRoleSuffix, DigestFormat,
	} {
		if !strings.Contains(src, `"`+lit+`"`) {
			t.Errorf("the controller's contract.go does not declare %q", lit)
		}
	}
	if strings.Contains(src, `"rbac.krateo.io/not-a-real-key"`) {
		t.Fatal("control: an absent literal was found")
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

// The digest the granter computes is in the contract's format, depends on every input, and is the same
// for the same input.
func TestDigestIsInTheContractFormatAndDependsOnEveryInput(t *testing.T) {
	base := DigestInputs{CompositionUID: "u", CompositionGeneration: 1, ReleaseName: "r", DefinitionUID: "d",
		DefinitionGeneration: 2, ChartURL: "oci://x", ChartVersion: "1.0.0"}
	d := Digest(base)
	if !ValidDigest(d) {
		t.Fatalf("digest %q is not in the contract's format", d)
	}
	if Digest(base) != d {
		t.Fatal("the digest is not deterministic")
	}
	for name, mut := range map[string]func(*DigestInputs){
		"uid":        func(i *DigestInputs) { i.CompositionUID = "u2" },
		"generation": func(i *DigestInputs) { i.CompositionGeneration = 2 },
		"release":    func(i *DigestInputs) { i.ReleaseName = "r2" },
		"defUID":     func(i *DigestInputs) { i.DefinitionUID = "d2" },
		"defGen":     func(i *DigestInputs) { i.DefinitionGeneration = 3 },
		"chartURL":   func(i *DigestInputs) { i.ChartURL = "oci://y" },
		"chartVer":   func(i *DigestInputs) { i.ChartVersion = "1.0.1" },
	} {
		in := base
		mut(&in)
		if Digest(in) == d {
			t.Errorf("changing the %s does not change the digest", name)
		}
	}
}
