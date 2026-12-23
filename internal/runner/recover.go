package runner

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	runnerconfig "github.com/lotekrelay/icebath/v2/internal/runner/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Recovery actions for runs interrupted when icebath exited or shut down.
const (
	TakeResume = "resume"
	TakeRerun  = "rerun"
	TakeFail   = "fail"
)

// Cut describes an interrupted run discovered by a subsequent runner instance.
type Cut struct {
	// Record is the live run snapshot captured before interruption.
	Record Record
	// Request holds the serializable request fields (in-memory callbacks Watch, Scope, and Prepare must be re-supplied by the caller).
	Request Request
	// Since is the timestamp of the last recorded progress or start.
	Since time.Time
	// Stopping reports that icebath is shutting down and the runner is querying whether this run can be left for recovery on the next start.
	Stopping bool
}

// Taking specifies how a Recoverer wants an interrupted run handled.
type Taking struct {
	// Way is one of TakeResume, TakeRerun, or TakeFail.
	Way string
	// Request is the request to execute for TakeResume or TakeRerun (typically cut.Resumed() or cut.Again() with callbacks reattached).
	Request Request
	// Why overrides the failure message for TakeFail when non-empty.
	Why string
	// Ended is invoked when the recovered run completes, if non-nil.
	Ended func(run *Run)
}

// Recoverer decides how interrupted runs from a registrant's sources are handled on restart or shutdown.
type Recoverer interface {
	TakeUp(ctx context.Context, cfg *config.Config, cut Cut) Taking
}

// resumed is the prompt sent to continue an interrupted run in its existing session.
const resumed = "icebath stopped while you were working on this, before you finished. Pick up where you left off: look at what was " +
	"already done, then finish the task."

// Resumed returns a Request that resumes the interrupted run in its existing session, or repeats the original request if no session exists.
// Like Again, it carries no request ID.
func (c Cut) Resumed() Request {
	request := c.Again()
	if c.Record.Session == "" {
		return request
	}
	request.Session, request.From, request.FromLimit = c.Record.Session, "", 0
	request.Text, request.Display, request.Media = resumed, "Resumed after icebath stopped", nil
	return request
}

// Again returns the original Request to re-run from the beginning. Its request ID is cleared: the cut attempt was admitted under it, so
// a new attempt admits under a fresh one unless the recoverer names one itself. Cut.Request keeps the cut attempt's ID for recoverers
// that look up their claim by it.
func (c Cut) Again() Request {
	request := c.Request
	request.RequestID = ""
	return request
}

// asked stores serializable Request fields in live run records for recovery across restarts.
type asked struct {
	Profile      string              `json:"profile,omitempty"`
	Source       string              `json:"source,omitempty"`
	Origin       string              `json:"origin,omitempty"`
	Title        string              `json:"title,omitempty"`
	Session      string              `json:"session,omitempty"`
	Directory    string              `json:"directory,omitempty"`
	From         string              `json:"from,omitempty"`
	FromLimit    int                 `json:"from_limit,omitempty"`
	Parent       string              `json:"parent,omitempty"`
	Text         string              `json:"text,omitempty"`
	Display      string              `json:"display,omitempty"`
	Media        []*sessionsv1.Media `json:"media,omitempty"`
	Author       tools.Author        `json:"author,omitzero"`
	Asked        string              `json:"asked,omitempty"`
	Instructions string              `json:"instructions,omitempty"`
	Prefill      string              `json:"prefill,omitempty"`
	Model        string              `json:"model,omitempty"`
	Provider     string              `json:"provider,omitempty"`
	Effort       string              `json:"effort,omitempty"`
	Speed        string              `json:"speed,omitempty"`
	Toolsets     []string            `json:"toolsets,omitempty"`
	Restricted   bool                `json:"restricted,omitempty"`
	Skills       []string            `json:"skills,omitempty"`
	Settings     map[string]any      `json:"settings,omitempty"`
	Steps        int                 `json:"steps,omitempty"`
	Unattended   bool                `json:"unattended,omitempty"`
	Finite       bool                `json:"finite,omitempty"`
	Hidden       bool                `json:"hidden,omitempty"`
	Worker       string              `json:"worker,omitempty"`
	WhenIdle     bool                `json:"when_idle,omitempty"`
	Deliver      string              `json:"deliver,omitempty"`
	Failure      string              `json:"failure,omitempty"`
	Mirror       *bool               `json:"mirror,omitempty"`
	Promised     string              `json:"promised,omitempty"`
	Limit        time.Duration       `json:"limit,omitempty"`
	Idle         time.Duration       `json:"idle,omitempty"`
	Rerun        bool                `json:"rerun,omitempty"`
	Pinned       bool                `json:"pinned,omitempty"`
	Attempt      int                 `json:"attempt,omitempty"`
	Occurrence   time.Time           `json:"occurrence,omitzero"`
	Quiet        bool                `json:"quiet,omitempty"`
	RequestID    string              `json:"request_id,omitempty"`
	Events       []string            `json:"events,omitempty"`
	Launch       Launch              `json:"launch,omitzero"`
	Yolo         bool                `json:"yolo,omitempty"`
}

