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

	"github.com/nickheyer/icebath/v2/internal/config"
	runnerconfig "github.com/nickheyer/icebath/v2/internal/runner/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What becomes of a run an icebath left cut off, as the feature that started it asks: it goes on in its session from where it was, it
// runs again from the start, which its kind makes safe to do twice, such as a scheduled job by its misfire rule, or it is told as cut off
const (
	TakeResume = "resume"
	TakeRerun  = "rerun"
	TakeFail   = "fail"
)

// A run an icebath that ended without seeing it through left unfinished, as the next icebath of the folder finds it
type Cut struct {
	// The run as its live record kept it, in the state it was cut off in
	Record Record
	// What was asked of it, without what a feature keeps in memory alone, Watch, Scope and Prepare, which the feature hands again
	Request Request
	// When it last showed it moved, from which how long ago it was cut off is read
	Since time.Time
	// icebath is stopping while the run goes on: the answer only says whether the run would be taken up at the next start, and nothing is
	// started or told now
	Stopping bool
}

// What a feature asks for a cut run of its source
type Taking struct {
	// One of TakeResume, TakeRerun and TakeFail
	Way string
	// What the run that takes it up is asked, for TakeResume and TakeRerun, such as the cut's Resumed or Again with what the feature keeps
	// in memory handed again
	Request Request
	// Why it is not taken up, for TakeFail: whole sentences whoever waited for the run reads. The runner's own words when empty
	Why string
	// Told the run that took it up once it ended, as Dispatch tells its caller. nil for none
	Ended func(run *Run)
}

// Registrant whose runs say what becomes of one an icebath that ended, or stopped, left cut off: resumed, run again or told as cut off.
// One whose source no Recoverer answers for is told as cut off
type Recoverer interface {
	// What becomes of the cut run of a source the registrant names. Unless the cut says icebath is stopping, a feature that has the run told
	// as cut off tells whoever waits for it here
	TakeUp(ctx context.Context, cfg *config.Config, cut Cut) Taking
}

// What the model of a run taken up again in its session is told
const resumed = "icebath stopped while you were working on this, before you finished. Pick up where you left off: look at what was " +
	"already done, then finish the task."

// The request that takes the run up where it was: in the session it ran in, told it was cut off and to finish. The request as it was
// asked when no session was made for it yet
func (c Cut) Resumed() Request {
	request := c.Request
	if c.Record.Session == "" {
		return request
	}
	request.Session, request.From, request.FromLimit = c.Record.Session, "", 0
	request.Text, request.Display, request.Media = resumed, "Taken up again after icebath stopped", nil
	return request
}

// The request that runs it again from the start, as it was asked
func (c Cut) Again() Request {
	return c.Request
}

// What was asked of a run as its live record keeps it: the request but for what a feature keeps in memory alone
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
	Promised     string              `json:"promised,omitempty"`
	Limit        time.Duration       `json:"limit,omitempty"`
	Idle         time.Duration       `json:"idle,omitempty"`
	Rerun        bool                `json:"rerun,omitempty"`
	Pinned       bool                `json:"pinned,omitempty"`
	Attempt      int                 `json:"attempt,omitempty"`
	Occurrence   time.Time           `json:"occurrence,omitzero"`
}

// The request as its live record keeps it
func askedOf(request Request) *asked {
	return &asked{Profile: request.Profile, Source: request.Source, Origin: request.Origin, Title: request.Title, Session: request.Session,
		Directory: request.Directory, From: request.From, FromLimit: request.FromLimit, Parent: request.Parent, Text: request.Text,
		Display: request.Display, Media: request.Media, Author: request.Author, Instructions: request.Instructions, Prefill: request.Prefill,
		Model: request.Model, Provider: request.Provider, Effort: request.Effort, Speed: request.Speed, Toolsets: request.Toolsets,
		Restricted: request.Restricted, Skills: request.Skills,
		Settings: maps.Clone(request.Settings), Steps: request.Steps, Unattended: request.Unattended, Finite: request.Finite,
		Hidden: request.Hidden, WhenIdle: request.WhenIdle, Deliver: request.Deliver, Failure: request.Failure, Promised: request.Promised,
		Limit: request.Limit, Idle: request.Idle, Rerun: request.Rerun, Pinned: request.Pinned, Attempt: request.Attempt,
		Occurrence: request.Occurrence, Worker: request.Worker}
}

