//go:build envtest

package compositiondefinitions

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/krateo-platformops/core-provider/internal/envtestreap"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	clientscheme "k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	events "k8s.io/client-go/tools/events"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// core-provider#793, against a REAL apiserver. The apiserver refuses an events.k8s.io/v1 Event whose
// note is over 1024 bytes (k8s.io/kubernetes pkg/apis/core/validation/events.go:184, inside the
// EventTime branch) and client-go logs "Server rejected event (will not retry!)"; a legacy core/v1 Event
// is not message-validated. plumbing v1.121.0 (plumbing#259) caps the note in eventrecorder.Create and
// CreateWithThrottle. These tests run the recorders the CompositionDefinitions controller really builds
// (newEventRecorders, the function Setup calls) and assert on both the stored Events and client-go's own
// log, so a refusal is counted rather than inferred from an absence.

type ev793Log struct {
	mu    sync.Mutex
	lines []string
}

func (c *ev793Log) logger() logr.Logger {
	return funcr.New(func(prefix, args string) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.lines = append(c.lines, strings.TrimSpace(prefix+" "+args))
	}, funcr.Options{Verbosity: 5})
}

func (c *ev793Log) rejected(reason string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, l := range c.lines {
		if strings.Contains(l, "Server rejected event") && strings.Contains(l, reason) {
			out = append(out, l)
		}
	}
	return out
}

type ev793Rig struct {
	cfg  *rest.Config
	kube kubernetes.Interface
}

func startEv793Rig(t *testing.T) *ev793Rig {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("KUBEBUILDER_ASSETS is not set: this test exists to run against a real apiserver, and a skip would read as a pass")
	}
	env := &envtest.Environment{}
	cfg, err := envtestreap.Start(env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = envtestreap.Stop(env) })
	kube := kubernetes.NewForConfigOrDie(cfg)
	v, err := kube.Discovery().ServerVersion()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("apiserver version envtest ran: %s", v.GitVersion)
	return &ev793Rig{cfg: cfg, kube: kube}
}

func (r *ev793Rig) object(t *testing.T) *corev1.ConfigMap {
	t.Helper()
	cm, err := r.kube.CoreV1().ConfigMaps("default").Create(context.Background(),
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{GenerateName: "ev793-"}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return cm
}

func (r *ev793Rig) stored(t *testing.T, reason string) []string {
	t.Helper()
	evs, err := r.kube.CoreV1().Events("default").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range evs.Items {
		if e.Reason == reason {
			out = append(out, e.Message)
		}
	}
	return out
}

// settle waits until the Event is stored or refused (a log line), then lets the pipeline finish.
func (r *ev793Rig) settle(t *testing.T, reason string, lc *ev793Log) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if len(r.stored(t, reason)) > 0 || len(lc.rejected(reason)) > 0 {
			break
		}
	}
	time.Sleep(1500 * time.Millisecond)
}

func (r *ev793Rig) ctx(t *testing.T, lc *ev793Log) context.Context {
	ctx, cancel := context.WithCancel(klog.NewContext(context.Background(), lc.logger()))
	t.Cleanup(cancel)
	return ctx
}

type ev793Case struct{ name, note string }

func ev793Cases() []ev793Case {
	return []ev793Case{
		{"1024 ascii (control)", strings.Repeat("a", 1024)},
		{"1025 ascii", strings.Repeat("a", 1025)},
		{"1024 bytes, 512 runes", strings.Repeat("é", 512)},
		{"1025 bytes, 513 runes", strings.Repeat("é", 512) + "a"},
		{"9800 bytes mixed", strings.Repeat("ab€é", 1400)},
	}
}

// TestMeasureEventNoteCap793 is the measurement, kept: the same recorder kinds, with NO cap (a client-go
// events broadcaster and a legacy broadcaster built directly), so the premise is pinned on every run: the
// events.k8s.io recorder loses a note over 1024 BYTES (a 513-rune note too), the legacy one stores it.
func TestMeasureEventNoteCap793(t *testing.T) {
	r := startEv793Rig(t)
	for i, c := range ev793Cases() {
		for _, legacy := range []bool{false, true} {
			lc := &ev793Log{}
			ctx := r.ctx(t, lc)
			kind := "tools/events (uncapped)"
			reason := fmt.Sprintf("Measure793E%d", i)
			var emit func()
			obj := r.object(t)
			if legacy {
				kind, reason = "tools/record (core/v1)", fmt.Sprintf("Measure793L%d", i)
				b := record.NewBroadcaster(record.WithContext(ctx))
				t.Cleanup(b.Shutdown)
				b.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: r.kube.CoreV1().Events("")})
				rec := b.NewRecorder(clientscheme.Scheme, corev1.EventSource{Component: "measure-793"})
				emit = func() { rec.Event(obj, corev1.EventTypeWarning, reason, c.note) }
			} else {
				b := events.NewBroadcaster(&events.EventSinkImpl{Interface: r.kube.EventsV1()})
				if err := b.StartRecordingToSinkWithContext(ctx); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(b.Shutdown)
				rec := b.NewRecorder(clientscheme.Scheme, "measure-793")
				emit = func() { rec.Eventf(obj, nil, corev1.EventTypeWarning, reason, "Measure", "%s", c.note) }
			}
			emit()
			r.settle(t, reason, lc)
			got, rej := r.stored(t, reason), lc.rejected(reason)
			verdict := "REJECTED"
			if len(got) > 0 {
				verdict = "STORED"
			}
			t.Logf("MEASURE | %-24s | %-24s | noteBytes=%d noteRunes=%d | %s | rejectedLogLines=%d", kind, c.name, len(c.note), utf8.RuneCountInString(c.note), verdict, len(rej))
			wantStored := legacy || len(c.note) <= 1024
			if (len(got) == 1) != wantStored || (len(rej) == 0) != wantStored {
				t.Errorf("%s / %s: stored=%d rejections=%d, want stored=%v", kind, c.name, len(got), len(rej), wantStored)
			}
			if legacy && len(got) == 1 && got[0] != c.note {
				t.Errorf("%s / %s: the legacy recorder changed the message", kind, c.name)
			}
		}
	}
}

