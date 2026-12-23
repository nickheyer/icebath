package terminal

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Maximum wait time for acquiring the snapshot store file lock.
const snapshotsLock = 10 * time.Second

// Snapshots persists cloud backend filesystem snapshot IDs by environment key in the profile directory.
type Snapshots struct {
	path string
}

// NewSnapshots creates a snapshot store at the named file in the profile directory.
func NewSnapshots(cfg *config.Config, name string) Snapshots {
	return Snapshots{path: filepath.Join(cfg.ProfileDir(cfg.Profile()), name)}
}

// Get returns the stored snapshot ID for key, or "" if none.
func (s Snapshots) Get(key string) string {
	return s.read()[key]
}

// Set stores id for key.
func (s Snapshots) Set(key, id string) error {
	return s.update(func(ids map[string]string) { ids[key] = id })
}

// Delete removes the snapshot for key if id is empty or matches the current value.
func (s Snapshots) Delete(key, id string) error {
	return s.update(func(ids map[string]string) {
		if current, ok := ids[key]; ok && (id == "" || current == id) {
			delete(ids, key)
		}
	})
}

// All returns a copy of all stored snapshot IDs by key.
func (s Snapshots) All() map[string]string {
	return s.read()
}

// read loads snapshot IDs from disk, returning an empty map if unreadable.
func (s Snapshots) read() map[string]string {
	ids := map[string]string{}
	if data, err := os.ReadFile(s.path); err == nil {
		var stored map[string]any
		if json.Unmarshal(data, &stored) == nil {
			for key, value := range stored {
				if id, ok := value.(string); ok {
					ids[key] = id
				}
			}
		}
	}
	return ids
}

// update applies change to the snapshot store under a cross-process file lock.
func (s Snapshots) update(change func(map[string]string)) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	if unlock, err := fsx.Lock(context.Background(), s.path+".lock", snapshotsLock); err != nil {
		log.Warn().Str("path", s.path).Err(err).Msg("Updating snapshot store without its lock")
	} else {
		defer unlock()
	}
	ids := s.read()
	before := maps.Clone(ids)
	change(ids)
	if maps.Equal(ids, before) {
		return nil
	}
	data, err := json.MarshalIndent(ids, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(s.path, data, 0o644)
}
