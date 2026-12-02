package server_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	runs "github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

func TestRunsAreFollowedStepByStep(t *testing.T) {
	agent, _, store, wires, id := chatting(t)
	wire := &taped{}
	wires.Register(wire)
	driver := agent.Drives(nil)
	var mu sync.Mutex
	var wrote []string
	// What follows a run hears what the session stores while the run's message is answered, the run's own message among it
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
		t.Fatalf("the run ended as %+v, %v", reply, err)
	}
	mu.Lock()
	heard := strings.Join(wrote, " | ")
	mu.Unlock()
	if !strings.Contains(heard, "ROLE_ASSISTANT ok") {
		t.Errorf("what followed the run heard %q", heard)
	}
	// The model was told what the run asked on top of what every session is told, for the run's turn alone, and the message the session
	// keeps of the run carries the image the run handed it
	wire.mu.Lock()
	first := wire.asked[len(wire.asked)-1]
	wire.mu.Unlock()
	if !strings.Contains(first.system, "Answer in French.") {
		t.Fatalf("the run's turn was sent %+v", first)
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
		t.Errorf("the message of the run carries %d images", carried)
	}
	if _, err := driver.Drive(context.Background(), &runs.Run{Request: runs.Request{Profile: "default", Session: id, Text: "And again."}}); err != nil {
		t.Fatal(err)
	}
	wire.mu.Lock()
	next := wire.asked[len(wire.asked)-1]
	wire.mu.Unlock()
	if strings.Contains(next.system, "Answer in French.") {
		t.Errorf("what one run asked of its turn held for the next: %q", next.system)
	}
	// A session made for a run keeps what the run asked
	made := &runs.Run{Request: runs.Request{Profile: "default", Source: "testapp", Text: "Hello.", Instructions: "Answer in verse."}}
	reply, err = driver.Drive(context.Background(), made)
	if err != nil || reply.Text != "ok" || reply.Session == "" || reply.Session == id {
		t.Fatalf("the run with a session of its own ended as %+v, %v", reply, err)
	}
	wire.mu.Lock()
	own := wire.asked[len(wire.asked)-1]
	wire.mu.Unlock()
	if !strings.Contains(own.system, "Answer in verse.") {
		t.Errorf("the session made for a run was told %q", own.system)
	}
	if kept, err := store.Messages(context.Background(), reply.Session, 0); err != nil || len(kept) < 2 {
		t.Errorf("the session made for the run keeps %d messages, %v", len(kept), err)
	}
	// How hard the model thinks and how fast it answers go with a run as its model does: its turn alone takes them in a session the
	// run names, a session made for the run keeps them, and a word that names neither is refused before anything is sent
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
		t.Errorf("what a run asked of its turn is kept by the session it named: %+v", own)
	}
	reply, err = driver.Drive(context.Background(), &runs.Run{Request: runs.Request{Profile: "default", Source: "testapp", Text: "Quickly.", Effort: "high",
		Speed: "priority"}})
	if err != nil {
		t.Fatal(err)
	}
	if own := held(reply.Session); own[agentconfig.ServiceTier] != "fast" || own[agentconfig.ReasoningEffort] != "high" {
		t.Errorf("the session made for a run keeps %+v", own)
	}
	wire.mu.Lock()
	before := len(wire.asked)
	wire.mu.Unlock()
	for what, request := range map[string]runs.Request{"a speed that is none": {Profile: "default", Session: id, Text: "Warp.", Speed: "warp"},
		"a speed that is none, for a session of the run's own": {Profile: "default", Source: "testapp", Text: "Warp.", Speed: "warp"},
		"an effort that is none":                               {Profile: "default", Session: id, Text: "Harder.", Effort: "enormous"}} {
		if _, err := driver.Drive(context.Background(), &runs.Run{Request: request}); err == nil {
			t.Errorf("%s was taken", what)
		}
	}
	wire.mu.Lock()
	after := len(wire.asked)
	wire.mu.Unlock()
	if after != before {
		t.Errorf("%d requests went out for runs that were refused", after-before)
	}
}
