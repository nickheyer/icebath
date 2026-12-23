package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// personal reports whether group or channel messages isolate sessions per sender (always false for direct chats).
func personal(cfg *config.Config, chat Chat) bool {
	if cmp.Or(chat.Kind, Direct) == Direct || !cfg.GetBool(gatewayconfig.GroupPerUser) {
		return false
	}
	return chat.Thread == "" || cfg.GetBool(gatewayconfig.ThreadPerUser)
}

// key returns the session key for chat and sender.
func (g *Gateway) key(link *Link, chat Chat, from Person) string {
	parts := []string{link.Platform.Name, cmp.Or(chat.Kind, Direct), chat.ID, chat.Thread}
	if personal(link.Config, chat) && from.ID != "" {
		parts = append(parts, "by", from.ID)
	}
	return sessions.ChatKey(link.Profile(), parts...)
}

// resets reports whether text matches a configured reset phrase or slash command.
func resets(cfg *config.Config, text string) bool {
	said := strings.ToLower(strings.TrimSpace(text))
	word, rest := command(text)
	for _, entry := range cfg.GetStringSlice(gatewayconfig.ResetWords) {
		if entry = strings.ToLower(strings.TrimSpace(entry)); entry == "" {
			continue
		}
		if said == entry || word != "" && rest == "" && entry == "/"+word {
			return true
		}
	}
	return false
}

// answers returns slash commands handled directly by the gateway rather than forwarded to the agent.
func answers(cfg *config.Config) []Command {
	var out []Command
	for _, command := range access.Answered() {
		out = append(out, Command{Name: command.Name, Aliases: command.Aliases, Usage: command.Usage, Help: command.Help})
	}
	for _, entry := range cfg.GetStringSlice(gatewayconfig.ResetWords) {
		if word, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(entry)), "/"); ok && word != "" && !strings.ContainsAny(word, " \t\n") {
			out = append(out, Command{Name: word, Help: "Start a new session for this chat", Steers: true})
		}
	}
	return out
}

// rested checks whether the session expired due to idle timeout or the daily reset schedule.
func rested(cfg *config.Config, last, now time.Time) (reason, said string) {
	if idle := cfg.GetDuration(gatewayconfig.IdleReset); idle > 0 && now.Sub(last) > idle {
		return sessions.EndIdle, "This chat has been idle for " + strs.About(now.Sub(last)) + "; starting a new session. " +
			"Use /resume to return to the previous session."
	}
	if hour := cfg.GetInt(gatewayconfig.DailyReset); cfg.GetBool(gatewayconfig.DailyResetOn) {
		turned := time.Date(now.Year(), now.Month(), now.Day(), hour, 0, 0, 0, now.Location())
		if now.Before(turned) {
			turned = turned.AddDate(0, 0, -1)
		}
		if last.Before(turned) {
			return sessions.EndDaily, "Daily reset triggered; starting a new session. Use /resume to return to the previous session."
		}
	}
	return "", ""
}

// cutTurn reports whether session has an interrupted turn in the ledger, and how often the most retried one was attempted.
func cutTurn(ctx context.Context, store sessions.Store, session string) (bool, int, error) {
	pending, err := store.Ledger().List(ctx, session, true)
	if err != nil {
		return false, 0, err
	}
	cut, tries := false, 0
	for _, admission := range pending {
		if admission.Attempts > 0 && (admission.Status == authority.AdmissionUnknown || admission.Status == authority.AdmissionStarted) {
			cut, tries = true, max(tries, admission.Attempts)
		}
	}
	return cut, tries, nil
}

// interrupted records on r when an active turn was interrupted at shutdown, or marks it suspended once the turn was attempted as often
// as interrupted replies are resumed automatically, after which no further resume follows.
func (g *Gateway) interrupted(ctx context.Context, link *Link, r *route) {
	store, err := g.store(link.Config)
	if err != nil {
		return
	}
	r.mu.Lock()
	id, pending := r.Session, r.ResumePending
	r.mu.Unlock()
	cut, tries, err := cutTurn(ctx, store, id)
	if err != nil || !cut {
		return
	}
	again := tries >= max(link.Config.GetInt(sessionsconfig.AutoContinueAttempts), 1)
	r.mu.Lock()
	if again && !pending.IsZero() {
		r.Suspended = true
	} else if pending.IsZero() {
		r.ResumePending = time.Now()
	}
	r.mu.Unlock()
	if err := g.save(ctx, link.Config, r); err != nil {
		link.Log().Warn().Str("session", id).Err(err).Msg("Failed to save interrupted turn state")
	}
}

// uncut clears the record of an interrupted turn on r once a reply there ended without failing or being stopped. The route is an
// ordinary one again: nothing keeps it from being forgotten once idle, and the next message does not look for a cut turn.
func (g *Gateway) uncut(ctx context.Context, link *Link, r *route) {
	r.mu.Lock()
	marked := !r.ResumePending.IsZero() && !r.Suspended
	if marked {
		r.ResumePending = time.Time{}
	}
	id := r.Session
	r.mu.Unlock()
	if !marked {
		return
	}
	if err := g.save(ctx, link.Config, r); err != nil {
		link.Log().Debug().Str("session", id).Err(err).Msg("Failed to clear interrupted turn state")
	}
}

