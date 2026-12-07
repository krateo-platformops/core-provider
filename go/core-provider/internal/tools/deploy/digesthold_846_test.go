package deploy

import (
	"testing"

	kubecli "github.com/krateo-platformops/core-provider/internal/tools/kube"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func depObject(image string, replicas int64, annotations map[string]string) *unstructured.Unstructured {
	d := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "c", "namespace": "krateo-system"},
		"spec": map[string]any{
			"replicas": replicas,
			"template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": "c", "image": image}}}},
		},
	}}
	if annotations != nil {
		d.SetAnnotations(annotations)
	}
	return d
}

func replicasIn(t *testing.T, d *unstructured.Unstructured) int64 {
	t.Helper()
	n, _, err := unstructured.NestedInt64(d.Object, "spec", "replicas")
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// #846: an apply keeps a controller held for the image the new template carries, and releases it for any other.
func TestKeepDigestHold(t *testing.T) {
	const old, capable = "cdc:2.13.100", "cdc:2.13.171"
	held := map[string]string{DigestHoldAnnotation: old}

	// the same image: an unrelated Update must not wake it
	desired := depObject(old, 2, nil)
	if err := keepDigestHold(depObject(old, 0, held), desired); err != nil {
		t.Fatal(err)
	}
	if replicasIn(t, desired) != 0 || desired.GetAnnotations()[DigestHoldAnnotation] != old {
		t.Errorf("same image: replicas %d annotation %v, want held at 0", replicasIn(t, desired), desired.GetAnnotations())
	}
	// another image: the release, at the chart's replicas, without the annotation
	desired = depObject(capable, 2, nil)
	if err := keepDigestHold(depObject(old, 0, held), desired); err != nil {
		t.Fatal(err)
	}
	if replicasIn(t, desired) != 2 || desired.GetAnnotations()[DigestHoldAnnotation] != "" {
		t.Errorf("another image: replicas %d annotation %v, want released at 2", replicasIn(t, desired), desired.GetAnnotations())
	}
	// no hold: the desired object is left as rendered
	desired = depObject(old, 2, nil)
	if err := keepDigestHold(depObject(old, 2, nil), desired); err != nil || replicasIn(t, desired) != 2 {
		t.Errorf("no hold: replicas %d, %v", replicasIn(t, desired), err)
	}
}

// The hook is installed only for a definition that pins its chart, and it chains behind scale-to-zero's.
func TestDeploymentApplyOptions_DigestHold(t *testing.T) {
	const img = "cdc:2.13.100"
	held := depObject(img, 0, map[string]string{DigestHoldAnnotation: img})

	if deploymentApplyOptions(kubecli.ApplyOptions{}, DeployOptions{}).FromCurrent != nil {
		t.Error("an unpinned, non-scale-to-zero definition got a replicas hook")
	}
	desired := depObject(img, 2, nil)
	if err := deploymentApplyOptions(kubecli.ApplyOptions{}, DeployOptions{KeepDigestHold: true}).FromCurrent(held, desired); err != nil || replicasIn(t, desired) != 0 {
		t.Errorf("pinned: replicas %d, %v", replicasIn(t, desired), err)
	}
	// pinned AND scale-to-zero: both run, the hold wins for its image
	desired = depObject(img, 2, nil)
	if err := deploymentApplyOptions(kubecli.ApplyOptions{}, DeployOptions{KeepDigestHold: true, KeepLiveReplicas: true}).FromCurrent(held, desired); err != nil || replicasIn(t, desired) != 0 {
		t.Errorf("pinned + scale-to-zero: replicas %d, %v", replicasIn(t, desired), err)
	}
	// pin removed: the hook is not installed, the chart's replicas are rendered, which releases
	if opts := deploymentApplyOptions(kubecli.ApplyOptions{}, DeployOptions{}); opts.FromCurrent != nil {
		t.Error("an unpinned definition keeps a hold")
	}
	// scale-to-zero alone is unchanged: the live replicas are kept
	desired = depObject(img, 2, nil)
	live := depObject(img, 0, nil)
	if err := deploymentApplyOptions(kubecli.ApplyOptions{}, DeployOptions{KeepLiveReplicas: true}).FromCurrent(live, desired); err != nil || replicasIn(t, desired) != 0 {
		t.Errorf("scale-to-zero alone: replicas %d, %v", replicasIn(t, desired), err)
	}
}
