package sessions

import (
	"github.com/rs/zerolog/log"

	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
)

// Lets go of the file open when the settings name another one now, so the next read or write opens that one; nothing while they name the
// file open, or none can be read from them. A read or write of this process in flight keeps the file open until a later call finds none
func (s *store) follow() {
	path, err := s.file()
	if err != nil {
		return
	}
	s.mu.Lock()
	open := s.path
	moved := s.db != nil && open != "" && path != open
	s.mu.Unlock()
	if !moved || !s.gate.TryLock() {
		return
	}
	defer s.gate.Unlock()
	log.Info().Str("from", open).Str("to", path).Msg("The settings name another session database, which is opened from now on")
	if err := s.unload(); err != nil {
		log.Warn().Str("path", open).Err(err).Msg("The session database the settings no longer name did not close cleanly")
	}
}

// Lets go of the database, which a restore writes over or wrote over, and of the refusal of writes a file found replaced left, opening the
// file then there on the next use. Its write-ahead log is passed into it first while it is still the file opened. No read or write of this
// process is in flight meanwhile
func (s *store) LetGo() error {
	s.gate.Lock()
	defer s.gate.Unlock()
	return s.unload()
}

// Lets go of the database as LetGo does, the gate held alone
func (s *store) unload() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		s.halted = nil
		return nil
	}
	if s.halted == nil && s.mode == sqliteconfig.WAL {
		s.db.Exec("PRAGMA wal_checkpoint(PASSIVE)")
	}
	err := s.db.Close()
	s.db, s.halted = nil, nil
	s.opened++
	return err
}
