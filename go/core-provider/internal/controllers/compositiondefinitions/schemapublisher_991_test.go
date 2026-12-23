package compositiondefinitions

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/apis"
	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// core-provider#991: the schema ConfigMap of a namespace carries the schema of the definition that
// publishes there (definitionschema.go): the owner's, when the owner is in that namespace.

func mgmtScheme991(t *testing.T) *runtime.Scheme {
	t.Helper()
	sc := runtime.NewScheme()
	if err := apis.AddToScheme(sc); err != nil {
		t.Fatal(err)
	}
	return sc
}

var gvk991 = schema.GroupVersionKind{Group: followerGVR.Group, Version: followerGVR.Version, Kind: "FireworksApp"}

// onKind991 is a definition of the Kind and version, a follower of owner when owner is set.
func onKind991(ns, name string, age int, owner *compositiondefinitionsv1alpha1.CompositionDefinition) compositiondefinitionsv1alpha1.CompositionDefinition {
	cd := ownerCD(ns, name, age)
	cd.Status.ApiVersion = followerGVR.GroupVersion().String()
	cd.Status.Kind = "FireworksApp"
	if owner != nil {
		cd.Status.Owner = &compositiondefinitionsv1alpha1.DefinitionReference{Namespace: owner.Namespace, Name: owner.Name}
	}
	return cd
}

// Who publishes the ConfigMap of a namespace: the non-follower, else the oldest follower.
func TestPublishesSchema_WhoPublishesInANamespace(t *testing.T) {
	t.Attr("okf-feature", "one-controller-per-kind")
	own := onKind991("team-a", "owner", 0, nil)
	cases := []struct {
		name     string
		self     compositiondefinitionsv1alpha1.CompositionDefinition
		follower bool
		others   []compositiondefinitionsv1alpha1.CompositionDefinition
		want     bool
	}{
		{"alone, the owner", own, false, nil, true},
		{"alone, a follower of an owner elsewhere", onKind991("team-b", "f", 1, &own), true, nil, true},
		{"a follower in the owner's namespace leaves it to the owner", onKind991("team-a", "f", 1, &own), true, []compositiondefinitionsv1alpha1.CompositionDefinition{own}, false},
		{"the owner publishes beside its followers", own, false, []compositiondefinitionsv1alpha1.CompositionDefinition{onKind991("team-a", "f", 1, &own)}, true},
		{"the owner publishes although a follower of its namespace is OLDER", onKind991("team-a", "owner2", 5, nil), false, []compositiondefinitionsv1alpha1.CompositionDefinition{onKind991("team-a", "f", 1, &own)}, true},
		{"a follower older than the follower beside it, owner elsewhere: publishes", onKind991("team-b", "f1", 1, &own), true, []compositiondefinitionsv1alpha1.CompositionDefinition{onKind991("team-b", "f2", 2, &own), own}, true},
		{"the younger follower, owner elsewhere: does not", onKind991("team-b", "f2", 2, &own), true, []compositiondefinitionsv1alpha1.CompositionDefinition{onKind991("team-b", "f1", 1, &own), own}, false},
		{"equal age: name decides", onKind991("team-b", "f2", 1, &own), true, []compositiondefinitionsv1alpha1.CompositionDefinition{onKind991("team-b", "f1", 1, &own)}, false},
		{"the owner is being deleted: the follower of its namespace publishes", onKind991("team-a", "f", 1, &own), true, []compositiondefinitionsv1alpha1.CompositionDefinition{deleting(own)}, true},
		{"the older follower is being deleted: the younger publishes", onKind991("team-b", "f2", 2, &own), true, []compositiondefinitionsv1alpha1.CompositionDefinition{deleting(onKind991("team-b", "f1", 1, &own))}, true},
		{"another namespace's definitions do not count", onKind991("team-b", "f", 9, &own), true, []compositiondefinitionsv1alpha1.CompositionDefinition{own, onKind991("team-c", "g", 1, &own)}, true},
		{"another version's definition does not count", onKind991("team-b", "f", 9, &own), true, []compositiondefinitionsv1alpha1.CompositionDefinition{func() compositiondefinitionsv1alpha1.CompositionDefinition {
			cd := onKind991("team-b", "old", 1, nil)
			cd.Status.ApiVersion = followerGVR.Group + "/v1-0-0"
			return cd
		}()}, true},
		{"a remote definition of the namespace publishes (it neither owns nor follows)", onKind991("team-a", "f", 1, &own), true, []compositiondefinitionsv1alpha1.CompositionDefinition{remoteCD(onKind991("team-a", "remote", 3, nil))}, false},
		{"the remote definition itself, beside a follower", remoteCD(onKind991("team-a", "remote", 3, nil)), false, []compositiondefinitionsv1alpha1.CompositionDefinition{onKind991("team-a", "f", 1, &own)}, true},
		{"this pass's role wins over a stale status.owner: now the owner", func() compositiondefinitionsv1alpha1.CompositionDefinition {
			cd := onKind991("team-b", "successor", 2, &own) // status.owner still names the deleted owner
			return cd
		}(), false, []compositiondefinitionsv1alpha1.CompositionDefinition{onKind991("team-b", "f", 1, &own)}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			self := c.self
			all := append([]compositiondefinitionsv1alpha1.CompositionDefinition{self}, c.others...) // self among them, as a list returns it
			if got := publishesSchema(&self, c.follower, all, gvk991); got != c.want {
				t.Fatalf("publishes = %v, want %v", got, c.want)
			}
		})
	}
}

