package server

import (
	"context"
	"fmt"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// Automations shows the loop and heartbeat of a session in its control snapshot and applies their control actions.
type Automations struct {
	loops *Loops
}

// Automating returns the session registrant that exposes the loops and heartbeats that loops keeps to session controls.
func Automating(loops *Loops) Automations {
	return Automations{loops: loops}
}

// Stores returns no stores, because this registrant only describes automations.
func (Automations) Stores() map[string]sessions.Store { return nil }

// Automations returns the loop and heartbeat session carries, loop first. An entry an earlier session in the compression lineage still
// holds, because its wakeup is running, counts as the session's own. A loops file that cannot be read leaves the snapshot without
// loops rather than without its goal; /loop status and the loop actions report that error.
func (a Automations) Automations(ctx context.Context, cfg *config.Config, session string) ([]sessions.Automation, error) {
	sets, err := a.loops.storeOf(cfg).Load()
	if err != nil {
		log.Warn().Str("session", session).Err(err).Msg("Could not read loops for the session controls")
		return nil, nil
	}
	if len(sets) == 0 {
		return nil, nil
	}
	held, found, err := a.loops.viewed(ctx, cfg, session)
	if err != nil {
		return nil, err
	}
	used := usedAt(found)
	var out []sessions.Automation
	if loop := held.set.Loop; loop != nil {
		entry := a.loops.entriesOf(ctx, held.at(KindLoop, session), found.GetTitle(), &Set{Loop: loop}, used)[0]
		times, budget := loop.limit()
		out = append(out, sessions.Automation{Kind: KindLoop, Prompt: loop.Prompt, Status: loop.Status, Cadence: loop.cadence(),
			Interval: loop.Interval, Runs: loop.Fired, Times: times, Until: loop.Until, Created: loop.Created,
			Last: loop.Last, Next: entry.Next(), Reason: loop.Reason, Running: loop.Awaiting, Deferred: entry.Deferred,
			Actions: []string{verbPause, verbResume, verbStop}, Mode: loop.Mode, Delay: loop.Delay, Budget: budget, Quiet: loop.Quiet})
	}
	if beat := held.set.Heartbeat; beat != nil {
		entry := a.loops.entriesOf(ctx, held.at(KindHeartbeat, session), found.GetTitle(), &Set{Heartbeat: beat}, used)[0]
		out = append(out, sessions.Automation{Kind: KindHeartbeat, Prompt: beat.Prompt, Status: beat.Status,
			Cadence: beat.cadence(), Interval: beat.Interval, Runs: beat.Count, Created: beat.Created,
			Last: beat.Last, Next: entry.Next(), Reason: beat.Reason, Running: beat.Awaiting, Deferred: entry.Deferred,
			// The heartbeat names its stop "clear"; Automate also takes stop, cancel, and off.
			Actions: []string{verbPause, verbResume, "clear"},
			// A heartbeat waits its interval of inactivity and delivers only its final reply.
			Delay: beat.Interval, Quiet: true})
	}
	return out, nil
}

// Automate pauses, resumes, or stops the loop or heartbeat of session. It returns sessions.ErrNoAutomation for any other kind.
func (a Automations) Automate(ctx context.Context, cfg *config.Config, session, kind, action string) (string, error) {
	if kind != KindLoop && kind != KindHeartbeat {
		return "", sessions.ErrNoAutomation
	}
	verb := control(action)
	if strings.TrimSpace(action) == "" || verb == "" || verb == verbStatus || verb == verbHelp {
		stop := verbStop
		if kind == KindHeartbeat {
			stop = "clear"
		}
		return "", fmt.Errorf("The control action %s.%s is not known. Use %s.pause, %s.resume, or %s.%s.", kind, action, kind, kind, kind, stop)
	}
	return a.loops.Control(ctx, cfg, session, kind, verb)
}
