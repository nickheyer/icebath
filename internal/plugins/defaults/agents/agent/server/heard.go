package server

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/prompt"
)

// Tells the session a finding of the scanner was made in of it, as a notice among its messages: a file the prompt was to carry, a project's
// words. The finding in a tool result is kept on the result itself, which the session shows beside it and exports carry, so it is told no
// second time; a session this server does not hold hears nothing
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
