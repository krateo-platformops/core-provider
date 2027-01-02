//go:build envtest

package deploy

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/internal/envtestreap"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// The chart's list against what Kubernetes serves, with every API switched on: a kind that is missing would be refused
// to the charts that look it up.
func TestBuiltinKindsAreListed(t *testing.T) {
	t.Attr("okf-feature", "chart-inspector-kinds")
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("KUBEBUILDER_ASSETS is not set: this test exists to run against a real apiserver, and a skip would read as a pass")
	}
	env := &envtest.Environment{}
	env.ControlPlane.GetAPIServer().Configure().Append("runtime-config", "api/all=true")
	cfg, err := envtestreap.Start(env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = envtestreap.Stop(env) })
	_, served, err := discovery.NewDiscoveryClientForConfigOrDie(cfg).ServerGroupsAndResources()
	if err != nil {
		t.Fatal(err)
	}
	listed := map[schema.GroupResource]bool{}
	for _, r := range inspectorRole(t, kindsValues("on")).Rules {
		for _, res := range r.Resources {
			listed[schema.GroupResource{Group: r.APIGroups[0], Resource: res}] = true
		}
	}
	n := 0
	for _, l := range served {
		gv, _ := schema.ParseGroupVersion(l.GroupVersion)
		for _, r := range l.APIResources {
			if strings.Contains(r.Name, "/") || !slices.Contains(r.Verbs, "get") {
				continue
			}
			n++
			if k := (schema.GroupResource{Group: gv.Group, Resource: r.Name}); !listed[k] {
				t.Errorf("%s is served and not listed in the chart (templates/chart-inspector/_kinds.tpl)", k)
			}
		}
	}
	if n < 55 {
		t.Fatalf("VACUOUS: only %d kinds were compared", n)
	}
	t.Logf("%d served kinds compared with %d listed ones", n, len(listed))
}
