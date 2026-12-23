package gateway

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// expectation says whether a chat message needs a reply.
type expectation int

const (
	// replyOptional marks a message that did not address the bot, so the chat's silence rule decides whether it may go unanswered.
	replyOptional expectation = iota
	// replyNeeded marks a message that addressed the bot, a command, or one the chat app knows needs a reply.
	replyNeeded
	// replyUnneeded marks a message the chat app knows needs no reply, such as group chatter aimed at another member.
	replyUnneeded
)

// expected resolves whether message needs a reply. Commands and messages the access decision found addressed to the bot (a direct
// chat, a mention, or a mention word the chat app cannot see) always do. Otherwise a connection that knows (Expecter) decides: a
// known true needs a reply, a known false lets the agent stay silent, and unknown leaves the chat's silence rule in charge. For a
// message batched from several, one reply answers them all, so an addressed part wins, then an unknown one, and only parts that are
// all known chatter stay chatter.
func expected(link *Link, message Message, named, command bool) expectation {
	if command {
		return replyNeeded
	}
	if conn, err := link.connection(); err == nil {
		if expecter, ok := conn.(Expecter); ok {
			yes, known := expecter.ReplyExpected(message.Chat, message.ID)
			for _, id := range message.merged {
				if more, told := expecter.ReplyExpected(message.Chat, id); !(known && yes) && !(told && !more) {
					yes, known = more, told
				}
			}
			switch {
			case known && yes:
				return replyNeeded
			case known && !named:
				return replyUnneeded
			}
		}
	}
	if named {
		return replyNeeded
	}
	return replyOptional
}

// Records message as the active prompt for r, applies chat rules, and persists reply expectations.
func (g *Gateway) asked(ctx context.Context, link *Link, r *route, agent Agent, message string, need expectation, spoke, marks,
	human bool) (string, bool) {
	rules := g.tune(ctx, link, r, agent)
	// A message known to need no reply may always go unanswered; otherwise the chat's silence rule decides for unaddressed messages.
	quiet := need == replyUnneeded || rules.Silence == accessconfig.May || rules.Silence != accessconfig.MayNot && need != replyNeeded
	r.mu.Lock()
	// A message behind a running reply does not rewrite what that reply owes: its rule waits for its own reply (replyrule.go).
	changed, fresh := r.ruled(message, quiet, spoke, human)
	if marks && message != "" {
		r.mark(message)
	}
	// Keeps the running reply's starter while busy so queued messages do not overwrite it before their own turns begin.
	if !r.busy {
		r.starter = r.User
	}
	session := r.Session
	r.mu.Unlock()
	g.reached(link, r, r.chat(), message)
	if changed {
		if err := g.save(ctx, link.Config, r); err != nil {
			link.Log().Warn().Str("chat", r.chat().ID).Err(err).Msg("Failed to save chat reply rules")
		}
	}
	return session, fresh
}

// tune resolves and applies chat rules (instructions, silence mode, skills, model, writable folders)
// to r's session whenever the session ID or resolved rules change.
func (g *Gateway) tune(ctx context.Context, link *Link, r *route, agent Agent) access.ChatRules {
	chat := r.chat()
	rules := g.access.Rules(link.Config, link.Platform.Name, chat.ID, chat.Thread, chat.Title)
	tuning := Tuning{Instructions: rules.Instructions, Skills: rules.Skills, Provider: rules.Provider, Model: rules.Model, Writable: rules.Writable}
	switch {
	case rules.Silence == accessconfig.May:
		tuning.Instructions = strings.TrimSpace(tuning.Instructions + "\n\n" + silenceAny)
	case rules.Silence == "" && (chat.Kind == Group || chat.Kind == Channel):
		tuning.Instructions = strings.TrimSpace(tuning.Instructions + "\n\n" + silenceSome)
	}
	// Add the connection's identity line for this chat, such as the bot's handle in a group.
	if conn, err := link.connection(); err == nil {
		if introducer, ok := conn.(Introducer); ok {
			if line := strings.TrimSpace(introducer.Introduce(chat)); line != "" {
				tuning.Instructions = strings.TrimSpace(tuning.Instructions + "\n\n" + line)
			}
		}
	}
	r.mu.Lock()
	session := r.Session
	stamp := strings.Join([]string{session, tuning.Instructions, strings.Join(tuning.Skills, ","), tuning.Provider, tuning.Model,
		strings.Join(tuning.Writable, "\x01")}, "\x00")
	same := r.tuned == stamp
	r.tuned = stamp
	r.mu.Unlock()
	if same {
		return rules
	}
	if err := agent.Tune(ctx, session, tuning); err != nil {
		// Continue replying with whatever rules succeeded and notify the profile owner of partial failures.
		link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("Failed to apply chat rules to session")
		g.sessions.TellIn(link.Profile(), "Some chat rules for "+strs.Filled(chat.Title, chat.ID)+" on "+link.Platform.Title+
			" could not be applied. "+strs.Full(err.Error())+" Update them under Chat rules in /settings "+link.Platform.Name+".")
	}
	return rules
}
