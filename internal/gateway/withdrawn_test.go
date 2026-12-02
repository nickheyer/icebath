package gateway

import (
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// What the person's messages of a session say now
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
	// The message counts as seen, as one the app handed in does
	link.mu.Lock()
	link.seen = append(link.seen, direct.ID+"\x00"+secret.ID)
	link.mu.Unlock()
	g.receive(link, Message{ID: secret.ID, Chat: direct, From: secret.From, Withdrawn: true})
	if got := typed(t, g, session); len(got) != 2 || got[0] != "[taken back]" || got[1] != "what a day" {
		t.Fatalf("after the message was taken back the session holds %q", got)
	}
	// A message taken back that no session holds changes nothing, and the same message written again is a new one
	g.receive(link, Message{ID: "never written", Chat: direct, From: secret.From, Withdrawn: true})
	if got := typed(t, g, session); len(got) != 2 || got[1] != "what a day" {
		t.Fatalf("a message nobody wrote took something back: %q", got)
	}
	link.mu.Lock()
	seen := strings.Join(link.seen, "|")
	link.mu.Unlock()
	if strings.Contains(seen, secret.ID) {
		t.Errorf("the message taken back still counts as seen: %q", seen)
	}

	// In a chat of several people the message goes from what the chat keeps for its other sessions, and a session that was shown it
	// beside a message of its own reads that it was taken back
	group := Chat{ID: "g1", Kind: Group}
	said := wrote(group, "u2", "lunch is at the usual place")
	g.overhear(g.ctx, link, said)
	asked := wrote(group, "u3", "where is lunch")
	other := talk(t, g, link, asked)
	g.catchUp(g.ctx, link, kept(t, g, link, asked))
	if got := agent.heard(); !strings.Contains(got, "[Person u2] lunch is at the usual place") {
		t.Fatalf("the session was not shown what was said: %q", got)
	}
	g.receive(link, Message{ID: said.ID, Chat: group, From: said.From, Withdrawn: true})
	got := typed(t, g, other)
	if len(got) != 1 || strings.Contains(got[0], "usual place") || !strings.Contains(got[0], "[Person u2] "+tookBack) ||
		!strings.Contains(got[0], "[Person u3] where is lunch") {
		t.Fatalf("after the message was taken back the other session holds %q", got)
	}
	p := g.place(g.ctx, link, group)
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, left := range p.Remarks {
		// What the bot itself wrote stands, in the chat as in what is kept of it
		if !left.Own && strings.Contains(left.Text, "usual place") {
			t.Errorf("the chat still keeps the message taken back: %+v", left)
		}
	}
}
