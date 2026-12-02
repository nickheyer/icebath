package gateway

import (
	"context"
	"strconv"

	"github.com/nickheyer/icebath/v2/internal/gateway"
)

// Shows the person the reply being written as a draft of the chat, with a button that stops the reply: Telegram shows a draft for half a
// minute after it was last sent, changes it smoothly as long as it carries the same number, and takes it away as the reply is posted or
// the button is pressed. Only the bot's own chats of one person have drafts: a chat of a business account, and a person's topic of the
// direct messages of a channel, show the bot typing instead, which the host is not told failed, as that would end the drafts of every
// chat. A Telegram that takes no draft fails the call, and the host has the reply grow in a message instead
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
