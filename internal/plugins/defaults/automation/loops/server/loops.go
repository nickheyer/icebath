package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	loopsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/loops/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// check is the polling interval for checking active profiles for due wakeups.
const check = 5 * time.Second

// Loops manages scheduled loop and heartbeat wakeups across sessions.
type Loops struct {
	config *config.Config
	host   *runner.Runner
	// stores is told whenever a session's loop or heartbeat changes, so clients showing that session's controls stay current.
	stores *sessions.Registry

	mu sync.Mutex
	// Sessions ("profile/session") with a wakeup started by this process that is still completing.
	ending map[string]bool
	// Cached loops.json state per profile.
	files shelf
	// woken signals when this process writes a loops file.
	woken chan struct{}
	// watched lists the loops files read during the last tick so the runner can watch for external writes. Guarded by mu.
	watched []string
	// withheld tracks wakeups ("profile/session/kind") that had writable folders denied so the warning logs only once
	// until folders are granted again. Guarded by mu.
	withheld map[string]bool
}

func New(cfg *config.Config, host *runner.Runner, stores *sessions.Registry) *Loops {
	return &Loops{config: cfg, host: host, stores: stores, ending: map[string]bool{}, woken: make(chan struct{}, 1),
		withheld: map[string]bool{}}
}

// automated tells the session registry that the loop or heartbeat of session changed.
func (l *Loops) automated(session string) {
	if l.stores != nil {
		l.stores.Automated(session)
	}
}

// settling marks or clears whether a wakeup for profile/session is currently completing.
func (l *Loops) settling(profile, session string, on bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if on {
		l.ending[profile+"/"+session] = true
		return
	}
	delete(l.ending, profile+"/"+session)
}

func (l *Loops) settles(profile, session string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ending[profile+"/"+session]
}

func (l *Loops) Sources() []runner.Source {
	return []runner.Source{{Name: KindLoop, Title: "Loop"}, {Name: KindHeartbeat, Title: "Heartbeat"}}
}

// Service returns the runner service descriptor for loops.
func (l *Loops) Service() runner.Service {
	return runner.Service{Name: "loops", Title: "Loops", About: "Triggers scheduled loop and heartbeat wakeups for sessions", Claims: true}
}

// Start polls for due wakeups while any profile has a loop or heartbeat,
// sleeping until a local write, watched file change, or profile shift otherwise.
func (l *Loops) Start(ctx context.Context, _ *runner.Runner) error {
	// Watch loops files for edits made by other icebath processes.
	l.host.Watch(l.loopFiles)
	for ctx.Err() == nil {
		shifted := l.host.Shifted()
		var t *time.Timer
		var timer <-chan time.Time
		if l.tick(ctx) {
			t = time.NewTimer(check)
			timer = t.C
		}
		select {
		case <-ctx.Done():
		case <-l.woken:
		case <-shifted:
		case <-timer:
		}
		if t != nil {
			t.Stop()
		}
	}
	return nil
}

// tick checks due wakeups for each active profile (skipping paused profiles)
// and reports whether any profile has loops or heartbeats configured.
func (l *Loops) tick(ctx context.Context) bool {
	set := false
	var files []string
	for _, profile := range l.host.Starting() {
		cfg := l.config.In(profile)
		files = append(files, l.storeOf(cfg).path())
		set = l.due(ctx, cfg) || set
	}
	l.mu.Lock()
	l.watched = files
	l.mu.Unlock()
	return set
}

// loopFiles returns the loops files read during the most recent tick.
func (l *Loops) loopFiles() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.watched)
}

// wake describes a due wakeup ready to dispatch after releasing the store lock.
type wake struct {
	session, kind string
	// claim names this wakeup on the loop or heartbeat it was claimed from.
	claim       string
	text, shown string
	writable    []string
	// quiet wakeups deliver only their final reply to a linked chat: every heartbeat, and a loop set in the fixed-schedule heartbeat
	// form.
	quiet bool
	// by is the chat sender who configured the loop or heartbeat, or zero when configured locally or by a client. Wakeups run under this
	// author so commands stay within their chat permissions and cannot relax session protections.
	by tools.Author
}

