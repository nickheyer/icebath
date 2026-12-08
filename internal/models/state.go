package models

import (
	"bytes"
	"encoding/json"
	"os"
	"sync"
	"time"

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

	// listings holds the provider listings read now, so two callers at once read once and a failed read stands a minute.
	listings Reads[listingRead]
	// listingFile and learnedFile are the listing and learned-facts cache files as last decoded.
	listingFile fileMemo[map[string]keptListing]
	learnedFile fileMemo[map[string]map[string]learnedModel]
}

func newState(dir string) *state {
	return &state{dir: dir, warned: map[string]bool{}, servers: map[string]verdict{}, blackholed: map[string]time.Time{},
		probes: map[probeKey]probeHit{}, defaulted: map[string]bool{}, windows: map[windowKey]windowHit{}, usage: map[usageKey]*usageSlot{},
		refreshing: map[string]bool{}}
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
