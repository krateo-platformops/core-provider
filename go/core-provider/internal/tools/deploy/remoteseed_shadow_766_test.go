package deploy

import (
	"context"
	"errors"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// #766, the shadow CompositionDefinition and the SeedOwnership scan. Helpers are in
// remoteseed_ownership_766_test.go.

func cdObject(ns, name string, labels map[string]any, chartVersion string) *unstructured.Unstructured {
	md := map[string]any{"namespace": ns, "name": name, "resourceVersion": "5"}
	if labels != nil {
		md["labels"] = labels
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "core.krateo.io/v1alpha1", "kind": "CompositionDefinition",
		"metadata": md,
		"spec":     map[string]any{"chart": map[string]any{"url": "oci://spoke/own", "version": chartVersion}},
	}}
}

func teardownOpts() RemoteSeedTeardownOptions {
	return RemoteSeedTeardownOptions{
		HubID: ownHub, Namespace: "team-a", CDName: "app-a",
		ChartInspector: ChartInspectorCoords{Name: "ci", Namespace: "krateo-system"},
	}
}

// A CompositionDefinition on the target with the shadow's namespace and name that this hub did not
// seed (the spoke's own, from its own core-provider) is a named refusal before the first write, and a
// teardown neither deletes it nor takes the CRD it lives on down with it.
func TestShadow_ForeignSameNameCDIsNeverUpdatedOrDeleted_766(t *testing.T) {
	foreign := cdObject("team-a", "app-a", nil, "9.9.9")
	ours := embeddedCRD(t, map[string]any{SeededByHubLabel: ownHub})
	dyn, kube := spokeOf(t, []client.Object{toTyped(t, ours, &apiextensionsv1.CustomResourceDefinition{})}, kubeSystem("target-uid"), ours, foreign)

	err := SeedRemoteTarget(context.Background(), kube, dyn, seedOpts(ownHub))
	if !errors.Is(err, ErrForeignShadowCD) {
		t.Fatalf("seed error = %v, want ErrForeignShadowCD", err)
	}
	if !strings.Contains(err.Error(), "team-a/app-a") {
		t.Fatalf("the refusal does not name the object: %v", err)
	}
	if w := targetWrites(dyn); len(w) != 0 {
		t.Fatalf("seed wrote before refusing: %v", w)
	}

	if err := TeardownRemoteSeed(context.Background(), kube, dyn, teardownOpts()); err != nil {
		t.Fatal(err)
	}
	live, err := dyn.Resource(compositionDefinitionGVR).Namespace("team-a").Get(context.Background(), "app-a", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("teardown deleted the spoke's own CompositionDefinition: %v", err)
	}
	if v, _, _ := unstructured.NestedString(live.Object, "spec", "chart", "version"); v != "9.9.9" || live.GetResourceVersion() != "5" {
		t.Fatalf("the spoke's own CompositionDefinition was rewritten: version %q rv %s", v, live.GetResourceVersion())
	}
	if !typedCRDExists(t, kube) {
		t.Fatal("teardown deleted the CRD, and with it the spoke's own CompositionDefinition")
	}
}

