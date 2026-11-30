package processor

import (
	"fmt"
	"testing"

	"github.com/krateo-platformops/plumbing/helm"
)

const (
	tpA = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	tpB = "00-11111111111111111111111111111111-2222222222222222-01"
)

func digestOf(t *testing.T, manifest string) string {
	t.Helper()
	d, err := ComputeReleaseDigest(&helm.Release{Manifest: manifest})
	if err != nil {
		t.Fatalf("ComputeReleaseDigest: %v", err)
	}
	if d == "" {
		t.Fatalf("empty digest for %q", manifest)
	}
	// The digest Create/Update store must be the one Observe compares against.
	_, stored, err := DecodeMinRelease(&helm.Release{Manifest: manifest})
	if err != nil {
		t.Fatalf("DecodeMinRelease: %v", err)
	}
	if stored != d {
		t.Fatalf("the two digest paths disagree: Observe %s, stored %s", d, stored)
	}
	return d
}

// (a) plumbing v1.118.0 stamps the annotations INSIDE a flow-style line. A line-based strip never
// saw them, so status.digest changed on every reconcile.
func TestStripTraceContext_FlowStyleAnnotations(t *testing.T) {
	for name, tmpl := range map[string]string{
		"annotations in flow style": "apiVersion: composition.krateo.io/v0-1-6\nkind: K\nmetadata:\n  name: x\n" +
			"  annotations: {a: b, krateo.io/traceparent: \"%s\", krateo.io/tracestate: \"v=%s\"}\nspec:\n  k: v\n",
		"whole metadata in flow style": "apiVersion: composition.krateo.io/v0-1-6\nkind: K\n" +
			"metadata: {name: x, annotations: {a: b, krateo.io/traceparent: \"%s\", krateo.io/tracestate: \"v=%s\"}}\nspec:\n  k: v\n",
	} {
		t.Run(name, func(t *testing.T) {
			a := digestOf(t, fmt.Sprintf(tmpl, tpA, "a"))
			b := digestOf(t, fmt.Sprintf(tmpl, tpB, "b"))
			if a != b {
				t.Fatalf("digest must not depend on the traceparent/tracestate value: %s vs %s", a, b)
			}
		})
	}
}

// (b) the same in block style, and block and flow style of one document agree.
func TestStripTraceContext_BlockStyleAnnotations(t *testing.T) {
	block := "apiVersion: composition.krateo.io/v0-1-6\nkind: K\nmetadata:\n  name: x\n  annotations:\n" +
		"    a: b\n    krateo.io/traceparent: \"%s\"\n    krateo.io/tracestate: \"v=%s\"\nspec:\n  k: v\n"
	flow := "apiVersion: composition.krateo.io/v0-1-6\nkind: K\nmetadata:\n  name: x\n" +
		"  annotations: {a: b, krateo.io/traceparent: \"%s\", krateo.io/tracestate: \"v=%s\"}\nspec:\n  k: v\n"
	a := digestOf(t, fmt.Sprintf(block, tpA, "a"))
	b := digestOf(t, fmt.Sprintf(block, tpB, "b"))
	if a != b {
		t.Fatalf("block style: digest must not depend on the traceparent: %s vs %s", a, b)
	}
	if f := digestOf(t, fmt.Sprintf(flow, tpA, "a")); f != a {
		t.Fatalf("block and flow style of the same document must hash alike: %s vs %s", a, f)
	}
}

// (c) a real content change still changes the digest, in either style.
func TestStripTraceContext_ContentChangeStillChangesDigest(t *testing.T) {
	tmpl := "apiVersion: composition.krateo.io/v0-1-6\nkind: K\nmetadata:\n  name: x\n" +
		"  annotations: {a: %s, krateo.io/traceparent: \"" + tpA + "\"}\nspec:\n  k: %s\n"
	base := digestOf(t, fmt.Sprintf(tmpl, "b", "v"))
	if d := digestOf(t, fmt.Sprintf(tmpl, "b", "w")); d == base {
		t.Fatalf("a changed spec value must change the digest")
	}
	if d := digestOf(t, fmt.Sprintf(tmpl, "c", "v")); d == base {
		t.Fatalf("a changed non-trace annotation must change the digest")
	}
}

// Only the second document of a release carries the stamp; the first keeps its bytes.
func TestStripTraceContext_OnlyTheStampedDocumentIsRewritten(t *testing.T) {
	plain := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: plain\ndata:\n  k: |\n    a\n\n    b\n"
	stamped := "apiVersion: composition.krateo.io/v0-1-6\nkind: K\nmetadata:\n  name: x\n  annotations: {krateo.io/traceparent: \"%s\"}\n"
	got, err := stripTraceContext(plain + "---\n" + fmt.Sprintf(stamped, tpA))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) < len(plain) || got[:len(plain)] != plain {
		t.Fatalf("a document without the stamp must stay byte-identical, got:\n%s", got)
	}
}

// (d) no stamp anywhere: the manifest is returned untouched, so its digest does not move.
func TestStripTraceContext_NoStampIsByteIdentical(t *testing.T) {
	for _, m := range []string{
		"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\ndata:\n  k: |\n    a\n\n    b\n",
		"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n  annotations: {a: b}\n",
	} {
		got, err := stripTraceContext(m)
		if err != nil {
			t.Fatal(err)
		}
		if got != m {
			t.Fatalf("manifest without trace annotations must be unchanged, got:\n%s", got)
		}
	}
}
