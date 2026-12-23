package gateway

import (
	"context"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// senderGone explains why a recurring prompt in a chat session is skipped when its author loses chat access.
const senderGone = "The user who scheduled this is no longer allowed to use this chat."

// Senders is a runner registrant that re-checks chat access for the author of a recurring prompt
// (/loop, heartbeat, or scheduled job) before each wakeup. Because wakeups bypass inbound access
// checks, a wakeup runs only while a message from that author would still be admitted, resuming
// automatically if access is restored.
type Senders struct {
	Gateway *Gateway

	mu sync.Mutex
	// warned tracks (profile, session, sender) triples already logged so repeated refusals log once until admitted again.
	warned map[senderKey]bool
}

// senderKey identifies one author's recurring prompts in a single session.
type senderKey struct {
	profile, session, sender string
}

func (*Senders) Sources() []runner.Source { return nil }

// Refuses returns a refusal reason if author can no longer start turns in session (runner.Sender),
// or "" if the session has no chat, author is not a chat app user (local user, client, or icebath
// bot), or a message from author would currently be admitted.
func (s *Senders) Refuses(ctx context.Context, cfg *config.Config, session string, author tools.Author) string {
	if author.ID == "" || strings.HasPrefix(author.ID, "bot:") {
		return ""
	}
	app, chat, last, found := s.Gateway.talking(cfg.Profile(), session)
	if !found || app == "" {
		return ""
	}
	// Stored authors only carry basic identity, so reuse the latest chat sender when IDs match
	// to include aliases and roles for access rules.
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
			Msg("Skipped recurring prompt because its author is no longer allowed in this chat")
	}
	return senderGone
}

// Allows returns the current command allowance for author in session's chat (runner.Commander):
// the chat platform, allowed commands (nil if unrestricted), and any protection guard. Returns
// false if the session has no linked chat or author is not a chat user (matching Refuses). When
// the chat platform is disconnected, author falls back to the minimal command set (/help and
// /whoami) with protection lowering blocked.
func (s *Senders) Allows(_ context.Context, cfg *config.Config, session string, author tools.Author) (runner.Allowance, bool) {
	if author.ID == "" || strings.HasPrefix(author.ID, "bot:") {
		return runner.Allowance{}, false
	}
	app, chat, last, found := s.Gateway.talking(cfg.Profile(), session)
	if !found || app == "" {
		return runner.Allowance{}, false
	}
	link, _, linked := s.Gateway.chatting(cfg.Profile(), session)
	if !linked {
		return runner.Allowance{Platform: app, Commands: s.Gateway.access.Allowed(cfg, access.Request{}), Guarded: loosenShared}, true
	}
	// When IDs match, reuse the latest chat sender so aliases and roles apply, matching Refuses.
	person := Person{ID: author.ID, Name: author.Name, Bot: author.Bot}
	if last.ID == author.ID {
		person = last
	}
	return runner.Allowance{Platform: app, Commands: s.Gateway.allowed(link, chat, person), Guarded: s.Gateway.guarded(link, chat, person)},
		true
}
