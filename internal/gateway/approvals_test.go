package gateway

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// panel is a mock connection that records acknowledgment text from button presses.
type panel struct {
	board
	acks []string
}

func (p *panel) Acknowledge(_ context.Context, _ Press, text string) error {
	p.acks = append(p.acks, text)
	return nil
}

func TestApprovalPromptsCloseWhereTheyStand(t *testing.T) {
	conn := &panel{}
	g, f, now := streamed(t, conn)
	f.link.Platform.Buttons = true
	agent, _ := g.agent()
	answers := agent.(*echo)
	choices := []Choice{{Value: "once", Label: "Allow once"}, {Value: "session", Label: "Allow in this session"}, {Value: "deny", Label: "Deny"}}
	waiting := []Approval{{ID: "a1", Command: "rm -rf build", Reason: "deletes files", Choices: choices, Deadline: now.Add(5 * time.Minute)},
		{ID: "a2", Command: "git push --force", Choices: choices}}
	g.heard(g.ctx, f, Event{Prompted: true, Approvals: waiting})
	if len(conn.did) != 2 || !strings.Contains(conn.did[0], "rm -rf build") || !strings.Contains(conn.did[0], "within 5 minutes") {
		t.Fatalf("prompted %q", conn.did)
	}
	press := func(data string) Message {
		return Message{Chat: f.route.Chat, From: Person{ID: "u1", Name: "Ann"}, Press: &Press{Data: data, Message: "p1"}}
	}
	// Pressing an approval button forwards the choice to the agent and replaces the buttons with the outcome.
	if err := g.converse(g.ctx, f.link, press("ap:a1:once"), true, nil); err != nil {
		t.Fatal(err)
	}
	if len(answers.approved) != 1 || !strings.HasSuffix(answers.approved[0], " a1 once") {
		t.Fatalf("approved %q", answers.approved)
	}
	if last := conn.did[len(conn.did)-1]; !strings.HasPrefix(last, "edit p1 ") || !strings.HasSuffix(last, "✅ Allow once, answered by Ann.") {
		t.Fatalf("unexpected prompt text: %q", last)
	}
	// Updating active approvals ignores the resolved prompt, and a second press reports it as no longer waiting.
	g.heard(g.ctx, f, Event{Prompted: true, Approvals: waiting[1:]})
	did := len(conn.did)
	if err := g.converse(g.ctx, f.link, press("ap:a1:deny"), true, nil); err != nil {
		t.Fatal(err)
	}
	if len(conn.did) != did || len(answers.approved) != 1 || !strings.Contains(conn.acks[len(conn.acks)-1], "is not waiting for an answer here") {
		t.Fatalf("second press result: did %q, acks %q", conn.did[did:], conn.acks)
	}
	// A rejected answer leaves the prompt open; resolving elsewhere closes it when the agent drops it.
	answers.refuse = errors.New("the command changed since")
	if err := g.converse(g.ctx, f.link, press("ap:a2:deny"), true, nil); err != nil {
		t.Fatal(err)
	}
	if len(conn.did) != did || conn.acks[len(conn.acks)-1] != "The command changed since." {
		t.Fatalf("rejected answer result: did %q, acks %q", conn.did[did:], conn.acks)
	}
	answers.refuse = nil
	// A bare keyword answers the pending prompt, or passes through as a normal message if no prompt accepts it.
	g.heard(g.ctx, f, Event{Prompted: true, Approvals: append(waiting[1:], Approval{ID: "a3", Command: "make deploy", Choices: choices[:2]})})
	if err := g.converse(g.ctx, f.link, wrote(f.route.Chat, "u1", " No "), true, nil); err != nil {
		t.Fatal(err)
	}
	if got := answers.approved[len(answers.approved)-1]; !strings.HasSuffix(got, " a2 deny") {
		t.Fatalf("spoken 'no' answered %q", answers.approved)
	}
	if last := conn.did[len(conn.did)-1]; !strings.HasPrefix(last, "edit p2 ") || !strings.HasSuffix(last, "❌ Deny, answered by Person u1.") {
		t.Fatalf("unexpected prompt text: %q", last)
	}
	sent := len(answers.sent)
	if err := g.converse(g.ctx, f.link, wrote(f.route.Chat, "u1", "no"), true, nil); err != nil {
		t.Fatal(err)
	}
	if len(answers.sent) != sent+1 || len(answers.approved) != 2 {
		t.Fatalf("unexpected result for 'no' without matching prompt: sent %q, approved %q", answers.sent[sent:], answers.approved)
	}
	g.heard(g.ctx, f, Event{Prompted: true})
	if last := conn.did[len(conn.did)-1]; !strings.HasPrefix(last, "edit p3 ") || !strings.Contains(last, "No longer waiting") {
		t.Fatalf("unexpected text for externally resolved prompt: %q", last)
	}
	if want := []string{"", "That prompt is not waiting for an answer here. It was already answered, or someone else must answer it.",
		"The command changed since."}; !slices.Equal(conn.acks, want) {
		t.Fatalf("acks %q", conn.acks)
	}
}
