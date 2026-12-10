package gateway

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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

// cutTurn reports whether session has an interrupted turn in the ledger, and whether a retry attempt also failed.
func cutTurn(ctx context.Context, store sessions.Store, session string) (bool, bool, error) {
	pending, err := store.Ledger().List(ctx, session, true)
	if err != nil {
		return false, false, err
	}
	cut, again := false, false
	for _, admission := range pending {
		if admission.Attempts > 0 && (admission.Status == authority.AdmissionUnknown || admission.Status == authority.AdmissionStarted) {
			cut = true
			again = again || admission.Attempts > 1
		}
	}
	return cut, again, nil
}

// interrupted records on r when an active turn was interrupted at shutdown, or marks it suspended if a retry also failed.
func (g *Gateway) interrupted(ctx context.Context, link *Link, r *route) {
	store, err := g.store(link.Config)
	if err != nil {
		return
	}
	r.mu.Lock()
	id, pending := r.Session, r.ResumePending
	r.mu.Unlock()
	cut, again, err := cutTurn(ctx, store, id)
	if err != nil || !cut {
		return
	}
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
	return g.save(ctx, link.Config, r)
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
	// Treat opening a chat without messaging as recent activity.
	last := session.GetUpdated().AsTime()
	r.mu.Lock()
	if r.Opened.After(last) {
		last = r.Opened
	}
	r.mu.Unlock()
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
