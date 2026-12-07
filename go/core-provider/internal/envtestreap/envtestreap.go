// Package envtestreap starts an envtest.Environment and guarantees that its
// kube-apiserver and etcd do not outlive the test binary, whatever kills it.
//
// A defer, t.Cleanup or TestMain cleanup covers a normal return, but not
// SIGKILL, a `-timeout` alarm (the runtime panics and exits without running
// any deferred function) or a crash, and macOS has no parent-death signal.
// So Start also spawns a reaper: a re-exec of the test binary itself, in its
// own session, holding the read end of a pipe whose write end only the test
// process holds. The kernel closes that write end however the test process
// dies; the reaper reads EOF and terminates exactly the control-plane PIDs of
// the one environment it was started for. It exits on its own once those PIDs
// are gone (a normal Stop included), so it does not become an orphan itself.
//
// The reaper never searches the process table by name. It acts only on the
// PIDs read from this environment's own process handles, and only while the
// process start time still equals the one recorded at Start, so a recycled
// PID is never signalled.
//
// Residual window: the reaper is armed once env.Start returns, so a death
// during the (seconds-long) start itself is not covered.
//
// This file exists identically in the three Go modules of this repository
// (core-provider, composition-dynamic-controller, chart-inspector); a test in
// core-provider keeps the copies equal.
package envtestreap

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

const (
	modeEnv      = "KRATEO_ENVTEST_REAPER"
	pollInterval = 500 * time.Millisecond
	termGrace    = 5 * time.Second
)

// reaper is the handle to one environment's reaper process.
type reaper struct {
	w   *os.File // write end of its stdin pipe; closing it releases the reaper
	pid int
}

// reapers maps an environment to its reaper.
var reapers sync.Map // *envtest.Environment -> *reaper

func init() {
	// Runs in every test binary that imports this package, before TestMain and
	// before any test package init, so the re-exec never starts a test.
	if os.Getenv(modeEnv) == "1" {
		runReaper(os.Stdin, os.Args[1:])
		os.Exit(0)
	}
}

// Start is env.Start plus a reaper for the control-plane processes it started.
func Start(env *envtest.Environment) (*rest.Config, error) {
	cfg, err := env.Start()
	if err != nil {
		return nil, err
	}
	if err := arm(env); err != nil {
		_ = env.Stop()
		return nil, err
	}
	return cfg, nil
}

// Stop is env.Stop, then releases the reaper (which exits at once, killing
// only what Stop failed to stop).
func Stop(env *envtest.Environment) error {
	err := env.Stop()
	if w, ok := reapers.LoadAndDelete(env); ok {
		_ = w.(*reaper).w.Close()
	}
	return err
}

// target is one control-plane process: its PID and the start time it had
// when it was recorded.
type target struct {
	pid   int
	start string
}

func (t target) String() string { return strconv.Itoa(t.pid) + "|" + t.start }

func parseTarget(s string) (target, error) {
	p, st, ok := strings.Cut(s, "|")
	if !ok || st == "" {
		return target{}, fmt.Errorf("bad target %q", s)
	}
	pid, err := strconv.Atoi(p)
	if err != nil || pid <= 1 {
		return target{}, fmt.Errorf("bad pid in target %q", s)
	}
	return target{pid: pid, start: st}, nil
}

