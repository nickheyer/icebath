package models

import (
	"bytes"
	"encoding/json"
	"os"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// What one profile's caches hold in memory, beside the files they keep in its folder
type state struct {
	dir string
	dev registry

	mu sync.Mutex
	// Models listings of endpoints by address and key, with when they were read
	endpoints map[endpointKey]endpointRows
	// Kind of server found at the root of a local address, and when
	servers map[string]verdict
	// Hosts a probe timed out connecting to, and when
	blackholed map[string]time.Time
	// Context windows local servers reported, and when
	probes map[probeKey]probeHit
	// Models and endpoints already warned of as falling back to the default window
	defaulted map[string]bool
	// Windows found for routes, and when
	windows map[windowKey]windowHit
	// Account usage readings and their refreshes, by slot
	usage map[usageKey]*usageSlot
	// Online catalog as last read, from its file and when that was written, and the addresses failing to answer until when
	manifest      map[string]any
	manifestAt    time.Time
	manifestRetry map[string]time.Time
	// Catalogs the per-kind entries of models.catalog.providers point at, by address, and when each was read
	overrides map[string]heldManifest
	// Refreshes running in the background, by what they refresh
	refreshing map[string]bool

	// Writes of the context window cache and of the model list cache, one at a time in this process
	contexts sync.Mutex
	catalogs sync.Mutex

	// The online catalog and the model list cache as their files last held them, decoded once for each version of the file
	manifestFile fileMemo[map[string]any]
	catalogFile  fileMemo[map[string]any]
	// Lists of models read from providers now, by provider, credential and whether the read was asked for, so two callers at once read
	// once and a list that came back empty is kept a minute before it is asked for again
	lists Reads[Catalog]
}

func newState(dir string) *state {
	return &state{dir: dir, dev: registry{warned: map[string]bool{}}, endpoints: map[endpointKey]endpointRows{}, servers: map[string]verdict{},
		blackholed: map[string]time.Time{}, probes: map[probeKey]probeHit{}, defaulted: map[string]bool{}, windows: map[windowKey]windowHit{},
		usage: map[usageKey]*usageSlot{}, manifestRetry: map[string]time.Time{}, overrides: map[string]heldManifest{}, refreshing: map[string]bool{}}
}

// A catalog as it was read, and when
type heldManifest struct {
	data map[string]any
	at   time.Time
}

// Starts the refresh named unless one runs, freeing the name once it returns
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

// JSON object a file holds, nil when it is missing or holds something else
func readJSON(path string) map[string]any {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return decodeJSON(raw)
}

// JSON object the bytes hold, nil when they hold something else
func decodeJSON(raw []byte) map[string]any {
	var data map[string]any
	if json.Unmarshal(bytes.TrimPrefix(raw, []byte("\uFEFF")), &data) != nil {
		return nil
	}
	return data
}

// Changes a cache file of entries under its lock, so two processes never write over each other: fresh gives the entries of the file
// kept as they are, then the one given is set. A file that does not read as JSON is begun again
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
