package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	delegationconfig "github.com/nickheyer/icebath/v2/internal/delegation/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/internal/worktrees"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The resumable record of each subagent run (authority.Subagents) is what delegate_task(action='continue') rebuilds a finished subagent
// from, also after the process that ran it stopped or crashed, and what the worktree sweep keeps the trees of. The run writes it: when it
// starts, its working folder as it moves, and its outcome once its cleanup ran. The boot recovery writes it for a run whose process is gone.
// A record is pinned while its run may be continued, for the TTL of delegation.resumable_ttl_hours, the newest delegation.max_resumable of
// each profile; the oldest past that cap loses its pin and stays continuable.

// How a stopped subagent may resume, as its record and its result entry say
const (
	// At a time: the failure carried one, or the delay of its kind passed
	resumeAt = "AUTO_AT"
	// As soon as a process starts again: the run was cut short by a shutdown or by a process that went away
	resumeOnBoot = "AUTO_ON_BOOT"
	// Once what failed is fixed: a failure no wait cures
	resumeOnFix = "ON_FIX"
	// After its session is repaired: it grew past what its model takes
	resumeRepair = "REPAIR_THEN_CONTINUE"
	// By a person: the provider refused its content
	resumeHandoff = "HANDOFF"
)

// How a stopped subagent that failed may resume, by the reason of its failure, and the wait before an attempt at a time when the failure
// did not say when its limit lifts. A failure no classifier read carries the word of its kind, which the last rows answer. Any other
// reason resumes once what failed is fixed
var resumeModes = map[string]struct {
	mode  string
	delay time.Duration
}{
	string(provider.ReasonRateLimit):         {resumeAt, 15 * time.Minute},
	string(provider.ReasonUpstreamRateLimit): {resumeAt, 15 * time.Minute},
	string(provider.ReasonTimeout):           {resumeAt, 5 * time.Minute},
	string(provider.ReasonOverloaded):        {resumeAt, 5 * time.Minute},
	string(provider.ReasonServerError):       {resumeAt, 5 * time.Minute},
	fault.ReasonSessionBusy:                  {resumeAt, 30 * time.Second},
	string(provider.ReasonContentPolicy):     {resumeHandoff, 0},
	string(provider.ReasonContextOverflow):   {resumeRepair, 0},
	string(provider.ReasonPayloadTooLarge):   {resumeRepair, 0},
	string(provider.ReasonImageTooLarge):     {resumeRepair, 0},
	string(provider.ReasonImageCorrupt):      {resumeRepair, 0},
	string(provider.ReasonThinkingSignature): {resumeRepair, 0},
	string(provider.ReasonEncrypted):         {resumeRepair, 0},
	string(provider.ErrServer):               {resumeAt, 5 * time.Minute},
	string(provider.ErrNetwork):              {resumeAt, 5 * time.Minute},
	string(provider.ErrContentFilter):        {resumeHandoff, 0},
}

// Reasons of a failure that is tried again when the limit it hit lifts, when the provider said when: a spent account, a passing limit, and
// the limit of an aggregator's upstream. quota is the kind of a spent account no classifier read
var resumeAtResets = map[string]bool{string(provider.ReasonBilling): true, string(provider.ReasonRateLimit): true,
	string(provider.ReasonUpstreamRateLimit): true, string(provider.ErrQuota): true}

// Keys of the run record besides the ones package authority and package worktrees name
const (
	recordGoal      = "goal"
	recordContext   = "context"
	recordToolsets  = "toolsets"
	recordEndpoint  = "endpoint"
	recordProvider  = "provider"
	recordModel     = "model"
	recordEffort    = "effort"
	recordSession   = "session_id"
	recordRoute     = "route_request"
	recordWorkspace = "workspace"
	recordOwners    = "owners"
	recordStartCwd  = "start_cwd"
	recordWorktree  = "worktree"
	recordAtStart   = "worktrees_at_start"
	recordOutcome   = "outcome"
	recordMode      = "resume_mode"
	recordNext      = "next_attempt_at"
	recordFailure   = "failure_reason"
	recordResets    = "failure_resets_at"
	recordUsage     = "usage_limit"
	recordStoppedAt = "stopped_at"
	recordOrigin    = "run_origin"
	recordStartedAt = "run_started_at"
	recordFirstStop = "auto_first_stopped_at"
	recordSubagent  = "subagent_id"
	// The process that ran the record's last run, which a claim of the record never moves
	recordOwner = "run_owner"
)

// Who started a run: a spawn of its parent, a continue of its parent, after which no automatic resume runs it, or the scheduler of
// automatic resumes
const (
	originSpawn    = "spawn"
	originContinue = "continue"
	originAuto     = "auto"
)

// casTries bounds the reads again of a compare-and-swap write whose row moved since it was read
const casTries = 8

// handBackRetry is how long after a hand-back of a claimed record did not commit the scheduler tries it again, while this process runs
const handBackRetry = 30 * time.Second

// continueNote is what the ending of a background unit whose process went away adds when subagents of the unit can be continued
const continueNote = "Its subagents can be continued on their own conversation and worktree: delegate_task(action='continue', subagent_id=..., " +
	"message=...). Check the git state and the last tool before re-running side effects."

// The task fields that never route a task, left out of the routing request a record keeps
var unrouted = []string{"goal", "context", "output_schema", "images", "toolsets", "group"}

// The resumable record of one subagent run as the run keeps it between its writes
type durable struct {
	profile, id string
	// Who started the run, and the state the record a continue claimed for it was claimed from, empty for a spawn and once the claim was
	// handed back or became the parent's
	origin  string
	claimed authority.SubagentState
	// What a continue rebuilds the subagent from: its goal, context, toolsets, route, model and session
	spec *jsonx.Object

	mu sync.Mutex
	// Working folder of the run as last recorded, the main worktree of the repository it started in, and the worktrees each other
	// repository it entered had when it first entered it, by that repository's main worktree
	cwd, startMain string
	baselines      *jsonx.Object
	// The start record still to be written, nil once it landed, and whether the stop was recorded, after which no start is tried again
	pending func(ctx context.Context) bool
	stopped bool
	// The automatic start of the run never landed, so the run never starts and nothing of it is written
	unstarted bool
	// What the stop judges an automatic resume by: the background unit the run reports on, empty for none, the automatic attempts spent,
	// why automatic resumes of it ended, nil while they did not, and when it first stopped, nil before its first stop
	unit      string
	attempts  int
	off       any
	firstStop any
	// The stop promised an automatic resume, or the automatic resumes of the record gave up for the reason
	promised bool
	gaveUp   string
}

// subagentLimits returns the resumable settings of the profile: how long a stopped record stays resumable and pinned, and how many pinned
// records the profile keeps.
func (a *Agent) subagentLimits(profile string) authority.SubagentLimits {
	cfg := a.config.In(profile)
	return authority.SubagentLimits{TTL: max(cfg.GetDuration(delegationconfig.ResumableTTL), 0), Max: max(cfg.GetInt(delegationconfig.MaxResumable), 0)}
}

