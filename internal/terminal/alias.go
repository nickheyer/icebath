package terminal

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// seedTimeout is the maximum time allowed to copy a parent session's environment snapshot.
const seedTimeout = 10 * time.Second

// seeder is an environment that tracks export snapshots per session and can copy a parent session's snapshot.
type seeder interface {
	Seed(ctx context.Context, session, parent string)
}

// Alias configures session to run commands in parent's environment starting in cwd,
// with an isolated working directory and a copy of parent's current export snapshot.
func (t *Terminal) Alias(cfg *config.Config, session, parent, cwd string) {
	t.mu.Lock()
	if session == "" || parent == "" || session == parent {
		t.mu.Unlock()
		return
	}
	t.aliases[sessionKey(cfg, session)] = parent
	if cwd != "" {
		// The folder is one of the parent's environment, so it belongs to the backend the parent's folder was recorded under.
		t.folders[sessionKey(cfg, session)], t.placed[sessionKey(cfg, session)] = cwd, t.placed[sessionKey(cfg, parent)]
	}
	t.mu.Unlock()
	backend, err := t.Configured(cfg)
	if err != nil {
		return
	}
	key, _ := t.key(cfg, backend, parent, "")
	t.mu.Lock()
	var env Environment
	if k := t.kept[key]; k != nil {
		env = k.env
	}
	t.mu.Unlock()
	if s, ok := env.(seeder); ok {
		ctx, cancel := context.WithTimeout(t.ctx, seedTimeout)
		defer cancel()
		s.Seed(ctx, session, parent)
	}
}

// aliasOf resolves the target session for session by following alias links.
func (t *Terminal) aliasOf(cfg *config.Config, session string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	seen := map[string]bool{}
	for !seen[session] {
		seen[session] = true
		parent, ok := t.aliases[sessionKey(cfg, session)]
		if !ok {
			break
		}
		session = parent
	}
	return session
}
