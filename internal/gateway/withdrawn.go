package gateway

import (
	"context"
	"slices"
)

// What a session reads in the place of a line it was shown of a message its writer took back since
const tookBack = "[took this message back]"

// Lets go of a message its writer took back in the chat. What the chat keeps of it for the sessions that did not hear it goes, and every
// session of the chat is told to take it back: the one that was sent it never reads it or no longer has what it said, and the ones that
// were shown it beside a message of their own read in its place that it was taken back
func (g *Gateway) withdrawn(ctx context.Context, link *Link, message Message) {
	if message.ID == "" {
		return
	}
	// A message taken back is told to the hooks of the events of chat apps, from someone the profile lets in there
	if link.Lets(message.Chat, message.From) {
		g.event(ctx, link, "message_deleted", map[string]any{"chat_id": message.Chat.ID, "thread_id": message.Chat.Thread,
			"message_id": message.ID, "user_id": message.From.ID})
	}
	// The same message told again later is one the person wrote anew
	link.mu.Lock()
	link.seen = slices.DeleteFunc(link.seen, func(id string) bool { return id == message.Chat.ID+"\x00"+message.ID })
	link.taken = slices.DeleteFunc(link.taken, func(id string) bool { return id == message.Chat.ID+"\x00"+message.ID })
	link.mu.Unlock()
	reworded := map[string]string{}
	if shared(message.Chat) {
		p := g.place(ctx, link, message.Chat)
		p.mu.Lock()
		p.Remarks = slices.DeleteFunc(p.Remarks, func(said remark) bool {
			if said.Own || !slices.Contains(said.IDs, message.ID) {
				return false
			}
			gone := said
			gone.Text = tookBack
			reworded[said.line()] = gone.line()
			return true
		})
		p.mu.Unlock()
		if len(reworded) > 0 {
			g.keepPlace(ctx, link, p)
		}
	}
	agent, ok := g.agent()
	if !ok {
		return
	}
	for _, r := range g.known(link) {
		r.mu.Lock()
		there := r.Chat.ID == message.Chat.ID && (message.Chat.Thread == "" || r.Chat.Thread == message.Chat.Thread)
		session := r.Session
		if there {
			r.Taken = slices.DeleteFunc(r.Taken, func(id string) bool { return id == message.ID })
		}
		r.mu.Unlock()
		if !there || session == "" {
			continue
		}
		if err := agent.Retract(ctx, session, message.ID, reworded); err != nil {
			link.Log().Warn().Str("chat", message.Chat.ID).Err(err).
				Msg("A message that was taken back could not be taken out of its session")
		}
	}
}
