package backup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// mark records the latest restore timestamp and scope so sibling icebath processes can reload state.
type mark struct {
	At       int64    `json:"at"`
	Profiles []string `json:"profiles,omitempty"`
	Shared   bool     `json:"shared,omitempty"`
	PID      int      `json:"pid"`
}

// markPath returns the path to the cross-process restore marker file.
func (b *Backup) markPath() string {
	return filepath.Join(b.own(), "restored.json")
}

// readMark reads and parses the restore marker file, returning false if missing or invalid.
func (b *Backup) readMark() (mark, bool) {
	data, err := os.ReadFile(b.markPath())
	if err != nil {
		return mark{}, false
	}
	var m mark
	if json.Unmarshal(data, &m) != nil || m.At == 0 {
		return mark{}, false
	}
	return m, true
}

// markRestored writes a restore marker for sibling processes and updates this process's seen timestamp.
func (b *Backup) markRestored(scope Scope) {
	m := mark{At: time.Now().UnixNano(), Profiles: scope.Profiles, Shared: scope.Shared, PID: os.Getpid()}
	data, err := json.Marshal(m)
	if err == nil {
		err = fsx.Write(b.markPath(), data, 0o600)
	}
	if err != nil {
		log.Warn().Err(err).Msg("Failed to notify other running icebath processes about restore, so they reload the files when they restart")
		return
	}
	b.mu.Lock()
	b.seen, b.marked = m.At, true
	b.mu.Unlock()
}

// takeUp reloads state if another icebath process completed a restore since the last check.
// The initial call records the baseline timestamp without triggering a reload.
func (b *Backup) takeUp() {
	m, ok := b.readMark()
	b.mu.Lock()
	first := !b.marked
	b.marked = true
	if !ok || m.At <= b.seen {
		b.mu.Unlock()
		return
	}
	b.seen = m.At
	b.mu.Unlock()
	if first {
		return
	}
	b.restored(Scope{Profiles: m.Profiles, Shared: m.Shared})
}

// restored notifies all Restorer registrants and reloads affected config scopes.
func (b *Backup) restored(scope Scope) {
	for _, restorer := range capable[Restorer](&b.Registry) {
		if err := restorer.Restored(scope); err != nil {
			log.Warn().Err(err).Strs("profiles", scope.Profiles).Bool("shared", scope.Shared).
				Msg("Feature failed to reload restored files, and it reloads them when it restarts")
		}
	}
	b.reread(scope)
}

// reread clears the cached profile settings of scope, and loads the shared settings again when scope holds them, so both are read
// from the restored files.
func (b *Backup) reread(scope Scope) {
	for _, name := range scope.Profiles {
		b.config.Forget(name)
	}
	if scope.Shared {
		if err := b.config.Load(); err != nil {
			log.Warn().Err(err).Msg("Failed to reload shared settings after restore")
		}
	}
}

// release asks all Restorer registrants to close open handles for scope before overwriting files.
func (b *Backup) release(scope Scope) error {
	var failed error
	for _, restorer := range capable[Restorer](&b.Registry) {
		if err := restorer.Release(scope); err != nil && failed == nil {
			failed = err
		}
	}
	return failed
}
