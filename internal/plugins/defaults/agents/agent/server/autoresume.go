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
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	delegationconfig "github.com/nickheyer/icebath/v2/internal/delegation/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/worktrees"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// delegation.auto_resume continues stopped subagents without a person, through the claim and the continue a parent's own
// delegate_task(action='continue') takes, and only while the parent still wants them. A stop that promised a resume tells the parent
// nothing: the parent sees the subagent waiting in action='list' and hears of it once, from the resumed run's own result or from the one
// failure the scheduler reports when it gives up (its attempts are spent, its deadline passed, its record expired, or the setting was
// turned off). At most authority.AutoResumeMax attempts run per record, each counted before it runs, at most the places of
// delegation.max_concurrent_children are taken, and resumes on one provider address are spaced apart. The scheduler runs in every agent
// server, for every profile it serves: the process that recorded a stop resumes it, and two processes are safe on one store as the claim
// is one guarded write.

const (
	// autoFirst is how long after the boot recovery the scheduler first passes over the records, autoStagger how long a resume waits behind
	// another on the same provider address, and how long a record whose continue was refused waits before it is tried again
	autoFirst   = 5 * time.Second
	autoStagger = 15 * time.Second
	// autoRouteTries bounds the reads again of a unit row that moved while the one failure of a give-up was built from it
	autoRouteTries = 8
	// autoNoteLimit is the longest note, in characters, that a refused automatic continue leaves on its record
	autoNoteLimit = 500
)

// The refusals, notes and reasons of the scheduler, as the parent and the records read them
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

// A continue refused for one of these ran nothing and can succeed on a later pass, so its attempt is given back. A refusal at the depth
// limit is not one, as the depth of the subagent does not change between passes
var transientRefusals = []string{"still running", "being continued", "still stopping", "paused", "capacity", authority.AutoResumeCancelled,
	standInFailed}

// autoScheduler is what the scheduler of automatic resumes keeps in this process: whether it runs, what wakes it, the hand-backs of claims
// that did not commit, when each record whose continue was refused may be tried again, and when the next record is due
type autoScheduler struct {
	mu sync.Mutex
	// This process is a server that runs the scheduler, so a stop here may promise a resume, and the scheduler's goroutine runs
	serving, started bool
	wake             chan struct{}
	// A pass held a due resume for want of a place or for a paused spawn tree, so the end of a unit or a pause lifted wakes it
	held bool
	// Hand-backs still to commit, and when they are tried again
	handBacks  []handBack
	handBackAt time.Time
	// When the continue of each record that was refused may be tried again, by profile and subagent id
	retry map[[2]string]time.Time
	// The moment the next record is due, as the last pass found it, zero for none
	next time.Time
}

// A hand-back of a claimed record to the state it goes back to, with the debt it keeps when promised is given, held by owner when one is
type handBack struct {
	profile, id string
	state       authority.SubagentState
	promised    *bool
	owner       string
}

// wakes returns the channel that wakes the scheduler, made on first use. s.mu held
func (s *autoScheduler) wakes() chan struct{} {
	if s.wake == nil {
		s.wake = make(chan struct{}, 1)
	}
	return s.wake
}

// serve marks this process as a server that runs the scheduler, before its boot recovery
func (s *autoScheduler) serve() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.serving = true
}

// serves reports whether this process runs the scheduler: a process that serves no one, such as one that runs a single query, has no
// scheduler to keep a promise, so its stops promise none
func (s *autoScheduler) serves() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.serving
}

// rouse wakes the scheduler for a pass now, and returns at once
func (s *autoScheduler) rouse() {
	s.mu.Lock()
	wake := s.wakes()
	s.mu.Unlock()
	select {
	case wake <- struct{}{}:
	default:
	}
}

// hold notes that a pass held a due resume back for a place or a paused spawn tree
func (s *autoScheduler) hold() {
	s.mu.Lock()
	s.held = true
	s.mu.Unlock()
}

