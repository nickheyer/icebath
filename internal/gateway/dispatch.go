package gateway

import (
	"cmp"
	"context"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/hooks"
)

// The moments of the chat apps the hook points hear of, which the hooks screen and Doctor say of each point
var Fires = []hooks.Site{
	{Point: hooks.PreGatewayDispatch, By: "the chat apps", When: "when a chat app message arrives, before the access check"},
	{Point: hooks.PostGatewayAdmission, By: "the chat apps", When: "when an admitted non-command message is about to start a reply"},
	{Point: hooks.GatewayPlatformEvent, By: "the chat apps",
		When: "when an app reports a reaction, an edited or deleted message, or a connection change"},
	{Point: hooks.GatewayStartup, By: "the chat apps", When: "when the chat app service starts, once per profile"},
}

// The chat of a message and who wrote it there, as the hooks of the chat apps read them
func source(link *Link, chat Chat, from Person) hooks.ChatSource {
	return hooks.ChatSource{Platform: link.Platform.Name, Chat: chat.ID, ChatName: chat.Title, ChatType: cmp.Or(chat.Kind, Direct), User: from.ID,
		UserName: from.Name, Thread: chat.Thread, Topic: chat.Topic, Scope: chat.Scope, Profile: link.Profile(), Bot: from.Bot}
}

// What a message carries, as the hooks of the chat apps name it: a command, otherwise the kind of its first file where it has no words,
// otherwise text
func carried(message Message) string {
	if word, _ := command(message.Text); word != "" {
		return "command"
	}
	if message.Spoken {
		return Voice
	}
	if len(message.Files) > 0 && message.Text == "" {
		return message.Files[0].Kind
	}
	return "text"
}

// Hands a message to the hooks of the profile that may drop or reword it before it is handled: the message as it goes on, false for one a
// hook dropped, whose recordings go. Nothing is asked while no hook is set, and a press of a button is no message
func (g *Gateway) dispatched(ctx context.Context, link *Link, message Message) (Message, bool) {
	if g.hooks == nil || message.Press != nil || !g.hooks.Has(link.Config, hooks.PreGatewayDispatch) {
		return message, true
	}
	media := []string{}
	for _, file := range message.Files {
		media = append(media, file.Kind)
	}
	arriving := hooks.Arriving{Platform: link.Platform.Name, Profile: link.Profile(), Text: message.Text, Message: message.ID,
		Kind: carried(message), Media: media, Mentioned: message.Mentioned, Source: source(link, message.Chat, message.From)}
	if quoted := message.Reply; quoted != nil {
		arriving.ReplyTo, arriving.ReplyText = quoted.ID, contexts.Unmarked(quoted.Text)
	}
	said := g.hooks.PreDispatch(ctx, link.Config, arriving)
	switch {
	case said.Skip:
		if message.Spoken {
			discard(message.Files)
		}
		link.Log().Info().Str("chat", message.Chat.ID).Str("reason", said.Reason).Msg("A hook dropped a chat message")
		return message, false
	case said.Rewritten:
		message.Text = said.Text
	}
	return message, true
}

// Offers a message let in, that is no command, to the hooks of the profile that may take it over before its session hears of it: true for
// one a hook handled, whose words in place of a reply the chat is told where the hook gave some
func (g *Gateway) consumed(ctx context.Context, link *Link, r *route, message Message) bool {
	if g.hooks == nil || !g.hooks.Has(link.Config, hooks.PostGatewayAdmission) {
		return false
	}
	r.mu.Lock()
	admitted := hooks.Admitted{SessionKey: r.Key, Session: r.Session, Platform: link.Platform.Name, Message: message.ID, Text: message.Text,
		Source: source(link, r.Chat, message.From)}
	r.mu.Unlock()
	taken := g.hooks.PostAdmission(ctx, link.Config, admitted)
	if !taken.Handled {
		return false
	}
	if taken.Reply != "" {
		if err := g.reply(ctx, link, message, taken.Reply, false); err != nil {
			link.Log().Warn().Str("chat", message.Chat.ID).Err(err).Msg("A hook's replacement reply could not be posted")
		}
	}
	return true
}
