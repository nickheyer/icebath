package checkpoints

import (
	"path/filepath"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// File of the settings folder that keeps the restores of checkpoints, which every session working in a folder reads as its turns start
const restoresFile = "restores.json"

// Restores the record keeps, and for how long
const (
	restoresKept = 200
	restoresAge  = 7 * 24 * time.Hour
)

// A restore of checkpoint files into a folder, as every session working there learns of it
type Restore struct {
	// Folder put back, as the settings write it, and the checkpoint it went back to
	Folder string `json:"folder"`
	To     string `json:"to"`
	// File of the folder put back alone, empty for more; files a safe restore put back, relative to the folder, none when every file of
	// the folder went back
	File  string   `json:"file,omitempty"`
	Files []string `json:"files,omitempty"`
	// When it was made
	At time.Time `json:"at"`
}

// Paths the restore put back, each whole; none for every file of its folder
func (r Restore) Paths() []string {
	switch {
	case r.File != "":
		return []string{filepath.Join(r.Folder, r.File)}
	case len(r.Files) > 0:
		out := make([]string, len(r.Files))
		for i, rel := range r.Files {
			out[i] = filepath.Join(r.Folder, rel)
		}
		return out
	}
	return nil
}

// Keeps the restore where every session working in its folder finds it, whatever profile it runs on
func (s *Store) noteRestore(restore Restore) {
	if s.settings == "" {
		return
	}
	err := fsx.UpdateJSON(filepath.Join(s.settings, restoresFile), 0o600, func(kept *[]Restore) error {
		*kept = slices.DeleteFunc(append(*kept, restore), func(r Restore) bool { return time.Since(r.At) > restoresAge })
		if over := len(*kept) - restoresKept; over > 0 {
			*kept = (*kept)[over:]
		}
		return nil
	})
	if err != nil {
		log.Warn().Err(err).Msg("The restore of a checkpoint could not be kept for the other sessions of its folder")
	}
}

// Restores into the folder, or into a folder it lies in or that lies in it, made after the time given, oldest first
func RestoredSince(cfg *config.Config, folder string, since time.Time) []Restore {
	kept, err := fsx.ReadJSON[[]Restore](filepath.Join(cfg.Dir(), restoresFile))
	if err != nil || folder == "" {
		return nil
	}
	folder = fsx.Written(folder)
	var out []Restore
	for _, r := range kept {
		if r.At.After(since) && (fsx.Within(folder, r.Folder) || fsx.Within(r.Folder, folder)) {
			out = append(out, r)
		}
	}
	return out
}
