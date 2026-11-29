//go:build envtest

package composition

import (
	"errors"
	"testing"

	compositionMeta "github.com/krateo-platformops/composition-dynamic-controller/pkg/meta"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	helmv3 "github.com/krateo-platformops/plumbing/helm/v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Exists, and every other act on a stored release, when the CR CARRIES the release-name label.
//
// Create writes the label before it fetches the chart, so after a pre-helm refusal a labelled CR can
// name a release that ANOTHER composition installed meanwhile (safeReleaseName off: the name is the CR
// name, and two kinds share one in a namespace; or an overridden label). resolveReleaseName returns
// early on the label and checks no identity, so Exists read "a release holds the name" as "this
// create landed", and Observe/Create/Update/Delete would have applied this composition's chart to it.
//
// The releases here are installed by helm itself, through a chart that stamps the identity labels
// plumbing's post-renderer stamps, so what is compared is what helm recorded.

const labelledRelease = "shared-name"

// stampedChart renders app.yaml with the four identity labels from .Values.id, when given, and drops
// the rest of the shared test chart.
var stampedChart = map[string]string{
	"app.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: app\n  namespace: {{ .Release.Namespace }}\n" +
		"{{- with .Values.id }}\n  labels:\n    krateo.io/composition-group: {{ .group | quote }}\n    krateo.io/composition-resource: {{ .resource | quote }}\n" +
		"    krateo.io/composition-name: {{ .name | quote }}\n    krateo.io/composition-namespace: {{ .namespace | quote }}\n{{- end }}\ndata:\n  k: {{ .Values.k | quote }}\n",
	"extra.yaml": "", "pvc.yaml": "", "hook1.yaml": "", "hook2.yaml": "", "hook3.yaml": "", "upg.yaml": "", "pre.yaml": "",
}

// labelledArm is a composition whose CR already carries the release-name label, with no release yet.
func labelledArm(t *testing.T) *arm636 {
	t.Helper()
	e := start636(t)
	a := e.arm(t, "exists-identity", getter636{ann: map[string]string{}, url: serveChart636(t, "0.1.0", stampedChart)})
	if _, err := e.dyn.Resource(gvr636).Namespace(a.ns).Create(e.ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gvr636.GroupVersion().String(), "kind": "Firework",
		"metadata": map[string]any{"name": "fw", "namespace": a.ns, "labels": map[string]any{compositionMeta.ReleaseNameLabel: labelledRelease}},
		"spec":     map[string]any{"k": "v1", "hookns": a.ns},
	}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	return a
}

// installAs installs labelledRelease recording this identity; nil records none.
func (a *arm636) installAs(id map[string]any) {
	a.t.Helper()
	hc, err := helmv3.NewClient(a.e.cfg, helmv3.WithNamespace(a.ns))
	if err != nil {
		a.t.Fatal(err)
	}
	defer hc.Close()
	vals := map[string]any{"k": "v1", "hookns": a.ns}
	if id != nil {
		vals["id"] = id
	}
	if _, err := hc.Install(a.e.ctx, labelledRelease, a.h.packageInfoGetter.(getter636).url, &helmconfig.InstallConfig{Namespace: a.ns,
		ActionConfig: &helmconfig.ActionConfig{Values: vals}}); err != nil {
		a.t.Fatalf("control: install: %v", err)
	}
}

func (a *arm636) identity(resource, name string) map[string]any {
	return map[string]any{"group": "composition.krateo.io", "resource": resource, "name": name, "namespace": a.ns}
}

func TestEnvtest_ExistsLabelled_OursIsExists(t *testing.T) {
	a := labelledArm(t)
	a.installAs(a.identity("fireworks", "fw"))
	got, err := a.h.Exists(a.e.ctx, a.get())
	if err != nil || !got {
		t.Fatalf("Exists = %v, %v; want true, nil for a release recording this composition", got, err)
	}
	// The guard must not over-refuse: Observe on our own release proceeds.
	if _, err := a.h.Observe(a.e.ctx, a.get()); err != nil {
		t.Fatalf("Observe refused our own release: %v", err)
	}
}

func TestEnvtest_ExistsLabelled_ForeignIsAnError(t *testing.T) {
	for _, c := range []struct{ name, resource, cr string }{
		{"another kind, same name", "sparklers", "fw"},
		{"same kind, another name", "fireworks", "someone-else"},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := labelledArm(t)
			a.installAs(a.identity(c.resource, c.cr))
			got, err := a.h.Exists(a.e.ctx, a.get())
			if got || !errors.Is(err, ErrReleaseNameTaken) {
				t.Fatalf("Exists = %v, %v; want false and ErrReleaseNameTaken", got, err)
			}
		})
	}
}

