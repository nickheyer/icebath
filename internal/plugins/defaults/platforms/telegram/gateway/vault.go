package gateway

import (
	"context"
	"errors"
	"fmt"
	"html"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// One-time code cards: the hint is cut at codeHint characters, the reply field placeholder at Telegram's 64, and ended cards whose late
// replies are still swallowed are capped at retiredMost.
const (
	codeHint    = 300
	placeholder = 64
	retiredMost = 512
)

// Copy of the one-time code card.
const (
	codeTitle     = "🔐 Verification code for %s"
	codeBody      = "Reply to this message with the code. icebath deletes your reply right away and enters the code into the page; the model never sees it."
	codeLabel     = "One-time code"
	codeSubmitted = "✓ Code submitted"
	codeEnded     = "This code request has ended; nothing was entered."
	codeUndeleted = "Couldn't delete your reply here. Please delete it yourself."
)

// codeCard is a live one-time code card: who may answer it, where it was posted, its HTML text, and what takes the code.
type codeCard struct {
	submit  func(code string) bool
	user    int64
	place   gateway.Chat
	message int64
	text    string
	expires time.Time
}

// codes holds the live one-time code cards keyed by chat and card message, and the authors of ended cards whose late replies are still
// codes and must never become chat text.
type codes struct {
	mu       sync.Mutex
	live     map[string]*codeCard
	retired  map[string]int64
	retiring []string
}

// codeKey identifies a card by chat and message.
func codeKey(chat string, message int64) string {
	return chat + "\x00" + strconv.FormatInt(message, 10)
}

// CodeCard posts the browser vault's one-time code card for ask in chat and thread, a ForceReply prompt aimed at author, and returns once
// it is shown. The code from author's next reply goes to ask.Submit after that reply is deleted: Telegram has no private form a bot can
// open, so the code arrives as a normal message, which is taken off the inbound path before batching or the agent see it and is never
// posted, echoed or logged. The card ends when ctx ends, the deadline passes, or the code is submitted.
func (b *bot) CodeCard(ctx context.Context, chat, thread, author string, ask browser.CodeAsk) error {
	user, err := strconv.ParseInt(author, 10, 64)
	if err != nil || user <= 0 {
		return gateway.Refuse(errors.New("A one-time code can only be asked of a Telegram user."))
	}
	place := gateway.Chat{ID: chat, Thread: thread, Kind: gateway.Direct}
	text := "<b>" + html.EscapeString(fmt.Sprintf(codeTitle, ask.Site)) + "</b>\n" + html.EscapeString(codeBody)
	if hint := strings.TrimSpace(ask.Hint); hint != "" {
		text += "\n" + html.EscapeString(strs.Head(hint, codeHint))
	}
	if strings.HasPrefix(chat, "-") {
		// In a group, a selective ForceReply opens the reply field only for users the card mentions.
		place.Kind = gateway.Group
		text = `<a href="tg://user?id=` + author + `">` + "\u2063</a>" + text
	}
	params := map[string]any{"chat_id": b.target(place.ID), "text": text, "parse_mode": "HTML",
		"reply_markup": map[string]any{"force_reply": true, "selective": true, "input_field_placeholder": strs.Head(codeLabel, placeholder)}}
	within(params, place.Thread)
	var m message
	if err := b.paced(ctx, place.ID, func() error { return b.call(ctx, "sendMessage", params, &m) }); err != nil {
		return settled(err)
	}
	card := &codeCard{submit: ask.Submit, user: user, place: place, message: m.ID, text: text, expires: ask.Deadline}
	key := codeKey(place.ID, m.ID)
	b.codes.mu.Lock()
	if b.codes.live == nil {
		b.codes.live = map[string]*codeCard{}
	}
	b.codes.live[key] = card
	b.codes.mu.Unlock()
	go b.retireCode(ctx, key, ask.Deadline)
	return nil
}

// retireCode ends the card under key once the request settles, its deadline passes, or the connection closes.
func (b *bot) retireCode(ctx context.Context, key string, deadline time.Time) {
	timer := time.NewTimer(max(time.Until(deadline), 0))
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	case <-b.link.Context().Done():
	}
	if ended := b.codes.pop(key); ended != nil {
		b.markCode(ended, false)
	}
}

