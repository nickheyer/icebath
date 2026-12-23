package terminal

import (
	"path/filepath"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

const (
	// Retention period and number of saved session working folders kept per profile.
	folderAge = 30 * 24 * time.Hour
	folderMax = 512
)

// savedFolder is a session's last working folder as saved on disk.
type savedFolder struct {
	Dir   string    `json:"dir"`
	Saved time.Time `json:"saved"`
}

// foldersPath returns the file holding the saved working folders of cfg's profile's sessions.
func foldersPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "terminal", "folders.json")
}

// keepsFolders reports whether cfg's sessions save their working folder across restarts: only for the backend on this computer, where a
// saved folder can be checked before it is trusted. A sandbox or remote folder cannot be vouched for from here, and a stale one would
// break every command of the session instead of falling back. A hosted profile writes nothing on this computer.
func (t *Terminal) keepsFolders(cfg *config.Config) bool {
	if _, hosted := Hosted(cfg); hosted {
		return false
	}
	backend, err := t.Configured(cfg)
	return err == nil && !backend.Remote && !backend.Container
}

// usableFolder reports whether a saved folder can still be entered on this computer.
func usableFolder(dir string) bool {
	return dir != "" && filepath.IsAbs(dir) && fsx.IsDir(dir)
}

// saveFolder records dir as session's working folder in cfg's profile, so the session resumes there after icebath restarts or after the
// session was closed. Records older than folderAge, and the oldest beyond folderMax, are dropped.
func saveFolder(cfg *config.Config, session, dir string) {
	if session == "" || !profileLive(cfg) {
		return
	}
	path := foldersPath(cfg)
	if err := fsx.MakeUserDir(filepath.Dir(path), 0o700); err != nil {
		log.Debug().Err(err).Msg("Could not create the folder for saved session working folders")
		return
	}
	err := fsx.UpdateJSON(path, 0o600, func(saved *map[string]savedFolder) error {
		if *saved == nil {
			*saved = map[string]savedFolder{}
		}
		now := time.Now()
		(*saved)[session] = savedFolder{Dir: dir, Saved: now}
		ids := make([]string, 0, len(*saved))
		for id, record := range *saved {
			if now.Sub(record.Saved) > folderAge {
				delete(*saved, id)
				continue
			}
			ids = append(ids, id)
		}
		if len(ids) > folderMax {
			slices.SortFunc(ids, func(a, b string) int { return (*saved)[a].Saved.Compare((*saved)[b].Saved) })
			for _, id := range ids[:len(ids)-folderMax] {
				delete(*saved, id)
			}
		}
		return nil
	})
	if err != nil {
		log.Debug().Err(err).Str("session", session).Msg("Could not save the session's working folder")
	}
}

// savedFolders reads the saved working folders of cfg's profile, keyed by session.
func savedFolders(cfg *config.Config) map[string]savedFolder {
	saved, err := fsx.ReadJSON[map[string]savedFolder](foldersPath(cfg))
	if err != nil {
		return nil
	}
	return saved
}

// restoreFolder returns the working folder session last used, from before icebath restarted or before its conversation continued in it
// after compression: its own saved folder, else the newest earlier session of its compression chain that has one. A folder that can no
// longer be entered is skipped. A folder taken from an earlier session is saved for session too.
func (t *Terminal) restoreFolder(cfg *config.Config, session string) string {
	if session == "" || !t.keepsFolders(cfg) {
		return ""
	}
	saved := savedFolders(cfg)
	if record, ok := saved[session]; ok && usableFolder(record.Dir) {
		return record.Dir
	}
	for _, earlier := range t.earlier(cfg, session) {
		dir := t.recorded(cfg, earlier)
		if dir == "" {
			dir = saved[earlier].Dir
		}
		if usableFolder(dir) {
			saveFolder(cfg, session, dir)
			return dir
		}
	}
	return ""
}

// forgetFolder drops the working folder saved on disk for session, so a session whose commands moved to another backend does not
// restore it later.
func forgetFolder(cfg *config.Config, session string) {
	if session == "" || !profileLive(cfg) {
		return
	}
	if _, saved := savedFolders(cfg)[session]; !saved {
		return
	}
	err := fsx.UpdateJSON(foldersPath(cfg), 0o600, func(saved *map[string]savedFolder) error {
		delete(*saved, session)
		return nil
	})
	if err != nil {
		log.Debug().Err(err).Str("session", session).Msg("Could not forget the session's saved working folder")
	}
}

// recorded returns the working folder recorded in memory for session, or "".
func (t *Terminal) recorded(cfg *config.Config, session string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.folders[sessionKey(cfg, session)]
}

// recordFolder sets session's working folder, as a folder of the backend named backend, saving it for later when cfg keeps folders and
// it changed.
func (t *Terminal) recordFolder(cfg *config.Config, session, backend, dir string) {
	key := sessionKey(cfg, session)
	t.mu.Lock()
	changed := t.folders[key] != dir
	t.folders[key] = dir
	t.placed[key] = backend
	t.seeded[key] = true
	t.mu.Unlock()
	if changed && t.keepsFolders(cfg) {
		saveFolder(cfg, session, dir)
	}
}
