package tools

import (
	"context"
	"os"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// TestSudoCommandStartsOnlyOnceThePasswordIsAnswered runs a sudo command through the tool registry twice, once with the user leaving
// the password question unanswered and once with the user giving a password, and checks that Starter registrants had heard nothing
// when the question was asked and hear exactly one start afterwards: an unanswered password still runs the command, which then fails
// at sudo itself.
func TestSudoCommandStartsOnlyOnceThePasswordIsAnswered(t *testing.T) {
	r, cfg := stilled(t)
	// An exported SUDO_PASSWORD is a configured password, which is never asked for, so the variable is removed for the test.
	t.Setenv("SUDO_PASSWORD", "")
	os.Unsetenv("SUDO_PASSWORD")
	t.Cleanup(func() { redact.Forget(cfg.Profile()) })
	heard := &counted{}
	registry := &tools.Registry{}
	registry.Register(r)
	registry.Register(heard)
	def := r.Tools()[0]
	for _, c := range []struct {
		name  string
		reply tools.Reply
	}{
		{name: "unanswered", reply: tools.Reply{Outcome: tools.Cancelled}},
		{name: "answered", reply: tools.Reply{Answers: map[string][]string{"sudo": {"synthetic-pass"}}, Outcome: tools.Submitted}},
	} {
		heard.starts = 0
		asked, early := 0, 0
		clarify := func(context.Context, []tools.Question) (tools.Reply, error) {
			asked++
			early += heard.starts
			return c.reply, nil
		}
		call := &tools.Call{Name: Terminal, ToolCallID: "call-" + c.name, SessionID: "session-" + c.name,
			Args: map[string]any{"command": "sudo ls"}, Env: &tools.Env{Config: cfg, Command: (&asking{}).check, Clarify: clarify}}
		registry.Whole(t.Context(), def, call)
		if asked != 1 || early != 0 || heard.starts != 1 {
			t.Errorf("%s: asked %d times with %d starts heard before the answer and %d after, want asked once, none before and one after",
				c.name, asked, early, heard.starts)
		}
	}
}
