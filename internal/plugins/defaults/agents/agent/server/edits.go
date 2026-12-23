package server

import (
	"path/filepath"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// edits tracks file paths modified by tool calls during an active turn for stop-time verification.
type edits struct {
	a *Agent
}

func (edits) Tools() []tools.Def { return nil }

func (e edits) Finished(call *tools.Call, result string) {
	e.a.mu.Lock()
	r := e.a.runs[call.SessionID]
	e.a.mu.Unlock()
	if r == nil {
		return
	}
	def, _ := e.a.tools.Def(call.Name)
	var paths []string
	for _, path := range tools.Landed(def, call, result) {
		if !filepath.IsAbs(path) && call.Env != nil && call.Env.Cwd != "" {
			path = filepath.Join(call.Env.Cwd, path)
		}
		paths = append(paths, filepath.Clean(path))
	}
	if len(paths) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, path := range paths {
		if !slices.Contains(r.edited, path) {
			r.edited = append(r.edited, path)
		}
	}
}