// askedOf extracts the serializable fields from request.
func askedOf(request Request) *asked {
	return &asked{Profile: request.Profile, Source: request.Source, Origin: request.Origin, Title: request.Title, Session: request.Session,
		Directory: request.Directory, From: request.From, FromLimit: request.FromLimit, Parent: request.Parent, Text: request.Text,
		Display: request.Display, Media: request.Media, Author: request.Author, Asked: request.Asked, Instructions: request.Instructions,
		Prefill: request.Prefill,
		Model:   request.Model, Provider: request.Provider, Effort: request.Effort, Speed: request.Speed, Toolsets: request.Toolsets,
		Restricted: request.Restricted, Skills: request.Skills,
		Settings: maps.Clone(request.Settings), Steps: request.Steps, Unattended: request.Unattended, Finite: request.Finite,
		Hidden: request.Hidden, WhenIdle: request.WhenIdle, Deliver: request.Deliver, Failure: request.Failure, Mirror: request.Mirror,
		Promised: request.Promised, Limit: request.Limit, Idle: request.Idle, Rerun: request.Rerun, Pinned: request.Pinned,
		Attempt: request.Attempt, Occurrence: request.Occurrence, Worker: request.Worker, Quiet: request.Quiet, RequestID: request.RequestID,
		Events: slices.Clone(request.Events), Launch: request.Launch, Yolo: request.Yolo}
}

// request reconstructs a Request from the persisted snapshot, or an empty Request if nil.
func (a *asked) request() Request {
	if a == nil {
		return Request{}
	}
	return Request{Profile: a.Profile, Source: a.Source, Origin: a.Origin, Title: a.Title, Session: a.Session, Directory: a.Directory,
		From: a.From, FromLimit: a.FromLimit, Parent: a.Parent, Text: a.Text, Display: a.Display, Media: a.Media, Author: a.Author,
		Asked: a.Asked, Instructions: a.Instructions, Prefill: a.Prefill, Model: a.Model, Provider: a.Provider, Effort: a.Effort, Speed: a.Speed,
		Toolsets: a.Toolsets, Restricted: a.Restricted, Skills: a.Skills,
		Settings: a.Settings, Steps: a.Steps, Unattended: a.Unattended, Finite: a.Finite, Hidden: a.Hidden, WhenIdle: a.WhenIdle,
		Deliver: a.Deliver, Failure: a.Failure, Mirror: a.Mirror, Promised: a.Promised, Limit: a.Limit, Idle: a.Idle, Rerun: a.Rerun,
		Pinned: a.Pinned, Attempt: a.Attempt, Occurrence: a.Occurrence, Worker: a.Worker, Quiet: a.Quiet, RequestID: a.RequestID,
		Events: a.Events, Launch: a.Launch, Yolo: a.Yolo}
}

// sweep is the background polling interval for recovery and queued deliveries.
const sweep = 30 * time.Second

// pruneEvery is the minimum interval between ledger pruning runs per profile.
const pruneEvery = time.Hour

// nudge wakes the background keeper loop immediately.
func (r *Runner) nudge() {
	select {
	case r.woken <- struct{}{}:
	default:
	}
}

