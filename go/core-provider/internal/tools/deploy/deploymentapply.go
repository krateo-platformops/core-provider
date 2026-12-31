package deploy

import (
	"context"
	"strings"

	kubecli "github.com/krateo-platformops/core-provider/internal/tools/kube"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// revisionAnnotation is the one Kubernetes' deployment controller keeps on every Deployment.
const revisionAnnotation = "deployment.kubernetes.io/revision"

// applyDeployment is kubecli.Apply for every Deployment core-provider writes. The Update replaces the
// whole object, so what others put on it has to be in it too: without the revision annotation, Kubernetes
// put it back, and one write that changed nothing became three and a new generation (#1108). With it, the
// API server sees an unchanged object and stores nothing.
//
// A dry run goes the same way, so that it shows what the write would do.
func applyDeployment(ctx context.Context, dyn dynamic.Interface, dep *appsv1.Deployment, opts kubecli.ApplyOptions) error {
	opts.FieldManager = ownFieldManager()
	prev := opts.FromCurrent
	opts.FromCurrent = func(current, desired *unstructured.Unstructured) error {
		if prev != nil {
			if err := prev(current, desired); err != nil {
				return err
			}
		}
		return keepOthersMetadata(current, desired)
	}
	_, err := kubecli.Apply(ctx, dyn, deploymentGVR, dep, opts)
	return err
}

// ownFieldManager is the name the API server records this process's writes under when a client gives none:
// the program's name. Stated here as the same name, so that Deployments written by earlier versions, and
// by the other clients of this process, count as our own.
func ownFieldManager() string {
	name, _, _ := strings.Cut(rest.DefaultKubernetesUserAgent(), "/")
	return name
}

// keepOthersMetadata copies into desired the annotations and labels, of the Deployment and of its pod
// template, that desired doesn't set and that another writer set. metadata.managedFields says who set what,
// so an annotation or label that core-provider stops setting still goes. A key with no recorded other
// writer goes too, as it did before; only the revision annotation is Kubernetes' own in any case.
func keepOthersMetadata(current, desired *unstructured.Unstructured) error {
	own := ownFieldManager()
	for _, at := range [][]string{{"metadata"}, {"spec", "template", "metadata"}} {
		for _, field := range []string{"annotations", "labels"} {
			path := append(append([]string{}, at...), field)
			live, _, err := unstructured.NestedStringMap(current.Object, path...)
			if err != nil {
				return err
			}
			want, _, err := unstructured.NestedStringMap(desired.Object, path...)
			if err != nil {
				return err
			}
			others := keysOfOthers(current, own, path)
			kept := false
			for k, v := range live {
				// The hold is core-provider's whoever wrote the object last, a restore for example:
				// keepDigestHold decides on it.
				if _, set := want[k]; set || k == DigestHoldAnnotation || (!others[k] && k != revisionAnnotation) {
					continue
				}
				if want == nil {
					want = map[string]string{}
				}
				want[k], kept = v, true
			}
			if !kept {
				continue
			}
			if err := unstructured.SetNestedStringMap(desired.Object, want, path...); err != nil {
				return err
			}
		}
	}
	return nil
}

// keysOfOthers are the keys of the map at path that managedFields records for a manager other than own.
func keysOfOthers(obj *unstructured.Unstructured, own string, path []string) map[string]bool {
	entries, _, _ := unstructured.NestedFieldNoCopy(obj.Object, "metadata", "managedFields")
	list, _ := entries.([]any)
	fields := make([]string, len(path))
	for i, p := range path {
		fields[i] = "f:" + p
	}
	out := map[string]bool{}
	for _, e := range list {
		entry, _ := e.(map[string]any)
		if entry == nil || entry["manager"] == own {
			continue
		}
		set, _, _ := unstructured.NestedFieldNoCopy(entry, append([]string{"fieldsV1"}, fields...)...)
		keys, _ := set.(map[string]any)
		for k := range keys {
			if name, ok := strings.CutPrefix(k, "f:"); ok {
				out[name] = true
			}
		}
	}
	return out
}