// claimSize is the number of random bytes in the name given to each claimed wakeup.
const claimSize = 16

// claimRequest returns the admission request ID of a claimed wakeup. The first attempt uses the claim alone, so the session admits a
// wakeup at most once; a resumed attempt sends a new message and gets its own ID. It is empty when the claim is unknown.
func claimRequest(kind, claim string, attempt int) string {
	if claim == "" {
		return ""
	}
	if attempt <= 1 {
		return kind + ":" + claim
	}
	return kind + ":" + claim + ":" + strconv.Itoa(attempt)
}

// claimOf returns the claim named in a wakeup's admission request ID, or "" when the ID names none.
func claimOf(request string) string {
	kind, rest, found := strings.Cut(request, ":")
	if !found || (kind != KindLoop && kind != KindHeartbeat) {
		return ""
	}
	claim, _, _ := strings.Cut(rest, ":")
	return claim
}

// usedAt returns when session was last used, or zero when unknown.
func usedAt(session *sessionsv1.Session) time.Time {
	if session.GetUpdated() == nil {
		return time.Time{}
	}
	return session.GetUpdated().AsTime()
}

// due dispatches due wakeups for cfg, claims them before launch to prevent duplicates,
// clears orphaned claims, and removes entries for missing or cross-profile sessions.
// It returns false only when the profile has no loops or heartbeats configured.
func (l *Loops) due(ctx context.Context, cfg *config.Config) bool {
	listed, err := l.storeOf(cfg).Load()
	if err == nil && len(listed) == 0 {
		return false
	}
	store, err := l.host.Store(cfg)
	if err != nil {
		return true
	}
	now := time.Now()
	live := map[string]bool{}
	for _, record := range l.host.Live(cfg.Profile()) {
		live[record.Source+"/"+record.Origin] = true
	}
	lost := func(kind, session string) bool {
		return !live[kind+"/"+session] && !l.settles(cfg.Profile(), session)
	}
	// A wakeup is claimed only when its run can start: settings that cannot be read or parsed would fail the run before its turn, and
	// the refund would claim the same tick again on every check.
	startable := sync.OnceValue(func() bool { return cfg.Available() == nil && cfg.Parseable() == nil })
	var wakes []wake
	look := func(sets map[string]*Set) error {
		for session, set := range sets {
			found, err := store.Get(ctx, session)
			if errors.Is(err, sessions.ErrNotFound) || (err == nil && found.GetProfile() != cfg.Profile()) {
				// Remove entries for missing sessions or sessions belonging to another profile.
				delete(sets, session)
				continue
			}
			// A claim with no run left never reached its turn (icebath stopped between the claim and the run, or the run was cut off
			// while it waited) and is refunded, or it started and its run was cut off without recovery, which counts it.
			if loop := set.Loop; loop != nil && loop.Awaiting && lost(KindLoop, session) {
				if loop.Started {
					// The turn's reply is unknown, so only the run limits apply, and the next wakeup keeps its usual delay.
					loop.settle()
					loop.Next = loop.Last.Add(loop.Delay)
					loop.capped()
				} else {
					loop.unclaim()
				}
			}
			if beat := set.Heartbeat; beat != nil && beat.Awaiting && lost(KindHeartbeat, session) {
				if beat.Started {
					beat.settle()
				} else {
					beat.unclaim()
				}
			}
			// Allow at most one wakeup per session at a time, and skip busy or goal-driven sessions.
			waiting := set.waiting()
			// Migrate loops and heartbeats from compressed sessions to the active continuation tip once idle.
			if err == nil && !waiting && found.GetEndReason() == sessions.EndCompression {
				if tip, err := store.Tip(ctx, session); err == nil && tip != "" && tip != session {
					follow(sets, session, tip)
					superseded(set)
					continue
				}
			}
			// A conversation boundary ends the schedule of the conversation that ended.
			if err == nil && !waiting && found.GetEnded() != nil && sessions.Boundary(found.GetEndReason()) {
				concluded(set, found.GetEnded().AsTime())
			}
			if err != nil || waiting || !l.host.Idle(session) || l.host.Owned(ctx, session) {
				continue
			}
			// A wakeup whose setter may no longer write in the session's chat waits, uncounted, and fires once they may again.
			if loop := set.Loop; loop != nil && loop.Status == active && loop.Prompt != "" && !now.Before(loop.Next) &&
				l.host.Refuses(ctx, cfg, session, loop.By) == "" {
				if !startable() {
					continue
				}
				loop.Prior, loop.Claim = loop.Last, strs.Random(claimSize)
				loop.Fired++
				loop.Last, loop.Awaiting = now, true
				wakes = append(wakes, wake{session: session, kind: KindLoop, claim: loop.Claim, text: loop.wakeup(), shown: loop.shown(),
					writable: loop.Writable, quiet: loop.Quiet, by: loop.By})
				continue
			}
			beat := set.Heartbeat
			if beat == nil || beat.Prompt == "" {
				continue
			}
			// Missed ticks coalesce: the claim anchors the next tick at now, however many intervals went by.
			if next := beat.next(usedAt(found)); !next.IsZero() && !now.Before(next) && startable() &&
				l.host.Refuses(ctx, cfg, session, beat.By) == "" {
				beat.Prior, beat.Claim = beat.Last, strs.Random(claimSize)
				beat.Count++
				beat.Last, beat.Awaiting = now, true
				wakes = append(wakes, wake{session: session, kind: KindHeartbeat, claim: beat.Claim, text: beat.wakeup(), shown: beat.shown(),
					writable: beat.Writable, quiet: true, by: beat.By})
			}
		}
		return nil
	}
	// Inspect the cached copy first so we only acquire the store lock when state changes.
	if listed != nil {
		before, _ := json.Marshal(listed)
		look(listed)
		if after, _ := json.Marshal(listed); bytes.Equal(before, after) {
			return true
		}
		wakes = nil
	}
	err = l.storeOf(cfg).Change(ctx, look)
	if err != nil {
		log.Warn().Str("profile", cfg.Profile()).Err(err).Msg("Failed to read loops state")
		return true
	}
	for _, w := range wakes {
		l.fire(ctx, cfg, w)
	}
	return true
}

