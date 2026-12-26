package composition

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/archive"
	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/yaml"
)

// A parent-rendered composition is deleted for one of two reasons: its parent renders it at another version
// and will bring it back (a handover, the release must stay), or its parent does not render it any more
// (a removal, the release must go). isVersionMigrationHandover cannot tell them apart when the definition
// moves in the same upgrade that removes the composition: the versions differ either way, and the
// removed composition's release was left behind (#1027). Only the parent's own release says which it is.

// parentAnswer is what the parent's latest revision says about a composition being deleted.
type parentAnswer int

const (
	// parentKeeps: the revision renders the composition, so the parent brings it back.
	parentKeeps parentAnswer = iota
	// parentDropped: the revision is finished and does not render it, or the parent is being uninstalled.
	parentDropped
	// parentGone: the parent has no release. It was uninstalled, or its record was lost.
	parentGone
	// parentNotFinished: a revision is in progress, the answer is not there yet.
	parentNotFinished
	// parentMayFollow: the finished revision still renders the composition at the version being deleted, and
	// the one that replaces it may be about to be stored.
	parentMayFollow
	// parentRestores: a revision that began after the deletion renders the composition at the version being
	// deleted, and nothing followed it. A rollback of the upgrade that removed it does that.
	parentRestores
	// parentUnknown: nobody can say. The release stays, and somebody has to be told.
	parentUnknown
)

// A composition that was removed while its definition stayed, or went with it, is deleted at one version, and
// so is one that a person deletes. Apart from an unfinished parent and parentRestores nothing says that such a
// composition comes back, and it is uninstalled (#1059).

// parentRecordGrace is how long after the composition's deletion a finished revision that still renders the
// composition at the very version being deleted is asked again. A parent whose render changed without an
// edit of its own (a lookup) deletes first and stores the revision after its objects step, seconds later.
const parentRecordGrace = time.Minute

// parentReadGrace is how long after the composition's deletion a parent's release that cannot be read is asked
// again. After it the deletion goes on without the answer, or it could never end.
const parentReadGrace = 2 * time.Minute

// parentSettled is how old a revision that has the composition again must be before its release is kept for it.
// The recovery of an interrupted upgrade rolls back and then upgrades again, measured 24 to 36 seconds later,
// and that upgrade removes the composition for good: a release kept in between would belong to nobody.
const parentSettled = 5 * time.Minute

// helmHookAnnotation marks an object that Helm runs as a hook of the chart that renders it.
const helmHookAnnotation = "helm.sh/hook"

// parentReleaseOf is the Helm release that rendered o; ok is false when o does not name one. A composition
// that is parent-rendered by its label alone has none (see compositionMeta.IsParentRendered). A missing
// namespace is not guessed: a release looked up in the wrong place reads as "gone", and that uninstalls.
func parentReleaseOf(o *unstructured.Unstructured) (namespace, name string, ok bool) {
	a := o.GetAnnotations()
	namespace, name = a[compositionMeta.AnnotationKeyHelmReleaseNamespace], a[compositionMeta.AnnotationKeyHelmReleaseName]
	return namespace, name, namespace != "" && name != ""
}

