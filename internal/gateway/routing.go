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

// Whether each person who writes in the chat talks to a session of their own there, as the profile's settings say: never in a direct
// chat, which is one user's anyway, and in a thread or a topic only when the profile keeps threads apart by person too
func personal(cfg *config.Config, chat Chat) bool {
	if cmp.Or(chat.Kind, Direct) == Direct || !cfg.GetBool(gatewayconfig.GroupPerUser) {
		return false
	}
	return chat.Thread == "" || cfg.GetBool(gatewayconfig.ThreadPerUser)
}

// Key of the chat a message was written in: one conversation per direct chat, and per thread or topic of a chat of several people, with
// one for each person who writes there where the profile keeps them apart
func (g *Gateway) key(link *Link, chat Chat, from Person) string {
	parts := []string{link.Platform.Name, cmp.Or(chat.Kind, Direct), chat.ID, chat.Thread}
	if personal(link.Config, chat) && from.ID != "" {
		parts = append(parts, "by", from.ID)
	}
	return sessions.ChatKey(link.Profile(), parts...)
}

// Whether the message is one of the words that start a chat over, each matched whole and in any case. A word that is a command also
// answers with the name of the bot after it, as apps write a command in a chat of several people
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

// Commands the chats of the profile answer themselves, which never reach the agent and are no commands of the server: those the engine
// that decides who may write answers, and the words that start a chat over that are commands, which steer the session as they end it
func answers(cfg *config.Config) []Command {
	var out []Command
	for _, command := range access.Answered() {
		out = append(out, Command{Name: command.Name, Aliases: command.Aliases, Usage: command.Usage, Help: command.Help})
	}
	for _, entry := range cfg.GetStringSlice(gatewayconfig.ResetWords) {
		if word, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(entry)), "/"); ok && word != "" && !strings.ContainsAny(word, " \t\n") {
			out = append(out, Command{Name: word, Help: "Start this chat over in a new session", Steers: true})
		}
	}
	return out
}

// Why a chat starts over by itself as a message arrives, with what the chat is told, both empty when it goes on: nothing was said there
// for longer than the profile lets a chat rest, or the hour its chats start over at passed since
func rested(cfg *config.Config, last, now time.Time) (reason, said string) {
	if idle := cfg.GetDuration(gatewayconfig.IdleReset); idle > 0 && now.Sub(last) > idle {
		return sessions.EndIdle, "Nothing was written here for " + strs.About(now.Sub(last)) + ", so this chat starts over in a new session. " +
			"Type /resume to go back to the one before."
	}
	if hour := cfg.GetInt(gatewayconfig.DailyReset); cfg.GetBool(gatewayconfig.DailyResetOn) {
		turned := time.Date(now.Year(), now.Month(), now.Day(), hour, 0, 0, 0, now.Location())
		if now.Before(turned) {
			turned = turned.AddDate(0, 0, -1)
		}
		if last.Before(turned) {
			return sessions.EndDaily, "A new day began, so this chat starts over in a new session. Type /resume to go back to the one before."
		}
	}
	return "", ""
}

// Whether the reply the chat's session was writing is cut off and still waits to be picked up: an input of the ledger whose turn started
// and never settled. The second answer says that the turn was cut off again while it was picked up, because it started more than once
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

// Notes on the chat, as icebath starts again, that the reply its session was writing was cut off as it stopped: pending while the session
// may pick it up, and suspended when it was cut off again while it was picked up, so the chat does not go round the same failure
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
		link.Log().Warn().Str("session", id).Err(err).Msg("A chat whose reply was cut off could not be noted as such")
	}
}

// Why the chat starts over because the reply its session was writing was cut off, with what the chat is told, both empty while it goes on:
// suspended when it was cut off again while it was picked up, or expired once the cut-off reply is no longer fresh enough to pick up. A
// cut-off reply picked up since lets the chat go on, and the note of it goes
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
		return sessions.EndSuspended, "The last reply here was cut off again while it was picked up, so this chat starts over in a new session. " +
			"Type /resume to go back to the one before."
	}
	cut, _, err := cutTurn(ctx, store, id)
	if err != nil {
		return "", ""
	}
	if !cut {
		settled()
		if err := g.save(ctx, link.Config, r); err != nil {
			link.Log().Debug().Str("session", id).Err(err).Msg("A chat whose cut-off reply was picked up could not be noted as such")
		}
		return "", ""
	}
	if now.Sub(pending) <= link.Config.GetDuration(sessionsconfig.AutoContinueFreshness) {
		return "", ""
	}
	settled()
	return sessions.EndResumeExpired, "The reply icebath was writing here was cut off too long ago to pick up, so this chat starts over in a new " +
		"session. Type /resume to go back to the one before."
}

// Has the chat talk to the session from now on, as one that was sent everything the session holds so far. What followed the session it
// talked to before lets go of it
func (g *Gateway) bind(ctx context.Context, link *Link, r *route, store sessions.Store, session string) error {
	sent, err := newest(ctx, store, session)
	if err != nil {
		return err
	}
	r.mu.Lock()
	old, moved := r.Session, r.moved != ""
	r.Session, r.Sent, r.Asked, r.stamp, r.asking, r.answered, r.prompted, r.Started = session, sent, "", time.Time{}, nil, 0, nil, ""
	r.mu.Unlock()
	// A session that moved to another profile is followed for that profile's chats only
	if old != session && !moved {
		g.unfollowSession(old)
	}
	return g.save(ctx, link.Config, r)
}

// Has the chat talk to a session made for it in place of the session from, leaving that one as it is. The chat that went on in another
// session while the new one was made stays there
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

// Brings the chat in line with what became of its session since the chat last wrote, before a message is read: a session that was
// deleted or left for good elsewhere gives way to a new one, one a compression continued in another is followed there, one an orphan
// repair retired is followed to the session that took the chat's key, and one the chat let rest for longer than the profile allows, or
// since before the hour its chats start over at, ends and gives way to a new one. What the chat is told of starting over, empty when it
// goes on as it was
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
	// A reply cut off as icebath stopped ends the chat's session once the session can no longer pick it up
	if reason, said := g.cutOff(ctx, link, r, store, now); reason != "" {
		// The chat that went on in another session meanwhile is told nothing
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
			// An orphan repair gave the chat's key to the session the chat went on in, so the chat follows it there. With no such session
			// left the chat starts over, since the repair retired the one it talked to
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
	// A chat a user opened since its session last changed was in use then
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
