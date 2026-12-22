package connections

import (
	"context"
	"errors"
	"slices"
	"time"
)

// Tick is how long the driving loop sleeps between reads when nothing wakes it.
const Tick = 5 * time.Second

// Runner carries the per-kind work of an operation. Prepare runs once before a client shows the prompt, Observe runs on every tick and
// may move targets, Answer folds the user's answer in, Retry runs failed or expired targets again, and Close runs once the operation is
// over.
type Runner interface {
	Prepare(ctx context.Context, op *Operation)
	Observe(ctx context.Context, op *Operation)
	Answer(op *Operation, answer Answer) error
	Retry(op *Operation, names []string) error
	Close(op *Operation)
}

// Answer is the user's reply to the prompt: per-target outcomes, an optional Continue, and on a prompt that offers servers the words
// the user typed instead.
type Answer struct {
	Targets  []TargetAnswer
	Continue bool
	Said     string
}

// TargetAnswer is the user's reply for one row. Env carries the credential values an install asked for through Required.
type TargetAnswer struct {
	Name   string
	Status string
	Detail string
	Env    map[string]string
}

// Statuses of a row's answer.
const (
	Approved = "approved"
	Skip     = "skipped"
)

// Surface is how a turn can reach the user for a connection.
type Surface string

// Surfaces. A client that watches the session shows the user the connection prompt, a side agent such as a background fork cannot run
// connections at all, and everywhere else the result carries links for the user to open.
const (
	Prompt Surface = "prompt"
	Side   Surface = "side"
	Link   Surface = "link"
)

// Reasons a connection operation request is refused.
const (
	InvalidParams         = "invalid_params"
	InvalidAnswer         = "invalid_answer"
	UnknownOperation      = "unknown_operation"
	UnknownTarget         = "unknown_target"
	ConnectorsUnavailable = "connectors_unavailable"
	ReissueRefused        = "reissue_refused"
	LinkStillValid        = "link_still_valid"
)

// Refusal is a request the operation turns down, with a reason a client can branch on.
type Refusal struct {
	Reason  string
	Message string
	Err     error
}

func (r *Refusal) Error() string { return r.Message }

func (r *Refusal) Unwrap() error { return r.Err }

func refuse(reason, message string, err error) *Refusal {
	return &Refusal{Reason: reason, Message: message, Err: err}
}

// Run registers op as its session's open operation and drives it until every target is resolved, the deadline passes, or ctx ends.
// It returns *AlreadyOpen without running anything when the session already has an open operation.
func (l *Live) Run(ctx context.Context, op *Operation, r Runner) error {
	op.mu.Lock()
	op.runner = r
	op.mu.Unlock()
	if err := l.Open(op); err != nil {
		return err
	}
	defer func() {
		l.Close(op)
		r.Close(op)
	}()
	r.Prepare(ctx, op)
	if !op.SettleIfResolved() {
		op.emit(op.Snapshot())
	}
	drive(ctx, op, r)
	return nil
}

// drive sleeps on the operation's wake channel for at most one tick, runs the runner's observe, and settles when every target is
// resolved, at the deadline, or when ctx ends.
func drive(ctx context.Context, op *Operation, r Runner) {
	for !op.Done() {
		if ctx.Err() != nil {
			op.Settle(Interrupt)
			return
		}
		if op.Remaining() == 0 {
			op.Settle(Deadline)
			return
		}
		r.Observe(ctx, op)
		// The user or the clock may have settled the operation during the read, and its result is frozen.
		if op.Done() || op.SettleIfResolved() {
			return
		}
		t := time.NewTimer(min(Tick, op.Remaining()))
		select {
		case <-op.wake:
		case <-t.C:
		case <-ctx.Done():
		}
		t.Stop()
	}
}

// Runner returns the runner driving op, or nil for an operation nothing drives.
func (op *Operation) Runner() Runner {
	op.mu.Lock()
	defer op.mu.Unlock()
	return op.runner
}

// Respond hands the user's answer to the runner and settles the operation once every target is resolved. It reports whether the
// operation has settled and refuses an answer the operation cannot take with a *Refusal.
func Respond(op *Operation, answer Answer) (bool, error) {
	r := op.Runner()
	if r == nil {
		return false, refuse(UnknownOperation, "No open operation has that id.", nil)
	}
	if err := r.Answer(op, answer); err != nil {
		if refusal, ok := errors.AsType[*Refusal](err); ok {
			return false, refusal
		}
		return false, refuse(InvalidAnswer, "The connection answer is invalid.", err)
	}
	if !op.Done() {
		op.SettleIfResolved()
	}
	return op.Done(), nil
}

// Reissue runs the named targets again when the user asks to try them again. Every named target must exist, share one kind, sit in failed, and have
// a user edge back to initiated; the operation must still be open.
func Reissue(op *Operation, names []string) error {
	snap := op.Snapshot()
	targets := make([]*Target, 0, len(names))
	for _, name := range names {
		t := snap.Target(name)
		if t == nil {
			return refuse(UnknownTarget, "The open operation has no such target.", nil)
		}
		targets = append(targets, t)
	}
	kinds := map[Kind]bool{}
	for _, t := range targets {
		kinds[t.Kind] = true
	}
	switch {
	case len(kinds) != 1:
		return refuse(InvalidParams, "Name targets of one kind per request.", nil)
	case slices.ContainsFunc(targets, func(t *Target) bool { return t.State != Failed }):
		return refuse(LinkStillValid, "The target's link is still valid. Open the stored link again.", nil)
	case snap.Settled != "":
		return refuse(ReissueRefused, "The operation has settled.", nil)
	case slices.ContainsFunc(targets, func(t *Target) bool { return Allowed(t.Kind, t.State, Initiated) == "" }):
		return refuse(ReissueRefused, "This target cannot be run again.", nil)
	}
	r := op.Runner()
	if r == nil {
		return refuse(UnknownOperation, "No open operation has that id.", nil)
	}
	if err := r.Retry(op, names); err != nil {
		if refusal, ok := errors.AsType[*Refusal](err); ok {
			return refusal
		}
		return refuse(ReissueRefused, "The target cannot be run again.", err)
	}
	return nil
}
