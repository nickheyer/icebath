package backup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// What the last restore of this computer wrote over, which every icebath takes up once: when it happened, as the mark of it, and what it
// wrote over
type mark struct {
	At       int64    `json:"at"`
	Profiles []string `json:"profiles,omitempty"`
	Shared   bool     `json:"shared,omitempty"`
	PID      int      `json:"pid"`
}

// File of the restore mark
func (b *Backup) markPath() string {
	return filepath.Join(b.own(), "restored.json")
}

// The restore mark as it stands, false when there is none or it does not read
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

// Tells every icebath of this computer that a restore of this one wrote over what the scope names, this one already having taken it up
func (b *Backup) markRestored(scope Scope) {
	m := mark{At: time.Now().UnixNano(), Profiles: scope.Profiles, Shared: scope.Shared, PID: os.Getpid()}
	data, err := json.Marshal(m)
	if err == nil {
		err = fsx.Write(b.markPath(), data, 0o600)
	}
	if err != nil {
		log.Warn().Err(err).Msg("Other icebaths on this computer could not be notified about a restore. They pick up its files after a restart")
		return
	}
	b.mu.Lock()
	b.seen, b.marked = m.At, true
	b.mu.Unlock()
}

// Takes up a restore another icebath of this computer made since this one last looked: every registrant that holds what it keeps is told
// what was written over. The first look only notes the mark, a restore made before this icebath started being taken up already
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

// Tells every registrant that holds what it keeps that a restore wrote over what the scope names
func (b *Backup) restored(scope Scope) {
	for _, restorer := range capable[Restorer](&b.Registry) {
		if err := restorer.Restored(scope); err != nil {
			log.Warn().Err(err).Strs("profiles", scope.Profiles).Bool("shared", scope.Shared).
				Msg("A feature could not reload files that a restore replaced. It reloads them when icebath restarts")
		}
	}
	// Settings read before are read again from the files restored
	for _, name := range scope.Profiles {
		b.config.Forget(name)
	}
	if scope.Shared {
		if err := b.config.Load(); err != nil {
			log.Warn().Err(err).Msg("Shared settings could not be reloaded after a restore")
		}
	}
}

// Has every registrant that holds what it keeps let go of what the scope names before a restore writes over it
func (b *Backup) release(scope Scope) error {
	var failed error
	for _, restorer := range capable[Restorer](&b.Registry) {
		if err := restorer.Release(scope); err != nil && failed == nil {
			failed = err
		}
	}
	return failed
}
