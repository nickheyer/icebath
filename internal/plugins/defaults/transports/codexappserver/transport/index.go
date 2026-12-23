package transport

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	codexappconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// threadIndex persists session-to-Codex-thread bindings per profile so orphaned threads can be cleaned up after session deletion.
type threadIndex struct {
	mu sync.Mutex
}

// indexPath returns the thread index file path for the active profile.
func indexPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), codexappconfig.Kept, codexappconfig.IndexName)
}

// read loads the profile's thread index, returning an empty map if missing or unreadable.
func (x *threadIndex) read(cfg *config.Config) map[string]Bound {
	held := map[string]Bound{}
	data, err := os.ReadFile(indexPath(cfg))
	if err != nil {
		return held
	}
	if err := json.Unmarshal(data, &held); err != nil {
		log.Warn().Str("path", indexPath(cfg)).Err(err).Msg("Failed to parse Codex thread index, resetting index")
		return map[string]Bound{}
	}
	return held
}

// put records or removes a session's bound Codex thread in the profile index.
func (x *threadIndex) put(cfg *config.Config, session string, thread Bound) {
	x.mu.Lock()
	defer x.mu.Unlock()
	held := x.read(cfg)
	if thread.ID == "" {
		if _, ok := held[session]; !ok {
			return
		}
		delete(held, session)
	} else {
		held[session] = thread
	}
	x.write(cfg, held)
}

func (x *threadIndex) write(cfg *config.Config, held map[string]Bound) {
	path := indexPath(cfg)
	if len(held) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Warn().Str("path", path).Err(err).Msg("Failed to remove empty Codex thread index")
		}
		return
	}
	data, _ := json.MarshalIndent(held, "", "  ")
	if err := fsx.Write(path, data, 0o600); err != nil {
		log.Warn().Str("path", path).Err(err).Msg("Failed to write Codex thread index")
	}
}

// Orphans returns bound Codex threads for deleted icebath sessions.
func (c *Codex) Orphans(ctx context.Context, cfg *config.Config) (map[string]Bound, error) {
	held := c.index.read(cfg)
	if len(held) == 0 {
		return nil, nil
	}
	store, err := c.sessions.Of(cfg)
	if err != nil {
		return nil, err
	}
	gone := map[string]Bound{}
	for session, thread := range held {
		_, err := store.Get(ctx, session)
		switch {
		case err == nil:
		case connect.CodeOf(err) == connect.CodeNotFound:
			gone[session] = thread
		default:
			return nil, err
		}
	}
	return gone, nil
}

// tidyAside removes cfg's orphaned Codex threads in the background with ctx's values, until Close begins, and Close waits for it. After Close
// began it does nothing.
func (c *Codex) tidyAside(ctx context.Context, cfg *config.Config) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.background.Go(func() {
		tidied, cancel := context.WithCancel(context.WithoutCancel(ctx))
		defer cancel()
		defer context.AfterFunc(c.life, cancel)()
		c.tidy(tidied, cfg)
	})
}

// tidy deletes orphaned Codex threads from the Codex directory when any are found.
func (c *Codex) tidy(ctx context.Context, cfg *config.Config) {
	defer transport.Recovered("removing orphaned Codex threads")
	orphans, err := c.Orphans(ctx, cfg)
	if err != nil || len(orphans) == 0 {
		return
	}
	if _, err := c.Forget(ctx, cfg, orphans); err != nil {
		log.Warn().Str("profile", cfg.Profile()).Err(err).Msg("Failed to remove orphaned Codex threads")
	}
}

// released retires the session's app server and asynchronously cleans up deleted session threads.
func (c *Codex) released(ctx context.Context, session string) {
	for _, t := range c.threadsOf("") {
		if t.session != session {
			continue
		}
		t.mu.Lock()
		cfg := t.cfg
		t.mu.Unlock()
		t.retire("")
		c.drop(t)
		if cfg != nil {
			c.tidyAside(ctx, cfg)
		}
	}
}

// drop removes the session's thread entry from the active threads map.
func (c *Codex) drop(t *thread) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if key := t.profile + "\x00" + t.session; c.threads[key] == t {
		delete(c.threads, key)
	}
}
