package models

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// state stores in-memory caches and deduplication state for a single profile.
type state struct {
	dir string

	mu sync.Mutex
	// warned tracks invalid overrides and catalog_provider warnings already logged.
	warned map[string]bool
	// servers maps local endpoint roots to detected server types and timestamps.
	servers map[string]verdict
	// blackholed maps hosts to recent connection-timeout timestamps.
	blackholed map[string]time.Time
	// probes caches per-model probe results from local servers.
	probes map[probeKey]probeHit
	// defaulted tracks model/endpoint pairs already warned for using DefaultContext.
	defaulted map[string]bool
	// windows caches resolved context windows by route.
	windows map[windowKey]windowHit
	// usage maps account slots to usage readings and refresh state.
	usage map[usageKey]*usageSlot
	// refreshing tracks active background refreshes by key.
	refreshing map[string]bool
	// forgotten tracks Forget timestamps by key prefix to reject stale in-flight listing writes.
	forgotten map[string]time.Time

	// manifestRetry maps model catalog addresses to the time a failed fetch may be retried.
	manifestRetry map[string]time.Time
	// manifests deduplicates model catalog reads and holds parsed catalogs by address.
	manifests Reads[manifestRead]
	// listings deduplicates live provider listing fetches.
	listings Reads[listingRead]
	// programs caches resolved binary paths and credential file versions briefly.
	programs Reads[[]string]
	// listingFile and learnedFile memoize decoded cache files.
	listingFile fileMemo[map[string]keptListing]
	learnedFile fileMemo[map[string]map[string]learnedModel]
}

func newState(dir string) *state {
	return &state{dir: dir, warned: map[string]bool{}, servers: map[string]verdict{}, blackholed: map[string]time.Time{},
		probes: map[probeKey]probeHit{}, defaulted: map[string]bool{}, windows: map[windowKey]windowHit{}, usage: map[usageKey]*usageSlot{},
		refreshing: map[string]bool{}, forgotten: map[string]time.Time{}, manifestRetry: map[string]time.Time{}}
}

// forgottenKept is how long Forget timestamps are retained to reject stale in-flight listing writes.
const forgottenKept = 10 * time.Minute

// markForgotten records the current timestamp for prefix so older in-flight reads do not write back.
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

// forgotSince reports whether Forget cleared key at or after moment.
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

// forgetServer clears cached probes, server types, and blackhole entries for the server at base.
func (s *state) forgetServer(base string) {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return
	}
	root := serverRoot(base)
	s.mu.Lock()
	// Clear both raw and IPv4-normalized host keys used by /models and server probes.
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
		log.Debug().Err(err).Msg("Failed to clear local server probe cache")
	}
}

// background runs refresh asynchronously if an identically named refresh is not already active.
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

// readJSON reads and decodes a JSON object file, returning nil on missing or invalid files.
func readJSON(path string) map[string]any {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return decodeJSON(raw)
}

// decodeJSON decodes raw JSON bytes into a map, returning nil if invalid.
func decodeJSON(raw []byte) map[string]any {
	var data map[string]any
	if json.Unmarshal(bytes.TrimPrefix(raw, []byte("\uFEFF")), &data) != nil {
		return nil
	}
	return data
}

// updateCache atomically updates a JSON cache file, retaining only entries matching fresh.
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
