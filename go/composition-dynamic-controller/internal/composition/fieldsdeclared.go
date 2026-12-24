package composition

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/conditionreason"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/metrics"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	xcontext "github.com/krateo-platformops/unstructured-runtime/pkg/context"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/openapi"
	"k8s.io/client-go/rest"
	"k8s.io/kube-openapi/pkg/validation/spec"
)

// Fields a chart sets and their kind does not declare (core-provider#734).
//
// The API server drops such a field from what Helm 3 sends and tells nobody, so the setting has no effect.
// Helm 4 writes with a server-side apply, which the server refuses for the same field, and the whole upgrade
// with it. This check finds them while they are still harmless and reports them in the condition FieldsDeclared.
// It never changes what a pass does.
//
// It judges by the schemas the server publishes, with the conversion the server itself does first on an apply
// (managedfields.TypeConverter). It only reads. A dry run of the apply would give the same answer, but for the
// server a dry run is a write: admission webhooks judge and count it, the audit log keeps it, and an object whose
// immutable fields differ from the live one, such as the Job an older hook left, is refused with all its values.
//
// A content of a release is checked once. An answer that is not "all declared" is looked for again after a while,
// because it can change without the release (a newer CRD).
const (
	fieldsRecheck      = 10 * time.Minute
	fieldsCheckTimeout = 2 * time.Minute
	fieldsForgetAfter  = 24 * time.Hour // a composition this process no longer observes
	fieldsKeepSchemas  = time.Minute    // for the next composition; after a start they come one after the other

	fieldsNamedObjects = 10
	fieldsNamedPaths   = 5
)

type fieldFinding struct {
	object string   // Kind/name
	paths  []string // undeclared fields; empty: the object could not be checked
	why    string   // why it could not be
}

type fieldsVerdict struct {
	key       string
	condition metav1.Condition
	at, seen  time.Time
}

// fieldChecks remembers the last answer for each composition. The zero value is ready to use.
type fieldChecks struct {
	mu      sync.Mutex
	now     func() time.Time // nil: time.Now
	by      map[types.UID]fieldsVerdict
	schemas fieldSchemas
}

func (f *fieldChecks) clock() time.Time {
	if f.now != nil {
		return f.now()
	}
	return time.Now()
}

func (f *fieldChecks) known(uid types.UID, key string) (metav1.Condition, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.by[uid]
	now := f.clock()
	if !ok || v.key != key ||
		v.condition.Status != metav1.ConditionTrue && now.Sub(v.at) >= fieldsRecheck {
		return metav1.Condition{}, false
	}
	v.seen = now
	f.by[uid] = v
	return v.condition, true
}

func (f *fieldChecks) remember(uid types.UID, key string, c metav1.Condition) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.clock()
	if f.by == nil {
		f.by = map[types.UID]fieldsVerdict{}
	}
	for k, v := range f.by {
		if now.Sub(v.seen) > fieldsForgetAfter {
			delete(f.by, k)
		}
	}
	f.by[uid] = fieldsVerdict{key: key, condition: c, at: now, seen: now}
}

func (f *fieldChecks) forget(uid types.UID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.by, uid)
}

func (f *fieldChecks) counts() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := map[string]int{conditionreason.ReasonAllDeclared: 0, conditionreason.ReasonUndeclaredFields: 0, conditionreason.ReasonNotChecked: 0}
	for _, v := range f.by {
		n[v.condition.Reason]++
	}
	return n
}