// cutOff resets the session if recovery is suspended or expired, or clears pending state if the turn already finished.
func (g *Gateway) cutOff(ctx context.Context, link *Link, r *route, store sessions.Store, now time.Time) (string, string) {
	r.mu.Lock()
	id, pending, suspended := r.Session, r.ResumePending, r.Suspended
	r.mu.Unlock()
	if pending.IsZero() && !suspended {
		return "", ""
	}
	settled := func() {
		r.mu.Lock()
		r.ResumePending, r.Suspended = time.Time{}, false
		r.mu.Unlock()
	}
	if suspended {
		settled()
		return sessions.EndSuspended, "The previous reply was interrupted again during recovery; starting a new session. " +
			"Use /resume to return to the previous session."
	}
	cut, _, err := cutTurn(ctx, store, id)
	if err != nil {
		return "", ""
	}
	if !cut {
		settled()
		if err := g.save(ctx, link.Config, r); err != nil {
			link.Log().Debug().Str("session", id).Err(err).Msg("Failed to clear interrupted turn state")
		}
		return "", ""
	}
	if now.Sub(pending) <= link.Config.GetDuration(sessionsconfig.AutoContinueFreshness) {
		return "", ""
	}
	settled()
	return sessions.EndResumeExpired, "The interrupted reply expired before recovery; starting a new session. " +
		"Use /resume to return to the previous session."
}

// bind switches r to session, marks all existing messages as sent, and unfollows the previous session.
func (g *Gateway) bind(ctx context.Context, link *Link, r *route, store sessions.Store, session string) error {
	sent, err := newest(ctx, store, session)
	if err != nil {
		return err
	}
	r.mu.Lock()
	old, moved := r.Session, r.moved != ""
	r.Session, r.Sent, r.Asked, r.stamp, r.asking, r.answered, r.prompted, r.Started = session, sent, "", time.Time{}, nil, 0, nil, ""
	r.mu.Unlock()
	// Moved sessions continue being followed by their destination profile.
	if old != session && !moved {
		g.unfollowSession(old)
		// The messages that waited for a reply go along into a session that continues the one the chat was on. Any other session
		// answers none of them, so they lose their working reaction (replyrule.go).
		if tip, err := store.Tip(ctx, old); err == nil && tip == session {
			r.ruleCarried(old, session)
		} else {
			g.unstrayed(ctx, link, r)
		}
	}
	return g.save(ctx, link.Config, r)
}

// fresh opens and binds a new session for r if its current session still matches from.
func (g *Gateway) fresh(ctx context.Context, link *Link, r *route, store sessions.Store, from string) error {
	session, err := g.open(ctx, link.Config, store, r)
	if err != nil {
		return err
	}
	old, moved, ok := r.restart(session, from)
	switch {
	case !ok:
		unmade(ctx, link, store, session)
		return nil
	case moved:
		return nil
	}
	g.unfollowSession(old)
	g.unstrayed(ctx, link, r)
	return g.save(ctx, link.Config, r)
}

// delegateHops caps how far a subagent session's lineage is followed back to the chat session it was started from.
const delegateHops = 16

// delegateFrom returns the session a subagent's session was started from: the lineage its settings record, or its parent.
func delegateFrom(session *sessionsv1.Session) string {
	var settings map[string]json.RawMessage
	if json.Unmarshal([]byte(session.GetModelConfig()), &settings) == nil {
		var from string
		if json.Unmarshal(settings[sessions.DelegateFromKey], &from) == nil && strings.TrimSpace(from) != "" {
			return strings.TrimSpace(from)
		}
	}
	if session.GetRelation() == sessions.RelationSubagent {
		return session.GetParentId()
	}
	return ""
}