// runChild runs one subagent of the batch to its end with its resumable record: written as it starts, and written with its outcome once its
// cleanup ran.
func (b *batch) runChild(ctx context.Context, c *child) *entry {
	c.recordStart(ctx, b)
	e := c.execute(ctx)
	// The record says stopped once the subagent let go of its session, after a turn it gave up on returned
	c.whenGone(func() { c.recordStop(e) })
	return e
}

// recordStart writes the record of the subagent's run as it begins or resumes: who owns it, what a continue rebuilds it from, the process
// that runs it and where it starts. The git reads run before the write. A write that fails stays pending and is tried again, whole, at
// each checkpoint and at the stop. The run the scheduler started gives the parent its last word in the same write: a stop of the parent
// since the claim cancels it, and a record that can't be written fails it closed, as a later try would come while it already runs. Either
// way it never starts.
func (c *child) recordStart(ctx context.Context, b *batch) {
	a := c.a
	store, err := a.store()
	if err != nil {
		return
	}
	subs := store.Subagents()
	ctx = context.WithoutCancel(ctx)
	d := c.durable
	if d == nil {
		d = &durable{profile: c.cfg.Profile(), id: c.id, origin: originSpawn, spec: c.spec(b)}
		c.durable = d
	}
	earlier, err := subs.Subagent(ctx, d.profile, d.id)
	if err != nil {
		log.Debug().Str("subagent", d.id).Err(err).Msg("The earlier record of a subagent could not be read")
		earlier = nil
	}
	cwd := c.cwd()
	startCwd := cmp.Or(textOf(field(earlier, recordStartCwd)), cwd)
	startTrees := worktrees.TreesOf(ctx, startCwd)
	d.mu.Lock()
	d.cwd = cwd
	if len(startTrees) > 0 {
		d.startMain = startTrees[0]
	}
	d.baselines = jsonx.NewObject()
	if kept, ok := field(earlier, authority.BaselinesKey).(*jsonx.Object); ok {
		d.baselines = kept.Clone()
	}
	d.mu.Unlock()
	d.note(ctx, cwd)
	attempts := 0
	if earlier != nil {
		attempts, _ = earlier.Attempts()
	}
	off := field(earlier, authority.AutoOffKey)
	if !jsonx.Truthy(off) {
		off = nil
		if d.origin == originContinue {
			off = "the parent continued it itself"
		}
	}
	firstStop := field(earlier, recordFirstStop)
	owners := c.owners()
	var tree *jsonx.Object
	if c.tree != nil {
		tree = jsonx.NewObject("path", c.tree.Path, "branch", c.tree.Branch, "repo", c.tree.Repo, "base", c.tree.Base)
	}
	var unit any
	if b.background && b.unit != "" {
		unit = b.unit
	}
	endpoint := c.endpoint()
	ranOn := c.ran()
	session := ""
	if c.r != nil {
		session = c.session()
	}
	limits := a.subagentLimits(d.profile)
	d.mu.Lock()
	d.unit, _ = unit.(string)
	d.attempts, d.off, d.firstStop = attempts, off, firstStop
	d.mu.Unlock()
	// The whole record of the run as it starts, over the record stored. Every caller holds d.mu, which guards the folder and the baselines
	// it writes
	started := func(stored *authority.Subagent) authority.SubagentWrite {
		record := documentOf(stored)
		for _, key := range d.spec.Keys() {
			record.Set(key, d.spec.Value(key))
		}
		for _, key := range ranOn.Keys() {
			record.Set(key, ranOn.Value(key))
		}
		if session != "" {
			record.Set(recordSession, session)
		}
		heldBy := slices.Clone(owners)
		for _, owner := range worktrees.Texts(record.Value(recordOwners)) {
			if owner != "" && !slices.Contains(heldBy, owner) {
				heldBy = append(heldBy, owner)
			}
		}
		slices.Sort(heldBy)
		now := time.Now()
		record.Set(recordSubagent, d.id)
		record.Set(authority.DelegationKey, nullable(c.delegation))
		record.Set(recordOwners, listOf(heldBy))
		record.Set(authority.UnitKey, unit)
		record.Set(recordStartCwd, nullable(startCwd))
		record.Set(authority.CwdKey, nullable(d.cwd))
		if _, ok := record.Value(recordWorktree).(*jsonx.Object); !ok {
			record.Set(recordWorktree, nilIfNone(tree))
		}
		record.Set(recordOutcome, "running")
		record.Set(recordMode, nil)
		if len(worktrees.Texts(record.Value(recordAtStart))) == 0 {
			record.Set(recordAtStart, listOf(startTrees))
		}
		record.Set(recordOrigin, d.origin)
		record.Set(recordStartedAt, unixSeconds(now))
		record.Set(recordOwner, a.processKey())
		// A promise belongs to one stop: the stop of this run, or the boot recovery, makes it again
		record.Set(authority.AutoPromisedKey, false)
		record.Set(authority.AutoAttemptsKey, attempts)
		record.Set(authority.AutoOffKey, off)
		record.Set(recordFirstStop, firstStop)
		record.Set(recordEndpoint, endpoint)
		record.Set(authority.BaselinesKey, d.baselines.Clone())
		// A running record pins too, its trees found when the sweep reads it, so a crash before the boot recovery ran never hands its tree to
		// the sweep. The same TTL bounds it
		return authority.SubagentWrite{State: authority.SubagentRunning, Pinned: true, Owner: a.processKey(), Document: record,
			Expires: now.Add(limits.TTL)}
	}
	if d.origin == originAuto {
		d.mu.Lock()
		defer d.mu.Unlock()
		written, cancelled := false, ""
		for range casTries {
			stored, err := subs.Subagent(ctx, d.profile, d.id)
			if err != nil {
				log.Warn().Str("subagent", d.id).Err(err).Msg("The record of a resumed subagent could not be read before its start was written")
				break
			}
			got, err := subs.StartAutoResumedRun(ctx, d.profile, d.id, started(stored), stored, a.processKey(), time.Time{})
			if err != nil {
				log.Warn().Str("subagent", d.id).Err(err).Msg("The start of a resumed subagent could not be recorded, so it does not run")
				break
			}
			if written, cancelled = got.Written, got.Cancelled; written || cancelled != "" {
				break
			}
		}
		if written {
			d.pending = nil
			return
		}
		// The run never starts and writes nothing. A cancel made the record the parent's, so no claim is handed back; a record that could
		// not be written hands its claim back at the stop
		d.unstarted = true
		if cancelled != "" {
			d.claimed = ""
		}
		c.mu.Lock()
		c.cancelled = cmp.Or(cancelled, autoUnwritten)
		c.mu.Unlock()
		return
	}
	d.pending = func(ctx context.Context) bool {
		for range casTries {
			stored, err := subs.Subagent(ctx, d.profile, d.id)
			if err != nil {
				log.Warn().Str("subagent", d.id).Err(err).Msg("The record of a subagent could not be read before its start was written")
				return false
			}
			written, err := subs.PutSubagent(ctx, d.profile, d.id, started(stored), stored, nil, time.Time{})
			if err != nil {
				log.Warn().Str("subagent", d.id).Err(err).Msg("The start of a subagent could not be recorded, so it is tried again as it runs")
				return false
			}
			if written {
				return true
			}
		}
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pending(ctx) {
		d.pending = nil
	}
}

// flush writes the pending start record of the run in a write of its own and reports whether the start is recorded. It is cleared only
// once that write committed, so a later failure never leaves a start that was rolled back counted as recorded. An automatic start that
// never landed is never recorded. The caller holds d.mu
func (d *durable) flush(ctx context.Context) bool {
	if d.unstarted {
		return false
	}
	if d.pending != nil && !d.stopped && d.pending(ctx) {
		d.pending = nil
	}
	return d.pending == nil
}

// note records the baseline of the repository the folder is in, the first time the run enters it: the worktrees it has then. The
// repository the run started in is compared with worktrees_at_start, and git lists the main worktree first
func (d *durable) note(ctx context.Context, cwd string) {
	trees := worktrees.TreesOf(ctx, cwd)
	if len(trees) == 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, known := d.baselines.Get(trees[0]); trees[0] != d.startMain && !known {
		d.baselines.Set(trees[0], listOf(trees))
	}
}

// checkpoint records the working folder of the subagent when it moved, so a run that is killed still says where it was, and tries a
// pending start record again first.
func (c *child) checkpoint() {
	d := c.durable
	if d == nil {
		return
	}
	ctx := context.WithoutCancel(c.a.ctx)
	cwd := c.cwd()
	d.mu.Lock()
	moved := cwd != "" && cwd != d.cwd
	if moved {
		d.cwd = cwd
	}
	d.mu.Unlock()
	if moved {
		d.note(ctx, cwd)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	// The full start record goes first, and the folder rides on its next try or on the stop
	if !d.flush(ctx) || !moved || d.stopped {
		return
	}
	store, err := c.a.store()
	if err != nil {
		return
	}
	if _, err := store.Subagents().CheckpointSubagent(ctx, d.profile, d.id, cwd, d.baselines.Clone(), time.Time{}); err != nil {
		log.Debug().Str("subagent", d.id).Err(err).Msg("The working folder of a subagent could not be recorded")
	}
}

// settle runs as the subagent's run ends, before its tree is settled: it records the folder the run ended in, while the session still
// has one, stamps the entry with how the subagent may resume, and reports whether its tree must stay for a continue. It stays only with
// the start of the run recorded, as nothing else pins it. A subagent of a background unit whose automatic resumes did not end is promised
// a resume when the scheduler will run one, and the stop is then silent; when the scheduler would have run one but no longer will, the
// stop's own result is the one failure its parent hears, which says why.
func (c *child) settle(e *entry) bool {
	d := c.durable
	if d == nil || e == nil {
		return false
	}
	ctx := context.WithoutCancel(c.a.ctx)
	cwd := c.cwd()
	d.mu.Lock()
	defer d.mu.Unlock()
	if cwd != "" {
		d.cwd = cwd
	}
	if !d.flush(ctx) {
		return false
	}
	// Judged on the cause recordStop writes, a shutdown mark included, so the tree stays exactly when the record pins it
	cause := ""
	if store, err := c.a.store(); err == nil {
		if stored, err := store.Subagents().Subagent(ctx, d.profile, d.id); err == nil && stored != nil {
			cause = stored.StopCause
		}
	}
	state, mode, next := classify(e, c.a.stopCause(cause))
	if state != authority.SubagentResumable {
		return false
	}
	e.ResumeMode = mode
	if d.unit == "" || jsonx.Truthy(d.off) {
		return true
	}
	cfg := c.a.config.In(d.profile)
	candidate := jsonx.NewObject(authority.AutoAttemptsKey, d.attempts, recordFirstStop, d.firstStop, recordMode, mode, recordNext, nil)
	if !next.IsZero() {
		candidate.Set(recordNext, unixSeconds(next))
	}
	if p := c.a.promise(cfg, candidate); p != nil {
		e.AutoResume, d.promised = p, true
	} else if reason := c.a.gaveUp(cfg, candidate); reason != "" {
		e.AutoGaveUp, d.gaveUp = reason, reason
		e.Error = cmp.Or(e.Error, e.Status) + "; " + gaveUpLine(d.id, reason)
	}
	return true
}

// recordStop writes the outcome of the subagent's run once its cleanup ran: how it ended, how it may resume, the folder it ended in and the
// trees it pins, whether the stop promised an automatic resume or why those gave up, with the limits of the profile applied in the same
// write. A run whose start never got recorded writes nothing, since a record without its goal, route and owners can't be continued, and a
// continue it held the record for hands the record back.
func (c *child) recordStop(e *entry) {
	d := c.durable
	if d == nil {
		return
	}
	a := c.a
	ctx := context.WithoutCancel(a.ctx)
	if e == nil {
		e = &entry{TaskIndex: c.index, Status: "unknown"}
	}
	session := c.session()
	d.mu.Lock()
	defer d.mu.Unlock()
	flushed := d.flush(ctx)
	d.stopped = true
	if !flushed {
		d.handBackClaim(c)
		return
	}
	store, err := a.store()
	if err != nil {
		return
	}
	subs := store.Subagents()
	limits := a.subagentLimits(d.profile)
	for range casTries {
		stored, err := subs.Subagent(ctx, d.profile, d.id)
		if err != nil {
			log.Warn().Str("subagent", d.id).Err(err).Msg("The record of a stopped subagent could not be read")
			return
		}
		record := documentOf(stored)
		if session != "" {
			// The segment it stopped in: a compression of its session continued it in a new one
			record.Set(recordSession, session)
		}
		record.Set(authority.AutoPromisedKey, d.promised)
		if d.gaveUp != "" {
			record.Set(authority.AutoGaveUpKey, d.gaveUp)
			record.Set(authority.AutoNoteKey, d.gaveUp)
		}
		cause := ""
		if stored != nil {
			cause = stored.StopCause
		}
		owner := a.processKey()
		if stored != nil {
			owner = stored.Owner
		}
		write := stoppedWrite(ctx, record, e, a.stopCause(cause), cmp.Or(d.cwd, c.cwd()), nil, limits, owner)
		written, err := subs.PutSubagent(ctx, d.profile, d.id, write, stored, &limits, time.Time{})
		if err != nil {
			log.Warn().Str("subagent", d.id).Err(err).Msg("The outcome of a subagent could not be recorded")
			return
		}
		if written {
			// The scheduler plans for the resume the stop promised
			if d.promised {
				a.async.auto.rouse()
			}
			return
		}
	}
	log.Warn().Str("subagent", d.id).Msg("The record of a subagent kept moving, so its outcome was not recorded")
}

// handBackClaim hands back the record a continue claimed for a run that never recorded its start: to the state it was claimed from, its
// debt as the claim left it, or as stopped with no debt for an automatic run its parent stopped before it ran, which never resumes on its
// own then. The caller holds d.mu
func (d *durable) handBackClaim(c *child) {
	if d.claimed == "" {
		return
	}
	state, promised := d.claimed, (*bool)(nil)
	if d.origin == originAuto && c.stopAsked() != nil {
		state, promised = authority.SubagentStopped, new(false)
	}
	d.claimed = ""
	c.a.handBack(d.profile, d.id, state, promised, c.a.processKey())
}

// releaseUnstarted lets go of a subagent whose run never started: everything it holds, and the record a continue claimed for it, handed
// back as the stop of a run that never recorded its start hands it back
func (c *child) releaseUnstarted() {
	c.cleanup()
	d := c.durable
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stopped = true
	d.handBackClaim(c)
}

// stopCause returns the stop cause of a run that ends now: StopShutdown while icebath shuts down, which a later process resumes, and
// otherwise the cause the record was given, such as the mark of a shutdown that stopped it.
func (a *Agent) stopCause(stored string) string {
	if a.ctx.Err() != nil {
		return authority.StopShutdown
	}
	return stored
}

// classify returns what a stopped subagent's entry makes of its record: resumable, pinned, with how it may resume and when an attempt at a
// time is due; completed; or stopped, by a person or its parent, with no pin.
func classify(e *entry, cause string) (authority.SubagentState, string, time.Time) {
	switch e.Status {
	case "completed":
		if e.ExitReason == "completed" {
			return authority.SubagentCompleted, "", time.Time{}
		}
	case "interrupted":
		if cause == authority.StopShutdown {
			return authority.SubagentResumable, resumeOnBoot, time.Time{}
		}
		return authority.SubagentStopped, "", time.Time{}
	case "unknown":
		return authority.SubagentResumable, resumeOnBoot, time.Time{}
	}
	reason := e.FailureReason
	// A limit that said when it lifts is tried again then
	if e.FailureResetsAt != nil && resumeAtResets[reason] {
		return authority.SubagentResumable, resumeAt, time.UnixMilli(int64(*e.FailureResetsAt * 1000))
	}
	how, ok := resumeModes[reason]
	if !ok {
		return authority.SubagentResumable, resumeOnFix, time.Time{}
	}
	var next time.Time
	if how.delay > 0 {
		next = time.Now().Add(how.delay)
	}
	return authority.SubagentResumable, how.mode, next
}

// stoppedWrite returns the stopped record of a run as the record and the entry give it: its outcome, how it may resume, the folder it
// ended in, its worktree as the entry reports it and the trees it pins, which pins gives when they were found before the write and the
// trees are found now otherwise. A resumable record stays pinned while it pins a tree, for the TTL of the limits.
func stoppedWrite(ctx context.Context, record *jsonx.Object, e *entry, cause, cwd string, pins []string, limits authority.SubagentLimits,
	owner string) authority.SubagentWrite {
	state, mode, next := classify(e, cause)
	now := time.Now()
	record.Set(authority.CwdKey, nullable(cmp.Or(cwd, textOf(record.Value(authority.CwdKey)))))
	record.Set(recordOutcome, e.Status)
	record.Set(recordMode, nullable(mode))
	record.Set(recordNext, nil)
	if !next.IsZero() {
		record.Set(recordNext, unixSeconds(next))
	}
	record.Set(recordFailure, nullable(e.FailureReason))
	record.Set(recordResets, nil)
	if e.FailureResetsAt != nil {
		record.Set(recordResets, *e.FailureResetsAt)
	}
	record.Set(recordUsage, nil)
	record.Set(recordStoppedAt, unixSeconds(now))
	if state == authority.SubagentResumable && !jsonx.Truthy(record.Value(recordFirstStop)) {
		// The automatic resume deadline counts from the first stop, across every continued run
		record.Set(recordFirstStop, unixSeconds(now))
	}
	if report := reportOf(e.Worktree); report != nil {
		tree, ok := record.Value(recordWorktree).(*jsonx.Object)
		if ok {
			tree = tree.Clone()
		} else {
			tree = jsonx.NewObject()
		}
		for _, key := range report.Keys() {
			tree.Set(key, report.Value(key))
		}
		record.Set(recordWorktree, tree)
	}
	var pinned []string
	if state == authority.SubagentResumable {
		pinned = pins
		if pinned == nil {
			pinned = worktrees.PinPaths(ctx, record)
		}
	}
	record.Set(worktrees.PinPathsKey, listOf(pinned))
	return authority.SubagentWrite{State: state, Pinned: state == authority.SubagentResumable && len(pinned) > 0, StopCause: cause, Owner: owner,
		Document: record, Expires: now.Add(limits.TTL)}
}

// markShutdown marks every running record this process holds, in every profile, as stopped by the shutdown, before the shutdown stops
// those runs. Each then reads as a restart that a later process resumes, not as a stop of a person, however its run ends, a kill partway
// through the unwinding included.
func (a *Agent) markShutdown(ctx context.Context) {
	store, err := a.store()
	if err != nil {
		return
	}
	marked, err := store.Subagents().MarkShutdown(context.WithoutCancel(ctx), a.processKey())
	switch {
	case err != nil:
		log.Warn().Err(err).Msg("The running subagents could not be marked as stopped by the shutdown, so they read as stopped by a person")
	case marked > 0:
		log.Info().Msgf("Marked %s as stopped by the shutdown", strs.Count(marked, "running subagent"))
	}
}

// The boot recovery of one record whose process is gone: the record as read, and the stopped record the recovery writes while that
// process still holds the row
type recoveredSubagent struct {
	stored *authority.Subagent
	write  authority.SubagentWrite
}

// recoveredSubagents returns the boot recovery of every running or claimed record of the profile whose process is gone, by id: each
// becomes resumable with an unknown outcome, or as stopped by a shutdown when one was marked, pinned on where it last was. The git reads
// behind the pins run here, before any write, and the recovery writes a record only while the process that is gone still holds it.
func (a *Agent) recoveredSubagents(ctx context.Context, profile string) map[string]recoveredSubagent {
	store, err := a.store()
	if err != nil {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	rows, err := store.Subagents().InflightSubagents(ctx, profile)
	if err != nil {
		log.Warn().Str("profile", profile).Err(err).Msg("The running subagents of the profile could not be read")
		return nil
	}
	limits := a.subagentLimits(profile)
	out := map[string]recoveredSubagent{}
	for _, row := range rows {
		if a.ownerLive(row.Owner) {
			continue
		}
		record := documentOf(row)
		e, cause := abandonedEntry(row)
		write := stoppedWrite(ctx, record, e, cause, textOf(record.Value(authority.CwdKey)), a.livePins(ctx, row.Document), limits, row.Owner)
		out[row.ID] = recoveredSubagent{stored: row, write: write}
	}
	return out
}

// subagentRecoveries returns the recovery writes of the recovered records, in the order of their ids, for RecoverDelegations, each of the
// promised ids stamped promised: the scheduler resumes each of them or reports its one failure (bootNotice).
func subagentRecoveries(recovered map[string]recoveredSubagent, promised []string) []authority.SubagentRecovery {
	out := make([]authority.SubagentRecovery, 0, len(recovered))
	for _, id := range slices.Sorted(maps.Keys(recovered)) {
		write := recovered[id].write
		if slices.Contains(promised, id) {
			write.Document = write.Document.Clone()
			write.Document.Set(authority.AutoPromisedKey, true)
		}
		out = append(out, authority.SubagentRecovery{ID: id, Owner: recovered[id].stored.Owner, Write: write})
	}
	return out
}

// continuableOf returns the subagents of the background unit that its parent can continue once the boot recovery landed, oldest created
// first: the ones the recovery finishes as resumable, and the ones that recorded their own resumable stop before their process went away.
// A record whose TTL passed is left out, as the limits of the recovery expire it.
func (a *Agent) continuableOf(ctx context.Context, profile, unit string, recovered map[string]recoveredSubagent) []string {
	store, err := a.store()
	if err != nil {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	subs := store.Subagents()
	type kept struct{ created, expires time.Time }
	now := time.Now()
	rows := map[string]kept{}
	ids, err := subs.ContinuableSubagents(ctx, profile, unit)
	if err != nil {
		log.Debug().Str("delegation", unit).Err(err).Msg("The continuable subagents of a background delegation could not be read")
	}
	for _, id := range ids {
		if _, ok := recovered[id]; ok {
			continue
		}
		if got, err := subs.Subagent(ctx, profile, id); err == nil && got != nil {
			rows[id] = kept{got.Created, got.Expires}
		}
	}
	for id, r := range recovered {
		written := &authority.Subagent{Document: r.write.Document}
		if r.write.State == authority.SubagentResumable && written.Unit() == unit {
			rows[id] = kept{cmp.Or(r.stored.Created, now), r.write.Expires}
		}
	}
	var live []string
	for id, r := range rows {
		if r.expires.IsZero() || r.expires.After(now) {
			live = append(live, id)
		}
	}
	slices.SortFunc(live, func(x, y string) int { return cmp.Or(rows[x].created.Compare(rows[y].created), strings.Compare(x, y)) })
	return live
}

// abandonedEntry returns the entry and the stop cause of a run whose process is gone: interrupted by the shutdown that marked it, and an
// unknown outcome otherwise
func abandonedEntry(row *authority.Subagent) (*entry, string) {
	if row.StopCause == authority.StopShutdown {
		return &entry{Status: "interrupted"}, row.StopCause
	}
	return &entry{Status: "unknown"}, row.StopCause
}

// ownerLive reports whether the process with the key runs: this process, or one that holds the lock of its record. An empty key is no
// process
func (a *Agent) ownerLive(key string) bool {
	return key != "" && (key == a.processKey() || running.Live(a.config.Dir(), key))
}

// livePins returns where a running or claimed record works now and where its run before stopped, found without the memo of the sweep
func (a *Agent) livePins(ctx context.Context, record *jsonx.Object) []string {
	if a.worktrees != nil {
		return a.worktrees.LivePins(ctx, record, false)
	}
	var pins []string
	for _, path := range append(worktrees.Texts(record.Value(worktrees.PinPathsKey)), worktrees.PinPaths(ctx, record)...) {
		if path != "" {
			pins = append(pins, fsx.Resolved(path))
		}
	}
	slices.Sort(pins)
	return slices.Compact(pins)
}

// reclaimRecord finishes a running or claimed record whose process went away after the boot recovery of this process ran, as that
// recovery would, and returns the record it wrote. nil while its process runs, and when the row moved
func (a *Agent) reclaimRecord(ctx context.Context, profile string, record *authority.Subagent) *authority.Subagent {
	if a.ownerLive(record.Owner) {
		return nil
	}
	store, err := a.store()
	if err != nil {
		return nil
	}
	subs := store.Subagents()
	pins := a.livePins(ctx, record.Document)
	limits := a.subagentLimits(profile)
	for range casTries {
		stored, err := subs.Subagent(ctx, profile, record.ID)
		if err != nil || stored == nil || !stored.State.Inflight() || stored.Owner != record.Owner {
			return nil
		}
		current := documentOf(stored)
		e, cause := abandonedEntry(stored)
		write := stoppedWrite(ctx, current, e, cause, textOf(current.Value(authority.CwdKey)), pins, limits, stored.Owner)
		written, err := subs.PutSubagent(ctx, profile, record.ID, write, stored, &limits, time.Time{})
		if err != nil {
			return nil
		}
		if written {
			after, err := subs.Subagent(ctx, profile, record.ID)
			if err != nil {
				return nil
			}
			return after
		}
	}
	return nil
}

// handBack returns a claimed record that no run started from to the state, with promised as its debt when given, held by the owner when
// one is given. A hand-back that does not commit is queued for the scheduler, which tries it again at each pass and handBackRetry after
// it failed while this process runs, since a row this live process holds as claimed is one that neither a continue, the scheduler nor
// the boot recovery takes.
func (a *Agent) handBack(profile, id string, state authority.SubagentState, promised *bool, owner string) {
	h := handBack{profile: profile, id: id, state: state, promised: promised, owner: owner}
	if a.handBackNow(h) {
		return
	}
	a.async.auto.owe(h)
}

// handBackNow tries one hand-back and reports whether it committed
func (a *Agent) handBackNow(h handBack) bool {
	store, err := a.store()
	if err != nil {
		return false
	}
	if err := store.Subagents().HandBackSubagent(context.WithoutCancel(a.ctx), h.profile, h.id, h.state, h.promised, h.owner); err != nil {
		log.Warn().Str("subagent", h.id).Err(err).Msg("A subagent record held for a continue could not be handed back, so it is tried again")
		return false
	}
	return true
}

// notContinuable is the refusal for a subagent id that names no finished subagent the session can continue
func notContinuable(id string) string {
	return fmt.Sprintf("No finished subagent '%s' in this conversation's spawn tree can be continued (unknown id, not yours, or no longer "+
		"retained). Spawn a new task instead.", id)
}

// notContinued is the refusal for a continue that failed before its dispatch, with what failed
func notContinued(id string, err error) string {
	return fmt.Sprintf("Could not continue subagent '%s': %v", id, err)
}

// continueSubagent carries out delegate_task(action='continue'): the finished subagent runs the message as its next turn on its own
// conversation, in the folder and worktree it stopped in, as a new one-task call that goes where a spawn of the call goes. It returns what
// a spawn returns, or the refusal of a continue refused before anything ran, which gives the claimed record back. The scheduler's continue
// (how.auto) takes over the claim the scheduler made rather than claiming the record, and only ever runs in the background.
func (a *Agent) continueSubagent(ctx context.Context, parent *run, call *tools.Call, how delegating) string {
	id, message := strings.TrimSpace(argText(call.Args, "subagent_id")), strings.TrimSpace(argText(call.Args, "message"))
	if id == "" || message == "" {
		return errorResult("action='continue' requires subagent_id (a finished child of yours) and a non-empty 'message' (its next instruction).")
	}
	if call.Env.OneShot {
		return errorResult("action='continue' is unavailable in one-shot sessions. Spawn a new task instead.")
	}
	if a.tree.isPaused(parent) {
		return refusedResult("Delegation spawning is paused. Clear the pause in /agents (`p`) or with `/agents resume` before retrying.")
	}
	limit := a.limitOf(parent)
	if depth := parent.levels(); depth >= limit.depth {
		return refusedResult(fmt.Sprintf("Delegation depth limit reached (depth=%d, max_spawn_depth=%d).", depth, limit.depth))
	}
	lineage := a.ancestry(ctx, call.SessionID)
	if c := a.tree.find(id); c != nil && a.owns(c, call.SessionID, lineage) {
		return errorResult(fmt.Sprintf("Subagent '%s' is still running: use action='steer' to send it this message.", id))
	}
	profile := call.Env.Config.Profile()
	var record *authority.Subagent
	refusal, owner := "", ""
	if how.auto {
		// The scheduler's claim of the record, which this process holds and the refusal hands back to resumable with its promise
		if record, owner = a.takeClaim(ctx, profile, id), a.processKey(); record == nil {
			refusal = authority.AutoResumeCancelled
		}
	} else {
		record, refusal = a.claimRecord(ctx, profile, id, call.SessionID, lineage)
	}
	if record == nil {
		return errorResult(cmp.Or(refusal, notContinuable(id)))
	}
	result, refusal := a.resumeSubagent(ctx, parent, call, how, record, message)
	if result == "" {
		promised := jsonx.Truthy(record.Document.Value(authority.AutoPromisedKey))
		a.handBack(profile, id, record.State, &promised, owner)
		return errorResult(refusal)
	}
	return result
}

// claimRecord takes the record of a finished subagent the session owns for a continue, after the limits of the profile ran: the move to
// claimed is one guarded write, so two continues never run one conversation at once. It returns the record as it was before the claim, or
// nil with the refusal, empty for a record that is not there or not the session's to continue.
func (a *Agent) claimRecord(ctx context.Context, profile, id, session string, lineage func() []string) (*authority.Subagent, string) {
	store, err := a.store()
	if err != nil {
		return nil, ""
	}
	subs := store.Subagents()
	record, err := subs.ApplySubagentLimits(ctx, profile, a.subagentLimits(profile), id, time.Time{})
	if err != nil || record == nil {
		return nil, ""
	}
	if !ownsRecord(record.Document, session, lineage) {
		return nil, ""
	}
	if record.State.Inflight() {
		if finished := a.reclaimRecord(ctx, profile, record); finished != nil {
			record = finished
		}
	}
	if !record.State.Finished() {
		if record.State.Inflight() {
			return nil, fmt.Sprintf("Subagent '%s' is still running or being continued. Try again shortly; if this persists, spawn a new task.", id)
		}
		return nil, ""
	}
	claimed, err := subs.ClaimSubagent(ctx, profile, id, record.State, a.processKey(), time.Time{})
	if err != nil || !claimed {
		return nil, fmt.Sprintf("Subagent '%s' is already being continued.", id)
	}
	return record, ""
}

// resumeSubagent rebuilds the subagent of the claimed record on the newest session of its conversation and dispatches the message to it
// as a spawn's task is dispatched. It returns the result of the call, or an empty one and the refusal when nothing ran. The scheduler has
// no turn to join a result into, so its continue goes to the background or is refused, and the parent has the last word right before the
// dispatch: a stop of it since the claim lets go of the rebuilt subagent and refuses the continue.
func (a *Agent) resumeSubagent(ctx context.Context, parent *run, call *tools.Call, how delegating, record *authority.Subagent,
	message string) (string, string) {
	doc := record.Document
	id := record.ID
	// The route is rebuilt from the record first, as the claim does upstream, and the rest is checked on the route it lands on
	session := textOf(doc.Value(recordSession))
	request, routed := doc.Value(recordRoute).(*jsonx.Object)
	if session == "" || !routed {
		return "", fmt.Sprintf("Subagent '%s' ran on a route that cannot be rebuilt after a restart. Spawn a new task instead.", id)
	}
	cfg := call.Env.Config
	raw := map[string]any{}
	for _, key := range request.Keys() {
		raw[key] = request.Value(key)
	}
	goal := textOf(doc.Value(recordGoal))
	raw["goal"] = goal
	original := &task{goal: goal, context: textOf(doc.Value(recordContext)), toolsets: worktrees.Texts(doc.Value(recordToolsets)), raw: raw}
	places, refusal := a.place(parent, cfg, []*task{original})
	switch {
	case refusal != "":
		return "", refusal
	case places[0].refusal != "":
		return "", places[0].refusal
	}
	if how.auto && (parent.child != nil || !a.laterResults(&batch{a: a, parent: parent, call: call, quiet: how.quiet})) {
		return "", autoUndetached
	}
	store, err := a.store()
	if err != nil {
		return "", notContinued(id, err)
	}
	// A compression of its session since the record was written continued the subagent in a newer session
	if tip, err := store.Tip(ctx, session); err == nil && tip != "" {
		session = tip
	}
	if messages, err := store.Messages(ctx, session, sessions.Model); err != nil || len(messages) == 0 {
		return "", fmt.Sprintf("Subagent '%s' has no saved transcript to continue from. Spawn a new task instead.", id)
	}
	p := places[0]
	a.tune(parent, p, how)
	turn := &task{goal: message}
	b := &batch{a: a, parent: parent, call: call, cfg: cfg, tasks: []*task{turn}, children: make([]*child, 1), started: time.Now(),
		role: "leaf", by: how.by, quiet: how.quiet, limit: a.limitOf(parent), detached: parent.child == nil && (how.background || !a.joinsCarried(parent, call.Env)),
		auto: how.auto, restored: how.restored}
	if refusal := a.oneshotBudget(parent, cfg, call.Env, 1); refusal != "" {
		return "", refusal
	}
	b.delegation, b.writers = a.transcripts(ctx, cfg, b.tasks, p.model, p.provider)
	updateManifest(cfg, b.delegation, nil, false)
	unmade := func(refusal string) (string, string) {
		a.refundOneshot(parent, cfg, call.Env, 1)
		failed := &entry{Status: "error", Error: refusal}
		b.writers[0].finalize(cfg, failed)
		updateManifest(cfg, b.delegation, []*entry{failed}, true)
		return "", refusal
	}
	c, err := a.resumeChild(ctx, b, p, record, session)
	if refused, ok := errors.AsType[*refusedChild](err); ok {
		return unmade(refused.reason)
	}
	if err != nil {
		return unmade(notContinued(id, err))
	}
	b.children[0] = c
	if b.auto {
		store, err := a.store()
		cancelled := ""
		if err == nil {
			cancelled, err = store.Subagents().ConfirmAutoStart(context.WithoutCancel(ctx), cfg.Profile(), id)
		}
		if err != nil {
			// The start record gives the parent its last word as well, so a confirmation that could not be read stops nothing here
			log.Warn().Str("subagent", id).Err(err).Msg("The start of a resumed subagent could not be confirmed before its dispatch")
		}
		if cancelled != "" {
			// The record is the parent's now: the rebuilt subagent goes with nothing handed back
			c.durable.mu.Lock()
			c.durable.claimed = ""
			c.durable.mu.Unlock()
			c.releaseUnstarted()
			return unmade(cancelled)
		}
	}
	if b.detached {
		return a.dispatch(ctx, b), ""
	}
	return tools.JSON(a.execute(ctx, b, true)), ""
}

// resumeChild makes the subagent of the claimed record ready to run again on its session, as spawn makes a new one: an execution of kind
// child registered on that session outside the reservations of the turn, its run held by its task, its prompt rebuilt from its original
// task, and its terminal starting in the folder it stopped in, in the worktree it stopped in. A subagent whose provider or address changed
// since it stopped is refused, as its conversation would go elsewhere. Everything made for it is let go again when it can't start.
func (a *Agent) resumeChild(ctx context.Context, b *batch, p *placement, record *authority.Subagent, session string) (*child, error) {
	ctx = context.WithoutCancel(ctx)
	parent, doc := b.parent, record.Document
	store, err := a.store()
	if err != nil {
		return nil, err
	}
	depth, parentID := parent.levels()+1, ""
	if pc := parent.child; pc != nil {
		parentID = pc.id
	}
	maxDepth := b.limit.depth
	role := "leaf"
	if depth < maxDepth {
		role = "orchestrator"
	}
	c := &child{a: a, parent: parent, id: record.ID, parentID: parentID, owner: parent.sessionID(), depth: depth, role: role,
		toolsets: worktrees.Texts(doc.Value(recordToolsets)), by: b.by, delegation: b.delegation, count: 1, goal: b.tasks[0].goal, place: p,
		transcript: b.writers[0], cfg: b.cfg, platform: b.call.Env.Platform, peer: b.call.Env.Peer,
		approve: b.cfg.GetBool(delegationconfig.SubagentAutoApprove), surface: b.cfg.GetBool(delegationconfig.SurfaceChildProcessNotifications),
		status: "queued", steering: true, release: func() {}, first: make(chan struct{}), stopped: make(chan struct{})}
	c.origin = originOf(ctx, parent)
	if len(c.toolsets) > 0 {
		found, _ := a.tools.Resolve(b.cfg, c.toolsets)
		c.keeps, c.keepsMCP = make(map[string]bool, len(found)), b.cfg.GetBool(delegationconfig.InheritMCPToolsets)
		for name := range found {
			c.keeps[name] = true
		}
	}
	// The subagent picks up where it stopped: its last folder and its own worktree, each while it is still there
	workspace := cmp.Or(textOf(doc.Value(recordWorkspace)), a.workspace(parent, b.cfg, b.call.Env.Cwd))
	directory := textOf(doc.Value(authority.CwdKey))
	if !fsx.IsDir(directory) {
		directory = workspace
	}
	if tree, ok := doc.Value(recordWorktree).(*jsonx.Object); ok && a.worktrees != nil {
		if path := textOf(tree.Value("path")); path != "" && fsx.IsDir(path) {
			c.tree = &worktrees.Tree{Path: path, Branch: textOf(tree.Value("branch")), Repo: textOf(tree.Value("repo")), Base: textOf(tree.Value("base"))}
		}
	}
	if a.closingFor(parent) {
		return nil, &refusedChild{reason: closingChild}
	}
	got, err := store.Get(ctx, session)
	if err != nil {
		return nil, err
	}
	if got.GetEnded() != nil {
		if err := store.Reopen(ctx, session); err != nil {
			return nil, err
		}
	}
	generation := authority.Generation(got.GetRuntimeGeneration())
	root, under := parent.sessionID(), parent.receipts()
	if under != nil {
		root = under.At().Execution
	}
	unit := record.ID
	if b.detached {
		unit = cmp.Or(b.delegation, record.ID)
	}
	execution, secret := workers.ChildExecution(root+unitSeparator+unit), workers.NewSecret()
	if _, err := fenced(ctx, store, func(epoch authority.Epoch) (workers.Record, error) {
		return store.Workers().Register(ctx, epoch, execution, session, generation, workers.KindChild, secret, false)
	}); err != nil {
		return nil, err
	}
	stream, err := workers.NewStream(ctx, store.Workers(), workers.Opening{Execution: execution, Session: session, Generation: generation,
		Proof: secret, Process: a.processKey()})
	if err != nil {
		log.Warn().Str("session", session).Str("execution", execution).Err(err).
			Msg("The stream of a continued subagent could not be opened, so its execution ends with this process")
		return nil, err
	}
	c.stream = stream
	// Marked before its run is made, so no room made for another session and no grace lets go of the run before the task holds it
	c.marked = session
	a.subagentOf(session, true)
	undo := func() {
		a.subagentOf(session, false)
		c.closeExecution()
		if c.r != nil {
			a.close(c.r, "")
		}
	}
	r, err := a.run(session)
	if err != nil {
		undo()
		return nil, err
	}
	ranOn, ranModel, ranEffort := textOf(doc.Value(recordProvider)), textOf(doc.Value(recordModel)), textOf(doc.Value(recordEffort))
	holder := parent.heldBy()
	// A continued subagent shares the provider cache scope of the subagents of the agent that continues it, as a spawned one does
	scope := transport.Sibling(a.cacheScope(ctx, parent))
	r.mu.Lock()
	r.child, r.client, r.provider, r.model, r.effort, r.holder = c, parent.shell(), cmp.Or(ranOn, got.GetProvider()), cmp.Or(ranModel,
		got.GetModel()), ranEffort, holder
	if scope != "" {
		r.scoped = scoping{session: session, scope: scope}
	}
	r.mu.Unlock()
	c.r = r
	if kept := doc.Value(recordEndpoint); jsonx.Truthy(kept) && !jsonx.Equal(kept, c.endpoint()) {
		undo()
		return nil, &refusedChild{reason: fmt.Sprintf("Subagent '%s' cannot be continued because the provider or address it ran on changed "+
			"since it stopped. Spawn a new task instead.", record.ID)}
	}
	settings := a.settings(r)
	a.stir()
	c.model = cmp.Or(r.model, p.fixedModel(parent, a))
	if a.terminal != nil {
		a.terminal.Alias(settings, session, parent.sessionID(), cmp.Or(directory, workspace))
	}
	a.approvals.Restore(session, a.approvals.Yolo(parent.sessionID()))
	c.prompt = a.childPrompt(ctx, settings, textOf(doc.Value(recordContext)), workspace, role, maxDepth, depth,
		!p.viaProfile && !b.cfg.GetBool(agentconfig.IgnoreRules))
	spec := jsonx.NewObject()
	for _, key := range []string{recordGoal, recordContext, recordToolsets, recordRoute, recordWorkspace} {
		spec.Set(key, doc.Value(key))
	}
	origin := originContinue
	if b.auto {
		origin = originAuto
	}
	c.durable = &durable{profile: record.Profile, id: record.ID, origin: origin, claimed: record.State, spec: spec}
	a.tree.add(c)
	// Guidance the user sent the reply running that its agent has not read yet reaches the continued subagent at its first step too
	c.inherit()
	c.publish(c.event("spawn_requested"))
	a.hooks.Fire(ctx, b.cfg, hooks.SubagentStarted{Parent: hooks.Optional(parent.sessionID()), ParentTurn: hooks.TurnOf(ctx).ID,
		ParentAgent: hooks.Optional(parentID), ChildSession: hooks.Optional(session), ChildAgent: record.ID, Role: role, Goal: c.goal,
		DataUse: hooks.TurnOf(ctx).DataUse})
	return c, nil
}

// spec returns what a continue rebuilds the subagent from: its original goal, context and toolsets, the routing request of its task, empty
// for the default route and null for a route its caller gave, which only that caller can give again, and the workspace its prompt names
func (c *child) spec(b *batch) *jsonx.Object {
	spec := jsonx.NewObject()
	t := &task{}
	if c.index >= 0 && c.index < len(b.tasks) {
		t = b.tasks[c.index]
	}
	spec.Set(recordGoal, t.goal)
	spec.Set(recordContext, nullable(t.context))
	spec.Set(recordToolsets, nilIfEmpty(t.toolsets))
	var request any
	if !b.routed {
		kept := jsonx.NewObject()
		for _, key := range slices.Sorted(maps.Keys(t.raw)) {
			if !slices.Contains(unrouted, key) {
				kept.Set(key, plain(t.raw[key]))
			}
		}
		request = kept
	}
	spec.Set(recordRoute, request)
	var workspace any
	if b.call != nil && b.call.Env != nil {
		workspace = nullable(c.a.workspace(b.parent, b.cfg, b.call.Env.Cwd))
	}
	spec.Set(recordWorkspace, workspace)
	return spec
}

// ran returns what the subagent runs on, kept in its record for its rebuild: the provider, model and effort of its run
func (c *child) ran() *jsonx.Object {
	if c.r == nil {
		return jsonx.NewObject(recordProvider, nil, recordModel, nullable(c.model), recordEffort, nil)
	}
	c.r.mu.Lock()
	defer c.r.mu.Unlock()
	return jsonx.NewObject(recordProvider, nullable(c.r.provider), recordModel, nullable(cmp.Or(c.r.model, c.model)), recordEffort,
		nullable(c.r.effort))
}

// endpoint returns the provider the subagent runs on and the SHA-256 of the exact address of its route, which a continue compares to refuse
// a subagent whose route moved. The address itself is never stored, as it may carry a key. A route a backend runs its own way is the route
// of its placement, and any other the route of its session's next call. Null when the route can't be told
func (c *child) endpoint() any {
	var route provider.Route
	if c.place != nil && c.place.fixed != nil {
		route = *c.place.fixed
	} else if c.r == nil {
		return nil
	} else if _, current, err := c.a.current(c.r); err == nil {
		route = current
	} else {
		return nil
	}
	var address any
	if route.BaseURL != "" {
		sum := sha256.Sum256([]byte(route.BaseURL))
		address = hex.EncodeToString(sum[:])
	}
	return []any{route.Provider, address}
}

// owners returns the sessions that own the subagent's record, whose agents may continue it: the session that delegated to it and every
// session above that one in the spawn tree
func (c *child) owners() []string {
	var out []string
	r := c.parent
	for range treeHops {
		if r == nil {
			break
		}
		if session := r.sessionID(); session != "" && !slices.Contains(out, session) {
			out = append(out, session)
		}
		if r.child == nil {
			break
		}
		r = r.child.parent
	}
	return out
}

// cwd returns the folder the subagent's commands last ended in, resolved, empty while it has none
func (c *child) cwd() string {
	if c.a.terminal == nil || c.r == nil {
		return ""
	}
	folder := c.a.terminal.Folder(c.a.settings(c.r), c.session())
	if folder == "" {
		return ""
	}
	return fsx.Resolved(folder)
}

// documentOf returns a copy of the record's document to write, an empty one for no record
func documentOf(record *authority.Subagent) *jsonx.Object {
	if record == nil || record.Document == nil {
		return jsonx.NewObject()
	}
	return record.Document.Clone()
}

// field returns the value at key in the record's document, nil for no record
func field(record *authority.Subagent, key string) any {
	if record == nil {
		return nil
	}
	return record.Document.Value(key)
}

// reportOf returns the worktree report of an entry as the record keeps it, nil for none
func reportOf(report *worktreeReport) *jsonx.Object {
	if report == nil {
		return nil
	}
	data, err := json.Marshal(report)
	if err != nil {
		return nil
	}
	decoded, err := jsonx.Decode(data)
	if err != nil {
		return nil
	}
	object, _ := decoded.(*jsonx.Object)
	return object
}

// plain returns a value of a task as the record keeps it, as JSON reads it back
func plain(v any) any {
	data, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	decoded, err := jsonx.Decode(data)
	if err != nil {
		return nil
	}
	return decoded
}

// textOf returns a text value of a record, empty for any other value
func textOf(v any) string {
	text, _ := v.(string)
	return text
}

// nullable returns the text, or null for an empty one
func nullable(text string) any {
	if text == "" {
		return nil
	}
	return text
}

// nilIfNone returns the object, or null for none
func nilIfNone(object *jsonx.Object) any {
	if object == nil {
		return nil
	}
	return object
}

// nilIfEmpty returns the list as the record keeps it, or null for an empty one
func nilIfEmpty(list []string) any {
	if len(list) == 0 {
		return nil
	}
	return listOf(list)
}

// listOf returns the strings as a list of a record
func listOf(list []string) []any {
	out := make([]any, len(list))
	for i, item := range list {
		out[i] = item
	}
	return out
}
