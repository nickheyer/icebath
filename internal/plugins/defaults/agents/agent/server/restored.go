package server

import (
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/checkpoints"
	"github.com/lotekrelay/icebath/v2/internal/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// restoredNote returns a system note listing files restored from checkpoints since the previous turn, files removed because
// they did not exist in the checkpoint, and files skipped under symlinks or mounts, invalidating cached reads.
func (a *Agent) restoredNote(r *run, settings *config.Config, session *sessionsv1.Session) string {
	r.mu.Lock()
	since := r.restored
	r.restored = time.Now()
	r.mu.Unlock()
	restores := checkpoints.RestoredSince(settings, session.GetDirectory(), since)
	if len(restores) == 0 {
		return ""
	}
	var lines []string
	for _, restore := range restores {
		paths := restore.Paths()
		a.tools.Outdated(settings, r.sessionID(), restore.Folder, paths)
		var gone []string
		for _, rel := range restore.Deleted {
			gone = append(gone, filepath.Join(restore.Folder, filepath.FromSlash(rel)))
		}
		// A safe restore lists the files it removed among those it restored, so each is named once, as removed.
		paths = slices.DeleteFunc(slices.Clone(paths), func(path string) bool { return slices.Contains(gone, path) })
		switch {
		case restore.File == "" && len(restore.Files) == 0:
			lines = append(lines, "Every file in "+restore.Folder+" was restored to checkpoint "+restore.To+".")
		case len(paths) > 0:
			lines = append(lines, "These files were restored to checkpoint "+restore.To+": "+strs.And(paths)+".")
		}
		if len(gone) > 0 {
			lines = append(lines, "These files were removed because the checkpoint does not hold them: "+strs.And(gone)+".")
		}
		var left []string
		for _, rel := range restore.Linked {
			left = append(left, filepath.Join(restore.Folder, filepath.FromSlash(rel)))
		}
		if len(left) > 0 {
			lines = append(lines, "These files were skipped because a symlink, junction, or mount point sits at or above them: "+
				strs.And(left)+".")
		}
	}
	return "[System note: files in this session's folder changed outside this conversation. " + strings.Join(lines, " ") +
		" Read them again before you change them.]"
}
