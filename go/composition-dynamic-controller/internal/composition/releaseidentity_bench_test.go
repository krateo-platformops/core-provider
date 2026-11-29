package composition

import (
	"fmt"
	"strings"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
)

// manifestOf renders n objects the way a stamped release records them: a Deployment-sized document
// (labels, annotations, a pod template with env) carrying the four identity labels.
func manifestOf(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, `---
# Source: chart/templates/obj-%[1]d.yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: obj-%[1]d
  namespace: openstack
  labels:
    app.kubernetes.io/name: obj-%[1]d
    app.kubernetes.io/managed-by: Helm
    krateo.io/composition-group: composition.krateo.io
    krateo.io/composition-resource: mariadbs
    krateo.io/composition-name: db
    krateo.io/composition-namespace: openstack
  annotations:
    meta.helm.sh/release-name: db
    meta.helm.sh/release-namespace: openstack
spec:
  replicas: 1
  selector:
    matchLabels:
      app: obj-%[1]d
  template:
    metadata:
      labels:
        app: obj-%[1]d
    spec:
      containers:
      - name: main
        image: registry.example.com/org/image:1.2.3
        args: ["--flag-a=1", "--flag-b=2", "--flag-c=3"]
        env:
        - {name: A, value: "1"}
        - {name: B, value: "2"}
        - {name: C, value: "3"}
        resources:
          limits: {cpu: 500m, memory: 256Mi}
          requests: {cpu: 100m, memory: 64Mi}
`, i)
	}
	return b.String()
}

// BenchmarkRecordedIdentitiesCached is the per-pass cost after the cache: a manifest hash and a lookup.
func BenchmarkRecordedIdentitiesCached(b *testing.B) {
	want := compositionIdentity{Group: "composition.krateo.io", Resource: "mariadbs", Name: "db", Namespace: "openstack"}
	for _, n := range []int{10, 100, 500} {
		rel := &helmconfig.Release{Name: "db", Namespace: "openstack", Revision: 3, Manifest: manifestOf(n)}
		b.Run(fmt.Sprintf("objects=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if !recordedIdentities.candidate(rel).Owns(want) {
					b.Fatal("control: the identity was not read")
				}
			}
		})
	}
}

func BenchmarkCandidateFromRelease(b *testing.B) {
	want := compositionIdentity{Group: "composition.krateo.io", Resource: "mariadbs", Name: "db", Namespace: "openstack"}
	for _, n := range []int{10, 100, 500} {
		rel := &helmconfig.Release{Name: "db", Namespace: "openstack", Revision: 3, Manifest: manifestOf(n)}
		b.Run(fmt.Sprintf("objects=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if c := candidateFromRelease(rel); !c.Owns(want) {
					b.Fatalf("control: the identity was not read: %+v", c)
				}
			}
		})
	}
}
