package chart

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	"helm.sh/helm/v3/pkg/releaseutil"
	"sigs.k8s.io/yaml"
)

// core-provider#599 (Diego, 2026-11-21): a CompositionDefinition's status says what its chart
// creates, for the portal's blueprint page. core-provider renders the chart ITSELF, offline, with
// helm's own library: the same steps `helm install` takes before it talks to a cluster
// (dependency processing, values coalescing and schema validation, template rendering, and the
// hook/manifest split), with no cluster at all. Not chart-inspector, which answers per composition
// with that composition's values and returns traced API calls, not rendered kinds.
//
// What is counted is the release MANIFEST at the chart's default values (see v1alpha1.ChartContents
// for why hooks and crds/ are not part of it).

// ContentsValues is ChartContents.Values: the render uses the chart's own defaults only.
const ContentsValues = "default"

// ContentsValuesWithRenderValues is ChartContents.Values when the root chart's Chart.yaml names a render
// values file (RenderValuesAnnotation) and the render used it (core-provider#906).
const ContentsValuesWithRenderValues = "default+render-values"

// RenderValuesAnnotation is the root chart's Chart.yaml annotation naming, relative to the chart root,
// a file of the chart package whose values are the user values of the offline render, as
// `helm template -f <file>` would pass them (core-provider#906). It lets a chart whose schema requires
// an input with no sensible default (a tenant name) still have its images and contents recorded. The
// file is part of the chart package, so the OCI chart digest covers it. Only the ROOT chart's annotation
// is read; a subchart's is ignored.
const RenderValuesAnnotation = "krateo.io/render-values"

// Contents renders the chart under dir in fsys at its default values and counts the release
// manifest's objects by kind. It never fails: a chart that cannot be rendered at its defaults
// returns Unknown with the reason, so the result can always be recorded. It is memoised by the
// digest of every file under dir, so a chart is rendered once, not on every reconcile, and a changed
// file is never served a stale result.
func Contents(fsys fs.FS, dir string) v1alpha1.ChartContents {
	return Render(fsys, dir).Contents
}

// Render is RenderWith with DefaultCapabilities: a render with no cluster to ask, whose result records
// Source "default". The reconciler never calls it; it takes the capabilities of the cluster the
// definition deploys to (core-provider#909).
func Render(fsys fs.FS, dir string) Rendered {
	return RenderWith(fsys, dir, DefaultCapabilities())
}

// Rendered is what one offline render of a chart yields: the kinds it creates (status.contents) and
// the images its pods run (status.chartImages, core-provider#534). Both come from the same render of
// the same files, memoised together, so the images are never read from a second fetch or a second
// render, and a chart is rendered once, not on every reconcile.
type Rendered struct {
	Contents v1alpha1.ChartContents
	Images   ImagesResult
}

// RenderWith is the render Contents describes, with the images of the same render, as a cluster with
// capabilities caps would see it (.Capabilities). It never fails: see Contents. The memo key includes
// the capabilities, so the same chart bytes are rendered again when the served APIs differ.
func RenderWith(fsys fs.FS, dir string, caps Capabilities) Rendered {
	files, key, err := chartFiles(fsys, dir)
	if err != nil {
		msg := fmt.Sprintf("the chart's files cannot be read: %v", err)
		return Rendered{
			Contents: v1alpha1.ChartContents{Values: ContentsValues, Unknown: msg},
			Images:   ImagesResult{Unknown: capUnknown(msg)},
		}
	}
	key += "\n" + caps.key()
	if r, ok := contentsCache.get(key); ok {
		return copyRendered(r)
	}
	r := renderChart(files, caps)
	contentsCache.put(key, r)
	return copyRendered(r)
}

// copyRendered keeps the memoised value from being mutated through a caller's copy.
func copyRendered(r Rendered) Rendered {
	if r.Contents.Kinds != nil {
		r.Contents.Kinds = append([]v1alpha1.ChartContentsKind(nil), r.Contents.Kinds...)
	}
	if r.Images.Images != nil {
		r.Images.Images = append([]v1alpha1.ChartImage(nil), r.Images.Images...)
	}
	return r
}

// chartFiles reads every regular file under dir, with paths relative to dir, and their digest.
func chartFiles(fsys fs.FS, dir string) ([]*loader.BufferedFile, string, error) {
	var files []*loader.BufferedFile
	err := fs.WalkDir(fsys, dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(p, dir), "/")
		files = append(files, &loader.BufferedFile{Name: rel, Data: b})
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	h := sha256.New()
	fmt.Fprintf(h, "max=%d images=%d\n", v1alpha1.ChartContentsMaxKinds, v1alpha1.ChartImagesMax)
	for _, f := range files {
		fmt.Fprintf(h, "%s %d\n", f.Name, len(f.Data))
		h.Write(f.Data)
	}
	return files, hex.EncodeToString(h.Sum(nil)), nil
}

