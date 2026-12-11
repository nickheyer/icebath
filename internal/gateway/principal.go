package gateway

import (
	"cmp"
	"context"
	"errors"

	"github.com/nickheyer/icebath/v2/internal/gateway/access"
)

// Some commands change how a whole session behaves towards everyone it answers, such as no longer asking before risky commands.
// A session is keyed by chat, not by sender, so in a chat several people share every member would inherit what one of them turned
// off. Such a command is therefore taken only from a session that is its sender's alone, and where commands are restricted, only
// from an admin. Turning a protection back on is never refused: that is the safe direction, and a refusal would leave it off in a
// chat that has since become shared.

// Loosener is implemented by agents that know which of their commands lower a protection for a whole session.
type Loosener interface {
	// Loosens reports whether text, a command typed in session, would turn off a protection for everyone the session answers. It
	// is false for the same command when it would turn the protection back on.
	Loosens(ctx context.Context, session, text string) bool
}

// Tightener is implemented by agents that can turn a session's protections back on.
type Tightener interface {
	// Tighten turns back on every protection that is off for the whole of session, such as asking before risky commands, and
	// reports whether one was off.
	Tighten(ctx context.Context, session string) (bool, error)
}

// What a chat is told when a session moved into it had a protection off that the person who moved it may not turn off there.
const (
	tightenedShared = "🔒 This session ran commands without asking where it came from. It asks before risky commands again, " +
		"because here it answers everyone in this chat."
	tightenedAdmin = "🔒 This session ran commands without asking where it came from. It asks before risky commands again, " +
		"because only an admin of this chat can turn that off."
)

// Refusals of a command that lowers a protection for a whole session.
const (
	loosenAdmin  = "Only an admin of this chat can turn that protection off. Ask an admin, or use it in a direct chat with the bot."
	loosenShared = "This session answers everyone in this chat, so a protection cannot be turned off for all of them from here. " +
		"Use the command in a direct chat with the bot."
)

// solo reports whether the session a message from the person lands in belongs to that person alone, so what a command changes for
// the session reaches nobody else: a direct chat its connection vouches for as reaching one person, or a group or channel where
// every person has a session of their own. A direct chat no connection vouches for (a published topic, a shared stream, another
// agent, an automation address with one sender for every caller) is not one person's.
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

// loosened returns why message, a command typed in r's chat, is refused for lowering a protection of a session that is not its
// sender's alone, or empty when the command may run.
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

// guarded returns why the person may not lower a protection of the whole session their messages in chat land in, or empty when they
// may: the chat restricts commands and the person is no admin there, or the session is not the person's alone. It goes with every
// message to the agent (Said.Guarded), which holds a command to it where the command takes effect, so one reached through another
// name, such as a command of the profile's own that runs it, is refused like the command typed outright.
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

// commanding returns whether from is an admin of chat and whether chat restricts commands, by the settings of the profile whose bot
// the message reached: the same rules that admitted it and limited its commands, and that decide who answers a prompt there
// (actors.go answererOf), for a chat a profile route sends to another profile too. A sender with no ID is no admin.
func (g *Gateway) commanding(link *Link, chat Chat, from Person) (admin, limited bool) {
	bot := link
	if link.parent != nil {
		bot = link.parent
	}
	_, admin, limited = g.access.Commanding(bot.Config, access.Request{Platform: link.Platform.Name, Chat: chat.ID, Kind: kindOf(chat.Kind),
		Thread: chat.Thread, User: from.ID, Aliases: from.Aliases, Name: from.Name, Bot: from.Bot, Roles: from.Roles}, "")
	return admin && from.ID != "", limited
}

// tighten turns the protections of session back on before it moves into r's chat, when the person moving it there, by resuming it,
// handing it over or branching it into a thread, may not turn them off there. A session carries what was turned off in it, so
// without this a session that stopped asking in one person's chat would stop asking for everyone in a chat they share. It runs
// before the route names the session, so no message in the chat ever reaches the session while a protection is still off, and it
// returns what the chat is told once the move is done, or empty when nothing was turned back on. An error means the protections
// could not be turned back on, and the caller then leaves the session where it was.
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
	tightened, err := tightener.Tighten(ctx, session)
	if err != nil {
		link.Log().Warn().Str("session", session).Err(err).Msg("Could not turn a session's protections back on before moving it into a chat")
		return "", errUntightened
	}
	switch {
	case !tightened:
		return "", nil
	case why == loosenAdmin:
		return tightenedAdmin, nil
	}
	return tightenedShared, nil
}

// errUntightened refuses to move a session into a chat when a protection that is off in it could not be turned back on there.
var errUntightened = errors.New("The session could not be moved here, because icebath could not make it ask before risky commands " +
	"again, and here it answers people who may not turn that off. Try again in a moment.")

// admin reports whether from is an admin of chat: a command admin where the chat restricts commands, or an access approver
// (Said.Admin). The agent lets only an admin do from a chat what runs without an approval or spends the profile's money.
func (g *Gateway) admin(link *Link, chat Chat, from Person) bool {
	admin, _ := g.commanding(link, chat, from)
	return admin
}

// unstamped returns message without the timestamp prefix that opens its text, with the time the prefix named standing in when the
// chat app gave none. The prefix goes before anything reads the text as a command: the agent runs what is left as one, so a command
// behind a prefix would otherwise pass every check made on the text as it arrived, such as the access rules for commands and the
// refusal of one that lowers a protection.
func unstamped(link *Link, message Message) Message {
	if clean, at := undated(message.Text, zoneOf(link.Config)); clean != message.Text {
		message.Text = clean
		if message.Time.IsZero() {
			message.Time = at
		}
	}
	return message
}
