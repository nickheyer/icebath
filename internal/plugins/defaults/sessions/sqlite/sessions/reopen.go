package sessions

import sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"

// Lets go of the database, which a restore writes over or wrote over, and of the refusal of writes a file found replaced left, opening the
// file then there on the next use. Its write-ahead log is passed into it first while it is still the file opened
func (s *store) LetGo() error {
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
