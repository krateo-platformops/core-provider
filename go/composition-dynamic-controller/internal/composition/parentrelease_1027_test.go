package composition

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// child1027 is a composition at v0-27-0 that its parent rendered, being deleted at deleted.
func child1027(deleted time.Time) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("composition.krateo.io/v0-27-0")
	u.SetKind("Config")
	u.SetNamespace("ns")
	u.SetName("defs")
	u.SetAnnotations(map[string]string{
		compositionMeta.AnnotationKeyHelmReleaseName:      "parent",
		compositionMeta.AnnotationKeyHelmReleaseNamespace: "platform",
		compositionMeta.AnnotationKeyOriginVersion:        "v0-27-0",
	})
	ts := metav1.NewTime(deleted)
	u.SetDeletionTimestamp(&ts)
	return u
}

const (
	other1027 = "---\napiVersion: composition.krateo.io/v0-26-0\nkind: Config\nmetadata: {name: main, namespace: ns}\n---\napiVersion: v1\nkind: ConfigMap\nmetadata: {name: defs, namespace: ns}\n"
	atNew1027 = other1027 + "---\napiVersion: composition.krateo.io/v0-26-0\nkind: Config\nmetadata: {name: defs, namespace: ns}\n"
	atOwn1027 = other1027 + "---\napiVersion: composition.krateo.io/v0-27-0\nkind: Config\nmetadata: {name: defs, namespace: ns}\n"
)

