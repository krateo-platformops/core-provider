package chart

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/plumbing/helm/getter"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// registry534 is an in-process OCI registry holding one chart per tag.
type registry534 struct {
	manifests map[string][]byte // manifest digest -> bytes
	blobs     map[string][]byte // blob digest -> bytes
	tags      map[string]string // tag -> manifest digest
}

// push stores archive as the chart layer and points tag at its manifest; it returns the manifest digest.
func (r *registry534) push(tag string, archive []byte) string {
	ld := digest.FromBytes(archive)
	r.blobs[ld.String()] = archive
	m := ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    ocispec.Descriptor{MediaType: "application/vnd.cncf.helm.config.v1+json", Digest: digest.FromString("{}"), Size: 2},
		Layers:    []ocispec.Descriptor{{MediaType: getter.ChartLayerMediaType, Digest: ld, Size: int64(len(archive))}},
	}
	mb, _ := json.Marshal(m)
	md := digest.FromBytes(mb).String()
	r.manifests[md] = mb
	r.tags[tag] = md
	return md
}

func (r *registry534) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	p := req.URL.Path
	switch {
	case p == "/v2/" || p == "/v2":
		w.WriteHeader(http.StatusOK)
	case strings.Contains(p, "/manifests/"):
		ref := p[strings.Index(p, "/manifests/")+len("/manifests/"):]
		d := ref
		if !strings.HasPrefix(ref, "sha256:") {
			d = r.tags[ref]
		}
		body, ok := r.manifests[d]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
		w.Header().Set("Docker-Content-Digest", d)
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		w.WriteHeader(http.StatusOK)
		if req.Method != http.MethodHead {
			_, _ = w.Write(body)
		}
	case strings.Contains(p, "/blobs/"):
		d := p[strings.Index(p, "/blobs/")+len("/blobs/"):]
		body, ok := r.blobs[d]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Docker-Content-Digest", d)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// The manifest digest status.chartImages.chartDigest is built from is the one a REAL registry served for the
// tag, through the real plumbing getter (no stub): the end-to-end the stub-getter test cannot show. Two tags
// with different content report different digests, each equal to the digest of that tag's manifest.
func TestChartFromSpec_ManifestDigestThroughARealRegistry(t *testing.T) {
	reg := &registry534{manifests: map[string][]byte{}, blobs: map[string][]byte{}, tags: map[string]string{}}
	srv := httptest.NewServer(reg)
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")

	dA := reg.push("1.0.0", mustChartArchive(t, "chart-a"))
	dB := reg.push("2.0.0", mustChartArchive(t, "chart-b"))
	if dA == dB {
		t.Fatal("the control is vacuous: two different charts have the same manifest digest")
	}

	for tag, want := range map[string]string{"1.0.0": dA, "2.0.0": dB} {
		f, err := ChartFromSpec(context.Background(), nil,
			&v1alpha1.ChartInfo{Url: "oci://" + host + "/test/demo-chart", Version: tag}, "")
		if err != nil {
			t.Fatalf("%s: %v", tag, err)
		}
		if f.ManifestDigest != want {
			t.Errorf("%s: ManifestDigest = %q, want the registry's %q", tag, f.ManifestDigest, want)
		}
	}
}
