package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	delegationconfig "github.com/lotekrelay/icebath/v2/internal/delegation/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/memlock"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Automatic subagent resumption retries interrupted or rate-limited subagents when delegation.auto_resume is enabled,
// bounded by authority.AutoResumeMax attempts, concurrency limits, and per-endpoint staggering.

const (
	// autoFirst is the initial post-recovery scan delay, and autoStagger spaces retries and per-endpoint resumptions.
	autoFirst   = 5 * time.Second
	autoStagger = 15 * time.Second
	// autoRouteTries bounds re-reads when building a give-up completion concurrently with route updates.
	autoRouteTries = 8
	// autoNoteLimit caps the length of refusal notes stored on subagent records.
	autoNoteLimit = 500
)

// Scheduler status strings, refusal reasons, and persisted record notes.
const (
	standInFailed  = "Not continued: the scheduler could not build the parent's stand-in"
	autoTurnedOff  = "gave up: automatic resume was turned off (delegation.auto_resume: false)"
	autoExpired    = "gave up: its record expired (delegation.resumable_ttl_hours) before it could resume"
	autoUnwritten  = "Not continued: its run record could not be written"
	autoUndetached = "Not continued: this session cannot receive a detached result."
	autoNoRoute    = "no background completion route (a nested or joined child)"
	supersededNote = "its parent conversation was stopped or closed"
	dismissedNote  = "dismissed by its parent"
	waitingStatus  = "waiting_to_resume"
)

// transientRefusals lists refusal substrings that do not consume an auto-resume attempt.
var transientRefusals = []string{"still running", "being continued", "still stopping", "paused", "capacity", authority.AutoResumeCancelled,
	standInFailed}

// autoScheduler manages automatic subagent resume scheduling, pending hand-backs, and retry backoff.
type autoScheduler struct {
	mu memlock.Lock
	// True when this process runs the scheduler and may promise auto-resumes.
	serving, started bool
	wake             chan struct{}
	// Set when a pass defers a due resume for concurrency capacity or a paused spawn tree.
	held bool
	// Queued hand-backs pending retry and next scheduled retry time.
	handBacks  []handBack
	handBackAt time.Time
	// Next allowed retry timestamp per [profile, subagentID] after a refused continue.
	retry map[[2]string]time.Time
	// Next due resume timestamp across all profiles (zero if none).
	next time.Time
}

// handBack stores an unstarted claim to revert to resumable state.
type handBack struct {
	profile, id string
	state       authority.SubagentState
	promised    *bool
	owner       string
}

// wakes returns the scheduler wake channel, creating it lazily. Requires s.mu.
func (s *autoScheduler) wakes() chan struct{} {
	if s.wake == nil {
		s.wake = make(chan struct{}, 1)
	}
	return s.wake
}

// serve enables the auto-resume scheduler for this process.
func (s *autoScheduler) serve() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.serving = true
}

// serves reports whether this process runs the auto-resume scheduler.
func (s *autoScheduler) serves() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.serving
}

// rouse signals the scheduler to run an immediate pass.
func (s *autoScheduler) rouse() {
	s.mu.Lock()
	wake := s.wakes()
	s.mu.Unlock()
	select {
	case wake <- struct{}{}:
	default:
	}
}

// hold records that a pass deferred a resume due to capacity or a paused tree.
func (s *autoScheduler) hold() {
	s.mu.Lock()
	s.held = true
	s.mu.Unlock()
}

// freed wakes the scheduler if a previous pass deferred work for capacity or pause.
func (s *autoScheduler) freed() {
	s.mu.Lock()
	held := s.held
	s.mu.Unlock()
	if held {
		s.rouse()
	}
}

// owe queues a failed hand-back for retry and wakes the scheduler.
func (s *autoScheduler) owe(h handBack) {
	s.mu.Lock()
	s.handBacks = append(s.handBacks, h)
	if s.handBackAt.IsZero() {
		s.handBackAt = time.Now().Add(handBackRetry)
	}
	s.mu.Unlock()
	s.rouse()
}

// takeHandBacks drains and returns queued hand-backs.
func (s *autoScheduler) takeHandBacks() []handBack {
	s.mu.Lock()
	defer s.mu.Unlock()
	queued := s.handBacks
	s.handBacks, s.handBackAt = nil, time.Time{}
	return queued
}

// requeue restores failed hand-backs for retry after handBackRetry.
func (s *autoScheduler) requeue(failed []handBack) {
	if len(failed) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handBacks = append(s.handBacks, failed...)
	s.handBackAt = time.Now().Add(handBackRetry)
}

// retryAt records a backoff timestamp for a refused subagent resume.
func (s *autoScheduler) retryAt(profile, id string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retry == nil {
		s.retry = map[[2]string]time.Time{}
	}
	s.retry[[2]string{profile, id}] = at
}

// retryAfter returns the backoff timestamp if still in the future, clearing expired entries.
func (s *autoScheduler) retryAfter(profile, id string, now time.Time) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := [2]string{profile, id}
	at, ok := s.retry[key]
	if !ok {
		return time.Time{}, false
	}
	if !now.Before(at) {
		delete(s.retry, key)
		return time.Time{}, false
	}
	return at, true
}

// planned records the next due resume timestamp found by a scheduler pass.
func (s *autoScheduler) planned(next time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next = next
}

// begin resets deferred-work state and prunes expired retry backoffs at the start of a pass.
func (s *autoScheduler) begin() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held = false
	now := time.Now()
	maps.DeleteFunc(s.retry, func(_ [2]string, at time.Time) bool { return !now.Before(at) })
}

// due returns the earliest pending resume or hand-back retry timestamp.
func (s *autoScheduler) due() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.next
	if len(s.handBacks) > 0 {
		next = earliest(next, s.handBackAt)
	}
	return next
}

// earliest returns the earlier non-zero timestamp.
func earliest(x, y time.Time) time.Time {
	switch {
	case x.IsZero():
		return y
	case y.IsZero() || x.Before(y):
		return x
	}
	return y
}

