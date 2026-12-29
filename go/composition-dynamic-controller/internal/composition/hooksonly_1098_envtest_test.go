//go:build envtest

package composition

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	helmv3 "github.com/krateo-platformops/plumbing/helm/v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// core-provider#1098: helm keeps hooks out of a release's manifest, so the release of a chart that has
// only hooks names nobody there. Its values do.

// hooksOnly1098 is a chart with one pre-install hook, which fails when .Values.hookns does not exist.
// With .Values.gate a Job in that namespace runs before it, and the install waits for the Job.
var hooksOnly1098 = map[string]string{
	"app.yaml": "", "extra.yaml": "", "pvc.yaml": "", "hook3.yaml": "", "upg.yaml": "", "pre.yaml": "",
	"hook1.yaml": "{{- if .Values.gate }}\napiVersion: batch/v1\nkind: Job\nmetadata:\n  name: gate\n  namespace: {{ .Values.gate }}\n  annotations:\n    helm.sh/hook: pre-install\n" +
		"    helm.sh/hook-weight: \"1\"\nspec:\n  template:\n    spec:\n      restartPolicy: Never\n      containers:\n      - name: c\n        image: busybox\n{{- end }}\n",
	"hook2.yaml": hookCM636("hook-2", "pre-install", 2, "{{ .Values.hookns }}"),
}

func (e *env636) hooksOnly1098(t *testing.T, ns string) *arm636 {
	t.Helper()
	return e.arm(t, ns, getter636{ann: map[string]string{}, url: serveChart636(t, "0.1.0", hooksOnly1098)})
}

func (a *arm636) create1098(labels, spec map[string]any) {
	a.t.Helper()
	md := map[string]any{"name": "fw", "namespace": a.ns}
	if labels != nil {
		md["labels"] = labels
	}
	if _, err := a.e.dyn.Resource(gvr636).Namespace(a.ns).Create(a.e.ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gvr636.GroupVersion().String(), "kind": "Firework", "metadata": md, "spec": spec,
	}}, metav1.CreateOptions{}); err != nil {
		a.t.Fatal(err)
	}
}

func (a *arm636) delete1098() {
	a.t.Helper()
	if err := a.e.dyn.Resource(gvr636).Namespace(a.ns).Delete(a.e.ctx, "fw", metav1.DeleteOptions{}); err != nil {
		a.t.Fatal(err)
	}
}

