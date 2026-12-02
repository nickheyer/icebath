package gateway

import "context"

// Tells the app that the messages that showed a reply took their last form
func settle(ctx context.Context, conn Connection, chat Chat, ids []string) {
	settler, ok := conn.(Settler)
	if !ok {
		return
	}
	for _, id := range ids {
		settler.Settle(ctx, chat, id)
	}
}
