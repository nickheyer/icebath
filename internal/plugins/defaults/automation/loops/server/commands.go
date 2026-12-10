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

// writtenOr returns the trimmed raw config string for key when it contains a variable reference, or fallback otherwise.
func writtenOr(cfg *config.Config, key, fallback string) string {
	if text, ok := cfg.Written(key).(string); ok && config.Referencing(text) {
		return strings.TrimSpace(text)
	}
	return fallback
}

// Control verbs for /loop and /heartbeat.
const (
	verbStatus = "status"
	verbPause  = "pause"
	verbResume = "resume"
	verbStop   = "stop"
	verbHelp   = "help"
)

// control parses a /loop or /heartbeat argument as a control verb, or returns "" for a new loop or heartbeat definition.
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

// owned verifies that session exists and belongs to the active profile.
func (l *Loops) owned(ctx context.Context, cfg *config.Config, session string) error {
	store, err := l.host.Store(cfg)
	if err != nil {
		return err
	}
	found, err := store.Get(ctx, session)
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		return fmt.Errorf("Session %s was not found.", session)
	case err != nil:
		return err
	case found.GetProfile() != cfg.Profile():
		return fmt.Errorf("Session %s belongs to a different profile.", session)
	}
	return nil
}

// earlier returns ancestor session IDs (nearest first) from the compression lineage when session is the active tip.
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

// Loop handles a /loop command by dispatching a control verb or creating a new loop.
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

// Heartbeat handles a /heartbeat command by dispatching a control verb or creating a new heartbeat.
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

// SetLoop configures a loop on session, replacing any existing loop. A zero interval selects self-paced mode.
func (l *Loops) SetLoop(ctx context.Context, cfg *config.Config, session string, interval time.Duration, prompt string, times int,
	until string) (string, error) {
	if err := l.owned(ctx, cfg, session); err != nil {
		return "", err
	}
	if strings.TrimSpace(prompt) == "" {
		return "", errors.New("The loop requires a prompt.")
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
	lines := []string{"Loop set (" + loop.cadence() + "): " + loop.Prompt}
	if replacing {
		lines = append(lines, "Replaces the previous loop on this session.")
	}
	if raised {
		lines = append(lines, "Interval raised to the minimum loop interval ("+
			writtenOr(cfg, loopsconfig.MinInterval, strs.Span(loop.Interval))+").")
	}
	if loop.Mode == modePaced {
		lines = append(lines, fmt.Sprintf("Self-paced mode: waits %s after a changed response, backing off up to %s when output is unchanged.",
			writtenOr(cfg, loopsconfig.Floor, strs.Span(cfg.GetDuration(loopsconfig.Floor))),
			writtenOr(cfg, loopsconfig.Ceiling, strs.Span(cfg.GetDuration(loopsconfig.Ceiling)))))
	}
	switch {
	case loop.Times > 0:
		lines = append(lines, "Runs "+strs.Count(loop.Times, "time")+", then stops.")
	case loop.MaxTicks > 0:
		lines = append(lines, "Pauses after "+writtenOr(cfg, loopsconfig.MaxTicks, strs.Count(loop.MaxTicks, "wakeup"))+".")
	}
	if loop.Until != "" {
		lines = append(lines, "Stops when: "+loop.Until+".")
	}
	lines = append(lines, "First wakeup runs once the session is idle. Use /loop status, /loop pause, /loop resume, or /loop stop to control it.")
	return strings.Join(lines, "\n"), nil
}

// SetHeartbeat configures a heartbeat on session, replacing any existing heartbeat.
func (l *Loops) SetHeartbeat(ctx context.Context, cfg *config.Config, session string, interval time.Duration, prompt string) (string, error) {
	if err := l.owned(ctx, cfg, session); err != nil {
		return "", err
	}
	if interval < minHeartbeat {
		return "", fmt.Errorf("Heartbeat interval must be at least %s.", strs.Span(minHeartbeat))
	}
	if strings.TrimSpace(prompt) == "" {
		return "", errors.New("The heartbeat requires a prompt.")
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
	msg := "Heartbeat set. Triggers after " + strs.Span(interval) + " of inactivity: " + beat.Prompt
	if replacing {
		msg += "\nReplaces the previous heartbeat on this session."
	}
	return msg, nil
}

// Control applies status, pause, resume, stop, or help to a session's loop or heartbeat.
func (l *Loops) Control(ctx context.Context, cfg *config.Config, session, kind, verb string) (string, error) {
	if verb == verbHelp {
		if kind == KindHeartbeat {
			return HeartbeatHelp, nil
		}
		return LoopHelp, nil
	}
	if !slices.Contains([]string{verbStatus, verbPause, verbResume, verbStop}, verb) {
		return "", fmt.Errorf("Cannot apply %q to a %s; expected status, pause, resume, or stop.", verb, kind)
	}
	if err := l.owned(ctx, cfg, session); err != nil {
		return "", err
	}
	var msg string
	earlier := l.earlier(ctx, cfg, session)
	err := l.storeOf(cfg).Change(ctx, func(sets map[string]*Set) error {
		adopt(sets, session, earlier)
		set := sets[session]
		if set == nil {
			set = &Set{}
		}
		if kind == KindHeartbeat {
			msg = heartbeatControl(set, verb)
		} else {
			msg = loopControl(set, verb)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if verb == verbStop {
		l.host.CancelOf(cfg.Profile(), kind, session, "The "+kind+" was stopped.")
	}
	return msg, nil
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
		return "Loop stopped."
	case loop.Status == done:
		return "The loop has already ended. Set a new one with /loop."
	case verb == verbPause:
		loop.Status, loop.Reason = paused, "Paused by user."
		return "Loop paused: " + loop.Prompt + "\nUse /loop resume to continue."
	}
	loop.Status, loop.Reason = active, ""
	if !loop.Awaiting {
		loop.Next = time.Now()
	}
	if loop.Times == 0 && loop.MaxTicks > 0 && loop.Fired >= loop.MaxTicks {
		loop.MaxTicks = loop.Fired + loop.MaxTicks
	}
	return "Loop running (" + loop.cadence() + "): " + loop.Prompt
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
		return "Heartbeat stopped."
	case verb == verbPause:
		beat.Status = paused
		return "Heartbeat paused: " + beat.Prompt + "\nUse /heartbeat resume to continue."
	}
	beat.Status = active
	return "Heartbeat running (every " + strs.Span(beat.Interval) + " of inactivity): " + beat.Prompt
}

// Entry represents a loop or heartbeat entry for listing.
type Entry struct {
	Session, Title, Kind string
	Loop                 *Loop
	Heartbeat            *Heartbeat
}

// List returns all loops and heartbeats for the profile, sorted by session title.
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

// titlesOf looks up session titles for ids, querying the profile in bulk and falling back to individual lookups.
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
