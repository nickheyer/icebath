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

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// File beside the notes that keeps when each entry was written, by its file and fingerprint, so the journey dates each entry by its own
// writing rather than by the last change of its file
func (s *Store) writtenPath() string {
	return filepath.Join(s.Dir, "written.json")
}

// When each entry of the notes was written, by its file and fingerprint as target:fingerprint; none for a record that can't be read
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

// When the entry of the target was written, false for one the record does not hold
func (s *Store) WrittenAt(target, entry string) (time.Time, bool) {
	at, ok := s.Written()[target+":"+fingerprint(entry)]
	return at, ok
}

// Keeps when each entry the target holds after a change was written: those the change wrote now, any other the record lacks at the time
// its file last changed before, as the journey dated it then; entries the target no longer holds are dropped. It holds the record's own
// lock, as the files of both targets write it, and never fails the change, which stands whatever becomes of the record
func (s *Store) stamp(ctx context.Context, target string, entries, fresh []string, before time.Time) {
	release, err := fsx.Lock(ctx, s.writtenPath()+".lock", lockWait)
	if err != nil {
		log.Debug().Err(err).Msg("memory: when the entries were written was not kept")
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
		log.Debug().Err(err).Msg("memory: when the entries were written was not kept")
	}
}
