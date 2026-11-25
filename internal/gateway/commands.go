package gateway

import (
	"context"
	"strings"
)

// Has the connection answer a command of its own app, which is then no message to the agent
func (g *Gateway) commanded(ctx context.Context, link *Link, message Message) bool {
	if message.Press != nil || !strings.HasPrefix(strings.TrimSpace(message.Text), "/") {
		return false
	}
	conn, err := link.connection()
	if err != nil {
		return false
	}
	commander, ok := conn.(Commander)
	if !ok {
		return false
	}
	reply, handled := commander.Command(ctx, message)
	if handled && strings.TrimSpace(reply) != "" {
		if err := g.reply(ctx, link, message, reply, true); err != nil {
			link.Log().Warn().Str("chat", message.Chat.ID).Err(err).Msg("The answer to a command of the app could not be posted")
		}
	}
	return handled
}
