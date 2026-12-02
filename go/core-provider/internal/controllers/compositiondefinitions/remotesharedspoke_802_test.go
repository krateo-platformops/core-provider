package compositiondefinitions

import (
	"context"
	"errors"
	"strings"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// #802: which remote definitions share a spoke, and which of its instances a remote delete may take.

func targetOf802(ns, name, clusterID string) *compositiondefinitionsv1alpha1.KubernetesTarget {
	kt := &compositiondefinitionsv1alpha1.KubernetesTarget{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
	kt.Status.ClusterID = clusterID
	return kt
}

func remoteOn802(cd compositiondefinitionsv1alpha1.CompositionDefinition, target string) compositiondefinitionsv1alpha1.CompositionDefinition {
	cd = remoteCD(cd)
	cd.Spec.Deploy.TargetRef.Name = target
	return cd
}

func extern802(t *testing.T, kts ...*compositiondefinitionsv1alpha1.KubernetesTarget) *external {
	t.Helper()
	b := clientfake.NewClientBuilder().WithScheme(scheme(t))
	for _, kt := range kts {
		b = b.WithObjects(kt)
	}
	return &external{mgmt: b.Build()}
}

// Two KubernetesTargets with different names, in different namespaces, that record one cluster id are one
// spoke; different ids are two. The name decides nothing.
func TestSameSpoke_IsDecidedByTheRecordedClusterIdentityNotTheName_802(t *testing.T) {
	a := remoteOn802(ownerCD("team-a", "app", 0), "spoke-a")
	b := remoteOn802(ownerCD("team-b", "app", 1), "spoke-b")
	sameName := remoteOn802(ownerCD("team-b", "app", 1), "spoke-a") // a different object that bears a's name

	e := extern802(t, targetOf802("team-a", "spoke-a", "uid-1"), targetOf802("team-b", "spoke-b", "uid-1"), targetOf802("team-b", "spoke-a", "uid-2"))
	if got, err := e.sameSpoke(context.Background(), &a, &b); err != nil || !got {
		t.Errorf("two targets with different names that record one cluster: shared = %v, err %v; want true", got, err)
	}
	if got, err := e.sameSpoke(context.Background(), &a, &sameName); err != nil || got {
		t.Errorf("two targets with one name in two namespaces that record two clusters: shared = %v, err %v; want false", got, err)
	}

	e2 := extern802(t, targetOf802("team-a", "spoke-a", "uid-1"), targetOf802("team-b", "spoke-b", "uid-2"))
	if got, err := e2.sameSpoke(context.Background(), &a, &b); err != nil || got {
		t.Errorf("two targets that record two clusters: shared = %v, err %v; want false", got, err)
	}
}

// The same KubernetesTarget is the same cluster with nothing to look up, so a definition on a target that
// has recorded nothing is still known to share with another on that target.
func TestSameSpoke_TheSameTargetNeedsNoLookup_802(t *testing.T) {
	a := remoteOn802(ownerCD("team-a", "one", 0), "spoke")
	b := remoteOn802(ownerCD("team-a", "two", 1), "spoke")
	e := extern802(t) // no KubernetesTarget at all
	if got, err := e.sameSpoke(context.Background(), &a, &b); err != nil || !got {
		t.Errorf("one target, no lookup possible: shared = %v, err %v; want true", got, err)
	}
}

// A target whose identity cannot be resolved is an error, on either side, never "a different cluster".
func TestSameSpoke_UnresolvableIdentityIsAnErrorNotADifferentCluster_802(t *testing.T) {
	a := remoteOn802(ownerCD("team-a", "app", 0), "spoke-a")
	b := remoteOn802(ownerCD("team-b", "app", 1), "spoke-b")
	for _, tc := range []struct {
		name string
		e    *external
		want string
	}{
		{"other target has recorded no id", extern802(t, targetOf802("team-a", "spoke-a", "uid-1"), targetOf802("team-b", "spoke-b", "")), "team-b/spoke-b"},
		{"own target has recorded no id", extern802(t, targetOf802("team-a", "spoke-a", ""), targetOf802("team-b", "spoke-b", "uid-1")), "team-a/spoke-a"},
		{"other target does not exist", extern802(t, targetOf802("team-a", "spoke-a", "uid-1")), "team-b/spoke-b"},
		{"own target does not exist", extern802(t, targetOf802("team-b", "spoke-b", "uid-1")), "team-a/spoke-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.e.sameSpoke(context.Background(), &a, &b)
			if err == nil {
				t.Fatalf("shared = %v with no error: an identity that could not be resolved was answered", got)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the error does not name the target %s: %v", tc.want, err)
			}
		})
	}
}

// referencesKind, remote scope: who counts as another definition of the Kind on the same spoke.
func TestReferencesKind_RemoteScope_802(t *testing.T) {
	self := remoteOn802(reconciledOn("team-a", "app", 0, refGK, refURL, "1.0.0"), "spoke-a")
	other := remoteOn802(reconciledOn("team-b", "app", 1, refGK, refURL, "2.0.0"), "spoke-b") // another VERSION of the Kind
	scope := func(same bool, err error, asked *int) kindScope {
		return kindScope{remote: true, sameSpoke: func(*compositiondefinitionsv1alpha1.CompositionDefinition) (bool, error) {
			*asked++
			return same, err
		}}
	}

	t.Run("another remote definition of the Kind on the same spoke keeps the CRD, at any version", func(t *testing.T) {
		var asked int
		keep, err := referencesKind(context.Background(), &self, []compositiondefinitionsv1alpha1.CompositionDefinition{self, other}, refGK, resolverForbidden(t), scope(true, nil, &asked))
		if err != nil || !keep.keep || keep.who != "team-b/app" {
			t.Fatalf("keep = %+v, err %v; want kept for team-b/app", keep, err)
		}
	})
	t.Run("on another spoke it does not", func(t *testing.T) {
		var asked int
		keep, err := referencesKind(context.Background(), &self, []compositiondefinitionsv1alpha1.CompositionDefinition{self, other}, refGK, resolverForbidden(t), scope(false, nil, &asked))
		if err != nil || keep.keep {
			t.Fatalf("keep = %+v, err %v; want not kept", keep, err)
		}
		if asked != 1 {
			t.Errorf("the spoke question was asked %d times, want once: it is what decided", asked)
		}
	})
	t.Run("an identity that cannot be resolved is the error, not a verdict", func(t *testing.T) {
		var asked int
		boom := errors.New("no recorded id")
		keep, err := referencesKind(context.Background(), &self, []compositiondefinitionsv1alpha1.CompositionDefinition{self, other}, refGK, resolverForbidden(t), scope(false, boom, &asked))
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want it to be the identity failure (keep = %+v)", err, keep)
		}
		if keep.keep {
			t.Error("an error came back with a keep verdict")
		}
	})
	t.Run("the spoke is not asked about a definition that is not of the Kind, or not remote, or terminating", func(t *testing.T) {
		var asked int
		cds := []compositiondefinitionsv1alpha1.CompositionDefinition{
			self,
			remoteOn802(reconciledOn("team-b", "other-kind", 1, otherGK, otherURL, "1.0.0"), "spoke-b"),
			reconciledOn("team-b", "local", 2, refGK, refURL, "1.0.0"), // local: its CRD is the hub's
			deleting(remoteOn802(reconciledOn("team-b", "going", 3, refGK, refURL, "1.0.0"), "spoke-b")),
		}
		keep, err := referencesKind(context.Background(), &self, cds, refGK, resolverForbidden(t), scope(true, errors.New("must not be asked"), &asked))
		if err != nil || keep.keep || asked != 0 {
			t.Fatalf("keep = %+v, err %v, asked %d; want not kept, no error, never asked", keep, err, asked)
		}
	})
	t.Run("an unreconciled sibling with the Kind's chart is judged from its spec", func(t *testing.T) {
		var asked int
		sib := remoteOn802(chartedCD("team-b", "fresh", 1, refURL, "2.0.0"), "spoke-b")
		keep, err := referencesKind(context.Background(), &self, []compositiondefinitionsv1alpha1.CompositionDefinition{self, sib}, refGK, resolverForbidden(t), scope(true, nil, &asked))
		if err != nil || !keep.keep || keep.why != "spec" {
			t.Fatalf("keep = %+v, err %v; want kept by spec", keep, err)
		}
	})
}

