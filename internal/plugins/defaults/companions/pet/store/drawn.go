package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// DrawnRecord is the file in the pets' folder that saves how each profile's windows last drew the pet.
const DrawnRecord = "drawn.json"

// Drawing is how a window last drew a profile's pet: the pet's name, the method the settings ask for, the method the window used, the
// methods its terminal supports, and the terminal's name.
type Drawing struct {
	Name     string    `json:"name"`
	Asked    string    `json:"asked"`
	Drawn    string    `json:"drawn"`
	Draws    []string  `json:"draws"`
	Terminal string    `json:"terminal"`
	At       time.Time `json:"at"`
}

// Drew saves how one of the profile's windows drew the pet.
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

// Drawn returns how one of the profile's windows last drew the pet. It reports false when none did.
func (s *Store) Drawn(profile string) (Drawing, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	drawing, ok := s.drawings()[profile]
	return drawing, ok
}

// drawings returns how the windows drew the pet, by profile. It returns an empty map when the record is missing or invalid.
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
