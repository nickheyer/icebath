package memory

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// writtenPath returns the path to written.json, which stores per-entry creation timestamps.
func (s *Store) writtenPath() string {
	return filepath.Join(s.Dir, "written.json")
}

// Written returns a map of "<target>:<fingerprint>" to write timestamps, or an empty map if unreadable.
func (s *Store) Written() map[string]time.Time {
	out := map[string]time.Time{}
	data, err := os.ReadFile(s.writtenPath())
	if err != nil {
		return out
	}
	var stamps map[string]time.Time
	if json.Unmarshal(data, &stamps) == nil {
		for key, at := range stamps {
			out[key] = at
		}
	}
	return out
}

// WrittenAt returns the recorded creation timestamp for an entry in target, or false if unknown.
func (s *Store) WrittenAt(target, entry string) (time.Time, bool) {
	at, ok := s.Written()[target+":"+fingerprint(entry)]
	return at, ok
}

// stamp updates written.json under its own lock with timestamps for fresh entries, preserving existing timestamps
// and backfilling unknown entries with before. Errors are logged and ignored so note writes never fail here.
func (s *Store) stamp(ctx context.Context, target string, entries, fresh []string, before time.Time) {
	release, err := fsx.Lock(ctx, s.writtenPath()+".lock", lockWait)
	if err != nil {
		log.Debug().Err(err).Msg("memory: failed to lock written timestamps")
		return
	}
	defer release()
	stamps := s.Written()
	prefix, now := target+":", time.Now().UTC()
	held := map[string]bool{}
	for _, entry := range entries {
		key := prefix + fingerprint(entry)
		held[key] = true
		switch _, known := stamps[key]; {
		case slices.Contains(fresh, entry):
			stamps[key] = now
		case !known:
			stamps[key] = before.UTC()
		}
	}
	for key := range stamps {
		if strings.HasPrefix(key, prefix) && !held[key] {
			delete(stamps, key)
		}
	}
	data, err := json.MarshalIndent(stamps, "", "  ")
	if err == nil {
		err = fsx.Replace(s.writtenPath(), data, 0o600)
	}
	if err != nil {
		log.Debug().Err(err).Msg("memory: failed to save written timestamps")
	}
}
