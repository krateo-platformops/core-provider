package kubernetestargets

import (
	"context"
	"reflect"
	"strings"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func copyUsedBy(ns, name string, defs ...[2]string) corev1.Secret {
	s := projectedCopy(ns, name, "x.x")
	s.Labels = map[string]string{deploy.ProjectedByLabel: deploy.ProjectedByValue}
	for i, d := range defs {
		k := []string{"aaaa", "bbbb", "cccc"}[i]
		s.Labels[deploy.ProjectedForLabelPrefix+k] = d[0] + "." + d[1]
	}
	return s
}

// status.projectedCredentials is the structured form of what the ProjectedCredentials condition says:
// two definitions sharing one copy plus one other copy give this exact structure (sorted, no Secret
// data or keys), and once every copy is released the field is cleared.
func TestStatusProjectedCredentials_ExactStructureAndCleared(t *testing.T) {
	api := newTargetAPI(t)
	api.set(
		// listed out of order on purpose: the status is sorted
		copyUsedBy("team-b", "other-pull", [2]string{"team-b", "svc"}),
		copyUsedBy("creds", "ghcr-pull", [2]string{"team-b", "zeta"}, [2]string{"team-a", "app.v2"}),
	)
	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "spoke", Namespace: "krateo-system", Finalizers: []string{deploy.TargetFinalizer}},
		Spec: compositiondefinitionsv1alpha1.KubernetesTargetSpec{
			KubeconfigRef: rtv1.SecretKeySelector{Reference: rtv1.Reference{Name: "spoke-kubeconfig", Namespace: "krateo-system"}, Key: "kubeconfig"},
		},
	}
	cl := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(kt, tokenSecret(api.URL), hubNamespace()).
		WithStatusSubresource(&compositiondefinitionsv1alpha1.KubernetesTarget{}).Build()
	r := &Reconciler{client: cl, hub: cl, log: logging.NewNopLogger(), poll: defaultPollInterval}
	run := func() *compositiondefinitionsv1alpha1.ProjectedCredentialsStatus {
		if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "krateo-system", Name: "spoke"}}); err != nil {
			t.Fatal(err)
		}
		got := &compositiondefinitionsv1alpha1.KubernetesTarget{}
		if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "krateo-system", Name: "spoke"}, got); err != nil {
			t.Fatal(err)
		}
		return got.Status.ProjectedCredentials
	}

	want := &compositiondefinitionsv1alpha1.ProjectedCredentialsStatus{
		Count: 2,
		Secrets: []compositiondefinitionsv1alpha1.ProjectedSecret{
			{Namespace: "creds", Name: "ghcr-pull", Definitions: []compositiondefinitionsv1alpha1.ProjectedSecretDefinition{
				{Namespace: "team-a", Name: "app.v2"}, {Namespace: "team-b", Name: "zeta"}}},
			{Namespace: "team-b", Name: "other-pull", Definitions: []compositiondefinitionsv1alpha1.ProjectedSecretDefinition{
				{Namespace: "team-b", Name: "svc"}}},
		},
	}
	if got := run(); !reflect.DeepEqual(got, want) {
		t.Fatalf("status.projectedCredentials = %+v\nwant %+v", got, want)
	}

	api.set()
	if got := run(); got != nil {
		t.Fatalf("every copy released but status.projectedCredentials = %+v", got)
	}
}

// Past the cap the count stays exact, the list is cut at 100 and truncated says so; a copy's data and
// keys are never in the status.
func TestStatusProjectedCredentials_CappedAtOneHundred(t *testing.T) {
	var cps []deploy.ProjectedCopy
	for i := 0; i < 130; i++ {
		cps = append(cps, deploy.ProjectedCopy{Namespace: "ns", Name: strings.Repeat("a", 1) + string(rune('a'+i%26)) + string(rune('a'+i/26))})
	}
	st := projectedStatus(cps)
	if st.Count != 130 || len(st.Secrets) != 100 || !st.Truncated {
		t.Fatalf("count=%d shown=%d truncated=%v", st.Count, len(st.Secrets), st.Truncated)
	}
	if projectedStatus(nil) != nil {
		t.Fatal("no copies must give an absent field")
	}
}
