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

	delegationconfig "github.com/lotekrelay/icebath/v2/internal/delegation/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Durable subagent records (authority.Subagents) store state for delegate_task(action='continue') across restarts and pin active worktrees.

// Resume modes recorded on stopped subagents.
const (
	// Retry after failure backoff or reset time.
	resumeAt = "AUTO_AT"
	// Resume automatically on next startup after shutdown or crash.
	resumeOnBoot = "AUTO_ON_BOOT"
	// Require explicit continuation after fixing the underlying error.
	resumeOnFix = "ON_FIX"
	// Repair oversized session before continuing.
	resumeRepair = "REPAIR_THEN_CONTINUE"
	// Require user intervention after content policy refusal.
	resumeHandoff = "HANDOFF"
)

// resumeMode returns the default resume mode and retry delay for a failure reason, and reports false when the reason is unlisted.
func resumeMode(reason string) (string, time.Duration, bool) {
	switch reason {
	case string(provider.ReasonRateLimit), string(provider.ReasonUpstreamRateLimit):
		return resumeAt, 15 * time.Minute, true
	case string(provider.ReasonTimeout), string(provider.ReasonOverloaded), string(provider.ReasonServerError), string(provider.ErrServer),
		string(provider.ErrNetwork):
		return resumeAt, 5 * time.Minute, true
	case fault.ReasonSessionBusy:
		return resumeAt, 30 * time.Second, true
	case string(provider.ReasonContentPolicy), string(provider.ErrContentFilter):
		return resumeHandoff, 0, true
	case string(provider.ReasonContextOverflow), string(provider.ReasonPayloadTooLarge), string(provider.ReasonImageTooLarge),
		string(provider.ReasonImageCorrupt), string(provider.ReasonThinkingSignature), string(provider.ReasonEncrypted):
		return resumeRepair, 0, true
	}
	return "", 0, false
}

// resumeAtResets lists failure reasons that retry at the provider's reset timestamp when available.
var resumeAtResets = []string{string(provider.ReasonBilling), string(provider.ReasonRateLimit), string(provider.ReasonUpstreamRateLimit),
	string(provider.ErrQuota)}

// Subagent record document keys beyond those defined in authority and worktrees.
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
	// Process key of the last run owner, preserved across claims.
	recordOwner = "run_owner"
)

// Origin values recording how a subagent run started.
const (
	originSpawn    = "spawn"
	originContinue = "continue"
	originAuto     = "auto"
)

// casTries bounds compare-and-swap retries on concurrent subagent record updates.
const casTries = 8

// handBackRetry is the delay before retrying a failed claim hand-back.
const handBackRetry = 30 * time.Second

// continueNote is appended to abandoned unit notices when subagents can be continued.
const continueNote = "Its subagents can be continued on their own conversation and worktree: delegate_task(action='continue', subagent_id=..., " +
	"message=...). Check the git state and the last tool before re-running side effects."

// unrouted lists task fields omitted when saving the subagent routing request.
var unrouted = []string{"goal", "context", "output_schema", "images", "toolsets", "group"}

// durable holds in-memory state for a subagent's persistent record across lifecycle writes.
type durable struct {
	profile, id string
	// Run origin and prior state before continue claim (empty for spawns or after hand-back).
	origin  string
	claimed authority.SubagentState
	// Original task spec used by delegate_task(action='continue').
	spec *jsonx.Object

	mu sync.Mutex
	// Last recorded cwd, initial repo main worktree, and per-repo baseline worktrees.
	cwd, startMain string
	baselines      *jsonx.Object
	// Pending start-record write (nil once flushed) and whether stop was recorded.
	pending func(ctx context.Context) bool
	stopped bool
	// True if an auto-resumed start failed to commit and must not run.
	unstarted bool
	// Auto-resume tracking fields: background unit, attempts, disable reason, and first stop time.
	unit      string
	attempts  int
	off       any
	firstStop any
	// Auto-resume promise status and terminal failure reason.
	promised bool
	gaveUp   string
}

// subagentLimits returns the profile's retention TTL and pinned-record cap.
func (a *Agent) subagentLimits(profile string) authority.SubagentLimits {
	cfg := a.config.In(profile)
	return authority.SubagentLimits{TTL: max(cfg.GetDuration(delegationconfig.ResumableTTL), 0), Max: max(cfg.GetInt(delegationconfig.MaxResumable), 0)}
}

// runChild executes a subagent and writes its start and stop durable records.
func (b *batch) runChild(ctx context.Context, c *child) *entry {
	c.recordStart(ctx, b)
	e := c.execute(ctx)
	// Record stop after the subagent releases its session.
	c.whenGone(func() { c.recordStop(e) })
	return e
}

