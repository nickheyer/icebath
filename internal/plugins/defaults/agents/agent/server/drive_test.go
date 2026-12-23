package server_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	runs "github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

func TestRunsAreFollowedStepByStep(t *testing.T) {
	agent, _, store, wires, id := chatting(t)
	wire := &taped{}
	wires.Register(wire)
	driver := agent.Drives(nil)
	var mu sync.Mutex
	var wrote []string
	// Watchers receive persisted messages from the run's turn, including the run's own message.
	job := &runs.Run{Request: runs.Request{Profile: "default", Session: id, Text: "Describe the picture.", Instructions: "Answer in French.",
		Media: []*sessionsv1.Media{{MimeType: "image/png", Data: []byte("png")}}, Watch: func(step runs.Step) {
			if step.Message != nil {
				mu.Lock()
				wrote = append(wrote, step.Message.GetRole().String()+" "+step.Message.GetText())
				mu.Unlock()
			}
		}}}
	reply, err := driver.Drive(context.Background(), job)
	if err != nil || reply.Text != "ok" || reply.Session != id || reply.Failure != "" || reply.Stopped {
		t.Fatalf("Drive returned %+v, %v; want ok reply without error or stop", reply, err)
	}
	mu.Lock()
	heard := strings.Join(wrote, " | ")
	mu.Unlock()
	if !strings.Contains(heard, "ROLE_ASSISTANT ok") {
		t.Errorf("watcher received %q, want ROLE_ASSISTANT ok", heard)
	}
	// Per-run instructions apply only to the run's turn, and the stored user message preserves attached media.
	wire.mu.Lock()
	first := wire.asked[len(wire.asked)-1]
	wire.mu.Unlock()
	if !strings.Contains(first.system, "Answer in French.") {
		t.Fatalf("first turn system prompt = %+v, want Answer in French.", first)
	}
	kept, err := store.Messages(context.Background(), id, 0)
	if err != nil {
		t.Fatal(err)
	}
	carried := 0
	for _, message := range kept {
		if message.GetRole() == sessionsv1.Role_ROLE_USER && message.GetText() == "Describe the picture." {
			carried = len(message.GetMedia())
		}
	}
	if carried != 1 {
		t.Errorf("user message media count = %d, want 1", carried)
	}
	if _, err := driver.Drive(context.Background(), &runs.Run{Request: runs.Request{Profile: "default", Session: id, Text: "And again."}}); err != nil {
		t.Fatal(err)
	}
	wire.mu.Lock()
	next := wire.asked[len(wire.asked)-1]
	wire.mu.Unlock()
	if strings.Contains(next.system, "Answer in French.") {
		t.Errorf("per-run instructions leaked into next turn: %q", next.system)
	}
	// A session created by a run persists the run's instructions.
	made := &runs.Run{Request: runs.Request{Profile: "default", Source: "testapp", Text: "Hello.", Instructions: "Answer in verse."}}
	reply, err = driver.Drive(context.Background(), made)
	if err != nil || reply.Text != "ok" || reply.Session == "" || reply.Session == id {
		t.Fatalf("Drive with new session returned %+v, %v", reply, err)
	}
	wire.mu.Lock()
	own := wire.asked[len(wire.asked)-1]
	wire.mu.Unlock()
	if !strings.Contains(own.system, "Answer in verse.") {
		t.Errorf("new session system prompt = %q, want Answer in verse.", own.system)
	}
	if kept, err := store.Messages(context.Background(), reply.Session, 0); err != nil || len(kept) < 2 {
		t.Errorf("new session message count = %d, err = %v; want >= 2", len(kept), err)
	}
	// Effort and speed apply only to the current turn on existing sessions, persist on new sessions, and reject invalid values early.
	held := func(session string) map[string]any {
		t.Helper()
		kept, err := store.Get(context.Background(), session)
		if err != nil {
			t.Fatal(err)
		}
		if own := sessions.OverridesOf(kept); own != nil {
			return own.Values
		}
		return map[string]any{}
	}
	if _, err := driver.Drive(context.Background(), &runs.Run{Request: runs.Request{Profile: "default", Session: id, Text: "Quickly.", Effort: "high",
		Speed: "priority"}}); err != nil {
		t.Fatal(err)
	}
	if own := held(id); own[agentconfig.ServiceTier] != nil || own[agentconfig.ReasoningEffort] != nil {
		t.Errorf("per-run effort/speed persisted to existing session: %+v", own)
	}
	reply, err = driver.Drive(context.Background(), &runs.Run{Request: runs.Request{Profile: "default", Source: "testapp", Text: "Quickly.", Effort: "high",
		Speed: "priority"}})
	if err != nil {
		t.Fatal(err)
	}
	if own := held(reply.Session); own[agentconfig.ServiceTier] != "fast" || own[agentconfig.ReasoningEffort] != "high" {
		t.Errorf("new session overrides = %+v, want fast/high", own)
	}
	wire.mu.Lock()
	before := len(wire.asked)
	wire.mu.Unlock()
	for what, request := range map[string]runs.Request{
		"invalid speed on existing session":  {Profile: "default", Session: id, Text: "Warp.", Speed: "warp"},
		"invalid speed on new session":       {Profile: "default", Source: "testapp", Text: "Warp.", Speed: "warp"},
		"invalid effort on existing session": {Profile: "default", Session: id, Text: "Harder.", Effort: "enormous"},
	} {
		if _, err := driver.Drive(context.Background(), &runs.Run{Request: request}); err == nil {
			t.Errorf("%s: expected error, got nil", what)
		}
	}
	wire.mu.Lock()
	after := len(wire.asked)
	wire.mu.Unlock()
	if after != before {
		t.Errorf("%d provider requests sent for refused runs, want 0", after-before)
	}
}