// TestCompositionDefinitionRecordersStoreLongNotes793 is the regression, through newEventRecorders, the
// recorders Setup really uses (the throttled one and the plain one): a note over 1024 bytes is stored at
// most 1024 BYTES, valid UTF-8, with exactly one "(truncated, N bytes in total)" marker where N is the
// ORIGINAL formatted length (nothing shortened the note before the cap), and 0 "Server rejected event"
// lines; the 1024-byte control is stored unchanged. The note is emitted through a format with arguments,
// the way the controller's Eventf calls do, so N is the length after formatting.
func TestCompositionDefinitionRecordersStoreLongNotes793(t *testing.T) {
	r := startEv793Rig(t)
	for _, throttled := range []bool{true, false} {
		for i, c := range ev793Cases() {
			for fi, withArgs := range []bool{false, true} {
				lc := &ev793Log{}
				th, plain, err := newEventRecorders(r.ctx(t, lc), r.cfg, "regress-793")
				if err != nil {
					t.Fatal(err)
				}
				rec, label := plain, "plain"
				if throttled {
					rec, label = th, "throttled"
				}
				reason := fmt.Sprintf("Regress793%s%dF%d", label, i, fi)
				formatted := c.note
				if withArgs {
					formatted = fmt.Sprintf("%d note(s): %s", 1, c.note)
					rec.Eventf(r.object(t), nil, corev1.EventTypeWarning, reason, "Regress", "%d note(s): %s", 1, c.note)
				} else {
					rec.Eventf(r.object(t), nil, corev1.EventTypeWarning, reason, "Regress", "%s", c.note)
				}
				r.settle(t, reason, lc)
				got, rej := r.stored(t, reason), lc.rejected(reason)
				if len(rej) != 0 || len(got) != 1 {
					t.Errorf("%s/%s: stored=%d rejectedLogLines=%d %v", label, c.name, len(got), len(rej), rej)
					continue
				}
				if len(got[0]) > 1024 || !utf8.ValidString(got[0]) {
					t.Errorf("%s/%s: stored %d bytes valid=%v", label, c.name, len(got[0]), utf8.ValidString(got[0]))
				}
				if len(formatted) <= 1024 {
					if got[0] != formatted {
						t.Errorf("%s/%s: a note that fits was changed", label, c.name)
					}
				} else {
					marker := fmt.Sprintf("(truncated, %d bytes in total)", len(formatted))
					if strings.Count(got[0], "(truncated, ") != 1 || !strings.HasSuffix(got[0], marker) {
						t.Errorf("%s/%s: want exactly one marker %q (original length), got ...%q", label, c.name, marker, got[0][len(got[0])-60:])
					}
				}
				t.Logf("REGRESS | %-9s | withArgs=%-5v | %-24s | formattedBytes=%d | storedBytes=%d validUTF8=%v | rejectedLogLines=%d", label, withArgs, c.name, len(formatted), len(got[0]), utf8.ValidString(got[0]), len(rej))
			}
		}
	}
}

// TestKubernetesTargetsLegacyRecorderIsUntouched793: KubernetesTargets records through the legacy
// core/v1 recorder (mgr.GetEventRecorderFor), which the apiserver does not validate and plumbing does not
// wrap; a message over 1024 bytes is stored byte-for-byte.
func TestKubernetesTargetsLegacyRecorderIsUntouched793(t *testing.T) {
	r := startEv793Rig(t)
	for i, c := range ev793Cases() {
		lc := &ev793Log{}
		b := record.NewBroadcaster(record.WithContext(r.ctx(t, lc)))
		t.Cleanup(b.Shutdown)
		b.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: r.kube.CoreV1().Events("")})
		rec := b.NewRecorder(clientscheme.Scheme, corev1.EventSource{Component: "kubernetestarget"})
		reason := fmt.Sprintf("Legacy793N%d", i)
		rec.Event(r.object(t), corev1.EventTypeWarning, reason, c.note)
		r.settle(t, reason, lc)
		got := r.stored(t, reason)
		if len(got) != 1 || got[0] != c.note || len(lc.rejected(reason)) != 0 {
			t.Errorf("%s: stored=%d rejectedLogLines=%d", c.name, len(got), len(lc.rejected(reason)))
		}
	}
}
