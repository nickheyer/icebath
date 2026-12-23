package gateway

import (
	"context"
	"errors"
	"time"

	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// parkedNotice is what a chat is told when its message routes to a profile that cannot take messages right now. It names neither the
// profile nor why, and asks for the message again because nothing of it was kept.
const parkedNotice = "The agent is currently unavailable; please resend your message in a moment."

// parkedWindow is how long a chat goes without a second unavailable notice for the same profile, so a burst of messages (or a
// reconnecting transport draining its backlog) posts one notice instead of one per message.
const parkedWindow = time.Minute

// ErrUnavailable is reported through Message.Taken for a delivery routed to a profile that cannot take messages right now, when the
// transport answers its chat app only after Taken (Message.Redelivers): the chat app then delivers it again later. Nothing of the
// message was kept.
var ErrUnavailable = errors.New("The profile this message routes to is not being served right now; deliver it again shortly.")

// routeNotice identifies a chat told that a profile is unavailable.
type routeNotice struct {
	profile, app, chat, thread string
}

// unserved reports where message routes from link when that profile cannot take it: missing when a route names a profile that does
// not exist here, or unavailable when the profile exists but its session storage cannot be opened right now.
func (g *Gateway) unserved(link *Link, message Message) (target string, missing, unavailable bool) {
	if link.parent != nil {
		return "", false, false
	}
	if target = routeTarget(link, message); target == "" {
		return "", false, false
	}
	if !link.Config.Exists(target) {
		return target, true, false
	}
	if _, err := g.store(link.Config.In(target)); err != nil {
		return target, false, true
	}
	return target, false, false
}

// refusedRoute refuses an admitted message whose route leads to a profile that cannot take it, reporting whether it was refused and the
// error to report through Message.Taken. A route to a missing profile drops the message with a warning, since answering from the bot's
// own profile would hand a chat routed elsewhere to the wrong sessions. A route to a profile whose sessions cannot be opened is refused
// out loud: a transport that answers its chat app only after Taken gets ErrUnavailable so the chat app redelivers it, and any other
// chat is asked, at most once per parkedWindow, to resend.
func (g *Gateway) refusedRoute(ctx context.Context, link *Link, message Message) (bool, error) {
	target, missing, unavailable := g.unserved(link, message)
	switch {
	case missing:
		link.Log().Warn().Str("target", target).Str("chat", message.Chat.ID).
			Msg("Dropped a message a profile route sends to profile " + target + ", which does not exist. Create that profile or change " +
				"the route with /settings " + gatewayconfig.ProfileRoutes + ".")
		return true, nil
	case !unavailable:
		return false, nil
	case message.Redelivers:
		link.Log().Warn().Str("target", target).Str("chat", message.Chat.ID).
			Msg("Refused a message routed to an unavailable profile; the chat app will deliver it again")
		return true, ErrUnavailable
	case message.opening || message.Withdrawn || message.Reaction != nil || message.Edited:
		return true, nil
	}
	key := routeNotice{profile: target, app: link.Platform.Name, chat: message.Chat.ID, thread: message.Chat.Thread}
	now := time.Now()
	g.controls.mu.Lock()
	for told, at := range g.controls.told {
		if now.Sub(at) >= parkedWindow {
			delete(g.controls.told, told)
		}
	}
	_, told := g.controls.told[key]
	if !told {
		if g.controls.told == nil {
			g.controls.told = map[routeNotice]time.Time{}
		}
		g.controls.told[key] = now
	}
	g.controls.mu.Unlock()
	if told {
		link.Log().Info().Str("target", target).Str("chat", message.Chat.ID).
			Msg("Refused a message routed to an unavailable profile; the chat was already told")
		return true, nil
	}
	link.Log().Warn().Str("target", target).Str("chat", message.Chat.ID).
		Msg("Refused a message routed to an unavailable profile; asking the sender to resend")
	if err := g.reply(ctx, link, message, parkedNotice, false); err != nil {
		link.Log().Warn().Str("chat", message.Chat.ID).Err(err).Msg("Could not tell the chat that the agent is unavailable")
	}
	return true, nil
}
