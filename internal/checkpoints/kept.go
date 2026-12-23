package checkpoints

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// keptDir stores records for background commands that continue running after their tool call returns.
const keptDir = "kept"

// held tracks a background command still running after its tool call returned, storing its working directory, pre-command baseline,
// session ID, tool call ID, and creation timestamp.
type held struct {
	Dir      string   `json:"dir"`
	Baseline Baseline `json:"baseline"`
	Session  string   `json:"session"`
	Call     string   `json:"call"`
	At       float64  `json:"at"`
}

// heldPath returns the record file path for a background command started by session and call.
func (s *Store) heldPath(session, call string) string {
	sum := sha256.Sum256([]byte(session + "\x00" + call))
	return filepath.Join(s.store(), keptDir, hex.EncodeToString(sum[:])[:16]+".json")
}

// Keep persists the baseline for a background command so Ended can record its file changes when it finishes, even in a later process.
// Concurrent edits during the command are attributed to it, matching foreground commands. Records older than markAge are dropped without
// recording. Only mark-backed baselines survive garbage collection, so baselines without a mark folder or call ID are settled immediately.
func (s *Store) Keep(dir string, baseline Baseline, session, call string) {
	if !s.enabled || baseline.Tree == "" {
		s.Discard(baseline)
		return
	}
	wd := fsx.Written(dir)
	release, err := lock(context.Background(), s.base)
	if err != nil {
		log.Debug().Str("directory", wd).Err(err).Msg("Failed to save background command baseline")
		s.Discard(baseline)
		return
	}
	defer release()
	s.expireHeld()
	if s.folder(baseline) == "" || call == "" {
		s.recordSince(wd, baseline)
		return
	}
	data, err := json.Marshal(held{Dir: wd, Baseline: baseline, Session: session, Call: call, At: now()})
	if err == nil {
		err = fsx.Write(s.heldPath(session, call), data, 0o600)
	}
	if err != nil {
		// Record changes made so far immediately since the command cannot be tracked after returning.
		log.Debug().Str("directory", wd).Err(err).Msg("Failed to save background command baseline")
		s.recordSince(wd, baseline)
	}
}

// Ended records file changes made by the background command for session and call and removes its record.
// If a subagent transferred the job to another session, session may lack the original record, so Ended falls back to matching records
// for call where running reports the originating session is no longer running it.
func (s *Store) Ended(session, call string, running func(session string) bool) {
	if !s.enabled || call == "" || !s.made() {
		return
	}
	release, err := lock(context.Background(), s.base)
	if err != nil {
		log.Debug().Str("session", session).Err(err).Msg("Failed to record background command changes")
		return
	}
	defer release()
	s.expireHeld()
	records := s.records()
	var ended []held
	for _, h := range records {
		if h.Session == session && h.Call == call {
			ended = append(ended, h)
		}
	}
	if len(ended) == 0 {
		for _, h := range records {
			if h.Call == call && !running(h.Session) {
				ended = append(ended, h)
			}
		}
	}
	for _, h := range ended {
		s.settleHeld(h)
	}
}

// Forgo settles background command records for an ended session. Stopped commands with missed exits are settled immediately,
// while commands still running (reported by running) retain their records until they finish.
func (s *Store) Forgo(session string, running func(call string) bool) {
	if !s.enabled || !s.made() {
		return
	}
	release, err := lock(context.Background(), s.base)
	if err != nil {
		log.Debug().Str("session", session).Err(err).Msg("Failed to settle session background commands")
		return
	}
	defer release()
	s.expireHeld()
	for _, h := range s.records() {
		if h.Session == session && !running(h.Call) {
			s.settleHeld(h)
		}
	}
}

// settleHeld records changes since h.Baseline and removes its record and mark under the store lock.
func (s *Store) settleHeld(h held) {
	os.Remove(s.heldPath(h.Session, h.Call))
	if fsx.IsDir(h.Dir) {
		s.recordSince(h.Dir, h.Baseline)
		return
	}
	s.Discard(h.Baseline)
}

// records returns all valid background command records under the store lock.
func (s *Store) records() []held {
	out, _ := s.kept()
	return out
}

// kept reads the background records directory under the store lock and separates valid records from invalid or stray files
// (such as unparseable JSON, missing required fields, invalid git object hashes, or leftover temp files). Corrupt records are skipped
// so untrusted values never reach git or file removal.
func (s *Store) kept() (records []held, damaged []string) {
	dir := filepath.Join(s.store(), keptDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil
	}
	objectPattern := objectName()
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		var h held
		err := errors.New("not a record")
		if strings.HasSuffix(entry.Name(), ".json") {
			var data []byte
			if data, err = os.ReadFile(path); err == nil {
				err = json.Unmarshal(data, &h)
			}
		}
		if err != nil || !filepath.IsAbs(h.Dir) || h.Call == "" || !objectPattern.MatchString(h.Baseline.Tree) || s.folder(h.Baseline) == "" {
			damaged = append(damaged, path)
			continue
		}
		records = append(records, h)
	}
	return records, damaged
}

// expireHeld removes background command records and marks older than markAge under the store lock without recording changes,
// along with aged invalid files in the records directory.
func (s *Store) expireHeld() {
	cutoff := time.Now().Add(-markAge)
	records, damaged := s.kept()
	for _, h := range records {
		if h.At < float64(cutoff.UnixNano())/1e9 {
			os.Remove(s.heldPath(h.Session, h.Call))
			s.Discard(h.Baseline)
		}
	}
	for _, path := range damaged {
		if info, err := os.Lstat(path); err == nil && info.ModTime().Before(cutoff) {
			if err := os.Remove(path); err != nil {
				log.Debug().Err(err).Str("record", path).Msg("Could not remove corrupt background command record")
			}
		}
	}
}
