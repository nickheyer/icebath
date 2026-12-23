package gateway

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// intake returns the config of the profile whose connection received the link's messages: the parent's for a link lent to another
// profile, else the link's own. The bot loop rules of a chat live in that profile.
func (l *Link) intake() *config.Config {
	if l.parent != nil {
		return l.parent.Config
	}
	return l.Config
}

// chained applies the bot exchange rules (access.Chain) to an admitted message in the receiving profile and reports whether it goes
// on. A message icebath injected, an edit and a reaction are no part of an exchange.
func (g *Gateway) chained(link *Link, message Message) bool {
	if message.injected || message.Edited || message.Reaction != nil || message.opening {
		return true
	}
	ok, why := g.access.Chain(link.intake(), link.Platform.Name, message.Chat.ID, message.From.ID, message.Text, message.From.Bot)
	if !ok {
		link.Log().Info().Str("chat", link.Hashed(message.Chat.ID)).Str("sender", message.From.ID).Str("why", why).
			Msg("Dropped a bot message by the bot exchange rules")
	}
	return ok
}

// chainReplied records a delivered final reply to a bot, so that bot answering it ends the exchange unless Answer bot replies is on.
func (g *Gateway) chainReplied(f *follow) {
	f.route.mu.Lock()
	starter := f.route.starter
	f.route.mu.Unlock()
	if starter.Bot {
		g.access.Replied(f.link.intake(), f.link.Platform.Name, f.route.chat().ID, starter.ID)
	}
}

// chainFailed records a reply in the chat that failed or was stopped. A failure on the account, which no retry fixes until someone
// fixes it, holds bot messages in the chat (access.Failed).
func (g *Gateway) chainFailed(f *follow, event Event) {
	if !event.Failed && !event.Cut {
		return
	}
	switch provider.Reason(event.Failure) {
	case provider.ReasonBilling, provider.ReasonAuth, provider.ReasonAuthPermanent:
		g.access.Failed(f.link.intake(), f.link.Platform.Name, f.route.chat().ID, event.Failed, event.Resets)
	default:
		g.access.Failed(f.link.intake(), f.link.Platform.Name, f.route.chat().ID, false, event.Resets)
	}
}

// chainEnded records the end of the reply the follower watched, which lifts a hold when it neither failed nor was stopped.
func (g *Gateway) chainEnded(f *follow) {
	if f.work == nil {
		return
	}
	g.access.Ended(f.link.intake(), f.link.Platform.Name, f.route.chat().ID, f.work.began)
}