// autoResume starts the background scheduler loop once after boot recovery.
func (g *delegations) autoResume() {
	s := &g.auto
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return
	}
	s.started = true
	wake := s.wakes()
	s.mu.Unlock()
	if g.a.aside(func() { g.schedule(wake) }) {
		return
	}
	s.mu.Lock()
	s.started = false
	s.mu.Unlock()
}

// schedule runs the scheduler loop until agent shutdown.
func (g *delegations) schedule(wake <-chan struct{}) {
	a := g.a
	s := &g.auto
	defer func() {
		s.mu.Lock()
		s.started = false
		s.mu.Unlock()
	}()
	stop := a.config.Follow(s.rouse)
	defer stop()
	timer := time.NewTimer(autoFirst)
	defer timer.Stop()
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-timer.C:
		case <-wake:
		}
		g.retryHandBacks()
		a.tickAutoResume(a.ctx)
		timer.Stop()
		if next := s.due(); !next.IsZero() {
			timer.Reset(max(time.Until(next), 0))
		}
	}
}

// retryHandBacks retries each queued hand-back and re-queues any failures.
func (g *delegations) retryHandBacks() {
	var failed []handBack
	for _, h := range g.auto.takeHandBacks() {
		if !g.a.handBackNow(h) {
			failed = append(failed, h)
		}
	}
	g.auto.requeue(failed)
}

// autoResumeOn reports whether automatic subagent resumption is enabled for cfg.
func (a *Agent) autoResumeOn(cfg *config.Config) bool {
	return cfg.GetBool(delegationconfig.AutoResume)
}

// resumeDeadline returns the auto-resume deadline duration for cfg, clamped to >= 0.
func (a *Agent) resumeDeadline(cfg *config.Config) time.Duration {
	return max(cfg.GetDuration(delegationconfig.AutoResumeDeadline), 0)
}

// giveUpReason returns why the scheduler should stop retrying doc, or empty if still eligible.
func (a *Agent) giveUpReason(cfg *config.Config, doc *jsonx.Object, now, at time.Time) string {
	if attemptsOf(doc) >= authority.AutoResumeMax {
		return fmt.Sprintf("gave up after %d automatic attempts (last stop: %s)", authority.AutoResumeMax, lastStop(doc))
	}
	if now.IsZero() {
		now = time.Now()
	}
	deadline := a.resumeDeadline(cfg)
	ends := firstStopped(doc, now).Add(deadline)
	passed := now.After(ends)
	if !passed && (at.IsZero() || !at.After(ends)) {
		return ""
	}
	how := "passed"
	if !passed {
		how = "falls before the limit resets"
	}
	return fmt.Sprintf("gave up: the automatic-resume deadline (%s minutes after its first stop, %s) %s", minutesOf(deadline), clockOf(ends), how)
}

// promise computes the auto-resume promise metadata for a stopped subagent, or nil if ineligible.
func (a *Agent) promise(cfg *config.Config, doc *jsonx.Object) *autoPromise {
	if !a.autoResumeOn(cfg) || !a.async.auto.serves() {
		return nil
	}
	p := &autoPromise{}
	var at time.Time
	switch textOf(doc.Value(recordMode)) {
	case resumeAt:
		next, ok := jsonx.Float(doc.Value(recordNext))
		if !ok {
			return nil
		}
		p.At, at = &next, secondsAt(next)
	case resumeOnBoot:
		p.OnBoot = true
	default:
		return nil
	}
	now := time.Now()
	if a.giveUpReason(cfg, doc, now, at) != "" {
		return nil
	}
	p.Attempt = attemptsOf(doc) + 1
	p.GivesUpAt = unixSeconds(firstStopped(doc, now).Add(a.resumeDeadline(cfg)))
	return p
}

// gaveUp returns the give-up reason if a previously promised subagent can no longer auto-resume.
func (a *Agent) gaveUp(cfg *config.Config, doc *jsonx.Object) string {
	mode := textOf(doc.Value(recordMode))
	if !a.autoResumeOn(cfg) || !a.async.auto.serves() || mode != resumeAt && mode != resumeOnBoot {
		return ""
	}
	var at time.Time
	if mode == resumeAt {
		if next, ok := jsonx.Float(doc.Value(recordNext)); ok {
			at = secondsAt(next)
		}
	}
	return a.giveUpReason(cfg, doc, time.Now(), at)
}

// waitingText formats the human-readable auto-resume status string.
func waitingText(p *autoPromise) string {
	when := "once icebath is back up"
	if p.At != nil && *p.At != 0 {
		when = "at " + clockOf(secondsAt(*p.At))
	}
	out := fmt.Sprintf("waiting to resume %s (attempt %d of %d)", when, cmp.Or(p.Attempt, 1), authority.AutoResumeMax)
	if p.GivesUpAt != 0 {
		out += ", gives up at " + clockOf(secondsAt(p.GivesUpAt))
	}
	return out
}

// noticeLine formats the parent notice for a subagent scheduled to auto-resume.
func noticeLine(id string, p *autoPromise) string {
	return fmt.Sprintf("Subagent %s is %s, on its own conversation and worktree. Do not re-dispatch it: its result, or one failure if it "+
		"gives up, will arrive here. To cancel it, call delegate_task(action='stop', subagent_id='%s').", id, waitingText(p), id)
}

// gaveUpLine formats the subagent result line when auto-resume stops retrying.
func gaveUpLine(id, reason string) string {
	return fmt.Sprintf("Automatic resume of subagent %s %s. It is still continuable by hand: delegate_task(action='continue', "+
		"subagent_id='%s', message=...), or re-dispatch the task.", id, reason, id)
}

// resumeMessage builds the continuation prompt for a subagent resumed automatically.
func resumeMessage(doc *jsonx.Object, cause string) string {
	stopped := "a process crash (outcome unknown)"
	switch {
	case textOf(doc.Value(recordMode)) == resumeAt:
		stopped = "a provider limit (" + cmp.Or(textOf(doc.Value(recordFailure)), "rate_limit") + ")"
	case cause == authority.StopShutdown:
		stopped = "an icebath restart"
	}
	return "Your run was stopped by " + stopped + ". Continue where you left off. Check git status and what your last tool call changed " +
		"before re-running anything with side effects. If your last tool call has no recorded result and you cannot establish whether it " +
		"ran, do not repeat it: finish with a result that starts with \"BLOCKED:\" and names that tool call."
}

