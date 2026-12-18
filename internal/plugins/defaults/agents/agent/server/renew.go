package server

import (
	"context"
	"errors"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// renewedNote is what the new session says first.
const renewedNote = "Started a new session with nothing in it. The session you left is kept and can be opened again."

// movesKey carries the editor window that sent a command, so a command that replaces the session can take the window along.
type movesKey struct{}

// Renew ends session id for a new one and returns the session that replaces it. The new session has the same profile, folder and
// surface, no messages, and the profile's settings: a model picked for the ended session alone does not follow into the next one.
// A reply running in the ended session is stopped, its watchers are told the new session before their streams close, and the end
// and reset hooks run. An editor window that sent the command moves to the new session and keeps the session settings, because the
// editor goes on showing them for the same editor session; that is refused while the ended session still has work.
func (a *Agent) Renew(ctx context.Context, id, title string) (string, []string, error) {
	old, err := a.run(id)
	if err != nil {
		return "", nil, err
	}
	// Replacing a session ends it, and its end stays with the window that holds it, whichever way the request came: /new or the call.
	if a.beside(ctx, old) {
		return "", nil, connect.NewError(connect.CodeFailedPrecondition, heldElsewhere)
	}
	store, err := a.store()
	if err != nil {
		return "", nil, err
	}
	session, err := store.Get(ctx, old.sessionID())
	if err != nil {
		return "", nil, err
	}
	settings := a.ownSettings(old)
	if a.chats != nil {
		if _, chat := a.chats.Platform(settings, platformOf(session)); chat {
			return "", nil, errors.New("A chat app starts its own new session. Send one of its reset words, such as /new, as the whole message.")
		}
	}
	moving, _ := ctx.Value(movesKey{}).(*window)
	if moving != nil {
		old.mu.Lock()
		working := old.busy || slices.ContainsFunc(old.queue, queued.listed)
		old.mu.Unlock()
		if working {
			return "", nil, errors.New("The session is busy, and a new session starts only when it is idle. Wait for the reply or stop it first.")
		}
	}
	made, err := store.Create(ctx, &sessionsv1.Session{Profile: session.GetProfile(), Source: session.GetSource(),
		Surface: session.GetSurface(), Directory: session.GetDirectory()})
	if err != nil {
		return "", nil, err
	}
	next, err := a.run(made.GetId())
	if err != nil {
		return "", nil, err
	}
	if window := server.WindowID(ctx); window != "" && moving == nil {
		next.mu.Lock()
		if next.holder == "" && leftBehind(next.surface) && !next.delegated {
			next.holder = window
		}
		if len(next.life.clients) == 0 && !next.busy {
			a.park(next, a.config.GetDuration(sessionsconfig.KeptAfterWindow))
			a.armOrphan(next)
		}
		next.mu.Unlock()
	}
	if moving != nil {
		// The editor keeps one session of its own across the renewal, with the model, mode and MCP servers it shows for it.
		if own := old.own(); len(own) > 0 {
			if err := a.keepOwn(ctx, next, own); err != nil {
				log.Warn().Str("session", made.GetId()).Err(err).Msg("Could not carry the editor's session settings into the new session")
			}
		}
		if err := moving.move(next); err != nil {
			a.close(next, sessions.EndNewSession)
			return "", nil, err
		}
	}
	old.mu.Lock()
	old.renewed = made.GetId()
	old.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Renewed{Renewed: made.GetId()}})
	old.mu.Unlock()
	// The session is ended in the store before releasing the run so a keyless retry never reopens it.
	if err := store.End(context.WithoutCancel(ctx), old.sessionID(), sessions.EndNewSession); err != nil && !errors.Is(err, sessions.ErrNotFound) {
		log.Warn().Str("session", old.sessionID()).Err(err).Msg("Failed to end renewed session")
	}
	messages, err := a.leftFor(ctx, old.sessionID(), made.GetId(), sessions.EndNewSession, hooks.StopNewSession)
	if err != nil {
		return "", nil, err
	}
	note := renewedNote
	// A model picked for the ended session alone stays behind with it, which the person is told.
	if was, now := settings.GetString(agentconfig.Model), a.ownSettings(next).GetString(agentconfig.Model); moving == nil && now != "" &&
		was != now {
		note += " The model is back to the profile's default, " + now + "."
	}
	if title = strings.TrimSpace(title); title != "" {
		if _, err := a.Title(made.GetId(), title); err != nil {
			note += "\n\n" + refused(ctx, err)
		}
	}
	a.tell(next, note)
	return made.GetId(), messages, nil
}