// pop ends the live card under key, remembering its author so a late reply to it is still swallowed.
func (c *codes) pop(key string) *codeCard {
	c.mu.Lock()
	defer c.mu.Unlock()
	card := c.live[key]
	if card == nil {
		return nil
	}
	delete(c.live, key)
	if c.retired == nil {
		c.retired = map[string]int64{}
	}
	if _, seen := c.retired[key]; !seen {
		c.retiring = append(c.retiring, key)
	}
	c.retired[key] = card.user
	for len(c.retiring) > retiredMost {
		delete(c.retired, c.retiring[0])
		c.retiring = c.retiring[1:]
	}
	return card
}

// match finds the live card an inbound text answers, and whether it answers an ended card instead. Only a card's author can answer it:
// a reply aimed at a known card counts only from that author, and any other private-chat text from the author answers their newest live
// card.
func (c *codes) match(m *message) (string, bool) {
	if m.From == nil {
		return "", false
	}
	chat, now := strconv.FormatInt(m.Chat.ID, 10), time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if m.Reply != nil {
		key := codeKey(chat, m.Reply.ID)
		if card := c.live[key]; card != nil && card.user == m.From.ID {
			if now.Before(card.expires) {
				return key, false
			}
			return "", true
		}
		if author, ended := c.retired[key]; ended && author == m.From.ID {
			return "", true
		}
	}
	if m.Chat.Type != "private" {
		return "", false
	}
	newest, found := "", time.Time{}
	for key, card := range c.live {
		if card.place.ID == chat && card.user == m.From.ID && now.Before(card.expires) && card.expires.After(found) {
			newest, found = key, card.expires
		}
	}
	return newest, false
}

// consume takes a reply to a one-time code card off the inbound path: the reply is deleted, its code goes to the card's request, the card
// shows the outcome, and the author is told when the reply could not be deleted or the request already ended.
func (c *codes) consume(b *bot, m *message) bool {
	if m.Text == "" {
		return false
	}
	key, toEnded := c.match(m)
	var card *codeCard
	if key != "" {
		card = c.pop(key)
	}
	if card == nil && !toEnded {
		return false
	}
	code := strings.TrimSpace(m.Text)
	accepted := card != nil && code != "" && card.submit(code)
	replied, place, anchor := m.place(), m.place(), int64(0)
	switch {
	case card != nil:
		place, anchor = card.place, card.message
	case m.Reply != nil:
		anchor = m.Reply.ID
	}
	// The reply is deleted and the card updated beside the update loop, which must not stall behind a flood wait on them.
	go func() {
		deleted := b.Delete(b.link.Context(), replied, strconv.FormatInt(m.ID, 10)) == nil
		if card != nil {
			b.markCode(card, accepted)
		}
		if !deleted {
			b.codeNotice(place, anchor, codeUndeleted)
		}
		if !accepted {
			b.codeNotice(place, anchor, codeEnded)
		}
	}()
	return true
}

// markCode adds the outcome line to an ended card.
func (b *bot) markCode(card *codeCard, submitted bool) {
	notice := codeEnded
	if submitted {
		notice = codeSubmitted
	}
	params := map[string]any{"chat_id": b.target(card.place.ID), "message_id": card.message, "text": card.text + "\n\n" + html.EscapeString(notice),
		"parse_mode": "HTML"}
	if err := b.call(b.link.Context(), "editMessageText", params, nil); err != nil {
		b.link.Log().Debug().Err(err).Msg("Failed to mark the one-time code card")
	}
}

// codeNotice replies to a code card with a notice for its author.
func (b *bot) codeNotice(place gateway.Chat, anchor int64, text string) {
	if _, err := b.Send(b.link.Context(), place, gateway.Outgoing{Text: html.EscapeString(text), Reply: strconv.FormatInt(anchor, 10)}); err != nil {
		b.link.Log().Debug().Err(err).Msg("Failed to post a one-time code notice")
	}
}
