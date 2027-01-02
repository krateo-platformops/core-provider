//go:build envtest

package resources

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/krateo-platformops/chart-inspector/internal/envtestreap"
	"github.com/krateo-platformops/chart-inspector/internal/handlers"
	"github.com/krateo-platformops/chart-inspector/internal/kindlist"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// The kinds of this test's list. Pods are in Kubernetes and not in the list.
const shortList = `[{"apiGroups":[""],"resources":["configmaps","secrets","namespaces"]},{"apiGroups":["apiextensions.k8s.io"],"resources":["customresourcedefinitions"]},{"apiGroups":["apiregistration.k8s.io"],"resources":["apiservices"]}]`

func kindList(t *testing.T, mode string) *kindlist.List {
	t.Helper()
	l, err := kindlist.FromEnv(func(k string) string {
		return map[string]string{kindlist.ModeEnv: mode, kindlist.ListedEnv: shortList}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// lookupChart looks up every object of a kind, in one namespace.
func lookupChart(t *testing.T, apiVersion, kind string) string {
	return serveChart(t, chartArchive(t,
		chartFile{"seen/Chart.yaml", chartYAML("seen")},
		chartFile{"seen/values.yaml", "{}\n"},
		chartFile{"seen/templates/cm.yaml", fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: seen\ndata:\n  n: \"{{ len (lookup %q %q \"default\" \"\") }}\"\n", apiVersion, kind)},
	))
}

func TestEnvtest_AKindTheRoleDoesNotName(t *testing.T) {
	t.Attr("okf-feature", "chart-inspector-kinds")
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("KUBEBUILDER_ASSETS is not set: this test exists to run against a real apiserver, and a skip would read as a pass")
	}
	ctx := context.Background()
	env := &envtest.Environment{}
	admin, err := envtestreap.Start(env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = envtestreap.Stop(env) })
	user, err := env.AddUser(envtest.User{Name: "chart-inspector"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	narrow := user.Config()
	kube := kubernetes.NewForConfigOrDie(admin)
	yes, verbs := true, []string{"get", "list", "watch"}
	role := func(name string, rules ...rbacv1.PolicyRule) {
		t.Helper()
		if _, err := kube.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: rules}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := kube.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name},
			Subjects: []rbacv1.Subject{{Kind: "User", APIGroup: rbacv1.GroupName, Name: "chart-inspector"}},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name}}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	role("listed",
		rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"configmaps", "secrets", "namespaces"}, Verbs: verbs},
		rbacv1.PolicyRule{APIGroups: []string{"apiextensions.k8s.io"}, Resources: []string{"customresourcedefinitions"}, Verbs: verbs},
		rbacv1.PolicyRule{APIGroups: []string{"apiregistration.k8s.io"}, Resources: []string{"apiservices"}, Verbs: verbs})
	if _, err := envtest.InstallCRDs(admin, envtest.CRDInstallOptions{CRDs: []*apiextensionsv1.CustomResourceDefinition{{
		ObjectMeta: metav1.ObjectMeta{Name: "widgets.example.com"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{Group: "example.com", Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "widgets", Singular: "widget", Kind: "Widget", ListKind: "WidgetList"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: &yes}}}}},
	}}}); err != nil {
		t.Fatal(err)
	}

	render := func(t *testing.T, cfg *rest.Config, l *kindlist.List, chart string) (int, statusBody, string) {
		t.Helper()
		var log bytes.Buffer
		rec := doRequest(t, realChainFixtureOpts(t, cfg, chart, map[string]any{}, func(o *handlers.HandlerOptions) {
			o.Kinds = l
			o.Log = slog.New(slog.NewJSONHandler(&log, nil))
		}))
		if rec.Code == http.StatusOK {
			return rec.Code, statusBody{}, log.String()
		}
		return rec.Code, decodeStatus(t, rec), log.String()
	}
	widgets, pods := lookupChart(t, "example.com/v1", "Widget"), lookupChart(t, "v1", "Pod")
	nowhere, maps := lookupChart(t, "nowhere.example.com/v1", "Thing"), lookupChart(t, "v1", "ConfigMap")
	on := kindList(t, "on")

	for _, tc := range []struct {
		name, chart string
		code        int
		says        string
	}{
		{"a listed kind", maps, 200, ""},
		{"a CRD's kind before core-provider added it", widgets, 503, "waiting until chart-inspector may read widgets.example.com"},
		{"a kind of Kubernetes that the list lacks", pods, 503, "chartInspector.kinds.additional"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, st, _ := render(t, narrow, on, tc.chart)
			if code != tc.code || !strings.Contains(st.Message, tc.says) || code == 503 && st.Reason != "KindNotReadableYet" {
				t.Errorf("HTTP %d %s %q, want %d saying %q", code, st.Reason, st.Message, tc.code, tc.says)
			}
		})
	}
	t.Run("a kind the cluster does not have is answered as without the list", func(t *testing.T) {
		code, st, _ := render(t, narrow, on, nowhere)
		code0, st0, _ := render(t, admin, nil, nowhere)
		if code0 == 200 || code != code0 || st.Reason != st0.Reason || st.Message != st0.Message {
			t.Errorf("HTTP %d %s %q, without the list %d %s %q", code, st.Reason, st.Message, code0, st0.Reason, st0.Message)
		}
	})
	t.Run("the same lookups with every right", func(t *testing.T) {
		for _, c := range []string{widgets, pods, maps} {
			if code, st, _ := render(t, admin, nil, c); code != 200 {
				t.Errorf("HTTP %d %q", code, st.Message)
			}
		}
	})
	t.Run("a refusal with the mode off is answered as before", func(t *testing.T) {
		if code, st, _ := render(t, narrow, nil, widgets); code != 400 || st.Reason != "TemplateRefused" {
			t.Errorf("HTTP %d %s %q", code, st.Reason, st.Message)
		}
	})
	t.Run("report says which kind, once, and refuses nothing", func(t *testing.T) {
		report := kindList(t, "report")
		const line = "would not allow"
		for i, want := range []int{1, 0} {
			code, _, log := render(t, admin, report, pods)
			if code != 200 || strings.Count(log, line) != want {
				t.Errorf("render %d: HTTP %d, %d lines, want %d: %s", i+1, code, strings.Count(log, line), want, log)
			}
			if want == 1 && (!strings.Contains(log, `"resource":"pods"`) || !strings.Contains(log, `"chartVersion":"0.1.0"`)) {
				t.Errorf("the line names neither the kind nor the chart: %s", log)
			}
		}
		if _, _, log := render(t, admin, report, widgets); strings.Contains(log, line) {
			t.Errorf("a CRD's kind is reported, and core-provider would add it: %s", log)
		}
	})
	t.Run("after core-provider added it", func(t *testing.T) {
		role("crds", rbacv1.PolicyRule{APIGroups: []string{"example.com"}, Resources: []string{"widgets"}, Verbs: verbs})
		if code, st, _ := render(t, narrow, on, widgets); code != 200 {
			t.Errorf("HTTP %d %q", code, st.Message)
		}
	})
	t.Run("another API server's kind", func(t *testing.T) {
		gvr := schema.GroupVersionResource{Group: "apiregistration.k8s.io", Version: "v1", Resource: "apiservices"}
		if _, err := dynamic.NewForConfigOrDie(admin).Resource(gvr).Create(ctx, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apiregistration.k8s.io/v1", "kind": "APIService", "metadata": map[string]any{"name": "v1beta1.metrics.example.com"},
			"spec": map[string]any{"group": "metrics.example.com", "version": "v1beta1", "groupPriorityMinimum": int64(100), "versionPriority": int64(100), "insecureSkipTLSVerify": true,
				"service": map[string]any{"name": "metrics", "namespace": "default"}},
		}}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		c, err := kindlist.ClusterFor(narrow)
		if err != nil {
			t.Fatal(err)
		}
		st := unreadable(ctx, on, c, []schema.GroupVersionResource{{Group: "metrics.example.com", Version: "v1beta1", Resource: "pods"}}, fmt.Errorf("forbidden"))
		if st == nil || st.Code != 400 || st.Reason != ReasonTemplateRefused || !strings.Contains(st.Message, "pods.metrics.example.com") || !strings.Contains(st.Message, "chartInspector.kinds.additional") {
			t.Errorf("%+v, want a refusal that names the kind and the setting", st)
		}
	})
}

// The composition controller declares the same literal.
func TestReasonKindNotReadableYetIsTheContract(t *testing.T) {
	if ReasonKindNotReadableYet != "KindNotReadableYet" {
		t.Errorf("%q", ReasonKindNotReadableYet)
	}
}
