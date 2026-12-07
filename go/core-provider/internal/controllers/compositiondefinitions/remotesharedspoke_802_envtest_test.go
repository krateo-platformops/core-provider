//go:build envtest

package compositiondefinitions

import (
	"context"
	"strings"
	"testing"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/envtestreap"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// core-provider#802 on real apiservers: a hub and a real spoke (a second apiserver), two remote definitions
// of one Kind in two namespaces, each with a KubernetesTarget of its own. Deleting one must remove only
// what it owns on the spoke; the CRD goes only with the last definition of the Kind on that cluster.

const ns802B = "team-802-b"

type pair802 struct {
	e *env644
	a *cd644 // in self642CDNS, target "spoke"
	b *cd644 // in ns802B, target "spoke-b"
	// spokeA and spokeB are the clusters a and b deploy to: the same client when they share a cluster.
	spokeA, spokeB client.Client
	gvr            schema.GroupVersionResource
	kind           string
	crdName        string
}

func clusterUID802(t *testing.T, cl client.Client) string {
	t.Helper()
	ns := &corev1.Namespace{}
	if err := cl.Get(context.Background(), client.ObjectKey{Name: "kube-system"}, ns); err != nil {
		t.Fatal(err)
	}
	return string(ns.UID)
}

// target802 creates the kubeconfig Secret and the KubernetesTarget name in ns, pointing at cfg, and records
// the cluster identity the KubernetesTarget reconciler would (status.clusterID).
func (e *env644) target802(t *testing.T, ns, name string, cfg *rest.Config, clusterID string) {
	t.Helper()
	ctx := context.Background()
	if err := e.c.cl.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	kc, err := clientcmd.Write(clientcmdapi.Config{
		Clusters:  map[string]*clientcmdapi.Cluster{"c": {Server: cfg.Host, CertificateAuthorityData: cfg.CAData}},
		AuthInfos: map[string]*clientcmdapi.AuthInfo{"u": {ClientCertificateData: cfg.CertData, ClientKeyData: cfg.KeyData, Token: cfg.BearerToken}},
		Contexts:  map[string]*clientcmdapi.Context{"x": {Cluster: "c", AuthInfo: "u"}}, CurrentContext: "x",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.c.cl.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Data: map[string][]byte{"kubeconfig": kc}}); err != nil {
		t.Fatal(err)
	}
	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
	kt.Spec.KubeconfigRef = rtv1.SecretKeySelector{Reference: rtv1.Reference{Name: name, Namespace: ns}, Key: "kubeconfig"}
	if err := e.c.cl.Create(ctx, kt); err != nil {
		t.Fatal(err)
	}
	e.recordClusterID802(t, ns, name, clusterID)
}

func (e *env644) recordClusterID802(t *testing.T, ns, name, clusterID string) {
	t.Helper()
	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{}
	if err := e.c.cl.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, kt); err != nil {
		t.Fatal(err)
	}
	kt.Status.ClusterID = clusterID
	if err := e.c.cl.Status().Update(context.Background(), kt); err != nil {
		t.Fatal(err)
	}
}

// setup802 brings up two remote definitions of one chart. sameCluster says whether their targets are two
// KubernetesTargets of one spoke or of two spokes. The two targets have different names either way.
func setup802(t *testing.T, sameCluster bool) *pair802 {
	t.Helper()
	e := start644(t)
	e.remote(t)
	e.charts.add(t, "shared802", "1.0.0", `{"type":"object"}`)
	url := e.publicURL("shared802", "1.0.0")

	p := &pair802{e: e, spokeA: e.spoke, spokeB: e.spoke}
	e.recordClusterID802(t, self642CDNS, "spoke", clusterUID802(t, e.spoke))
	cfgB := e.spokeCfg
	if !sameCluster {
		env2 := &envtest.Environment{}
		cfg2, err := envtestreap.Start(env2)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = envtestreap.Stop(env2) })
		if p.spokeB, err = client.New(cfg2, client.Options{Scheme: e.c.cl.Scheme()}); err != nil {
			t.Fatal(err)
		}
		cfgB = cfg2
		stop := make(chan struct{})
		t.Cleanup(func() { close(stop) })
		go markAvailable(context.Background(), p.spokeB, ns802B, stop)
	} else {
		stop := make(chan struct{})
		t.Cleanup(func() { close(stop) })
		go markAvailable(context.Background(), e.spoke, ns802B, stop)
	}
	e.target802(t, ns802B, "spoke-b", cfgB, clusterUID802(t, p.spokeB))

	p.a = e.define(t, "shared802", "shared-a", func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
		cd.Spec.Chart.Url = url
		onSpoke649(cd)
	})
	p.a.rest(8)
	p.b = e.define(t, "shared802", "shared-b", func(cd *compositiondefinitionsv1alpha1.CompositionDefinition) {
		cd.Namespace = ns802B
		cd.Spec.Chart.Url = url
		cd.Spec.Deploy = &compositiondefinitionsv1alpha1.DeploymentTarget{TargetRef: &compositiondefinitionsv1alpha1.TargetReference{Name: "spoke-b"}}
	})
	p.b.rest(8)

	st := p.a.cd().Status
	gv, err := schema.ParseGroupVersion(st.ApiVersion)
	if err != nil {
		t.Fatal(err)
	}
	p.gvr = gv.WithResource(st.Resource)
	p.kind = st.Kind
	p.crdName = st.Resource + "." + gv.Group
	if bs := p.b.cd().Status; bs.ApiVersion != st.ApiVersion || bs.Kind != st.Kind {
		t.Fatalf("premise: both definitions generate one Kind: a %s %s, b %s %s", st.ApiVersion, st.Kind, bs.ApiVersion, bs.Kind)
	}
	return p
}