// recordStart persists the subagent's start record, failing closed if an auto-resumed start cannot commit.
func (c *child) recordStart(ctx context.Context, b *batch) {
	a := c.a
	// The mark comes before any write, so Close also marks a start record that commits after a call that failed or was cut short.
	a.spawned.Store(true)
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
		log.Debug().Str("subagent", d.id).Err(err).Msg("Failed to read prior subagent record")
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
			off = "the parent continued it directly"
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
	// Build the start record document while holding d.mu over cwd and baselines.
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
		// Clear any previous auto-resume promise on the new run.
		record.Set(authority.AutoPromisedKey, false)
		record.Set(authority.AutoAttemptsKey, attempts)
		record.Set(authority.AutoOffKey, off)
		record.Set(recordFirstStop, firstStop)
		record.Set(recordEndpoint, endpoint)
		record.Set(authority.BaselinesKey, d.baselines.Clone())
		// Pin worktrees while running so sweeps never delete active trees before boot recovery.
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
				log.Warn().Str("subagent", d.id).Err(err).Msg("Failed to read resumed subagent record before writing start")
				break
			}
			got, err := subs.StartAutoResumedRun(ctx, d.profile, d.id, started(stored), stored, a.processKey(), time.Time{})
			if err != nil {
				log.Warn().Str("subagent", d.id).Err(err).Msg("Failed to record resumed subagent start, so the run is aborted")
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
		// Abort without running, clearing the claim on cancellation or returning it on write failure.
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
				log.Warn().Str("subagent", d.id).Err(err).Msg("Failed to read subagent record before writing start")
				return false
			}
			written, err := subs.PutSubagent(ctx, d.profile, d.id, started(stored), stored, nil, time.Time{})
			if err != nil {
				log.Warn().Str("subagent", d.id).Err(err).Msg("Failed to record subagent start, so it is tried again")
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

// flush commits any pending start record once and returns whether it is persisted (d.mu held).
func (d *durable) flush(ctx context.Context) bool {
	if d.unstarted {
		return false
	}
	if d.pending != nil && !d.stopped && d.pending(ctx) {
		d.pending = nil
	}
	return d.pending == nil
}

// note records initial worktrees for a repository on first entry (excluding startMain).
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

// checkpoint persists updated working directory and baseline worktrees if changed.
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
	// Defer cwd updates until the start record succeeds.
	if !d.flush(ctx) || !moved || d.stopped {
		return
	}
	store, err := c.a.store()
	if err != nil {
		return
	}
	if _, err := store.Subagents().CheckpointSubagent(ctx, d.profile, d.id, cwd, d.baselines.Clone(), time.Time{}); err != nil {
		log.Debug().Str("subagent", d.id).Err(err).Msg("Failed to checkpoint subagent working directory")
	}
}

// settle finalizes exit metadata, sets resume mode/auto-resume state, and returns whether worktrees must remain pinned.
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
	// Check stored stop cause so tree pinning matches recordStop.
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
		e.Error = strs.Full(cmp.Or(e.Error, e.Status)) + " " + gaveUpLine(d.id, reason)
	}
	return true
}

// recordStop writes the final outcome and pin paths, or returns the claim if start never flushed.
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
			log.Warn().Str("subagent", d.id).Err(err).Msg("Failed to read stopped subagent record")
			return
		}
		record := documentOf(stored)
		if session != "" {
			// Update session ID in case compaction rotated segments.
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
			log.Warn().Str("subagent", d.id).Err(err).Msg("Failed to record subagent outcome")
			return
		}
		if written {
			// Wake the auto-resume scheduler if a resume was promised.
			if d.promised {
				a.async.auto.rouse()
			}
			return
		}
	}
	log.Warn().Str("subagent", d.id).Msg("Subagent record changed concurrently, so the outcome write is skipped")
}

// handBackClaim restores a claimed record to its prior state when start failed (d.mu held).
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

// releaseUnstarted cleans up resources and returns any claimed record for an unstarted subagent.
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

// stopCause returns StopShutdown during agent shutdown, or stored otherwise.
func (a *Agent) stopCause(stored string) string {
	if a.ctx.Err() != nil {
		return authority.StopShutdown
	}
	return stored
}

// classify maps an exit entry and stop cause to subagent state, resume mode, and next retry time.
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
	// Retry at the provider's reset time when available.
	if e.FailureResetsAt != nil && slices.Contains(resumeAtResets, reason) {
		return authority.SubagentResumable, resumeAt, time.UnixMilli(int64(*e.FailureResetsAt * 1000))
	}
	mode, delay, ok := resumeMode(reason)
	if !ok {
		return authority.SubagentResumable, resumeOnFix, time.Time{}
	}
	var next time.Time
	if delay > 0 {
		next = time.Now().Add(delay)
	}
	return authority.SubagentResumable, mode, next
}

