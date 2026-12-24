//go:build envtest

package composition

import (
	"strings"
	"testing"
	"time"

	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/release"
	"helm.sh/helm/v3/pkg/storage"
	"helm.sh/helm/v3/pkg/storage/driver"
	helmtime "helm.sh/helm/v3/pkg/time"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
)

// #1027 through the handler's own Delete, with the parent's revisions in Helm's own storage and in another
// namespace than the composition. In every case the definition is already on 1.1.11 and the composition at
// v1-1-10, so the versions say "handover": only the parent's release tells a removal from a replacement.
func TestEnvtest_1027_TheParentsReleaseDecides(t *testing.T) {
	e := start419(t)
	const platform = "platform-1027"
	e.namespace(t, platform)
	parents := storage.Init(driver.NewSecrets(e.kube.CoreV1().Secrets(platform)))

	const other = "---\napiVersion: v1\nkind: ConfigMap\nmetadata: {name: other}\n"
	at := func(ns, version string) string {
		return other + "---\napiVersion: composition.krateo.io/" + version + "\nkind: FireworksApp\nmetadata: {name: probe, namespace: " + ns + "}\n"
	}
	revision := func(t *testing.T, parent string, n int, status release.Status, manifest string) *release.Release {
		t.Helper()
		r := &release.Release{Name: parent, Namespace: platform, Version: n, Manifest: manifest,
			Chart: &chart.Chart{Metadata: &chart.Metadata{APIVersion: "v2", Name: "parent", Version: "0.1.0"}},
			Info:  &release.Info{Status: status, FirstDeployed: helmtime.Now(), LastDeployed: helmtime.Now()}}
		if err := parents.Create(r); err != nil {
			t.Fatal(err)
		}
		return r
	}

	// rolledBack is a deployed revision that began ago. A composition with "still" was deleted an hour ago.
	rolledBack := func(t *testing.T, parent string, n int, manifest string, ago time.Duration) *release.Release {
		t.Helper()
		r := revision(t, parent, n, release.StatusDeployed, manifest)
		r.Info.LastDeployed = helmtime.Now().Add(-ago)
		if err := parents.Update(r); err != nil {
			t.Fatal(err)
		}
		return r
	}

	for _, c := range []struct {
		name string
		// arrange writes the parent's revisions. finish, when it returns one, ends an unfinished upgrade.
		arrange   func(t *testing.T, ns, parent string) (finish func())
		noParent  bool // the composition does not say in which namespace the parent's release is
		taken     bool // the new version's controller has it already: the origin stamp is older than the version it is served at
		still     bool // the definition is on the version the composition was created at
		hook      bool // the composition is a hook of the parent's chart
		installed bool // after the last Delete
		event     string
		waits     string // what the first Delete says when it waits; %s is the parent
	}{
		{name: "removed", event: "",
			arrange: func(t *testing.T, ns, parent string) func() {
				revision(t, parent, 1, release.StatusSuperseded, at(ns, "v1-1-10"))
				revision(t, parent, 2, release.StatusDeployed, other)
				return nil
			}},
		{name: "replaced", installed: true, event: "handed over to the new version",
			arrange: func(t *testing.T, ns, parent string) func() {
				revision(t, parent, 1, release.StatusSuperseded, at(ns, "v1-1-10"))
				revision(t, parent, 2, release.StatusDeployed, at(ns, "v1-1-11"))
				return nil
			}},
		// The pending revision still holds the applied manifest, as this controller writes it.
		{name: "removed by an upgrade that is still running",
			arrange: func(t *testing.T, ns, parent string) func() {
				first := revision(t, parent, 1, release.StatusDeployed, at(ns, "v1-1-10"))
				second := revision(t, parent, 2, release.StatusPendingUpgrade, at(ns, "v1-1-10"))
				return func() {
					first.Info.Status = release.StatusSuperseded
					second.Info.Status, second.Manifest = release.StatusDeployed, other
					for _, r := range []*release.Release{first, second} {
						if err := parents.Update(r); err != nil {
							t.Fatal(err)
						}
					}
				}
			}},
		{name: "replaced by an upgrade that is still running", installed: true, event: "handed over to the new version",
			arrange: func(t *testing.T, ns, parent string) func() {
				first := revision(t, parent, 1, release.StatusDeployed, at(ns, "v1-1-10"))
				second := revision(t, parent, 2, release.StatusPendingUpgrade, at(ns, "v1-1-10"))
				return func() {
					first.Info.Status = release.StatusSuperseded
					second.Info.Status, second.Manifest = release.StatusDeployed, at(ns, "v1-1-11")
					for _, r := range []*release.Release{first, second} {
						if err := parents.Update(r); err != nil {
							t.Fatal(err)
						}
					}
				}
			}},
		// The definition is already on the version the composition is served at, so the versions alone say
		// "plain deletion". The parent may still be rolled back to a revision that has the composition.
		{name: "taken over, upgrade still running", taken: true,
			arrange: func(t *testing.T, ns, parent string) func() {
				first := revision(t, parent, 1, release.StatusDeployed, at(ns, "v1-1-9"))
				second := revision(t, parent, 2, release.StatusPendingUpgrade, at(ns, "v1-1-9"))
				return func() {
					first.Info.Status = release.StatusSuperseded
					second.Info.Status, second.Manifest = release.StatusDeployed, other
					for _, r := range []*release.Release{first, second} {
						if err := parents.Update(r); err != nil {
							t.Fatal(err)
						}
					}
				}
			}},
		// #1059: the upgrade removes the composition and leaves the definition alone, or removes it too.
		{name: "removed, definition not moved, upgrade still running", still: true,
			arrange: func(t *testing.T, ns, parent string) func() {
				first := revision(t, parent, 1, release.StatusDeployed, at(ns, "v1-1-10"))
				second := revision(t, parent, 2, release.StatusPendingUpgrade, at(ns, "v1-1-10"))
				return func() {
					first.Info.Status = release.StatusSuperseded
					second.Info.Status, second.Manifest = release.StatusDeployed, other
					for _, r := range []*release.Release{first, second} {
						if err := parents.Update(r); err != nil {
							t.Fatal(err)
						}
					}
				}
			}},
		{name: "removed, definition not moved, upgrade rolled back", still: true, installed: true, event: "comes back",
			arrange: func(t *testing.T, ns, parent string) func() {
				first := revision(t, parent, 1, release.StatusDeployed, at(ns, "v1-1-10"))
				revision(t, parent, 2, release.StatusPendingUpgrade, at(ns, "v1-1-10"))
				return func() {
					first.Info.Status = release.StatusSuperseded
					if err := parents.Update(first); err != nil {
						t.Fatal(err)
					}
					rolledBack(t, parent, 3, at(ns, "v1-1-10"), parentSettled)
				}
			}},
		// The recovery goes on with the upgrade that was interrupted.
		{name: "removed, rolled back and upgraded again", still: true,
			arrange: func(t *testing.T, ns, parent string) func() {
				revision(t, parent, 1, release.StatusSuperseded, at(ns, "v1-1-10"))
				back := rolledBack(t, parent, 2, at(ns, "v1-1-10"), 30*time.Second)
				return func() {
					back.Info.Status = release.StatusSuperseded
					if err := parents.Update(back); err != nil {
						t.Fatal(err)
					}
					revision(t, parent, 3, release.StatusDeployed, other)
				}
			}, waits: "revision 2 of %s began after the deletion and contains it"},
		{name: "deleted by hand, definition not moved", still: true,
			arrange: func(t *testing.T, ns, parent string) func() {
				rolledBack(t, parent, 1, at(ns, "v1-1-10"), 2*time.Hour)
				return nil
			}},
		// #199: the stamp of a composition that was moved in place stays behind, and a deletion is one.
		{name: "deleted by hand after a move", taken: true,
			arrange: func(t *testing.T, ns, parent string) func() {
				revision(t, parent, 1, release.StatusDeployed, at(ns, "v1-1-10"))
				return nil
			}},
		{name: "deleted by hand, no parent", taken: true, noParent: true,
			arrange: func(*testing.T, string, string) func() { return nil }},
		// Helm waits for a deleted hook before its upgrade goes on, so this must not wait for the upgrade.
		{name: "a hook of a running upgrade", taken: true, hook: true,
			arrange: func(t *testing.T, ns, parent string) func() {
				revision(t, parent, 1, release.StatusDeployed, other)
				revision(t, parent, 2, release.StatusPendingUpgrade, other)
				return nil
			}},
		{name: "the parent is gone", arrange: func(*testing.T, string, string) func() { return nil }},
		{name: "the parent is gone, but where it was is not known", noParent: true, installed: true, event: reasonReleaseKept,
			arrange: func(*testing.T, string, string) func() { return nil }},
		// Helm skips a record it cannot decode, so this must not read as "gone".
		{name: "the parent's record is damaged", installed: true, event: reasonReleaseKept,
			arrange: func(t *testing.T, ns, parent string) func() {
				revision(t, parent, 1, release.StatusDeployed, other)
				damage1027(t, e, platform, parent, 1)
				return nil
			}},
		{name: "the parent's newest record is damaged", installed: true, event: reasonReleaseKept,
			arrange: func(t *testing.T, ns, parent string) func() {
				revision(t, parent, 1, release.StatusSuperseded, other)
				revision(t, parent, 2, release.StatusDeployed, at(ns, "v1-1-11"))
				damage1027(t, e, platform, parent, 2)
				return nil
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			key := strings.NewReplacer(" ", "-", ",", "", "'", "").Replace(c.name)
			ns, parent := "c1027-"+key, "p-"+key
			e.namespace(t, ns)
			definition := "1.1.11"
			if c.taken || c.still {
				definition = "1.1.10"
			}
			e.definition(t, ns, "fireworks-app", definition)
			annotations := map[string]string{
				compositionMeta.AnnotationKeyHelmReleaseName:      parent,
				compositionMeta.AnnotationKeyHelmReleaseNamespace: platform,
				compositionMeta.AnnotationKeyOriginVersion:        fireGVR419.Version,
			}
			if c.taken {
				annotations[compositionMeta.AnnotationKeyOriginVersion] = "v1-1-9"
			}
			if c.hook {
				annotations[helmHookAnnotation] = "pre-upgrade"
			}
			if c.noParent {
				delete(annotations, compositionMeta.AnnotationKeyHelmReleaseNamespace)
			}
			comp := e.composition(t, ns, "probe", "probe-1027", definitionLabels(ns, "fireworks-app"), annotations)
			e.install(t, ns, "probe-1027")
			finish := c.arrange(t, ns, parent)
			if c.still {
				at := metav1.NewTime(time.Now().Add(-time.Hour))
				comp.SetDeletionTimestamp(&at)
			}
			rec := events.NewFakeRecorder(50)
			e.h.eventRecorder = *event.NewAPIRecorder(rec)

			if finish != nil {
				err := e.h.Delete(e.ctx, comp)
				if c.waits == "" {
					c.waits = "revision 2 of %s is pending-upgrade"
				}
				if err == nil || !strings.Contains(err.Error(), strings.ReplaceAll(c.waits, "%s", platform+"/"+parent)) {
					t.Fatalf("Delete while the parent's upgrade runs = %v, want it to wait and name the revision", err)
				}
				if !e.releaseExists(t, ns, "probe-1027") {
					t.Fatal("the release was uninstalled before the parent's upgrade had finished")
				}
				if got := drain1027(rec); !strings.Contains(got, reasonWaitingForParent) {
					t.Errorf("events %q, want %s", got, reasonWaitingForParent)
				}
				finish()
			}
			if err := e.h.Delete(e.ctx, comp); err != nil {
				t.Fatalf("Delete: %v", err)
			}
			if got := e.releaseExists(t, ns, "probe-1027"); got != c.installed {
				t.Errorf("the release exists: %t, want %t", got, c.installed)
			}
			got := drain1027(rec)
			if !strings.Contains(got, c.event) {
				t.Errorf("events %q, want %q", got, c.event)
			}
			if c.event == reasonReleaseKept {
				// The composition is gone when this is read, so the text names everything itself.
				want := "Helm release " + ns + "/probe-1027 is still installed: it is not known whether composition probe (FireworksApp) of CompositionDefinition " + ns + "/fireworks-app was removed or replaced ("
				if !strings.Contains(got, want) {
					t.Errorf("events %q, want %q", got, want)
				}
			}
			if kept := strings.Contains(got, reasonReleaseKept); kept != (c.event == reasonReleaseKept) {
				t.Errorf("events %q: %s is there: %t", got, reasonReleaseKept, kept)
			}
		})
	}
}

