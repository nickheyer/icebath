package checkpoints

import (
	"path/filepath"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// restoresFile stores cross-session checkpoint restore records in the settings directory.
const restoresFile = "restores.json"

// Retention limits for restore records.
const (
	restoresKept = 200
	restoresAge  = 7 * 24 * time.Hour
)

// Restore records a checkpoint restore event for cross-session notifications.
type Restore struct {
	// Restored directory path and target checkpoint short hash.
	Folder string `json:"folder"`
	To     string `json:"to"`
	// Single restored file or relative paths restored in safe mode (empty when the entire directory was restored).
	File  string   `json:"file,omitempty"`
	Files []string `json:"files,omitempty"`
	// Relative paths deleted during restore because they were not in the checkpoint (scoped to File or Files when set).
	Deleted []string `json:"deleted,omitempty"`
	// Relative paths skipped during restore because a symlink, junction, or mount point sits at or above them.
	Linked []string `json:"linked,omitempty"`
	// Timestamp of the restore.
	At time.Time `json:"at"`
}

// Paths returns full paths of restored files, or nil when the entire directory was restored.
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

// noteRestore appends a restore record so other sessions in the same directory see it across profiles.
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
		log.Warn().Err(err).Msg("Could not record checkpoint restore for other sessions in the same directory")
	}
}

// RestoredSince returns restore records overlapping folder that occurred after since, oldest first.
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
