package envtestreap

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

const (
	childEnv = "KRATEO_ENVTESTREAP_TEST_CHILD" // set: this process is the subject, not the test
	pidsEnv  = "KRATEO_ENVTESTREAP_TEST_PIDS"  // file the subject writes "etcd apiserver" PIDs to

	// reapBound is how long after the subject's death its control plane may
	// still be up: reaper SIGTERM grace (5s) plus one poll plus slack.
	reapBound = 20 * time.Second
)

func needAssets(t *testing.T) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS unset")
	}
}

func pidAlive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// TestSubject is not a test: it is the process the death tests kill. It
// starts an environment through the helper, publishes the PIDs, and blocks.
func TestSubject(t *testing.T) {
	if os.Getenv(childEnv) != "1" {
		t.Skip("subject of the death tests; only runs re-exec'd")
	}
	env := &envtest.Environment{}
	if _, err := Start(env); err != nil {
		t.Fatal(err)
	}
	pids, err := controlPlanePIDs(env)
	if err != nil {
		t.Fatal(err)
	}
	tmp := os.Getenv(pidsEnv) + ".tmp"
	if err := os.WriteFile(tmp, []byte(fmt.Sprintf("%d %d", pids[0], pids[1])), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, os.Getenv(pidsEnv)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Hour)
}

