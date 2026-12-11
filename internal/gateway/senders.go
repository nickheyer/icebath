package gateway

import (
	"context"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// senderGone is why a recurring prompt saved in a chat's session does not run while the person who saved it may not write there.
const senderGone = "The person who set it is no longer allowed to use this chat."

// Senders is the runner registrant that checks the person who saved a recurring prompt from a chat, such as a /loop, a heartbeat or a
// scheduled job, again before each wakeup. A wakeup is an internal turn that skips the inbound access check, so it runs only while a
// message from that person in the session's chat would be admitted now; it runs again once they are allowed again.
type Senders struct {
	Gateway *Gateway

	mu sync.Mutex
	// warned holds the session and sender pairs whose refusal was logged, so a refusal is logged once until the sender is admitted again.
	warned map[senderKey]bool
}

// senderKey names one person's recurring prompts in one session.
type senderKey struct {
	profile, session, sender string
}

func (*Senders) Sources() []runner.Source { return nil }

// Refuses returns why author may no longer start turns in session, or "" when the session has no chat, author is no chat app sender (a
// local user, a client, or a bot of another icebath), or a message from author in the session's chat would be admitted now
// (runner.Sender).
func (s *Senders) Refuses(ctx context.Context, cfg *config.Config, session string, author tools.Author) string {
	if author.ID == "" || strings.HasPrefix(author.ID, "bot:") {
		return ""
	}
	app, chat, last, found := s.Gateway.talking(cfg.Profile(), session)
	if !found || app == "" {
		return ""
	}
	// The saved author carries only who they are; the latest sender seen in the chat also carries the aliases and roles access rules
	// may match, so the same person is checked with those.
	person := Person{ID: author.ID, Name: author.Name, Bot: author.Bot}
	if last.ID == author.ID {
		person = last
	}
	key := senderKey{profile: cfg.Profile(), session: session, sender: author.ID}
	if s.Gateway.Admits(ctx, cfg, app, chat, person) {
		s.mu.Lock()
		delete(s.warned, key)
		s.mu.Unlock()
		return ""
	}
	s.mu.Lock()
	logged := s.warned[key]
	if !logged {
		if s.warned == nil {
			s.warned = map[senderKey]bool{}
		}
		s.warned[key] = true
	}
	s.mu.Unlock()
	if !logged {
		log.Warn().Str("profile", key.profile).Str("session", session).Str("app", app).
			Msg("A recurring prompt was not run because the person who set it is no longer allowed in its chat")
	}
	return senderGone
}
