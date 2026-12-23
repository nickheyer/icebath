package server

import (
	"cmp"
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Work counts the sessions and subagents a server is running and gives the reason its profile folders are locked. A client checks it
// before it leaves for another server, because the server keeps running that work without the client.
type Work struct {
	// Working counts the sessions running a turn, Waiting the sessions waiting for the user, and Subagents the running subagents.
	Working, Waiting, Subagents int
	// Held is the reason no profile folder may move or be deleted right now, or empty when every folder is free.
	Held string
}

// Busier is implemented by registrants that run work a client checks before it leaves this server.
type Busier interface {
	// Busy returns the running work the caller in ctx may see.
	Busy(ctx context.Context) Work
}

// Busy totals the running work every registrant reports for the caller.
func (s *Server) Busy(ctx context.Context) Work {
	var total Work
	for _, registrant := range s.registrants {
		busier, ok := registrant.(Busier)
		if !ok {
			continue
		}
		work := busier.Busy(ctx)
		total.Working += work.Working
		total.Waiting += work.Waiting
		total.Subagents += work.Subagents
		total.Held = cmp.Or(total.Held, work.Held)
	}
	return total
}

// Idle reports whether every count is zero and Held is empty.
func (w Work) Idle() bool {
	return w.Working == 0 && w.Waiting == 0 && w.Subagents == 0 && w.Held == ""
}

// Summary says in plain English which work is running and that it has to end before action, or returns empty when the server is idle.
// With local set the sentence says the local server, which is what a window calls the server inside its own process. An empty action
// reads as continue.
func (w Work) Summary(local bool, action string) string {
	if action = strings.TrimSpace(action); action == "" {
		action = "continue"
	}
	on, this := "this server", "This server"
	if local {
		on, this = "the local server", "The local server"
	}
	verb := func(n int) string {
		if n == 1 {
			return " is "
		}
		return " are "
	}
	var parts []string
	if w.Working > 0 {
		parts = append(parts, strs.Count(w.Working, "session")+verb(w.Working)+"working")
	}
	if w.Waiting > 0 {
		parts = append(parts, strs.Count(w.Waiting, "session")+verb(w.Waiting)+"waiting for you")
	}
	if w.Subagents > 0 {
		parts = append(parts, strs.Count(w.Subagents, "subagent")+verb(w.Subagents)+"running")
	}
	switch {
	case len(parts) > 0:
		return strs.And(parts) + " on " + on + ". Stop them or wait for completion, then " + action + "."
	case w.Held != "":
		return this + " is busy. Wait for it to finish, then " + action + "."
	}
	return ""
}
