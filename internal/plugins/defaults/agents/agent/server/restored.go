package server

import (
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/checkpoints"
	"github.com/nickheyer/icebath/v2/internal/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Note telling the session of the checkpoints put back in its folder since its last turn, by whatever session, profile or process: what
// each put back, the files it read there no longer taken as read. Empty when none was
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
		if len(paths) == 0 {
			lines = append(lines, "Every file of "+restore.Folder+" was put back as checkpoint "+restore.To+" had it.")
			continue
		}
		lines = append(lines, "These files were put back as checkpoint "+restore.To+" had them: "+strs.AndMore(paths, 10)+".")
	}
	return "[System note: files of this session's folder changed outside this conversation. " + strings.Join(lines, " ") +
		" Read them again before you change them.]"
}
