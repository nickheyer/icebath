package models

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// state is what one profile's caches keep in memory, beside the files they keep in its folder.
type state struct {
	dir string

	mu sync.Mutex
	// warned records the override values and catalog_provider settings already warned of as unusable.
	warned map[string]bool
	// servers maps the root of a local address to the kind of server found there, and when.
	servers map[string]verdict
	// blackholed maps a host to when a probe of it timed out connecting.
	blackholed map[string]time.Time
	// probes maps a model on a server to the facts the server stated of it, and when.
	probes map[probeKey]probeHit
	// defaulted records the models and endpoints already warned of as falling back to the default window.
	defaulted map[string]bool
	// windows maps a route to the window found for it, and when.
	windows map[windowKey]windowHit
	// usage maps an account slot to its usage readings and their refreshes.
	usage map[usageKey]*usageSlot
	// refreshing records the background refreshes that run, by what they refresh.
	refreshing map[string]bool
	// forgotten maps the start of the listing keys that Forget dropped, empty for every key, to when it dropped them, so a read that
	// started before then does not keep its rows.
	forgotten map[string]time.Time

	// listings holds the provider listings read now, so two callers at once read once and a failed read stands a minute.
	listings Reads[listingRead]
	// programs holds what the program of each route that runs one resolves to on this computer and the versions of its sign-in files, for
	// two seconds
	programs Reads[[]string]
	// listingFile and learnedFile are the listing and learned-facts cache files as last decoded.
	listingFile fileMemo[map[string]keptListing]
	learnedFile fileMemo[map[string]map[string]learnedModel]
}

func newState(dir string) *state {
	return &state{dir: dir, warned: map[string]bool{}, servers: map[string]verdict{}, blackholed: map[string]time.Time{},
		probes: map[probeKey]probeHit{}, defaulted: map[string]bool{}, windows: map[windowKey]windowHit{}, usage: map[usageKey]*usageSlot{},
		refreshing: map[string]bool{}, forgotten: map[string]time.Time{}}
}

// forgottenKept is how long a mark of Forget is kept, well past the longest read of a listing that it may have to stop from keeping rows.
const forgottenKept = 10 * time.Minute

// markForgotten marks the listing keys that start with the prefix as dropped now, every key for an empty prefix.
func (s *state) markForgotten(prefix string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for kept, at := range s.forgotten {
		if now.Sub(at) >= forgottenKept {
			delete(s.forgotten, kept)
		}
	}
	s.forgotten[prefix] = now
}

// forgotSince reports whether Forget dropped the listing key at the moment or after it.
func (s *state) forgotSince(key string, moment time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for prefix, at := range s.forgotten {
		if strings.HasPrefix(key, prefix) && !at.Before(moment) {
			return true
		}
	}
	return false
}

// forgetServer forgets what the probes of the server at the address found: that its host timed out connecting, the kind of server found
// there, kept here and in the file other processes read, and the facts it stated about each model. The next probe asks the server again.
func (s *state) forgetServer(base string) {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return
	}
	root := serverRoot(base)
	s.mu.Lock()
	// A probe of the kind of server keys its host with localhost written as 127.0.0.1, a read of the models path as the address writes it
	delete(s.blackholed, hostKey(base))
	delete(s.blackholed, hostKey(root))
	delete(s.servers, root)
	for key := range s.probes {
		if serverRoot(key.base) == root {
			delete(s.probes, key)
		}
	}
	s.mu.Unlock()
	path := s.file(probeCache)
	if _, err := os.Stat(path); err != nil {
		return
	}
	found := "server_type:" + root
	err := fsx.Update(path, 0o600, func(old []byte) ([]byte, error) {
		data := decodeJSON(old)
		if _, held := data[found]; !held {
			return old, nil
		}
		delete(data, found)
		return json.Marshal(data)
	})
	if err != nil {
		log.Debug().Err(err).Msg("A local server probe could not be forgotten")
	}
}

// background starts the named refresh unless one runs, and frees the name when it returns.
func (s *state) background(name string, refresh func()) {
	s.mu.Lock()
	if s.refreshing[name] {
		s.mu.Unlock()
		return
	}
	s.refreshing[name] = true
	s.mu.Unlock()
	go func() {
		defer func() {
			s.mu.Lock()
			delete(s.refreshing, name)
			s.mu.Unlock()
		}()
		refresh()
	}()
}

func writeJSON(path string, data any) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return fsx.Write(path, raw, 0o600)
}

// readJSON returns the JSON object in a file. It is nil when the file is missing or has something else.
func readJSON(path string) map[string]any {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return decodeJSON(raw)
}

// decodeJSON returns the JSON object in the bytes. It is nil when they have something else.
func decodeJSON(raw []byte) map[string]any {
	var data map[string]any
	if json.Unmarshal(bytes.TrimPrefix(raw, []byte("\uFEFF")), &data) != nil {
		return nil
	}
	return data
}

// updateCache changes a cache file of entries under its lock, so two processes never write over each other. fresh tells which entries of
// the file stay, then the given entry is set. A file that is not valid JSON is started again.
func updateCache(path string, fresh func(entry map[string]any) bool, key string, value map[string]any) error {
	return fsx.Update(path, 0o600, func(old []byte) ([]byte, error) {
		data := map[string]any{}
		for name, raw := range decodeJSON(old) {
			if entry, ok := raw.(map[string]any); ok && fresh(entry) {
				data[name] = entry
			}
		}
		data[key] = value
		return json.Marshal(data)
	})
}