// goneWithItsRelease waits until the composition is gone, and checks that no release is left.
func (a *arm636) goneWithItsRelease() {
	a.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		u, err := a.e.dyn.Resource(gvr636).Namespace(a.ns).Get(a.e.ctx, "fw", metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			break
		}
		if err != nil {
			a.t.Fatal(err)
		}
		if time.Now().After(deadline) {
			r := readyOf636(u)
			a.t.Fatalf("the composition is still there: Ready %s/%s %q", r.Status, r.Reason, r.Message)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if got := a.releases1098(); got != "" {
		a.t.Errorf("releases left behind: %s", got)
	}
}

// releases1098 names the stored revisions in the namespace.
func (a *arm636) releases1098() string {
	a.t.Helper()
	l, err := a.e.kube.CoreV1().Secrets(a.ns).List(a.e.ctx, metav1.ListOptions{LabelSelector: "owner=helm"})
	if err != nil {
		a.t.Fatal(err)
	}
	var out []string
	for _, s := range l.Items {
		out = append(out, s.Name+":"+s.Labels["status"])
	}
	return strings.Join(out, " ")
}

func TestEnvtest_1098_AFailedFirstInstallIsInstalledAgain(t *testing.T) {
	a := start636(t).hooksOnly1098(t, "hooks-again")
	a.create1098(nil, map[string]any{"hookns": "no-such-namespace"})
	stop := a.run636()
	defer stop()
	waitUntil(t, "a first and a second failed install", 60*time.Second, func() bool { return installFailureCount(a.get()) >= 2 })
	rel, err := a.storage().Last(a.relName())
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(rel.Manifest) != "" || len(rel.Hooks) != 1 {
		t.Fatalf("control: the release must hold only a hook: manifest %q, %d hooks", rel.Manifest, len(rel.Hooks))
	}
	a.edit(func(u *unstructured.Unstructured) { u.Object["spec"] = map[string]any{"hookns": a.ns} })
	waitUntil(t, "a deployed release", 60*time.Second, func() bool { return strings.HasSuffix(a.history(), ":deployed") })
	if !a.cm("hook-2") {
		t.Error("the release is deployed and its install hook did not run")
	}
	t.Logf("history [%s] Ready %s", a.history(), a.ready())
}

func TestEnvtest_1098_DeletedAfterTheFailedInstall(t *testing.T) {
	a := start636(t).hooksOnly1098(t, "hooks-deleted-after")
	a.create1098(nil, map[string]any{"hookns": "no-such-namespace"})
	stop := a.run636()
	defer stop()
	waitUntil(t, "a failed install", 60*time.Second, func() bool { return installFailureCount(a.get()) >= 1 })
	a.delete1098()
	a.goneWithItsRelease()
}

func TestEnvtest_1098_DeletedDuringTheInstall(t *testing.T) {
	e := start636(t)
	a := e.hooksOnly1098(t, "hooks-deleted-during")
	const gate = "hooks-gate" // nothing completes a Job here until the test says so
	if _, err := e.kube.CoreV1().Namespaces().Create(e.ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: gate}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	a.create1098(nil, map[string]any{"hookns": "no-such-namespace", "gate": gate})
	stop := a.run636()
	defer stop()
	waitUntil(t, "the hook to run", 60*time.Second, func() bool {
		_, err := e.kube.BatchV1().Jobs(gate).Get(e.ctx, "gate", metav1.GetOptions{})
		return err == nil
	})
	a.delete1098()
	if u := a.get(); u.GetDeletionTimestamp() == nil || a.history() != "1:pending-install" {
		t.Fatalf("control: it must be deleted while the install runs: deletionTimestamp %v, history %q", u.GetDeletionTimestamp(), a.history())
	}
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	completeJobs(ctx, t, e.kube, gate) // the Job ends, the next hook fails, and so does the install
	a.goneWithItsRelease()
}

// install1098 installs the hooks-only chart as another program would, with these values under global.
func (a *arm636) install1098(release string, global map[string]any) {
	a.t.Helper()
	hc, err := helmv3.NewClient(a.e.cfg, helmv3.WithNamespace(a.ns))
	if err != nil {
		a.t.Fatal(err)
	}
	defer hc.Close()
	if _, err := hc.Install(a.e.ctx, release, a.h.packageInfoGetter.(getter636).url, &helmconfig.InstallConfig{Namespace: a.ns,
		ActionConfig: &helmconfig.ActionConfig{Values: map[string]any{"hookns": a.ns, "global": global}}}); err != nil {
		a.t.Fatalf("control: install: %v", err)
	}
}

func (a *arm636) global1098(resource, name string) map[string]any {
	return map[string]any{"compositionGroup": gvr636.Group, "compositionResource": resource, "compositionName": name, "compositionNamespace": a.ns}
}

// The composition carries the release's name in its label, as after an interrupted create.
func TestEnvtest_1098_WhoseReleaseItIs(t *testing.T) {
	e := start636(t)
	labels := map[string]any{compositionMeta.ReleaseNameLabel: labelledRelease}
	for _, tc := range []struct {
		ns, resource, name, drop string
		want                     error
	}{
		{ns: "hooks-ours", resource: "fireworks", name: "fw"},
		{ns: "hooks-another-kind", resource: "sparklers", name: "fw", want: ErrReleaseNameTaken},
		{ns: "hooks-another-name", resource: "fireworks", name: "someone-else", want: ErrReleaseNameTaken},
		{ns: "hooks-incomplete", resource: "fireworks", name: "fw", drop: "compositionResource", want: ErrReleaseIdentityUnknown},
	} {
		t.Run(tc.ns, func(t *testing.T) {
			a := e.hooksOnly1098(t, tc.ns)
			a.create1098(labels, map[string]any{"hookns": a.ns})
			global := a.global1098(tc.resource, tc.name)
			delete(global, tc.drop)
			a.install1098(labelledRelease, global)
			if got, err := a.h.Exists(e.ctx, a.get()); !errors.Is(err, tc.want) || got != (tc.want == nil) {
				t.Errorf("Exists = %v, %v; want %v", got, err, tc.want)
			}
			if !errors.Is(tc.want, ErrReleaseNameTaken) {
				return
			}
			// None of the four writes to the other composition's release. Delete ends all the same: this one
			// records nothing of its own (#1102).
			before := a.releases1098()
			for op, run := range map[string]func() error{
				"Observe": func() error { _, err := a.h.Observe(e.ctx, a.get()); return err },
				"Create":  func() error { return a.h.Create(e.ctx, a.get()) },
				"Update":  func() error { return a.h.Update(e.ctx, a.get()) },
				"Delete":  func() error { return a.h.Delete(e.ctx, a.get()) },
			} {
				want := ErrReleaseNameTaken
				if op == "Delete" {
					want = nil
				}
				if err := run(); !errors.Is(err, want) {
					t.Errorf("%s: %v, want %v", op, err, want)
				}
				if got := a.releases1098(); got != before {
					t.Errorf("%s changed the other composition's release: %q, was %q", op, got, before)
				}
			}
		})
	}
}

// The composition has no label, as after it was created again.
func TestEnvtest_1098_TheReleaseNameIsFound(t *testing.T) {
	e := start636(t)
	t.Run("ours, under another name", func(t *testing.T) {
		a := e.hooksOnly1098(t, "hooks-found")
		a.create1098(nil, map[string]any{"hookns": a.ns})
		a.install1098("fw-before", a.global1098("fireworks", "fw"))
		if got, err := a.h.resolveReleaseName(e.ctx, a.get()); err != nil || got != "fw-before" {
			t.Errorf("release name %q, %v; want fw-before", got, err)
		}
	})
	t.Run("another's, under the name this one would take", func(t *testing.T) {
		a := e.hooksOnly1098(t, "hooks-taken")
		a.create1098(nil, map[string]any{"hookns": a.ns})
		a.install1098(compositionMeta.CalculateReleaseName(a.get(), a.h.safeReleaseName), a.global1098("sparklers", "fw"))
		if got, err := a.h.resolveReleaseName(e.ctx, a.get()); !errors.Is(err, ErrReleaseNameTaken) {
			t.Errorf("release name %q, %v; want ErrReleaseNameTaken", got, err)
		}
	})
}