// startTime is the process start time as printed by ps, or "" if it is gone.
func startTime(pid int) string {
	out, err := exec.Command("ps", "-o", "lstart=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// alive reports whether t is still the same process that was recorded.
func (t target) alive() bool {
	return startTime(t.pid) == t.start
}

func (t target) signal(sig syscall.Signal) {
	if t.alive() {
		_ = syscall.Kill(t.pid, sig)
	}
}

// pidOf reads the PID of the process behind an envtest APIServer or Etcd
// (ptr is a non-nil *controlplane.APIServer / *controlplane.Etcd).
//
// controller-runtime keeps the handle in the unexported field
// processState (*process.State, an internal package) of both types
// (pkg/internal/testing/controlplane/apiserver.go:142, etcd.go:82), and
// State.Cmd is exported (pkg/internal/testing/process/process.go:70). Nothing
// exported returns it, so it is read through reflect. If a controller-runtime
// upgrade moves it, this returns an error and Start fails the test loudly
// instead of silently running without a reaper; TestPIDsResolveAndReaperExitsOnStop pins the shape.
func pidOf(ptr any) (int, error) {
	v := reflect.ValueOf(ptr)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return 0, errors.New("not a non-nil pointer")
	}
	f := v.Elem().FieldByName("processState")
	if !f.IsValid() || f.Kind() != reflect.Pointer {
		return 0, fmt.Errorf("%T has no processState pointer field", ptr)
	}
	f = reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem()
	if f.IsNil() {
		return 0, fmt.Errorf("%T processState is nil: not started", ptr)
	}
	c := f.Elem().FieldByName("Cmd")
	if !c.IsValid() {
		return 0, fmt.Errorf("%T processState has no Cmd", ptr)
	}
	cmd, ok := c.Interface().(*exec.Cmd)
	if !ok || cmd == nil || cmd.Process == nil {
		return 0, fmt.Errorf("%T processState.Cmd has no process", ptr)
	}
	return cmd.Process.Pid, nil
}

// controlPlanePIDs returns the PIDs of env's own etcd and kube-apiserver.
func controlPlanePIDs(env *envtest.Environment) ([]int, error) {
	cp := &env.ControlPlane
	var pids []int
	if cp.Etcd != nil {
		pid, err := pidOf(cp.Etcd)
		if err != nil {
			return nil, fmt.Errorf("etcd: %w", err)
		}
		pids = append(pids, pid)
	}
	if cp.APIServer != nil {
		pid, err := pidOf(cp.APIServer)
		if err != nil {
			return nil, fmt.Errorf("kube-apiserver: %w", err)
		}
		pids = append(pids, pid)
	}
	return pids, nil
}

func arm(env *envtest.Environment) error {
	pids, err := controlPlanePIDs(env)
	if err != nil {
		return fmt.Errorf("envtestreap: cannot resolve control-plane PIDs: %w", err)
	}
	if len(pids) == 0 { // UseExistingCluster: nothing was started
		return nil
	}
	args := make([]string, 0, len(pids))
	for _, pid := range pids {
		st := startTime(pid)
		if st == "" {
			return fmt.Errorf("envtestreap: control-plane pid %d is not running", pid)
		}
		args = append(args, target{pid: pid, start: st}.String())
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, args...)
	cmd.Env = append(os.Environ(), modeEnv+"=1")
	cmd.Stdin = r
	cmd.Stdout, cmd.Stderr = nil, nil // /dev/null: must not hold `go test`'s output pipes open
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		_ = r.Close()
		_ = w.Close()
		return fmt.Errorf("envtestreap: start reaper: %w", err)
	}
	_ = r.Close() // the child holds its own copy; only w keeps the pipe open here
	go func() { _ = cmd.Wait() }()
	reapers.Store(env, &reaper{w: w, pid: cmd.Process.Pid})
	return nil
}

// runReaper blocks until stdin reaches EOF (the test process died or called
// Stop) or every target is gone, then terminates what is left of targets.
func runReaper(stdin io.Reader, raw []string) {
	var ts []target
	for _, s := range raw {
		t, err := parseTarget(s)
		if err != nil {
			return
		}
		ts = append(ts, t)
	}
	eof := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, stdin)
		close(eof)
	}()
	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	for {
		select {
		case <-eof:
			terminate(ts)
			return
		case <-tick.C:
			ts = stillAlive(ts)
			if len(ts) == 0 {
				return
			}
		}
	}
}

func stillAlive(ts []target) []target {
	var out []target
	for _, t := range ts {
		if t.alive() {
			out = append(out, t)
		}
	}
	return out
}

// terminate SIGTERMs ts, waits termGrace for them to go, then SIGKILLs any
// that remain. Each signal is sent only to a PID whose start time still
// matches.
func terminate(ts []target) {
	for _, t := range ts {
		t.signal(syscall.SIGTERM)
	}
	deadline := time.Now().Add(termGrace)
	for time.Now().Before(deadline) {
		if ts = stillAlive(ts); len(ts) == 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, t := range ts {
		t.signal(syscall.SIGKILL)
	}
}
