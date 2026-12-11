package room

import "github.com/rs/zerolog/log"

// Unload releases the database handle and cached state so a restore can overwrite the database file.
func (s *Store) Unload() error {
	s.unfeed()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.authority, s.secret = "", nil
	if s.db == nil {
		return nil
	}
	db := s.db
	s.db = nil
	if _, err := db.Exec("PRAGMA wal_checkpoint(PASSIVE)"); err != nil {
		log.Debug().Err(err).Msg("Failed to checkpoint the rooms write-ahead log before restore")
	}
	return db.Close()
}