// reportFieldsDeclared stamps FieldsDeclared for the release this pass leaves deployed; digest is its
// ComputeReleaseDigest. The caller's status write persists it.
func (h *handler) reportFieldsDeclared(ctx context.Context, mg *unstructured.Unstructured, rel *helmconfig.Release, digest string) {
	if h.kubeconfig == nil || rel == nil || digest == "" {
		return
	}
	sum := sha256.New()
	for _, k := range rel.Hooks { // Manifest, and so digest, is without them
		_, _ = io.WriteString(sum, k.Manifest+"\n---\n")
	}
	key := digest + "/" + hex.EncodeToString(sum.Sum(nil)[:8])
	c, ok := h.fields.known(mg.GetUID(), key)
	if !ok {
		cctx, cancel := context.WithTimeout(ctx, fieldsCheckTimeout)
		defer cancel()
		found, objects := h.fields.schemas.check(cctx, h.kubeconfig, rel)
		if ctx.Err() != nil { // the pass ends here; the next one asks
			return
		}
		c = fieldsCondition(found, objects)
		h.fields.remember(mg.GetUID(), key, c)
		if c.Status != metav1.ConditionTrue {
			xcontext.Logger(ctx).Warn("The chart's fields were checked against the kinds of this cluster", "release", rel.Name, "reason", c.Reason)
		}
	}
	if err := unstructuredtools.SetConditions(mg, c); err != nil {
		xcontext.Logger(ctx).Info("setting FieldsDeclared condition", "error", err.Error())
	}
	m := metrics.FromContext(ctx)
	for state, n := range h.fields.counts() {
		m.SetFieldsDeclared(ctx, state, n)
	}
}

// fieldSchemas holds the converters of the API versions the last checks needed. The zero value is ready to use.
type fieldSchemas struct {
	mu   sync.Mutex // also: one check at a time, because a schema read takes memory
	by   map[string]managedfields.TypeConverter
	drop *time.Timer
}

// check returns the objects of rel, hooks included, with a finding, and how many there are in all.
func (s *fieldSchemas) check(ctx context.Context, cfg *rest.Config, rel *helmconfig.Release) (out []fieldFinding, objects int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var served map[string]openapi.GroupVersionWithContext
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err == nil {
		served, err = dc.OpenAPIV3WithContext(ctx).PathsWithContext(ctx)
	}
	if err != nil {
		served = nil
	}
	if s.drop != nil {
		s.drop.Stop()
	}
	s.drop = time.AfterFunc(fieldsKeepSchemas, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.by = nil
	})
	texts := []string{rel.Manifest}
	for _, k := range rel.Hooks {
		texts = append(texts, k.Manifest)
	}
	for _, text := range texts {
		dec := yaml.NewYAMLOrJSONDecoder(strings.NewReader(text), 4096)
		for {
			u := &unstructured.Unstructured{}
			if err := dec.Decode(&u.Object); err != nil {
				if !errors.Is(err, io.EOF) { // the decoder does not find its place again
					objects++
					out = append(out, fieldFinding{object: "the rest of a manifest", why: "not readable"})
				}
				break
			}
			if len(u.Object) == 0 {
				continue
			}
			one := func(u *unstructured.Unstructured) {
				objects++
				if f := s.object(ctx, served, u); len(f.paths) > 0 || f.why != "" {
					out = append(out, f)
				}
			}
			if !u.IsList() {
				one(u)
				continue
			}
			_ = u.EachListItem(func(o runtime.Object) error { one(o.(*unstructured.Unstructured)); return nil })
		}
	}
	slices.SortFunc(out, func(a, b fieldFinding) int { return strings.Compare(a.object, b.object) })
	return out, objects
}

func (s *fieldSchemas) object(ctx context.Context, served map[string]openapi.GroupVersionWithContext, u *unstructured.Unstructured) fieldFinding {
	f := fieldFinding{object: u.GetKind() + "/" + u.GetName()}
	if u.GetName() == "" {
		f.object = u.GetKind() + "/" + u.GetGenerateName() + "*"
	}
	if served == nil {
		f.why = "the server's schemas could not be read"
		return f
	}
	path := "apis/" + u.GetAPIVersion()
	if u.GroupVersionKind().Group == "" {
		path = "api/" + u.GetAPIVersion()
	}
	gv, ok := served[path]
	if !ok {
		f.why = "its API version is not served"
		return f
	}
	conv, err := s.converter(ctx, gv)
	if err != nil {
		f.why = "the server's schemas could not be read"
		return f
	}
	_, err = conv.ObjectToTyped(u)
	if err == nil {
		return f
	}
	if f.paths = undeclaredPaths(err.Error()); len(f.paths) > 0 {
		if k := u.GetKind(); path == "api/v1" && (k == "Secret" || k == "ConfigMap") { // a key at the wrong depth: its name is content
			f.paths = []string{"(a field whose name is not shown)"}
		}
		return f
	}
	// What else the conversion refuses, an apply refuses too.
	switch text := err.Error(); {
	case strings.Contains(text, "no corresponding type"):
		f.why = "its kind is not served"
	case strings.Contains(text, "duplicate entries for key"):
		f.why = "a list has two entries with the same key"
	default:
		f.why = "a value does not have the type of its field"
	}
	return f
}