// bootNotice builds the parent notification for subagents promised auto-resume during boot recovery.
func (a *Agent) bootNotice(cfg *config.Config, ids []string, recovered map[string]recoveredSubagent) (string, []string) {
	var lines, promised, spent []string
	for _, id := range ids {
		r, ok := recovered[id]
		if !ok {
			continue
		}
		doc := r.write.Document
		if !jsonx.Truthy(doc.Value(authority.UnitKey)) || jsonx.Truthy(doc.Value(authority.AutoOffKey)) {
			continue
		}
		candidate := doc.Clone()
		candidate.Set(recordMode, resumeOnBoot)
		if p := a.promise(cfg, candidate); p != nil {
			promised = append(promised, id)
			lines = append(lines, noticeLine(id, p))
		} else if a.gaveUp(cfg, candidate) != "" {
			spent = append(spent, id)
		}
	}
	notice := ""
	if len(lines) > 0 {
		notice = " " + strings.Join(lines, " ")
	}
	return notice, append(promised, spent...)
}

// waitingChild represents a subagent awaiting scheduled auto-resume for list and Subagents responses.
type waitingChild struct {
	id string
	// Goal and model from the persisted record.
	goal, model any
	promise     *autoPromise
	attempts    int
	note        string
}

// waitingChildren returns active subagents in session's spawn tree awaiting auto-resume, oldest first.
func (a *Agent) waitingChildren(ctx context.Context, profile, session string, lineage func() []string) []waitingChild {
	cfg := a.config.In(profile)
	if !a.autoResumeOn(cfg) {
		return nil
	}
	store, err := a.store()
	if err != nil {
		return nil
	}
	rows, err := store.Subagents().WaitingSubagents(ctx, profile, time.Time{})
	if err != nil {
		log.Debug().Str("profile", profile).Err(err).Msg("Could not read subagents waiting to resume")
		return nil
	}
	now := time.Now()
	var out []waitingChild
	for _, row := range rows {
		doc := row.Document
		if jsonx.Truthy(doc.Value(authority.AutoOffKey)) || a.giveUpReason(cfg, doc, now, time.Time{}) != "" {
			continue
		}
		if !ownsRecord(doc, session, lineage) {
			continue
		}
		attempts := attemptsOf(doc)
		p := &autoPromise{Attempt: attempts + 1, GivesUpAt: unixSeconds(firstStopped(doc, now).Add(a.resumeDeadline(cfg)))}
		if textOf(doc.Value(recordMode)) == resumeAt {
			if next, ok := jsonx.Float(doc.Value(recordNext)); ok {
				p.At = &next
			}
		}
		out = append(out, waitingChild{id: row.ID, goal: doc.Value(recordGoal), model: doc.Value(recordModel), promise: p, attempts: attempts,
			note: waitingText(p)})
	}
	return out
}

// waitingEntries formats waiting subagents as action='list' result maps.
func (a *Agent) waitingEntries(ctx context.Context, profile, session string, lineage func() []string) []map[string]any {
	var out []map[string]any
	for _, w := range a.waitingChildren(ctx, profile, session, lineage) {
		var next any
		if w.promise.At != nil {
			next = *w.promise.At
		}
		out = append(out, map[string]any{"subagent_id": w.id, "goal": w.goal, "model": w.model, "status": waitingStatus,
			"next_attempt_at": next, "auto_attempts": w.attempts, "note": w.note})
	}
	return out
}

// waiting converts w into a protobuf WaitingSubagent message.
func (w waitingChild) waiting() *agentv1.WaitingSubagent {
	out := &agentv1.WaitingSubagent{Id: w.id, Goal: textOf(w.goal), Model: textOf(w.model), Attempts: int32(w.attempts), Note: w.note}
	if w.promise.At != nil && *w.promise.At != 0 {
		out.NextAttempt = timestamppb.New(secondsAt(*w.promise.At))
	}
	if w.promise.GivesUpAt != 0 {
		out.GivesUp = timestamppb.New(secondsAt(w.promise.GivesUpAt))
	}
	return out
}

// refuseWaiting rejects duplicate spawn tasks matching a subagent goal already awaiting auto-resume.
func (a *Agent) refuseWaiting(ctx context.Context, parent *run, cfg *config.Config, tasks []*task, places []*placement) {
	session := parent.sessionID()
	waiting := map[string]waitingChild{}
	for _, w := range a.waitingChildren(ctx, cfg.Profile(), session, a.ancestry(ctx, session)) {
		waiting[jsonx.PyStrip(textOf(w.goal))] = w
	}
	delete(waiting, "")
	if len(waiting) == 0 {
		return
	}
	for i, t := range tasks {
		hit, ok := waiting[jsonx.PyStrip(t.goal)]
		if !ok || i >= len(places) || places[i].refusal != "" {
			continue
		}
		places[i].refusal = fmt.Sprintf("Not dispatched: subagent %s already has this exact goal and is %s. Either wait for it (its result, or "+
			"one failure if it gives up, arrives on its own), or call delegate_task(action='stop', subagent_id='%s') first and then re-dispatch.",
			hit.id, hit.note, hit.id)
	}
}

// waitingOnResume reports whether e represents a subagent awaiting auto-resume rather than a final outcome.
func waitingOnResume(e *entry) bool {
	return e.AutoResume != nil || e.WaitingToResume || e.UnstartedAuto
}

