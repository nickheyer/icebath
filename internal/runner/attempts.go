package runner

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Key of the run a context of its own carries, so a program it runs tells it how it exited
type runKey struct{}

// The run whose context the context is, nil for none
func runOf(ctx context.Context) *Run {
	run, _ := ctx.Value(runKey{}).(*Run)
	return run
}

// Tokens and cost a session took, as its usage stands
type spent struct {
	input, output int64
	cost          float64
}

// Takes the lock that tells every icebath of this computer this one runs, which what it takes in the ledger names it by, when it does not
// hold it yet
func (r *Runner) presence() error {
	s := &r.services
	s.mu.Lock()
	defer s.mu.Unlock()
	return r.present()
}

// Takes the lock of this icebath's place among those of the settings folder when it does not hold it. Called under the lock of the
// services
func (r *Runner) present() error {
	s := &r.services
	if s.held != nil {
		return nil
	}
	release, ok, err := fsx.TryLock(r.pagePath(s.id, lockExt))
	if err == nil && !ok {
		err = errors.New("another icebath holds its lock")
	}
	if err != nil {
		return err
	}
	s.held = release
	// What this icebath keeps of its services is written now that it holds its place
	s.dirty = true
	return nil
}

// Whether the icebath of the id ended: the lock it holds while it runs is free, or gone with it. The lock file of one found ended is removed
func (r *Runner) ownerGone(owner string) bool {
	if owner == "" || owner == r.services.id {
		return false
	}
	path := r.pagePath(owner, lockExt)
	if !fsx.IsFile(path) {
		return true
	}
	release, free, err := fsx.TryLock(path)
	if err != nil || !free {
		return false
	}
	release()
	os.Remove(path)
	return true
}

// Writes the run's attempt into the ledger of its profile as taken, before anything of it runs
func (r *Runner) claimedRun(run *Run) {
	if err := r.presence(); err != nil {
		return
	}
	run.try = strs.Random(16)
	r.ledgered(run.Profile, "run", func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO attempts (id, kind, run, source, origin, title, attempt, owner, pid, status, scheduled, claimed_at, session)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, run.try, KindRun, run.ID, run.Source, run.Origin, run.Title, run.Attempt,
			r.services.id, os.Getpid(), AttemptClaimed, stamp(run.Occurrence), stamp(run.Started), run.Session)
		return err
	})
}

// Writes that the run's attempt started, once it had its place
func (r *Runner) startedRun(run *Run) {
	now := time.Now()
	run.mu.Lock()
	run.beat = now
	run.mu.Unlock()
	r.ledgered(run.Profile, "run started", func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE attempts SET status = ?, started_at = ?, progress_at = ? WHERE id = ? AND status = ?", AttemptRunning, stamp(now),
			stamp(now), run.try, AttemptClaimed)
		return err
	})
}

// Writes the run's heartbeat into the ledger when it moved since the last one was written: the last time it showed progress, which an
// icebath that takes it up after a stop reads how long ago it was cut off by
func (r *Runner) beatRun(run *Run) {
	run.mu.Lock()
	touched, beat := run.touched, run.beat
	if !touched.After(beat) {
		run.mu.Unlock()
		return
	}
	run.beat = touched
	run.mu.Unlock()
	r.ledgered(run.Profile, "heartbeat", func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE attempts SET progress_at = ? WHERE id = ? AND status = ?", stamp(touched), run.try, AttemptRunning)
		return err
	})
}

// Writes how the run's attempt ended into the ledger: its status, why it failed or was stopped, the code of the program it was, the tokens
// and cost of the sessions it ran in, and the session it ended in
func (r *Runner) endedRun(run *Run) {
	r.mu.Lock()
	state, reply, ended := run.State, run.Reply, run.Ended
	r.mu.Unlock()
	run.mu.Lock()
	exit, exited := run.exit, run.exited
	run.mu.Unlock()
	status := AttemptCompleted
	switch {
	case state == Failed:
		status = AttemptFailed
	case state == Interrupted || reply.Halt == HaltShutdown || reply.Halt == HaltPaused:
		status = AttemptInterrupted
	case state == Stopped && (reply.Halt == HaltLimit || reply.Halt == HaltIdle):
		status = AttemptFailed
	case state == Stopped:
		status = AttemptCancelled
	}
	used := r.used(run, reply.Session)
	var code any
	if exited {
		code = exit
	}
	r.ledgered(run.Profile, "run ended", func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE attempts SET status = ?, finished_at = ?, error = ?, halt = ?, cause = ?, reason = ?, exit_code = ?,
			input_tokens = ?, output_tokens = ?, cost = ?, session = ? WHERE id = ?`, status, stamp(ended), reply.Failure, reply.Halt, reply.Cause,
			reply.Reason, code, used.input, used.output, used.cost, reply.Session, run.try)
		if err != nil {
			return err
		}
		return summarize(tx, run.ID)
	})
}

// Usage of the session as it stands, zero for none or one that can't be read
func (r *Runner) usage(ctx context.Context, profile, session string) spent {
	if session == "" {
		return spent{}
	}
	store, err := r.Store(r.Settings(profile))
	if err != nil {
		return spent{}
	}
	found, err := store.Get(ctx, session)
	if err != nil {
		return spent{}
	}
	used := found.GetUsage()
	cost := used.GetActualCost()
	if cost <= 0 {
		cost = used.GetEstimatedCost()
	}
	return spent{input: used.GetInput(), output: used.GetOutput(), cost: cost}
}

// Keeps how far the session the run names had used its tokens before the run, so what the run took is told apart from what came before
func (r *Runner) before(run *Run) {
	if run.Session == "" {
		return
	}
	used := r.usage(run.ctx, run.Profile, run.Session)
	run.mu.Lock()
	run.used = map[string]spent{run.Session: used}
	run.mu.Unlock()
}

// What the run took of tokens and cost: what the sessions it ran in use now, less what each had used before it
func (r *Runner) used(run *Run, last string) spent {
	run.mu.Lock()
	ran := []string{run.Session, run.current, last}
	earlier := run.used
	run.mu.Unlock()
	var total spent
	var seen []string
	for _, session := range ran {
		if session == "" || slices.Contains(seen, session) {
			continue
		}
		seen = append(seen, session)
		now := r.usage(context.Background(), run.Profile, session)
		was := earlier[session]
		total.input += max(now.input-was.input, 0)
		total.output += max(now.output-was.output, 0)
		total.cost += max(now.cost-was.cost, 0)
	}
	return total
}

// Tells the run whose context it is, when there is one, that a program it ran exited with the code
func exitedIn(ctx context.Context, code int) {
	if run := runOf(ctx); run != nil {
		run.mu.Lock()
		run.exit, run.exited = code, true
		run.mu.Unlock()
	}
}
