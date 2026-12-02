//go:build envtest

package eventnote_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/krateo-platformops/plumbing/kubeutil/eventrecorder"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// core-provider#793: the apiserver refuses an events.k8s.io/v1 Event whose note is over 1024 bytes
// (k8s.io/kubernetes pkg/apis/core/validation/events.go legacyValidateEvent, the EventTime-set branch:
// len(event.Message) > NoteLengthLimit), and client-go logs "Server rejected event (will not retry!)"
// and drops it. A legacy core/v1 Event (no EventTime) is not message-validated at all.
//
// This file measures what reaches a REAL apiserver for each recorder package, through the same
// constructors production uses, and asserts on both the Event list and the recorder's own log, so a
// refusal is counted (a log line) rather than inferred from an absence.

// logCapture is a logr sink that keeps every line.
type logCapture struct {
	mu    sync.Mutex
	lines []string
}

func (c *logCapture) logger() logr.Logger {
	return funcr.New(func(prefix, args string) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.lines = append(c.lines, strings.TrimSpace(prefix+" "+args))
	}, funcr.Options{Verbosity: 5})
}

// rejected returns the "Server rejected event" lines of the given reason.
func (c *logCapture) rejected(reason string) []string {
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

type rig struct {
	cfg  *rest.Config
	kube kubernetes.Interface
	ns   string
}

func startRig(t *testing.T) *rig {
	t.Helper()
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	kube := kubernetes.NewForConfigOrDie(cfg)
	v, err := kube.Discovery().ServerVersion()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("apiserver version envtest ran: %s", v.GitVersion)
	return &rig{cfg: cfg, kube: kube, ns: "default"}
}

func (r *rig) object(t *testing.T, name string) *corev1.ConfigMap {
	t.Helper()
	cm, err := r.kube.CoreV1().ConfigMaps(r.ns).Create(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return cm
}

// emitter sends one note about obj under reason, through a recorder built the way production builds it.
type emitter func(obj *corev1.ConfigMap, reason, note string)

// recorderKind builds a fresh recorder whose client-go log goes to lc.
type recorderKind struct {
	name  string
	build func(t *testing.T, r *rig, lc *logCapture) emitter
}

// eventsAPI is what plumbing's eventrecorder.Create returns: tools/events over EventsV1, the recorder
// the CompositionDefinitions controller and the cdc use.
func eventsAPI(t *testing.T, r *rig, lc *logCapture) emitter {
	ctx, cancel := context.WithCancel(klog.NewContext(context.Background(), lc.logger()))
	t.Cleanup(cancel)
	rec, err := eventrecorder.Create(ctx, r.cfg, "measure-793", nil)
	if err != nil {
		t.Fatal(err)
	}
	return func(obj *corev1.ConfigMap, reason, note string) {
		rec.Eventf(obj, nil, corev1.EventTypeWarning, reason, "Measure", "%s", note)
	}
}

// legacy is tools/record over CoreV1, what mgr.GetEventRecorderFor gives KubernetesTargets.
func legacy(t *testing.T, r *rig, lc *logCapture) emitter {
	ctx, cancel := context.WithCancel(klog.NewContext(context.Background(), lc.logger()))
	t.Cleanup(cancel)
	b := record.NewBroadcaster(record.WithContext(ctx))
	t.Cleanup(b.Shutdown)
	b.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: r.kube.CoreV1().Events("")})
	rec := b.NewRecorder(scheme.Scheme, corev1.EventSource{Component: "measure-793"})
	return func(obj *corev1.ConfigMap, reason, note string) {
		rec.Event(obj, corev1.EventTypeWarning, reason, note)
	}
}

// outcome is what reached the apiserver for one emission.
type outcome struct {
	stored   []string
	rejected []string
}

// observe waits until the emission resolved (stored, or refused and logged), then lets the pipeline
// settle so a late second arm is not missed.
func observe(t *testing.T, r *rig, reason string, lc *logCapture) outcome {
	t.Helper()
	list := func() []string {
		evs, err := r.kube.CoreV1().Events(r.ns).List(context.Background(), metav1.ListOptions{})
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
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if len(list()) > 0 || len(lc.rejected(reason)) > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(1500 * time.Millisecond)
	return outcome{stored: list(), rejected: lc.rejected(reason)}
}

type noteCase struct {
	name string
	note string
}

func noteCases() []noteCase {
	return []noteCase{
		{"1024 ascii (control)", strings.Repeat("a", 1024)},
		{"1025 ascii", strings.Repeat("a", 1025)},
		{"1024 bytes, 512 runes (e-acute)", strings.Repeat("é", 512)},
		{"1025 bytes, 513 runes (e-acute+a)", strings.Repeat("é", 512) + "a"},
	}
}

func TestMeasureRecorderNoteCap793(t *testing.T) {
	r := startRig(t)
	for _, k := range []recorderKind{
		{"tools/events (events.k8s.io/v1)", eventsAPI},
		{"tools/record (core/v1 legacy)", legacy},
	} {
		for i, c := range noteCases() {
			lc := &logCapture{}
			emit := k.build(t, r, lc)
			reason := fmt.Sprintf("Measure793R%dC%d", len(k.name), i)
			emit(r.object(t, fmt.Sprintf("o-%d-%d", len(k.name), i)), reason, c.note)
			o := observe(t, r, reason, lc)
			verdict, storedBytes, valid := "REJECTED", -1, false
			if len(o.stored) > 0 {
				verdict, storedBytes, valid = "STORED", len(o.stored[0]), utf8.ValidString(o.stored[0])
			}
			line := ""
			if len(o.rejected) > 0 {
				line = o.rejected[0]
				if len(line) > 160 {
					line = line[:160]
				}
			}
			t.Logf("MEASURE | %-32s | %-34s | noteBytes=%d noteRunes=%d | %s storedBytes=%d validUTF8=%v | rejectedLogLines=%d | %s",
				k.name, c.name, len(c.note), utf8.RuneCountInString(c.note), verdict, storedBytes, valid, len(o.rejected), line)
			// The premise, pinned: the cap is in BYTES and only the events.k8s.io recorder meets it.
			wantStored := len(c.note) <= 1024 || strings.Contains(k.name, "legacy")
			if (verdict == "STORED") != wantStored {
				t.Errorf("%s / %s: %s, want stored=%v", k.name, c.name, verdict, wantStored)
			}
			if wantStored != (len(o.rejected) == 0) {
				t.Errorf("%s / %s: %d rejected-event log lines, want %v", k.name, c.name, len(o.rejected), !wantStored)
			}
		}
	}
}
