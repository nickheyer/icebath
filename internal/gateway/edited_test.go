package gateway

import (
	"strings"
	"testing"
)

func TestMessagesPeopleChange(t *testing.T) {
	g, link, _, _, _ := routed(t)
	direct := Chat{ID: "u1", Kind: Direct}
	first := wrote(direct, "u1", "what is two and two")
	session := talk(t, g, link, first)
	// What a session was sent stays as it was read, which the chat remembers longer than the connection does
	again := first
	again.Text, again.Edited = "what is two and three", true
	if g.reworded(g.ctx, link, again) {
		t.Fatal("a message the session was sent is read again once it was changed")
	}
	link.mu.Lock()
	link.taken = nil
	link.mu.Unlock()
	if g.reworded(g.ctx, link, again) {
		t.Fatal("the chat forgot what its session was sent with the connection")
	}
	g.receive(link, again)
	if got := typed(t, g, session); len(got) != 1 || got[0] != "what is two and two" {
		t.Fatalf("after the message was changed the session holds %q", got)
	}
	// One no session read is read as it stands now, and one that says nothing of which message it is changes nothing
	unread := wrote(direct, "u1", "a message from before the bot was there")
	unread.Edited = true
	if !g.reworded(g.ctx, link, unread) {
		t.Error("a changed message no session read is left out")
	}
	if g.reworded(g.ctx, link, Message{Chat: direct, Text: "which one", Edited: true}) {
		t.Error("a change of no message in particular is read as a message")
	}
	// A message taken back and written again is a new one
	g.receive(link, Message{ID: first.ID, Chat: direct, From: first.From, Withdrawn: true})
	if !g.reworded(g.ctx, link, again) {
		t.Error("a message that was taken back still counts as read")
	}

	// In a chat of several people the first wording of what nobody answered goes from what the chat keeps
	group := Chat{ID: "g1", Kind: Group}
	said := wrote(group, "u2", "lunch is at noon")
	g.overhear(g.ctx, link, said)
	fixed := said
	fixed.Text, fixed.Edited = "lunch is at one", true
	if !g.reworded(g.ctx, link, fixed) {
		t.Fatal("a changed message nobody answered is left out")
	}
	g.overhear(g.ctx, link, fixed)
	// And what a session of the chat was sent stays, even once the connection and the chat's own note of it are gone
	asked := wrote(group, "u3", "where is lunch")
	talk(t, g, link, asked)
	link.mu.Lock()
	link.taken = nil
	link.mu.Unlock()
	r := kept(t, g, link, asked)
	r.mu.Lock()
	r.Taken = nil
	r.mu.Unlock()
	reworded := asked
	reworded.Text, reworded.Edited = "when is lunch", true
	if g.reworded(g.ctx, link, reworded) {
		t.Error("a message a session of the chat was sent is read again once it was changed")
	}
	p := g.place(g.ctx, link, group)
	p.mu.Lock()
	defer p.mu.Unlock()
	var texts []string
	for _, left := range p.Remarks {
		texts = append(texts, left.Text)
	}
	all := strings.Join(texts, "|")
	if strings.Contains(all, "noon") || !strings.Contains(all, "lunch is at one") || !strings.Contains(all, "where is lunch") {
		t.Errorf("the chat keeps %q", texts)
	}
}
