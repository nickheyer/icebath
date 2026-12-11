package server

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// folderGone is the reply a session gets when its working folder no longer exists and could not be rebuilt or replaced.
const folderGone = "This session's folder %s is gone, so nothing ran. Restore the folder, or branch the session into an existing folder to continue."

// rebuildDir recreates the working folder of r's session when it is a worktree icebath recorded or git still registers and the folder
// was removed: at the same path, on its branch when that survived, else on a new branch from the repository's current commit. The
// folder is a path on this computer whatever backend runs the session's commands, so the rebuild does not depend on the backend. Before
// the new tree takes the deleted one's place, every sandbox that mounted the deleted folder is closed, so the next command starts one
// bound to the new folder. The session's watchers are told, also when another session's rebuild of the same tree finished first. It
// reports whether the folder exists again.
func (a *Agent) rebuildDir(ctx context.Context, r *run) bool {
	if a.worktrees == nil {
		return false
	}
	store, err := a.store()
	if err != nil {
		return false
	}
	id := r.sessionID()
	session, err := store.Get(ctx, id)
	if err != nil {
		return false
	}
	dir := session.GetDirectory()
	if dir == "" || !filepath.IsAbs(dir) || fsx.IsDir(dir) {
		return false
	}
	settings := a.settings(r)
	var unmount func(tree string)
	if a.terminal != nil {
		unmount = func(tree string) { a.terminal.Remount(ctx, settings, id, tree) }
	}
	tree, rebuilt := a.worktrees.Rebuild(settings, dir, id, unmount)
	if tree == "" || !fsx.IsDir(dir) {
		return false
	}
	if rebuilt {
		log.Info().Str("session", id).Str("tree", tree).Msg("Rebuilt the removed worktree of a session before its reply")
	}
	a.tell(r, "⚠ The removed worktree of this session was recreated at "+fsx.Tilde(tree)+".")
	return true
}

// goneFolder refuses a reply in dir, the working folder of a session, when it no longer exists on this machine after the repairs a
// reply starts with (rebuildDir, healDir), and returns nil when the session can work there. It refuses where commands would run in that
// folder: a backend sharing this computer's files, or a sandbox that mounts the working folder as its workspace. Any other sandbox or
// remote machine owns the paths its commands run in.
func (a *Agent) goneFolder(settings *config.Config, dir string) error {
	if dir == "" || !filepath.IsAbs(dir) || fsx.IsDir(dir) {
		return nil
	}
	if backend, _, local := a.placed(settings); !local && (backend.Mounts == nil || !backend.Mounts(settings, dir)) {
		return nil
	}
	return fmt.Errorf(folderGone, fsx.Tilde(dir))
}
