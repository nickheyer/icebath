package gateway

import (
	"context"
	"slices"
)

// Replacement text shown in place of a retracted chat message.
const tookBack = "[message withdrawn]"

// withdrawn handles a message deleted or retracted by its sender in the chat. It removes stored remarks for sessions
// that have not yet received it and calls Agent.Retract on each matching route so sessions drop or replace the message.
func (g *Gateway) withdrawn(ctx context.Context, link *Link, message Message) {
	if message.ID == "" {
		return
	}
	// Emit the message_deleted gateway event hook if the sender is authorized, in the profile the chat is routed to.
	if link.Lets(message.Chat, message.From) {
		g.event(ctx, g.routed(link, message), "message_deleted", map[string]any{"chat_id": message.Chat.ID, "thread_id": message.Chat.Thread,
			"message_id": message.ID, "user_id": message.From.ID})
	}
	// Clear deduplication state so a re-sent message with the same ID is processed.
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
				Msg("Could not retract deleted message from session")
		}
	}
}