// supersedeFor cancels pending auto-resumes for subagents owned by a stopped, reset, or deleted conversation.
func (a *Agent) supersedeFor(ctx context.Context, session string) int {
	store, err := a.store()
	if err != nil || session == "" {
		return 0
	}
	ctx = context.WithoutCancel(ctx)
	profiles, key, parents := a.config.Profiles(), "", []string{session}
	if got, err := store.Get(ctx, session); err == nil {
		profiles = []string{cmp.Or(got.GetProfile(), a.config.Profile())}
		key = got.GetPeer().GetSessionKey()
		for _, held := range a.lineage(ctx, session) {
			if held != "" && !slices.Contains(parents, held) {
				parents = append(parents, held)
			}
		}
	}
	changed := 0
	for _, profile := range profiles {
		promisedOnly := !a.autoResumeOn(a.config.In(profile))
		for i, parent := range parents {
			scope := authority.SupersedeScope{Parent: parent}
			if i == 0 {
				scope.SessionKey = key
			}
			n, err := store.Subagents().SupersedeSubagents(ctx, profile, supersededNote, scope, promisedOnly)
			if err != nil {
				log.Warn().Str("session", parent).Err(err).Msg("Could not cancel waiting subagents for stopped conversation")
				continue
			}
			changed += n
		}
	}
	if changed > 0 {
		log.Info().Str("session", session).Msgf("Cancelled automatic resume for %s", strs.Count(changed, "subagent"))
	}
	return changed
}

// dismiss cancels a non-running subagent owned by session via CAS, handling both waiting and manually claimed records.
func (a *Agent) dismiss(ctx context.Context, profile, session string, lineage func() []string, id string) authority.Dismissal {
	store, err := a.store()
	if err != nil {
		return ""
	}
	subs := store.Subagents()
	cfg := a.config.In(profile)
	for range casTries {
		stored, err := subs.Subagent(ctx, profile, id)
		if err != nil || stored == nil || !a.dismissable(cfg, stored, session, lineage) {
			return ""
		}
		done, err := subs.DismissSubagent(ctx, profile, stored, dismissedNote, time.Time{})
		if err != nil {
			log.Warn().Str("subagent", id).Err(err).Msg("Could not dismiss waiting subagent")
			return ""
		}
		if done != "" {
			return done
		}
		again, err := subs.Subagent(ctx, profile, id)
		if err != nil || again.Equal(stored) {
			return ""
		}
	}
	return ""
}

// dismissable reports whether session owns stored and may dismiss it.
func (a *Agent) dismissable(cfg *config.Config, stored *authority.Subagent, session string, lineage func() []string) bool {
	doc := stored.Document
	claimed := stored.State == authority.SubagentClaimed
	owedExpired := stored.State == authority.SubagentExpired && !jsonx.Truthy(doc.Value(authority.AutoGaveUpKey))
	manual := claimed && stored.Claim() == ""
	waiting := stored.State == authority.SubagentResumable || stored.State == authority.SubagentSuperseded || owedExpired ||
		claimed && stored.Claim() != ""
	if !manual && !(waiting && (jsonx.Truthy(doc.Value(authority.AutoPromisedKey)) || a.autoResumeOn(cfg))) {
		return false
	}
	return ownsRecord(doc, session, lineage)
}

// takeClaim returns the unstarted auto-resume claim owned by this process for hand-back, or nil if cancelled.
func (a *Agent) takeClaim(ctx context.Context, profile, id string) *authority.Subagent {
	store, err := a.store()
	if err != nil {
		return nil
	}
	row, err := store.Subagents().Subagent(ctx, profile, id)
	if err != nil || !row.UnstartedAutoClaim() || row.Owner != a.processKey() {
		return nil
	}
	taken := *row
	taken.State = authority.SubagentResumable
	return &taken
}

// claimAuto atomically claims an auto-resume record if still eligible and increments its attempt counter.
func (a *Agent) claimAuto(ctx context.Context, profile, id string, attempts int, parent string) (authority.AutoResumeClaim, error) {
	store, err := a.store()
	if err != nil {
		return authority.AutoResumeClaim{}, err
	}
	return store.Subagents().ClaimAutoResume(ctx, profile, id, attempts, parent, a.processKey(), time.Time{})
}

// settleRefusal settles a refused auto-continue, refunding attempts for transient or cancelled refusals.
func (a *Agent) settleRefusal(ctx context.Context, profile, id string, attempts int, refusal string) {
	store, err := a.store()
	if err != nil {
		return
	}
	note := []rune("automatic continue refused: " + refusal)
	if len(note) > autoNoteLimit {
		note = note[:autoNoteLimit]
	}
	kind := authority.AutoRefusalPermanent
	switch {
	case strings.HasPrefix(refusal, authority.AutoResumeCancelled):
		kind = authority.AutoRefusalCancelled
	case slices.ContainsFunc(transientRefusals, func(word string) bool { return strings.Contains(refusal, word) }):
		kind = authority.AutoRefusalTransient
	case a.ctx.Err() != nil:
		// Shutdown interrupts do not count against the subagent so the next process can retry.
		kind = authority.AutoRefusalTransient
	}
	// Persist settlement even during shutdown since the attempt was already spent.
	if err := store.Subagents().SettleAutoRefusal(context.WithoutCancel(ctx), profile, id, kind, attempts, string(note), a.processKey()); err != nil {
		log.Warn().Str("subagent", id).Err(err).Msg("Could not settle refused automatic continue")
	}
}

// tickAutoResume runs one scheduler pass across all configured profiles and returns resumed subagent IDs.
func (a *Agent) tickAutoResume(ctx context.Context) []string {
	a.async.auto.begin()
	var resumed []string
	var next time.Time
	for _, profile := range a.config.Profiles() {
		got, due := a.tickGuarded(ctx, profile)
		resumed = append(resumed, got...)
		next = earliest(next, due)
	}
	a.async.auto.planned(next)
	return resumed
}

// tickGuarded runs one profile's pass so that a panic in it is logged and retried shortly instead of ending the scheduler or
// skipping the other profiles.
func (a *Agent) tickGuarded(ctx context.Context, profile string) (resumed []string, next time.Time) {
	defer func() {
		if p := recover(); p != nil {
			log.Error().Str("profile", profile).Str("error", fmt.Sprint(p)).Msg("Subagent auto-resume pass failed for the profile, retrying shortly")
			resumed, next = nil, time.Now().Add(autoStagger)
		}
	}()
	return a.tickProfile(ctx, profile)
}

