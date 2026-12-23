package gateway

import (
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// typed returns user message texts from session's display transcript.
func typed(t *testing.T, g *Gateway, session string) []string {
	t.Helper()
	store, err := g.store(g.config)
	if err != nil {
		t.Fatal(err)
	}
	messages, err := store.Messages(g.ctx, session, sessions.Display)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range messages {
		if m.GetRole() == sessionsv1.Role_ROLE_USER {
			out = append(out, m.GetText())
		}
	}
	return out
}

func TestMessagesPeopleTakeBack(t *testing.T) {
	g, link, agent, _, _ := routed(t)
	direct := Chat{ID: "u1", Kind: Direct}
	secret := wrote(direct, "u1", "my password is hunter2")
	session := talk(t, g, link, secret)
	talk(t, g, link, wrote(direct, "u1", "what a day"))
	// Seed deduplication state as if the message arrived through the link normally.
	link.mu.Lock()
	link.seen = append(link.seen, direct.ID+"\x00"+secret.ID)
	link.mu.Unlock()
	g.receive(link, Message{ID: secret.ID, Chat: direct, From: secret.From, Withdrawn: true})
	if got := typed(t, g, session); len(got) != 2 || got[0] != "[taken back]" || got[1] != "what a day" {
		t.Fatalf("after retraction session messages = %q", got)
	}
	// Unknown retracted message IDs are no-ops; retracted IDs are cleared from seen tracking.
	g.receive(link, Message{ID: "never written", Chat: direct, From: secret.From, Withdrawn: true})
	if got := typed(t, g, session); len(got) != 2 || got[1] != "what a day" {
		t.Fatalf("unknown retraction altered messages: %q", got)
	}
	link.mu.Lock()
	seen := strings.Join(link.seen, "|")
	link.mu.Unlock()
	if strings.Contains(seen, secret.ID) {
		t.Errorf("retracted message ID remained in seen list: %q", seen)
	}

	// Group retractions remove pending context remarks and replace delivered context lines with tookBack.
	group := Chat{ID: "g1", Kind: Group}
	said := wrote(group, "u2", "lunch is at the usual place")
	g.overhear(g.ctx, link, said)
	asked := wrote(group, "u3", "where is lunch")
	other := talk(t, g, link, asked)
	g.catchUp(g.ctx, link, kept(t, g, link, asked))
	if got := agent.heard(); !strings.Contains(got, "[Person u2] lunch is at the usual place") {
		t.Fatalf("context missing overheard message: %q", got)
	}
	g.receive(link, Message{ID: said.ID, Chat: group, From: said.From, Withdrawn: true})
	got := typed(t, g, other)
	if len(got) != 1 || strings.Contains(got[0], "usual place") || !strings.Contains(got[0], "[Person u2] "+tookBack) ||
		!strings.Contains(got[0], "[Person u3] where is lunch") {
		t.Fatalf("after group retraction session messages = %q", got)
	}
	p := g.place(g.ctx, link, group)
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, left := range p.Remarks {
		// Bot replies remain in chat context.
		if !left.Own && strings.Contains(left.Text, "usual place") {
			t.Errorf("retracted user remark remained in context: %+v", left)
		}
	}
}