// leftFor ends left for next: it stops left, ends it with reason, shows the messages of the end hooks in next, runs the reset hooks
// and returns those messages.
func (a *Agent) leftFor(ctx context.Context, left, next, reason, stop string) ([]string, error) {
	r, err := a.run(next)
	if err != nil {
		return nil, err
	}
	messages, err := a.end(ctx, left, next, reason, stop)
	if err != nil {
		return nil, err
	}
	for _, message := range messages {
		a.tell(r, message)
	}
	session, settings, err := a.stored(ctx, next)
	if err != nil {
		return nil, err
	}
	a.hooks.Reset(context.WithoutCancel(ctx), settings, hooks.Reset{Session: hooks.Optional(next), Reason: reason, Platform: platformOf(session),
		Old: hooks.Optional(left), New: hooks.Optional(next)})
	return messages, nil
}

// RenewSession handles /new: it ends the session for a new one and says nothing in the ended session, because the new session
// says it.
func (a *Agent) RenewSession(ctx context.Context, id, title string) (string, error) {
	_, _, err := a.Renew(ctx, id, title)
	return "", err
}

// renewedTo returns the session that replaced r when it was ended for a new session, or "" when none did.
func (r *run) renewedTo() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.renewed
}

// recalledMost is how many earlier messages of a session are offered for completing a typed line.
const recalledMost = 200

// Recalled returns the messages a person sent in session id, newest first, for completing a line from them. A session of another
// profile than cfg's gives nothing, so a caller never reads the messages of a session it has no access to.
func (a *Agent) Recalled(ctx context.Context, cfg *config.Config, id string) []string {
	if id == "" || cfg == nil {
		return nil
	}
	store, err := a.store()
	if err != nil {
		return nil
	}
	if session, err := store.Get(ctx, id); err != nil || session.GetProfile() != cfg.Profile() {
		return nil
	}
	prompts, err := store.Prompts(ctx, id, recalledMost)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(prompts))
	for _, prompt := range prompts {
		if text := prompt.GetText(); text != "" {
			out = append(out, text)
		}
	}
	return out
}

// renewalKey scopes a client's renewal idempotency key to the authorized profile and session it renewed.
func renewalKey(profile, session, key string) string {
	return profile + "\x00" + session + "\x00" + key
}

// renewed returns the successor already created for a repeated renewal key, or "" if none was recorded.
func (a *Agent) renewed(key string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.renewals[key]
}

// rememberRenewal stores the successor created for a renewal key, evicting the oldest entries past sentKeysKept.
func (a *Agent) rememberRenewal(key, next string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, exists := a.renewals[key]; exists {
		a.renewals[key] = next
		return
	}
	a.renewals[key] = next
	a.renewalOrder = append(a.renewalOrder, key)
	if over := len(a.renewalOrder) - sentKeysKept; over > 0 {
		for _, old := range a.renewalOrder[:over] {
			delete(a.renewals, old)
		}
		a.renewalOrder = slices.Delete(a.renewalOrder, 0, over)
	}
}

func (s *service) Renew(ctx context.Context, request *agentv1.RenewRequest) (*agentv1.RenewResponse, error) {
	session, crossed, err := s.agent.currentSession(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	if crossed {
		return nil, continuedElsewhere()
	}
	unlock := s.agent.renewing.lock(session.GetId())
	defer unlock()
	key := strings.TrimSpace(request.GetRequestId())
	if key != "" {
		if next := s.agent.renewed(renewalKey(session.GetProfile(), session.GetId(), key)); next != "" {
			return &agentv1.RenewResponse{SessionId: next}, nil
		}
	}
	if store, err := s.agent.store(); err == nil {
		if latest, err := store.Get(ctx, session.GetId()); err == nil {
			session = latest
		}
	}
	if session.GetEnded() != nil && session.GetEndReason() == sessions.EndNewSession {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "This session already ended for a new one. Open the new session instead.")
	}
	r, err := s.agent.gateEnd(ctx, request.GetProfile(), session.GetId())
	if err != nil {
		return nil, err
	}
	next, messages, err := s.agent.Renew(ctx, r.sessionID(), request.GetTitle())
	if err != nil {
		if _, ok := errors.AsType[*connect.Error](err); ok {
			return nil, err
		}
		return nil, connect.NewError(connect.CodeFailedPrecondition, refused(ctx, err))
	}
	if key != "" {
		s.agent.rememberRenewal(renewalKey(session.GetProfile(), session.GetId(), key), next)
		if r.sessionID() != session.GetId() {
			s.agent.rememberRenewal(renewalKey(session.GetProfile(), r.sessionID(), key), next)
		}
	}
	return &agentv1.RenewResponse{SessionId: next, Messages: messages}, nil
}