// freed wakes the scheduler when a resume waits for what just came free: a place in the background, or a spawn tree no longer paused
func (s *autoScheduler) freed() {
	s.mu.Lock()
	held := s.held
	s.mu.Unlock()
	if held {
		s.rouse()
	}
}

// owe queues a hand-back that did not commit, tried again from handBackRetry on, and wakes the scheduler to plan for it
func (s *autoScheduler) owe(h handBack) {
	s.mu.Lock()
	s.handBacks = append(s.handBacks, h)
	if s.handBackAt.IsZero() {
		s.handBackAt = time.Now().Add(handBackRetry)
	}
	s.mu.Unlock()
	s.rouse()
}

// takeHandBacks returns the queued hand-backs and empties the queue
func (s *autoScheduler) takeHandBacks() []handBack {
	s.mu.Lock()
	defer s.mu.Unlock()
	queued := s.handBacks
	s.handBacks, s.handBackAt = nil, time.Time{}
	return queued
}

// requeue puts back the hand-backs that failed again, tried again after handBackRetry
func (s *autoScheduler) requeue(failed []handBack) {
	if len(failed) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handBacks = append(s.handBacks, failed...)
	s.handBackAt = time.Now().Add(handBackRetry)
}

// retryAt holds the record back until the moment given, after its continue was refused
func (s *autoScheduler) retryAt(profile, id string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retry == nil {
		s.retry = map[[2]string]time.Time{}
	}
	s.retry[[2]string{profile, id}] = at
}

// retryAfter returns the moment a record whose continue was refused may be tried again, and false when none holds it back now. A hold
// that passed is forgotten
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

// planned keeps the moment the next record is due, as a pass found it
func (s *autoScheduler) planned(next time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next = next
}

// begin marks the start of a pass, which notes again whatever it holds back, and forgets the holds of refused continues that passed, also
// of records no pass reads any more
func (s *autoScheduler) begin() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held = false
	now := time.Now()
	maps.DeleteFunc(s.retry, func(_ [2]string, at time.Time) bool { return !now.Before(at) })
}

// due returns the moment the scheduler next passes: the next record due, or the next try of a hand-back, zero for neither
func (s *autoScheduler) due() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.next
	if len(s.handBacks) > 0 {
		next = earliest(next, s.handBackAt)
	}
	return next
}

// earliest returns the earlier of two moments, where the zero time is none
func earliest(x, y time.Time) time.Time {
	switch {
	case x.IsZero():
		return y
	case y.IsZero() || x.Before(y):
		return x
	}
	return y
}

// autoResume starts the scheduler once the boot recovery ran: one goroutine that Close waits for, which ends with the agent. It passes
// over the records of every profile autoFirst after it starts, then at the moment the next record is due, and whenever something it waits
// for happens in this process: a stop that promised a resume, a hand-back that did not commit, a place freed or a pause lifted, settings
// changed. Each pass first tries again the hand-backs that did not commit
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

// schedule is the scheduler's goroutine: it waits on its timer, its wake and the agent's context, and passes over the records each time it
// wakes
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

// retryHandBacks tries each queued hand-back once more and keeps the ones that failed again
func (g *delegations) retryHandBacks() {
	var failed []handBack
	for _, h := range g.auto.takeHandBacks() {
		if !g.a.handBackNow(h) {
			failed = append(failed, h)
		}
	}
	g.auto.requeue(failed)
}

// autoResumeOn reports whether the profile of the settings resumes its stopped subagents on its own.
func (a *Agent) autoResumeOn(cfg *config.Config) bool {
	return cfg.GetBool(delegationconfig.AutoResume)
}

// resumeDeadline returns how long after its first stop a subagent of the profile may still resume on its own, never below zero.
func (a *Agent) resumeDeadline(cfg *config.Config) time.Duration {
	return max(cfg.GetDuration(delegationconfig.AutoResumeDeadline), 0)
}

