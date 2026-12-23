package relay

import (
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// answerChars is the maximum length of a reply sent back into the asking agent's session.
// Longer replies are truncated with a note pointing to the answering bot's Bot Session.
const answerChars = 100_000

// Returns the target bot's display name, handle, and mail.Author record as seen by the sender.
func (f *follow) answerer() (string, string, mail.Author) {
	d := f.delivery
	switch {
	case d.Peer != "":
		handle := d.Peer + "/" + d.Bot
		return handle, handle, mail.Author{Kind: mail.FromPeer, Handle: d.Bot, Name: handle, Origin: d.Peer}
	case d.Link != "":
		handle := d.Bot + "@" + d.Link
		return handle, handle, mail.Author{Kind: mail.FromPeer, Handle: d.Bot, Name: handle, Via: d.Link}
	}
	handle := mail.HandleOf(d.Target)
	name := handle
	if bot, ok := f.relay.bots.Here(d.Target); ok {
		name = bot.Name
	}
	return name, handle, mail.Author{Kind: mail.FromBot, Profile: d.Target, Handle: handle, Name: name}
}

// Builds the answer or failure notice to deliver back into the sending bot's session. Every outcome but the sender's own cancel wakes the
// sender, a silent end included, so it can tell its user the bot never answered. The store holds back the answer of a fan-out member while
// its group is open, because the group is answered together.
// Returns nil when the delivery is not a bot message, has no return session, or is marked with NoReply.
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
			what = "was read, but the bot finished without replying."
			break
		}
		reply := end.Reply
		if cut := strs.Fit(reply, answerChars, ""); cut != reply {
			reply = cut + "\n\n[The reply was truncated here. The full reply is in the Bot Session for @" + handle + ".]"
		}
		return &mail.Mail{ID: mail.AnswerID(d.ID), Target: d.Author.Profile, Session: d.Author.Session, Author: author,
			Category: mail.Answer, Message: reply, Text: roster.Replied(name, handle, reply)}
	case mail.Failed:
		what = "reached the bot, but its reply failed: " + strs.Full(end.Error)
	case mail.Refused:
		what = "was not delivered: " + strs.Full(end.Error)
	case mail.Ambiguous:
		what = "reached the bot, but the outcome is unknown: " + strs.Full(end.Error)
	case mail.Cancelled:
		category, what = mail.Note, "was stopped before it was answered: "+strs.Full(end.Error)
	}
	text := roster.Unanswered(name, handle, what)
	return &mail.Mail{ID: mail.AnswerID(d.ID), Target: d.Author.Profile, Session: d.Author.Session, Author: author, Category: category,
		Message: text, Text: text}
}

// Notifies a user in their sending profile about the final outcome of their bot message.
func (f *follow) tell(done mail.Delivery) {
	if done.Author.Kind != mail.FromPerson || done.Author.Profile == "" || done.Category != mail.Message {
		return
	}
	who := "@" + done.To()
	var notice string
	switch done.Status {
	case mail.Settled:
		if done.Silent {
			notice = who + " read your message and had nothing to add."
		} else {
			notice = who + " answered: " + strs.Line(done.Reply)
		}
	case mail.Cancelled:
		notice = "Your message to " + who + " was stopped."
	case mail.Failed:
		notice = "The reply from " + who + " failed: " + strs.Full(done.Error)
	case mail.Refused:
		notice = "Your message to " + who + " was not delivered: " + strs.Full(done.Error)
	default:
		notice = "It is unknown whether " + who + " answered your message: " + strs.Full(done.Error)
	}
	f.relay.host.Tell(f.relay.config.In(done.Author.Profile), notice)
}