func cdUnstructured991(t *testing.T, cd compositiondefinitionsv1alpha1.CompositionDefinition) *unstructured.Unstructured {
	t.Helper()
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&cd)
	if err != nil {
		t.Fatal(err)
	}
	return &unstructured.Unstructured{Object: u}
}

// The ConfigMap's data, as the hub holds it ("" when absent).
func cmData991(t *testing.T, hub *dynfake.FakeDynamicClient, ns string) string {
	t.Helper()
	nn := deploy.DefinitionSchemaConfigMapNN(ns, followerGVR)
	u, err := hub.Resource(cmGVR).Namespace(nn.Namespace).Get(context.Background(), nn.Name, metav1.GetOptions{})
	if err != nil {
		return ""
	}
	data, _, _ := unstructured.NestedStringMap(u.Object, "data")
	var out string
	for _, v := range data {
		out += v
	}
	return out
}

// A follower publishes in Update only when it is the publisher of its namespace.
func TestPublishSchemaIfMine(t *testing.T) {
	t.Attr("okf-feature", "one-controller-per-kind")
	useTestSchemaTemplate(t)
	own := onKind991("team-a", "owner", 0, nil)
	sc := mgmtScheme991(t)
	run := func(t *testing.T, self compositiondefinitionsv1alpha1.CompositionDefinition, others ...compositiondefinitionsv1alpha1.CompositionDefinition) *dynfake.FakeDynamicClient {
		t.Helper()
		objs := []client.Object{self.DeepCopy()}
		for i := range others {
			objs = append(objs, others[i].DeepCopy())
		}
		hub := hubDyn()
		e := &external{mgmt: clientfake.NewClientBuilder().WithScheme(sc).WithObjects(objs...).Build(), mgmtDynamic: hub}
		if err := e.publishSchemaIfMine(context.Background(), &self, gvk991, followerGVR, []byte(followerSchema)); err != nil {
			t.Fatal(err)
		}
		return hub
	}
	t.Run("a follower in the owner's namespace writes nothing", func(t *testing.T) {
		if hub := run(t, onKind991("team-a", "f", 1, &own), own); cmData991(t, hub, "team-a") != "" {
			t.Fatal("the follower wrote the ConfigMap the owner publishes")
		}
	})
	t.Run("a follower in another namespace writes its own copy, as before", func(t *testing.T) {
		if hub := run(t, onKind991("team-b", "f", 1, &own), own); !strings.Contains(cmData991(t, hub, "team-b"), "replicas") {
			t.Fatal("the follower of another namespace did not publish")
		}
	})
	t.Run("the oldest of two followers in one namespace, owner elsewhere, publishes; the younger does not", func(t *testing.T) {
		f1, f2 := onKind991("team-b", "f1", 1, &own), onKind991("team-b", "f2", 2, &own)
		if hub := run(t, f1, f2, own); !strings.Contains(cmData991(t, hub, "team-b"), "replicas") {
			t.Fatal("the oldest follower did not publish")
		}
		if hub := run(t, f2, f1, own); cmData991(t, hub, "team-b") != "" {
			t.Fatal("the younger follower wrote beside the oldest")
		}
	})
	t.Run("a list that fails writes nothing and is an error", func(t *testing.T) {
		hub := hubDyn()
		failing := clientfake.NewClientBuilder().WithScheme(sc).WithInterceptorFuncs(interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return errors.New("apiserver unavailable")
			},
		}).Build()
		f := onKind991("team-b", "f", 1, &own)
		if err := (&external{mgmt: failing, mgmtDynamic: hub}).publishSchemaIfMine(context.Background(), &f, gvk991, followerGVR, []byte(followerSchema)); err == nil {
			t.Fatal("a failed list was read as an answer")
		}
		if cmData991(t, hub, "team-b") != "" {
			t.Fatal("wrote without knowing whether it publishes")
		}
	})
}