func TestEnvtest_ExistsLabelled_NoReadableIdentityIsAnError(t *testing.T) {
	t.Run("none recorded", func(t *testing.T) {
		a := labelledArm(t)
		a.installAs(nil)
		got, err := a.h.Exists(a.e.ctx, a.get())
		if got || !errors.Is(err, ErrReleaseIdentityUnknown) {
			t.Fatalf("Exists = %v, %v; want false and ErrReleaseIdentityUnknown", got, err)
		}
	})
	t.Run("unparseable manifest", func(t *testing.T) {
		a := labelledArm(t)
		a.installAs(a.identity("fireworks", "fw"))
		st := a.storage()
		r, err := st.Last(labelledRelease)
		if err != nil {
			t.Fatal(err)
		}
		r.Manifest = "{{ not: [yaml"
		if err := st.Update(r); err != nil {
			t.Fatal(err)
		}
		hc, err := helmv3.NewClient(a.e.cfg, helmv3.WithNamespace(a.ns))
		if err != nil {
			t.Fatal(err)
		}
		defer hc.Close()
		rel, err := hc.GetRelease(a.e.ctx, labelledRelease, &helmconfig.GetConfig{})
		if err != nil || rel == nil {
			t.Fatalf("control: GetRelease: %v, %v", rel, err)
		}
		if c := candidateFromRelease(rel); c.Decoded || len(c.Identities) != 0 {
			t.Fatalf("control: the manifest must not decode: %+v", c)
		}
		got, err := a.h.Exists(a.e.ctx, a.get())
		if got || !errors.Is(err, ErrReleaseIdentityUnknown) {
			t.Fatalf("Exists = %v, %v; want false and ErrReleaseIdentityUnknown", got, err)
		}
	})
}

func TestEnvtest_ExistsLabelled_NoReleaseIsAbsent(t *testing.T) {
	a := labelledArm(t)
	got, err := a.h.Exists(a.e.ctx, a.get())
	if err != nil || got {
		t.Fatalf("Exists = %v, %v; want false, nil with nothing installed", got, err)
	}
}

// Observe, Create, Update and Delete on a labelled CR whose same-name release is another
// composition's: none writes to that release. Its revision and status are unchanged.
func TestEnvtest_LabelledForeignRelease_IsNeverWrittenTo(t *testing.T) {
	a := labelledArm(t)
	a.installAs(a.identity("sparklers", "fw"))
	before := a.storageHistory()
	if before != "1:deployed" {
		t.Fatalf("control: history %q, want 1:deployed", before)
	}
	cm := a.cmGet("app")
	if cm == nil {
		t.Fatal("control: the other composition's object is not there")
	}

	for _, op := range []struct {
		name string
		run  func() error
	}{
		{"Observe", func() error { _, err := a.h.Observe(a.e.ctx, a.get()); return err }},
		{"Create", func() error { return a.h.Create(a.e.ctx, a.get()) }},
		{"Update", func() error { return a.h.Update(a.e.ctx, a.get()) }},
		{"Delete", func() error { return a.h.Delete(a.e.ctx, a.get()) }},
	} {
		if err := op.run(); !errors.Is(err, ErrReleaseNameTaken) {
			t.Errorf("%s: err = %v, want ErrReleaseNameTaken", op.name, err)
		}
		if got := a.storageHistory(); got != before {
			t.Errorf("%s changed the other composition's release: history %q, was %q", op.name, got, before)
		}
	}
	if c := a.cmGet("app"); c == nil || c.UID != cm.UID || c.ResourceVersion != cm.ResourceVersion {
		t.Errorf("the other composition's object was touched: %+v", c)
	}
}

// storageHistory is the history of labelledRelease, "rev:status ..." in revision order.
func (a *arm636) storageHistory() string {
	a.t.Helper()
	return a.history() // relName() reads the CR's label, which is labelledRelease
}
