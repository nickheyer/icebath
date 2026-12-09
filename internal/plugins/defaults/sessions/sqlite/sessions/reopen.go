package sessions

import (
	"github.com/rs/zerolog/log"
)

// Lets go of the file open when the settings name another one now, so the next read or write opens that one. Nothing while they name the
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
	// The queued usage lands in the file before the store lets it go, and the next delta starts a new writer
	s.stopUsage(false)
	s.gate.Lock()
	defer s.gate.Unlock()
	// LetGo drops every fact the store learned about its files, the damage the process latched for them too, because a restore put a
	// verified file in their place
	s.mu.Lock()
	open := s.path
	s.mu.Unlock()
	unlatch(open)
	if path, err := s.file(); err == nil {
		unlatch(path)
	}
	return s.unload()
}

// Lets go of the database as LetGo does, the gate held alone
func (s *store) unload() error {
	err := s.shut()
	s.mu.Lock()
	s.halted = nil
	s.mu.Unlock()
	return err
}