// Observe's question: a follower that does not publish is not out of date because of the ConfigMap, a
// publisher is when it differs, and the OWNER compares the content too.
func TestSchemaCurrentForPublisher(t *testing.T) {
	t.Attr("okf-feature", "one-controller-per-kind")
	useTestSchemaTemplate(t)
	own := onKind991("team-a", "owner", 0, nil)
	sc := mgmtScheme991(t)
	ctx := context.Background()
	check := func(t *testing.T, self compositiondefinitionsv1alpha1.CompositionDefinition, follower bool, held string, others ...compositiondefinitionsv1alpha1.CompositionDefinition) (bool, string, error) {
		t.Helper()
		objs := []client.Object{self.DeepCopy()}
		for i := range others {
			objs = append(objs, others[i].DeepCopy())
		}
		hub := hubDyn()
		if held != "" {
			if err := deploy.ApplyDefinitionSchemaConfigMap(ctx, hub, followerGVR, self.Namespace, JSONSchemaTemplateConfigmapPath, []byte(held)); err != nil {
				t.Fatal(err)
			}
		}
		e := &external{mgmt: clientfake.NewClientBuilder().WithScheme(sc).WithObjects(objs...).Build(), mgmtDynamic: hub}
		return e.schemaCurrentForPublisher(ctx, &self, follower, gvk991, followerGVR, []byte(followerSchema))
	}
	t.Run("a follower in the owner's namespace is current whatever the ConfigMap holds", func(t *testing.T) {
		for _, held := range []string{otherSchema, followerSchema, ""} {
			if cur, why, err := check(t, onKind991("team-a", "f", 1, &own), true, held, own); err != nil || !cur {
				t.Fatalf("held %q: current=%v why=%q err=%v", held, cur, why, err)
			}
		}
	})
	t.Run("the owner: the ConfigMap holds another schema: not current (put right after an upgrade)", func(t *testing.T) {
		cur, why, err := check(t, own, false, otherSchema)
		if err != nil || cur || !strings.Contains(why, "differs") {
			t.Fatalf("current=%v why=%q err=%v", cur, why, err)
		}
	})
	t.Run("the owner: missing: not current", func(t *testing.T) {
		if cur, _, err := check(t, own, false, ""); err != nil || cur {
			t.Fatalf("current=%v err=%v", cur, err)
		}
	})
	t.Run("the owner: its own schema in place: current (the control)", func(t *testing.T) {
		if cur, why, err := check(t, own, false, followerSchema); err != nil || !cur {
			t.Fatalf("current=%v why=%q err=%v", cur, why, err)
		}
	})
	t.Run("a follower of another namespace is judged as before: another schema is not current", func(t *testing.T) {
		if cur, _, err := check(t, onKind991("team-b", "f", 1, &own), true, otherSchema, own); err != nil || cur {
			t.Fatalf("current=%v err=%v", cur, err)
		}
	})
	t.Run("the younger of two followers is current, the oldest is not (owner elsewhere)", func(t *testing.T) {
		f1, f2 := onKind991("team-b", "f1", 1, &own), onKind991("team-b", "f2", 2, &own)
		if cur, _, err := check(t, f2, true, otherSchema, f1, own); err != nil || !cur {
			t.Fatalf("younger: current=%v err=%v", cur, err)
		}
		if cur, _, err := check(t, f1, true, otherSchema, f2, own); err != nil || cur {
			t.Fatalf("oldest: current=%v err=%v", cur, err)
		}
	})
	t.Run("a list that fails is an error, never current", func(t *testing.T) {
		failing := clientfake.NewClientBuilder().WithScheme(sc).WithInterceptorFuncs(interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return errors.New("apiserver unavailable")
			},
		}).Build()
		if _, _, err := (&external{mgmt: failing, mgmtDynamic: hubDyn()}).schemaCurrentForPublisher(ctx, &own, false, gvk991, followerGVR, []byte(followerSchema)); err == nil {
			t.Fatal("a failed list was read as current")
		}
	})
}

