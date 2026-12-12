package main

import (
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func TestMemProfileRateFor_900(t *testing.T) {
	for _, tc := range []struct {
		name, godebug string
		wantOK        bool
	}{
		{"unset", "", true},
		{"memprofilerate kept", "memprofilerate=4096", false},
		{"among others", "gctrace=1,memprofilerate=1", false},
		{"spaces", "gctrace=1, memprofilerate=1", false},
		{"zero is still an operator choice", "memprofilerate=0", false},
		{"prefix is another key", "xmemprofilerate=1", true},
		{"suffix is another key", "memprofilerates=1", true},
		{"unrelated", "gctrace=1,madvdontneed=1", true},
	} {
		rate, ok := memProfileRateFor(tc.godebug)
		if ok != tc.wantOK || rate != 0 {
			t.Errorf("%s: memProfileRateFor(%q) = (%d,%v), want (0,%v)", tc.name, tc.godebug, rate, ok, tc.wantOK)
		}
	}
}

// TestMemProfileRateAfterInit_900 re-executes the test binary (whose package main init ran) and
// asserts runtime.MemProfileRate as seen by the process itself.
func TestMemProfileRateAfterInit_900(t *testing.T) {
	if os.Getenv("MEMPROF_900_CHILD") == "1" {
		os.Stdout.WriteString("RATE=" + strconv.Itoa(runtime.MemProfileRate) + "\n")
		return
	}
	run := func(godebug string) string {
		cmd := exec.Command(os.Args[0], "-test.run=^TestMemProfileRateAfterInit_900$", "-test.v")
		env := []string{}
		for _, e := range os.Environ() {
			if !strings.HasPrefix(e, "GODEBUG=") {
				env = append(env, e)
			}
		}
		env = append(env, "MEMPROF_900_CHILD=1")
		if godebug != "" {
			env = append(env, "GODEBUG="+godebug)
		}
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("child: %v\n%s", err, out)
		}
		for _, l := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(l, "RATE=") {
				return strings.TrimPrefix(l, "RATE=")
			}
		}
		t.Fatalf("no RATE in child output:\n%s", out)
		return ""
	}
	if got := run(""); got != "0" {
		t.Errorf("GODEBUG unset: MemProfileRate = %s, want 0", got)
	}
	if got := run("memprofilerate=4096"); got != "4096" {
		t.Errorf("GODEBUG=memprofilerate=4096: MemProfileRate = %s, want 4096", got)
	}
	if got := run("xmemprofilerate=1"); got != "0" {
		t.Errorf("GODEBUG=xmemprofilerate=1: MemProfileRate = %s, want 0", got)
	}
}