// autoKind classifies the scheduler action for a subagent record.
type autoKind int

const (
	// Wait until due or already gave up.
	autoWait autoKind = iota
	// Record and deliver the single give-up failure.
	autoGiveUp
	// Record why it cannot auto-resume.
	autoNever
	// Mark superseded because parent moved on.
	autoSupersede
	// Claim and dispatch continuation.
	autoRun
)

// autoVerdict stores the scheduler's action, note, route, and next due time for a record.
type autoVerdict struct {
	kind  autoKind
	note  string
	route *authority.DelegationRoute
	due   time.Time
}

// tickProfile evaluates candidate subagent records for profile, resuming eligible ones and settling expirations or give-ups.
func (a *Agent) tickProfile(ctx context.Context, profile string) ([]string, time.Time) {
	store, err := a.store()
	if err != nil {
		return nil, time.Time{}
	}
	subs := store.Subagents()
	cfg := a.config.In(profile)
	now := time.Now()
	if !a.autoResumeOn(cfg) {
		return nil, a.settleDisabled(ctx, profile, now)
	}
	rows, err := subs.AutoResumeCandidates(ctx, profile, false)
	if err != nil {
		log.Warn().Str("profile", profile).Err(err).Msg("Could not read auto-resume candidates, retrying shortly")
		return nil, now.Add(autoStagger)
	}
	places := max(maxChildren(cfg)-a.async.liveIn(profile), 0)
	var resumed []string
	var next time.Time
	endpoints := map[string]bool{}
	for _, row := range autoCandidates(rows, now) {
		doc := documentOf(row)
		doc.Set(recordSubagent, row.ID)
		v := a.autoVerdict(ctx, cfg, profile, row, doc, now)
		next = earliest(next, v.due)
		// Retry soon if persisting the verdict fails.
		again := now.Add(autoStagger)
		switch v.kind {
		case autoGiveUp:
			if !a.giveUp(ctx, profile, doc, v.note) {
				next = earliest(next, again)
			}
		case autoNever:
			if row.Note() != v.note && !a.noteAuto(ctx, profile, row.ID, v.note, "") {
				next = earliest(next, again)
			}
		case autoSupersede:
			if !a.noteAuto(ctx, profile, row.ID, v.note, authority.SubagentSuperseded) {
				next = earliest(next, again)
				continue
			}
			log.Info().Str("subagent", row.ID).Msgf("Subagent will not auto-resume: %s", v.note)
		case autoRun:
			// Limit to one resume per provider endpoint per pass to stagger resets.
			endpoint := endpointKey(doc)
			switch {
			case endpoints[endpoint]:
				next = earliest(next, now.Add(autoStagger))
			case len(resumed) >= places || a.pausedFor(ctx, v.route.Parent):
				a.async.auto.hold()
			default:
				endpoints[endpoint] = true
				switch a.resumeAuto(ctx, profile, row, doc, v.route) {
				case "resumed":
					resumed = append(resumed, row.ID)
				case "":
					retry := now.Add(autoStagger)
					a.async.auto.retryAt(profile, row.ID, retry)
					next = earliest(next, retry)
				}
			}
		}
	}
	return resumed, next
}

// autoCandidates filters subagent records to those eligible for resumeAt or resumeOnBoot processing.
func autoCandidates(rows []*authority.Subagent, now time.Time) []*authority.Subagent {
	var out []*authority.Subagent
	for _, row := range rows {
		mode := textOf(row.Document.Value(recordMode))
		if mode != resumeAt && mode != resumeOnBoot {
			continue
		}
		if expired := row.State == authority.SubagentExpired || row.Expired(now); expired && !row.Owed() {
			continue
		}
		out = append(out, row)
	}
	return out
}

// settleDisabled emits final give-up failures for owed records when auto_resume is disabled for profile.
func (a *Agent) settleDisabled(ctx context.Context, profile string, now time.Time) time.Time {
	store, err := a.store()
	if err != nil {
		return time.Time{}
	}
	subs := store.Subagents()
	// Treat unreadable store as owing so the next read resolves or retries.
	owes, err := subs.HasOwedSubagents(ctx, profile)
	if err != nil {
		log.Debug().Str("profile", profile).Err(err).Msg("Could not check pending subagent reports for profile")
	} else if !owes {
		return time.Time{}
	}
	again := now.Add(autoStagger)
	rows, err := subs.AutoResumeCandidates(ctx, profile, true)
	if err != nil {
		log.Warn().Str("profile", profile).Err(err).Msg("Could not read pending subagents")
		return again
	}
	var next time.Time
	for _, row := range autoCandidates(rows, now) {
		doc := documentOf(row)
		doc.Set(recordSubagent, row.ID)
		reason := autoTurnedOff
		if row.State == authority.SubagentExpired || row.Expired(now) {
			reason = autoExpired
		}
		if !a.giveUp(ctx, profile, doc, reason) {
			next = again
		}
	}
	return next
}

