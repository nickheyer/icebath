package sessions

import (
	"context"

	"github.com/rs/zerolog/log"
)

// usageApplyKey marks contexts used to flush queued usage deltas (applyUsageBatch).
type usageApplyKey struct{}

// follow closes the open database if settings point to a different path so the next operation opens it.
// If settings still match the open path or cannot be read, follow does nothing; an in-flight read or write
// keeps the current file open until a subsequent call sees the gate free.
//
// Usage flush writes never trigger follow: switching paths first drains the usage queue, which would deadlock
// waiting on the current write and land the delta in the new database instead of the original one. Those writes
// target the currently open database, and the next non-usage operation finishes draining and switches paths.
func (s *store) follow(ctx context.Context) {
	if ctx != nil && ctx.Value(usageApplyKey{}) != nil {
		return
	}
	path, err := s.file()
	if err != nil {
		return
	}
	s.mu.Lock()
	open := s.path
	moved := s.db != nil && open != "" && path != open
	s.mu.Unlock()
	if !moved {
		return
	}
	s.usage.mu.Lock()
	draining := s.usage.stopping
	s.usage.mu.Unlock()
	if draining || !s.following.CompareAndSwap(false, true) {
		return
	}
	defer s.following.Store(false)
	// Flush queued usage against the previous database before closing it.
	s.stopUsage(false)
	if !s.gate.TryLock() {
		return
	}
	defer s.gate.Unlock()
	s.mu.Lock()
	open = s.path
	stillMoved := s.db != nil && open != "" && path != open
	s.mu.Unlock()
	if !stillMoved {
		return
	}
	log.Info().Str("from", open).Str("to", path).Msg("Settings point to a different session database; switching on next operation")
	if err := s.unload(); err != nil {
		log.Warn().Str("path", open).Err(err).Msg("Failed to close previous session database cleanly")
	}
}

// LetGo checkpoints and closes the open database and clears any latched corruption or replacement state
// so a restore can swap in a verified file and the next operation reopens it.
func (s *store) LetGo() error {
	// Flush queued usage before closing; the next delta starts a new writer.
	s.stopUsage(false)
	s.gate.Lock()
	defer s.gate.Unlock()
	// Clear all cached state and latched damage for both open and configured paths after a verified restore.
	s.mu.Lock()
	open := s.path
	s.mu.Unlock()
	unlatch(open)
	if path, err := s.file(); err == nil {
		unlatch(path)
	}
	// A restored file starts without the open failures of the one it replaced.
	s.opening.clear()
	return s.unload()
}

// unload closes the database while the caller holds s.gate.
func (s *store) unload() error {
	err := s.shut()
	s.mu.Lock()
	s.halted = nil
	s.mu.Unlock()
	return err
}
