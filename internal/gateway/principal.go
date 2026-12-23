package gateway

import (
	"cmp"
	"context"
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Some commands change session-wide behavior for everyone using that session (for example,
// disabling approval prompts for risky commands). Because sessions are keyed by chat rather than
// by sender, lowering a protection in a shared chat would weaken it for every member. Commands
// that lower protections are therefore only allowed in single-user sessions, and only from a chat
// admin when commands are restricted. Re-enabling protections is always permitted.

// Loosener is implemented by agents that can detect commands that lower session-wide protections.
type Loosener interface {
	// Loosens reports whether text typed in session would disable or relax a session-wide
	// protection. It returns false when the command tightens or re-enables protections.
	Loosens(ctx context.Context, session, text string) bool
}

// Tightener is implemented by agents that can restore disabled protections on a session.
type Tightener interface {
	// Tighten restores every relaxed session-wide protection (such as approval prompts and
	// auto-writable loop/heartbeat directories) and reports the restored protections.
	Tighten(ctx context.Context, session string) (Tightened, error)
}

// Tightened records which protections Tighten restored on a session.
type Tightened struct {
	// Asks reports that auto-approval was turned off and the session asks before risky commands again.
	Asks bool
	// Fewer reports that a looser per-session approval mode (such as smart on a manual profile)
	// was reset to match the profile default.
	Fewer bool
	// Folders lists directories where loops and heartbeats could edit files without asking,
	// which require confirmation again.
	Folders []string
}

// tightenedNotice builds the chat notification shown when a moved session had its protections
// automatically restored for the target chat.
func tightenedNotice(put Tightened, why string) string {
	because := "because this session is shared with everyone in this chat."
	if why == loosenAdmin {
		because = "because only a chat admin can disable that."
	}
	folders := strs.And(put.Folders)
	switch {
	case put.Asks && len(put.Folders) > 0:
		return "🔒 Before moving here, this session ran commands and edited files in " + folders + " without asking. It asks before " +
			"risky commands again, and its loop and heartbeat ask before editing files there, " + because
	case put.Fewer && len(put.Folders) > 0:
		return "🔒 Before moving here, this session used a looser approval mode than its profile and edited files in " + folders +
			" without asking. It follows its profile's approval mode again, and its loop and heartbeat ask before editing " +
			"files there, " + because
	case put.Fewer:
		return "🔒 Before moving here, this session used a looser approval mode than its profile. It follows its profile's approval " +
			"mode again, " + because
	case len(put.Folders) > 0:
		return "🔒 Before moving here, this session's loop and heartbeat edited files in " + folders + " without asking. They ask " +
			"before editing files there again, " + because
	}
	return "🔒 Before moving here, this session ran commands without asking. It asks before risky commands again, " + because
}

// Refusal messages for commands that lower session-wide protections.
const (
	loosenAdmin  = "Only a chat admin can turn off that protection. Ask an admin, or run this command in a direct chat with the bot."
	loosenShared = "This session is shared with everyone in this chat, so protections cannot be turned off here. " +
		"Run this command in a direct chat with the bot."
)

// solo reports whether messages from from in chat land in a session private to that single user:
// either a confidential direct chat verified by the transport, or a group/channel configured with
// per-user sessions. Unverified direct chats (published topics, shared streams, bots, or shared
// automation endpoints) are not considered private.
func (g *Gateway) solo(link *Link, chat Chat, from Person) bool {
	if from.ID == "" {
		return false
	}
	if cmp.Or(chat.Kind, Direct) != Direct {
		return personal(link.Config, chat)
	}
	conn, err := link.connection()
	if err != nil {
		return false
	}
	private, vouches := conn.(Confidential)
	return vouches && private.Confidential(chat)
}

// loosened returns a refusal reason if message lowers a protection in a shared or restricted
// session, or "" if the command is allowed.
func (g *Gateway) loosened(ctx context.Context, link *Link, r *route, agent Agent, message Message) string {
	loosener, ok := agent.(Loosener)
	if !ok {
		return ""
	}
	r.mu.Lock()
	session, chat := r.Session, r.Chat
	r.mu.Unlock()
	if !loosener.Loosens(ctx, session, message.Text) {
		return ""
	}
	return g.guarded(link, chat, message.From)
}

// guarded returns a refusal reason if from cannot lower protections in chat (either because
// commands are admin-restricted or the session is shared), or "" when allowed. The reason is
// forwarded to the agent in Said.Guarded so aliased or custom commands enforce the same check.
func (g *Gateway) guarded(link *Link, chat Chat, from Person) string {
	admin, limited := g.commanding(link, chat, from)
	switch {
	case limited && !admin:
		return loosenAdmin
	case !g.solo(link, chat, from):
		return loosenShared
	}
	return ""
}

// commanding checks whether from is a chat admin and whether chat restricts commands, using the
// receiving bot's profile config (matching admission and prompt-answering rules even when a route
// forwards to another profile). Senders without an ID are never treated as admins.
func (g *Gateway) commanding(link *Link, chat Chat, from Person) (admin, limited bool) {
	bot := link
	if link.parent != nil {
		bot = link.parent
	}
	_, admin, limited = g.access.Commanding(bot.Config, access.Request{Platform: link.Platform.Name, Chat: chat.ID, Kind: kindOf(chat.Kind),
		Thread: chat.Thread, User: from.ID, Aliases: from.Aliases, Name: from.Name, Bot: from.Bot, Roles: from.Roles}, "")
	return admin && from.ID != "", limited
}

// allowed returns the slash commands from may run under chat's restrictions (/help and /whoami
// first), or nil if unrestricted. The list is attached to Said.Commands for the agent.
func (g *Gateway) allowed(link *Link, chat Chat, from Person) []string {
	bot := link
	if link.parent != nil {
		bot = link.parent
	}
	return g.access.Allowed(bot.Config, access.Request{Platform: link.Platform.Name, Chat: chat.ID, Kind: kindOf(chat.Kind),
		Thread: chat.Thread, User: from.ID, Aliases: from.Aliases, Name: from.Name, Bot: from.Bot, Roles: from.Roles})
}

// tighten restores relaxed protections on session before routing it into r's chat if by cannot
// lower protections there. It runs before the route binds the session so no chat message can reach
// an unprotected session, and returns a chat notice describing anything restored (or "" if none).
// On error, callers abort the move and keep the session where it is.
func (g *Gateway) tighten(ctx context.Context, link *Link, r *route, session string, by Person) (string, error) {
	agent, ok := g.agent()
	if !ok || session == "" {
		return "", nil
	}
	tightener, able := agent.(Tightener)
	if !able {
		return "", nil
	}
	why := g.guarded(link, r.chat(), by)
	if why == "" {
		return "", nil
	}
	put, err := tightener.Tighten(ctx, session)
	if err != nil {
		link.Log().Warn().Str("session", session).Err(err).Msg("Failed to restore session protections before moving session into chat")
		return "", errUntightened
	}
	if !put.Asks && !put.Fewer && len(put.Folders) == 0 {
		return "", nil
	}
	return tightenedNotice(put, why), nil
}

// errUntightened is returned when a session cannot be moved because its protections failed to restore.
var errUntightened = errors.New("Could not move this session here because icebath failed to restore its protections, and " +
	"members of this chat cannot disable them. Try again in a moment.")

// admin reports whether from is a chat admin or access approver for chat (Said.Admin).
func (g *Gateway) admin(link *Link, chat Chat, from Person) bool {
	admin, _ := g.commanding(link, chat, from)
	return admin
}

// unstamped strips a leading timestamp prefix from message.Text and uses that timestamp if
// message.Time is zero. Stripping before command checks prevents prefixed commands from bypassing
// access control or protection guards.
func unstamped(link *Link, message Message) Message {
	if clean, at := undated(message.Text, zoneOf(link.Config)); clean != message.Text {
		message.Text = clean
		if message.Time.IsZero() {
			message.Time = at
		}
	}
	return message
}
