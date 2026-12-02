package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// File of how the windows of each profile last drew the pet, below the folder of the pets
const DrawnRecord = "drawn.json"

// How a window last drew the pet of a profile
type Drawing struct {
	// Pet drawn, the way the settings ask for, the way the window drew it, and the ways its terminal was found to draw
	Name  string   `json:"name"`
	Asked string   `json:"asked"`
	Drawn string   `json:"drawn"`
	Draws []string `json:"draws"`
	// Terminal the window runs in, as it is named
	Terminal string    `json:"terminal"`
	At       time.Time `json:"at"`
}

// Keeps how a window of the profile drew the pet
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

// How a window of the profile last drew the pet, false when none did
func (s *Store) Drawn(profile string) (Drawing, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	drawing, ok := s.drawings()[profile]
	return drawing, ok
}

// The record of how the windows drew the pet, by profile; empty when there is none or it does not read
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