// A definition leaving keeps the ConfigMap while another definition of its namespace publishes it, and
// ownSchemaRemains agrees with removeOwnSchema.
func TestOwnSchemaRemainsAgreesWithRemoveOwnSchema(t *testing.T) {
	t.Attr("okf-feature", "one-controller-per-kind")
	useTestSchemaTemplate(t)
	sc := mgmtScheme991(t)
	ctx := context.Background()
	leaving := onKind991("team-a", "leaving", 0, nil)
	stays := onKind991("team-a", "stays", 1, nil)
	for _, c := range []struct {
		name       string
		others     []compositiondefinitionsv1alpha1.CompositionDefinition
		remains    bool
		keptByHand bool
	}{
		{"nobody else: it remains, and Delete removes it", nil, true, false},
		{"a definition of the namespace takes the publishing over: not ours to remove", []compositiondefinitionsv1alpha1.CompositionDefinition{stays}, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			objs := []client.Object{leaving.DeepCopy()}
			for i := range c.others {
				objs = append(objs, c.others[i].DeepCopy())
			}
			hub := hubDyn()
			if err := deploy.ApplyDefinitionSchemaConfigMap(ctx, hub, followerGVR, "team-a", JSONSchemaTemplateConfigmapPath, []byte(followerSchema)); err != nil {
				t.Fatal(err)
			}
			e := &external{mgmt: clientfake.NewClientBuilder().WithScheme(sc).WithObjects(objs...).Build(), mgmtDynamic: hub}
			got, err := e.ownSchemaRemains(ctx, &leaving, gvk991, followerGVR)
			if err != nil || got != c.remains {
				t.Fatalf("ownSchemaRemains = %v, %v; want %v", got, err, c.remains)
			}
			if err := e.removeOwnSchema(ctx, &leaving, gvk991, followerGVR, logging.NewNopLogger()); err != nil {
				t.Fatal(err)
			}
			if kept := cmData991(t, hub, "team-a") != ""; kept != c.keptByHand {
				t.Fatalf("after removeOwnSchema the ConfigMap kept = %v, want %v", kept, c.keptByHand)
			}
			if again, err := e.ownSchemaRemains(ctx, &leaving, gvk991, followerGVR); err != nil || (again && !c.keptByHand) {
				t.Fatalf("after Delete ownSchemaRemains = %v, %v", again, err)
			}
		})
	}
}