// fire dispatches a wakeup run and refunds its claim if dispatch fails. The run is attributed to the schedule creator so any
// commands stay within their chat permissions.
func (l *Loops) fire(ctx context.Context, cfg *config.Config, w wake) {
	l.settling(cfg.Profile(), w.session, true)
	_, err := l.host.Dispatch(ctx, runner.Request{Profile: cfg.Profile(), Source: w.kind, Origin: w.session, Title: titleOf(w.kind),
		Session: w.session, Text: w.text, Display: w.shown, Author: w.by, WhenIdle: true, Settings: toolsconfig.JobSettings(l.granted(ctx, cfg, w)),
		RequestID: claimRequest(w.kind, w.claim, 1), Quiet: w.quiet, Prepare: l.admission(cfg, w)},
		func(run *runner.Run) { l.ended(cfg, w, run) })
	if err == nil {
		return
	}
	l.settling(cfg.Profile(), w.session, false)
	if !errors.Is(err, runner.ErrBusy) {
		log.Warn().Str("session", w.session).Str("kind", w.kind).Err(err).Msg("Failed to start wakeup")
	}
	l.refund(context.WithoutCancel(ctx), cfg, w)
}

// granted returns the unattended writable folders allowed for this wakeup. Local schedules keep their folders. Chat-created
// schedules retain writable folders only while their creator can still relax protections in the session's chat; restricted,
// demoted, or unreachable creators receive nil regardless of who added the folders. Warnings are deduplicated until re-granted.
func (l *Loops) granted(ctx context.Context, cfg *config.Config, w wake) []string {
	if len(w.writable) == 0 || w.by == (tools.Author{}) {
		return w.writable
	}
	why := "No sender is authorized for the user who created this schedule in this chat."
	if allowed, fronts := l.host.Allows(ctx, cfg, w.session, w.by); fronts {
		why = allowed.Guarded
	}
	key := cfg.Profile() + "/" + w.session + "/" + w.kind
	l.mu.Lock()
	logged := l.withheld[key]
	if why == "" {
		delete(l.withheld, key)
	} else {
		l.withheld[key] = true
	}
	l.mu.Unlock()
	if why == "" {
		return w.writable
	}
	if !logged {
		log.Warn().Str("profile", cfg.Profile()).Str("session", w.session).Str("kind", w.kind).Strs("folders", w.writable).Str("reason", why).
			Msg("Scheduled wakeup requires approval before writing to its writable folders because its creator cannot relax protections in this chat")
	}
	return nil
}