// renderChart is the uncached render, a pure function of the files and the capabilities.
func renderChart(files []*loader.BufferedFile, capabilities Capabilities) Rendered {
	// valuesLabel is ChartContents.Values of an Unknown result: what the attempted render used. It
	// changes to ContentsValuesWithRenderValues once the render values file has been read.
	valuesLabel, imagesLabel := ContentsValues, ChartImagesRenderedWith
	unknown := func(version, format string, a ...any) Rendered {
		msg := capUnknown(fmt.Sprintf(format, a...))
		return Rendered{
			Contents: v1alpha1.ChartContents{ChartVersion: version, Values: valuesLabel, Unknown: msg},
			Images:   ImagesResult{Unknown: msg},
		}
	}
	chrt, err := loader.LoadFiles(files)
	if err != nil {
		return unknown("", "the chart cannot be loaded: %v", err)
	}
	version := chrt.Metadata.Version
	// As `helm install` does: a dependency declared in Chart.yaml but not vendored in charts/ makes
	// the install fail, so the render does not pretend the subchart renders nothing.
	if deps := chrt.Metadata.Dependencies; len(deps) > 0 {
		if err := checkDependencies(chrt, deps); err != nil {
			return unknown(version, "a dependency of the chart is missing: %v", err)
		}
	}
	// The render values the root chart's annotation names (core-provider#906), or none.
	userVals := map[string]interface{}{}
	// with is what the messages below add to "default values" when the render values were applied.
	with, renderValues := "", ""
	if p, ok := chrt.Metadata.Annotations[RenderValuesAnnotation]; ok {
		v, err := readRenderValues(files, p)
		if err != nil {
			return unknown(version, "%s: %v", RenderValuesAnnotation, err)
		}
		userVals = v
		valuesLabel, imagesLabel = ContentsValuesWithRenderValues, ChartImagesRenderedWithRenderValues
		with = " with its render values (" + shownPath(p) + ")"
		renderValues = shownPath(p)
	}
	// Dependency conditions and tags, evaluated against the values (as `helm install` does, with the
	// user values), decide which subcharts render.
	if err := chartutil.ProcessDependenciesWithMerge(chrt, userVals); err != nil {
		return unknown(version, "the chart's dependencies cannot be resolved at its default values%s: %v", with, err)
	}
	caps := capabilities.helm()
	// ToRenderValues coalesces the defaults (subcharts included) and validates them against every
	// values.schema.json, so defaults that violate the chart's own schema are reported, not rendered.
	vals, err := chartutil.ToRenderValues(chrt, userVals,
		chartutil.ReleaseOptions{Name: "contents", Namespace: "default", Revision: 1, IsInstall: true}, caps)
	if err != nil {
		return unknown(version, "the chart's default values%s are not valid for it: %v", with, err)
	}
	// engine.Render, not RenderWithClient: no cluster. A template's `lookup` returns an empty
	// result, as in `helm template`.
	rendered, err := engine.Render(chrt, vals)
	if err != nil {
		return unknown(version, "the chart does not render at its default values%s: %v", with, err)
	}
	for name := range rendered {
		if strings.HasSuffix(name, "NOTES.txt") {
			delete(rendered, name)
		}
	}
	// helm's own split: hooks are kept out of the release manifest.
	hooks, manifests, err := releaseutil.SortManifests(rendered, caps.APIVersions, releaseutil.InstallOrder)
	if err != nil {
		return unknown(version, "the rendered chart is not valid Kubernetes YAML: %v", err)
	}
	counts := map[[2]string]int{}
	for _, m := range manifests {
		if err := countManifest(counts, m); err != nil {
			return unknown(version, "the rendered %s cannot be read: %v", path.Base(m.Name), err)
		}
	}
	// The images are those of every rendered object, hooks included: a hook's pod runs, so its image is
	// an image the chart runs, though helm keeps the hook out of the release manifest (and out of the
	// counts above).
	docs := make([]string, 0, len(manifests)+len(hooks))
	for _, m := range manifests {
		docs = append(docs, m.Content)
	}
	for _, h := range hooks {
		docs = append(docs, h.Manifest)
	}
	c := summarise(version, counts)
	c.Values = valuesLabel
	imgs := ExtractImages(docs)
	imgs.RenderedWith = imagesLabel
	imgs.RenderValues = renderValues
	imgs.Capabilities = capabilities.Status()
	return Rendered{Contents: c, Images: imgs}
}

// shownPath is the annotation's path as the messages show it, bounded.
func shownPath(p string) string {
	if len(p) > 128 {
		return p[:128] + "..."
	}
	return p
}

