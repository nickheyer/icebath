package server

import (
	"context"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// readCommands registers the agent's read-only session commands as the agent's slash commands define them (agent/slash).
type readCommands struct {
	agent *Agent
}

func (c readCommands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "status", ReadOnly: true, Run: func(_ context.Context, call *slash.Call) (string, error) {
			return c.agent.Status(call.SessionID, true)
		}},
		{Name: "diff", ReadOnly: true, Run: func(ctx context.Context, call *slash.Call) (string, error) {
			return c.agent.Diff(ctx, call.SessionID, call.Argument)
		}},
		{Name: "fallbacks", ReadOnly: true, Run: func(ctx context.Context, call *slash.Call) (string, error) {
			return c.agent.FallbackReport(ctx, call.SessionID, false)
		}},
		{Name: "context", ReadOnly: true, Run: func(ctx context.Context, call *slash.Call) (string, error) {
			return c.agent.Context(ctx, call.SessionID, call.Argument)
		}},
	}
}

// A read-only command changes nothing in the session, so it skips the write gate and runs on the session as stored when no run
// holds it here. It must not load the session either: a session loaded beside the gate has no holder, and the window that then opens
// it over the network is refused every write as if another client ran it.
func TestAReadOnlyCommandLeavesAStoredSessionAsItIs(t *testing.T) {
	for _, line := range []string{"/status", "/diff", "/fallbacks", "/context"} {
		t.Run(line, func(t *testing.T) {
			ctx := t.Context()
			w := newWindowRig(t)
			w.a.slash.Register(readCommands{agent: w.a})
			w.windows.setLive(windowA, true)
			client := w.remoteClient(windowA)
			if w.a.here(w.id) != nil {
				t.Fatalf("the session is running before %s", line)
			}
			resp, err := client.Command(ctx, &agentv1.CommandRequest{Profile: "default", SessionId: w.id, Line: line})
			if err != nil {
				t.Fatalf("Command(%s) = %v", line, err)
			}
			if resp.GetCommand() == "" || resp.GetOutput() == "" {
				t.Fatalf("Command(%s) = %+v, want the command to run and answer", line, resp)
			}
			if w.a.here(w.id) != nil {
				t.Fatalf("the read-only %s loaded the session it only reads", line)
			}
			// The window that asked writes to the session, which loads it and makes the window its holder.
			if _, err := client.Send(ctx, &agentv1.SendRequest{Profile: "default", SessionId: w.id, Text: "hello", Surface: "tui"}); err != nil {
				t.Fatalf("Send after %s = %v, want the window to take the session", line, err)
			}
			if held := w.a.HeldBy(w.id); held != windowA {
				t.Fatalf("the session is held by %q after the window wrote to it, want %q", held, windowA)
			}
		})
	}
}

// A read-only command reads a session nobody runs here as stored, with the model the session was switched to: the route a session
// chose is part of what is stored, and a run loaded from the record would use it, so the reading shows it too, never the profile's.
func TestAReadOnlyCommandShowsTheStoredSessionsModel(t *testing.T) {
	ctx := t.Context()
	w := newWindowRig(t)
	w.a.slash.Register(readCommands{agent: w.a})
	if err := w.store.SetModel(ctx, w.id, sessions.Route{Model: "a2", Provider: "acme"}); err != nil {
		t.Fatal(err)
	}
	w.windows.setLive(windowA, true)
	resp, err := w.remoteClient(windowA).Command(ctx, &agentv1.CommandRequest{Profile: "default", SessionId: w.id, Line: "/status"})
	if err != nil {
		t.Fatalf("Command(/status) = %v", err)
	}
	if w.a.here(w.id) != nil {
		t.Fatal("the read-only /status loaded the session it only reads")
	}
	if !strings.Contains(resp.GetOutput(), "**Model** `a2`") {
		t.Fatalf("/status of a session switched to a2 said %q, want its model a2", resp.GetOutput())
	}
	// The run loaded from the record names the same model.
	r := w.run(t)
	if said, err := w.a.Status(r.sessionID(), true); err != nil || !strings.Contains(said, "**Model** `a2`") {
		t.Fatalf("/status of the loaded session = (%q, %v), want its model a2", said, err)
	}
}

// A read-only command on a session that runs here reads the run itself, with what only the run holds, such as the messages
// queued behind its reply.
func TestAReadOnlyCommandReadsTheRunningSession(t *testing.T) {
	ctx := t.Context()
	w := newWindowRig(t)
	w.a.slash.Register(readCommands{agent: w.a})
	r := w.run(t)
	w.windows.setLive(windowA, true)
	r.mu.Lock()
	r.holder = windowA
	r.busy = true
	r.queue = append(r.queue, queued{text: "after the reply"})
	r.mu.Unlock()
	t.Cleanup(func() {
		r.mu.Lock()
		r.busy, r.queue = false, nil
		r.mu.Unlock()
	})
	resp, err := w.remoteClient(windowB).Command(ctx, &agentv1.CommandRequest{Profile: "default", SessionId: w.id, Line: "/status"})
	if err != nil {
		t.Fatalf("Command(/status) from a window beside the holder = %v", err)
	}
	if !strings.Contains(resp.GetOutput(), "**Replying** Yes, 1 message queued") {
		t.Fatalf("Command(/status) = %q, want the running reply and its queued message", resp.GetOutput())
	}
	if w.a.here(w.id) != r {
		t.Fatal("the read-only /status replaced the running session")
	}
}
