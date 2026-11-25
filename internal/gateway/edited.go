package gateway

import (
	"context"
	"slices"
)

// How many of the messages a chat's session was last sent are kept by their ids
const takenKept = 64

// Notes that a message was answered or sent to a session, so its writer changing it later changes nothing: on the connection, and
// with the chat when it went to the chat's session, where it outlasts the connection
func (g *Gateway) reached(link *Link, r *route, chat Chat, id string) {
	if id == "" {
		return
	}
	key := chat.ID + "\x00" + id
	link.mu.Lock()
	if !slices.Contains(link.taken, key) {
		if link.taken = append(link.taken, key); len(link.taken) > seenKept {
			link.taken = link.taken[len(link.taken)-seenKept:]
		}
	}
	link.mu.Unlock()
	if r == nil {
		return
	}
	r.mu.Lock()
	if !slices.Contains(r.Taken, id) {
		if r.Taken = append(r.Taken, id); len(r.Taken) > takenKept {
			r.Taken = r.Taken[len(r.Taken)-takenKept:]
		}
	}
	r.mu.Unlock()
}

// Whether a message its writer changed is read as it stands now. One that was answered or sent to a session stays as it was read:
// the agent has taken it up, and a second wording is no second question. One no session read, such as one that did not name the bot
// until it was changed, is read as any message is, and what the chat kept of its first wording goes
func (g *Gateway) reworded(ctx context.Context, link *Link, message Message) bool {
	if message.ID == "" {
		return false
	}
	link.mu.Lock()
	taken := slices.Contains(link.taken, message.Chat.ID+"\x00"+message.ID)
	link.mu.Unlock()
	if taken {
		return false
	}
	for _, r := range g.known(link) {
		r.mu.Lock()
		taken = r.Chat.ID == message.Chat.ID && slices.Contains(r.Taken, message.ID)
		r.mu.Unlock()
		if taken {
			return false
		}
	}
	if !shared(message.Chat) {
		return true
	}
	p := g.place(ctx, link, message.Chat)
	p.mu.Lock()
	before := len(p.Remarks)
	heard := false
	p.Remarks = slices.DeleteFunc(p.Remarks, func(said remark) bool {
		if said.Own || !slices.Contains(said.IDs, message.ID) {
			return false
		}
		// A session was sent it, which the chat remembers longer than the connection does
		if said.Route != "" {
			heard = true
			return false
		}
		return true
	})
	dropped := len(p.Remarks) != before
	p.mu.Unlock()
	if dropped {
		g.keepPlace(ctx, link, p)
	}
	return !heard
}
