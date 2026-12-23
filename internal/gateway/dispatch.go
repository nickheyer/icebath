package gateway

import (
	"cmp"
	"context"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
)

// Fires lists the gateway's hook points, for the hooks listing and doctor output.
var Fires = []hooks.Site{
	{Point: hooks.PreGatewayDispatch, By: "chat apps", When: "when a chat app message arrives, before the access check"},
	{Point: hooks.PostGatewayAdmission, By: "chat apps", When: "when an admitted non-command message is about to start a reply"},
	{Point: hooks.GatewayPlatformEvent, By: "chat apps",
		When: "when a chat app reports a reaction, edited or deleted message, or connection change"},
	{Point: hooks.GatewayStartup, By: "chat apps", When: "when the chat app service starts, once per profile"},
}

// source builds the hook ChatSource metadata for a message.
func source(link *Link, chat Chat, from Person) hooks.ChatSource {
	return hooks.ChatSource{Platform: link.Platform.Name, Chat: chat.ID, ChatName: chat.Title, ChatType: cmp.Or(chat.Kind, Direct), User: from.ID,
		UserName: from.Name, Thread: chat.Thread, Topic: chat.Topic, Scope: chat.Scope, Profile: link.Profile(), Bot: from.Bot}
}

// carried classifies a message payload for hooks as "command", a media kind, or "text".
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

// dispatched runs PreGatewayDispatch hooks, returning false and discarding live audio if skipped.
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
		link.Log().Info().Str("chat", link.Hashed(message.Chat.ID)).Str("reason", said.Reason).Msg("Hook dropped incoming chat message")
		return message, false
	case said.Rewritten:
		message.Text = said.Text
	}
	return message, true
}

// consumed runs PostGatewayAdmission hooks, posting any replacement reply and returning true if handled.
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
			link.Log().Warn().Str("chat", message.Chat.ID).Err(err).Msg("Could not post hook replacement reply")
		}
	}
	return true
}
