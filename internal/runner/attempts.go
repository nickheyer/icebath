package runner

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// runKey stores the active *Run in a context so subprocesses can record their exit code.
type runKey struct{}

// runOf returns the *Run attached to ctx, or nil if none is present.
func runOf(ctx context.Context) *Run {
	run, _ := ctx.Value(runKey{}).(*Run)
	return run
}

// spent holds token counts and cost for a session.
type spent struct {
	input, output int64
	cost          float64
}

// presence acquires the instance lock file that identifies this runner in the ledger.
func (r *Runner) presence() error {
	s := &r.services
	s.mu.Lock()
	defer s.mu.Unlock()
	return r.present()
}

// present acquires the instance lock file under the services directory. Caller must hold s.mu.
func (r *Runner) present() error {
	s := &r.services
	if s.held != nil {
		return nil
	}
	release, ok, err := fsx.TryLock(r.pagePath(s.id, lockExt))
	if err == nil && !ok {
		err = errors.New("another icebath process holds the instance lock")
	}
	if err != nil {
		return err
	}
	s.held = release
	// Publish the service state now that this instance holds the lock.
	s.dirty = true
	return nil
}

// ownerGone reports whether the runner instance with the given owner ID has exited, removing any stale lock file.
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

// claimedRun records a claimed run attempt in the profile ledger before execution starts.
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

// startedRun marks the claimed run attempt as running in the ledger.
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

// beatRun updates progress_at in the ledger when the run has progressed since the last heartbeat.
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

// endedRun records the final status, error/halt details, exit code, token usage, and session for a completed attempt.
func (r *Runner) endedRun(run *Run) {
	r.mu.Lock()
	state, reply, ended := run.State, run.Reply, run.Ended
	r.mu.Unlock()
	run.mu.Lock()
	exit, exited := run.exit, run.exited
	run.mu.Unlock()
	status := attemptStatus(state, reply)
	used := r.used(run, reply.Session)
	var code any
	if exited {
		code = exit
	}
	// A terminal attempt is never rewritten, and only the runner that claimed the attempt finishes it.
	r.ledgered(run.Profile, "run ended", func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE attempts SET status = ?, finished_at = ?, error = ?, halt = ?, cause = ?, reason = ?, exit_code = ?,
			input_tokens = ?, output_tokens = ?, cost = ?, session = ? WHERE id = ? AND status IN (?, ?) AND owner = ?`, status, stamp(ended),
			keptError(run.Profile, reply.Failure), reply.Halt, reply.Cause, reply.Reason, code, used.input, used.output, used.cost, reply.Session,
			run.try, AttemptClaimed, AttemptRunning, r.services.id)
		if err != nil {
			return err
		}
		return summarize(tx, run.ID)
	})
}

// attemptStatus maps an ended run's state and reply to its ledger attempt status. A run the runner stopped waiting for is unknown, a stop
// by icebath shutting down or pausing is an interruption, a stop past a time or idle limit is a failure, and any other stop is a
// cancellation someone asked for.
func attemptStatus(state string, reply Reply) string {
	switch {
	case reply.Abandoned:
		return AttemptUnknown
	case state == Failed:
		return AttemptFailed
	case state == Interrupted || reply.Halt == HaltShutdown || reply.Halt == HaltPaused:
		return AttemptInterrupted
	case state == Stopped && (reply.Halt == HaltLimit || reply.Halt == HaltIdle):
		return AttemptFailed
	case state == Stopped:
		return AttemptCancelled
	}
	return AttemptCompleted
}

// keptError scrubs secrets from failure text before it is written to the ledger, which lasts on disk like the job store does.
func keptError(profile, text string) string {
	if text == "" {
		return ""
	}
	return redact.Egress(profile, text, true, true)
}

// usage returns the current token and cost usage for a session, or zero if missing or unreadable.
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

// before snapshots the session's token usage before the run starts so run-specific usage can be computed.
func (r *Runner) before(run *Run) {
	if run.Session == "" {
		return
	}
	used := r.usage(run.ctx, run.Profile, run.Session)
	run.mu.Lock()
	run.used = map[string]spent{run.Session: used}
	run.mu.Unlock()
}

// used computes the token and cost delta consumed across the sessions touched by the run.
func (r *Runner) used(run *Run, last string) spent {
	run.mu.Lock()
	began := run.Session
	first := began
	if first == "" && len(run.entered) > 0 {
		first = run.entered[0]
	}
	ran := make([]string, 0, len(run.entered)+3)
	ran = append(ran, run.Session)
	ran = append(ran, run.entered...)
	ran = append(ran, run.current, last)
	earlier := run.used
	run.mu.Unlock()
	ctx := context.Background()
	if tip := last; tip != "" {
		if store, err := r.Store(r.Settings(run.Profile)); err == nil {
			if chain, err := store.Lineage(ctx, tip); err == nil && len(chain) > 0 {
				start := 0
				if first != "" {
					if idx := slices.Index(chain, first); idx >= 0 {
						start = idx
					} else {
						start = len(chain)
					}
				}
				ran = append(ran, chain[start:]...)
			}
		}
	}
	var total spent
	var seen []string
	for _, session := range ran {
		if session == "" || slices.Contains(seen, session) {
			continue
		}
		seen = append(seen, session)
		now := r.usage(ctx, run.Profile, session)
		was := earlier[session]
		total.input += max(now.input-was.input, 0)
		total.output += max(now.output-was.output, 0)
		total.cost += max(now.cost-was.cost, 0)
	}
	return total
}

// exitedIn records the exit code of a subprocess on the run associated with ctx, if any.
func exitedIn(ctx context.Context, code int) {
	if run := runOf(ctx); run != nil {
		run.mu.Lock()
		run.exit, run.exited = code, true
		run.mu.Unlock()
	}
}