// stoppedWrite constructs the SubagentWrite for a stopped record and computes its pinned worktrees.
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
		// Count auto-resume deadline from the first stop across continuations.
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

// markShutdown flags all locally owned inflight subagent records as stopped by shutdown. A running record carries the key of the
// process that wrote it, which is unique to that process, and recordStart alone writes running records, so this runs only after a
// subagent of this process recorded its start and otherwise leaves the store unopened. The next process that reads the records of a
// process that exited recovers them (recoveredSubagents, reclaimRecord).
func (a *Agent) markShutdown(ctx context.Context) {
	if !a.spawned.Load() {
		return
	}
	store, err := a.store()
	if err != nil {
		return
	}
	marked, err := store.Subagents().MarkShutdown(context.WithoutCancel(ctx), a.processKey())
	switch {
	case err != nil:
		log.Warn().Err(err).Msg("Failed to mark running subagents as stopped by shutdown")
	case marked > 0:
		log.Info().Msgf("Marked %s as stopped by shutdown", strs.Count(marked, "running subagent"))
	}
}

// recoveredSubagent pairs a dead-process subagent row with its finalized recovery write.
type recoveredSubagent struct {
	stored *authority.Subagent
	write  authority.SubagentWrite
}

// recoveredSubagents builds recovery writes for inflight profile subagents after their owner processes exit.
func (a *Agent) recoveredSubagents(ctx context.Context, profile string) map[string]recoveredSubagent {
	store, err := a.store()
	if err != nil {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	rows, err := store.Subagents().InflightSubagents(ctx, profile)
	if err != nil {
		log.Warn().Str("profile", profile).Err(err).Msg("Failed to read inflight subagents for profile")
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

// subagentRecoveries converts recovered records into sorted authority.SubagentRecovery writes.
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

// continuableOf returns non-expired resumable subagent IDs for unit, ordered oldest first.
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
		log.Debug().Str("delegation", unit).Err(err).Msg("Failed to read continuable subagents for background delegation")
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

// abandonedEntry returns the exit entry and stop cause for an orphaned subagent record.
func abandonedEntry(row *authority.Subagent) (*entry, string) {
	if row.StopCause == authority.StopShutdown {
		return &entry{Status: "interrupted"}, row.StopCause
	}
	return &entry{Status: "unknown"}, row.StopCause
}

// ownerLive reports whether owner process key is currently running.
func (a *Agent) ownerLive(key string) bool {
	return key != "" && (key == a.processKey() || running.Live(a.config.Dir(), key))
}

// livePins collects active worktree pin paths for a running or claimed record.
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

// reclaimRecord finalizes an orphaned inflight record if its owner process exited.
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

// handBack returns a claimed record to its prior state, queueing retries if the store write fails.
func (a *Agent) handBack(profile, id string, state authority.SubagentState, promised *bool, owner string) {
	h := handBack{profile: profile, id: id, state: state, promised: promised, owner: owner}
	if a.handBackNow(h) {
		return
	}
	a.async.auto.owe(h)
}

// handBackNow attempts a single hand-back write and returns true on success.
func (a *Agent) handBackNow(h handBack) bool {
	store, err := a.store()
	if err != nil {
		return false
	}
	if err := store.Subagents().HandBackSubagent(context.WithoutCancel(a.ctx), h.profile, h.id, h.state, h.promised, h.owner); err != nil {
		log.Warn().Str("subagent", h.id).Err(err).Msg("Failed to hand back claimed subagent record, so it is tried again")
		return false
	}
	return true
}

// notContinuable returns the error message for an unknown or unowned subagent ID.
func notContinuable(id string) string {
	return fmt.Sprintf("No finished subagent '%s' in this conversation's spawn tree can be continued (unknown id, not yours, or no longer "+
		"retained). Spawn a new task instead.", id)
}

// notContinued formats a pre-dispatch continuation failure message.
func notContinued(id string, err error) string {
	return fmt.Sprintf("Could not continue subagent '%s': %v", id, err)
}

// continueSubagent handles delegate_task(action='continue'), claiming and dispatching a finished subagent.
func (a *Agent) continueSubagent(ctx context.Context, parent *run, call *tools.Call, how delegating) string {
	id, message := strings.TrimSpace(argText(call.Args, "subagent_id")), strings.TrimSpace(argText(call.Args, "message"))
	if id == "" || message == "" {
		return errorResult("action='continue' requires subagent_id (a finished child subagent) and a non-empty 'message' (its next instruction).")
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
		// Claim held by the scheduler (handBack restores auto-resume promise on failure).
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

// claimRecord atomically claims a finished owned subagent record for continuation.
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
			return nil, fmt.Sprintf("Subagent '%s' is still running or being continued. Try again shortly, and if this persists, "+
				"spawn a new task.", id)
		}
		return nil, ""
	}
	claimed, err := subs.ClaimSubagent(ctx, profile, id, record.State, a.processKey(), time.Time{})
	if err != nil || !claimed {
		return nil, fmt.Sprintf("Subagent '%s' is already being continued.", id)
	}
	return record, ""
}

// resumeSubagent rebuilds and dispatches a continued subagent on its latest session segment.
func (a *Agent) resumeSubagent(ctx context.Context, parent *run, call *tools.Call, how delegating, record *authority.Subagent,
	message string) (string, string) {
	doc := record.Document
	id := record.ID
	// Rebuild route before validating placement and dispatching.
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
	// Follow compaction lineage to the newest session segment.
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
		auto: how.auto, restored: how.restored, author: call.Env.Author}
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
			// Proceed even if confirmation read fails, since start record also checks parent stop state.
			log.Warn().Str("subagent", id).Err(err).Msg("Failed to confirm resumed subagent start before dispatch")
		}
		if cancelled != "" {
			// Parent claimed the record, so release without returning it.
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

// resumeChild initializes a child run on its saved session, working directory, and worktree.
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
	// Restore last working directory and worktree if they still exist.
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
			Msg("Failed to open worker stream for continued subagent, so it is bound to the process lifetime")
		return nil, err
	}
	c.stream = stream
	// Mark as subagent before creating run so idle cleanup does not evict it.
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
	// Share the parent's sibling cache scope.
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
	// Subagents dynamically inherit their parent session's approval mode, including mid-run changes.
	a.approvals.Inherit(session, parent.sessionID())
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
	// Propagate pending parent steers to the continued subagent.
	c.inherit()
	c.publish(c.event("spawn_requested"))
	a.hooks.Fire(ctx, b.cfg, hooks.SubagentStarted{Parent: hooks.Optional(parent.sessionID()), ParentTurn: hooks.TurnOf(ctx).ID,
		ParentAgent: hooks.Optional(parentID), ChildSession: hooks.Optional(session), ChildAgent: record.ID, Role: role, Goal: c.goal,
		Index: c.index, Count: c.count, Delegation: c.delegation, DataUse: hooks.TurnOf(ctx).DataUse})
	return c, nil
}

