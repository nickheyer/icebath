package gateway

import (
	"context"
	"strconv"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
)

// Draft streams the in-progress reply as a Telegram message draft with a stop button.
// Business-account chats and channel direct-message topics fall back to typing indicators without failing.
func (b *bot) Draft(ctx context.Context, place gateway.Chat, text string) error {
	if marked(place.Thread) {
		b.Typing(ctx, place)
		return nil
	}
	params := map[string]any{"chat_id": b.target(place.ID), "draft_id": draftOf(place), "text": text, "parse_mode": "HTML", "can_stop": true}
	if thread, err := strconv.ParseInt(place.Thread, 10, 64); err == nil && thread > 1 {
		params["message_thread_id"] = thread
	}
	err := b.call(ctx, "sendMessageDraft", params, nil)
	if unreadable(err) {
		delete(params, "parse_mode")
		params["text"] = bare(text)
		err = b.call(ctx, "sendMessageDraft", params, nil)
	}
	return err
}