// giveUpReason returns why the scheduler stops trying the record: its attempts are spent, its deadline passed by now, or the next attempt
// at would land past it. Empty while it still tries. A zero now is the time now, and a zero at is no attempt at a time.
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

// promise returns the automatic resume a stop of the record promises: at the time its limit lifts, or once icebath is back up, with the
// attempt it is and when the resumes give up. nil when the record is not resumed on its own: the setting is off, no scheduler runs in
// this process, it resumes in another way, or its next attempt would come too late.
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

// gaveUp returns why the scheduler no longer resumes a record that just stopped and would have been resumed on its own, empty when it
// would not have been or still is. The stop's own result is then the one failure the parent hears.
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

// waitingText returns what a subagent waits for: "waiting to resume at HH:MM (attempt n of 2); gives up at HH:MM".
func waitingText(p *autoPromise) string {
	when := "once icebath is back up"
	if p.At != nil && *p.At != 0 {
		when = "at " + clockOf(secondsAt(*p.At))
	}
	out := fmt.Sprintf("waiting to resume %s (attempt %d of %d)", when, cmp.Or(p.Attempt, 1), authority.AutoResumeMax)
	if p.GivesUpAt != 0 {
		out += "; gives up at " + clockOf(secondsAt(p.GivesUpAt))
	}
	return out
}

// noticeLine returns the sentence the message of a unit carries for a subagent of it that the scheduler will continue.
func noticeLine(id string, p *autoPromise) string {
	return fmt.Sprintf("Subagent %s is %s, on its own conversation and worktree. Do not re-dispatch it: its result, or one failure if it "+
		"gives up, will arrive here. To cancel it, call delegate_task(action='stop', subagent_id='%s').", id, waitingText(p), id)
}

// gaveUpLine returns the sentence the result of a subagent carries when its automatic resumes gave up.
func gaveUpLine(id, reason string) string {
	return fmt.Sprintf("Automatic resume of subagent %s %s. It is still continuable by hand: delegate_task(action='continue', "+
		"subagent_id='%s', message=...), or re-dispatch the task.", id, reason, id)
}

// resumeMessage returns the message a resumed subagent runs as its next turn: what stopped it, by its record and its stop cause, and how
// to go on safely.
func resumeMessage(doc *jsonx.Object, cause string) string {
	stopped := "a crash of the process that ran you (outcome unknown)"
	switch {
	case textOf(doc.Value(recordMode)) == resumeAt:
		stopped = "a provider limit (" + cmp.Or(textOf(doc.Value(recordFailure)), "rate_limit") + ")"
	case cause == authority.StopShutdown:
		stopped = "an icebath restart"
	}
	return "Your run was stopped by " + stopped + "; continue where you left off. Check git status and the effect of your last tool call " +
		"before re-running anything with side effects. If your last tool call has no recorded result and you cannot establish whether it " +
		"ran, do not repeat it: finish with a result that starts with \"BLOCKED:\" and names that tool call."
}

// bootNotice returns what the boot recovery tells the parent of the subagents of a unit it finished that the scheduler will continue,
// empty when none will, and the ids the parent hears of from the scheduler alone: the promised ones, and the ones whose cut-short run was
// their last chance, whose one failure the scheduler reports. The recovery stamps each of them promised in its own write.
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

// A subagent of the session that waits for its promised automatic resume, as action='list' and the Subagents call show it
type waitingChild struct {
	id string
	// Its goal and model as its record keeps them
	goal, model any
	promise     *autoPromise
	attempts    int
	note        string
}

// waitingChildren returns the subagents of the session's spawn tree that wait for a promised automatic resume, oldest first. None while
// the profile resumes nothing on its own, as each promised one then gets its one failure, and none that will give up instead.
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
		log.Debug().Str("profile", profile).Err(err).Msg("The subagents waiting to resume could not be read")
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