// damage1027 makes one revision's record undecodable.
func damage1027(t *testing.T, e *env419, ns, name string, revision int) {
	t.Helper()
	secrets := e.kube.CoreV1().Secrets(ns)
	list, err := secrets.List(e.ctx, metav1.ListOptions{LabelSelector: "owner=helm,name=" + name + ",version=" + string(rune('0'+revision))})
	if err != nil || len(list.Items) != 1 {
		t.Fatalf("the record of revision %d of %s: %d, %v", revision, name, len(list.Items), err)
	}
	s := &list.Items[0]
	s.Data["release"] = []byte("damaged")
	if _, err := secrets.Update(e.ctx, s, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func drain1027(rec *events.FakeRecorder) string {
	var out []string
	for {
		select {
		case ev := <-rec.Events:
			out = append(out, ev)
		default:
			return strings.Join(out, "\n")
		}
	}
}

// A real refusal by the API server: a controller whose ServiceAccount may not read the parent's release waits,
// and uninstalls only after parentReadGrace. The parent's upgrade is running all the time.
func TestEnvtest_AParentThatMayNotBeReadIsAskedAgain(t *testing.T) {
	e := start419(t)
	const ns, platform, sa = "c-unread", "platform-unread", "unread-cdc"
	e.namespace(t, ns)
	e.namespace(t, platform)
	parents := storage.Init(driver.NewSecrets(e.kube.CoreV1().Secrets(platform)))
	if err := parents.Create(&release.Release{Name: "parent", Namespace: platform, Version: 1, Manifest: "---\napiVersion: v1\nkind: ConfigMap\nmetadata: {name: other}\n",
		Chart: &chart.Chart{Metadata: &chart.Metadata{APIVersion: "v2", Name: "parent", Version: "0.1.0"}},
		Info:  &release.Info{Status: release.StatusPendingUpgrade, FirstDeployed: helmtime.Now(), LastDeployed: helmtime.Now()}}); err != nil {
		t.Fatal(err)
	}
	e.definition(t, ns, "fireworks-app", "1.1.10")
	comp := e.composition(t, ns, "probe", "probe-unread", definitionLabels(ns, "fireworks-app"), map[string]string{
		compositionMeta.AnnotationKeyHelmReleaseName:      "parent",
		compositionMeta.AnnotationKeyHelmReleaseNamespace: platform,
		compositionMeta.AnnotationKeyOriginVersion:        fireGVR419.Version,
	})
	e.install(t, ns, "probe-unread")

	// Everything in the cluster except Secrets, and Secrets in its own namespace only.
	if _, err := e.kube.RbacV1().ClusterRoles().Create(e.ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: sa}, Rules: []rbacv1.PolicyRule{
		{APIGroups: []string{"composition.krateo.io", "core.krateo.io", "apiextensions.k8s.io", "rbac.authorization.k8s.io", "events.k8s.io"}, Resources: []string{"*"}, Verbs: []string{"*"}},
		{APIGroups: []string{""}, Resources: []string{"configmaps", "namespaces", "events", "services", "pods"}, Verbs: []string{"*"}},
	}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	subject := []rbacv1.Subject{{Kind: "User", APIGroup: "rbac.authorization.k8s.io", Name: sa}}
	if _, err := e.kube.RbacV1().ClusterRoleBindings().Create(e.ctx, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: sa},
		Subjects: subject, RoleRef: rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: sa}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.kube.RbacV1().RoleBindings(ns).Create(e.ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: sa},
		Subjects: subject, RoleRef: rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "cluster-admin"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	e.h.kubeconfig = rest.CopyConfig(e.h.kubeconfig)
	e.h.kubeconfig.Impersonate = rest.ImpersonationConfig{UserName: sa}
	rec := events.NewFakeRecorder(50)
	e.h.eventRecorder = *event.NewAPIRecorder(rec)

	deletedAt := func(ago time.Duration) {
		at := metav1.NewTime(time.Now().Add(-ago))
		comp.SetDeletionTimestamp(&at)
	}
	deletedAt(time.Second)
	err := e.h.Delete(e.ctx, comp)
	if err == nil || !strings.Contains(err.Error(), "the release "+platform+"/parent that rendered it cannot be read (Forbidden); it is asked again") {
		t.Fatalf("Delete with a parent that may not be read = %v, want it to wait and say why", err)
	}
	if !e.releaseExists(t, ns, "probe-unread") {
		t.Fatal("the release was uninstalled although nobody could say what the parent does")
	}
	if got := drain1027(rec); !strings.Contains(got, reasonWaitingForParent) {
		t.Errorf("events %q, want %s", got, reasonWaitingForParent)
	}

	deletedAt(parentReadGrace)
	if err := e.h.Delete(e.ctx, comp); err != nil {
		t.Fatalf("Delete after the grace: %v", err)
	}
	if e.releaseExists(t, ns, "probe-unread") {
		t.Error("the release is still there: a deletion must end, also when the parent can never be read")
	}
}