// autoVerdict determines whether a candidate subagent should wait, give up, be marked non-resumable, supersede, or resume.
func (a *Agent) autoVerdict(ctx context.Context, cfg *config.Config, profile string, row *authority.Subagent, doc *jsonx.Object,
	now time.Time) autoVerdict {
	if jsonx.Truthy(doc.Value(authority.AutoGaveUpKey)) {
		return autoVerdict{}
	}
	promised := jsonx.Truthy(doc.Value(authority.AutoPromisedKey))
	if row.State == authority.SubagentExpired || row.Expired(now) {
		return autoVerdict{kind: autoGiveUp, note: autoExpired}
	}
	var due time.Time
	if promised {
		if reason := a.giveUpReason(cfg, doc, now, time.Time{}); reason != "" {
			return autoVerdict{kind: autoGiveUp, note: reason}
		}
		// Schedule pass right after deadline and expiration.
		if ends := firstStopped(doc, now).Add(a.resumeDeadline(cfg)).Add(time.Millisecond); ends.After(now) {
			due = ends
		}
		if row.Expires.After(now) {
			due = earliest(due, row.Expires)
		}
	}
	ready, at := a.autoDue(row, doc, now)
	if after, held := a.async.auto.retryAfter(profile, row.ID, now); held && ready {
		ready, at = false, after
	}
	if !ready {
		if at.After(now) {
			due = earliest(due, at)
		}
		return autoVerdict{due: due}
	}
	if blocked := autoBlocked(row, doc); blocked != "" {
		if promised {
			return autoVerdict{kind: autoGiveUp, note: blocked}
		}
		return autoVerdict{kind: autoNever, note: blocked}
	}
	store, err := a.store()
	if err != nil {
		return autoVerdict{due: earliest(due, now.Add(autoStagger))}
	}
	subs := store.Subagents()
	var route *authority.DelegationRoute
	if unit := textOf(doc.Value(authority.UnitKey)); unit != "" {
		if route, err = subs.DelegationRoute(ctx, profile, unit); err != nil {
			log.Debug().Str("subagent", row.ID).Err(err).Msg("Could not read delegation unit for subagent")
			return autoVerdict{due: earliest(due, now.Add(autoStagger))}
		}
	}
	if route == nil || route.Parent == "" {
		return autoVerdict{kind: autoNever, note: autoNoRoute}
	}
	reason, err := subs.ParentSuperseded(ctx, profile, route.Parent)
	if err != nil {
		log.Debug().Str("subagent", row.ID).Err(err).Msg("Could not check parent supersession for subagent")
		return autoVerdict{due: earliest(due, now.Add(autoStagger))}
	}
	if reason != "" {
		return autoVerdict{kind: autoSupersede, note: reason}
	}
	return autoVerdict{kind: autoRun, route: route, due: due}
}

// autoDue reports whether doc is ready to run and returns the scheduled time if mode is resumeAt.
func (a *Agent) autoDue(row *authority.Subagent, doc *jsonx.Object, now time.Time) (bool, time.Time) {
	if textOf(doc.Value(recordMode)) == resumeAt {
		next, ok := jsonx.Float(doc.Value(recordNext))
		if !ok {
			return false, time.Time{}
		}
		at := secondsAt(next)
		return !now.Before(at), at
	}
	return cmp.Or(textOf(doc.Value(recordOwner)), row.Owner) != a.processKey(), time.Time{}
}

// autoBlocked returns a reason if the subagent is ineligible for automatic resume, or empty otherwise.
func autoBlocked(row *authority.Subagent, doc *jsonx.Object) string {
	if off := doc.Value(authority.AutoOffKey); jsonx.Truthy(off) {
		return "not resumed automatically: " + jsonx.Text(off)
	}
	if attemptsOf(doc) >= authority.AutoResumeMax {
		return fmt.Sprintf("%d automatic attempts used (last stop: %s). Continue it by hand", authority.AutoResumeMax, lastStop(doc))
	}
	if len(worktrees.Texts(doc.Value(worktrees.PinPathsKey))) > 0 && !row.Pinned {
		return "its worktree pin was dropped (delegation.max_resumable)"
	}
	if !jsonx.Truthy(doc.Value(authority.AutoPromisedKey)) {
		return "its stop never promised an automatic resume, continue it by hand"
	}
	return ""
}

// noteAuto persists an auto-resume refusal note and optional target state on the subagent record.
func (a *Agent) noteAuto(ctx context.Context, profile, id, note string, state authority.SubagentState) bool {
	store, err := a.store()
	if err != nil {
		return false
	}
	noted := authority.SubagentNote{Note: note, State: state, From: []authority.SubagentState{authority.SubagentResumable}}
	if _, err := store.Subagents().NoteSubagent(ctx, profile, id, noted, time.Time{}); err != nil {
		log.Warn().Str("subagent", id).Err(err).Msg("Could not record auto-resume note on subagent")
		return false
	}
	return true
}

// pausedFor reports whether the parent session's spawn tree is currently paused.
func (a *Agent) pausedFor(ctx context.Context, parent string) bool {
	r := a.here(a.parentTip(ctx, parent))
	return r != nil && a.tree.isPaused(r)
}

// resumeAuto claims and dispatches an eligible subagent, settling any refusal or panic.
func (a *Agent) resumeAuto(ctx context.Context, profile string, row *authority.Subagent, doc *jsonx.Object,
	route *authority.DelegationRoute) string {
	attempts := attemptsOf(doc)
	claim, err := a.claimAuto(ctx, profile, row.ID, attempts, route.Parent)
	if err != nil {
		log.Warn().Str("subagent", row.ID).Err(err).Msg("Could not claim subagent for auto-resume")
		return ""
	}
	if claim.Record == nil {
		if claim.Superseded != "" {
			log.Info().Str("subagent", row.ID).Msgf("Subagent will not auto-resume: %s", claim.Superseded)
			return "superseded"
		}
		return ""
	}
	claimed := documentOf(claim.Record)
	claimed.Set(recordSubagent, row.ID)
	claimed.Set(authority.AutoAttemptsKey, attempts+1)
	// Isolate per-record panics from the rest of the pass.
	refusal := func() (refusal string) {
		defer func() {
			if p := recover(); p != nil {
				log.Warn().Str("subagent", row.ID).Str("error", fmt.Sprint(p)).Msg("Subagent auto-resume panicked")
				refusal = fmt.Sprint(p)
			}
		}()
		return a.startAuto(ctx, profile, claimed, route, resumeMessage(claimed, claim.Record.StopCause))
	}()
	if refusal != "" {
		a.settleRefusal(ctx, profile, row.ID, attempts, refusal)
		log.Info().Str("subagent", row.ID).Msgf("Subagent auto-resume refused: %s", refusal)
		return ""
	}
	log.Info().Str("subagent", row.ID).Msgf("Started subagent auto-resume (attempt %d of %d)", attempts+1, authority.AutoResumeMax)
	return "resumed"
}