// waitingEntries returns the rows of action='list' for the subagents of the session's spawn tree that wait for a promised automatic resume.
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

// waiting returns the subagent as the Subagents call lists it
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

// refuseWaiting refuses, alone, each task of a spawn whose goal is exactly the goal of a subagent of the parent's spawn tree that waits
// for its automatic resume, as a second copy would race the first on the same work.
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

// waitingOnResume reports whether a result entry stands for a subagent that waits for its promised automatic resume, or for an automatic
// attempt that never started: neither is an outcome the parent is told of.
func waitingOnResume(e *entry) bool {
	return e.AutoResume != nil || e.WaitingToResume || e.UnstartedAuto
}

// supersedeFor makes sure the subagents of a conversation that a person stopped, reset or deleted never wake up later: the waiting ones of
// the units the session or an earlier session of its conversation dispatched, and of the units of its chat, are noted superseded, and a
// continue of the parent that holds one records the cancel. With auto_resume off only the promised ones are, so turning it on again wakes
// none of them. It returns how many records changed.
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
				log.Warn().Str("session", parent).Err(err).Msg("The waiting subagents of a stopped conversation could not be cancelled")
				continue
			}
			changed += n
		}
	}
	if changed > 0 {
		log.Info().Str("session", session).Msgf("Cancelled the automatic resume of %s", strs.Count(changed, "subagent"))
	}
	return changed
}

// dismiss is delegate_task(action='stop') on a subagent of the session's spawn tree that does not run: one that waits for its resume never
// resumes on its own and its worktree is no longer kept, which answers authority.Dismissed, and a stop of one the session's own continue
// holds is recorded on it, which answers authority.DismissRecorded. Empty when the session has no such subagent. With auto_resume off only
// a promised one is dismissed. The decision is taken on the row it is written to, so a row that moved is read and judged again.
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
			log.Warn().Str("subagent", id).Err(err).Msg("A waiting subagent could not be dismissed")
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

// dismissable reports whether the session may stop the stored subagent here: a subagent of its spawn tree that waits for its resume, or
// one its own continue holds and has not run yet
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

// takeClaim returns the record this process claimed for an automatic continue and has not started a run from, as the record a refused
// continue hands back to resumable. nil once the parent cancelled it.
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

// claimAuto is the automatic claim, one guarded write: while the record is still resumable, promised, not turned off, with the attempts
// read and its parent still wanting it, it is claimed by this process and the attempt is spent before the run starts
func (a *Agent) claimAuto(ctx context.Context, profile, id string, attempts int, parent string) (authority.AutoResumeClaim, error) {
	store, err := a.store()
	if err != nil {
		return authority.AutoResumeClaim{}, err
	}
	return store.Subagents().ClaimAutoResume(ctx, profile, id, attempts, parent, a.processKey(), time.Time{})
}

// settleRefusal settles an automatic continue that was refused before anything ran: a cancel of the parent gives the attempt back, a
// refusal for a passing reason gives it back and notes it, and any other refusal ends the automatic resumes of the record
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
		// A continue that icebath's own shutdown cut short says nothing of the subagent, so the next process tries it again
		kind = authority.AutoRefusalTransient
	}
	// The claim spent the attempt, so the settling lands also while icebath shuts down
	if err := store.Subagents().SettleAutoRefusal(context.WithoutCancel(ctx), profile, id, kind, attempts, string(note), a.processKey()); err != nil {
		log.Warn().Str("subagent", id).Err(err).Msg("A refused automatic continue could not be settled on its record")
	}
}

// tickAutoResume makes one pass of the scheduler over the records of every profile this process serves and returns the subagents it
// resumed. It keeps the moment the next record is due, where the scheduler's timer is set.
func (a *Agent) tickAutoResume(ctx context.Context) []string {
	a.async.auto.begin()
	var resumed []string
	var next time.Time
	for _, profile := range a.config.Profiles() {
		got, due := a.tickProfile(ctx, profile)
		resumed = append(resumed, got...)
		next = earliest(next, due)
	}
	a.async.auto.planned(next)
	return resumed
}

