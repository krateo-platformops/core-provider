package resolvers

import (
	"context"
	"errors"
	"testing"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
)

func passwordChart(url, secretNS string) *v1alpha1.ChartInfo {
	return &v1alpha1.ChartInfo{Url: url, Version: "1.0.0", Credentials: &v1alpha1.Credentials{Username: "u",
		PasswordRef: &rtv1.SecretKeySelector{Namespace: secretNS, Name: "pw", Key: "token"}}}
}

func passwordSecretIn(ns string, ann map[string]any) *unstructured.Unstructured {
	md := map[string]any{"namespace": ns, "name": "pw"}
	if ann != nil {
		md["annotations"] = ann
	}
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Secret", "metadata": md, "data": map[string]any{"token": "cGxhbnRlZA=="}}}
}

// The fetch of a chart under every combination of the two settings, and ChartReferenceRefusal, which says in every mode
// what each rule alone does.
func TestChartCredentialOptions_EveryCombination(t *testing.T) {
	t.Attr("okf-feature", "secret-references")
	named := map[string]any{pullsecret.ChartRegistryAnnotation: "registry.example"}
	ruleNames := map[*pullsecret.Rule]string{nil: "none", pullsecret.NamespaceRule: "namespace", pullsecret.ServerRule: "server"}
	t.Cleanup(func() {
		pullsecret.NamespaceRule.Set(pullsecret.ModeOff)
		pullsecret.ServerRule.Set(pullsecret.ModeOff)
	})
	for _, tc := range []struct {
		name                  string
		chart                 *v1alpha1.ChartInfo
		secret                *unstructured.Unstructured
		noNamespace, noServer bool // breaks the rule
	}{
		{"holds both", passwordChart("oci://registry.example/c", "cd-ns"), passwordSecretIn("cd-ns", named), false, false},
		{"own namespace, no annotation, http", passwordChart("http://registry.example/c.tgz", "cd-ns"), passwordSecretIn("cd-ns", nil), false, true},
		{"another namespace, named", passwordChart("oci://registry.example/c", "other"), passwordSecretIn("other", named), true, false},
		{"breaks both", passwordChart("oci://registry.example/c", "other"), passwordSecretIn("other", nil), true, true},
	} {
		for _, namespace := range []pullsecret.Mode{pullsecret.ModeOff, pullsecret.ModeReport, pullsecret.ModeOn} {
			for _, server := range []pullsecret.Mode{pullsecret.ModeOff, pullsecret.ModeReport, pullsecret.ModeOn} {
				pullsecret.NamespaceRule.Set(namespace)
				pullsecret.ServerRule.Set(server)
				at := tc.name + ", namespace=" + string(namespace) + " server=" + string(server)
				var want *pullsecret.Rule
				if tc.noServer && server == pullsecret.ModeOn {
					want = pullsecret.ServerRule
				}
				if tc.noNamespace && namespace == pullsecret.ModeOn {
					want = pullsecret.NamespaceRule
				}
				dyn := dynWith(tc.secret)
				opts, err := ChartCredentialOptions(context.Background(), dyn, tc.chart, "cd-ns")
				var got *pullsecret.Rule
				if r := pullsecret.AsRefusal(err); r != nil {
					got = r.Rule
				}
				if got != want || (want == nil && (err != nil || len(opts) != 1)) {
					t.Errorf("%s: %d options, %v; want refused by %s", at, len(opts), err, ruleNames[want])
				}
				got = nil
				if r, err := EnforcedChartReferenceRefusal(context.Background(), dyn, tc.chart, "cd-ns"); err != nil {
					t.Errorf("%s: %v", at, err)
				} else if r != nil {
					got = r.Rule
				}
				if got != want {
					t.Errorf("%s: EnforcedChartReferenceRefusal says %s, want %s", at, ruleNames[got], ruleNames[want])
				}
				for rule, breaks := range map[*pullsecret.Rule]bool{pullsecret.NamespaceRule: tc.noNamespace, pullsecret.ServerRule: tc.noServer} {
					if r, err := ChartReferenceRefusal(context.Background(), dyn, rule, tc.chart, "cd-ns"); err != nil || (r != nil) != breaks {
						t.Errorf("%s: the %s rule alone says %v, %v, want refused %v", at, ruleNames[rule], r, err, breaks)
					}
				}
			}
		}
	}
}

// A Secret that has to answer and cannot be read is "not known", never a refusal; one of another namespace is not asked.
func TestChartReferenceRefusal_UnreadableIsNotARefusal(t *testing.T) {
	dyn := dynWith()
	dyn.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("unavailable") })
	if r, err := ChartReferenceRefusal(context.Background(), dyn, pullsecret.ServerRule, passwordChart("oci://registry.example/c", "cd-ns"), "cd-ns"); r != nil || err == nil {
		t.Errorf("= %v, %v, want an error and no refusal", r, err)
	}
	if r, err := ChartReferenceRefusal(context.Background(), dyn, pullsecret.NamespaceRule, passwordChart("oci://registry.example/c", "other"), "cd-ns"); r == nil || err != nil {
		t.Errorf("= %v, %v, want a refusal without a read", r, err)
	}
	if r, err := ChartReferenceRefusal(context.Background(), dyn, pullsecret.ServerRule, &v1alpha1.ChartInfo{Url: "http://x/c.tgz"}, "cd-ns"); r != nil || err != nil {
		t.Errorf("a chart without credentials: %v, %v", r, err)
	}
}