// keep runs the background maintenance loop until ctx is canceled, recovering interrupted runs, resolving orphaned deliveries, sending due
// deliveries, and pruning old ledger entries.
func (r *Runner) keep(ctx context.Context) {
	for {
		due := r.tend(ctx)
		wait := sweep
		if !due.IsZero() {
			if wait = min(time.Until(due), sweep); wait <= 0 {
				wait = time.Second
			}
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-r.woken:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// tend runs one maintenance pass across all scheduled profiles and returns the earliest upcoming delivery timestamp.
func (r *Runner) tend(ctx context.Context) time.Time {
	var soonest time.Time
	waiting := map[string]int{}
	for _, profile := range r.Scheduled() {
		if ctx.Err() != nil {
			break
		}
		cfg := r.Settings(profile)
		r.takeUp(ctx, cfg)
		if !fsx.IsFile(filepath.Join(r.folder(profile), ledgerFile)) {
			continue
		}
		r.orphaned(cfg)
		r.stranded(cfg)
		if r.Held(profile) == "" {
			r.sendDue(context.WithoutCancel(ctx), cfg)
		}
		count, due := r.queued(cfg)
		if count > 0 {
			waiting[profile] = count
		}
		if !due.IsZero() && (soonest.IsZero() || due.Before(soonest)) {
			soonest = due
		}
		r.mu.Lock()
		last := r.pruned[profile]
		if time.Since(last) >= pruneEvery {
			r.pruned[profile] = time.Now()
		}
		r.mu.Unlock()
		if time.Since(last) >= pruneEvery {
			r.prune(cfg)
		}
	}
	r.mu.Lock()
	r.retrying = waiting
	r.mu.Unlock()
	return soonest
}

// takeUp claims and recovers or finalizes any interrupted runs for cfg with unlocked live files.
func (r *Runner) takeUp(ctx context.Context, cfg *config.Config) {
	profile := cfg.Profile()
	matches, _ := filepath.Glob(filepath.Join(r.folder(profile), "live", "*"+recordExt))
	for _, path := range matches {
		id := strings.TrimSuffix(filepath.Base(path), recordExt)
		r.mu.Lock()
		_, own := r.live[id]
		r.mu.Unlock()
		if own || ctx.Err() != nil {
			continue
		}
		held, free, err := fsx.TryLock(r.livePath(profile, id, lockExt))
		if err != nil || !free {
			continue
		}
		r.takeUpOne(ctx, cfg, id, held)
	}
}

// takeUpOne recovers or finalizes a single interrupted run while holding its lock. Runs with a pending stop marker are finalized immediately.
func (r *Runner) takeUpOne(ctx context.Context, cfg *config.Config, id string, held func()) {
	profile := cfg.Profile()
	record, request, stopped, ok := r.claimCut(profile, id, held)
	if !ok {
		return
	}
	if stopped != "" {
		r.cutOff(cfg, record, request, stoppedCut(stopped), HaltAsked, held)
		return
	}
	cut := Cut{Record: record, Request: request, Since: r.lastMoved(profile, record)}
	taking := r.taking(ctx, cfg, cut)
	if taking.Way == TakeResume || taking.Way == TakeRerun {
		next := taking.Request
		next.Profile, next.Attempt = profile, max(record.Attempt, 1)+1
		run, err := r.open(ctx, next, id, held)
		if err == nil {
			log.Info().Str("run", id).Str("profile", profile).Str("way", taking.Way).Int("attempt", next.Attempt).
				Msg("Resumed interrupted run")
			r.background(func() {
				r.complete(run, taking.Ended)
			})
			return
		}
		taking.Why = "Recovery failed: " + strs.Full(err.Error())
	}
	r.cutOff(cfg, record, request, cmp.Or(taking.Why, unfinished), HaltCut, held)
}

// Default interruption message when no feature-specific reason is provided.
const unfinished = "The icebath process exited before the run finished."

// Appended to stop-requested interruption messages because process exit prevents confirming final state.
const unseen = "The icebath process exited before the run finished, so its progress and any partial work are unknown."

// stoppedCut combines the stop reason with the unseen-exit notice.
func stoppedCut(stopped string) string {
	return strs.Full(stopped) + " " + unseen
}

// claimCut loads an interrupted run record, closes its open ledger attempt as interrupted, and checks for a stop marker.
func (r *Runner) claimCut(profile, id string, held func()) (Record, Request, string, bool) {
	record, ok := readRecord(r.livePath(profile, id, recordExt))
	if !ok {
		r.letGoOf(profile, id, held)
		return Record{}, Request{}, "", false
	}
	// Reconstruct request fields from the authoritative record metadata.
	request := record.Asked.request()
	request.Profile, request.Source, request.Origin = profile, record.Source, record.Origin
	request.Title, request.Deliver = cmp.Or(request.Title, record.Title), cmp.Or(request.Deliver, record.Deliver)
	if fsx.IsFile(r.endedPath(profile, id)) {
		r.receipted(r.Settings(profile), id, request)
		r.letGoOf(profile, id, held)
		return Record{}, Request{}, "", false
	}
	why, halt, status := unfinished, HaltCut, AttemptInterrupted
	stopped, asked := r.asked(profile, id)
	if asked {
		// A run asked to stop whose process then exited books the stop someone asked for, with their reason, not an interruption.
		why, halt, status = stoppedCut(stopped), HaltAsked, AttemptCancelled
	}
	r.ledgered(profile, "cut run", func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE attempts SET status = ?, finished_at = ?, error = ?, halt = ? WHERE run = ? AND kind = ? AND status IN (?, ?)",
			status, stamp(time.Now()), keptError(profile, why), halt, id, KindRun, AttemptClaimed, AttemptRunning)
		return err
	})
	return record, request, stopped, true
}

// receipted settles a run whose process saved its ended record and exited before it removed its live record. The ended record is the
// receipt of what the run did, and a remaining live record proves its followers never heard of the end and its replies were never
// queued. The open ledger attempt is closed from the receipt, followers hear of the end, and the replies are queued now, unless the
// ledger already holds deliveries for the run, so nothing the run finished is lost and nothing is sent twice.
func (r *Runner) receipted(cfg *config.Config, id string, request Request) {
	profile := cfg.Profile()
	record, ok := readRecord(r.endedPath(profile, id))
	if !ok || record.Ended.IsZero() {
		return
	}
	queued := true
	r.ledgered(profile, "receipted run", func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE attempts SET status = ?, finished_at = ?, error = ?, halt = ?, cause = ?, reason = ?, session = ?
			WHERE run = ? AND kind = ? AND status IN (?, ?)`, attemptStatus(record.State, record.Reply), stamp(record.Ended),
			keptError(profile, record.Reply.Failure), record.Reply.Halt, record.Reply.Cause, record.Reply.Reason, record.Reply.Session, id, KindRun,
			AttemptClaimed, AttemptRunning); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRow("SELECT COUNT(*) FROM deliveries WHERE run = ?", id).Scan(&count); err != nil {
			return err
		}
		queued = count > 0
		return summarize(tx, id)
	})
	log.Info().Str("run", id).Str("profile", profile).Str("state", record.State).Msg("Settled a finished run whose process exited before " +
		"it cleaned up")
	send := func() {}
	if !queued {
		run := &Run{Request: request, ID: record.ID, Started: record.Started, Ended: record.Ended, State: record.State, Reply: record.Reply,
			ctx: context.Background(), cancel: func() {}, host: r, driven: make(chan struct{}), over: make(chan struct{}), asked: request,
			kept: true}
		run.Attempt = max(record.Attempt, 1)
		close(run.driven)
		close(run.over)
		send = r.handOut(run, cfg)
	}
	r.followed(func(follower Follower) { follower.Ended(record) })
	send()
}

// Settle immediately marks a pending interrupted run as failed/interrupted without invoking its Recoverer, returning false if the run is
// active, already ended, or locked by another process.
func (r *Runner) Settle(profile, id, why string) bool {
	if profile == "" || !fsx.IsFile(r.livePath(profile, id, recordExt)) {
		return false
	}
	held, free, err := fsx.TryLock(r.livePath(profile, id, lockExt))
	if err != nil || !free {
		return false
	}
	record, request, stopped, ok := r.claimCut(profile, id, held)
	if !ok {
		return false
	}
	why, halt := cmp.Or(why, unfinished), HaltCut
	if stopped != "" {
		why, halt = stoppedCut(stopped), HaltAsked
	}
	r.cutOff(r.Settings(profile), record, request, why, halt, held)
	return true
}

// taking queries the source's Recoverer if recovery is enabled and within the configured time window.
func (r *Runner) taking(ctx context.Context, cfg *config.Config, cut Cut) (taking Taking) {
	if !cfg.GetBool(runnerconfig.TakeUp) {
		return Taking{Way: TakeFail, Why: "The icebath process exited before the run finished, and run recovery is disabled."}
	}
	if within := cfg.GetDuration(runnerconfig.TakeUpWithin); within > 0 && !cut.Stopping && time.Since(cut.Since) > within {
		return Taking{Way: TakeFail, Why: fmt.Sprintf("The icebath process exited %s ago, outside the recovery window.",
			strs.Rounded(time.Since(cut.Since)))}
	}
	defer func() {
		if p := recover(); p != nil {
			log.Error().Str("source", cut.Record.Source).Interface("panic", p).Msg("Run recovery handler panicked")
			taking = Taking{Way: TakeFail}
		}
	}()
	for _, registrant := range r.all() {
		recoverer, ok := registrant.(Recoverer)
		if !ok || !slices.ContainsFunc(registrant.Sources(), func(s Source) bool { return s.Name == cut.Record.Source }) {
			continue
		}
		return recoverer.TakeUp(ctx, cfg, cut)
	}
	return Taking{Way: TakeFail}
}

// lastMoved returns the timestamp of the run's last ledger heartbeat, or its start time if unavailable.
func (r *Runner) lastMoved(profile string, record Record) time.Time {
	since := record.Started
	db, err := r.ledger(profile)
	if err != nil {
		return since
	}
	var progress, started sql.NullString
	if db.QueryRow("SELECT progress_at, started_at FROM attempts WHERE run = ? AND kind = ? ORDER BY attempt DESC LIMIT 1", record.ID,
		KindRun).Scan(&progress, &started) != nil {
		return since
	}
	return cmpTime(unstamp(progress), unstamp(started), since)
}

// cmpTime returns the first non-zero timestamp in times.
func cmpTime(times ...time.Time) time.Time {
	for _, at := range times {
		if !at.IsZero() {
			return at
		}
	}
	return time.Time{}
}

// letGoOf deletes live state, stop, and lock files for run id and releases its lock.
func (r *Runner) letGoOf(profile, id string, held func()) {
	os.Remove(r.livePath(profile, id, recordExt))
	os.Remove(r.livePath(profile, id, stopExt))
	os.Remove(r.livePath(profile, id, lockExt))
	held()
}

// cutOff finalizes an unrecovered interrupted run, saves its ended record, notifies followers, and delivers failure notices.
func (r *Runner) cutOff(cfg *config.Config, record Record, request Request, why, halt string, held func()) {
	profile := cfg.Profile()
	now := time.Now()
	told := " was interrupted when icebath exited. "
	if halt == HaltAsked {
		told = " will not resume because a stop was requested. "
	}
	run := &Run{Request: request, ID: record.ID, Started: record.Started, Ended: now, State: Interrupted, ctx: context.Background(),
		cancel: func() {}, host: r, driven: make(chan struct{}), over: make(chan struct{}), asked: request,
		Reply: Reply{Session: record.Session, Text: record.Reply.Text, Stopped: true, Failure: why, Halt: halt}}
	run.Attempt = max(record.Attempt, 1)
	close(run.driven)
	close(run.over)
	r.save(run)
	// The failure notice is queued while the live record still stands, so a process that exits before it is sent leaves a receipt
	// that the next process settles and queues it from, or the queued notice itself.
	send := func() {}
	if failure := cmp.Or(request.Failure, request.Deliver); failure != "" {
		call := &batch{id: strs.Random(12), profile: profile, run: run}
		if r.queue(call, cfg, failure, Delivery{Title: request.Title, Text: why, Source: request.Source, Origin: request.Origin,
			Session: record.Session, Failure: true}) {
			send = func() { r.send(call, cfg) }
		}
	}
	r.letGoOf(profile, record.ID, held)
	r.trim(cfg)
	ended := r.Record(run)
	r.followed(func(follower Follower) { follower.Ended(ended) })
	send()
	r.Tell(cfg, strs.Filled(request.Title, record.Title, "A run")+told+why)
	log.Info().Str("run", record.ID).Str("profile", profile).Str("why", why).Str("halt", halt).Msg("Marked interrupted run as ended")
}

// leave marks an active run for recovery on the next startup instead of failing it during shutdown, if its Recoverer supports recovery.
func (r *Runner) leave(run *Run, cfg *config.Config) bool {
	cut := Cut{Record: r.Record(run), Request: run.asked, Since: time.Now(), Stopping: true}
	if taking := r.taking(context.Background(), cfg, cut); taking.Way != TakeResume && taking.Way != TakeRerun {
		return false
	}
	r.mu.Lock()
	delete(r.live, run.ID)
	r.mu.Unlock()
	run.mu.Lock()
	run.left = true
	run.mu.Unlock()
	r.ledgered(run.Profile, "run left cut off", func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE attempts SET status = ?, finished_at = ?, error = ? WHERE id = ?", AttemptInterrupted, stamp(time.Now()),
			"icebath stopped before the run finished; the next process will recover it.", run.try)
		return err
	})
	if run.held != nil {
		run.held()
		run.held = nil
	}
	log.Info().Str("run", run.ID).Str("profile", run.Profile).Msg("Left active run for recovery on next startup")
	return true
}

// leftCut reports whether run was left interrupted for recovery on the next startup.
func (run *Run) leftCut() bool {
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.left
}

// liveRecord marshals record with the serializable request fields attached for recovery.
func liveRecord(record Record, run *Run) ([]byte, error) {
	record.Asked = askedOf(run.asked)
	return json.Marshal(record)
}
