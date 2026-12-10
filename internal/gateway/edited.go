package gateway

import (
	"context"
	"slices"
)

// takenKept is the maximum number of processed message IDs retained per route.
const takenKept = 64

// reached records a processed message ID on link and r so subsequent edits are ignored.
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

// reworded reports whether an edited message should be processed as new and removes unforwarded edits from group context.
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
		// Preserve messages already forwarded to a session; route persists longer than link.taken.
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
