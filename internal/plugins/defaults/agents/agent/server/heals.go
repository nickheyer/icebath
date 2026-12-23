package server

import (
	"container/list"
	"fmt"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// healWindow is the window for counting repeated request repairs in a session.
const healWindow = 10 * time.Minute

// healSessions is the maximum number of sessions tracked for repair counts (LRU-evicted).
const healSessions = 1024

// heals tracks empty-message repairs per session.
type heals struct {
	mu       sync.Mutex
	sessions map[string]*healed
	// Session IDs ordered from least to most recently repaired.
	recent list.List
	// Sessions already notified about repeated history repairs (retained so each is notified once).
	told map[string]bool
}

// healed records empty-message repairs for a single session within the current window.
type healed struct {
	since time.Time
	// Repaired requests in the current window.
	count int
	// Total repaired requests and filled messages across all tracked windows.
	events, messages int
	escalated        bool
	// Cached session profile read from the store for sessions no longer active here.
	profile string
	at      *list.Element
}

// record logs a repair event for session, increments its window and lifetime counts, and escalates once per window at threshold (if > 0),
// returning a user notice on the first escalation.
func (h *heals) record(session string, healed, threshold int, now time.Time) (escalate bool, notice string) {
	if session == "" {
		session = "-"
	}
	h.mu.Lock()
	s := h.touch(session, now)
	s.count++
	s.events++
	s.messages += healed
	count, events, messages, quiet := s.count, s.events, s.messages, s.escalated
	if !quiet && threshold > 0 && count >= threshold {
		escalate, s.escalated = true, true
		if !h.told[session] {
			h.told[session] = true
			notice = fmt.Sprintf("This session's history needed repair before its requests could be sent (%s so far). Replies still "+
				"work, though a broken message remains in history. Send /debug to share a report, or start a new session with /new.",
				strs.Count(events, "repair"))
		}
	}
	h.mu.Unlock()
	switch {
	case quiet:
	case escalate:
		log.Error().Str("session", session).Int("healed", healed).Int("events", events).Int("messages", messages).Int("window", count).
			Int("threshold", threshold).Msg("Session requests repeatedly needed empty-message repair before sending, leaving a broken message in history")
	default:
		log.Warn().Str("session", session).Int("healed", healed).Msg("Filled empty messages in request before sending because providers " +
			"reject non-final empty messages, leaving stored history unchanged")
	}
	return escalate, notice
}

// touch returns the session's active repair entry, starting a new window if expired while preserving lifetime totals and updating LRU order.
// Caller holds h.mu.
func (h *heals) touch(session string, now time.Time) *healed {
	if h.sessions == nil {
		h.sessions = map[string]*healed{}
	}
	if h.told == nil {
		h.told = map[string]bool{}
	}
	s := h.sessions[session]
	if s == nil || now.Sub(s.since) > healWindow {
		fresh := &healed{since: now}
		if s != nil {
			fresh.events, fresh.messages, fresh.profile, fresh.at = s.events, s.messages, s.profile, s.at
		}
		s = fresh
		h.sessions[session] = s
	}
	if s.at == nil {
		s.at = h.recent.PushBack(session)
	} else {
		h.recent.MoveToBack(s.at)
	}
	for h.recent.Len() > healSessions {
		evicted := h.recent.Remove(h.recent.Front()).(string)
		delete(h.sessions, evicted)
		delete(h.told, evicted)
	}
	return s
}

// healRequest fills empty non-final messages via contexts.Heal, records any repairs, and notifies the user on first escalation.
func (a *Agent) healRequest(r *run, settings *config.Config, messages []*sessionsv1.Message) []*sessionsv1.Message {
	filled, healed := contexts.Heal(messages)
	if healed == 0 {
		return messages
	}
	if _, notice := a.heals.record(r.sessionID(), healed, settings.GetInt(agentconfig.HealEscalation), time.Now()); notice != "" {
		a.warn(r, notice)
	}
	return filled
}

// HealStats summarizes empty-message repairs for a session.
type HealStats struct {
	Events, Healed int
	Escalated      bool
	Profile        string
}

// HealStats returns repair statistics keyed by session ID for all tracked sessions.
func (a *Agent) HealStats() map[string]HealStats {
	a.heals.mu.Lock()
	out := make(map[string]HealStats, len(a.heals.sessions))
	for id, s := range a.heals.sessions {
		out[id] = HealStats{Events: s.events, Healed: s.messages, Escalated: a.heals.told[id], Profile: s.profile}
	}
	a.heals.mu.Unlock()
	a.mu.Lock()
	runs := make(map[string]*run, len(out))
	for id := range out {
		if r := a.runs[id]; r != nil {
			runs[id] = r
		}
	}
	a.mu.Unlock()
	read := map[string]string{}
	for id, stats := range out {
		switch r := runs[id]; {
		case r != nil:
			stats.Profile = r.profileName()
		case stats.Profile == "" && id != "-":
			stats.Profile = a.storedProfile(id)
			if stats.Profile != "" {
				read[id] = stats.Profile
			}
		}
		out[id] = stats
	}
	if len(read) > 0 {
		a.heals.mu.Lock()
		for id, profile := range read {
			if s := a.heals.sessions[id]; s != nil {
				s.profile = profile
			}
		}
		a.heals.mu.Unlock()
	}
	return out
}

// storedProfile reads a session's profile from the store, returning empty on error.
func (a *Agent) storedProfile(id string) string {
	store, err := a.store()
	if err != nil {
		return ""
	}
	session, err := store.Get(a.ctx, id)
	if err != nil {
		log.Debug().Str("session", id).Err(err).Msg("Failed to read profile for repaired session")
		return ""
	}
	return session.GetProfile()
}