// readRenderValues reads the render values file the annotation names. The path must be relative and,
// once cleaned, must not climb out of the chart (no ".." segment); the file must exist in the chart
// package and be a YAML map.
func readRenderValues(files []*loader.BufferedFile, p string) (map[string]interface{}, error) {
	shown := shownPath(p)
	if p == "" || strings.HasPrefix(p, "/") {
		return nil, fmt.Errorf("the path %q must be a relative path inside the chart", shown)
	}
	clean := path.Clean(p)
	for _, seg := range strings.Split(clean, "/") {
		if seg == ".." {
			return nil, fmt.Errorf("the path %q must not contain \"..\"", shown)
		}
	}
	for _, f := range files {
		if f.Name != clean {
			continue
		}
		var m map[string]interface{}
		if err := yaml.Unmarshal(f.Data, &m); err != nil {
			return nil, fmt.Errorf("the file %q is not a YAML map of values: %v", shown, err)
		}
		if m == nil {
			m = map[string]interface{}{}
		}
		return m, nil
	}
	return nil, fmt.Errorf("the file %q does not exist in the chart", shown)
}

// countManifest counts one rendered document: its own kind, or each item of a List.
func countManifest(counts map[[2]string]int, m releaseutil.Manifest) error {
	if m.Head == nil || m.Head.Kind == "" {
		return nil // an empty document renders nothing
	}
	if m.Head.Kind == "List" {
		var l struct {
			Items []struct {
				APIVersion string `json:"apiVersion"`
				Kind       string `json:"kind"`
			} `json:"items"`
		}
		if err := yaml.Unmarshal([]byte(m.Content), &l); err != nil {
			return err
		}
		for _, it := range l.Items {
			if it.Kind != "" {
				counts[[2]string{it.APIVersion, it.Kind}]++
			}
		}
		return nil
	}
	counts[[2]string{m.Head.Version, m.Head.Kind}]++
	return nil
}

// summarise orders the counts (count descending, then apiVersion, then kind) and caps the list.
func summarise(version string, counts map[[2]string]int) v1alpha1.ChartContents {
	kinds := make([]v1alpha1.ChartContentsKind, 0, len(counts))
	for k, n := range counts {
		kinds = append(kinds, v1alpha1.ChartContentsKind{APIVersion: k[0], Kind: k[1], Count: n})
	}
	sort.Slice(kinds, func(i, j int) bool {
		a, b := kinds[i], kinds[j]
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		if a.APIVersion != b.APIVersion {
			return a.APIVersion < b.APIVersion
		}
		return a.Kind < b.Kind
	})
	c := v1alpha1.ChartContents{ChartVersion: version, Values: ContentsValues}
	if len(kinds) > v1alpha1.ChartContentsMaxKinds {
		c.Omitted = len(kinds) - v1alpha1.ChartContentsMaxKinds
		kinds = kinds[:v1alpha1.ChartContentsMaxKinds]
	}
	c.Kinds = kinds
	return c
}

// contentsCache is a small bounded memo, least recently used first out.
var contentsCache = newContentsLRU(128)

type contentsLRU struct {
	mu    sync.Mutex
	max   int
	order []string
	items map[string]Rendered
}

func newContentsLRU(max int) *contentsLRU {
	return &contentsLRU{max: max, items: map[string]Rendered{}}
}

func (c *contentsLRU) get(k string) (Rendered, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.items[k]
	if ok {
		c.touch(k)
	}
	return v, ok
}

func (c *contentsLRU) put(k string, v Rendered) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.items[k]; !ok && len(c.items) >= c.max {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.items, oldest)
	}
	c.items[k] = v
	c.touch(k)
}

func (c *contentsLRU) touch(k string) {
	for i, x := range c.order {
		if x == k {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
	c.order = append(c.order, k)
}

// checkDependencies is helm v3.20.2's action.CheckDependencies (pkg/action/install.go), the check
// `helm install` makes: every dependency Chart.yaml declares must be vendored in charts/. It is
// mirrored rather than imported because helm's action package brings its SQL storage driver,
// kustomize and containerd into this binary (36 modules, measured with go mod tidy) for a ten-line
// predicate. Same rule and the same message.
func checkDependencies(ch *chart.Chart, reqs []*chart.Dependency) error {
	var missing []string
OUTER:
	for _, r := range reqs {
		for _, d := range ch.Dependencies() {
			if d.Name() == r.Name {
				continue OUTER
			}
		}
		missing = append(missing, r.Name)
	}
	if len(missing) > 0 {
		return fmt.Errorf("found in Chart.yaml, but missing in charts/ directory: %s", strings.Join(missing, ", "))
	}
	return nil
}

// UnknownMaxBytes bounds ChartContents.Unknown. The text is helm's render error, whose length the chart
// decides (a template can fail with an arbitrarily long message), and it lands in the definition's
// status on every reconcile; the CRD schema enforces the same bound.
const UnknownMaxBytes = v1alpha1.ChartContentsUnknownMaxLength

// capUnknown truncates s to UnknownMaxBytes on a rune boundary, marking that it was cut.
func capUnknown(s string) string {
	if len(s) <= UnknownMaxBytes {
		return s
	}
	const mark = " ... (truncated)"
	cut := UnknownMaxBytes - len(mark)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + mark
}