func TestAskParent_1027(t *testing.T) {
	now := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	justNow, longAgo := now.Add(-3*time.Second), now.Add(-parentRecordGrace)
	rel := func(status helmconfig.Status, manifest string) *helmconfig.Release {
		return &helmconfig.Release{Name: "parent", Namespace: "platform", Revision: 31, Status: status, Manifest: manifest}
	}
	begun := func(r *helmconfig.Release, at time.Time) *helmconfig.Release { r.Updated = at; return r }
	for _, c := range []struct {
		name    string
		rel     *helmconfig.Release
		err     error
		deleted time.Time
		want    parentAnswer
		says    string
	}{
		// Measured: the parent's own controller stores the OLD manifest while pending, helm alone the new one.
		{"pending, still names the version being removed", rel(helmconfig.StatusPendingUpgrade, atOwn1027), nil, justNow, parentNotFinished, "revision 31 of platform/parent is pending-upgrade"},
		{"pending, names the new version", rel(helmconfig.StatusPendingUpgrade, atNew1027), nil, justNow, parentNotFinished, "pending-upgrade"},
		{"pending, does not name it", rel(helmconfig.StatusPendingUpgrade, other1027), nil, justNow, parentNotFinished, "pending-upgrade"},
		{"pending for long", rel(helmconfig.StatusPendingRollback, other1027), nil, longAgo, parentNotFinished, "pending-rollback"},
		{"a first install pending", rel(helmconfig.StatusPendingInstall, other1027), nil, justNow, parentNotFinished, "pending-install"},

		{"finished without it: removed", rel(helmconfig.StatusDeployed, other1027), nil, justNow, parentDropped, "does not contain it"},
		{"finished with it at another version: replaced", rel(helmconfig.StatusDeployed, atNew1027), nil, justNow, parentKeeps, "at v0-26-0"},
		{"failed without it", rel(helmconfig.StatusFailed, other1027), nil, justNow, parentDropped, "does not contain it"},
		{"failed with it at another version", rel(helmconfig.StatusFailed, atNew1027), nil, justNow, parentKeeps, "at v0-26-0"},

		// A parent that changed through a lookup deletes first and stores the revision afterwards.
		{"finished with it at the version being deleted, just now", rel(helmconfig.StatusDeployed, atOwn1027), nil, justNow, parentMayFollow, "may be about to be replaced"},
		{"the same, after the grace", rel(helmconfig.StatusDeployed, atOwn1027), nil, longAgo, parentKeeps, "at v0-27-0"},

		// #1059: the upgrade that removed it was rolled back.
		{"a later revision has it again", begun(rel(helmconfig.StatusDeployed, atOwn1027), now.Add(-parentSettled)), nil, now.Add(-time.Hour), parentRestores, "began after the deletion"},
		{"a later revision has it again, just now", begun(rel(helmconfig.StatusDeployed, atOwn1027), now.Add(-parentSettled+time.Second)), nil, now.Add(-time.Hour), parentNotFinished, "an upgrade may follow"},
		{"a later revision does not have it", begun(rel(helmconfig.StatusDeployed, other1027), now.Add(-time.Second)), nil, justNow, parentDropped, "does not contain it"},
		{"an earlier revision has it", begun(rel(helmconfig.StatusDeployed, atOwn1027), justNow.Add(-time.Hour)), nil, longAgo, parentKeeps, "at v0-27-0"},
		// It stores what is applied, and so may still name what it was removing.
		{"a later revision failed", begun(rel(helmconfig.StatusFailed, atOwn1027), now), nil, longAgo, parentKeeps, "at v0-27-0"},

		{"the parent is uninstalled with it", rel(helmconfig.StatusUninstalling, atOwn1027), nil, justNow, parentDropped, "is uninstalled"},
		{"the parent's history was kept", rel(helmconfig.StatusUninstalled, atOwn1027), nil, justNow, parentDropped, "is uninstalled"},
		{"the parent is gone", nil, nil, justNow, parentDropped, "is gone"},

		// One failed read is no answer: it is asked again for a while.
		{"the parent cannot be read, just now", nil, errors.New("connection reset: password=hunter2"), justNow, parentNotFinished, "cannot be read; it is asked again"},
		{"the parent cannot be read, a moment before the end", nil, errors.New("password=hunter2"), now.Add(-parentReadGrace + time.Second), parentNotFinished, "it is asked again"},
		{"the parent cannot be read for long", nil, errors.New("password=hunter2"), now.Add(-parentReadGrace), parentUnknown, "cannot be read"},
		{"the parent may not be read", nil, fmt.Errorf("get release failed: %w", apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "x", errors.New("password=hunter2"))), justNow, parentNotFinished, "cannot be read (Forbidden); it is asked again"},
		{"a manifest that is not YAML", rel(helmconfig.StatusDeployed, "a: [\n"), nil, justNow, parentUnknown, "cannot be read"},
		{"the latest that can be read is superseded", rel(helmconfig.StatusSuperseded, other1027), nil, justNow, parentUnknown, `"superseded"`},
		{"a status helm does not define", rel("odd", other1027), nil, justNow, parentUnknown, `"odd"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, why := askParent(context.Background(), child1027(c.deleted), func(_ context.Context, ns, name string) (*helmconfig.Release, error) {
				if ns != "platform" || name != "parent" {
					t.Fatalf("read %s/%s, want the release in the annotations", ns, name)
				}
				return c.rel, c.err
			}, now)
			if got != c.want || !strings.Contains(why, c.says) {
				t.Errorf("got %d %q, want %d with %q", got, why, c.want, c.says)
			}
			if strings.Contains(why, "hunter2") {
				t.Errorf("the reason repeats the error's text: %q", why)
			}
		})
	}
}

// A composition that names no release, or names it without its namespace: nobody is asked.
func TestAskParent_1027_WithoutARelease(t *testing.T) {
	for _, missing := range []string{compositionMeta.AnnotationKeyHelmReleaseName, compositionMeta.AnnotationKeyHelmReleaseNamespace} {
		mg := child1027(time.Now())
		a := mg.GetAnnotations()
		delete(a, missing)
		mg.SetAnnotations(a)
		got, _ := askParent(context.Background(), mg, func(context.Context, string, string) (*helmconfig.Release, error) {
			t.Errorf("without %s a release was read", missing)
			return nil, nil
		}, time.Now())
		if got != parentUnknown {
			t.Errorf("without %s: got %d, want parentUnknown: the release must stay", missing, got)
		}
	}
}

// What counts as "it" in the parent's manifest.
func TestRenderedVersions_1027(t *testing.T) {
	doc := func(api, kind, meta string) string {
		return "---\napiVersion: " + api + "\nkind: " + kind + "\nmetadata: {" + meta + "}\n"
	}
	for _, c := range []struct {
		name, manifest string
		want           string
	}{
		{"another name", doc("composition.krateo.io/v1", "Config", "name: defs2, namespace: ns"), ""},
		{"another namespace", doc("composition.krateo.io/v1", "Config", "name: defs, namespace: other"), ""},
		{"another Kind", doc("composition.krateo.io/v1", "Other", "name: defs, namespace: ns"), ""},
		{"another group", doc("example.org/v1", "Config", "name: defs, namespace: ns"), ""},
		{"no namespace: the release's, which is another", doc("composition.krateo.io/v1", "Config", "name: defs"), ""},
		{"inside a List", "---\napiVersion: v1\nkind: List\nitems:\n- apiVersion: composition.krateo.io/v1\n  kind: Config\n  metadata: {name: defs, namespace: ns}\n", "v1"},
		{"empty documents and comments", "---\n# nothing\n---\n" + doc("composition.krateo.io/v1", "Config", "name: defs, namespace: ns"), "v1"},
		{"its name only as a value", "---\napiVersion: v1\nkind: ConfigMap\nmetadata: {name: x, namespace: ns}\ndata: {config: defs}\n", ""},
	} {
		got, err := renderedVersions(c.manifest, "platform", child1027(time.Now()))
		if err != nil || strings.Join(got, " ") != c.want {
			t.Errorf("%s: %v, %v, want %q", c.name, got, err, c.want)
		}
	}
	mg := child1027(time.Now())
	mg.SetNamespace("platform")
	if got, err := renderedVersions(doc("composition.krateo.io/v1", "Config", "name: defs"), "platform", mg); err != nil || len(got) != 1 {
		t.Errorf("no namespace, and the release is in the composition's: %v, %v, want one", got, err)
	}
}
