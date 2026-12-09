package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	loopsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/loops/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Words of the setting under the key as the settings write it when they write it with a reference, which is said as it is written and
// never as the value of the variable it names. The words given else
func writtenOr(cfg *config.Config, key, words string) string {
	if text, ok := cfg.Written(key).(string); ok && config.Referencing(text) {
		return strings.TrimSpace(text)
	}
	return words
}

// Words of the controls of a loop or a heartbeat
const (
	verbStatus = "status"
	verbPause  = "pause"
	verbResume = "resume"
	verbStop   = "stop"
	verbHelp   = "help"
)

// The control a word of /loop or /heartbeat names, empty for none, so the text is a new loop or heartbeat
func control(text string) string {
	switch word := strings.ToLower(strings.TrimSpace(text)); word {
	case "", verbStatus:
		return verbStatus
	case verbPause, verbResume, verbHelp:
		return word
	case verbStop, "clear", "cancel", "off":
		return verbStop
	case "--help", "-h":
		return verbHelp
	}
	return ""
}

// Refusal of a session that is not of the profile of the settings
func (l *Loops) owned(ctx context.Context, cfg *config.Config, session string) error {
	store, err := l.host.Store(cfg)
	if err != nil {
		return err
	}
	found, err := store.Get(ctx, session)
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		return fmt.Errorf("There is no session %s.", session)
	case err != nil:
		return err
	case found.GetProfile() != cfg.Profile():
		return fmt.Errorf("The session %s belongs to another profile.", session)
	}
	return nil
}

// The sessions a compression continued into the session, the nearest first, when the session is where its conversation goes on now: what
// a command in it adopts of their loops and heartbeats. None for a session no summary continued, one a summary continued itself, or when
// the store can't tell, and the scan of the loops hands them on then
func (l *Loops) earlier(ctx context.Context, cfg *config.Config, session string) []string {
	store, err := l.host.Store(cfg)
	if err != nil {
		return nil
	}
	if tip, err := store.Tip(ctx, session); err != nil || tip != session {
		return nil
	}
	chain, err := store.Lineage(ctx, session)
	if err != nil {
		return nil
	}
	var out []string
	for i := len(chain) - 1; i >= 0; i-- {
		if chain[i] != session {
			out = append(out, chain[i])
		}
	}
	return out
}

// Answers /loop in the session: how its loop stands, a control of it, or a new loop
func (l *Loops) Loop(ctx context.Context, cfg *config.Config, session, argument string) (string, error) {
	if verb := control(argument); verb != "" {
		return l.Control(ctx, cfg, session, KindLoop, verb)
	}
	args, err := parseLoop(argument)
	if err != nil {
		return "", err
	}
	return l.SetLoop(ctx, cfg, session, args.interval, args.prompt, args.times, args.until)
}

// Answers /heartbeat in the session: how its heartbeat stands, a control of it, or a new heartbeat
func (l *Loops) Heartbeat(ctx context.Context, cfg *config.Config, session, argument string) (string, error) {
	if verb := control(argument); verb != "" {
		return l.Control(ctx, cfg, session, KindHeartbeat, verb)
	}
	interval, prompt, err := parseHeartbeat(argument)
	if err != nil {
		return "", err
	}
	return l.SetHeartbeat(ctx, cfg, session, interval, prompt)
}