// askParent reads the parent's latest revision with get and says what becomes of mg. why is for a person.
func askParent(ctx context.Context, mg *unstructured.Unstructured, get func(ctx context.Context, namespace, name string) (*helmconfig.Release, error), now time.Time) (answer parentAnswer, why string) {
	namespace, name, ok := parentReleaseOf(mg)
	if !ok {
		return parentUnknown, "it names no Helm release that rendered it"
	}
	parent := namespace + "/" + name
	rel, err := get(ctx, namespace, name)
	if err != nil {
		why := fmt.Sprintf("the release %s that rendered it cannot be read", parent)
		// The class of the refusal, never its text: that may repeat what was sent.
		if r := apierrors.ReasonForError(err); r != metav1.StatusReasonUnknown {
			why += fmt.Sprintf(" (%s)", r)
		}
		// One failed read says nothing about the parent. A composition whose definition did not move was
		// uninstalled on it, also in the middle of the parent's upgrade.
		if d := mg.GetDeletionTimestamp(); d != nil && now.Sub(d.Time) < parentReadGrace {
			return parentNotFinished, why + "; it is asked again"
		}
		return parentUnknown, why
	}
	if rel == nil {
		return parentGone, fmt.Sprintf("the release %s that rendered it is gone", parent)
	}
	rev := fmt.Sprintf("revision %d of %s", rel.Revision, parent)
	switch rel.Status {
	case helmconfig.StatusUninstalling, helmconfig.StatusUninstalled:
		return parentDropped, fmt.Sprintf("the release %s that rendered it is uninstalled", parent)
	case helmconfig.StatusPendingInstall, helmconfig.StatusPendingUpgrade, helmconfig.StatusPendingRollback:
		// Never judged by its manifest: written by this controller, a pending revision stores what is applied,
		// so it still names the composition its upgrade is removing (plumbing helm/v3, recordDriver.Create);
		// written by helm alone, it stores the new render.
		return parentNotFinished, fmt.Sprintf("%s is %s", rev, rel.Status)
	case helmconfig.StatusDeployed, helmconfig.StatusFailed:
	default:
		// Superseded too: something newer superseded it, and that record is missing or cannot be read.
		return parentUnknown, fmt.Sprintf("%s has the status %q", rev, rel.Status)
	}

	versions, err := renderedVersions(rel.Manifest, namespace, mg)
	if err != nil {
		return parentUnknown, fmt.Sprintf("the manifest of %s cannot be read", rev)
	}
	if len(versions) == 0 {
		return parentDropped, fmt.Sprintf("%s does not contain it", rev)
	}
	own := ownVersion(mg)
	for _, v := range versions {
		if v != own {
			return parentKeeps, fmt.Sprintf("%s contains it at %s", rev, v)
		}
	}
	d := mg.GetDeletionTimestamp()
	if d != nil && rel.Status == helmconfig.StatusDeployed && rel.Updated.After(d.Time) {
		if now.Sub(rel.Updated) < parentSettled {
			return parentNotFinished, fmt.Sprintf("%s began after the deletion and contains it, and an upgrade may follow", rev)
		}
		return parentRestores, fmt.Sprintf("%s began after the deletion and contains it", rev)
	}
	if d != nil && now.Sub(d.Time) < parentRecordGrace {
		return parentMayFollow, fmt.Sprintf("%s contains it at %s, the version being deleted, and may be about to be replaced", rev, own)
	}
	return parentKeeps, fmt.Sprintf("%s contains it at %s", rev, own)
}

// releaseKept is the text of the event for a release that stays behind. It has to say everything by itself:
// the composition is gone by the time anybody reads it.
func releaseKept(mg *unstructured.Unstructured, release, why string) string {
	of := ""
	if l := mg.GetLabels(); l[compositionMeta.CompositionDefinitionNameLabel] != "" {
		of = fmt.Sprintf(" of CompositionDefinition %s/%s", l[compositionMeta.CompositionDefinitionNamespaceLabel], l[compositionMeta.CompositionDefinitionNameLabel])
	}
	return fmt.Sprintf("Helm release %s/%s is still installed: it is not known whether composition %s (%s)%s was removed or replaced (%s). "+
		"If it was removed, uninstall the release by hand", mg.GetNamespace(), release, mg.GetName(), mg.GetKind(), of, why)
}

// asksParent reports whether mg's deletion asks its parent's release first. A composition that is a hook of its
// parent's chart does not: Helm deletes a hook in the middle of its operation and waits until it is gone, so
// waiting for that operation here would block both.
func asksParent(mg *unstructured.Unstructured) bool {
	return compositionMeta.IsParentRendered(mg) && mg.GetAnnotations()[helmHookAnnotation] == ""
}

// ownVersion is the version isVersionMigrationHandover compares: the origin stamp, else the delivered one.
func ownVersion(mg *unstructured.Unstructured) string {
	if v := compositionMeta.GetOriginVersion(mg); v != "" {
		return v
	}
	return mg.GroupVersionKind().Version
}

