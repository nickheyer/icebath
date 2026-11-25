package room

import "github.com/rs/zerolog/log"

// Lets go of the file of the rooms and of what was read of it, so a restore can write over it: the next use opens the file then there,
// reading this installation's id and key from it again
func (s *Store) Unload() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.authority, s.secret = "", nil
	if s.db == nil {
		return nil
	}
	db := s.db
	s.db = nil
	if _, err := db.Exec("PRAGMA wal_checkpoint(PASSIVE)"); err != nil {
		log.Debug().Err(err).Msg("The write-ahead log of the rooms was not passed into their file before a restore")
	}
	return db.Close()
}