// Sets a loop on the session in place of the one it had: on the interval, at its own pace for none, for the runs given, none for no end,
// until the condition holds when one is given. Its first wakeup goes at once. What the session is told of it
func (l *Loops) SetLoop(ctx context.Context, cfg *config.Config, session string, interval time.Duration, prompt string, times int,
	until string) (string, error) {
	if err := l.owned(ctx, cfg, session); err != nil {
		return "", err
	}
	if strings.TrimSpace(prompt) == "" {
		return "", errors.New("The loop needs a prompt.")
	}
	now := time.Now()
	loop := &Loop{Prompt: strings.TrimSpace(prompt), Status: active, Mode: modePaced, Times: max(times, 0), Until: strings.TrimSpace(until),
		Created: now, Next: now, Delay: cfg.GetDuration(loopsconfig.Floor)}
	raised := false
	if interval > 0 {
		shortest := cfg.GetDuration(loopsconfig.MinInterval)
		raised = interval < shortest
		loop.Mode, loop.Interval = modeInterval, max(interval, shortest)
		loop.Delay = loop.Interval
	}
	if loop.Times == 0 {
		loop.MaxTicks = cfg.GetInt(loopsconfig.MaxTicks)
	}
	replacing := false
	earlier := l.earlier(ctx, cfg, session)
	err := l.storeOf(cfg).Change(ctx, func(sets map[string]*Set) error {
		adopt(sets, session, earlier)
		set := of(sets, session)
		replacing = set.Loop != nil && set.Loop.Status != done
		set.Loop = loop
		return nil
	})
	if err != nil {
		return "", err
	}
	lines := []string{"The loop is set, " + loop.cadence() + ": " + loop.Prompt}
	if replacing {
		lines = append(lines, "It replaces the loop this session had.")
	}
	if raised {
		lines = append(lines, "The interval was raised to the minimum loop interval, "+
			writtenOr(cfg, loopsconfig.MinInterval, strs.Span(loop.Interval))+".")
	}
	if loop.Mode == modePaced {
		lines = append(lines, fmt.Sprintf("It sets its own pace, waiting %s after each report that changed and up to %s while nothing does.",
			writtenOr(cfg, loopsconfig.Floor, strs.Span(cfg.GetDuration(loopsconfig.Floor))),
			writtenOr(cfg, loopsconfig.Ceiling, strs.Span(cfg.GetDuration(loopsconfig.Ceiling)))))
	}
	switch {
	case loop.Times > 0:
		lines = append(lines, "It runs "+strs.Count(loop.Times, "time")+", then ends.")
	case loop.MaxTicks > 0:
		lines = append(lines, "It pauses after "+writtenOr(cfg, loopsconfig.MaxTicks, strs.Count(loop.MaxTicks, "wakeup"))+".")
	}
	if loop.Until != "" {
		lines = append(lines, "It ends when this is true: "+loop.Until+".")
	}
	lines = append(lines, "The first wakeup goes once the session is idle. /loop status, /loop pause, /loop resume and /loop stop control it.")
	return strings.Join(lines, "\n"), nil
}

// Sets a heartbeat on the session in place of the one it had, coming back each time the session sits idle for the interval. What the session is
// told of it
func (l *Loops) SetHeartbeat(ctx context.Context, cfg *config.Config, session string, interval time.Duration, prompt string) (string, error) {
	if err := l.owned(ctx, cfg, session); err != nil {
		return "", err
	}
	if interval < minHeartbeat {
		return "", fmt.Errorf("A heartbeat comes back at most once a minute. Give an interval of %s or more.", strs.Span(minHeartbeat))
	}
	if strings.TrimSpace(prompt) == "" {
		return "", errors.New("The heartbeat needs a prompt.")
	}
	beat := &Heartbeat{Prompt: strings.TrimSpace(prompt), Interval: interval, Status: active, Created: time.Now()}
	replacing := false
	earlier := l.earlier(ctx, cfg, session)
	err := l.storeOf(cfg).Change(ctx, func(sets map[string]*Set) error {
		adopt(sets, session, earlier)
		set := of(sets, session)
		replacing = set.Heartbeat != nil
		set.Heartbeat = beat
		return nil
	})
	if err != nil {
		return "", err
	}
	said := "The heartbeat is set. It comes back each time the session sits idle for " + strs.Span(interval) + ", with: " + beat.Prompt
	if replacing {
		said += "\nIt replaces the heartbeat this session had."
	}
	return said, nil
}

