package server

import (
	"path"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// archiveEnv returns the tool environment of r's session that decides where a prune or compaction archives the tool output it
// shortens and how read_file reaches the archive: host files, a sandbox the profile cache is published into, or a hosted profile that
// keeps nothing on this machine.
func (a *Agent) archiveEnv(r *run, settings *config.Config) *tools.Env {
	env := &tools.Env{Config: settings}
	if a.terminal == nil {
		return env
	}
	env.Cwd, _ = a.located(r)
	env.Visible = func(host string) string { return a.terminal.Visible(settings, host) }
	env.Sandbox = a.terminal.Sandbox(settings, r.sessionID(), env.Cwd)
	return env
}

// hostArchive returns the file on this machine an archive pointer names: the pointer itself when it is a host path, and the same
// archive in the profile's cache/pruned folder when the pointer is the path a sandbox's read_file opens it by.
func hostArchive(cfg *config.Config, pointer string) string {
	if !strings.Contains(pointer, tools.PrunedMarker) || tools.Archived(cfg, pointer) != "" {
		return filepath.FromSlash(pointer)
	}
	mapped := filepath.Join(cfg.ProfileDir(cfg.Profile()), filepath.FromSlash(tools.PrunedDir), path.Base(pointer))
	if tools.Archived(cfg, mapped) != "" {
		return mapped
	}
	return filepath.FromSlash(pointer)
}
