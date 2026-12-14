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

// Trusted reports whether root is inside a configured trusted workspace or shares a non-home git worktree with an active working directory.
func Trusted(cfg *config.Config, root string, working ...string) bool {
	folders, _ := TrustedFolders(cfg)
	for _, folder := range folders {
		// Require absolute paths so relative entries do not trust the server startup directory.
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
		if own := Worktree(dir); fsx.Fold(own) == fsx.Fold(worktree) && (home == "" || !Inside(home, own)) {
			return true
		}
	}
	return false
}

// TrustedFolders returns configured trusted workspace paths and whether the setting is a valid string list.
func TrustedFolders(cfg *config.Config) ([]string, bool) {
	return Folders(cfg, toolsconfig.TrustedWorkspaces)
}

// Trust appends unique folders to the trusted_workspaces setting while preserving raw ${VAR} references in existing entries.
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

// Folders reads a string-list directory setting under key, trimming entries and returning false on non-string-list values.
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

// normal expands a leading ~ and resolves symlinks along path.
func normal(path string) string {
	path = fsx.ExpandHome(path)
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	} else {
		path = filepath.Clean(path)
	}
	return fsx.Resolved(path)
}

// Inside reports whether path equals or lies beneath folder after resolving symlinks.
func Inside(path, folder string) bool {
	return fsx.Within(fsx.Fold(normal(path)), fsx.Fold(normal(folder)))
}

// Worktree walks up from path to find the nearest directory containing .git, or "" if none exists.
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

// Scheduled reports whether platform runs as a scheduled cron job without a user workspace.
func Scheduled(platform string) bool {
	return platform == "cron"
}

// Unattended reports whether prompts on platform have no interactive user to answer them.
func Unattended(platform string) bool {
	switch platform {
	case "webhook", "msgraph_webhook", "api_server", "kanban":
		return true
	}
	return false
}

// Vouches reports whether a session's working directory on platform reflects a user-selected workspace.
func Vouches(platform string) bool {
	return !Scheduled(platform) && platform != "kanban"
}
