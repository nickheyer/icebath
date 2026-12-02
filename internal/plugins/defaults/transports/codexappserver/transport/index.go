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

	"github.com/nickheyer/icebath/v2/internal/config"
	codexappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// The Codex threads the sessions of each profile were bound to, by session, kept in the profile's folder beside the sessions: the record
// of a session goes as it is deleted, and this is how the thread it leaves in Codex's folder is still found and removed
type threadIndex struct {
	mu sync.Mutex
}

// File of the profile the index is kept in
func indexPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), codexappconfig.Kept, codexappconfig.IndexName)
}

// The threads of the profile's index, by session; none when it keeps none or can't be read
func (x *threadIndex) read(cfg *config.Config) map[string]Bound {
	held := map[string]Bound{}
	data, err := os.ReadFile(indexPath(cfg))
	if err != nil {
		return held
	}
	if err := json.Unmarshal(data, &held); err != nil {
		log.Warn().Str("path", indexPath(cfg)).Err(err).Msg("The index of Codex threads does not read, so it starts again")
		return map[string]Bound{}
	}
	return held
}

// Writes the thread of the session into the profile's index, or takes the session out of it for a thread of no id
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
			log.Warn().Str("path", path).Err(err).Msg("Could not remove the empty index of Codex threads")
		}
		return
	}
	data, _ := json.MarshalIndent(held, "", "  ")
	if err := fsx.Write(path, data, 0o600); err != nil {
		log.Warn().Str("path", path).Err(err).Msg("Could not keep the index of Codex threads")
	}
}

// Codex threads of the profile's index whose session is gone, by session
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

// Removes from Codex's folder the threads of the profile's sessions deleted since they were bound, starting Codex only when there are any
func (c *Codex) tidy(ctx context.Context, cfg *config.Config) {
	orphans, err := c.Orphans(ctx, cfg)
	if err != nil || len(orphans) == 0 {
		return
	}
	if _, err := c.Forget(ctx, cfg, orphans); err != nil {
		log.Warn().Str("profile", cfg.Profile()).Err(err).Msg("Could not remove the Codex threads of deleted sessions")
	}
}

// Lets go of what a session closed or deleted holds: its app server ends, and once its record is gone, its thread goes from Codex's folder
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
			go c.tidy(context.WithoutCancel(ctx), cfg)
		}
	}
}

// Drops the Codex app of a session, so a later request of it starts afresh
func (c *Codex) drop(t *thread) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if key := t.profile + "\x00" + t.session; c.threads[key] == t {
		delete(c.threads, key)
	}
}
