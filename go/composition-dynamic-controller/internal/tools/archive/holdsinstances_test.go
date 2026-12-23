package archive

import (
	"os"
	"regexp"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestHoldsInstances(t *testing.T) {
	t.Attr("okf-feature", "upgrade-policy")
	for _, tc := range []struct {
		name, policy, approved string
		want                   bool
	}{
		{"unset is Automatic", "", "", false},
		{"Automatic", "Automatic", "", false},
		{"Automatic, whatever the annotation says", "Automatic", "v0-2-170", false},
		{"Manual without an approval", "Manual", "", true},
		{"Manual, approved", "Manual", "v0-2-171", false},
		{"Manual, the approval names another version", "Manual", "v0-2-170", true},
		{"Manual, the approval is not in the served form", "Manual", "0.2.171", true},
		{"Paused", "Paused", "", true},
		{"Paused, whatever the annotation says", "Paused", "v0-2-171", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cd := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{}}}
			if tc.policy != "" {
				_ = unstructured.SetNestedField(cd.Object, tc.policy, "spec", "upgradePolicy")
			}
			if tc.approved != "" {
				cd.SetAnnotations(map[string]string{"krateo.io/upgrade-to-version": tc.approved})
			}
			if got := holdsInstances(cd, "0.2.171"); got != tc.want {
				t.Errorf("holdsInstances = %v, want %v", got, tc.want)
			}
		})
	}
}

// core-provider decides the migration (MigrationApproved), the composition controller whether it is the one
// left behind. If the two read other values, both or neither would apply a change.
func TestHoldsInstancesMatchesCoreProvider(t *testing.T) {
	t.Attr("okf-feature", "upgrade-policy")
	src, err := os.ReadFile("../../../../core-provider/apis/compositiondefinitions/v1alpha1/types.go")
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"UpgradePolicyManual UpgradePolicy": upgradePolicyManual,
		"UpgradePolicyPaused UpgradePolicy": upgradePolicyPaused,
		"AnnotationKeyUpgradeToVersion":     annotationKeyUpgradeToVersion,
	} {
		m := regexp.MustCompile(regexp.QuoteMeta(name) + `\s*=\s*"([^"]+)"`).FindSubmatch(src)
		if m == nil || string(m[1]) != want {
			t.Errorf("%s in core-provider is %q, here %q", name, m, want)
		}
	}
}