// titleOf returns the display title of a wakeup kind.
func titleOf(kind string) string {
	if kind == KindHeartbeat {
		return "Heartbeat"
	}
	return "Loop"
}

// admission returns the check a claimed wakeup passes right before its turn begins. Time can pass between the claim and the turn
// (a slot under the profile limit, a pause), so a wakeup that may no longer start ends without running, and ended refunds its claim.
func (l *Loops) admission(cfg *config.Config, w wake) func(ctx context.Context, run *runner.Run) (string, *runner.Reply, error) {
	return func(ctx context.Context, _ *runner.Run) (string, *runner.Reply, error) {
		if why := l.admit(ctx, cfg, w); why != "" {
			return "", &runner.Reply{Session: w.session, Stopped: true, Unstarted: true, Failure: why}, nil
		}
		return "", nil, nil
	}
}

// admit returns why a claimed wakeup may no longer start, or "" when it starts now. The session must still be open, idle, and free of
// an active goal, the profile must not be paused, the claim must still be the one in flight on an active loop or heartbeat set or
// resumed after any conversation boundary of its session, and the person who set it from a chat must still be allowed in that chat. The last check and the mark that the wakeup started are one locked write,
// so a pause, stop, or replacement either lands first and refuses the wakeup, or lands after it and leaves the wakeup counted.
func (l *Loops) admit(ctx context.Context, cfg *config.Config, w wake) string {
	store, err := l.host.Store(cfg)
	if err != nil {
		return "Could not read the session before the wakeup started. " + strs.Full(err.Error())
	}
	found, err := store.Get(ctx, w.session)
	switch {
	case errors.Is(err, sessions.ErrNotFound), err == nil && found.GetProfile() != cfg.Profile():
		return "The session no longer exists."
	case err != nil:
		return "Could not read the session before the wakeup started. " + strs.Full(err.Error())
	case found.GetEndReason() == sessions.EndCompression:
		return fmt.Sprintf("The session continued in a new session after compression, so the %s moves there before its next wakeup.", w.kind)
	case l.host.Held(cfg.Profile()) != "":
		return "icebath was paused before the wakeup started, so the wakeup runs after it resumes."
	case !l.host.Idle(w.session):
		return "The session became busy before the wakeup started, so the wakeup runs once the session is idle."
	case l.host.Owned(ctx, w.session):
		return "The session's goal took over before the wakeup started, so the wakeup runs once the goal pauses or ends."
	}
	var ended time.Time
	if found.GetEnded() != nil && sessions.Boundary(found.GetEndReason()) {
		ended = found.GetEnded().AsTime()
	}
	why := fmt.Sprintf("The %s changed before its wakeup started.", w.kind)
	err = l.storeOf(cfg).Change(ctx, func(sets map[string]*Set) error {
		in := flightOf(sets[w.session], w.kind, w.claim)
		refused := ""
		if in.claimed {
			refused = l.host.Refuses(ctx, cfg, w.session, in.by)
		}
		switch {
		case !in.claimed:
		case in.status != active:
			why = fmt.Sprintf("The %s was paused or ended before its wakeup started.", w.kind)
		case !ended.IsZero() && in.since.Before(ended):
			why = "The session ended before the wakeup started."
		case refused != "":
			// The person who set it lost access in the session's chat after the claim; the refunded tick waits for them.
			why = refused + " The wakeup did not run."
		default:
			*in.started, why = true, ""
		}
		return nil
	})
	if err != nil {
		return "Could not save the loop state before the wakeup started. " + strs.Full(err.Error())
	}
	return why
}

