package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	loopsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/loops/config"
	filesconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/files/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// check is the polling interval for checking active profiles for due wakeups.
const check = 5 * time.Second

// Loops manages scheduled loop and heartbeat wakeups across sessions.
type Loops struct {
	config *config.Config
	host   *runner.Runner

	mu sync.Mutex
	// Sessions ("profile/session") with a wakeup started by this process that is still completing.
	ending map[string]bool
	// Cached loops.json state per profile.
	files shelf
	// woken signals when this process writes a loops file.
	woken chan struct{}
	// watched lists the loops files read during the last tick so the runner can watch for external writes. Guarded by mu.
	watched []string
}

func New(cfg *config.Config, host *runner.Runner) *Loops {
	return &Loops{config: cfg, host: host, ending: map[string]bool{}, woken: make(chan struct{}, 1)}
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
	session, kind, text, shown string
	writable                   []string
}

// due dispatches due wakeups for cfg, marks them awaiting before launch to prevent duplicates,
// clears orphaned awaiting flags, and removes entries for missing or cross-profile sessions.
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
	var wakes []wake
	look := func(sets map[string]*Set) error {
		for session, set := range sets {
			found, err := store.Get(ctx, session)
			if errors.Is(err, sessions.ErrNotFound) || (err == nil && found.GetProfile() != cfg.Profile()) {
				// Remove entries for missing sessions or sessions belonging to another profile.
				delete(sets, session)
				continue
			}
			if loop := set.Loop; loop != nil && loop.Awaiting && lost(KindLoop, session) {
				loop.Awaiting, loop.Next = false, now
			}
			if beat := set.Heartbeat; beat != nil && beat.Awaiting && lost(KindHeartbeat, session) {
				beat.Awaiting = false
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
			if err != nil || waiting || !l.host.Idle(session) || l.host.Owned(ctx, session) {
				continue
			}
			if loop := set.Loop; loop != nil && loop.Status == active && !now.Before(loop.Next) {
				loop.Fired++
				loop.Last, loop.Awaiting = now, true
				wakes = append(wakes, wake{session: session, kind: KindLoop, text: loop.wakeup(), shown: loop.shown(), writable: loop.Writable})
				continue
			}
			beat := set.Heartbeat
			if beat == nil || beat.Status != active {
				continue
			}
			quiet := beat.anchor()
			if updated := found.GetUpdated().AsTime(); found.GetUpdated() != nil && updated.After(quiet) {
				quiet = updated
			}
			if now.Sub(quiet) >= beat.Interval {
				beat.Count++
				beat.Last, beat.Awaiting = now, true
				wakes = append(wakes, wake{session: session, kind: KindHeartbeat, text: beat.wakeup(), shown: beat.shown(),
					writable: beat.Writable})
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

// fire dispatches a wakeup run and rolls back state if dispatch fails.
func (l *Loops) fire(ctx context.Context, cfg *config.Config, w wake) {
	title := "Loop"
	if w.kind == KindHeartbeat {
		title = "Heartbeat"
	}
	l.settling(cfg.Profile(), w.session, true)
	_, err := l.host.Dispatch(ctx, runner.Request{Profile: cfg.Profile(), Source: w.kind, Origin: w.session, Title: title, Session: w.session,
		Text: w.text, Display: w.shown, WhenIdle: true, Settings: filesconfig.JobSettings(w.writable)},
		func(run *runner.Run) { l.ended(cfg, w, run) })
	if err == nil {
		return
	}
	l.settling(cfg.Profile(), w.session, false)
	if !errors.Is(err, runner.ErrBusy) {
		log.Warn().Str("session", w.session).Str("kind", w.kind).Err(err).Msg("Failed to start wakeup")
	}
	l.change(context.WithoutCancel(ctx), cfg, w.session, func(set *Set) {
		switch {
		case w.kind == KindLoop && set.Loop != nil:
			set.Loop.Fired = max(set.Loop.Fired-1, 0)
			set.Loop.Awaiting = false
		case w.kind == KindHeartbeat && set.Heartbeat != nil:
			set.Heartbeat.Count = max(set.Heartbeat.Count-1, 0)
			set.Heartbeat.Awaiting = false
		}
	})
}

// Writable sets the directories that wakeups for a session's loop or heartbeat can modify without prompting.
func (l *Loops) Writable(ctx context.Context, cfg *config.Config, session, kind string, folders []string) error {
	checked, err := filesconfig.JobFolders(folders)
	if err != nil {
		return err
	}
	l.change(ctx, cfg, session, func(set *Set) {
		switch {
		case kind == KindLoop && set.Loop != nil:
			set.Loop.Writable = checked
		case kind == KindHeartbeat && set.Heartbeat != nil:
			set.Heartbeat.Writable = checked
		}
	})
	return nil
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

// ended updates heartbeat or loop state after a wakeup run finishes.
func (l *Loops) ended(cfg *config.Config, w wake, run *runner.Run) {
	ctx := l.host.Context()
	defer l.settling(cfg.Profile(), w.session, false)
	if w.kind == KindHeartbeat {
		l.change(ctx, cfg, w.session, func(set *Set) {
			if set.Heartbeat != nil {
				set.Heartbeat.Awaiting, set.Heartbeat.Last = false, time.Now()
			}
		})
		return
	}
	// Shutdown or pause halts do not count against the loop; clear Awaiting so it can resume later.
	if run.State == runner.Stopped && (run.Reply.Halt == runner.HaltShutdown || run.Reply.Halt == runner.HaltPaused) {
		l.change(ctx, cfg, w.session, func(set *Set) {
			if set.Loop != nil && set.Loop.Awaiting {
				set.Loop.Awaiting, set.Loop.Next = false, time.Now()
			}
		})
		return
	}
	reply := strings.TrimSpace(run.Reply.Text)
	var verdict runner.Verdict
	judged := false
	if sets, err := l.storeOf(cfg).Load(); err == nil && sets[w.session] != nil && sets[w.session].Loop != nil && run.State == runner.Done &&
		!completed(reply) && sets[w.session].Loop.Until != "" && reply != "" {
		found, err := l.host.Judge(ctx, cfg, w.session, sets[w.session].Loop.Until, reply)
		judged = err == nil
		verdict = found
		if err != nil && !errors.Is(err, runner.ErrNoJudge) {
			log.Warn().Str("session", w.session).Err(err).Msg("Failed to evaluate loop end condition")
		}
	}
	var notice string
	l.change(ctx, cfg, w.session, func(set *Set) {
		if set.Loop == nil || !set.Loop.Awaiting {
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
	loop.Awaiting = false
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
	case loop.Times > 0 && loop.Fired >= loop.Times:
		asked := strs.Count(loop.Times, "run") + "."
		return stop(done, "Completed requested "+asked, "Loop ended after completing "+asked)
	case loop.MaxTicks > 0 && loop.Fired >= loop.MaxTicks:
		why := fmt.Sprintf("Reached the %d wakeup limit.", loop.MaxTicks)
		return stop(paused, why, "Loop paused. "+why+" Use /loop resume to continue or /loop stop to end it.")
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
