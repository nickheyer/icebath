package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Headers a program names the session of its conversation and the key of its conversation with, and the longest either may be
const (
	sessionHeader = "X-Icebath-Session-Id"
	keyHeader     = "X-Icebath-Session-Key"
	headerLimit   = 256
)

// One message of a conversation as a program tells it: who wrote it and what it said
type said struct {
	role sessionsv1.Role
	text string
}

// The value of a header that names a session or the key of a conversation, refused when it holds what no such name may or is longer than
// either may be
func named(r *http.Request, header string) (string, error) {
	value := strings.TrimSpace(r.Header.Get(header))
	switch {
	case value == "":
		return "", nil
	case strings.ContainsAny(value, "\r\n\x00"), header == sessionHeader && (strings.ContainsAny(value, `/\`) || value == "." || value == ".."):
		return "", invalid("%s holds a character it may not hold. Send a plain word.", header)
	case len([]rune(value)) > headerLimit:
		return "", invalid("%s is longer than the %d characters it may be.", header, headerLimit)
	}
	return value, nil
}

// Key of the conversation a request with no session of its own belongs to: the same for every request that starts as it does, so a
// conversation a program sends again with one more message goes on where it was
func derived(system, first string) string {
	sum := sha256.Sum256([]byte(system + "\x00" + first))
	return "chat:" + hex.EncodeToString(sum[:16])
}

// The messages a person and the agent wrote in the session, as a program would tell them: each message of the person, and after it the
// last thing the agent wrote before the person wrote again
func (a *API) transcript(ctx context.Context, store sessions.Store, session string) ([]said, error) {
	messages, err := store.Messages(ctx, session, sessions.Display)
	if err != nil {
		return nil, err
	}
	var out []said
	for _, message := range messages {
		text := strings.TrimSpace(message.GetText())
		if message.GetRemoved() || message.GetDisplay() == "hidden" || text == "" {
			continue
		}
		switch message.GetRole() {
		case sessionsv1.Role_ROLE_USER:
			out = append(out, said{message.GetRole(), text})
		case sessionsv1.Role_ROLE_ASSISTANT:
			if n := len(out); n > 0 && out[n-1].role == sessionsv1.Role_ROLE_ASSISTANT {
				out[n-1].text = text
			} else {
				out = append(out, said{message.GetRole(), text})
			}
		}
	}
	return out, nil
}

// Whether two tellings of a conversation say the same
func same(x, y []said) bool {
	if len(x) != len(y) {
		return false
	}
	for i := range x {
		if x[i].role != y[i].role || x[i].text != y[i].text {
			return false
		}
	}
	return true
}

// Makes a session of the API for the profile, in the folder sessions of the profile start in when nothing names one, holding the
// conversation so far when there is one
func (a *API) open(ctx context.Context, cfg *config.Config, store sessions.Store, who, title string, history []said) (string, error) {
	dir, err := a.sessions.Folder(cfg)
	if err != nil {
		return "", err
	}
	made := &sessionsv1.Session{Profile: cfg.Profile(), Source: Source, Directory: dir}
	// The key a program sends for whom it talks is who the session is with, which the sessions of one person are found by
	if who != "" {
		made.Peer = &sessionsv1.Peer{UserId: who, SessionKey: who}
	}
	session, err := store.Create(ctx, made)
	if err != nil {
		return "", err
	}
	if title = strings.TrimSpace(title); title != "" {
		if next, err := store.NextTitle(ctx, cfg.Profile(), title); err == nil {
			store.SetTitle(ctx, session.GetId(), next, sessions.TitleDerived)
		}
	}
	if len(history) == 0 {
		return session.GetId(), nil
	}
	messages := make([]*sessionsv1.Message, 0, len(history))
	for _, one := range history {
		messages = append(messages, &sessionsv1.Message{Role: one.role, Text: one.text})
	}
	if err := store.Append(ctx, session.GetId(), sessions.Guard{}, messages...); err != nil {
		return "", err
	}
	return session.GetId(), nil
}

// The session of the profile a program names, followed to where a compression continued it; not found for one of another profile
func (a *API) resolve(ctx context.Context, cfg *config.Config, store sessions.Store, ref string) (*sessionsv1.Session, error) {
	session, err := store.Resolve(ctx, cfg.Profile(), ref)
	if errors.Is(err, sessions.ErrNotFound) || err == nil && session.GetProfile() != cfg.Profile() {
		return nil, missing("session_not_found", "There is no session %s.", ref)
	}
	return session, err
}

// The session a conversation goes on in. One a program names by the key of its conversation goes on where that key last led, a new
// session when it led nowhere yet. One a program tells whole goes on in the session that holds exactly what it tells, and in a new one
// holding what it tells otherwise, such as after the program changed what was said earlier
func (a *API) conversing(ctx context.Context, cfg *config.Config, key, who, title string, history []said, whole bool) (string, error) {
	store, err := a.runner.Store(cfg)
	if err != nil {
		return "", err
	}
	if known, ok := a.kept(cfg).Conversations[key]; ok {
		if session, err := store.Resolve(ctx, cfg.Profile(), known.Session); err == nil && session.GetProfile() == cfg.Profile() {
			if !whole {
				return session.GetId(), nil
			}
			if stored, err := a.transcript(ctx, store, session.GetId()); err == nil && same(stored, history) {
				return session.GetId(), nil
			}
		}
	}
	if !whole {
		history = nil
	}
	session, err := a.open(ctx, cfg, store, who, title, history)
	if err != nil {
		return "", err
	}
	return session, a.keep(cfg, func(state *kept) { state.Conversations[key] = conversation{Session: session, At: time.Now()} })
}

// Has the conversation of the key go on in the session from now on, such as after a compression continued it in another
func (a *API) moved(cfg *config.Config, key, session string) {
	if key == "" || session == "" {
		return
	}
	a.keep(cfg, func(state *kept) {
		if known, ok := state.Conversations[key]; !ok || known.Session != session {
			state.Conversations[key] = conversation{Session: session, At: time.Now()}
		}
	})
}
