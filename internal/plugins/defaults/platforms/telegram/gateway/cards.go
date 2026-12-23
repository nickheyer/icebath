package gateway

import (
	"strconv"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
)

// cardsMost caps the buttons indexed across live cards; the oldest are evicted first.
const cardsMost = 512

// card is one button of a posted card: its chat, callback data, message, routing place, and the card's plain text.
type card struct {
	chat, data string
	message    int64
	place      gateway.Chat
	text       string
}

// cards indexes the callback buttons of posted cards. A press is accepted only from a message that carries its button, so a callback
// that arrives on another message cannot answer a prompt; and a press Telegram delivers without its message (private chats with topics)
// gets back the only live card in the presser's private chat that carries its button.
type cards struct {
	mu   sync.Mutex
	kept []card
}

// remember indexes the callback data of buttons as living on message in place, replacing whatever that message carried before.
func (c *cards) remember(place gateway.Chat, message int64, data []string, text string) {
	if message == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.drop(place.ID, message)
	for _, each := range data {
		c.kept = append(c.kept, card{chat: place.ID, data: each, message: message, place: place, text: text})
	}
	if over := len(c.kept) - cardsMost; over > 0 {
		c.kept = append(c.kept[:0:0], c.kept[over:]...)
	}
}

// forget drops every button indexed on message, whose keyboard was removed or replaced.
func (c *cards) forget(chat string, message int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.drop(chat, message)
}

// drop removes the buttons of message in chat. Caller must hold c.mu.
func (c *cards) drop(chat string, message int64) {
	kept := c.kept[:0]
	for _, each := range c.kept {
		if each.chat != chat || each.message != message {
			kept = append(kept, each)
		}
	}
	c.kept = kept
}

// bound reports whether a press of data on message in chat may proceed: the message carries the button, or the index knows no card in
// chat with that button (it predates a restart or was evicted).
func (c *cards) bound(chat, data string, message int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	known := false
	for _, each := range c.kept {
		if each.chat != chat || each.data != data {
			continue
		}
		if each.message == message {
			return true
		}
		known = true
	}
	return !known
}

// restore returns the card for a message-less press of data by user, when user's private chat holds exactly one live card with that
// button. Group chats are never searched: their IDs are negative, and the lookup key is the presser's own ID.
func (c *cards) restore(user int64, data string) (card, bool) {
	if user <= 0 {
		return card{}, false
	}
	chat := strconv.FormatInt(user, 10)
	c.mu.Lock()
	defer c.mu.Unlock()
	var found []card
	for _, each := range c.kept {
		if each.chat == chat && each.data == data {
			found = append(found, each)
		}
	}
	if len(found) != 1 {
		return card{}, false
	}
	return found[0], true
}

// buttonData returns the callback data Telegram receives for the buttons of rows.
func (b *bot) buttonData(rows [][]gateway.Button) []string {
	var out []string
	for _, row := range rows {
		for _, button := range row {
			if button.URL == "" {
				out = append(out, b.carry(button.Data))
			}
		}
	}
	return out
}