// launchSubject re-execs this test binary as the subject and returns it with
// the etcd and kube-apiserver PIDs it published, verified running.
func launchSubject(t *testing.T, extra ...string) (*exec.Cmd, [2]int) {
	t.Helper()
	needAssets(t)
	pidFile := filepath.Join(t.TempDir(), "pids")
	args := append([]string{"-test.run=^TestSubject$", "-test.v"}, extra...)
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), childEnv+"=1", pidsEnv+"="+pidFile)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	var pids [2]int
	deadline := time.Now().Add(90 * time.Second)
	for {
		if b, err := os.ReadFile(pidFile); err == nil {
			f := strings.Fields(string(b))
			if len(f) == 2 {
				pids[0], _ = strconv.Atoi(f[0])
				pids[1], _ = strconv.Atoi(f[1])
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("subject never published PIDs; output:\n%s", out.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, pid := range pids {
		if pid <= 1 || !pidAlive(pid) {
			t.Fatalf("control-plane pid %d is not running before the kill: the assertion below would be vacuous", pid)
		}
	}
	t.Cleanup(func() { // never leave this test's own control plane behind, whatever the outcome
		for _, pid := range pids {
			if pidAlive(pid) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	return cmd, pids
}

// bystander is a process the reaper must never touch.
func bystander(t *testing.T) *exec.Cmd {
	t.Helper()
	c := exec.Command("sleep", "600")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Process.Kill(); _ = c.Wait() })
	return c
}

func waitGone(t *testing.T, pids [2]int, what string) {
	t.Helper()
	deadline := time.Now().Add(reapBound)
	for time.Now().Before(deadline) {
		if !pidAlive(pids[0]) && !pidAlive(pids[1]) {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("%s: control plane survived %s (etcd %d alive=%v, kube-apiserver %d alive=%v)",
		what, reapBound, pids[0], pidAlive(pids[0]), pids[1], pidAlive(pids[1]))
}

func TestControlPlaneReapedAfterSIGKILL(t *testing.T) {
	cmd, pids := launchSubject(t)
	by := bystander(t)
	if err := cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	waitGone(t, pids, "after SIGKILL of the test binary")
	if !pidAlive(by.Process.Pid) {
		t.Fatal("the reaper killed a process that is not this environment's control plane")
	}
}

func TestControlPlaneReapedAfterTimeout(t *testing.T) {
	// -test.timeout is the alarm that panics and exits without running any
	// deferred Stop or TestMain cleanup.
	cmd, pids := launchSubject(t, "-test.timeout=25s")
	by := bystander(t)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("subject exited cleanly; the -timeout alarm did not fire")
		}
	case <-time.After(60 * time.Second):
		t.Fatal("subject outlived its -test.timeout")
	}
	waitGone(t, pids, "after the -timeout death of the test binary")
	if !pidAlive(by.Process.Pid) {
		t.Fatal("the reaper killed a process that is not this environment's control plane")
	}
}

// TestPIDsResolveAndReaperExitsOnStop pins that the PIDs are reachable at the
// pinned controller-runtime (they belong to this process's own children) and
// that a normal Stop leaves no reaper behind.
func TestPIDsResolveAndReaperExitsOnStop(t *testing.T) {
	needAssets(t)
	env := &envtest.Environment{}
	if _, err := Start(env); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Stop() }) // a failed assertion below must not leak the control plane
	pids, err := controlPlanePIDs(env)
	if err != nil {
		t.Fatal(err)
	}
	if len(pids) != 2 || pids[0] == pids[1] {
		t.Fatalf("want two distinct control-plane PIDs, got %v", pids)
	}
	for _, pid := range pids {
		out, err := exec.Command("ps", "-o", "ppid=", "-p", strconv.Itoa(pid)).Output()
		if err != nil || strings.TrimSpace(string(out)) != strconv.Itoa(os.Getpid()) {
			t.Fatalf("pid %d is not a child of this test process (ppid %q, err %v)", pid, out, err)
		}
	}
	v, ok := reapers.Load(env)
	if !ok {
		t.Fatal("Start did not register a reaper")
	}
	rpid := v.(*reaper).pid
	if !pidAlive(rpid) {
		t.Fatal("reaper is not running after Start")
	}
	if err := Stop(env); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for pidAlive(rpid) {
		if time.Now().After(deadline) {
			t.Fatalf("reaper pid %d still running 10s after a normal Stop: it would become an orphan", rpid)
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, pid := range pids {
		if pidAlive(pid) {
			t.Fatalf("control-plane pid %d still running after Stop", pid)
		}
	}
}

// TestReaperIgnoresRecycledPID: a target whose start time no longer matches
// (a recycled PID) is not signalled.
func TestReaperIgnoresRecycledPID(t *testing.T) {
	by := bystander(t)
	tg := target{pid: by.Process.Pid, start: "Thu Jan  1 00:00:00 1970"}
	terminate([]target{tg})
	if !pidAlive(by.Process.Pid) {
		t.Fatal("terminate signalled a PID whose start time did not match")
	}
	real := target{pid: by.Process.Pid, start: startTime(by.Process.Pid)}
	if real.start == "" {
		t.Fatal("cannot read start time")
	}
	terminate([]target{real})
	_ = by.Wait()
	if pidAlive(by.Process.Pid) {
		t.Fatal("terminate did not stop a matching target")
	}
}

var rawEnvtestSite = regexp.MustCompile(`(?i)\benv\w*\.(Start|Stop)\(\)`)

// TestEverySiteUsesTheHelper: no test file in this module starts or stops an
// envtest.Environment directly. (Mention-level guard: the behavioural tests
// above are what prove the reaper works.)
func TestEverySiteUsesTheHelper(t *testing.T) {
	root := filepath.Join("..", "..")
	n := 0
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, "_test.go") || filepath.Base(filepath.Dir(p)) == "envtestreap" {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil || !bytes.Contains(b, []byte("envtest.Environment{")) {
			return err
		}
		n++
		if !bytes.Contains(b, []byte("envtestreap.Start(")) {
			t.Errorf("%s builds an envtest.Environment but never calls envtestreap.Start", p)
		}
		if m := rawEnvtestSite.Find(b); m != nil {
			t.Errorf("%s calls %q directly; use envtestreap.Start/Stop", p, m)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("found no envtest site: the walk is vacuous")
	}
}

// TestCopiesAreIdentical: the helper is copied into each module (no
// cross-module replace); the copies must not drift.
func TestCopiesAreIdentical(t *testing.T) {
	self, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	goDir := filepath.Dir(self)
	compared := 0
	for _, m := range []string{"core-provider", "composition-dynamic-controller", "chart-inspector"} {
		other := filepath.Join(goDir, m)
		if other == self {
			continue
		}
		for _, f := range []string{"envtestreap.go", "envtestreap_test.go"} {
			a, errA := os.ReadFile(filepath.Join(self, "internal", "envtestreap", f))
			b, errB := os.ReadFile(filepath.Join(other, "internal", "envtestreap", f))
			if errA != nil || errB != nil {
				t.Logf("sibling %s/%s not present: skipped", m, f)
				continue
			}
			compared++
			if !bytes.Equal(a, b) {
				t.Errorf("%s differs between %s and %s", f, self, other)
			}
		}
	}
	t.Logf("compared %d file pairs", compared)
}
