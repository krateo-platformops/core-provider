package processor

import (
	"fmt"
	"io"
	"strings"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/hasher"
	"github.com/krateo-platformops/plumbing/helm"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	sigsyaml "sigs.k8s.io/yaml"
)

func DecodeMinRelease(rel *helm.Release) ([]MinimalMetadata, string, error) {
	return DecodeRelease[MinimalMetadata](rel)
}

func DecodeUnstructuredRelease(rel *helm.Release) ([]unstructured.Unstructured, string, error) {
	return DecodeRelease[unstructured.Unstructured](rel)
}

// DecodeRelease returns the release's objects plus a content digest. The digest is computed from
// the traceparent-stripped manifest (identical to ComputeReleaseDigest) so the value Create/Update
// store in status.digest matches what Observe compares against; the objects are decoded from the
// original manifest so they retain their real annotations.
func DecodeRelease[T any, PT interface {
	*T
	MinimalMetaObject
}](rel *helm.Release) ([]T, string, error) {
	if rel == nil {
		return nil, "", nil
	}
	// 1. Fast path: Empty manifest
	if strings.TrimSpace(rel.Manifest) == "" {
		return nil, "", nil
	}

	h := hasher.NewFNVObjectHash()

	// 2. Digest: hash the traceparent-STRIPPED manifest, byte-identical to
	// ComputeReleaseDigest. The digest this returns is stored in status.digest by Create/Update,
	// and Observe compares against it using ComputeReleaseDigest — the two MUST hash the same
	// content or every reconcile sees a spurious diff. The per-reconcile krateo.io/traceparent
	// (+ tracestate) annotations, stamped on EVERY resource including nested *.krateo.io CR
	// children, change each cycle; stripping them here keeps the digest content-only (no churn).
	stripped, err := stripTraceContext(rel.Manifest)
	if err != nil {
		return nil, "", err
	}
	if err := h.SumHashStrings(stripped); err != nil {
		return nil, "", err
	}

	// 3. Decoder Setup — decode the ORIGINAL manifest for the returned object list (the objects
	// must keep their real annotations); only the digest above is computed from the stripped copy.
	// We use a larger buffer (4096) to reduce read syscalls for large objects
	decoder := yaml.NewYAMLOrJSONDecoder(strings.NewReader(rel.Manifest), 4096)

	// Pre-allocate slice. Heuristic: 10 objects prevents resizing for most charts.
	objects := make([]T, 0, 10)

	for {
		// 4. OPTIMIZATION: Direct Decode
		// Instead of decoding to RawExtension (buffer) -> json.Unmarshal (struct),
		// we decode directly into the struct. This saves one massive allocation per object.
		var obj T
		err := decoder.Decode(&obj)

		if err != nil {
			if err == io.EOF {
				break
			}
			return nil, "", err
		}

		// 5. Filter Empty/Null Objects
		// Since we skipped RawExtension check, we validate the object itself.
		// If APIVersion is empty, it's likely a "---" separator or empty doc.
		p := PT(&obj)
		if p.GetAPIVersion() == "" {
			continue
		}

		objects = append(objects, obj)
	}

	return objects, h.GetHash(), nil
}

// ComputeReleaseDigest calculates the hash of the release manifest without decoding objects.
func ComputeReleaseDigest(rel *helm.Release) (string, error) {
	if strings.TrimSpace(rel.Manifest) == "" {
		return "", nil
	}

	h := hasher.NewFNVObjectHash()
	// Exclude the per-reconcile krateo.io/traceparent (+ tracestate) annotations from the
	// change-detection digest: their value differs on every reconcile (each is a new trace),
	// so hashing them would make the composition perpetually "out-of-date" and trigger a helm
	// Upgrade on every reconcile (churn). They are still stamped on the live resources for
	// trace propagation — just not counted as a content change.
	stripped, err := stripTraceContext(rel.Manifest)
	if err != nil {
		return "", err
	}
	err = h.SumHashStrings(stripped)
	if err != nil {
		return "", err
	}

	return h.GetHash(), nil
}

// Annotation keys the post-renderer stamps per reconcile (plumbing helm/utils LabelsPostRender).
const (
	annotationTraceparent = "krateo.io/traceparent"
	annotationTracestate  = "krateo.io/tracestate"
)

// stripTraceContext removes the krateo.io/traceparent and krateo.io/tracestate annotations from a
// rendered manifest so they do not affect the release digest.
//
// It is structural, not line based: since plumbing v1.118.0 the post-renderer edits metadata in the
// rendered bytes, so a chart that writes metadata or annotations in YAML flow style
// (`annotations: {a: b}`) gets the annotations stamped INSIDE that line, which a line strip never
// saw. Each YAML document that carries either key is parsed (sigs.k8s.io/yaml, the YAML 1.1 reader
// Kubernetes uses), the two keys are deleted from metadata.annotations, and an annotations map left
// empty is removed (the same document with `annotations: {}` or none hashes alike). That document is
// then hashed as its canonical encoding (sorted keys), so block and flow style agree.
//
// A document that carries neither key is left byte-identical, and so is a manifest that never had
// them: their digests do not move.
func stripTraceContext(manifest string) (string, error) {
	if !strings.Contains(manifest, annotationTraceparent) && !strings.Contains(manifest, annotationTracestate) {
		return manifest, nil
	}
	var out strings.Builder
	var doc strings.Builder
	flush := func() error {
		d := doc.String()
		doc.Reset()
		if !strings.Contains(d, annotationTraceparent) && !strings.Contains(d, annotationTracestate) {
			out.WriteString(d)
			return nil
		}
		stripped, err := stripTraceContextDoc(d)
		if err != nil {
			return err
		}
		out.WriteString(stripped)
		return nil
	}
	for _, line := range strings.SplitAfter(manifest, "\n") {
		if strings.TrimRight(line, " \t\r\n") == "---" {
			if err := flush(); err != nil {
				return "", err
			}
			out.WriteString(line)
			continue
		}
		doc.WriteString(line)
	}
	if err := flush(); err != nil {
		return "", err
	}
	return out.String(), nil
}

// stripTraceContextDoc is stripTraceContext for one YAML document.
func stripTraceContextDoc(d string) (string, error) {
	var obj map[string]interface{}
	if err := sigsyaml.Unmarshal([]byte(d), &obj); err != nil {
		return "", fmt.Errorf("stripping trace context for the release digest: %w", err)
	}
	md, _ := obj["metadata"].(map[string]interface{})
	ann, _ := md["annotations"].(map[string]interface{})
	if ann == nil {
		return d, nil
	}
	delete(ann, annotationTraceparent)
	delete(ann, annotationTracestate)
	if len(ann) == 0 {
		delete(md, "annotations")
	}
	b, err := sigsyaml.Marshal(obj)
	if err != nil {
		return "", fmt.Errorf("encoding a manifest for the release digest: %w", err)
	}
	return string(b), nil
}
