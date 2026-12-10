package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// DrawnRecord is the filename in the pets directory recording how each profile last rendered its pet.
const DrawnRecord = "drawn.json"

// Drawing records how a client rendered a profile's pet, including requested mode, actual method, supported protocols, and terminal.
type Drawing struct {
	Name     string    `json:"name"`
	Asked    string    `json:"asked"`
	Drawn    string    `json:"drawn"`
	Draws    []string  `json:"draws"`
	Terminal string    `json:"terminal"`
	At       time.Time `json:"at"`
}

// Drew records the rendering details for the given profile.
func (s *Store) Drew(profile string, drawing Drawing) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	drawings := s.drawings()
	drawing.At = time.Now()
	drawings[profile] = drawing
	data, err := json.MarshalIndent(drawings, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(filepath.Join(s.dir, DrawnRecord), append(data, '\n'), 0o644)
}

// Drawn returns the last recorded rendering details for the profile, or false if none exist.
func (s *Store) Drawn(profile string) (Drawing, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	drawing, ok := s.drawings()[profile]
	return drawing, ok
}

// drawings loads the per-profile rendering map, returning an empty map if missing or invalid.
func (s *Store) drawings() map[string]Drawing {
	drawings := map[string]Drawing{}
	if data, err := os.ReadFile(filepath.Join(s.dir, DrawnRecord)); err == nil && len(data) <= recordMost {
		json.Unmarshal(data, &drawings)
	}
	if drawings == nil {
		drawings = map[string]Drawing{}
	}
	return drawings
}
