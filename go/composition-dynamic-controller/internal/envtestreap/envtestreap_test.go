package envtestreap

import (
	"bytes"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
)

func pidAlive(pid int) bool { return syscall.Kill(pid, 0) == nil }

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
		for _, f := range []string{"envtestreap.go", "envtestreap_test.go", "envtestreap_envtest_test.go"} {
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
