package gateway

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// A connection with buttons whose presses wait for an answer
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
	// A pressed answer goes to the agent, and the prompt says what was answered and by whom in place of its buttons
	if err := g.converse(g.ctx, f.link, press("ap:a1:once"), true, nil); err != nil {
		t.Fatal(err)
	}
	if len(answers.approved) != 1 || !strings.HasSuffix(answers.approved[0], " a1 once") {
		t.Fatalf("approved %q", answers.approved)
	}
	if last := conn.did[len(conn.did)-1]; !strings.HasPrefix(last, "edit p1 ") || !strings.HasSuffix(last, "✅ Allow once, answered by Ann.") {
		t.Fatalf("the prompt became %q", last)
	}
	// The agent telling that only the other still waits changes nothing more, and a second press on the answered one says so
	g.heard(g.ctx, f, Event{Prompted: true, Approvals: waiting[1:]})
	did := len(conn.did)
	if err := g.converse(g.ctx, f.link, press("ap:a1:deny"), true, nil); err != nil {
		t.Fatal(err)
	}
	if len(conn.did) != did || len(answers.approved) != 1 || !strings.Contains(conn.acks[len(conn.acks)-1], "is not waiting for an answer here") {
		t.Fatalf("a second press: did %q, acks %q", conn.did[did:], conn.acks)
	}
	// An answer the agent refuses leaves the prompt open, and one answered elsewhere closes as the agent stops telling of it
	answers.refuse = errors.New("the command changed since")
	if err := g.converse(g.ctx, f.link, press("ap:a2:deny"), true, nil); err != nil {
		t.Fatal(err)
	}
	if len(conn.did) != did || conn.acks[len(conn.acks)-1] != "The command changed since." {
		t.Fatalf("a refused answer: did %q, acks %q", conn.did[did:], conn.acks)
	}
	answers.refuse = nil
	// A bare word answers the prompt that waits, and is an ordinary message when none does or the prompt takes no such answer
	g.heard(g.ctx, f, Event{Prompted: true, Approvals: append(waiting[1:], Approval{ID: "a3", Command: "make deploy", Choices: choices[:2]})})
	if err := g.converse(g.ctx, f.link, wrote(f.route.Chat, "u1", " No "), true, nil); err != nil {
		t.Fatal(err)
	}
	if got := answers.approved[len(answers.approved)-1]; !strings.HasSuffix(got, " a2 deny") {
		t.Fatalf("a spoken no answered %q", answers.approved)
	}
	if last := conn.did[len(conn.did)-1]; !strings.HasPrefix(last, "edit p2 ") || !strings.HasSuffix(last, "❌ Deny, answered by Person u1.") {
		t.Fatalf("the prompt became %q", last)
	}
	sent := len(answers.sent)
	if err := g.converse(g.ctx, f.link, wrote(f.route.Chat, "u1", "no"), true, nil); err != nil {
		t.Fatal(err)
	}
	if len(answers.sent) != sent+1 || len(answers.approved) != 2 {
		t.Fatalf("a no with no prompt that takes it: sent %q, approved %q", answers.sent[sent:], answers.approved)
	}
	g.heard(g.ctx, f, Event{Prompted: true})
	if last := conn.did[len(conn.did)-1]; !strings.HasPrefix(last, "edit p3 ") || !strings.Contains(last, "No longer waiting") {
		t.Fatalf("a prompt answered elsewhere became %q", last)
	}
	if want := []string{"", "That prompt is not waiting for an answer here. It was already answered, or someone else must answer it.",
		"The command changed since."}; !slices.Equal(conn.acks, want) {
		t.Fatalf("acks %q", conn.acks)
	}
}
