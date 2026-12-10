package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Retention limits for cached idempotency replays per profile.
const (
	replayLimit = 1000
	replayKept  = 24 * time.Hour
)

// Subdirectories holding individual cached response bodies outside state.json.
const (
	replayBodies   = "replays"
	responseBodies = "responses"
)

// kept indexes persisted idempotency replays and stored Responses API entries for a profile.
type kept struct {
	// Cached responses indexed by scoped idempotency key.
	Replays map[string]replay `json:"replays,omitempty"`
	// Stored Responses API outputs indexed by response ID.
	Responses map[string]*answered `json:"responses,omitempty"`
}

// replay stores metadata for an idempotent response; the body is written to its own file.
type replay struct {
	// Request hash used to detect conflicting payloads reusing the same key.
	Fingerprint string            `json:"fingerprint"`
	Status      int               `json:"status"`
	Headers     map[string]string `json:"headers,omitempty"`
	// Transient payload populated only while persisting to disk.
	Body json.RawMessage `json:"body,omitempty"`
	At   time.Time       `json:"at"`
}

// answered stores metadata for a persisted Responses API reply and its backing session.
type answered struct {
	// Transient payload populated only while persisting to disk.
	Body    json.RawMessage `json:"body,omitempty"`
	Session string          `json:"session"`
	At      time.Time       `json:"at"`
}

// bodyPath returns the hashed file path for a cached replay or response body.
func bodyPath(cfg *config.Config, kind, name string) string {
	sum := sha256.Sum256([]byte(name))
	return filepath.Join(filepath.Dir(statePath(cfg)), kind, hex.EncodeToString(sum[:16])+".json")
}

// body reads a cached response body file from disk.
func (a *API) body(cfg *config.Config, kind, name string) (json.RawMessage, bool) {
	data, err := os.ReadFile(bodyPath(cfg, kind, name))
	return data, err == nil && len(data) > 0
}

// replayed returns the cached replay and body for an idempotency slot, or false if missing or expired.
func (a *API) replayed(cfg *config.Config, name string) (replay, bool) {
	found, ok := a.kept(cfg).Replays[name]
	if !ok {
		return replay{}, false
	}
	found.Body, ok = a.body(cfg, replayBodies, name)
	return found, ok
}

// stored returns a persisted Responses API entry and its JSON body by ID.
func (a *API) stored(cfg *config.Config, id string) (*answered, bool) {
	found, ok := a.kept(cfg).Responses[id]
	if !ok {
		return nil, false
	}
	found.Body, ok = a.body(cfg, responseBodies, id)
	return found, ok
}

// sweep deletes orphaned body files that are no longer referenced in state.json.
func sweep(cfg *config.Config, kind string, names func(yield func(string) bool)) {
	wanted := map[string]bool{}
	for name := range names {
		wanted[filepath.Base(bodyPath(cfg, kind, name))] = true
	}
	dir := filepath.Join(filepath.Dir(statePath(cfg)), kind)
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if !wanted[entry.Name()] {
			os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}

// statePath returns the path to the profile's API state index file.
func statePath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "api", "state.json")
}

// load reads the profile's API state index and prunes expired replays. Caller must hold a.state.
func (a *API) load(cfg *config.Config) *kept {
	out := &kept{}
	if data, err := os.ReadFile(statePath(cfg)); err == nil {
		json.Unmarshal(data, out)
	}
	if out.Replays == nil {
		out.Replays = map[string]replay{}
	}
	if out.Responses == nil {
		out.Responses = map[string]*answered{}
	}
	// Expire idempotency replays older than replayKept.
	for name, found := range out.Replays {
		if time.Since(found.At) > replayKept {
			delete(out.Replays, name)
		}
	}
	return out
}

// kept loads the profile's current API state under the state mutex.
func (a *API) kept(cfg *config.Config) *kept {
	a.state.Lock()
	defer a.state.Unlock()
	return a.load(cfg)
}

// keep atomically mutates and persists the profile's API state and external body files.
func (a *API) keep(cfg *config.Config, change func(state *kept)) error {
	a.state.Lock()
	defer a.state.Unlock()
	state := a.load(cfg)
	change(state)
	trim(state.Replays, replayLimit, func(r replay) time.Time { return r.At })
	// Write new response bodies to separate files and sweep removed entries.
	for name, found := range state.Replays {
		if found.Body != nil {
			if err := fsx.Write(bodyPath(cfg, replayBodies, name), found.Body, 0o600); err != nil {
				return err
			}
			found.Body = nil
			state.Replays[name] = found
		}
	}
	for id, found := range state.Responses {
		if found.Body != nil {
			if err := fsx.Write(bodyPath(cfg, responseBodies, id), found.Body, 0o600); err != nil {
				return err
			}
			found.Body = nil
		}
	}
	sweep(cfg, replayBodies, maps.Keys(state.Replays))
	sweep(cfg, responseBodies, maps.Keys(state.Responses))
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return fsx.Write(statePath(cfg), data, 0o600)
}

// trim evicts the oldest entries from held when len(held) exceeds limit.
func trim[T any](held map[string]T, limit int, at func(T) time.Time) {
	if len(held) <= limit {
		return
	}
	keys := make([]string, 0, len(held))
	for key := range held {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(x, y string) int { return at(held[x]).Compare(at(held[y])) })
	for _, key := range keys[:len(held)-limit] {
		delete(held, key)
	}
}
