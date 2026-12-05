package terminal

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Longest the copy of a parent's snapshot for a session that starts in its environment may take
const seedTimeout = 10 * time.Second

// seeder is an environment that keeps an export snapshot for each session that runs commands in it, and seeds a session's snapshot from
// another session's snapshot
type seeder interface {
	Seed(ctx context.Context, session, parent string)
}

// Has the session's commands run in the environments of the parent session, as a subagent works in the sandbox of the agent that delegated
// to it, starting in the folder given. Its own folder and its own snapshot of exports kept apart from the parent's from then on, the
// snapshot starting as a copy of the parent's as it stands now
func (t *Terminal) Alias(cfg *config.Config, session, parent, cwd string) {
	t.mu.Lock()
	if session == "" || parent == "" || session == parent {
		t.mu.Unlock()
		return
	}
	t.aliases[sessionKey(cfg, session)] = parent
	if cwd != "" {
		t.folders[sessionKey(cfg, session)] = cwd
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

// Session whose environments the session's commands run in: itself, or the session it is an alias of, followed to its end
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
