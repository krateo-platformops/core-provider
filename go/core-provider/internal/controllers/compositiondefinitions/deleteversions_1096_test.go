package compositiondefinitions

import (
	"context"
	"errors"
	"testing"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// noReads1096 answers no read.
type noReads1096 struct{ client.Client }

func (noReads1096) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return errors.New("injected: the CRD cannot be read")
}

func TestOlderVersions(t *testing.T) {
	t.Attr("okf-feature", "definition-delete")
	gvr := schema.GroupVersionResource{Group: "composition.krateo.io", Version: "v2-0-0", Resource: "foos"}
	foo := schema.GroupKind{Group: gvr.Group, Kind: "Foo"}
	cr := func(versions ...string) *compositiondefinitionsv1alpha1.CompositionDefinition {
		cd := &compositiondefinitionsv1alpha1.CompositionDefinition{}
		cd.Status.Managed.Group, cd.Status.Managed.Kind = foo.Group, foo.Kind
		for _, v := range versions {
			cd.Status.Managed.VersionInfo = append(cd.Status.Managed.VersionInfo, compositiondefinitionsv1alpha1.VersionDetail{Version: v})
		}
		return cd
	}
	e := &external{kube: noReads1096{}}

	// Only a definition that lists an older version needs to know what is served.
	if got, err := e.olderVersions(context.Background(), cr("vacuum", "v2-0-0"), foo, gvr); err != nil || len(got) != 0 {
		t.Errorf("one version: %v, %v; want none and no error", got, err)
	}
	// "Which versions are served" that cannot be read is an error, never "no older version".
	if got, err := e.olderVersions(context.Background(), cr("vacuum", "v1-0-0", "v2-0-0"), foo, gvr); err == nil {
		t.Errorf("the CRD cannot be read: %v and no error", got)
	}
	// The chart was renamed: the versions in the status are the old Kind's, and say nothing about this one.
	if got, err := e.olderVersions(context.Background(), cr("v1-0-0"), schema.GroupKind{Group: foo.Group, Kind: "Bar"}, gvr); err != nil || len(got) != 0 {
		t.Errorf("another Kind: %v, %v; want none and no error", got, err)
	}
}