// startAuto dispatches a background continuation for the claimed subagent on behalf of its parent session.
func (a *Agent) startAuto(ctx context.Context, profile string, doc *jsonx.Object, route *authority.DelegationRoute, message string) string {
	id := textOf(doc.Value(recordSubagent))
	parent := a.parentTip(ctx, route.Parent)
	r, err := a.run(parent)
	if err != nil {
		return standInFailed + ": " + err.Error()
	}
	// The parent's next reply runs on the session's own settings (its /model, /fast and effort), never on a one-reply override of a
	// reply that happens to be running now.
	env, done, err := a.Bind(ctx, a.ownSettings(r), parent, "", "")
	if err != nil {
		return standInFailed + ": " + err.Error()
	}
	defer done()
	// Preserve original caller attribution and quiet flag from the stopped unit.
	how := delegating{background: true, auto: true, restored: route}
	if kept := a.async.unitRecord(profile, route.ID); kept != nil {
		how.by, how.quiet = kept.By, kept.Quiet
		// The resumed unit keeps acting for the chat sender who delegated it.
		env.Author = kept.Sender
	}
	call := &tools.Call{Name: "delegate_task", SessionID: parent, Env: env, Args: map[string]any{"action": "continue", "subagent_id": id,
		"message": message}}
	result := a.continueSubagent(ctx, r, call, how)
	var said map[string]any
	if json.Unmarshal([]byte(result), &said) == nil {
		if status, _ := said["status"].(string); status == "dispatched" {
			return ""
		}
		for _, key := range []string{"error", "note"} {
			if text, _ := said[key].(string); text != "" {
				return text
			}
		}
	}
	return "continue did not dispatch"
}

// giveUp marks a promised subagent as given up and records a single failed completion for its parent session.
func (a *Agent) giveUp(ctx context.Context, profile string, doc *jsonx.Object, reason string) bool {
	store, err := a.store()
	if err != nil {
		return false
	}
	subs := store.Subagents()
	cfg := a.config.In(profile)
	id, unit := textOf(doc.Value(recordSubagent)), textOf(doc.Value(authority.UnitKey))
	for range autoRouteTries {
		var completion *authority.GaveUpCompletion
		var route *authority.DelegationRoute
		if unit != "" {
			if route, err = subs.DelegationRoute(ctx, profile, unit); err != nil {
				log.Warn().Str("subagent", id).Err(err).Msg("Could not read delegation unit for failed auto-resume")
				return false
			}
			if route != nil {
				if completion, err = a.gaveUpCompletion(cfg, profile, doc, reason, route); err != nil {
					log.Warn().Str("subagent", id).Err(err).Msg("Could not build give-up completion for subagent")
					return false
				}
			}
		}
		outcome, err := subs.GiveUpAutoResume(ctx, profile, id, reason, completion, time.Time{})
		if err != nil {
			log.Warn().Str("subagent", id).Err(err).Msg("Could not record auto-resume give-up")
			return false
		}
		switch outcome {
		case authority.GiveUpRecorded:
			a.deliverGiveUp(ctx, profile, route, completion)
			log.Info().Str("subagent", id).Msgf("Auto-resume %s, reporting failure to parent", reason)
			return true
		case authority.GiveUpNoRoute:
			log.Info().Str("subagent", id).Msgf("Subagent auto-resume gave up (%s) with no delegation unit", reason)
			return true
		case authority.GiveUpNotOwed:
			return true
		}
	}
	return false
}

// deliverGiveUp triggers delivery for the recorded give-up completion, or marks it delivered if quiet.
func (a *Agent) deliverGiveUp(ctx context.Context, profile string, route *authority.DelegationRoute, completion *authority.GaveUpCompletion) {
	if kept := a.async.unitRecord(profile, route.ID); kept != nil && kept.Quiet {
		if c, ok := a.async.ledger(); ok {
			if _, err := c.MarkDelivered(a.async.background(), profile, completion.ID()); err != nil {
				log.Warn().Str("delegation", completion.ID()).Err(err).Msg("Could not mark quiet subagent failure as delivered")
			}
		}
		a.async.tidy()
		return
	}
	if r := a.here(a.parentTip(ctx, route.Parent)); r != nil && a.holds(r) {
		a.async.pending(r)
		return
	}
	a.async.tidy()
}

// gaveUpCompletion builds the masked failed completion record after a subagent's auto-resume gives up.
func (a *Agent) gaveUpCompletion(cfg *config.Config, profile string, doc *jsonx.Object, reason string,
	route *authority.DelegationRoute) (*authority.GaveUpCompletion, error) {
	id := textOf(doc.Value(recordSubagent))
	kept := a.async.unitRecord(profile, route.ID)
	if kept == nil {
		kept = routeRecord(route)
	}
	index := 0
	if i := slices.Index(kept.Subagents, id); i >= 0 && i < len(kept.Indexes) {
		index = kept.Indexes[i]
	} else if len(kept.Indexes) > 0 {
		index = kept.Indexes[0]
	}
	last := &entry{}
	if i := slices.IndexFunc(kept.Results, func(e *entry) bool { return e != nil && e.TaskIndex == index }); i >= 0 {
		last = kept.Results[i]
	}
	e := &entry{TaskIndex: index, Status: "failed", Summary: last.Summary, Error: "automatic resume " + reason, Model: last.Model,
		Route: last.Route, FailureReason: textOf(doc.Value(recordFailure)), AutoGaveUp: reason, LiveTranscript: last.LiveTranscript}
	tails := map[int]string{}
	if tail := transcriptTail(cmp.Or(kept.Transcripts[strconv.Itoa(index)], last.LiveTranscript)); tail != "" {
		tails[index] = tail
	}
	now := time.Now()
	gave := &record{ID: route.ID + ":auto:" + id, Session: route.Parent, Profile: profile, Goals: kept.Goals, Indexes: kept.Indexes,
		Context: kept.Context, Role: kept.Role, Model: kept.Model, State: string(authority.DelegationFailed), Dispatched: route.Dispatched,
		Completed: now, Owner: a.processKey(), facts: facts{Conversation: kept.Conversation, Group: kept.Group, Transcripts: kept.Transcripts,
			By: kept.By, Quiet: kept.Quiet, Subagents: kept.Subagents, Settled: true}}
	gave.key, gave.window, gave.origin = route.SessionKey, route.UISession, route.OriginSession
	if gave.Dispatched.IsZero() {
		gave.Dispatched = now
	}
	forced := []*entry{forcedCopy(cfg, e)}
	gave.Message = childText(cfg, a.unitMessage(cfg, gave, forced, 0, tails), true)
	gave.Title = displayTitle(gave, forced)
	gave.DataUse = a.subagentsUse(a.async.background(), route.Parent, []string{id})
	described := gave.event(forced, 0)
	described["is_batch"] = true
	event, err := jsonObject(described)
	if err != nil {
		return nil, err
	}
	// Include task, subagent, and conversation fields needed for parent tip lookup on delivery.
	result, err := jsonMap(gave.facts)
	if err != nil {
		return nil, err
	}
	for key, value := range gave.result(forced) {
		result[key] = value
	}
	result["task_indexes"] = gave.Indexes
	stored, err := jsonObject(result)
	if err != nil {
		return nil, err
	}
	return &authority.GaveUpCompletion{Unit: route.ID, UnitUpdated: route.Updated, Event: event, Result: stored, Owner: a.processKey()}, nil
}

