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

// How often the loops of the profiles this icebath runs are looked at for a wakeup due
const check = 5 * time.Second

// The loops and heartbeats of the sessions: each wakeup a run of the runner host in the session it belongs to, which goes only while the
// session has no reply running and no standing goal drives it, the reply judged against the loop's end once it ended
type Loops struct {
	config *config.Config
	host   *runner.Runner

	mu sync.Mutex
	// Wakeups this icebath started whose loop is still to be told what came of them, by profile and session
	ending map[string]bool
	// The files of loops of every profile as read
	files shelf
	// woken takes one signal when this process writes a loops file.
	woken chan struct{}
	// watched lists the loops files the last look read, which the runner watches for other icebaths' writes. mu guards it.
	watched []string
}

func New(cfg *config.Config, host *runner.Runner) *Loops {
	return &Loops{config: cfg, host: host, ending: map[string]bool{}, woken: make(chan struct{}, 1)}
}

// Marks the wakeup of the profile's session as started here and its loop still to be told what came of it, or done with that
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

// The loops as a service of this icebath
func (l *Loops) Service() runner.Service {
	return runner.Service{Name: "loops", Title: "Loops", About: "Wakes the sessions whose loops and heartbeats are due", Claims: true}
}

// Start looks for wakeups due every few seconds while any profile has a loop or a heartbeat.
// Otherwise it sleeps until a loops write here, a watched loops file or a profile change wakes it.
func (l *Loops) Start(ctx context.Context, _ *runner.Runner) error {
	// A loop another icebath sets in a profile this one runs changes its loops file, which the runner watches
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

// Takes the wakeups due of each profile whose schedules this icebath runs, a profile a stop of icebath holds passed over, so a wakeup due
// meanwhile comes once the stop is lifted. It reports whether any profile has a loop or a heartbeat.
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

// loopFiles returns the loops files that the last look read.
func (l *Loops) loopFiles() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.watched)
}

// A wakeup taken from the store, to start once the lock of the loops is let go
type wake struct {
	session, kind, text, shown string
	writable                   []string
}

// Takes the wakeups of the profile that are due, each marked running before it starts so it never starts twice, and drops the loops of
// sessions that are gone or are of another profile. A wakeup marked running whose run is no longer going on anywhere, its icebath ended
// first, is let go
//
// due reports false only for a profile without loops and heartbeats.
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
				// A loop never wakes a session of another profile, such as one a copy of the profile's folder brought along
				delete(sets, session)
				continue
			}
			if loop := set.Loop; loop != nil && loop.Awaiting && lost(KindLoop, session) {
				loop.Awaiting, loop.Next = false, now
			}
			if beat := set.Heartbeat; beat != nil && beat.Awaiting && lost(KindHeartbeat, session) {
				beat.Awaiting = false
			}
			// One wakeup of a session at a time, and none while its own reply runs or a standing goal drives it
			waiting := set.waiting()
			// A session a compression continued hands its loop and its heartbeat on to the session the conversation goes on in, once no
			// wakeup of it runs, so they wake the conversation and not a session no turn runs in again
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
	// The look runs first on the kept copy, and the lock comes only when it would change something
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
		log.Warn().Str("profile", cfg.Profile()).Err(err).Msg("Could not read the loops")
		return true
	}
	for _, w := range wakes {
		l.fire(ctx, cfg, w)
	}
	return true
}

// Starts the wakeup as a run in its session, the loop told what came of it once it ended. A wakeup that could not start is taken back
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
		log.Warn().Str("session", w.session).Str("kind", w.kind).Err(err).Msg("A wakeup did not start")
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

// Writable sets the folders the session's loop or heartbeat wakeups change without asking.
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

// Changes what the session set under the lock of the loops
func (l *Loops) change(ctx context.Context, cfg *config.Config, session string, change func(set *Set)) {
	err := l.storeOf(cfg).Change(ctx, func(sets map[string]*Set) error {
		if set := sets[session]; set != nil {
			change(set)
		}
		return nil
	})
	if err != nil {
		log.Warn().Str("session", session).Err(err).Msg("Could not save a wakeup's result")
	}
}

// What came of a wakeup: a heartbeat waits for the session to sit idle again, a loop is judged against its end and waits for its next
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
	// A wakeup that icebath stopping, or a stop of icebath, cut off says nothing of its loop: the loop is let go as one whose icebath ended
	// is, and wakes again once icebath runs, or the stop is lifted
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
			log.Warn().Str("session", w.session).Err(err).Msg("The end of a loop could not be judged")
		}
	}
	var told string
	l.change(ctx, cfg, w.session, func(set *Set) {
		if set.Loop == nil || !set.Loop.Awaiting {
			return
		}
		told = l.complete(cfg, set.Loop, run, reply, judged, verdict)
	})
	if told != "" {
		if err := l.host.Note(ctx, w.session, told); err != nil {
			log.Warn().Str("session", w.session).Err(err).Msg("Could not tell the session its loop ended")
		}
	}
}

// Takes the reply of the loop's wakeup: ends or pauses the loop when the reply, the judge or the number of runs says so, otherwise sets the
// wait before the next. What the session is told of an end or a pause, empty when the loop goes on
func (l *Loops) complete(cfg *config.Config, loop *Loop, run *runner.Run, reply string, judged bool, verdict runner.Verdict) string {
	loop.Awaiting = false
	runs := strs.Count(loop.Fired, "run")
	stop := func(status, reason, told string) string {
		loop.Status, loop.Reason = status, reason
		return told
	}
	switch {
	case run.State == runner.Stopped:
		return stop(paused, "Its wakeup was stopped.", "The loop paused because its wakeup was stopped. /loop resume continues it, /loop stop ends it.")
	case run.State == runner.Failed:
		why := strs.Full(run.Reply.Failure)
		return stop(paused, "Its wakeup failed. "+why, "The loop paused because its wakeup failed. "+why+" /loop resume continues it, /loop stop ends it.")
	case completed(reply):
		return stop(done, "The agent said the task is done.", "The loop ended after "+runs+" because the task is done.")
	case judged && verdict.Done:
		return stop(done, "Its end condition was met. "+strs.Full(verdict.Reason), "The loop ended after "+runs+" because its end condition was met. "+strs.Full(verdict.Reason))
	case judged && verdict.Blocked:
		why := "Its end condition can't be met right now. " + strs.Full(verdict.Reason)
		return stop(paused, why, "The loop paused. "+why+" /loop resume continues it, /loop stop ends it.")
	case loop.Times > 0 && loop.Fired >= loop.Times:
		asked := strs.Count(loop.Times, "run") + " asked for."
		return stop(done, "It ran the "+asked, "The loop ended after the "+asked)
	case loop.MaxTicks > 0 && loop.Fired >= loop.MaxTicks:
		why := fmt.Sprintf("It reached the %d wakeup limit for loops.", loop.MaxTicks)
		return stop(paused, why, "The loop paused. "+why+" /loop resume continues it, /loop stop ends it.")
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
