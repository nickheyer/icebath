package cleanup

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/git"
	diskcleanupconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Top level entries of a profile's folder never tracked: icebath's state, its secrets and the user's own trees, as alpha keeps them
var neverTop = strs.Set("disk-cleanup", "logs", "memories", "sessions", "config.yaml", "skills", "plugins", ".env", "USER.md", "MEMORY.md",
	"SOUL.md", "auth.json", "icebath-agent", "patches", "projects", "skins", "themes", "contributors", "profiles", "backups", "optional-skills",
	"workspace", "plans", "home", "kanban")

// Top level folders of a profile's folder below which no folder is ever tracked or removed, as alpha keeps them
var protectedTop = strs.Set("logs", "memories", "sessions", "cron", "cronjobs", "cache", "skills", "plugins", "disk-cleanup", "optional-skills",
	"icebath-agent", "backups", "profiles", ".worktrees", "patches", "projects", "skins", "themes", "contributors", "workspace", "plans",
	"home", "kanban")

// Folders of a profile's scheduled jobs, whose control files the cleanup never deletes
var cronTops = []string{"cron", "cronjobs"}

// Names a test or a scratch script starts with, and ends with
var (
	testPrefixes = []string{"test_", "tmp_"}
	testSuffixes = []string{".test.py", ".test.js", ".test.ts", ".test.md"}
)

// Start of the name of an entry of the temporary folder the cleanup may track in
const tempPrefix = "icebath-"

// Longest a question to git about one path takes
const gitWait = 5 * time.Second

// The temporary folder of this computer, links followed
func tempDir() string {
	return fsx.Resolved(os.TempDir())
}

// The profile's folder, links followed
func profileDir(cfg *config.Config) string {
	return fsx.Resolved(cfg.ProfileDir(cfg.Profile()))
}

// Whether the folder is too broad to clean in: the root of a disk, the home folder or one above it, the icebath folder or one above it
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

// Folders Folders names that the cleanup may track in, those too broad left out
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

// Folder the path may be tracked under and whether there is one: the profile's folder, an icebath- entry of the temporary folder, a
// folder Folders names, or with Session folders on the folder the session works in. The path itself is never such a folder, but an entry
// of the temporary folder may be tracked whole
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

// Whether the folder an entry was tracked under is one the cleanup may still clean in, and the entry lies inside it, links followed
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

// Parts of the path below the profile's folder, false for one outside it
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

// keptAt returns the Backup contract entry for the parts below the profile's folder: the kind and title for the most specific entry that
// matches those parts or a parent folder. It returns false when no feature stores data there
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
		// The most specific entry decides, and of two as specific one that keeps it wins over one that does not
		if matched && (len(named) > depth || kind == backup.Never && kept.Kind != backup.Never) {
			kind, title, depth = kept.Kind, kept.Title, len(named)
		}
	}
	return kind, title, depth >= 0
}

// Whether the parts below the profile's folder name a control file of the scheduled jobs: their folder, its output folder, the jobs and
// the lock of their ticks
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

// Whether the name is one of a test or a scratch script
func testName(name string) bool {
	return slices.ContainsFunc(testPrefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) }) ||
		slices.ContainsFunc(testSuffixes, func(suffix string) bool { return strings.HasSuffix(name, suffix) })
}

// Why a path a git repository holds is never the cleanup's: one inside a checkout below the folder it is tracked under, or one a repository
// at or above that folder tracks. Empty for one no repository holds. A repository that can't be asked counts as tracking it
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
			return "it lies in the git checkout " + dir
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
			return "git could not say whether the repository at " + dir + " tracks it"
		case result.Code == 0:
			return "the git repository at " + dir + " tracks it"
		}
		return ""
	}
	return ""
}

// Why the cleanup must never track or delete the path, tracked under the folder, empty when it may: icebath's state and secrets, the
// folders it keeps, the control files of the scheduled jobs, what a feature keeps for the profile, what a git repository holds
func (c *Cleanup) never(ctx context.Context, cfg *config.Config, resolved, root string) string {
	if parts, ok := profileParts(cfg, resolved); ok {
		switch {
		case len(parts) == 0:
			return "it is the profile's folder"
		case neverTop[parts[0]]:
			return "icebath keeps its state or secrets there"
		case fsx.IsDir(resolved) && protectedTop[parts[0]]:
			return "it is a folder icebath keeps"
		case cronControl(parts):
			return "the scheduled jobs run on it"
		}
		cronOutput := slices.Contains(cronTops, parts[0]) && len(parts) >= 3 && parts[1] == "output"
		if kind, title, kept := c.keptAt(cfg, parts); kept && kind != backup.Never && !cronOutput && parts[0] != "cache" {
			return "icebath keeps it: " + strs.Filled(title, "a feature's own file")
		}
	}
	return gitHeld(ctx, resolved, root)
}

// Kind of what the path is, guessed from where it lies and its name, as alpha guesses it. Empty for a path the cleanup does not track
func (c *Cleanup) guess(ctx context.Context, cfg *config.Config, resolved, root string) string {
	if parts, ok := profileParts(cfg, resolved); ok {
		switch {
		case len(parts) == 0, neverTop[parts[0]], fsx.IsDir(resolved) && protectedTop[parts[0]]:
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

// Ages and sizes past which what is tracked goes, as the settings of the profile say
type limits struct {
	temp, cron, research, browser time.Duration
	large                         int64
}

func limitsOf(cfg *config.Config) limits {
	return limits{temp: cfg.GetDuration(diskcleanupconfig.TempAge), cron: cfg.GetDuration(diskcleanupconfig.CronAge),
		research: cfg.GetDuration(diskcleanupconfig.ResearchAge), browser: cfg.GetDuration(diskcleanupconfig.BrowserAge),
		large: int64(cfg.GetInt(diskcleanupconfig.LargeSize))}
}

// Whether the entry goes without asking at the age: a test file always, a temporary file and output of a job once old enough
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

// Whether the entry is one a run asks about before it goes: research and browser profiles once old enough, anything large
func (l limits) ask(entry Entry, age time.Duration) bool {
	switch {
	case entry.Category == Research && age > l.research, entry.Category == Browser && age > l.browser:
		return true
	}
	return l.large > 0 && entry.Size > l.large
}