// spec builds the persistent task and routing spec saved in the subagent record.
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

// ran captures the subagent's active provider, model, and effort.
func (c *child) ran() *jsonx.Object {
	if c.r == nil {
		return jsonx.NewObject(recordProvider, nil, recordModel, nullable(c.model), recordEffort, nil)
	}
	c.r.mu.Lock()
	defer c.r.mu.Unlock()
	return jsonx.NewObject(recordProvider, nullable(c.r.provider), recordModel, nullable(cmp.Or(c.r.model, c.model)), recordEffort,
		nullable(c.r.effort))
}

// endpoint returns the provider and hashed base URL for verifying route stability across continuations.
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

// owners returns the session IDs in c's ancestry that may continue it.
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

// cwd returns the resolved working directory for c's terminal session, or empty.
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

// documentOf returns a mutable copy of record's JSON document.
func documentOf(record *authority.Subagent) *jsonx.Object {
	if record == nil || record.Document == nil {
		return jsonx.NewObject()
	}
	return record.Document.Clone()
}

// field returns record's document field at key, or nil.
func field(record *authority.Subagent, key string) any {
	if record == nil {
		return nil
	}
	return record.Document.Value(key)
}

// reportOf marshals a worktreeReport into a jsonx.Object, or nil.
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

// plain normalizes a value via JSON round-trip for record storage.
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

// textOf returns a string value from a record, or empty.
func textOf(v any) string {
	text, _ := v.(string)
	return text
}

// nullable returns text, or nil if empty.
func nullable(text string) any {
	if text == "" {
		return nil
	}
	return text
}

// nilIfNone returns object, or nil if nil.
func nilIfNone(object *jsonx.Object) any {
	if object == nil {
		return nil
	}
	return object
}

// nilIfEmpty returns list as a slice, or nil if empty.
func nilIfEmpty(list []string) any {
	if len(list) == 0 {
		return nil
	}
	return listOf(list)
}

// listOf converts a string slice to []any for record storage.
func listOf(list []string) []any {
	out := make([]any, len(list))
	for i, item := range list {
		out[i] = item
	}
	return out
}
