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

// Most conversations and most answers kept for requests sent again, of one profile, the oldest going first, and how long an answer is
// kept for a request sent again
const (
	conversationLimit = 2000
	replayLimit       = 1000
	replayKept        = 24 * time.Hour
)

// Folders of the profile's folder of the API that hold what the answers kept said, each answer a file of its own, so what is kept of
// the profile stays small however much the answers hold
const (
	replayBodies   = "replays"
	responseBodies = "responses"
)

// What the API keeps of a profile between requests, in the profile's folder. What an answer said is kept beside it, in a file of the
// answer's own
type kept struct {
	// Session each conversation of a program goes on in, by the key of the conversation
	Conversations map[string]conversation `json:"conversations,omitempty"`
	// Answers kept for a request that is sent again under the same idempotency key
	Replays map[string]replay `json:"replays,omitempty"`
	// Answers of the responses API a later request can go on from, by their ids
	Responses map[string]*answered `json:"responses,omitempty"`
}

// Where a conversation goes on
type conversation struct {
	Session string    `json:"session"`
	At      time.Time `json:"at"`
}

// An answer kept for a request sent again
type replay struct {
	// What the request asked, so the same key under another request is told apart
	Fingerprint string            `json:"fingerprint"`
	Status      int               `json:"status"`
	Headers     map[string]string `json:"headers,omitempty"`
	// What it said, held only on the way into its file
	Body json.RawMessage `json:"body,omitempty"`
	At   time.Time       `json:"at"`
}

// An answer of the responses API as it is kept: what the program was answered, and the session a request that goes on from it goes on in
type answered struct {
	// What it said, held only on the way into its file
	Body    json.RawMessage `json:"body,omitempty"`
	Session string          `json:"session"`
	At      time.Time       `json:"at"`
}

// File that holds what the answer kept under the name said, in the folder of its kind. The name of the file is made from the name,
// so nothing a program names an answer by reaches outside the folder
func bodyPath(cfg *config.Config, kind, name string) string {
	sum := sha256.Sum256([]byte(name))
	return filepath.Join(filepath.Dir(statePath(cfg)), kind, hex.EncodeToString(sum[:16])+".json")
}

// What the answer kept under the name said, nothing when it is gone
func (a *API) body(cfg *config.Config, kind, name string) (json.RawMessage, bool) {
	data, err := os.ReadFile(bodyPath(cfg, kind, name))
	return data, err == nil && len(data) > 0
}

// The answer kept for a request sent again under the name, with what it said: none once a day passed since, or what it said is gone
func (a *API) replayed(cfg *config.Config, name string) (replay, bool) {
	found, ok := a.kept(cfg).Replays[name]
	if !ok {
		return replay{}, false
	}
	found.Body, ok = a.body(cfg, replayBodies, name)
	return found, ok
}

// The answer of the responses API kept under the id, with what it said
func (a *API) stored(cfg *config.Config, id string) (*answered, bool) {
	found, ok := a.kept(cfg).Responses[id]
	if !ok {
		return nil, false
	}
	found.Body, ok = a.body(cfg, responseBodies, id)
	return found, ok
}

// Lets go of the files of the folder that hold what an answer said which is kept no more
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

// File of the profile that holds what the API keeps of it
func statePath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "api", "state.json")
}

// Reads what is kept of the profile, nothing for a profile nothing was kept of yet. Called with the state held
func (a *API) load(cfg *config.Config) *kept {
	out := &kept{}
	if data, err := os.ReadFile(statePath(cfg)); err == nil {
		json.Unmarshal(data, out)
	}
	if out.Conversations == nil {
		out.Conversations = map[string]conversation{}
	}
	if out.Replays == nil {
		out.Replays = map[string]replay{}
	}
	if out.Responses == nil {
		out.Responses = map[string]*answered{}
	}
	// An answer kept for a request sent again is kept a day, after which the same request is one to answer again
	for name, found := range out.Replays {
		if time.Since(found.At) > replayKept {
			delete(out.Replays, name)
		}
	}
	return out
}

// Reads what is kept of the profile
func (a *API) kept(cfg *config.Config) *kept {
	a.state.Lock()
	defer a.state.Unlock()
	return a.load(cfg)
}

// Changes what is kept of the profile and writes it at once, whole, so a reader never finds half of it
func (a *API) keep(cfg *config.Config, change func(state *kept)) error {
	a.state.Lock()
	defer a.state.Unlock()
	state := a.load(cfg)
	change(state)
	trim(state.Conversations, conversationLimit, func(c conversation) time.Time { return c.At })
	trim(state.Replays, replayLimit, func(r replay) time.Time { return r.At })
	// What each new answer said goes into its own file, and the files of the answers that went are let go of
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

// Drops the oldest of what is kept past the most that is kept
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