// What a pass does with one record
type autoKind int

const (
	// Nothing now: it is not due, or it gave up already
	autoWait autoKind = iota
	// Its one failure is reported
	autoGiveUp
	// It is never run on its own, which its note says
	autoNever
	// Its parent moved on, so it is noted superseded
	autoSupersede
	// It is continued now
	autoRun
)

// The verdict of a pass on one record: what to do, the reason or note, the unit row whose route the resume reports on, and the moment the
// record is next due, zero for none
type autoVerdict struct {
	kind  autoKind
	note  string
	route *authority.DelegationRoute
	due   time.Time
}

// tickProfile makes one pass over the records of the profile and returns the subagents it resumed and the moment its next record is due.
// With auto_resume off nothing starts, but each promised record still gets its one failure. A full pool or a paused spawn tree holds only
// the starts: give-ups, notes and supersessions still settle, so a deadline reports on time.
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
		log.Warn().Str("profile", profile).Err(err).Msg("The subagents to resume could not be read, so they are read again shortly")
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
		// A record whose verdict could not be written is judged again shortly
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
			log.Info().Str("subagent", row.ID).Msgf("The subagent will not resume automatically: %s", v.note)
		case autoRun:
			// One resume per provider address a pass, so subagents that share one reset are spaced apart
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

// autoCandidates returns the records a pass acts on: the ones that resume at a time or once icebath is back up, where an expired one is
// read only while it is still owed its one report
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

// settleDisabled gives every record owed its report its one failure, as the profile no longer resumes on its own, and returns when to try
// again the ones it could not, zero for none. A profile with none owed is only read, so a pass with the setting off writes nothing
func (a *Agent) settleDisabled(ctx context.Context, profile string, now time.Time) time.Time {
	store, err := a.store()
	if err != nil {
		return time.Time{}
	}
	subs := store.Subagents()
	// A store that could not be read counts as owing, so the read of the owed records below decides and is tried again when it fails
	owes, err := subs.HasOwedSubagents(ctx, profile)
	if err != nil {
		log.Debug().Str("profile", profile).Err(err).Msg("Whether the profile owes a subagent its report could not be read")
	} else if !owes {
		return time.Time{}
	}
	again := now.Add(autoStagger)
	rows, err := subs.AutoResumeCandidates(ctx, profile, true)
	if err != nil {
		log.Warn().Str("profile", profile).Err(err).Msg("The subagents owed a report could not be read")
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

// autoVerdict judges one record, in this order: one that gave up already waits for nothing; one that expired, or a promised one whose
// attempts are spent or whose deadline passed, gives up; one not due waits; one that is never run on its own gives up when it was
// promised and is noted otherwise; one with no unit to report on is noted; one whose parent moved on is superseded; the rest runs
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
		// The give-up of a promised record is due just past its deadline, and at its expiry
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
			log.Debug().Str("subagent", row.ID).Err(err).Msg("The unit of a subagent to resume could not be read")
			return autoVerdict{due: earliest(due, now.Add(autoStagger))}
		}
	}
	if route == nil || route.Parent == "" {
		return autoVerdict{kind: autoNever, note: autoNoRoute}
	}
	reason, err := subs.ParentSuperseded(ctx, profile, route.Parent)
	if err != nil {
		log.Debug().Str("subagent", row.ID).Err(err).Msg("Whether the parent of a subagent still wants it could not be read")
		return autoVerdict{due: earliest(due, now.Add(autoStagger))}
	}
	if reason != "" {
		return autoVerdict{kind: autoSupersede, note: reason}
	}
	return autoVerdict{kind: autoRun, route: route, due: due}
}