// The local scope is not touched by any of this: a remote sibling is not a reason to keep a hub CRD.
func TestReferencesKind_LocalScopeStillIgnoresRemoteDefinitions_802(t *testing.T) {
	self := reconciledOn("krateo-system", "app", 0, refGK, refURL, "1.0.0")
	sib := remoteOn802(reconciledOn("team-b", "app", 1, refGK, refURL, "1.0.0"), "spoke-b")
	keep, err := referencesKind(context.Background(), &self, []compositiondefinitionsv1alpha1.CompositionDefinition{self, sib}, refGK, resolverForbidden(t), localScope)
	if err != nil || keep.keep {
		t.Fatalf("keep = %+v, err %v; want not kept", keep, err)
	}
}

// spokeScope: with another definition on the spoke only the instances the predicate owns are taken; with
// none (nil) every instance is.
func TestSpokeScope_802(t *testing.T) {
	mk := func(name string) unstructured.Unstructured {
		u := unstructured.Unstructured{}
		u.SetName(name)
		return u
	}
	list := func() *unstructured.UnstructuredList {
		return &unstructured.UnstructuredList{Items: []unstructured.Unstructured{mk("mine"), mk("theirs"), mk("unknown")}}
	}
	got := spokeScope(list(), func(u *unstructured.Unstructured) bool { return u.GetName() == "mine" })
	if len(got.Items) != 1 || got.Items[0].GetName() != "mine" {
		t.Errorf("shared spoke: took %d instances, want only mine", len(got.Items))
	}
	if all := spokeScope(list(), nil); len(all.Items) != 3 {
		t.Errorf("unshared spoke: took %d instances, want all 3", len(all.Items))
	}
}
