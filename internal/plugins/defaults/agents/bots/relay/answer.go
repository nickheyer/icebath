package relay

import (
	"strings"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// answerChars is the number of characters of a reply that an answer carries back into the asking agent's session, its budget in that
// agent's context. A longer reply ends in a note that it was cut and that the full reply is in the answering bot's Bot Session
const answerChars = 100_000

// The bot a delivery went to, by its name and handle as the bot that sent it reads them, and who it is as the author of the answer
func (f *follow) answerer() (string, string, mail.Author) {
	d := f.delivery
	if d.Peer != "" {
		handle := d.Peer + "/" + d.Bot
		return handle, handle, mail.Author{Kind: mail.FromPeer, Handle: d.Bot, Name: handle, Origin: d.Peer}
	}
	handle := mail.HandleOf(d.Target)
	name := handle
	if bot, ok := f.relay.bots.Here(d.Target); ok {
		name = bot.Name
	}
	return name, handle, mail.Author{Kind: mail.FromBot, Profile: d.Target, Handle: handle, Name: name}
}

// The answer that goes back to the bot that sent a message, into the session it was sent from: the reply, or what kept it from one, as a
// message the bot answers in a reply of its own. A note it reads with no reply to it when the bot stayed silent or the message was
// stopped. Nil for a delivery that is no message of a bot of this icebath, that has no session to go back to, or that is marked as
// needing no answer
func (f *follow) answerOf(end mail.End) *mail.Mail {
	d := f.delivery
	if d.Category != mail.Message || d.Author.Kind != mail.FromBot || d.Author.Profile == "" || d.Author.Session == "" ||
		strings.Contains(d.Message, roster.NoReply) {
		return nil
	}
	name, handle, author := f.answerer()
	category, what := mail.Answer, ""
	switch end.Status {
	case mail.Settled:
		if end.Silent {
			category, what = mail.Note, "was read, and it had nothing to add."
			break
		}
		reply := end.Reply
		if cut := strs.Fit(reply, answerChars, ""); cut != reply {
			reply = cut + "\n\n[The reply was cut here. The full reply is in the Bot Session for @" + handle + ".]"
		}
		return &mail.Mail{ID: mail.AnswerID(d.ID), Target: d.Author.Profile, Session: d.Author.Session, Author: author,
			Category: mail.Answer, Message: reply, Text: roster.Replied(name, handle, reply)}
	case mail.Failed:
		what = "reached it, but its reply failed: " + strs.Full(end.Error)
	case mail.Refused:
		what = "was not delivered: " + strs.Full(end.Error)
	case mail.Ambiguous:
		what = "reached it, but the outcome is unknown: " + strs.Full(end.Error)
	case mail.Cancelled:
		category, what = mail.Note, "was stopped before it was answered: "+strs.Full(end.Error)
	}
	text := roster.Unanswered(name, handle, what)
	return &mail.Mail{ID: mail.AnswerID(d.ID), Target: d.Author.Profile, Session: d.Author.Session, Author: author, Category: category,
		Message: text, Text: text}
}

// Tells a user who sent a message what came of it, in the windows of the profile they sent it from
func (f *follow) tell(done mail.Delivery) {
	if done.Author.Kind != mail.FromPerson || done.Author.Profile == "" || done.Category != mail.Message {
		return
	}
	who := "@" + done.To()
	var said string
	switch done.Status {
	case mail.Settled:
		if done.Silent {
			said = who + " read your message and had nothing to add."
		} else {
			said = who + " answered: " + strs.Line(done.Reply)
		}
	case mail.Cancelled:
		said = "Your message to " + who + " was stopped."
	case mail.Failed:
		said = "The reply from " + who + " to your message failed: " + strs.Full(done.Error)
	case mail.Refused:
		said = "Your message to " + who + " was not delivered: " + strs.Full(done.Error)
	default:
		said = "It is not known whether " + who + " answered your message: " + strs.Full(done.Error)
	}
	f.relay.host.Tell(f.relay.config.In(done.Author.Profile), said)
}
