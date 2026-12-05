package server_test

import (
	"context"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/api"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

func TestTheAgentAnswersForTheAPI(t *testing.T) {
	agent, cfg, store, wires, id := chatting(t)
	ctx := context.Background()
	w := &taped{}
	wires.Register(w)
	answers := agent.Answers()
	// The model the agent of the profile answers with while nothing names another
	if name, model := answers.Main(cfg.In("default")); name != "acme" || model != "a1" {
		t.Errorf("the profile answers with model %q from provider %q", model, name)
	}
	kept := func() *sessionsv1.Session {
		t.Helper()
		session, err := store.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	// The model the next reply of the session comes from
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
				t.Fatalf("the session was sent nothing more after %d requests", count)
			}
		}
	}
	if held := answers.Held(kept()); held != (api.Hold{}) {
		t.Fatalf("a session nobody held to a model is held to %+v", held)
	}
	if from := answered(); from != "a1" {
		t.Fatalf("a session nobody held to a model was answered by %q", from)
	}
	// Held to a model, every later reply of the session comes from it, thinking as hard as was said
	if err := answers.Hold(ctx, id, api.Hold{Model: "a2", Effort: "high", Speed: "priority"}); err != nil {
		t.Fatal(err)
	}
	if held := answers.Held(kept()); held != (api.Hold{Provider: "acme", Model: "a2", Effort: "high", Speed: "fast"}) {
		t.Errorf("the session is held to %+v", held)
	}
	if from := answered(); from != "a2" {
		t.Errorf("the held session was answered by %q", from)
	}
	// A hold nobody can make changes nothing: an effort nobody may choose, a provider the profile lacks
	for what, hold := range map[string]api.Hold{"an effort nobody may choose": {Model: "a3", Effort: "enormous"},
		"a speed nobody may choose": {Model: "a3", Speed: "warp"}, "a provider the profile lacks": {Provider: "nobody", Model: "a3"}} {
		if err := answers.Hold(ctx, id, hold); err == nil {
			t.Errorf("%s was taken", what)
		}
	}
	if held := answers.Held(kept()); held != (api.Hold{Provider: "acme", Model: "a2", Effort: "high", Speed: "fast"}) {
		t.Errorf("after holds nobody can make the session is held to %+v", held)
	}
	// A hold with no effort lets go of the effort alone, and one with nothing lets go of the model too
	if err := answers.Hold(ctx, id, api.Hold{Provider: "acme", Model: "a3"}); err != nil {
		t.Fatal(err)
	}
	if held := answers.Held(kept()); held != (api.Hold{Provider: "acme", Model: "a3"}) {
		t.Errorf("the session held again is held to %+v", held)
	}
	if err := answers.Hold(ctx, id, api.Hold{Effort: "high"}); err != nil {
		t.Fatal(err)
	}
	if held := answers.Held(kept()); held != (api.Hold{}) {
		t.Errorf("the session let go of is held to %+v", held)
	}
	if from := answered(); from != "a1" {
		t.Errorf("the session let go of was answered by %q", from)
	}
}