// The request the live record kept, nil kept giving the request of none
func (a *asked) request() Request {
	if a == nil {
		return Request{}
	}
	return Request{Profile: a.Profile, Source: a.Source, Origin: a.Origin, Title: a.Title, Session: a.Session, Directory: a.Directory,
		From: a.From, FromLimit: a.FromLimit, Parent: a.Parent, Text: a.Text, Display: a.Display, Media: a.Media, Author: a.Author,
		Instructions: a.Instructions, Prefill: a.Prefill, Model: a.Model, Provider: a.Provider, Effort: a.Effort, Speed: a.Speed,
		Toolsets: a.Toolsets, Restricted: a.Restricted, Skills: a.Skills,
		Settings: a.Settings, Steps: a.Steps, Unattended: a.Unattended, Finite: a.Finite, Hidden: a.Hidden, WhenIdle: a.WhenIdle,
		Deliver: a.Deliver, Failure: a.Failure, Promised: a.Promised, Limit: a.Limit, Idle: a.Idle, Rerun: a.Rerun, Pinned: a.Pinned,
		Attempt: a.Attempt, Occurrence: a.Occurrence, Worker: a.Worker}
}

// How often the keeper looks for runs and results an icebath left behind, besides the results it waits for to try again
const sweep = 30 * time.Second

// How often the ledger of each profile is pruned
const pruneEvery = time.Hour

// Wakes the keeper, such as for a result that waits to be tried, or as a stop of icebath is lifted
func (r *Runner) nudge() {
	select {
	case r.woken <- struct{}{}:
	default:
	}
}

// Keeps the runs and the results of the profiles whose schedules this icebath runs until the context ends: takes up the runs an icebath
// that ended left cut off, settles the results it was sending, tries again those due, and prunes the ledger, waking at the first due
// result, every 30 seconds, and whenever it is nudged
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

// One pass of the keeper over the profiles whose schedules this icebath runs: when the first result that may go is due, zero for none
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

// Takes up each run of the profile an icebath that ended left cut off, its lock free: this icebath takes the lock, which no other then
// takes, so each cut run is taken up once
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

// Takes up the cut run of the id, its lock held: one that ended after all, or whose record does not read, has its files let go. Otherwise
// its attempt is closed as interrupted, and the run goes on as its feature asks, as its next attempt under the same id, or is told as cut
// off. One a stop was asked of is never taken up: it is told as cut off with the stop, its feature not asked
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
				Msg("A run an icebath left cut off was taken up again")
			r.background(func() {
				r.drive(run)
				if taking.Ended != nil && !run.leftCut() {
					taking.Ended(run)
				}
			})
			return
		}
		taking.Why = "It could not be taken up again: " + strs.Full(err.Error())
	}
	r.cutOff(cfg, record, request, cmp.Or(taking.Why, unfinished), HaltCut, held)
}

// Why a cut run is told as cut off when its feature gives no words of its own
const unfinished = "The icebath that ran it ended before the run did, so it was not finished."

// What a cut run a stop was asked of is told with the stop's words: the stop was asked, and the icebath that ran it ended before anyone saw
// the run end, so whether it stopped where it was asked to is not known
const unseen = "The icebath running it exited before the run finished, so its progress and any half-finished work are unknown."

// Why a cut run a stop was asked of ended, the stop's words first, as whoever asked it reads them
func stoppedCut(stopped string) string {
	return strs.Full(stopped) + " " + unseen
}

// The cut run of the id as its live record kept it, its lock held, with what was asked of it, its attempt closed as interrupted, and why a
// stop was asked of it, empty when none was: asked as it ran in an icebath that then ended before it saw the stop through, or as it waited
// to be taken up, as Cancel asks it of a run no icebath runs. Such a run is never taken up again, and its attempt keeps the stop as its
// halt. False for one that ended after all, or whose record does not read, whose files are let go
func (r *Runner) claimCut(profile, id string, held func()) (Record, Request, string, bool) {
	record, ok := readRecord(r.livePath(profile, id, recordExt))
	if !ok || fsx.IsFile(r.endedPath(profile, id)) {
		r.letGoOf(profile, id, held)
		return Record{}, Request{}, "", false
	}
	why, halt := "The icebath that ran it ended before the run did.", HaltCut
	stopped, asked := r.asked(profile, id)
	if asked {
		why, halt = stoppedCut(stopped), HaltAsked
	}
	r.ledgered(profile, "cut run", func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE attempts SET status = ?, finished_at = ?, error = ?, halt = ? WHERE run = ? AND kind = ? AND status IN (?, ?)",
			AttemptInterrupted, stamp(time.Now()), why, halt, id, KindRun, AttemptClaimed, AttemptRunning)
		return err
	})
	// The run is the one its record tells, by which its feature is asked, whatever the record kept of what was asked of it
	request := record.Asked.request()
	request.Profile, request.Source, request.Origin = profile, record.Source, record.Origin
	request.Title, request.Deliver = cmp.Or(request.Title, record.Title), cmp.Or(request.Deliver, record.Deliver)
	return record, request, stopped, true
}