// Answers a control of the session's loop or heartbeat: how it stands, a pause, a resume or a stop. A stop ends its wakeup running too
func (l *Loops) Control(ctx context.Context, cfg *config.Config, session, kind, verb string) (string, error) {
	if verb == verbHelp {
		if kind == KindHeartbeat {
			return HeartbeatHelp, nil
		}
		return LoopHelp, nil
	}
	if !slices.Contains([]string{verbStatus, verbPause, verbResume, verbStop}, verb) {
		return "", fmt.Errorf("A %s is paused, resumed or stopped, not %s.", kind, verb)
	}
	if err := l.owned(ctx, cfg, session); err != nil {
		return "", err
	}
	var said string
	earlier := l.earlier(ctx, cfg, session)
	err := l.storeOf(cfg).Change(ctx, func(sets map[string]*Set) error {
		adopt(sets, session, earlier)
		set := sets[session]
		if set == nil {
			set = &Set{}
		}
		if kind == KindHeartbeat {
			said = heartbeatControl(set, verb)
		} else {
			said = loopControl(set, verb)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if verb == verbStop {
		l.host.CancelOf(cfg.Profile(), kind, session, "The "+kind+" was stopped.")
	}
	return said, nil
}

func loopControl(set *Set, verb string) string {
	loop := set.Loop
	switch {
	case verb == verbStatus:
		return loop.status()
	case loop == nil:
		return "No loop is set."
	case verb == verbStop:
		set.Loop = nil
		return "The loop is stopped."
	case loop.Status == done:
		return "The loop ended. Set a new one with /loop."
	case verb == verbPause:
		loop.Status, loop.Reason = paused, "Paused by you."
		return "The loop is paused: " + loop.Prompt + "\n/loop resume continues it."
	}
	loop.Status, loop.Reason = active, ""
	if !loop.Awaiting {
		loop.Next = time.Now()
	}
	if loop.Times == 0 && loop.MaxTicks > 0 && loop.Fired >= loop.MaxTicks {
		loop.MaxTicks = loop.Fired + loop.MaxTicks
	}
	return "The loop is running, " + loop.cadence() + ": " + loop.Prompt
}

func heartbeatControl(set *Set, verb string) string {
	beat := set.Heartbeat
	switch {
	case verb == verbStatus:
		return beat.status()
	case beat == nil:
		return "No heartbeat is set."
	case verb == verbStop:
		set.Heartbeat = nil
		return "The heartbeat is stopped."
	case verb == verbPause:
		beat.Status = paused
		return "The heartbeat is paused: " + beat.Prompt + "\n/heartbeat resume continues it."
	}
	beat.Status = active
	return "The heartbeat is running, every " + strs.Span(beat.Interval) + " of quiet: " + beat.Prompt
}

// One loop or heartbeat as the screen of loops lists it
type Entry struct {
	Session, Title, Kind string
	Loop                 *Loop
	Heartbeat            *Heartbeat
}

// Every loop and heartbeat of the profile's sessions, by the title of each session
func (l *Loops) List(ctx context.Context, cfg *config.Config) ([]Entry, error) {
	sets, err := l.storeOf(cfg).Load()
	if err != nil {
		return nil, err
	}
	store, err := l.host.Store(cfg)
	if err != nil {
		return nil, err
	}
	titles := titlesOf(ctx, store, cfg.Profile(), slices.Collect(maps.Keys(sets)))
	var out []Entry
	for session, set := range sets {
		title := titles[session]
		if set.Loop != nil {
			out = append(out, Entry{Session: session, Title: title, Kind: KindLoop, Loop: set.Loop})
		}
		if set.Heartbeat != nil {
			out = append(out, Entry{Session: session, Title: title, Kind: KindHeartbeat, Heartbeat: set.Heartbeat})
		}
	}
	slices.SortFunc(out, func(a, b Entry) int {
		if c := strings.Compare(a.Title, b.Title); c != 0 {
			return c
		}
		if c := strings.Compare(a.Session, b.Session); c != 0 {
			return c
		}
		return strings.Compare(a.Kind, b.Kind)
	})
	return out, nil
}

// Title of each session of the ids as the store holds it, empty for one that is not there or can't be read: those of the profile found in
// one listing of them all, each other asked of the store alone, as a session of another profile or one the listing could not give is
func titlesOf(ctx context.Context, store sessions.Store, profile string, ids []string) map[string]string {
	titles := make(map[string]string, len(ids))
	if len(ids) == 0 {
		return titles
	}
	listed := map[string]bool{}
	found, _, err := sessions.ListBare(ctx, store, &sessionsv1.Filter{Ids: ids, Profile: profile, IncludeArchived: true, IncludeHidden: true,
		IncludeChildren: true, IncludeEmpty: true})
	if err == nil {
		for _, session := range found {
			titles[session.GetId()], listed[session.GetId()] = session.GetTitle(), true
		}
	}
	for _, id := range ids {
		if listed[id] {
			continue
		}
		if session, err := store.Get(ctx, id); err == nil {
			titles[id] = session.GetTitle()
		}
	}
	return titles
}
