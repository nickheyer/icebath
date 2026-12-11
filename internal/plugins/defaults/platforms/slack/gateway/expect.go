package gateway

import (
	"regexp"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	slackconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/slack/config"
)

// leadingUser matches a user mention (<@U123> or <@U123|name>) that opens a Slack message; <!here> and <#C123> address the room.
var leadingUser = regexp.MustCompile(`^\s*<@([^>|\s]+)(?:\|[^>]*)?>`)

// expect records whether message, delivered from the Slack text raw, needs a reply. It does when it is a one-to-one direct message, a
// command, or mentions the app. It does not when it opens by mentioning someone else, when it is a reply in a channel thread that does
// not mention the app and Quiet thread replies is on, or when it is an unaddressed top-level message the gateway gives a thread and a
// session of its own. Otherwise, such as a plain follow-up in a thread the app is part of, it is usually meant for the app, so whether
// it may go unanswered stays unknown and the chat's own rule decides.
func (a *app) expect(w workspace, message gateway.Message, raw string, command bool) {
	if message.ID == "" {
		return
	}
	known, expected := true, false
	switch place := message.Chat; {
	case place.Kind == gateway.Direct || command || message.Mentioned:
		expected = true
	case a.addressedOther(w, raw):
	case place.Thread != "" && a.link.Config.GetBool(slackconfig.FollowupSilence):
	case place.Thread == "" && gateway.AutoThreads(a.link.Config, slackconfig.Name, place):
	default:
		known = false
	}
	key := message.Chat.ID + "\x00" + message.ID
	a.mu.Lock()
	defer a.mu.Unlock()
	if !known {
		a.expects.forget(key)
		return
	}
	a.expects.put(key, expected, threadKept)
}

// addressedOther reports whether raw opens by mentioning a person other than the app.
func (a *app) addressedOther(w workspace, raw string) bool {
	found := leadingUser.FindStringSubmatch(raw)
	return found != nil && found[1] != w.user && found[1] != a.user
}

// ReplyExpected reports whether the delivered message id in chat needs a reply, and whether that is known: a known false lets the agent
// stay silent, and unknown keeps the visible note for a reply that never came.
func (a *app) ReplyExpected(chat gateway.Chat, id string) (bool, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.expects.get(chat.ID + "\x00" + id)
}

// Introduce returns the identity line for chats in the app's workspace: the bot handle it is connected as there, so the agent does not
// read another participant's mention as its own or ignore a message whose stripped mention of it is no longer visible. In a group or
// channel it adds the rule that only the current sender is known to be present, so the agent never mentions someone it guessed.
func (a *app) Introduce(chat gateway.Chat) string {
	line := ""
	if name := strings.TrimSpace(a.at(chat).name); name != "" {
		line = `You are connected to this Slack workspace as the bot "@` + name + `". Mention and channel routing already chose the ` +
			`messages you receive, so treat each one as meant for you: your mention "@` + name + `" may have been removed from the text, ` +
			`so do not ignore a message only because it is missing. Each line starts with its sender's name and mentions show as ` +
			`@DisplayName; a mention of any other participant is not a mention of you, even when the name looks similar.`
	}
	// The rule against guessed mentions holds in a shared chat even before the bot's own name is known.
	if chat.Kind == gateway.Group || chat.Kind == gateway.Channel {
		line = strings.TrimSpace(line + sharedNote)
	}
	return line
}