// autoDue reports whether the record is due now, and when it is due for one that resumes at a time. One that resumes once icebath is back
// up is due once the process that ran it is not this one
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

// autoBlocked returns why the record is never run on its own, empty for none
func autoBlocked(row *authority.Subagent, doc *jsonx.Object) string {
	if off := doc.Value(authority.AutoOffKey); jsonx.Truthy(off) {
		return "not resumed automatically: " + jsonx.Text(off)
	}
	if attemptsOf(doc) >= authority.AutoResumeMax {
		return fmt.Sprintf("%d automatic attempts used (last stop: %s); continue it by hand", authority.AutoResumeMax, lastStop(doc))
	}
	if len(worktrees.Texts(doc.Value(worktrees.PinPathsKey))) > 0 && !row.Pinned {
		return "its worktree pin was dropped (delegation.max_resumable)"
	}
	if !jsonx.Truthy(doc.Value(authority.AutoPromisedKey)) {
		return "its stop never promised an automatic resume; continue it by hand"
	}
	return ""
}

// noteAuto records why the scheduler does not run a waiting record, or no longer does, moving it to the state when one is given, and
// reports whether the store took the write
func (a *Agent) noteAuto(ctx context.Context, profile, id, note string, state authority.SubagentState) bool {
	store, err := a.store()
	if err != nil {
		return false
	}
	noted := authority.SubagentNote{Note: note, State: state, From: []authority.SubagentState{authority.SubagentResumable}}
	if _, err := store.Subagents().NoteSubagent(ctx, profile, id, noted, time.Time{}); err != nil {
		log.Warn().Str("subagent", id).Err(err).Msg("Why a subagent does not resume automatically could not be noted on its record")
		return false
	}
	return true
}

// pausedFor reports whether the spawn tree of the parent session, where this process runs it, refuses new subagents now
func (a *Agent) pausedFor(ctx context.Context, parent string) bool {
	r := a.here(a.parentTip(ctx, parent))
	return r != nil && a.tree.isPaused(r)
}

// resumeAuto claims a due record and continues its subagent. It returns "resumed" once the subagent was dispatched, "superseded" when the
// claim found its parent moved on, and empty when nothing ran: the row moved, or the continue was refused, which is settled on the record
func (a *Agent) resumeAuto(ctx context.Context, profile string, row *authority.Subagent, doc *jsonx.Object,
	route *authority.DelegationRoute) string {
	attempts := attemptsOf(doc)
	claim, err := a.claimAuto(ctx, profile, row.ID, attempts, route.Parent)
	if err != nil {
		log.Warn().Str("subagent", row.ID).Err(err).Msg("A subagent due to resume could not be claimed")
		return ""
	}
	if claim.Record == nil {
		if claim.Superseded != "" {
			log.Info().Str("subagent", row.ID).Msgf("The subagent will not resume automatically: %s", claim.Superseded)
			return "superseded"
		}
		return ""
	}
	claimed := documentOf(claim.Record)
	claimed.Set(recordSubagent, row.ID)
	claimed.Set(authority.AutoAttemptsKey, attempts+1)
	// One record's failure never stops the pass
	refusal := func() (refusal string) {
		defer func() {
			if p := recover(); p != nil {
				log.Warn().Str("subagent", row.ID).Str("error", fmt.Sprint(p)).Msg("The automatic resume of a subagent failed")
				refusal = fmt.Sprint(p)
			}
		}()
		return a.startAuto(ctx, profile, claimed, route, resumeMessage(claimed, claim.Record.StopCause))
	}()
	if refusal != "" {
		a.settleRefusal(ctx, profile, row.ID, attempts, refusal)
		log.Info().Str("subagent", row.ID).Msgf("The automatic resume of the subagent was refused: %s", refusal)
		return ""
	}
	log.Info().Str("subagent", row.ID).Msgf("Started the automatic resume of the subagent (attempt %d of %d)", attempts+1, authority.AutoResumeMax)
	return "resumed"
}

