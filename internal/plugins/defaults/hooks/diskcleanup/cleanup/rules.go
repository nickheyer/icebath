package cleanup

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/git"
	diskcleanupconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Top-level profile entries excluded from tracking to protect state, secrets, and user data, built on first use.
var neverTop = sync.OnceValue(func() map[string]bool {
	return strs.Set("disk-cleanup", "logs", "memories", "sessions", "config.yaml", "skills", "plugins", ".env", "USER.md", "MEMORY.md",
		"SOUL.md", "auth.json", "icebath-agent", "patches", "projects", "skins", "themes", "contributors", "profiles", "backups", "optional-skills",
		"workspace", "plans", "home", "kanban")
})

// Top-level profile directories with subdirectories excluded from tracking and removal, built on first use.
var protectedTop = sync.OnceValue(func() map[string]bool {
	return strs.Set("logs", "memories", "sessions", "cron", "cronjobs", "cache", "skills", "plugins", "disk-cleanup", "optional-skills",
		"icebath-agent", "backups", "profiles", ".worktrees", "patches", "projects", "skins", "themes", "contributors", "workspace", "plans",
		"home", "kanban")
})

// Top-level directories containing scheduled job definitions and outputs.
var cronTops = []string{"cron", "cronjobs"}

// Filename prefixes and suffixes identifying temporary test or scratch scripts.
var (
	testPrefixes = []string{"test_", "tmp_"}
	testSuffixes = []string{".test.py", ".test.js", ".test.ts", ".test.md"}
)

// Required prefix for tracked entries inside the system temp directory.
const tempPrefix = "icebath-"

// Timeout for per-path git ls-files checks.
const gitWait = 5 * time.Second

// tempDir returns the resolved system temporary directory.
func tempDir() string {
	return fsx.Resolved(os.TempDir())
}

// profileDir returns the resolved directory for the active profile.
func profileDir(cfg *config.Config) string {
	return fsx.Resolved(cfg.ProfileDir(cfg.Profile()))
}

// broad reports whether dir is a filesystem root or contains the home or icebath directory.
func broad(cfg *config.Config, dir string) bool {
	dir = fsx.Resolved(dir)
	if dir == "" || dir == filepath.Dir(dir) {
		return true
	}
	for _, held := range []string{homeDir(), fsx.Resolved(cfg.Dir())} {
		if held != "" && fsx.Within(held, dir) {
			return true
		}
	}
	return false
}

func homeDir() string {
	dir, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return fsx.Resolved(dir)
}

// named returns configured cleanup directories, excluding overly broad paths.
func named(cfg *config.Config) []string {
	var out []string
	for _, dir := range cfg.GetStringSlice(diskcleanupconfig.Folders) {
		if dir = strings.TrimSpace(dir); dir == "" {
			continue
		}
		if resolved := fsx.Resolved(fsx.ExpandHome(dir)); fsx.IsDir(resolved) && !broad(cfg, resolved) {
			out = append(out, resolved)
		}
	}
	return out
}

// rootOf returns the allowed cleanup root directory containing resolved, or false if out of bounds.
func (c *Cleanup) rootOf(cfg *config.Config, resolved, cwd string) (string, bool) {
	if profile := profileDir(cfg); resolved != profile && fsx.Within(resolved, profile) {
		return profile, true
	}
	if temp := tempDir(); fsx.Within(resolved, temp) && resolved != temp {
		rel, err := filepath.Rel(temp, resolved)
		if err == nil && strings.HasPrefix(strings.Split(filepath.ToSlash(rel), "/")[0], tempPrefix) {
			return temp, true
		}
	}
	for _, dir := range named(cfg) {
		if resolved != dir && fsx.Within(resolved, dir) {
			return dir, true
		}
	}
	if cwd = strings.TrimSpace(cwd); cwd != "" && cfg.GetBool(diskcleanupconfig.Sessions) {
		if dir := fsx.Resolved(cwd); !broad(cfg, dir) && resolved != dir && fsx.Within(resolved, dir) {
			return dir, true
		}
	}
	return "", false
}

// inside reports whether entry remains within a currently permitted cleanup root.
func (c *Cleanup) inside(cfg *config.Config, entry Entry, resolved string) bool {
	root := entry.Root
	switch {
	case root == "" || resolved == root || !fsx.Within(resolved, root):
		return false
	case root == profileDir(cfg):
		return true
	case root == tempDir():
		rel, err := filepath.Rel(root, resolved)
		return err == nil && strings.HasPrefix(strings.Split(filepath.ToSlash(rel), "/")[0], tempPrefix)
	case slices.Contains(named(cfg), root):
		return true
	}
	return cfg.GetBool(diskcleanupconfig.Sessions) && !broad(cfg, root) && fsx.IsDir(root)
}

// profileParts splits resolved into path segments relative to the profile directory.
func profileParts(cfg *config.Config, resolved string) ([]string, bool) {
	profile := profileDir(cfg)
	if !fsx.Within(resolved, profile) {
		return nil, false
	}
	rel, err := filepath.Rel(profile, resolved)
	if err != nil {
		return nil, false
	}
	if rel == "." {
		return []string{}, true
	}
	return strings.Split(filepath.ToSlash(rel), "/"), true
}

