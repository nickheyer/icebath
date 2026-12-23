package server

import (
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentprompt "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// heldPrefills keeps each session's example messages as this process first read them, so a session keeps the examples it started
// with while the file is edited, the prompt is rebuilt for another model or the session moves onto a continuation. A session this
// process did not start (restored after a restart, a branch) reads the file on first use and keeps that. The zero value is ready.
type heldPrefills struct {
	mu   sync.Mutex
	held map[string][]*sessionsv1.Message
}

// of returns the examples held for session, reading them through settings and client the first time. A failed read is returned
// and nothing is held, so the next build tries again. A session that leaves out the user's settings, by its launch, by safe mode or
// because icebath runs without them, never loads examples, not even from a client's environment.
func (h *heldPrefills) of(session string, bare bool, settings *config.Config, client *tools.Client) ([]*sessionsv1.Message, error) {
	if bare || settings.Ignored() {
		return nil, nil
	}
	h.mu.Lock()
	kept, ok := h.held[session]
	h.mu.Unlock()
	if ok {
		return kept, nil
	}
	read, err := agentprompt.Prefill(settings, client)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if kept, ok := h.held[session]; ok {
		return kept, nil
	}
	if h.held == nil {
		h.held = map[string][]*sessionsv1.Message{}
	}
	h.held[session] = read
	return read, nil
}

// bareSettings reports whether r's session leaves out the user's settings files, by its launch or by safe mode.
func (r *run) bareSettings() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.overrides.Bared()
}

// carry moves the examples held for previous onto next when a session continues in another one.
func (h *heldPrefills) carry(previous, next string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if kept, ok := h.held[previous]; ok {
		delete(h.held, previous)
		h.held[next] = kept
	}
}

// drop forgets the examples held for session: it ended, or a prompt refresh asked for current sources.
func (h *heldPrefills) drop(session string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.held, session)
}