// usurped returns the chat session a subagent's session took r's route from, or empty when none is proven. The owner is proven only
// when the subagent's lineage reaches a session of this same route that is no subagent's, that session is open or was ended by the
// switch after the subagent started, and the route sat on no other chat session after it: none is open, started after it, or ended
// after it (a new session or a switch to another one makes that one the chat's). A store failure is returned, so the next message tries
// the proof again instead of starting the chat over.
func (g *Gateway) usurped(ctx context.Context, store sessions.Store, r *route, child *sessionsv1.Session) (string, error) {
	r.mu.Lock()
	key, profile, platform, chat := r.Key, r.Profile, r.Platform, r.Chat.ID
	r.mu.Unlock()
	chain := map[string]bool{child.GetId(): true}
	owner := child
	for sessions.DelegateChild(owner) {
		parent := delegateFrom(owner)
		if parent == "" || chain[parent] || len(chain) > delegateHops {
			return "", nil
		}
		chain[parent] = true
		next, err := store.Get(ctx, parent)
		switch {
		case errors.Is(err, sessions.ErrNotFound):
			return "", nil
		case err != nil:
			return "", err
		}
		owner = next
	}
	began := child.GetCreated().AsTime()
	if owner.GetPeer().GetSessionKey() != key || owner.GetCreated().AsTime().After(began) {
		return "", nil
	}
	if owner.GetEnded() != nil && (owner.GetEndReason() != sessions.EndSwitch || owner.GetEnded().AsTime().Before(began)) {
		return "", nil
	}
	listed, _, err := sessions.ListBare(ctx, store, &sessionsv1.Filter{Profile: profile, Source: platform, ChatId: chat,
		IncludeArchived: true, IncludeHidden: true, IncludeChildren: true, IncludeEmpty: true, IncludeOwned: true, IncludePinned: true})
	if err != nil {
		return "", err
	}
	for _, other := range listed {
		if chain[other.GetId()] || other.GetPeer().GetSessionKey() != key || sessions.DelegateChild(other) {
			continue
		}
		if other.GetEnded() == nil || other.GetCreated().AsTime().After(owner.GetCreated().AsTime()) ||
			owner.GetEnded() != nil && other.GetEnded().AsTime().After(owner.GetEnded().AsTime()) {
			return "", nil
		}
	}
	return owner.GetId(), nil
}

// handBack moves r off a subagent's session no chat owns: back onto the chat session the subagent took the route from when that is
// proven, reopened first so a store failure leaves the route for another try, and onto a new session otherwise. The route keeps its
// own settings and none of the subagent's interrupted-reply state.
func (g *Gateway) handBack(ctx context.Context, link *Link, r *route, store sessions.Store, child *sessionsv1.Session) error {
	owner, err := g.usurped(ctx, store, r, child)
	if err != nil {
		return err
	}
	if owner == "" {
		return g.fresh(ctx, link, r, store, child.GetId())
	}
	if err := store.Reopen(ctx, owner); err != nil {
		return err
	}
	r.mu.Lock()
	if r.Session != child.GetId() {
		// A new session or a switch made meanwhile wins.
		r.mu.Unlock()
		return nil
	}
	r.ResumePending, r.Suspended = time.Time{}, false
	r.mu.Unlock()
	link.Log().Warn().Str("session", owner).Str("subagent", child.GetId()).
		Msg("A chat's route named a subagent's session, so the chat was handed back to its own session")
	return g.bind(ctx, link, r, store, owner)
}

// settle reconciles r with external session changes (deletions, compression continuations, orphan repairs,
// idle/daily resets, and interrupted turns) and returns any user-facing reset notice.
func (g *Gateway) settle(ctx context.Context, link *Link, r *route, now time.Time) (string, error) {
	store, err := g.store(link.Config)
	if err != nil {
		return "", err
	}
	r.mu.Lock()
	id := r.Session
	r.mu.Unlock()
	session, err := store.Get(ctx, id)
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		return "", g.fresh(ctx, link, r, store, id)
	case err != nil:
		return "", err
	}
	// A route left naming a subagent's session, written while a subagent held the thread, hands the chat back to its own session.
	if sessions.DelegateChild(session) {
		return "", g.handBack(ctx, link, r, store, session)
	}
	// End the session if interrupted reply recovery is suspended or expired.
	if reason, said := g.cutOff(ctx, link, r, store, now); reason != "" {
		// Skip the notice if another session replaced this one concurrently.
		started, err := g.renew(ctx, link, r, id, reason)
		if !started {
			said = ""
		}
		return said, err
	}
	if session.GetEnded() != nil {
		switch {
		case session.GetEndReason() == sessions.EndCompression:
			if tip, err := store.Tip(ctx, id); err == nil && tip != "" && tip != id {
				return "", g.bind(ctx, link, r, store, tip)
			}
			return "", g.fresh(ctx, link, r, store, id)
		case session.GetEndReason() == sessions.EndSupersededByRepair:
			// Follow the replacement session selected by orphan repair, or open a new session if none was found.
			r.mu.Lock()
			peer := g.peer(r)
			r.mu.Unlock()
			recovered, err := store.Routing().LatestPeer(ctx, r.Profile, r.Platform, peer)
			if err != nil {
				return "", err
			}
			if recovered == nil || recovered.Session.GetId() == id {
				return "", g.fresh(ctx, link, r, store, id)
			}
			tip, err := store.Tip(ctx, recovered.Session.GetId())
			if err != nil {
				return "", err
			}
			return "", g.bind(ctx, link, r, store, tip)
		case sessions.Boundary(session.GetEndReason()):
			return "", g.fresh(ctx, link, r, store, id)
		}
		return "", nil
	}
	if session.GetMessages() == 0 || session.GetUpdated() == nil {
		return "", nil
	}
	// The resets count from what a person last did here, and opening a chat without messaging is recent activity too (active.go).
	last := r.lastActive(session.GetUpdated().AsTime())
	reason, said := rested(link.Config, last, now)
	if reason == "" {
		return "", nil
	}
	started, err := g.renew(ctx, link, r, id, reason)
	if !started {
		said = ""
	}
	return said, err
}