// crdUID is the UID of the generated CRD on cl; "" when it is gone.
func (p *pair802) crdUID(t *testing.T, cl client.Client) types.UID {
	t.Helper()
	crd := &apiextensionsv1.CustomResourceDefinition{}
	err := cl.Get(context.Background(), client.ObjectKey{Name: p.crdName}, crd)
	if apierrors.IsNotFound(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return crd.UID
}

// instance creates an instance of the Kind on cl in ns, labelled as definition owner's (nil: unlabelled),
// and returns its UID.
func (p *pair802) instance(t *testing.T, cl client.Client, ns, name string, owner *cd644) types.UID {
	t.Helper()
	ctx := context.Background()
	if err := cl.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(p.gvr.GroupVersion().WithKind(p.kind))
	u.SetNamespace(ns)
	u.SetName(name)
	l := map[string]string{"krateo.io/composition-version": p.gvr.Version}
	if owner != nil {
		l["krateo.io/composition-definition-name"] = owner.key.Name
		l["krateo.io/composition-definition-namespace"] = owner.key.Namespace
	}
	u.SetLabels(l)
	if err := cl.Create(ctx, u); err != nil {
		t.Fatalf("creating instance %s/%s on the spoke: %v", ns, name, err)
	}
	return u.GetUID()
}

// uid is the UID of an instance, "" when it is gone.
func (p *pair802) uid(t *testing.T, cl client.Client, ns, name string) types.UID {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(p.gvr.GroupVersion().WithKind(p.kind))
	err := cl.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, u)
	if apierrors.IsNotFound(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return u.GetUID()
}

// drop deletes d and runs passes until it is gone, at most max. It returns the last error and whether d is gone.
func (d *cd644) drop802(max int) (gone bool, last error) {
	d.t.Helper()
	if err := d.e.c.cl.Delete(context.Background(), d.cd()); err != nil {
		d.t.Fatal(err)
	}
	for i := 0; i < max; i++ {
		_, last = d.pass()
		err := d.e.c.cl.Get(context.Background(), d.key, &compositiondefinitionsv1alpha1.CompositionDefinition{})
		if apierrors.IsNotFound(err) {
			return true, last
		}
		if err != nil {
			d.t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false, last
}

// Two definitions of one Kind, two KubernetesTargets with different names that record one cluster. Deleting
// the first removes its instances and leaves the CRD, the other's instances and what nobody can attribute.
// Deleting the last removes the CRD.
func TestEnvtest_802_SharedSpokeDeleteKeepsTheCRDAndTheOthersInstances(t *testing.T) {
	p := setup802(t, true)
	crd0 := p.crdUID(t, p.spokeA)
	if crd0 == "" {
		t.Fatal("premise: the Kind's CRD is on the spoke")
	}
	aInst := p.instance(t, p.spokeA, self642CDNS, "inst-a", p.a)
	bInst := p.instance(t, p.spokeA, ns802B, "inst-b", p.b)
	plain := p.instance(t, p.spokeA, ns802B, "inst-plain", nil)

	gone, err := p.a.drop802(10)
	if !gone {
		t.Fatalf("a is still deleting after 10 passes: %v; finalizers %v Ready=%s %q Synced=%s %q", err, p.a.cd().Finalizers, p.a.cond("Ready"), p.a.message("Ready"), p.a.cond("Synced"), p.a.message("Synced"))
	}
	if got := p.crdUID(t, p.spokeA); got != crd0 {
		t.Errorf("the spoke CRD was removed or replaced while b still uses it: uid %q -> %q", crd0, got)
	}
	if got := p.uid(t, p.spokeA, ns802B, "inst-b"); got != bInst {
		t.Errorf("b's instance on the spoke did not survive a's delete: uid %q -> %q", bInst, got)
	}
	if got := p.uid(t, p.spokeA, ns802B, "inst-plain"); got != plain {
		t.Errorf("an instance nobody can be shown to own did not survive: uid %q -> %q", plain, got)
	}
	if got := p.uid(t, p.spokeA, self642CDNS, "inst-a"); got != "" {
		t.Errorf("a's own instance is still on the spoke (uid %q, was %q)", got, aInst)
	}

	// The last definition of the Kind on the spoke takes the CRD with it.
	if gone, err := p.b.drop802(10); !gone {
		t.Fatalf("b is still deleting after 10 passes: %v", err)
	}
	if got := p.crdUID(t, p.spokeA); got != "" {
		t.Errorf("the spoke CRD is still there after the last definition of the Kind was deleted (uid %q)", got)
	}
}

// Control: the two definitions deploy to different spokes. Deleting one removes its spoke's CRD and
// instances, as before, and does nothing to the other spoke.
func TestEnvtest_802_DifferentSpokesDeleteRemovesTheCRD(t *testing.T) {
	p := setup802(t, false)
	crdA, crdB := p.crdUID(t, p.spokeA), p.crdUID(t, p.spokeB)
	if crdA == "" || crdB == "" {
		t.Fatalf("premise: the Kind's CRD is on both spokes: %q, %q", crdA, crdB)
	}
	if p.recorded(t, self642CDNS, "spoke") == p.recorded(t, ns802B, "spoke-b") {
		t.Fatal("premise: the two targets are different clusters")
	}
	p.instance(t, p.spokeA, self642CDNS, "inst-a", p.a)
	bInst := p.instance(t, p.spokeB, ns802B, "inst-b", p.b)

	if gone, err := p.a.drop802(10); !gone {
		t.Fatalf("a is still deleting after 10 passes: %v", err)
	}
	if got := p.crdUID(t, p.spokeA); got != "" {
		t.Errorf("a's spoke still has the CRD (uid %q): nothing else of the Kind is there", got)
	}
	if got := p.crdUID(t, p.spokeB); got != crdB {
		t.Errorf("b's spoke CRD changed: uid %q -> %q", crdB, got)
	}
	if got := p.uid(t, p.spokeB, ns802B, "inst-b"); got != bInst {
		t.Errorf("b's instance on its own spoke did not survive: uid %q -> %q", bInst, got)
	}
}

func (p *pair802) recorded(t *testing.T, ns, name string) string {
	t.Helper()
	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{}
	if err := p.e.c.cl.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, kt); err != nil {
		t.Fatal(err)
	}
	return kt.Status.ClusterID
}

// A target whose identity cannot be resolved: the other definition may or may not share the spoke, so
// nothing is deleted, the error is returned and the finalizer stays. When the identity is back the delete
// goes through.
func TestEnvtest_802_UnresolvableTargetIdentityKeepsEverythingAndHoldsTheFinalizer(t *testing.T) {
	p := setup802(t, true)
	crd0 := p.crdUID(t, p.spokeA)
	aInst := p.instance(t, p.spokeA, self642CDNS, "inst-a", p.a)
	bInst := p.instance(t, p.spokeA, ns802B, "inst-b", p.b)

	p.e.recordClusterID802(t, ns802B, "spoke-b", "") // the last probe could not read it
	gone, err := p.a.drop802(4)
	if gone {
		t.Fatal("a was released although whether b shares its spoke could not be told")
	}
	if err == nil || !strings.Contains(err.Error(), "clusterID") {
		t.Errorf("the pass does not return the identity failure: %v", err)
	}
	if got := p.crdUID(t, p.spokeA); got != crd0 {
		t.Errorf("the spoke CRD changed while the answer was unknown: uid %q -> %q", crd0, got)
	}
	if got := p.uid(t, p.spokeA, self642CDNS, "inst-a"); got != aInst {
		t.Errorf("a's instance was deleted while the answer was unknown: uid %q -> %q", aInst, got)
	}
	if got := p.uid(t, p.spokeA, ns802B, "inst-b"); got != bInst {
		t.Errorf("b's instance was deleted while the answer was unknown: uid %q -> %q", bInst, got)
	}
	if cd := p.a.cd(); len(cd.Finalizers) == 0 {
		t.Error("the finalizer was removed")
	}

	p.e.recordClusterID802(t, ns802B, "spoke-b", clusterUID802(t, p.spokeA))
	if gone, err := p.a.drop802Resume(10); !gone {
		t.Fatalf("a is still deleting after the identity is back: %v", err)
	}
	if got := p.crdUID(t, p.spokeA); got != crd0 {
		t.Errorf("the spoke CRD was removed once the identity was known to be shared: uid %q -> %q", crd0, got)
	}
	if got := p.uid(t, p.spokeA, ns802B, "inst-b"); got != bInst {
		t.Errorf("b's instance did not survive: uid %q -> %q", bInst, got)
	}
}

// drop802Resume runs passes on a definition whose deletion is already requested.
func (d *cd644) drop802Resume(max int) (gone bool, last error) {
	d.t.Helper()
	for i := 0; i < max; i++ {
		_, last = d.pass()
		err := d.e.c.cl.Get(context.Background(), d.key, &compositiondefinitionsv1alpha1.CompositionDefinition{})
		if apierrors.IsNotFound(err) {
			return true, last
		}
		if err != nil {
			d.t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false, last
}
