//go:build envtest

package policy

import (
	"context"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	"k8s.io/apiserver/pkg/cel/openapi/resolver"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// envtest runs a kube-apiserver and etcd only: nothing computes a policy's status.typeChecking (that
// is the kube-controller-manager's validatingadmissionpolicy-status controller). The check itself is
// the apiserver library's TypeChecker, which the controller calls with a discovery-backed schema
// resolver and a deferred REST mapper, so this runs the same check against the same apiserver's
// served schema.
func typeCheckWarnings(ctx context.Context, t *testing.T, cfg *rest.Config, cl client.Client, policyName string) []string {
	t.Helper()
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	tc := &validating.TypeChecker{
		SchemaResolver: &resolver.ClientDiscoveryResolver{Discovery: dc},
		RestMapper:     restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(dc)),
	}
	cur := emptyOf(policyKind)
	if err := cl.Get(ctx, client.ObjectKey{Name: policyName}, cur); err != nil {
		t.Fatal(err)
	}
	var p admissionregistrationv1.ValidatingAdmissionPolicy
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(cur.Object, &p); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, w := range tc.Check(&p) {
		out = append(out, strings.TrimSpace(w.FieldRef+": "+w.Warning))
	}
	return out
}
