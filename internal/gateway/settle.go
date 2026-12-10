package gateway

import "context"

// settle notifies the platform that streamed reply messages are final.
func settle(ctx context.Context, conn Connection, chat Chat, ids []string) {
	settler, ok := conn.(Settler)
	if !ok {
		return
	}
	for _, id := range ids {
		settler.Settle(ctx, chat, id)
	}
}
