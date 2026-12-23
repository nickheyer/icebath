package relay

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Forgotten marks a reply recovered from what a bot last wrote in a reply that ended without a final answer, so the sender knows it was
// not one.
const Forgotten = "[no final reply; their last message this turn:] "

// lastWords returns what the answering bot last wrote during reply when it ended silently after a bot asked it something: its last visible
// text, or the body of a message it tried to send back to the asking bot that was refused, since one that delivered already reached it. A
// notify-only message expects silence and gets nothing.
func (f *follow) lastWords(ctx context.Context, reply runner.Reply) string {
	d := f.delivery
	if d.Category != mail.Message || d.Author.Kind != mail.FromBot && d.Author.Kind != mail.FromPeer ||
		strings.Contains(d.Message, roster.NoReply) || reply.Row <= 0 {
		return ""
	}
	session := strs.Filled(reply.Session, d.Session)
	if session == "" {
		return ""
	}
	store, err := f.relay.host.Store(f.relay.config.In(d.Target))
	if err != nil {
		return ""
	}
	messages, err := store.Messages(ctx, session, sessions.Model)
	if err != nil {
		log.Debug().Str("delivery", d.ID).Err(err).Msg("Could not read the reply transcript for a silent bot answer")
		return ""
	}
	asker := askerForms(d.Author)
	// Message tool calls of this reply that delivered, keyed by call ID: those already reached the asking bot.
	sent := map[string]bool{}
	for i := len(messages) - 1; i >= 0; i-- {
		message := messages[i]
		if message.GetId() != 0 && message.GetId() <= reply.Row {
			break
		}
		if message.GetRole() == sessionsv1.Role_ROLE_TOOL && delivered(message.GetText()) {
			sent[message.GetToolCallId()] = true
			continue
		}
		if message.GetRole() != sessionsv1.Role_ROLE_ASSISTANT {
			continue
		}
		calls := message.GetToolCalls()
		for j := len(calls) - 1; j >= 0; j-- {
			if text := replyAttempt(calls[j], asker); text != "" && !sent[calls[j].GetId()] {
				return text
			}
		}
		if text := strings.TrimSpace(message.GetText()); text != "" && !runner.IsSilent(text) {
			return strings.TrimSpace(unsilenced(text))
		}
	}
	return ""
}

// askerForms returns the lowercase target forms that address the asking bot from the answering bot's side.
func askerForms(author mail.Author) map[string]bool {
	forms := map[string]bool{strings.ToLower(author.Handle): true, strings.ToLower(Sender(author)): true}
	if author.Profile != "" {
		forms[strings.ToLower(author.Profile)] = true
	}
	return forms
}

// replyAttempt returns the body of a message_agent call aimed back at the asking bot, or empty for any other call.
func replyAttempt(call *sessionsv1.ToolCall, asker map[string]bool) string {
	if call.GetName() != roster.Tool {
		return ""
	}
	var args struct {
		Target  string `json:"target"`
		Message string `json:"message"`
	}
	if json.Unmarshal([]byte(call.GetArguments()), &args) != nil {
		return ""
	}
	if !asker[strings.ToLower(strings.TrimPrefix(strings.TrimSpace(args.Target), "@"))] {
		return ""
	}
	return strings.TrimSpace(args.Message)
}

// delivered reports whether a message tool result acknowledges a delivery rather than a refusal.
func delivered(result string) bool {
	var ack struct {
		ID    string `json:"delivery_id"`
		Error string `json:"error"`
	}
	return json.Unmarshal([]byte(result), &ack) == nil && ack.ID != "" && ack.Error == ""
}

// openTail reports whether the failed message is still the last row of its session, which a retry would merge into.
func (f *follow) openTail(ctx context.Context, reply runner.Reply) bool {
	d := f.delivery
	session := strs.Filled(reply.Session, d.Session)
	if session == "" {
		return false
	}
	store, err := f.relay.host.Store(f.relay.config.In(d.Target))
	if err != nil {
		return false
	}
	role, err := store.LastRole(ctx, session)
	return err == nil && role == sessionsv1.Role_ROLE_USER
}