// Control: a shadow this hub seeded is updated by the seed and deleted by the teardown.
func TestShadow_OwnedShadowIsUpdatedAndDeleted_766(t *testing.T) {
	t.Attr("okf-feature", "remote-targets")
	owned := cdObject("team-a", "app-a", map[string]any{SeededByHubLabel: ownHub}, "0.0.1")
	dyn, kube := spokeOf(t, nil, kubeSystem("target-uid"), owned)
	if err := SeedRemoteTarget(context.Background(), kube, dyn, seedOpts(ownHub)); err != nil {
		t.Fatal(err)
	}
	live, err := dyn.Resource(compositionDefinitionGVR).Namespace("team-a").Get(context.Background(), "app-a", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if v, _, _ := unstructured.NestedString(live.Object, "spec", "chart", "version"); v != "1.0.0" {
		t.Fatalf("control: the owned shadow was not updated: version %q", v)
	}
	if live.GetLabels()[SeededByHubLabel] != ownHub {
		t.Fatal("control: the shadow lost its label")
	}
	if err := TeardownRemoteSeed(context.Background(), kube, dyn, teardownOpts()); err != nil {
		t.Fatal(err)
	}
	if _, err := dyn.Resource(compositionDefinitionGVR).Namespace("team-a").Get(context.Background(), "app-a", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("control: the owned shadow survived teardown: %v", err)
	}
}

// A shadow the seed creates is labelled.
func TestShadow_CreatedShadowIsLabelled_766(t *testing.T) {
	dyn, kube := spokeOf(t, nil, kubeSystem("target-uid"))
	if err := SeedRemoteTarget(context.Background(), kube, dyn, seedOpts(ownHub)); err != nil {
		t.Fatal(err)
	}
	live, err := dyn.Resource(compositionDefinitionGVR).Namespace("team-a").Get(context.Background(), "app-a", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := live.GetLabels()[SeededByHubLabel]; got != ownHub {
		t.Fatalf("shadow label = %q, want %q", got, ownHub)
	}
}

// The last-out count. The chart-inspector set goes when no shadow THIS hub seeded is left; the CRD,
// which takes every CR of its kind with it, goes only when no definition at all is left.
func TestTeardown_LastOutCountsOwnedShadowsForInspectorAndAnyDefinitionForCRD_766(t *testing.T) {
	for _, tc := range []struct {
		name          string
		other         *unstructured.Unstructured
		wantInspector int // survivors of the 4 chart-inspector objects
		wantCRD       bool
	}{
		{"nothing else: everything goes", nil, 0, false},
		{"another shadow of this hub: everything stays", cdObject("team-b", "app-b", map[string]any{SeededByHubLabel: ownHub}, "1"), 4, true},
		{"the spoke's own definition: inspector goes, CRD stays", cdObject("team-b", "app-b", nil, "1"), 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ours := embeddedCRD(t, map[string]any{SeededByHubLabel: ownHub})
			typed := append(inspectorObjects(map[string]string{SeededByHubLabel: ownHub}),
				toTyped(t, ours, &apiextensionsv1.CustomResourceDefinition{}))
			objs := []runtime.Object{kubeSystem("target-uid"), ours, cdObject("team-a", "app-a", map[string]any{SeededByHubLabel: ownHub}, "1")}
			if tc.other != nil {
				objs = append(objs, tc.other)
			}
			dyn, kube := spokeOf(t, typed, objs...)
			if err := TeardownRemoteSeed(context.Background(), kube, dyn, teardownOpts()); err != nil {
				t.Fatal(err)
			}
			if got := survivors(t, kube); got != tc.wantInspector {
				t.Errorf("%d chart-inspector objects survive, want %d", got, tc.wantInspector)
			}
			if got := typedCRDExists(t, kube); got != tc.wantCRD {
				t.Errorf("CRD exists = %v, want %v", got, tc.wantCRD)
			}
		})
	}
}

// UnownedSeedObjects names every object the seed would skip, by kind and namespace/name, and lists
// nothing for what is absent or seeded by this hub.
func TestUnownedSeedObjects_ListsEachSkippedObject_766(t *testing.T) {
	coords := ChartInspectorCoords{Name: "ci", Namespace: "krateo-system"}
	obj := func(gv, kind, ns, name string, labels map[string]any) *unstructured.Unstructured {
		md := map[string]any{"name": name}
		if ns != "" {
			md["namespace"] = ns
		}
		if labels != nil {
			md["labels"] = labels
		}
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": gv, "kind": kind, "metadata": md}}
	}
	mine := map[string]any{SeededByHubLabel: ownHub}
	shadows := []types.NamespacedName{{Namespace: "team-a", Name: "app-a"}}
	dyn, _ := spokeOf(t, nil,
		embeddedCRD(t, nil), // the CRD, unlabelled
		cdObject("team-a", "app-a", nil, "1"),
		obj("apps/v1", "Deployment", "krateo-system", "ci", nil), // unlabelled
		obj("v1", "Service", "krateo-system", "ci", mine),        // ours
	)
	got, err := UnownedSeedObjects(context.Background(), dyn, ownHub, coords, shadows)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, o := range got {
		names = append(names, o.String())
	}
	want := []string{"CustomResourceDefinition compositiondefinitions.core.krateo.io", "CompositionDefinition team-a/app-a", "Deployment krateo-system/ci"}
	if strings.Join(names, "|") != strings.Join(want, "|") {
		t.Fatalf("unowned = %v, want %v", names, want)
	}
	// control: with this hub's labels the list is empty.
	dyn2, _ := spokeOf(t, nil, embeddedCRD(t, mine), cdObject("team-a", "app-a", mine, "1"), obj("apps/v1", "Deployment", "krateo-system", "ci", mine))
	if got, err := UnownedSeedObjects(context.Background(), dyn2, ownHub, coords, shadows); err != nil || len(got) != 0 {
		t.Fatalf("control: unowned = %v, err %v, want none", got, err)
	}
}