// keptAt finds the most specific backup rule matching parts inside the profile directory.
func (c *Cleanup) keptAt(cfg *config.Config, parts []string) (backup.Kind, string, bool) {
	if c.kept == nil || len(parts) == 0 {
		return 0, "", false
	}
	kind, title, depth := backup.Kind(0), "", -1
	for _, kept := range c.kept.Keeps(cfg) {
		if kept.Shared || filepath.IsAbs(kept.Path) {
			continue
		}
		named := strings.Split(strings.Trim(kept.Path, "/"), "/")
		if len(named) > len(parts) || len(named) < depth {
			continue
		}
		matched := true
		for i, part := range named {
			if ok, err := path.Match(part, parts[i]); err != nil || !ok {
				matched = false
				break
			}
		}
		// Prefer the most specific match. On ties, keep rules take precedence over Backup.Never.
		if matched && (len(named) > depth || kind == backup.Never && kept.Kind != backup.Never) {
			kind, title, depth = kept.Kind, kept.Title, len(named)
		}
	}
	return kind, title, depth >= 0
}

// cronControl reports whether parts points to a protected scheduled-job control file or directory.
func cronControl(parts []string) bool {
	if len(parts) == 0 || !slices.Contains(cronTops, parts[0]) {
		return false
	}
	switch len(parts) {
	case 1:
		return true
	case 2:
		return parts[1] == "output" || parts[1] == "jobs.json" || parts[1] == ".tick.lock"
	}
	return false
}

// testName reports whether name matches temporary test script patterns.
func testName(name string) bool {
	return slices.ContainsFunc(testPrefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) }) ||
		slices.ContainsFunc(testSuffixes, func(suffix string) bool { return strings.HasSuffix(name, suffix) })
}

// gitHeld returns a reason if resolved is inside a nested Git checkout or tracked by a parent Git repository.
func gitHeld(ctx context.Context, resolved, root string) string {
	var below, above []string
	for dir := filepath.Dir(resolved); ; dir = filepath.Dir(dir) {
		if dir != root && fsx.Within(dir, root) {
			below = append(below, dir)
		} else {
			above = append(above, dir)
		}
		if filepath.Dir(dir) == dir {
			break
		}
	}
	for _, dir := range below {
		if fsx.Lexists(filepath.Join(dir, ".git")) {
			return "inside git checkout " + dir
		}
	}
	for _, dir := range above {
		if !fsx.Lexists(filepath.Join(dir, ".git")) {
			continue
		}
		result, err := git.Run(ctx, filepath.Dir(resolved), git.Env(ctx, nil), gitWait, nil, "ls-files", "--error-unmatch", "--",
			":(literal)"+filepath.Base(resolved))
		switch {
		case err != nil:
			return "failed to query git status in " + dir
		case result.Code == 0:
			return "tracked by git repository at " + dir
		}
		return ""
	}
	return ""
}

// never returns a protection reason if resolved must not be tracked or deleted, or empty if allowed.
func (c *Cleanup) never(ctx context.Context, cfg *config.Config, resolved, root string) string {
	if parts, ok := profileParts(cfg, resolved); ok {
		switch {
		case len(parts) == 0:
			return "profile root directory"
		case neverTop()[parts[0]]:
			return "protected icebath state or secrets"
		case fsx.IsDir(resolved) && protectedTop()[parts[0]]:
			return "protected icebath directory"
		case cronControl(parts):
			return "scheduled job control file"
		}
		cronOutput := slices.Contains(cronTops, parts[0]) && len(parts) >= 3 && parts[1] == "output"
		if kind, title, kept := c.keptAt(cfg, parts); kept && kind != backup.Never && !cronOutput && parts[0] != "cache" {
			return "protected feature file: " + strs.Filled(title, "managed data")
		}
	}
	return gitHeld(ctx, resolved, root)
}

// guess infers the cleanup category from the path location and filename, or returns empty if ineligible.
func (c *Cleanup) guess(ctx context.Context, cfg *config.Config, resolved, root string) string {
	if parts, ok := profileParts(cfg, resolved); ok {
		switch {
		case len(parts) == 0, neverTop()[parts[0]], fsx.IsDir(resolved) && protectedTop()[parts[0]]:
			return ""
		case slices.Contains(cronTops, parts[0]):
			if len(parts) >= 3 && parts[1] == "output" {
				return CronOutput
			}
			return ""
		case parts[0] == "cache":
			return Temp
		}
		if kind, _, kept := c.keptAt(cfg, parts); kept {
			if kind == backup.Never {
				return Temp
			}
			return ""
		}
	}
	if !testName(filepath.Base(resolved)) || gitHeld(ctx, resolved, root) != "" {
		return ""
	}
	return Test
}

// limits stores age and size thresholds from profile configuration.
type limits struct {
	temp, cron, research, browser time.Duration
	large                         int64
}

func limitsOf(cfg *config.Config) limits {
	return limits{temp: cfg.GetDuration(diskcleanupconfig.TempAge), cron: cfg.GetDuration(diskcleanupconfig.CronAge),
		research: cfg.GetDuration(diskcleanupconfig.ResearchAge), browser: cfg.GetDuration(diskcleanupconfig.BrowserAge),
		large: int64(cfg.GetInt(diskcleanupconfig.LargeSize))}
}

// auto reports whether entry qualifies for automatic deletion at age.
func (l limits) auto(entry Entry, age time.Duration) bool {
	switch entry.Category {
	case Test:
		return true
	case Temp:
		return age > l.temp
	case CronOutput:
		return age > l.cron
	}
	return false
}

// ask reports whether entry requires user confirmation before deletion.
func (l limits) ask(entry Entry, age time.Duration) bool {
	switch {
	case entry.Category == Research && age > l.research, entry.Category == Browser && age > l.browser:
		return true
	}
	return l.large > 0 && entry.Size > l.large
}
