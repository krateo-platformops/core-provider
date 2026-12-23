package auditrec

import (
	"context"
)

// Attempts is the audit's view of one write that is repeated when the apiserver answers 409 Conflict
// (#1014). A conflict that is repeated is counted (conflict_retried), not recorded: it had no effect and is
// not an act of its own. Only the last one, when nothing follows it, is a failure record.
//
//	ctx, tries := auditrec.WithAttempts(ctx)
//	defer tries.End()
//	retry.RetryOnConflict(retry.DefaultRetry, func() error {
//		tries.Begin()
//		... read, change, write, RecordUpdate(ctx, ...) ...
//	})
//
// Everything else a repeated write meets keeps its own record each time: a refusal for another reason
// says something about rights or state, and an attempt with no answer may have taken effect. An Attempts is
// for one write by one goroutine.
type Attempts struct {
	pending func(repeated bool)
}

type attemptsKey struct{}

// WithAttempts returns ctx carrying a new Attempts for the writes recorded under it.
func WithAttempts(ctx context.Context) (context.Context, *Attempts) {
	a := &Attempts{}
	return context.WithValue(ctx, attemptsKey{}, a), a
}

func attemptsFrom(ctx context.Context) *Attempts {
	a, _ := ctx.Value(attemptsKey{}).(*Attempts)
	return a
}

// Begin starts an attempt: a conflict of the one before is now known to have been repeated.
func (a *Attempts) Begin() { a.settle(true) }

// End closes the write: a conflict nothing followed is its result.
func (a *Attempts) End() { a.settle(false) }

func (a *Attempts) settle(repeated bool) {
	if p := a.pending; p != nil {
		a.pending = nil
		p(repeated)
	}
}

// hold keeps a conflict back until it is known whether another attempt follows.
func (a *Attempts) hold(p func(repeated bool)) {
	a.settle(true) // two writes in one attempt: the first one's conflict did not end it
	a.pending = p
}
