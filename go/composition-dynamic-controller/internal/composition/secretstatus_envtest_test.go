//go:build envtest

package composition

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/krateo-platformops/unstructured-runtime/pkg/controller"
	"github.com/krateo-platformops/unstructured-runtime/pkg/controller/builder"
	unstructuredtools "github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured"
	"github.com/krateo-platformops/unstructured-runtime/pkg/tools/unstructured/condition"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

// Invented values for the tests of refused writes to a Secret.
const (
	ssStored  = "STORED-VALUE-4e1a" // in the live Secret, never in the request
	ssSent    = "SENT-VALUE-72bc"   // correct, in the request
	ssWrong   = "WRONG-VALUE-9d03!" // the value the API server refuses
	ssNum     = "7734210099"
	ssOldText = "OLDTEXT-MARK-5a5a" // inside a condition message an earlier version wrote
)

type ssResult struct {
	hits  []string // where a value was found
	errs  []string // the errors the handler returned
	where map[string]string
}

// ssRun makes a refused UPDATE of a Secret through the real API server and helm (helm falls back to a
// merge patch of the whole object there), after a value was planted in the live Secret, and returns
// every place one of the values (plain or base64) shows up. With old, the composition starts with
// conditions and status.installFailures an earlier version wrote, holding a long old text.
func ssRun(t *testing.T, old bool) ssResult {
	e := start636(t)
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	vals := map[string]string{}
	for k, v := range map[string]string{"stored": ssStored, "sent": ssSent, "wrong": ssWrong, "num": ssNum} {
		vals[k] = v
		vals[k+"(b64)"] = b64(v)
	}
	res := ssResult{where: map[string]string{}}
	check := func(where, s string) {
		res.where[where] = s
		for k, v := range vals {
			if strings.Contains(s, v) {
				res.hits = append(res.hits, where+": "+k)
			}
		}
	}
	head := "apiVersion: v1\nkind: Secret\nmetadata:\n  name: s\n  namespace: {{ .Release.Namespace }}\n"
	good := head + "stringData:\n  password: ok\n  other: ok\n"
	badStr := head + "stringData:\n  password: " + ssNum + "\n  other: " + ssSent + "\n"
	badData := head + "data:\n  password: \"" + ssWrong + "\"\n  other: " + b64(ssSent) + "\n"
	for i, c := range []struct{ name, tpl string }{{"number in stringData", badStr}, {"data not base64", badData}} {
		a := e.arm(t, fmt.Sprintf("ss%d", i), getter636{url: serveChart636(t, "0.1.0", map[string]string{"s.yaml": good})})
		a.firstInstall(false)
		// A value only the cluster holds: written to the live Secret after the release was made.
		if _, err := e.kube.CoreV1().Secrets(a.ns).Patch(e.ctx, "s", types.MergePatchType, []byte(`{"stringData":{"planted":"`+ssStored+`"}}`), metav1.PatchOptions{}); err != nil {
			t.Fatal(err)
		}
		if old {
			u := a.get()
			oldText := "reconcile: upgrade failed: cannot patch \"s\" with kind Secret: patch: Invalid value: " + strings.Repeat("{\"data\":{\"x\":\"y\"}} ", 20) + ssOldText
			cond := func(typ string) map[string]any {
				return map[string]any{"type": typ, "status": "False", "reason": "Unavailable", "message": oldText, "lastTransitionTime": time.Now().UTC().Format(time.RFC3339)}
			}
			_ = unstructured.SetNestedSlice(u.Object, []any{cond("Ready"), cond("Synced")}, "status", "conditions")
			_ = unstructured.SetNestedMap(u.Object, map[string]any{"count": int64(1), "lastAt": time.Now().UTC().Format(time.RFC3339), "lastError": oldText}, "status", "installFailures")
			if _, err := e.dyn.Resource(gvr636).Namespace(a.ns).UpdateStatus(e.ctx, u, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		a.drainEvents()
		a.getter(func(g *getter636) {
			g.url, g.version, g.definitionVersion = serveChart636(t, "0.2.0", map[string]string{"s.yaml": c.tpl}), "0.2.0", "0.2.0"
		})
		// The real runtime controller drives the handler, as in production: it writes Synced, and the
		// events, from the error the handler returns.
		spy := &observeSpy{handler: a.h}
		plural := p597Pluralizer{}
		ctrl, berr := builder.Build(e.ctx, builder.Configuration{Config: e.cfg, GVR: gvr636, ProviderName: "composition-dynamic-controller"},
			builder.WithNamespace(a.ns), builder.WithPluralizer(plural), builder.WithResyncInterval(time.Hour),
			builder.WithMaxRetries(1000), builder.WithGracefulShutdownTimeout(2*time.Second))
		if berr != nil {
			t.Fatal(berr)
		}
		ctrl.SetExternalClient(spy)
		runCtx, stop := context.WithCancel(e.ctx)
		done := make(chan error, 1)
		go func() { done <- ctrl.Run(runCtx, 1) }()
		waitUntil(t, "the runtime to record the refused write", 90*time.Second, func() bool {
			for _, cd := range unstructuredtools.GetConditions(a.get()) {
				if cd.Type == condition.TypeSynced && cd.Reason == condition.ReasonReconcileError {
					return true
				}
			}
			return false
		})
		time.Sleep(time.Second) // the runtime's event and last status write land
		stop()
		<-done
		errText := spy.last()
		if errText == "" {
			t.Fatalf("%s: no error, the write was not refused", c.name)
		}
		res.errs = append(res.errs, errText)
		check(c.name+": error handed to the runtime", errText)
		st, _ := json.Marshal(a.get().Object["status"])
		check(c.name+": stored status (Ready, Synced, installFailures)", string(st))
		evs, eerr := e.kube.CoreV1().Events(a.ns).List(e.ctx, metav1.ListOptions{})
		if eerr != nil {
			t.Fatal(eerr)
		}
		ej, _ := json.Marshal(evs.Items)
		check(c.name+": events the runtime wrote to the cluster", string(ej))
		fmt.Printf("SSEVENTS|%s|%d events\n", c.name, len(evs.Items))
		hist, herr := a.storage().History(a.relName())
		if herr != nil {
			t.Fatal(herr)
		}
		for _, r := range hist {
			check(fmt.Sprintf("%s: release %d description", c.name, r.Version), r.Info.Description)
		}
		if old {
			if strings.Contains(string(st), ssOldText) {
				res.hits = append(res.hits, c.name+": old condition text still in the stored status")
			}
			le, _, _ := unstructured.NestedString(a.get().Object, "status", "installFailures", "lastError")
			fmt.Printf("SSOLD|%s|installFailures.lastError still the old text after the failed update: %v\n", c.name, strings.Contains(le, ssOldText))
		}
	}
	return res
}

// observeSpy hands every call to the handler and keeps the text of the last error Observe returned.
type observeSpy struct {
	*handler
	mu   sync.Mutex
	text string
}

func (o *observeSpy) Observe(ctx context.Context, mg *unstructured.Unstructured) (controller.ExternalObservation, error) {
	obs, err := o.handler.Observe(ctx, mg)
	if err != nil {
		o.mu.Lock()
		o.text = err.Error()
		o.mu.Unlock()
	}
	return obs, err
}

func (o *observeSpy) last() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text
}

func TestEnvtest_RefusedWriteToSecretCarriesNoContent(t *testing.T) {
	r := ssRun(t, true)
	for _, e := range r.errs {
		fmt.Printf("SSTEXT|%s\n", e)
	}
	if len(r.hits) > 0 {
		t.Fatalf("content of a Secret in what the controller keeps:\n%s", strings.Join(r.hits, "\n"))
	}
	if !strings.Contains(strings.Join(r.errs, "\n"), "details withheld, the object is a Secret") {
		t.Fatalf("the refusals do not carry the public text:\n%s", strings.Join(r.errs, "\n"))
	}
}

// The control: the same run with the transport not installed must show the content, or the check above
// proves nothing.
func TestEnvtest_RefusedWriteToSecretWithoutTheTransportCarriesContent(t *testing.T) {
	secretStatusInstalled636 = false
	t.Cleanup(func() { secretStatusInstalled636 = true })
	r := ssRun(t, false)
	fmt.Printf("SSCONTROL|hits=%d\n%s\n", len(r.hits), strings.Join(r.hits, "\n"))
	if len(r.hits) == 0 {
		t.Fatal("without the transport no value was found anywhere: the check cannot tell")
	}
}
