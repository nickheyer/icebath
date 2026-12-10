package server

import (
	"container/list"
	"fmt"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long repeated repairs of one session's requests are counted together before the count starts over
const healWindow = 10 * time.Minute

// Most sessions whose repairs are counted at once. Past it the session repaired longest ago is forgotten, and it starts a new count when
// its requests need repair again
const healSessions = 1024

// Empty rows the requests of each session had filled in, by session
type heals struct {
	mu       sync.Mutex
	sessions map[string]*healed
	// Session ids by when their requests last needed repair, the longest ago first
	recent list.List
	// Sessions told that their history keeps needing repair, never forgotten, so no session is told twice
	told map[string]bool
}

// Empty rows one session's requests had filled in since a time, and whether the repeats were escalated in that window
type healed struct {
	since time.Time
	// Requests that needed repair since the window started
	count int
	// Requests that needed repair and messages filled in, in every window the session is remembered for
	events, messages int
	escalated        bool
	// The session's profile once read from the store, for a session this process no longer runs
	profile string
	at      *list.Element
}

// Counts one request of the session that had healed empty messages filled in. Requests counted within ten minutes of the first one of
// the window add up, and at threshold of them (never when threshold is 0 or less) the window escalates: once, then the window stays
// quiet. The first escalation of a session gives the notice it is told, every later one none. Each repair below the escalation is logged
// as a warning, the escalation as an error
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
			notice = fmt.Sprintf("⚠ This session's history needed repair before its requests could be sent (%s so far). Replies keep "+
				"working, but a broken message stays in the history. Send /debug to share a report, or start a new session with /new to "+
				"leave it behind.", strs.Count(events, "repair"))
		}
	}
	h.mu.Unlock()
	switch {
	case quiet:
	case escalate:
		log.Error().Str("session", session).Int("healed", healed).Int("events", events).Int("messages", messages).Int("window", count).
			Int("threshold", threshold).Msg("The session's requests keep needing empty messages filled in before they are sent, so a " +
			"broken message stays in its history. A new session leaves it behind")
	default:
		log.Warn().Str("session", session).Int("healed", healed).Msg("Empty messages of a request were filled in before it was sent, " +
			"as a provider refuses an empty message that is not the last. The session's history keeps them as they are")
	}
	return escalate, notice
}

// The repair count of the session for a repair now: a new window when it has none or its window is over, the totals carried into it. The
// session becomes the one repaired last, and past healSessions the one repaired longest ago is forgotten. h.mu held
func (h *heals) touch(session string, now time.Time) *healed {
	if h.sessions == nil {
		h.sessions, h.told = map[string]*healed{}, map[string]bool{}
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
		delete(h.sessions, h.recent.Remove(h.recent.Front()).(string))
	}
	return s
}

// The messages of a request with every user message and reply but the last that holds nothing filled in (contexts.Heal), runs after
// everything else that builds the request. A repair is counted for the session, and the session is told once when its requests keep
// needing one. The messages themselves when none needed it
func (a *Agent) healRequest(r *run, settings *config.Config, messages []*sessionsv1.Message) []*sessionsv1.Message {
	filled, healed := contexts.Heal(messages)
	if healed == 0 {
		return messages
	}
	if _, notice := a.heals.record(r.sessionID(), healed, settings.GetInt(agentconfig.HealEscalation), time.Now()); notice != "" {
		a.tell(r, notice)
	}
	return filled
}

// Repairs one session's requests needed: Events requests had empty messages filled in before they were sent, Healed messages in all, and
// Escalated says the session was warned that they keep needing it. Profile is the session's profile, empty when it can't be told
type HealStats struct {
	Events, Healed int
	Escalated      bool
	Profile        string
}

// Repairs the requests of each session needed, by session id, for every session whose repairs are still counted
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

// Profile of a session this process does not run, as the store records it. Empty when the store can't tell
func (a *Agent) storedProfile(id string) string {
	store, err := a.store()
	if err != nil {
		return ""
	}
	session, err := store.Get(a.ctx, id)
	if err != nil {
		log.Debug().Str("session", id).Err(err).Msg("The profile of a session whose requests needed repair could not be read")
		return ""
	}
	return session.GetProfile()
}