// converter is the one for gv as the server publishes it now: the URL holds the hash of the content.
func (s *fieldSchemas) converter(ctx context.Context, gv openapi.GroupVersionWithContext) (managedfields.TypeConverter, error) {
	url := gv.ServerRelativeURL()
	if c, ok := s.by[url]; ok {
		return c, nil
	}
	raw, err := gv.SchemaWithContext(ctx, "application/json")
	if err != nil {
		return nil, err
	}
	var doc struct { // without the paths, the larger part
		Components struct {
			Schemas map[string]*spec.Schema `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	c, err := managedfields.NewTypeConverter(doc.Components.Schemas, false)
	if err != nil {
		return nil, err
	}
	if s.by == nil {
		s.by = map[string]managedfields.TypeConverter{}
	}
	s.by[url] = c
	return c, nil
}

var (
	undeclaredField = regexp.MustCompile(`(\.[^\s:]+): field not declared in schema`)
	listKey         = regexp.MustCompile(`\[[^\]]*\]`) // [name="web"]: a value
	fieldPath       = regexp.MustCompile(`^[A-Za-z0-9_.$/\[\]()-]{1,200}$`)
)

// undeclaredPaths are the fields the conversion named, without the list keys. The rest of its text is not used.
func undeclaredPaths(text string) (paths []string) {
	for _, m := range undeclaredField.FindAllStringSubmatch(listKey.ReplaceAllString(text, "[]"), -1) {
		p := m[1]
		if !fieldPath.MatchString(p) {
			p = "(a field whose name is not shown)"
		}
		paths = append(paths, p)
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

// fieldsCondition is the ONE place the condition's value is decided.
//
//	an object has an undeclared field    False/UndeclaredFields, naming object and field
//	an object could not be checked       Unknown/NotChecked: never "all declared"
//	otherwise                            True/AllDeclared
func fieldsCondition(found []fieldFinding, objects int) metav1.Condition {
	var undeclared, unchecked []string
	for _, f := range found {
		if len(f.paths) == 0 {
			unchecked = append(unchecked, f.object+" ("+f.why+")")
			continue
		}
		undeclared = append(undeclared, f.object+" "+capped(f.paths, fieldsNamedPaths, ", "))
	}
	switch {
	case len(undeclared) > 0:
		msg := fmt.Sprintf("%d of the chart's %d objects set fields that their kind does not declare here. These fields have no effect, and a later version of this platform refuses them: %s",
			len(undeclared), objects, capped(undeclared, fieldsNamedObjects, "; "))
		if len(unchecked) > 0 {
			msg += fmt.Sprintf(". %d more could not be checked: %s", len(unchecked), capped(unchecked, fieldsNamedObjects, "; "))
		}
		return conditionreason.FieldsUndeclared.WithMessage(msg)
	case len(unchecked) > 0:
		return conditionreason.FieldsNotChecked.WithMessage(fmt.Sprintf("%d of the chart's %d objects could not be checked for undeclared fields: %s",
			len(unchecked), objects, capped(unchecked, fieldsNamedObjects, "; ")))
	}
	return conditionreason.FieldsAllDeclared.WithMessage("every field the chart sets is declared by its kind")
}

func capped(s []string, max int, sep string) string {
	if len(s) <= max {
		return strings.Join(s, sep)
	}
	return strings.Join(s[:max], sep) + fmt.Sprintf("%sand %d more", sep, len(s)-max)
}
