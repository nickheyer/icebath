package server_test

import (
	"context"
	"os"
	"strings"
	"testing"

	agentslash "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/slash"
	runs "github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// scheduledRefusal is the prefix returned when a scheduled or relayed command tries to lower a protection of the session.
const scheduledRefusal = "A scheduled run or a relayed message cannot lower this session's protections."

// TestScheduledCommandsCannotLowerAProtection verifies that a /yolo a chat sender scheduled is refused and leaves approvals on, that a
// profile switch they scheduled is refused and leaves the session where it was, and that the same /yolo the local user scheduled
// turns approvals off.
func TestScheduledCommandsCannotLowerAProtection(t *testing.T) {
	commands := slash.New()
	agent, cfg, store, _, id := chattingWith(t, commands)
	agentslash.Register(&commands.Registry, agent, nil)
	// The sender's chat fronts the session and lets them run every command, so only the guard stands between them and the protection.
	host := runs.New(cfg, nil, &sessions.Registry{}, nil)
	t.Cleanup(func() { host.Close() })
	host.Register(fronting{allowance: runs.Allowance{Platform: "chatapp-a"}})
	driver := driving(agent, host)
	ctx := context.Background()
	chats := agent.Chats()
	sender := tools.Author{ID: "user-a", Name: "User A"}
	reply, err := driver.Drive(ctx, &runs.Run{Request: runs.Request{Profile: "default", Session: id, Text: "/yolo", Author: sender}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reply.Text, scheduledRefusal) {
		t.Fatalf("a /yolo a chat sender scheduled answered %q, want the scheduled-run refusal", reply.Text)
	}
	if !chats.Loosens(ctx, id, "/yolo") {
		t.Fatal("a /yolo a chat sender scheduled turned approvals off")
	}
	if err := os.MkdirAll(cfg.ProfileDir("work"), 0o700); err != nil {
		t.Fatal(err)
	}
	reply, err = driver.Drive(ctx, &runs.Run{Request: runs.Request{Profile: "default", Session: id, Text: "/profile work", Author: sender}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reply.Text, scheduledRefusal) {
		t.Fatalf("a profile switch a chat sender scheduled answered %q, want the scheduled-run refusal", reply.Text)
	}
	if session, err := store.Get(ctx, id); err != nil || session.GetProfile() != "default" {
		t.Fatalf("session after a refused scheduled profile switch = %v, %v; want it kept on default", session.GetProfile(), err)
	}
	if _, err := driver.Drive(ctx, &runs.Run{Request: runs.Request{Profile: "default", Session: id, Text: "/yolo"}}); err != nil {
		t.Fatal(err)
	}
	if chats.Loosens(ctx, id, "/yolo") {
		t.Fatal("a /yolo the local user scheduled left approvals on")
	}
}
