package gateway

import (
	"slices"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Most remembered status message IDs, most remembered edit fingerprints, and the longest ID and thread name a chat event carries.
const (
	statusKept = 2000
	editsKept  = 512
	idShown    = 128
	nameShown  = 256
)

// statusLike reports whether out is a status message rather than part of the conversation: a tool progress line or an out-of-band
// notice such as a command's output.
func statusLike(out gateway.Outgoing) bool {
	return out.Role == gateway.Progress || out.Role == gateway.Aside
}

// quieted remembers ids as status messages, in the catch-up ledger so the record survives a restart, and history read for context
// skips them.
func (b *bot) quieted(ids ...string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	book := b.kept()
	if book == nil {
		return
	}
	for _, id := range ids {
		if id != "" && !slices.Contains(book.Status, id) {
			book.Status = append(book.Status, id)
		}
	}
	if extra := len(book.Status) - statusKept; extra > 0 {
		book.Status = slices.Delete(book.Status, 0, extra)
	}
	b.touched()
}

// spoke forgets id as a status message once an edit turns it into part of the conversation.
func (b *bot) spoke(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	book := b.kept()
	if book == nil {
		return
	}
	if at := slices.Index(book.Status, id); at >= 0 {
		book.Status = slices.Delete(book.Status, at, at+1)
		b.touched()
	}
}

// noise returns the remembered status message IDs as a set.
func (b *bot) noise() map[string]bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]bool{}
	if book := b.kept(); book != nil {
		for _, id := range book.Status {
			out[id] = true
		}
	}
	return out
}

// fingerprint identifies what an edit would show: its text and its components.
func fingerprint(out gateway.Outgoing) string {
	var shown strings.Builder
	shown.WriteString(out.Text)
	for _, row := range out.Buttons {
		for _, button := range row {
			shown.WriteString("\x00" + button.Label + "\x01" + button.Data + "\x01" + button.URL + "\x01" + button.Style)
		}
	}
	for _, choice := range out.List {
		shown.WriteString("\x02" + choice.Label + "\x01" + choice.Data)
	}
	return shown.String()
}

// unchanged reports whether message id already shows out, so a repeated edit (a streamed preview that overflowed and was cut to the
// same text) costs no API call.
func (b *bot) unchanged(id string, out gateway.Outgoing) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	last, ok := b.shown.get(id)
	return ok && last == fingerprint(out)
}

// showing records what message id shows after a successful send or edit.
func (b *bot) showing(id string, out gateway.Outgoing) {
	b.mu.Lock()
	b.shown.put(id, fingerprint(out), editsKept)
	b.mu.Unlock()
}

// threadEvent runs the chat event hooks for a thread created or renamed in a server, with the thread's owner as the actor, since
// Discord's event names nobody else. The payload carries thread_id and parent_chat_id beside the event's own fields.
func (b *bot) threadEvent(name string, thread *discordgo.Channel, fields map[string]any) {
	if thread == nil || thread.OwnerID == "" || thread.OwnerID == b.self() {
		return
	}
	place := gateway.Chat{ID: thread.ParentID, Thread: thread.ID, Kind: gateway.Channel, Topic: thread.Name, Scope: thread.GuildID}
	if parent, err := b.channel(thread.ParentID); err == nil {
		place.Title = "#" + parent.Name
	}
	who := gateway.Person{ID: thread.OwnerID}
	if member, err := b.session.State.Member(thread.GuildID, thread.OwnerID); err == nil && member.User != nil {
		who = b.person(member.User, member, false, false)
		who.Roles = b.roleNames(thread.GuildID, who.Roles)
	}
	fields["thread_id"], fields["parent_chat_id"] = strs.Head(thread.ID, idShown), strs.Head(thread.ParentID, idShown)
	b.link.Event(place, who, name, fields)
}

// threadCreated reports a newly created thread to the chat event hooks.
func (b *bot) threadCreated(t *discordgo.ThreadCreate) {
	if t == nil || t.Channel == nil || !t.NewlyCreated {
		return
	}
	b.threadEvent("thread_created", t.Channel, map[string]any{"name": strs.Head(t.Name, nameShown),
		"owner_id": strs.Head(t.OwnerID, idShown)})
}

// threadUpdated reports a thread rename to the chat event hooks; other thread changes are not events.
func (b *bot) threadUpdated(t *discordgo.ThreadUpdate) {
	if t == nil || t.Channel == nil || t.BeforeUpdate == nil || t.BeforeUpdate.Name == t.Name || t.Name == "" {
		return
	}
	b.threadEvent("thread_renamed", t.Channel, map[string]any{"old_name": strs.Head(t.BeforeUpdate.Name, nameShown),
		"new_name": strs.Head(t.Name, nameShown)})
}
