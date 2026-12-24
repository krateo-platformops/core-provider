package composition

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// Fields a chart sets and their kind does not declare (core-provider#734).
//
// The API server drops such a field from what Helm 3 sends and tells nobody, so the setting has no effect.
// Helm 4 writes with a server-side apply, which the server refuses for the same field, and the whole upgrade
// with it. This check finds them while they are still harmless: it asks the server with a dry run of a
// server-side apply, object by object, and reports the answer in the condition FieldsDeclared. It never
// changes what a pass does.
//
// The server is asked once per content of a release. An answer that is not "all declared" is asked for again
// after a while, because it can change without the release (a newer CRD).
const (
	fieldsRecheckFound   = time.Hour
	fieldsRecheckUnknown = 10 * time.Minute
	fieldsCheckTimeout   = 2 * time.Minute
	fieldsForgetAfter    = 24 * time.Hour // a composition this process no longer observes
	// An own limit: a release has more objects than the default of 5 requests per second answers in a pass.
	fieldsCheckQPS = 50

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
	mu  sync.Mutex
	now func() time.Time // nil: time.Now
	by  map[types.UID]fieldsVerdict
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
		v.condition.Status == metav1.ConditionFalse && now.Sub(v.at) >= fieldsRecheckFound ||
		v.condition.Status == metav1.ConditionUnknown && now.Sub(v.at) >= fieldsRecheckUnknown {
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
	if h.mapper == nil || h.kubeconfig == nil || rel == nil || digest == "" {
		return
	}
	sum := sha256.New()
	for _, k := range rel.Hooks { // Manifest, and so digest, is without them
		_, _ = io.WriteString(sum, k.Manifest+"\n---\n")
	}
	key := digest + "/" + hex.EncodeToString(sum.Sum(nil)[:8])
	c, ok := h.fields.known(mg.GetUID(), key)
	if !ok {
		cfg := rest.CopyConfig(h.kubeconfig)
		cfg.QPS, cfg.Burst = fieldsCheckQPS, 2*fieldsCheckQPS
		dyn, err := dynamic.NewForConfig(cfg)
		if err != nil {
			return
		}
		cctx, cancel := context.WithTimeout(ctx, fieldsCheckTimeout)
		defer cancel()
		found, objects := checkFields(cctx, dyn, h.mapper, rel)
		if ctx.Err() != nil { // the pass ends here; the next one asks
			return
		}
		c = fieldsCondition(found, objects)
		h.fields.remember(mg.GetUID(), key, c)
		if c.Status != metav1.ConditionTrue {
			xcontext.Logger(ctx).Warn("The chart's fields were checked against the kinds of this cluster", "release", rel.Name, "reason", c.Reason, "found", c.Message)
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

// checkFields asks the server about every object of rel, hooks included, and returns the ones with a finding
// and how many there are in all.
func checkFields(ctx context.Context, dyn dynamic.Interface, mapper apimeta.RESTMapper, rel *helmconfig.Release) (out []fieldFinding, objects int) {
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
				if f := checkObjectFields(ctx, dyn, mapper, rel.Namespace, u); len(f.paths) > 0 || f.why != "" {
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

func checkObjectFields(ctx context.Context, dyn dynamic.Interface, mapper apimeta.RESTMapper, namespace string, u *unstructured.Unstructured) fieldFinding {
	f := fieldFinding{object: u.GetKind() + "/" + u.GetName()}
	if u.GetName() == "" {
		f.object, f.why = u.GetKind()+"/"+u.GetGenerateName()+"*", "it has no fixed name"
		return f
	}
	gvk := u.GroupVersionKind()
	m, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		f.why = "its kind is not served"
		return f
	}
	u = u.DeepCopy()
	for _, k := range []string{"managedFields", "resourceVersion", "uid", "creationTimestamp"} { // the server's, not the chart's
		unstructured.RemoveNestedField(u.Object, "metadata", k)
	}
	var ri dynamic.ResourceInterface = dyn.Resource(m.Resource)
	if m.Scope.Name() == apimeta.RESTScopeNameNamespace {
		if u.GetNamespace() == "" {
			u.SetNamespace(namespace)
		}
		ri = dyn.Resource(m.Resource).Namespace(u.GetNamespace())
	}
	body, err := u.MarshalJSON()
	if err != nil {
		f.why = "not readable"
		return f
	}
	force := true // who holds the fields is not the question
	_, err = ri.Patch(ctx, u.GetName(), types.ApplyPatchType, body, metav1.PatchOptions{
		DryRun: []string{metav1.DryRunAll}, Force: &force, FieldManager: "krateo-composition-dynamic-controller",
	})
	if err == nil || apierrors.IsInvalid(err) { // the values are judged after the fields: a 422 has passed this question
		return f
	}
	if f.paths = undeclaredPaths(err.Error()); len(f.paths) > 0 {
		return f
	}
	var st apierrors.APIStatus
	if errors.As(err, &st) && st.Status().Code > 0 {
		f.why = fmt.Sprintf("the server refused the dry run with HTTP %d", st.Status().Code)
	} else {
		f.why = "the server did not answer"
	}
	return f
}

var (
	undeclaredField = regexp.MustCompile(`(\.[^\s:]+): field not declared in schema`)
	listKey         = regexp.MustCompile(`\[[^\]]*\]`) // [name="web"]: a value
	fieldPath       = regexp.MustCompile(`^[A-Za-z0-9_.$/\[\]()-]{1,200}$`)
)

// undeclaredPaths are the fields the server named, without the list keys. The rest of its text is not used.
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