// routeRecord reconstructs a minimal delegation record from a DelegationRoute when the unit record is missing.
func routeRecord(route *authority.DelegationRoute) *record {
	r := &record{}
	for _, part := range []any{route.Task, route.Result} {
		if part == nil {
			continue
		}
		if data, err := json.Marshal(part); err == nil {
			if err := json.Unmarshal(data, r); err != nil {
				log.Debug().Str("delegation", route.ID).Err(err).Msg("Could not decode background delegation route")
			}
		}
	}
	return r
}

// owingUnits returns unit IDs referenced by owed subagent records so cleanup retains them until delivered.
func (a *Agent) owingUnits(profile string) (map[string]bool, bool) {
	store, err := a.store()
	if err != nil {
		return nil, false
	}
	rows, err := store.Subagents().AutoResumeCandidates(context.WithoutCancel(a.ctx), profile, true)
	if err != nil {
		log.Debug().Str("profile", profile).Err(err).Msg("Could not read pending subagents")
		return nil, false
	}
	units := map[string]bool{}
	for _, row := range rows {
		if unit := textOf(row.Document.Value(authority.UnitKey)); unit != "" {
			units[unit] = true
		}
	}
	return units, true
}

// autoResumeLines returns status lines appended to a unit message for incomplete subagents.
func autoResumeLines(r *record, e *entry, tails map[int]string) []string {
	i := slices.Index(r.Indexes, e.TaskIndex)
	if i < 0 || i >= len(r.Subagents) || r.Subagents[i] == "" {
		return nil
	}
	if e.AutoGaveUp != "" {
		if tail := tails[e.TaskIndex]; tail != "" {
			return []string{"Last transcript tail:\n" + tail}
		}
		return []string{"No longer resumed automatically. Continue it by hand or re-dispatch it."}
	}
	if e.AutoResume == nil {
		return nil
	}
	return []string{noticeLine(r.Subagents[i], e.AutoResume)}
}

// ownsRecord reports whether session or any session in its compression lineage owns doc.
func ownsRecord(doc *jsonx.Object, session string, lineage func() []string) bool {
	owners := worktrees.Texts(doc.Value(recordOwners))
	if session != "" && slices.Contains(owners, session) {
		return true
	}
	return slices.ContainsFunc(lineage(), func(held string) bool { return held != "" && slices.Contains(owners, held) })
}

// parentTip returns the parent conversation tip session ID across compactions.
func (a *Agent) parentTip(ctx context.Context, session string) string {
	store, err := a.store()
	if err != nil {
		return session
	}
	if tip, err := store.Tip(ctx, session); err == nil && tip != "" {
		return tip
	}
	return session
}

// profileFor returns the profile of session, falling back to the store or default config.
func (a *Agent) profileFor(ctx context.Context, session string) string {
	if r := a.here(session); r != nil {
		return r.profileName()
	}
	if store, err := a.store(); err == nil {
		if got, err := store.Get(ctx, session); err == nil && got.GetProfile() != "" {
			return got.GetProfile()
		}
	}
	return a.config.Profile()
}

// attemptsOf returns the automatic resume attempt count from doc, or 0 if unreadable.
func attemptsOf(doc *jsonx.Object) int {
	n, err := (&authority.Subagent{Document: doc}).Attempts()
	if err != nil {
		return 0
	}
	return n
}

// lastStop returns the last failure reason or outcome from doc.
func lastStop(doc *jsonx.Object) string {
	return cmp.Or(textOf(doc.Value(recordFailure)), textOf(doc.Value(recordOutcome)), "unknown")
}

// firstStopped returns the first stop timestamp from doc, falling back to last stop or now.
func firstStopped(doc *jsonx.Object, now time.Time) time.Time {
	for _, key := range []string{recordFirstStop, recordStoppedAt} {
		if value := doc.Value(key); jsonx.Truthy(value) {
			if seconds, ok := jsonx.Float(value); ok {
				return secondsAt(seconds)
			}
		}
	}
	return now
}

// endpointKey returns the serialized provider endpoint for per-pass staggering.
func endpointKey(doc *jsonx.Object) string {
	data, err := jsonx.Encode(doc.Value(recordEndpoint))
	if err != nil {
		return ""
	}
	return string(data)
}

// secondsAt converts Unix seconds to a time.Time.
func secondsAt(seconds float64) time.Time {
	return time.Unix(0, int64(seconds*float64(time.Second)))
}

// clockOf formats t as local HH:MM.
func clockOf(t time.Time) string {
	return t.Local().Format("15:04")
}

// minutesOf formats a duration in minutes.
func minutesOf(d time.Duration) string {
	return strconv.FormatFloat(d.Minutes(), 'g', 6, 64)
}
