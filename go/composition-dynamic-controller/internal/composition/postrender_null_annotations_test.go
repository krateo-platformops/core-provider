package composition

import (
	"bytes"
	"testing"

	"github.com/krateo-platformops/plumbing/helm/utils"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

// The cdc builds its post-renderer with utils.LabelPostRenderFromSpec (composition.go, three
// sites) and helm calls Run on the rendered manifest. plumbing v1.118.0 kept a null top-level
// `annotations:` on a document it stamped no annotations on, so helm's three-way patch wiped
// annotations other controllers own (GKE's cloud.google.com/neg on a Service) and every
// reconcile produced a new helm revision. v1.118.1 (plumbing#250) drops it again.
func TestPostRenderDropsNullTopLevelAnnotations(t *testing.T) {
	mg := &unstructured.Unstructured{}
	mg.SetAPIVersion("composition.krateo.io/v0-1-0")
	mg.SetKind("Portal")
	mg.SetName("p")
	mg.SetNamespace("ns")
	mg.SetUID("uid-1")

	cases := []struct {
		name    string
		in      string
		wantKey bool
	}{
		{
			name: "null annotations is dropped",
			in: `apiVersion: v1
kind: Service
metadata:
  name: authn
  labels:
    app.kubernetes.io/name: authn
  annotations:
spec:
  type: ClusterIP
  ports:
    - port: 8082
`,
			wantKey: false,
		},
		{
			name: "control: non-empty annotations is kept",
			in: `apiVersion: v1
kind: Service
metadata:
  name: authn
  labels:
    app.kubernetes.io/name: authn
  annotations:
    cloud.google.com/neg: '{"ingress":true}'
spec:
  type: ClusterIP
  ports:
    - port: 8082
`,
			wantKey: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pr, err := utils.LabelPostRenderFromSpec(mg, statusRetryPluralizer{}, "krateo-system")
			if err != nil {
				t.Fatal(err)
			}
			out, err := pr.Run(bytes.NewBufferString(tc.in))
			if err != nil {
				t.Fatal(err)
			}
			var doc map[string]any
			if err := yaml.Unmarshal(out.Bytes(), &doc); err != nil {
				t.Fatalf("output is not YAML: %v\n%s", err, out.String())
			}
			md, _ := doc["metadata"].(map[string]any)
			if md == nil {
				t.Fatalf("no metadata in output:\n%s", out.String())
			}
			a, has := md["annotations"]
			if has != tc.wantKey {
				t.Fatalf("metadata.annotations present=%v (value %#v), want %v\n%s", has, a, tc.wantKey, out.String())
			}
			if tc.wantKey {
				m, _ := a.(map[string]any)
				if _, ok := m["cloud.google.com/neg"]; !ok {
					t.Fatalf("existing annotation lost: %#v", a)
				}
			}
		})
	}
}
