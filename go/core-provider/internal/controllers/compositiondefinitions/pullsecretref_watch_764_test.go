package compositiondefinitions

import "testing"

// A rotated pull secret re-reconciles the definitions that name it, as a rotated passwordRef Secret
// does: the Secret watch maps a Secret to its users through compositionReferencesChartSecret.
func TestCompositionReferencesChartSecret_PullSecretRef_764(t *testing.T) {
	t.Attr("okf-feature", "chart-credentials")
	cd := pullCD("krateo-system")
	if !compositionReferencesChartSecret(cd, "krateo-system", "ghcr-pull") {
		t.Fatal("a definition with pullSecretRef is not mapped to its Secret: a rotation would not re-project it")
	}
	if compositionReferencesChartSecret(cd, "krateo-system", "other") || compositionReferencesChartSecret(cd, "elsewhere", "ghcr-pull") {
		t.Fatal("a definition is mapped to a Secret it does not name")
	}
	if compositionReferencesChartSecret(wiringCD(true, false), "krateo-system", "ghcr-pull") {
		t.Fatal("a definition with no credential is mapped to a Secret")
	}
}