// startAuto continues the claimed subagent on a stand-in for its parent: the parent session's run, bound as a tool call of its own would
// be, continuing it in the background as a unit that reports where the unit it stopped in reported. It returns empty once the subagent was
// dispatched, and the refusal otherwise.
func (a *Agent) startAuto(ctx context.Context, profile string, doc *jsonx.Object, route *authority.DelegationRoute, message string) string {
	id := textOf(doc.Value(recordSubagent))
	parent := a.parentTip(ctx, route.Parent)
	r, err := a.run(parent)
	if err != nil {
		return standInFailed + ": " + err.Error()
	}
	env, done, err := a.Bind(ctx, a.settings(r), parent, "", "")
	if err != nil {
		return standInFailed + ": " + err.Error()
	}
	defer done()
	// The resumed run belongs to whoever started the unit it stopped in, and goes to them alone when that unit did
	how := delegating{background: true, auto: true, restored: route}
	if kept := a.async.unitRecord(profile, route.ID); kept != nil {
		how.by, how.quiet = kept.By, kept.Quiet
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
	return "the continue returned no dispatch"
}

// giveUp reports that a promised record will not be resumed: one write marks it and records its one failed completion as a ledger row of
// its own, built from the row of the unit it stopped in while that row stays as read, so a crash on either side leaves the report to
// deliver and never doubles it. The parent gets it at once when this process runs the parent's session, and otherwise from the process
// that takes the session up. It reports whether the give-up is settled: its failure recorded, its record given up with no unit to report
// on, or no report owed any more since a cancel cleared it. false asks for another try.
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
				log.Warn().Str("subagent", id).Err(err).Msg("The unit of a subagent that gave up on its automatic resume could not be read")
				return false
			}
			if route != nil {
				if completion, err = a.gaveUpCompletion(cfg, profile, doc, reason, route); err != nil {
					log.Warn().Str("subagent", id).Err(err).Msg("The failure of a subagent that gave up on its automatic resume could not be built")
					return false
				}
			}
		}
		outcome, err := subs.GiveUpAutoResume(ctx, profile, id, reason, completion, time.Time{})
		if err != nil {
			log.Warn().Str("subagent", id).Err(err).Msg("The give-up of an automatic resume could not be recorded")
			return false
		}
		switch outcome {
		case authority.GiveUpRecorded:
			a.deliverGiveUp(ctx, profile, route, completion)
			log.Info().Str("subagent", id).Msgf("Automatic resume %s, and its one failure goes to its parent", reason)
			return true
		case authority.GiveUpNoRoute:
			log.Info().Str("subagent", id).Msgf("The subagent gave up on its automatic resume (%s) and has no unit to report on", reason)
			return true
		case authority.GiveUpNotOwed:
			return true
		}
	}
	return false
}

