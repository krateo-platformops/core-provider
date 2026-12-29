// Package writegate stops this process's changes to the cluster.
//
// Install puts a RoundTripper on a rest.Config. While the Gate is open every request passes. Once it is shut, a
// request that can change something is refused before it is sent, whichever client sent it and whether or not its
// context has ended; reads still pass. A controller that lost its Lease does not wait for its workers, so ending
// their contexts alone does not say that they have stopped writing. The Gate says it.
//
// This file is a byte-for-byte twin in the two controllers' modules (they share no code). A test compares the files.
package writegate

import (
	"errors"
	"net/http"
	"sync"
	"time"

	"k8s.io/client-go/rest"
)

// ErrClosed is the error of a change that was refused because the process is on its way out.
var ErrClosed = errors.New("the process no longer changes the cluster: it is exiting")

// Gate is open until Shut. A nil Gate is always open and has nothing to wait for.
type Gate struct {
	mu     sync.Mutex
	closed bool
	active int
	idle   chan struct{} // closed when active reaches 0 after Shut
}

// New is an open Gate.
func New() *Gate { return &Gate{idle: make(chan struct{})} }

// Enter says that work begins that may change the cluster. It fails with ErrClosed once the Gate is shut;
// otherwise the caller calls leave when the work has ended.
func (g *Gate) Enter() (leave func(), err error) {
	if g == nil {
		return func() {}, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return nil, ErrClosed
	}
	g.active++
	return sync.OnceFunc(g.leave), nil
}

func (g *Gate) leave() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active--; g.closed && g.active == 0 {
		close(g.idle)
	}
}

// Shut refuses all work from now on. It does not wait for work that has begun (Wait does). It can be called again.
func (g *Gate) Shut() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return
	}
	if g.closed = true; g.active == 0 {
		close(g.idle)
	}
}

// Wait waits up to d for the work that had begun before Shut, and reports whether all of it has ended.
func (g *Gate) Wait(d time.Duration) bool {
	if g == nil {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-g.idle:
		return true
	case <-t.C:
		return false
	}
}

// Install wraps cfg's transport, and so that of every client made from cfg or a copy of it afterwards.
func (g *Gate) Install(cfg *rest.Config) {
	cfg.Wrap(func(rt http.RoundTripper) http.RoundTripper { return &transport{gate: g, next: rt} })
}

type transport struct {
	gate *Gate
	next http.RoundTripper
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	next := t.next
	if next == nil {
		next = http.DefaultTransport
	}
	switch req.Method {
	case "", http.MethodGet, http.MethodHead, http.MethodOptions:
		return next.RoundTrip(req)
	}
	leave, err := t.gate.Enter()
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	defer leave()
	return next.RoundTrip(req)
}
