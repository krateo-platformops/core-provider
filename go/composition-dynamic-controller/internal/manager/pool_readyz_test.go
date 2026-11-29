package manager

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"
)

// #653: /readyz is the PROCESS's. Not ready until the index is listed and the members it named then have
// each synced once, or failed once, or memberSyncWait has passed; then latched. A member failing,
// draining, joining or leaving after that does not touch it.
func TestPoolReadyz_ProcessLevelAndLatched(t *testing.T) {
	var clock atomic.Int64
	clock.Store(time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC).UnixNano())
	now := func() time.Time { return time.Unix(0, clock.Load()) }
	advance := func(d time.Duration) { clock.Add(int64(d)) }

	t.Run("not ready before the index is listed, whatever runs", func(t *testing.T) {
		f := newFakeRun()
		p, _ := drainPool(t, f, map[string]string{"a": "1"})
		if err := p.ReadyzCheck(nil); err == nil || !strings.Contains(err.Error(), "not been listed") {
			t.Errorf("ReadyzCheck = %v", err)
		}
	})
	t.Run("an empty index is ready at once", func(t *testing.T) {
		p, _ := newDrainPool(t, newFakeRun(), nil)
		p.indexListed()
		if err := p.ReadyzCheck(nil); err != nil {
			t.Errorf("ReadyzCheck = %v", err)
		}
	})
	t.Run("a first member that fails counts as done: it is reported on its own definition", func(t *testing.T) {
		f := newFakeRun()
		f.fail["bad"], f.failFast["bad"] = errors.New("no configuration"), true
		p, set := newDrainPool(t, f, func(int) time.Duration { return time.Hour })
		set(map[string]string{"bad": "1", "good": "1"})
		p.now = now
		p.indexListed()
		// "stop bad=1" is logged by the fake inside the attempt, before it returns: the pool records the
		// failure (poolMember.last, what ReadyzCheck reads) only after. Wait for the record itself.
		soon(t, "bad's failure recorded", func() bool {
			p.mu.Lock()
			defer p.mu.Unlock()
			m := p.running["bad"]
			if m == nil {
				return false
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.last != nil
		})
		// good runs in a fake with no controller to sync: it is what keeps the process waiting.
		if err := p.ReadyzCheck(nil); err == nil || !strings.Contains(err.Error(), "good") || strings.Contains(err.Error(), "bad") {
			t.Fatalf("ReadyzCheck = %v, want only good waited for", err)
		}
		advance(memberSyncWait - time.Second)
		if p.ReadyzCheck(nil) == nil {
			t.Fatal("ready before memberSyncWait with a first member not synced")
		}
		advance(time.Second)
		if err := p.ReadyzCheck(nil); err != nil {
			t.Fatalf("after memberSyncWait: %v", err)
		}
		// Latched: everything after is the members' own.
		set(map[string]string{"bad": "2"})
		set(map[string]string{"late": "1"})
		if err := p.ReadyzCheck(nil); err != nil {
			t.Errorf("after the latch, members changing made the process not ready: %v", err)
		}
		if p.membersReady(nil) == nil {
			t.Error("control: the members' own account was to say a member is not ready")
		}
	})
	t.Run("a first member that never syncs is logged once, when the wait ends, not at every probe after", func(t *testing.T) {
		f := newFakeRun()
		p, set := newDrainPool(t, f, func(int) time.Duration { return time.Hour })
		var mu sync.Mutex
		var logged []string
		p.Process.Log = logging.NewLogrLogger(funcr.New(func(_, args string) {
			mu.Lock()
			defer mu.Unlock()
			logged = append(logged, args)
		}, funcr.Options{}))
		set(map[string]string{"never": "1"}) // a fake with no controller to sync, as a CRD version not served (#333)
		soon(t, "start never", func() bool { return f.saw("start never=1") })
		p.now = now
		p.indexListed()
		if p.ReadyzCheck(nil) == nil {
			t.Fatal("control: never was to be waited for")
		}
		advance(memberSyncWait)
		for i := range 3 {
			if err := p.ReadyzCheck(nil); err != nil {
				t.Fatalf("probe %d after memberSyncWait: %v", i, err)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		n := 0
		for _, l := range logged {
			if strings.Contains(l, "not synced after") && strings.Contains(l, "never") {
				n++
			}
		}
		if n != 1 {
			t.Errorf("the members not synced were logged %d times over 3 probes, want once (latched): %q", n, logged)
		}
	})
	t.Run("a first member that leaves before it runs is not waited for", func(t *testing.T) {
		f := newFakeRun()
		p, set := drainPool(t, f, map[string]string{"gone": "1"})
		p.indexListed()
		if p.ReadyzCheck(nil) == nil {
			t.Fatal("control: gone, running and not synced, was to be waited for")
		}
		// Its drain is held, so it is still in the pool, marked as left, when the probe asks: a member
		// whose stop had already finished would be gone from the pool, and could not tell the two apart.
		release := f.holdDrain(t, "gone")
		defer release()
		set(map[string]string{})
		soon(t, "gone is draining", func() bool { return f.saw("cancel gone=1") })
		if f.saw("stop gone=1") {
			t.Fatal("premise: gone's drain was to be held")
		}
		if err := p.ReadyzCheck(nil); err != nil {
			t.Errorf("ReadyzCheck = %v after the only first member left, while it drains", err)
		}
	})
}