// deliverGiveUp hands the recorded failure of a give-up to the parent's session when this process runs it, and marks it delivered when
// the unit it stopped in reported to its starter alone
func (a *Agent) deliverGiveUp(ctx context.Context, profile string, route *authority.DelegationRoute, completion *authority.GaveUpCompletion) {
	if kept := a.async.unitRecord(profile, route.ID); kept != nil && kept.Quiet {
		if c, ok := a.async.ledger(); ok {
			if _, err := c.MarkDelivered(a.async.background(), profile, completion.ID()); err != nil {
				log.Warn().Str("delegation", completion.ID()).Err(err).Msg("The failure of a quiet subagent could not be kept from its session")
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

// gaveUpCompletion builds the one failed completion of a give-up, on the route of the unit the subagent last stopped in, with the
// subagent's last summary and the end of its transcript, its secrets always masked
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
	// The result carries what the ledger row of the failure is read back with beside its task: its tasks, its subagents and its
	// conversation, which its delivery finds the parent's newest session by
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

// routeRecord returns the unit of a ledger row as far as its route tells it: its task and its result, for a unit whose own row could not be
// read
func routeRecord(route *authority.DelegationRoute) *record {
	r := &record{}
	for _, part := range []any{route.Task, route.Result} {
		if part == nil {
			continue
		}
		if data, err := json.Marshal(part); err == nil {
			if err := json.Unmarshal(data, r); err != nil {
				log.Debug().Str("delegation", route.ID).Err(err).Msg("Part of a background delegation's route could not be read")
			}
		}
	}
	return r
}

// owingUnits returns the units of the profile that a record owed its report still reports on, whose rows stay in the ledger until that
// report is settled, and false when the records could not be read
func (a *Agent) owingUnits(profile string) (map[string]bool, bool) {
	store, err := a.store()
	if err != nil {
		return nil, false
	}
	rows, err := store.Subagents().AutoResumeCandidates(context.WithoutCancel(a.ctx), profile, true)
	if err != nil {
		log.Debug().Str("profile", profile).Err(err).Msg("The subagents owed a report could not be read")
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

// autoResumeLines returns the lines the message of a unit adds for a subagent that did not finish: the notice that the scheduler continues
// it, or for one whose automatic resumes gave up the end of its transcript, or that it is not resumed on its own any more
func autoResumeLines(r *record, e *entry, tails map[int]string) []string {
	i := slices.Index(r.Indexes, e.TaskIndex)
	if i < 0 || i >= len(r.Subagents) || r.Subagents[i] == "" {
		return nil
	}
	if e.AutoGaveUp != "" {
		if tail := tails[e.TaskIndex]; tail != "" {
			return []string{"Last transcript tail:\n" + tail}
		}
		return []string{"Not resumed automatically any more; continue it by hand or re-dispatch it."}
	}
	if e.AutoResume == nil {
		return nil
	}
	return []string{noticeLine(r.Subagents[i], e.AutoResume)}
}

// ownsRecord reports whether the session may control the subagent of the record: the session or a session of its compression chain is
// among the record's owners
func ownsRecord(doc *jsonx.Object, session string, lineage func() []string) bool {
	owners := worktrees.Texts(doc.Value(recordOwners))
	if session != "" && slices.Contains(owners, session) {
		return true
	}
	return slices.ContainsFunc(lineage(), func(held string) bool { return held != "" && slices.Contains(owners, held) })
}

// parentTip returns the newest session of the parent's conversation, the one a compression continued it in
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

// profileFor returns the profile of the session: that of its run here, else the one the store keeps it under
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

// attemptsOf returns the automatic attempts the record spent, zero for a count it can't read
func attemptsOf(doc *jsonx.Object) int {
	n, err := (&authority.Subagent{Document: doc}).Attempts()
	if err != nil {
		return 0
	}
	return n
}

// lastStop returns what ended the record's last run: its failure reason, else its outcome
func lastStop(doc *jsonx.Object) string {
	return cmp.Or(textOf(doc.Value(recordFailure)), textOf(doc.Value(recordOutcome)), "unknown")
}

// firstStopped returns when the record first stopped, which the deadline counts from: its first stop across its runs, else its last stop,
// else now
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

// endpointKey returns the provider and address of the record's route as one text, which a pass resumes once
func endpointKey(doc *jsonx.Object) string {
	data, err := jsonx.Encode(doc.Value(recordEndpoint))
	if err != nil {
		return ""
	}
	return string(data)
}

// secondsAt returns the time of the seconds since the epoch
func secondsAt(seconds float64) time.Time {
	return time.Unix(0, int64(seconds*float64(time.Second)))
}

// clockOf returns the local time of day as HH:MM
func clockOf(t time.Time) string {
	return t.Local().Format("15:04")
}

// minutesOf returns a length in minutes, written as briefly as it reads exactly
func minutesOf(d time.Duration) string {
	return strconv.FormatFloat(d.Minutes(), 'g', 6, 64)
}
