package auditrec

import (
	"context"
)

// Attempts is the audit's view of one write that is repeated when the apiserver answers 409 Conflict
// (#1014). A conflict that is repeated is counted (conflict_retried), not recorded: it had no effect and is
// not an act of its own. A conflict that ended the operation is a failure record.
//
//	ctx, tries := auditrec.WithAttempts(ctx)
//	return tries.End(retry.RetryOnConflict(retry.DefaultRetry, func() error {
//		... read, change, write, RecordUpdate(ctx, ...) ...
//	}))
//
// What a conflict was is decided by what happened after it, never by the start of another attempt: that
// attempt reads first, and when the read fails nothing was repeated.
//
//	another write is recorded          the conflict was repeated: counted
//	the operation ends without error   somebody else had already done it, or the object is gone: counted
//	the operation ends with an error   nothing repeated it: one failure record, 409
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

// End closes the operation with its error and returns that error.
func (a *Attempts) End(err error) error {
	a.settle(err == nil)
	return err
}

// settle decides the conflict held back, if there is one. A nil Attempts holds none.
func (a *Attempts) settle(repeated bool) {
	if a == nil || a.pending == nil {
		return
	}
	p := a.pending
	a.pending = nil
	p(repeated)
}