// Tells the run of the profile an icebath left cut off as cut off now, in the words given or the runner's own, its feature not asked:
// for the feature that started it, whose cut runs are never taken up again, as someone asks how one stands before the keeper came to it.
// One a stop was asked of is told with the stop's words instead. False when the run does not wait to be taken up: it goes on, it ended,
// or the keeper has it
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

// What becomes of the cut run, as the registrant whose source started it answers: told as cut off when the settings take up no run, when
// it was cut off longer ago than they take one up within, or when no registrant answers for its source
func (r *Runner) taking(ctx context.Context, cfg *config.Config, cut Cut) (taking Taking) {
	if !cfg.GetBool(runnerconfig.TakeUp) {
		return Taking{Way: TakeFail, Why: "The icebath that ran it ended before the run did, and taking up such runs is turned off."}
	}
	if within := cfg.GetDuration(runnerconfig.TakeUpWithin); within > 0 && !cut.Stopping && time.Since(cut.Since) > within {
		return Taking{Way: TakeFail, Why: fmt.Sprintf("The icebath that ran it ended %s ago, longer than runs are taken up again within.",
			strs.Rounded(time.Since(cut.Since)))}
	}
	defer func() {
		if p := recover(); p != nil {
			log.Error().Str("source", cut.Record.Source).Interface("panic", p).Msg("A cut run's take-up handler panicked")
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

// When the run last showed it moved: the heartbeat of its newest attempt in the ledger, otherwise when it started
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

// The first of the times that is not zero
func cmpTime(times ...time.Time) time.Time {
	for _, at := range times {
		if !at.IsZero() {
			return at
		}
	}
	return time.Time{}
}

// Lets go of the files of the run of the id the keeper took the lock of: what told every icebath it went on, and the lock
func (r *Runner) letGoOf(profile, id string, held func()) {
	os.Remove(r.livePath(profile, id, recordExt))
	os.Remove(r.livePath(profile, id, stopExt))
	os.Remove(r.livePath(profile, id, lockExt))
	held()
}

// Ends the cut run as interrupted, why said, its halt HaltCut, or HaltAsked for one a stop was asked of. It is kept with the runs that
// ended, its failure delivered where it asked, every Follower told, and the profile's windows told what became of it
func (r *Runner) cutOff(cfg *config.Config, record Record, request Request, why, halt string, held func()) {
	profile := cfg.Profile()
	now := time.Now()
	told := " was cut off when the icebath running it exited. "
	if halt == HaltAsked {
		told = " will not resume because a stop was requested. "
	}
	run := &Run{Request: request, ID: record.ID, Started: record.Started, Ended: now, State: Interrupted, ctx: context.Background(),
		cancel: func() {}, host: r, over: make(chan struct{}), asked: request,
		Reply: Reply{Session: record.Session, Text: record.Reply.Text, Stopped: true, Failure: why, Halt: halt}}
	run.Attempt = max(record.Attempt, 1)
	close(run.over)
	r.save(run)
	r.letGoOf(profile, record.ID, held)
	r.trim(cfg)
	ended := r.Record(run)
	r.followed(func(follower Follower) { follower.Ended(ended) })
	if failure := cmp.Or(request.Failure, request.Deliver); failure != "" {
		r.Deliver(run, cfg, failure, Delivery{Title: request.Title, Text: why, Source: request.Source, Origin: request.Origin,
			Session: record.Session, Failure: true}, nil)
	}
	r.Tell(cfg, strs.Filled(request.Title, record.Title, "A run")+told+why)
	log.Info().Str("run", record.ID).Str("profile", profile).Str("why", why).Str("halt", halt).Msg("A run an icebath left cut off was ended")
}

// Leaves the run cut off for the next icebath of the folder to take up, as icebath stops while it goes on, when the feature that started it
// would take it up: its attempt closed as interrupted and its live record kept, its lock let go. False when the feature, or the settings,
// have it end as stopped now, as a run of no feature that takes runs up does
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
			"icebath stopped before the run ended, so the next icebath takes it up.", run.try)
		return err
	})
	if run.held != nil {
		run.held()
		run.held = nil
	}
	log.Info().Str("run", run.ID).Str("profile", run.Profile).Msg("A run icebath stops in the middle of is left for the next start to take up")
	return true
}

// Whether the run was left cut off for the next icebath to take up, rather than ended
func (run *Run) leftCut() bool {
	run.mu.Lock()
	defer run.mu.Unlock()
	return run.left
}

// The record as its live file keeps it, with what was asked of the run
func liveRecord(record Record, run *Run) ([]byte, error) {
	record.Asked = askedOf(run.asked)
	return json.Marshal(record)
}