// renderedVersions lists the versions at which manifest contains mg: same group, kind, namespace and name.
// An object without a namespace is in the release's.
func renderedVersions(manifest, releaseNamespace string, mg *unstructured.Unstructured) ([]string, error) {
	want := mg.GroupVersionKind().GroupKind()
	var out []string
	var look func(obj map[string]any) error
	look = func(obj map[string]any) error {
		u := unstructured.Unstructured{Object: obj}
		if u.IsList() {
			items, _, err := unstructured.NestedSlice(obj, "items")
			if err != nil {
				return err
			}
			for _, it := range items {
				m, ok := it.(map[string]any)
				if !ok {
					return errors.New("a list item is not an object")
				}
				if err := look(m); err != nil {
					return err
				}
			}
			return nil
		}
		gv, err := schema.ParseGroupVersion(u.GetAPIVersion())
		if err != nil {
			return err
		}
		ns := u.GetNamespace()
		if ns == "" {
			ns = releaseNamespace
		}
		if gv.Group == want.Group && u.GetKind() == want.Kind && u.GetName() == mg.GetName() && ns == mg.GetNamespace() {
			out = append(out, gv.Version)
		}
		return nil
	}
	dec := yaml.NewYAMLOrJSONDecoder(strings.NewReader(manifest), 4096)
	for {
		var obj map[string]any
		if err := dec.Decode(&obj); errors.Is(err, io.EOF) {
			return out, nil
		} else if err != nil {
			return nil, err
		}
		if len(obj) == 0 {
			continue
		}
		if err := look(obj); err != nil {
			return nil, err
		}
	}
}

// successor says what comes after a composition that is being deleted.
type successor int

const (
	successorNone      successor = iota // nothing: it is a deletion
	successorUnsettled                  // the parent's own operation has not ended; ask again
	successorRestored                   // the parent brings this composition back
	successorTakesOver                  // the same composition at the definition's new version
	successorUnknown                    // the versions say "takes over", and the parent cannot be asked
	// successorGone: the versions say "takes over", and the parent has no release. That ends a composition whose
	// own release is there: its parent was uninstalled. When its own is missing too, the records were lost
	// together, as after a restore without them, and say nothing about who needs the objects.
	successorGone
)

// successorOf decides whether a deletion is one, or the end of an old version whose release lives on.
func (h *handler) successorOf(ctx context.Context, mg *unstructured.Unstructured, pkg *archive.Info, hc helmconfig.Client, releaseName string, log logging.Logger) (successor, string) {
	handover := isVersionMigrationHandover(mg, pkg)
	moved := handover || definitionMoved(mg, pkg)
	if !moved && !asksParent(mg) {
		return successorNone, ""
	}
	// The versions say "handover", and they say the same when the parent removed the composition in the
	// upgrade that moved the definition. The parent's own release decides (#1027). A child whose definition
	// did not move asks too: the upgrade that removed it may be rolled back, and then it comes back (#1059).
	answer, why := askParent(ctx, mg, func(ctx context.Context, namespace, name string) (*helmconfig.Release, error) {
		return hc.GetRelease(ctx, name, &helmconfig.GetConfig{Namespace: namespace})
	}, time.Now())
	switch {
	case answer == parentNotFinished, moved && answer == parentMayFollow:
		// The stuck-operation recovery of the parent's own controller ends a revision whose process died.
		return successorUnsettled, why
	case answer == parentRestores:
		return successorRestored, why
	case !handover:
		// Its origin stamp is older than the version it is served at (#199), so apart from an unfinished
		// parent nothing says that it is replaced: a deletion is one. That includes a parent that cannot
		// be read, or this deletion could never end.
	case answer == parentKeeps:
		return successorTakesOver, why
	case answer == parentUnknown:
		return successorUnknown, why
	}
	if handover && answer == parentGone {
		return successorGone, why
	}
	log.Info("The parent of this composition is not in the middle of an upgrade and does not bring it back; uninstalling", "definitionMoved", moved, "handover", handover, "release", releaseName, "why", why)
	return successorNone, why
}

func (h *handler) waitForParent(mg *unstructured.Unstructured, why string) error {
	err := fmt.Errorf("waiting to know whether this composition is removed or replaced: %s", why)
	h.eventRecorder.Event(mg, event.Normal(reasonWaitingForParent, "Delete", err.Error()))
	return err
}