// refund rewinds the claim of a wakeup that never started, so its tick stays due instead of being consumed. A loop or heartbeat that
// was stopped, replaced, or claimed again since keeps its newer state.
func (l *Loops) refund(ctx context.Context, cfg *config.Config, w wake) {
	l.change(ctx, cfg, w.session, func(set *Set) { unclaim(set, w.kind, w.claim) })
}

// unstarted refunds the wakeup's claim when it is still in flight without having passed its admission check, and reports whether it
// did. A run that failed before its turn (its settings could not be read, or icebath stopped it first) consumes nothing.
func (l *Loops) unstarted(ctx context.Context, cfg *config.Config, w wake) bool {
	refunded := false
	l.change(ctx, cfg, w.session, func(set *Set) {
		if in := flightOf(set, w.kind, w.claim); in.claimed && !*in.started {
			refunded = unclaim(set, w.kind, w.claim)
		}
	})
	return refunded
}

// unset is returned when modifying a loop or heartbeat on a session that has no entry for that kind.
type unset string

func (u unset) Error() string {
	if string(u) == KindHeartbeat {
		return "No heartbeat is configured for this session. Create a heartbeat with /heartbeat every <interval> <prompt>."
	}
	return "No loop is configured for this session. Create a loop with /loop [interval] <prompt>."
}

// Writable replaces the extra unattended writable folders for a session's loop or heartbeat (beyond the session directory) and
// returns a confirmation message. Schedule, run count, and creation time remain unchanged, and active entries on ancestor
// sessions in the compression lineage are adopted. Guarded senders (tools.GuardOf) can remove folders but cannot add new ones.
// Returns unset if the session has no entry for kind.
func (l *Loops) Writable(ctx context.Context, cfg *config.Config, session, kind string, folders []string) (string, error) {
	if kind != KindLoop && kind != KindHeartbeat {
		return "", errors.New("Specify either loop or heartbeat.")
	}
	if _, err := l.owned(ctx, cfg, session); err != nil {
		return "", err
	}
	checked, err := toolsconfig.JobFolders(folders)
	if err != nil {
		return "", err
	}
	guard := tools.GuardOf(ctx)
	earlier := l.earlier(ctx, cfg, session)
	err = l.storeOf(cfg).Change(ctx, func(sets map[string]*Set) error {
		adopt(sets, session, earlier)
		held := ownersOf(sets, session, earlier).set
		var writable *[]string
		switch {
		case kind == KindLoop && held.Loop != nil:
			writable = &held.Loop.Writable
		case kind == KindHeartbeat && held.Heartbeat != nil:
			writable = &held.Heartbeat.Writable
		default:
			return unset(kind)
		}
		if added := widened(*writable, checked); guard != "" && added != "" {
			return fmt.Errorf("%s was not added to the folders %s wakeups change without asking. %s", added, kind, guard)
		}
		*writable = checked
		return nil
	})
	if err != nil {
		return "", err
	}
	return writableSaid(kind, checked), nil
}

