package server

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/prompt"
)

// Heard delivers a prompt-scanner finding as a session notice for non-tool sources when the session is active in this server.
// Tool-source findings are attached to the tool result directly.
func (a *Agent) Heard(_ context.Context, found prompt.Found) {
	if found.Source == prompt.SourceTool || found.Session == "" {
		return
	}
	a.mu.Lock()
	r := a.runs[found.Session]
	a.mu.Unlock()
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	a.notify(r, found.Notice())
}
