package server_test

import (
	"context"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/api"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

func TestTheAgentAnswersForTheAPI(t *testing.T) {
	agent, cfg, store, wires, id := chatting(t)
	ctx := context.Background()
	w := &taped{}
	wires.Register(w)
	answers := agent.Answers()
	// Verify profile default provider and model before any overrides.
	if name, model := answers.Main(cfg.In("default")); name != "acme" || model != "a1" {
		t.Errorf("Main() = (%q, %q), want (acme, a1)", name, model)
	}
	kept := func() *sessionsv1.Session {
		t.Helper()
		session, err := store.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	// Sending a message returns the model used for the resulting reply.
	answered := func() string {
		t.Helper()
		w.mu.Lock()
		before := len(w.asked)
		w.mu.Unlock()
		if err := agent.Send(ctx, id, "hi"); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			w.mu.Lock()
			count, last := len(w.asked), asked{}
			if count > before {
				last = w.asked[count-1]
			}
			w.mu.Unlock()
			messages, _ := store.Messages(ctx, id, sessions.Model)
			if count > before && len(messages) > 0 && messages[len(messages)-1].GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
				return last.model
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for assistant reply after %d requests", count)
			}
		}
	}
	if held := answers.Held(kept()); held != (api.Hold{}) {
		t.Fatalf("unheld Held() = %+v, want zero", held)
	}
	if from := answered(); from != "a1" {
		t.Fatalf("unheld reply used model %q, want a1", from)
	}
	// Hold to a specific model, effort, and speed.
	if err := answers.Hold(ctx, id, api.Hold{Model: "a2", Effort: "high", Speed: "priority"}); err != nil {
		t.Fatal(err)
	}
	if held := answers.Held(kept()); held != (api.Hold{Provider: "acme", Model: "a2", Effort: "high", Speed: "fast"}) {
		t.Errorf("Held() = %+v, want a2/high/fast", held)
	}
	if from := answered(); from != "a2" {
		t.Errorf("held reply used model %q, want a2", from)
	}
	// Invalid holds must leave existing overrides unchanged.
	for what, hold := range map[string]api.Hold{"invalid effort": {Model: "a3", Effort: "enormous"},
		"invalid speed": {Model: "a3", Speed: "warp"}, "unknown provider": {Provider: "nobody", Model: "a3"}} {
		if err := answers.Hold(ctx, id, hold); err == nil {
			t.Errorf("Hold(%s) unexpectedly succeeded", what)
		}
	}
	if held := answers.Held(kept()); held != (api.Hold{Provider: "acme", Model: "a2", Effort: "high", Speed: "fast"}) {
		t.Errorf("Held() after invalid holds = %+v, want unchanged", held)
	}
	// Omitting effort or speed clears them. Omitting provider and model clears the model pin while keeping effort/speed, and a zero
	// Hold clears all overrides.
	if err := answers.Hold(ctx, id, api.Hold{Provider: "acme", Model: "a3"}); err != nil {
		t.Fatal(err)
	}
	if held := answers.Held(kept()); held != (api.Hold{Provider: "acme", Model: "a3"}) {
		t.Errorf("updated Held() = %+v, want a3 only", held)
	}
	if err := answers.Hold(ctx, id, api.Hold{Effort: "high"}); err != nil {
		t.Fatal(err)
	}
	if held := answers.Held(kept()); held != (api.Hold{Effort: "high"}) {
		t.Errorf("effort-only Held() = %+v, want effort high without model pin", held)
	}
	if from := answered(); from != "a1" {
		t.Errorf("effort-only reply used model %q, want a1", from)
	}
	if err := answers.Hold(ctx, id, api.Hold{}); err != nil {
		t.Fatal(err)
	}
	if held := answers.Held(kept()); held != (api.Hold{}) {
		t.Errorf("cleared Held() = %+v, want zero", held)
	}
	if from := answered(); from != "a1" {
		t.Errorf("cleared reply used model %q, want a1", from)
	}
}
