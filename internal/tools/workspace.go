package tools

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Whether tools may run the project's own toolchain in the folder: it lies in a folder of the trusted folders setting, or in the git
// worktree of one of the folders the user works in, the folders of the sessions given, unless that worktree holds the home folder. The
// folder the server process started in is none of them, as a server many windows reach started in none of theirs
func Trusted(cfg *config.Config, root string, working ...string) bool {
	folders, _ := TrustedFolders(cfg)
	for _, folder := range folders {
		// A folder that is not a full path would trust the folder icebath started in
		if path := fsx.ExpandHome(folder); filepath.IsAbs(path) && Inside(root, path) {
			return true
		}
	}
	worktree := Worktree(root)
	if worktree == "" {
		return false
	}
	home, _ := os.UserHomeDir()
	for _, dir := range working {
		if own := Worktree(dir); own == worktree && (home == "" || !Inside(home, own)) {
			return true
		}
	}
	return false
}

// Folders of the trusted folders setting. false when it holds anything but a list of text, which then trusts nothing
func TrustedFolders(cfg *config.Config) ([]string, bool) {
	return Folders(cfg, toolsconfig.TrustedWorkspaces)
}

// Adds folders to the trusted folders setting, the one list of them. A folder the list trusts already, as it reads, is left out, and every
// item the list holds stays as it is written, a ${NAME} in it kept rather than what its variable holds. A setting that holds no list is
// replaced by the folders
func Trust(cfg *config.Config, folders ...string) error {
	trusted, listed := TrustedFolders(cfg)
	var list []any
	if listed {
		for _, item := range cfg.Items(toolsconfig.TrustedWorkspaces) {
			list = append(list, item.Raw)
		}
	}
	added := false
	for _, folder := range folders {
		if folder = strings.TrimSpace(folder); folder == "" || slices.Contains(trusted, folder) || slices.Contains(list, any(folder)) {
			continue
		}
		list, trusted, added = append(list, folder), append(trusted, folder), true
	}
	if !added {
		return nil
	}
	return cfg.Set(toolsconfig.TrustedWorkspaces, list)
}

// Entries of a setting that lists folders or patterns of them, empty ones left out. false when it holds anything but a list of text
func Folders(cfg *config.Config, key string) ([]string, bool) {
	var items []any
	switch list := cfg.Get(key).(type) {
	case nil:
	case []string:
		for _, folder := range list {
			items = append(items, folder)
		}
	case []any:
		items = list
	default:
		return []string{}, false
	}
	folders := []string{}
	for _, item := range items {
		folder, ok := item.(string)
		if !ok {
			return []string{}, false
		}
		if folder = strings.TrimSpace(folder); folder != "" {
			folders = append(folders, folder)
		}
	}
	return folders, true
}

// Absolute clean form of a path with a leading ~ expanded, links left as they are
func normal(path string) string {
	path = fsx.ExpandHome(path)
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return filepath.Clean(path)
}

// Whether the path is the folder or lies under it, links unresolved
func Inside(path, folder string) bool {
	return fsx.Within(normal(path), normal(folder))
}

// Nearest folder at or above the path holding a .git file or folder, empty when there is none
func Worktree(path string) string {
	dir := normal(path)
	if fsx.IsFile(dir) {
		dir = filepath.Dir(dir)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir
		} else if !os.IsNotExist(err) {
			return ""
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// Whether the session runs as a scheduled job, which no one points at a folder: one started on the cron surface
func Scheduled(platform string) bool {
	return platform == "cron"
}

// Whether nobody answers a prompt of a session on the surface, however a window shows it: a chat's webhook, a Microsoft Graph webhook, the
// API server and a kanban worker
func Unattended(platform string) bool {
	switch platform {
	case "webhook", "msgraph_webhook", "api_server", "kanban":
		return true
	}
	return false
}

// Whether the folder a session of the surface works in vouches for the workspace it lies in, as one the user works in: not for a
// scheduled job, which no one points at a folder, nor for a kanban worker, which works for the board rather than in a folder of the user's
func Vouches(platform string) bool {
	return !Scheduled(platform) && platform != "kanban"
}