// widened returns the first folder of next that held lacks, or "" when next adds none.
func widened(held, next []string) string {
	for _, folder := range next {
		if !slices.Contains(held, folder) {
			return folder
		}
	}
	return ""
}

// writableSaid formats a summary of the configured writable folders for kind.
func writableSaid(kind string, folders []string) string {
	if len(folders) == 0 {
		return titleOf(kind) + " wakeups have no custom writable folders and use the profile default."
	}
	return titleOf(kind) + " wakeups may change files in " + strings.Join(folders, ", ") + " without asking."
}

// Tighten implements runner.Tightener: when session moves into a restricted chat, it clears unattended writable folders from
// every loop and heartbeat across session's compression lineage because future wakeups will read shared chat input.
// Returns the cleared folders while keeping schedules, run counts, and creation times intact.
func (l *Loops) Tighten(ctx context.Context, cfg *config.Config, session string) ([]string, error) {
	store, err := l.host.Store(cfg)
	if err != nil {
		return nil, err
	}
	tip, err := store.Tip(ctx, session)
	if err != nil {
		return nil, err
	}
	chain, err := store.Lineage(ctx, cmp.Or(tip, session))
	if err != nil {
		return nil, err
	}
	chain = append(chain, session)
	var cleared []string
	err = l.storeOf(cfg).Change(ctx, func(sets map[string]*Set) error {
		cleared = nil
		for _, id := range chain {
			set := sets[id]
			if set == nil {
				continue
			}
			if set.Loop != nil {
				cleared, set.Loop.Writable = append(cleared, set.Loop.Writable...), nil
			}
			if set.Heartbeat != nil {
				cleared, set.Heartbeat.Writable = append(cleared, set.Heartbeat.Writable...), nil
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(cleared)
	return slices.Compact(cleared), nil
}

// change updates a session's loop or heartbeat under the store lock.
func (l *Loops) change(ctx context.Context, cfg *config.Config, session string, change func(set *Set)) {
	err := l.storeOf(cfg).Change(ctx, func(sets map[string]*Set) error {
		if set := sets[session]; set != nil {
			change(set)
		}
		return nil
	})
	if err != nil {
		log.Warn().Str("session", session).Err(err).Msg("Failed to save wakeup result")
	}
}

// uncounted reports whether halt stopped a wakeup due to shutdown, pause, or profile move rather than an explicit stop.
func uncounted(halt string) bool {
	return slices.Contains([]string{runner.HaltShutdown, runner.HaltPaused, runner.HaltProfile}, halt)
}

// ended updates heartbeat or loop state after a wakeup run finishes. State is saved even while icebath stops, so the next process
// finds each loop and heartbeat as this one left it.
func (l *Loops) ended(cfg *config.Config, w wake, run *runner.Run) {
	ctx := l.host.Context()
	keep := context.WithoutCancel(ctx)
	defer l.settling(cfg.Profile(), w.session, false)
	// A wakeup that never started, refused right before its turn, stopped while it waited, or failed before its admission check,
	// consumes nothing.
	if run.Reply.Unstarted {
		l.refund(keep, cfg, w)
		return
	}
	if l.unstarted(keep, cfg, w) {
		return
	}
	if w.kind == KindHeartbeat {
		l.change(keep, cfg, w.session, func(set *Set) {
			if beat := set.Heartbeat; beat.claimed(w.claim) {
				if run.State == runner.Stopped && uncounted(run.Reply.Halt) {
					beat.unclaim()
					return
				}
				beat.settle()
				beat.Last = time.Now()
			}
		})
		return
	}
	// Shutdown, pause, or profile-move halts do not count against the loop, so rewind the claim and keep it active.
	if run.State == runner.Stopped && uncounted(run.Reply.Halt) {
		l.change(keep, cfg, w.session, func(set *Set) {
			if loop := set.Loop; loop.claimed(w.claim) {
				loop.unclaim()
				loop.Next = time.Now()
			}
		})
		return
	}
	reply := strings.TrimSpace(run.Reply.Text)
	var verdict runner.Verdict
	judged := false
	if sets, err := l.storeOf(cfg).Load(); err == nil && sets[w.session] != nil && sets[w.session].Loop.claimed(w.claim) &&
		run.State == runner.Done && !completed(reply) && sets[w.session].Loop.Until != "" && reply != "" {
		found, err := l.host.Judge(ctx, cfg, w.session, sets[w.session].Loop.Until, reply)
		judged = err == nil
		verdict = found
		if err != nil && !errors.Is(err, runner.ErrNoJudge) {
			log.Warn().Str("session", w.session).Err(err).Msg("Failed to evaluate loop end condition")
		}
	}
	var notice string
	l.change(keep, cfg, w.session, func(set *Set) {
		if !set.Loop.claimed(w.claim) {
			return
		}
		notice = l.complete(cfg, set.Loop, run, reply, judged, verdict)
	})
	if notice != "" {
		if err := l.host.Note(ctx, w.session, notice); err != nil {
			log.Warn().Str("session", w.session).Err(err).Msg("Failed to notify session of loop completion")
		}
	}
}

// complete updates loop state after a wakeup finishes and returns a notification message if it paused or ended, or "".
func (l *Loops) complete(cfg *config.Config, loop *Loop, run *runner.Run, reply string, judged bool, verdict runner.Verdict) string {
	loop.settle()
	runs := strs.Count(loop.Fired, "run")
	stop := func(status, reason, notice string) string {
		loop.Status, loop.Reason = status, reason
		return notice
	}
	switch {
	case run.State == runner.Stopped:
		return stop(paused, "Wakeup was stopped.", "Loop paused because the wakeup was stopped. Use /loop resume to continue or /loop stop to end it.")
	case run.State == runner.Failed:
		why := strs.Full(run.Reply.Failure)
		return stop(paused, "Wakeup failed: "+why, "Loop paused because the wakeup failed: "+why+" Use /loop resume to continue or /loop stop to end it.")
	case completed(reply):
		return stop(done, "The agent marked the task complete.", "Loop ended after "+runs+" because the task is complete.")
	case judged && verdict.Done:
		return stop(done, "End condition met. "+strs.Full(verdict.Reason), "Loop ended after "+runs+" because the end condition was met. "+strs.Full(verdict.Reason))
	case judged && verdict.Blocked:
		why := "End condition is currently blocked. " + strs.Full(verdict.Reason)
		return stop(paused, why, "Loop paused. "+why+" Use /loop resume to continue or /loop stop to end it.")
	}
	if notice := loop.capped(); notice != "" {
		return notice
	}
	if loop.Mode == modePaced {
		floor, ceiling := cfg.GetDuration(loopsconfig.Floor), cfg.GetDuration(loopsconfig.Ceiling)
		next := digest(reply)
		if next == loop.Digest {
			loop.Delay = min(max(loop.Delay, floor)*2, max(ceiling, floor))
		} else {
			loop.Delay = floor
		}
		loop.Digest = next
	} else {
		loop.Delay = loop.Interval
	}
	loop.Next = time.Now().Add(loop.Delay)
	return ""
}

// capped ends the loop once it used up the runs asked for, or pauses it at the profile's run limit, and returns the notice that says
// so, or "" while runs remain.
func (l *Loop) capped() string {
	switch {
	case l.Times > 0 && l.Fired >= l.Times:
		asked := strs.Count(l.Times, "run") + "."
		l.Status, l.Reason = done, "Completed requested "+asked
		return "Loop ended after completing " + asked
	case l.MaxTicks > 0 && l.Fired >= l.MaxTicks:
		why := fmt.Sprintf("Reached the %d wakeup limit.", l.MaxTicks)
		l.Status, l.Reason = paused, why
		return "Loop paused. " + why + " Use /loop resume to continue or /loop stop to end it."
	}
	return ""
}
