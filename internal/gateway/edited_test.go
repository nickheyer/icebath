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
	// Messages already sent to a session ignore later edits even after link.taken is cleared.
	again := first
	again.Text, again.Edited = "what is two and three", true
	if g.reworded(g.ctx, link, again) {
		t.Fatal("reworded returned true for message already forwarded to session")
	}
	link.mu.Lock()
	link.taken = nil
	link.mu.Unlock()
	if g.reworded(g.ctx, link, again) {
		t.Fatal("reworded returned true after clearing link.taken")
	}
	g.receive(link, again)
	if got := typed(t, g, session); len(got) != 1 || got[0] != "what is two and two" {
		t.Fatalf("session text after edit = %q, want original text", got)
	}
	// Unread edits are accepted; edits without a message ID are ignored.
	unread := wrote(direct, "u1", "a message from before the bot was there")
	unread.Edited = true
	if !g.reworded(g.ctx, link, unread) {
		t.Error("reworded returned false for unread edited message")
	}
	if g.reworded(g.ctx, link, Message{Chat: direct, Text: "which one", Edited: true}) {
		t.Error("reworded returned true for edited message without an ID")
	}
	// Withdrawing a message clears its processed state so a new edit can be processed.
	g.receive(link, Message{ID: first.ID, Chat: direct, From: first.From, Withdrawn: true})
	if !g.reworded(g.ctx, link, again) {
		t.Error("reworded returned false for message edited after withdrawal")
	}

	// In group chats, editing an overheard message replaces its stored remark.
	group := Chat{ID: "g1", Kind: Group}
	said := wrote(group, "u2", "lunch is at noon")
	g.overhear(g.ctx, link, said)
	fixed := said
	fixed.Text, fixed.Edited = "lunch is at one", true
	if !g.reworded(g.ctx, link, fixed) {
		t.Fatal("reworded returned false for edited overheard group message")
	}
	g.overhear(g.ctx, link, fixed)
	// Messages forwarded to a group chat session stay preserved across edits even if route.Taken is cleared.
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
		t.Error("reworded returned true for group message already forwarded to session")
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
		t.Errorf("unexpected group remarks: %q", texts)
	}
}
