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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Retention limits for cached idempotency replays and recorded run owners per profile.
const (
	replayLimit = 1000
	replayKept  = 24 * time.Hour
	ownerLimit  = 5000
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
	// Callers that own API runs, indexed by run ID.
	Owners map[string]owned `json:"owners,omitempty"`
}

// owned records the hashed profile and API key of the caller that started a run.
type owned struct {
	Scope string    `json:"scope"`
	At    time.Time `json:"at"`
	// Delivery, Session and Model describe a run the Bot Session answers as a bot delivery, so the run is followed again after a restart.
	Delivery string `json:"delivery,omitempty"`
	Session  string `json:"session,omitempty"`
	Model    string `json:"model,omitempty"`
	// Status is the status a /v1/runs run ended with (API.Ended), so a replayed keyed start reports how the run ended after the runner's
	// records dropped it.
	Status string `json:"status,omitempty"`
}

// replay stores metadata for an idempotent response. The body is written to its own file.
type replay struct {
	// Request hash used to detect conflicting payloads reusing the same key.
	Fingerprint string `json:"fingerprint"`
	// Status is the reply's HTTP status, or zero while the request is still being answered.
	Status int `json:"status"`
	// Instance names the API instance answering a request that has no reply yet.
	Instance string            `json:"instance,omitempty"`
	Headers  map[string]string `json:"headers,omitempty"`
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

// replayed returns the cached replay and body for an idempotency slot, or false if missing or expired. A reservation without a reply
// yet is returned without a body.
func (a *API) replayed(cfg *config.Config, name string) (replay, bool) {
	found, ok := a.kept(cfg).Replays[name]
	if !ok {
		return replay{}, false
	}
	if found.Status == 0 {
		return found, true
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
	data, _ := os.ReadFile(statePath(cfg))
	return decoded(data)
}

// decoded parses a state index, starting from an empty one when the file is missing or unreadable, and drops expired replays and owners.
func decoded(data []byte) *kept {
	out := &kept{}
	json.Unmarshal(data, out)
	if out.Replays == nil {
		out.Replays = map[string]replay{}
	}
	if out.Responses == nil {
		out.Responses = map[string]*answered{}
	}
	if out.Owners == nil {
		out.Owners = map[string]owned{}
	}
	maps.DeleteFunc(out.Replays, func(_ string, found replay) bool { return time.Since(found.At) > replayKept })
	maps.DeleteFunc(out.Owners, func(_ string, found owned) bool { return time.Since(found.At) > replayKept })
	return out
}

// kept loads the profile's current API state under the state mutex.
func (a *API) kept(cfg *config.Config) *kept {
	a.state.Lock()
	defer a.state.Unlock()
	return a.load(cfg)
}

// keep mutates and persists the profile's API state and external body files under the state file's lock, so every icebath process
// serving the profile sees one consistent index.
func (a *API) keep(cfg *config.Config, change func(state *kept)) error {
	a.state.Lock()
	defer a.state.Unlock()
	return fsx.Update(statePath(cfg), 0o600, func(old []byte) ([]byte, error) {
		state := decoded(old)
		change(state)
		trim(state.Replays, replayLimit, func(r replay) time.Time { return r.At })
		trim(state.Owners, ownerLimit, func(o owned) time.Time { return o.At })
		// Write new response bodies to separate files and sweep removed entries.
		for name, found := range state.Replays {
			if found.Body != nil {
				if err := fsx.Write(bodyPath(cfg, replayBodies, name), found.Body, 0o600); err != nil {
					return nil, err
				}
				found.Body = nil
				state.Replays[name] = found
			}
		}
		for id, found := range state.Responses {
			if found.Body != nil {
				if err := fsx.Write(bodyPath(cfg, responseBodies, id), found.Body, 0o600); err != nil {
					return nil, err
				}
				found.Body = nil
			}
		}
		sweep(cfg, replayBodies, maps.Keys(state.Replays))
		sweep(cfg, responseBodies, maps.Keys(state.Responses))
		return json.Marshal(state)
	})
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
