package projects

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	projectsconfig "github.com/lotekrelay/icebath/v2/internal/projects/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Found is a repository found on disk or in session history.
type Found struct {
	Root, Label string
	// Sessions counts sessions started inside the repository, and Active is their latest activity.
	Sessions int64
	Active   time.Time
}

// Discovery is a profile's repository scan policy.
type Discovery struct {
	Enabled bool
	// Roots and Skipped hold folders as written in settings; relative paths start at the home folder.
	Roots, Skipped []string
}

// scanMost caps the repositories one scan records and scanFolders the folders it visits; a scan that reaches either did not
// cover its roots, so it merges into the cache instead of replacing it.
const (
	scanMost    = 500
	scanFolders = 200_000
)

// foundName is the per-profile cache of scanned repositories.
const foundName = "discovered_repos.json"

// ErrPolicyChanged reports that the scan cache moved to another policy while a scan for the old one ran.
var ErrPolicyChanged = errors.New("The repository scan settings changed while the scan ran, so its results were not saved.")

// Policy reads the profile's repository scan policy.
func Policy(cfg *config.Config) Discovery {
	return Discovery{Enabled: cfg.GetBool(projectsconfig.Scan), Roots: trimmed(cfg.GetStringSlice(projectsconfig.Roots)),
		Skipped: trimmed(cfg.GetStringSlice(projectsconfig.Skipped))}
}

// trimmed drops blank entries and surrounding space.
func trimmed(values []string) []string {
	var out []string
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			out = append(out, value)
		}
	}
	return out
}

// scanPath resolves a written scan folder against the home folder.
func scanPath(raw string) string {
	path := fsx.ExpandHome(raw)
	if !filepath.IsAbs(path) {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, path)
		}
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return abs
}

// keyed returns the sorted, folded, resolved forms of written scan folders.
func keyed(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		out = append(out, fsx.Fold(scanPath(value)))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Key identifies the policy independent of spelling, so the cache can tell when scan settings changed.
func (d Discovery) Key() string {
	data, _ := json.Marshal(struct {
		Enabled bool     `json:"enabled"`
		Roots   []string `json:"roots"`
		Skipped []string `json:"skipped"`
	}{d.Enabled, keyed(d.Roots), keyed(d.Skipped)})
	return string(data)
}

// Default reports whether the policy matches the shipped scan settings.
func (d Discovery) Default() bool {
	return d.Key() == Discovery{Enabled: true}.Key()
}

// foundFile is the scan cache: the policy key it belongs to and the repositories it holds.
type foundFile struct {
	Policy string       `json:"policy"`
	Repos  []foundEntry `json:"repos"`
}

type foundEntry struct {
	Root  string    `json:"root"`
	Label string    `json:"label"`
	Seen  time.Time `json:"seen"`
}

// foundPath returns the profile's scan cache path.
func foundPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), foundName)
}

// readFound decodes cache bytes, treating missing or damaged files as an empty cache.
func readFound(data []byte) foundFile {
	var file foundFile
	if len(data) > 0 && json.Unmarshal(data, &file) != nil {
		return foundFile{}
	}
	return file
}

// updateFound rewrites the profile's scan cache under its lock.
func updateFound(cfg *config.Config, change func(file *foundFile) error) error {
	path := foundPath(cfg)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return fsx.Update(path, 0o644, func(old []byte) ([]byte, error) {
		file := readFound(old)
		if err := change(&file); err != nil {
			return nil, err
		}
		data, err := json.MarshalIndent(file, "", "  ")
		if err != nil {
			return nil, err
		}
		if slices.Equal(data, old) {
			return old, nil
		}
		return data, nil
	})
}

// Reconcile drops cached scan results when the profile's scan policy changed. A cache written before any policy was recorded
// survives only under the default policy. It reports whether rows were cleared.
func Reconcile(cfg *config.Config, d Discovery) (bool, error) {
	key := d.Key()
	// Tree builds reconcile on every request, so a cache already on this policy is confirmed with one read and no lock.
	if data, err := os.ReadFile(foundPath(cfg)); err == nil && readFound(data).Policy == key {
		return false, nil
	}
	cleared := false
	err := updateFound(cfg, func(file *foundFile) error {
		if file.Policy == key {
			return nil
		}
		if file.Policy != "" || !d.Default() {
			cleared = len(file.Repos) > 0
			file.Repos = nil
		}
		file.Policy = key
		return nil
	})
	return cleared, err
}

// normalized returns the stored form of a repository root.
func normalized(root string) string {
	root = strings.TrimSpace(root)
	if root == "" {
		return ""
	}
	return filepath.Clean(fsx.Written(root))
}

// RecordFound saves scanned repositories into the profile's cache. With replace the scan is authoritative and replaces the cache;
// otherwise it merges. With current the write is refused with ErrPolicyChanged when the cache moved to another policy meanwhile.
func RecordFound(cfg *config.Config, d Discovery, found []Found, replace, current bool) error {
	now := time.Now().UTC()
	key := d.Key()
	return updateFound(cfg, func(file *foundFile) error {
		if current && file.Policy != "" && file.Policy != key {
			return ErrPolicyChanged
		}
		if replace {
			file.Repos = nil
		}
		for _, repo := range found {
			root := normalized(repo.Root)
			if root == "" {
				continue
			}
			entry := foundEntry{Root: root, Label: cmp.Or(strings.TrimSpace(repo.Label), filepath.Base(root), root), Seen: now}
			if i := slices.IndexFunc(file.Repos, func(e foundEntry) bool { return e.Root == root }); i >= 0 {
				file.Repos[i] = entry
			} else {
				file.Repos = append(file.Repos, entry)
			}
		}
		file.Policy = key
		return nil
	})
}

// ClearFound empties the profile's scan cache and records the policy it now belongs to.
func ClearFound(cfg *config.Config, d Discovery) error {
	return updateFound(cfg, func(file *foundFile) error {
		file.Repos, file.Policy = nil, d.Key()
		return nil
	})
}

// Discovered lists the profile's cached scanned repositories, most recently seen first. Scan time is not session activity, so
// Active stays zero.
func Discovered(cfg *config.Config) ([]Found, error) {
	data, err := os.ReadFile(foundPath(cfg))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	file := readFound(data)
	slices.SortStableFunc(file.Repos, func(a, b foundEntry) int { return b.Seen.Compare(a.Seen) })
	out := make([]Found, 0, len(file.Repos))
	for _, entry := range file.Repos {
		out = append(out, Found{Root: entry.Root, Label: entry.Label})
	}
	return out, nil
}

// Scan walks the policy's roots for git repositories, without entering repositories, hidden folders, node_modules, skipped
// folders, or symbolic links, so a link loop never traps it. It reports whether the scan is authoritative: every root walked to
// completion without reaching either cap. Only an authoritative scan may replace the cache, so a missing volume, an unreadable
// folder, or a huge tree never blanks it.
func Scan(ctx context.Context, d Discovery) ([]Found, bool) {
	var skipped []string
	for _, raw := range d.Skipped {
		skipped = append(skipped, fsx.Fold(scanPath(raw)))
	}
	excluded := func(path string) bool {
		folded := fsx.Fold(path)
		return slices.ContainsFunc(skipped, func(skip string) bool { return fsx.Within(folded, skip) })
	}
	var found []Found
	seen := map[string]bool{}
	authoritative := true
	visited := 0
	full := func() bool { return len(found) >= scanMost || visited >= scanFolders }
	for _, raw := range d.Roots {
		top := scanPath(raw)
		if !fsx.IsDir(top) {
			authoritative = false
			log.Debug().Str("root", top).Msg("Repository scan root is missing")
			continue
		}
		err := filepath.WalkDir(top, func(path string, entry fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				if !excluded(path) {
					authoritative = false
					log.Debug().Err(err).Str("folder", path).Msg("Repository scan could not read a folder")
				}
				if entry != nil && entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if !entry.IsDir() {
				return nil
			}
			if visited++; full() {
				return filepath.SkipAll
			}
			name := entry.Name()
			switch {
			case excluded(path):
				return filepath.SkipDir
			case path != top && (strings.HasPrefix(name, ".") || name == "node_modules"):
				return filepath.SkipDir
			case fsx.IsDir(filepath.Join(path, ".git")):
				if !seen[path] {
					seen[path] = true
					found = append(found, Found{Root: path, Label: filepath.Base(path)})
				}
				if full() {
					return filepath.SkipAll
				}
				return filepath.SkipDir
			}
			return nil
		})
		if err != nil {
			authoritative = false
			log.Debug().Err(err).Str("root", top).Msg("Repository scan stopped early")
		}
		if full() {
			authoritative = false
			break
		}
	}
	return found, authoritative
}

// nonWorkspace returns folded folders that are never a workspace: the filesystem root, the home folder, the folder homes live
// in, and both POSIX home roots, since remote shells hand back POSIX paths on every host.
func nonWorkspace() map[string]bool {
	out := map[string]bool{}
	candidates := []string{string(filepath.Separator), "/home", "/Users"}
	if home, err := os.UserHomeDir(); err == nil {
		home = fsx.Resolved(home)
		candidates = append(candidates, home, filepath.Dir(home))
	}
	for _, path := range candidates {
		out[fsx.Fold(fsx.Resolved(path))] = true
	}
	return out
}

// Junk returns the checks for folders that never become automatic projects. The repository check refuses non-workspace folders
// and anything inside the icebath home; the plain-folder check refuses non-workspace folders and the icebath home itself, since a
// folder inside the home may be an intentional workspace. Projects the user created are honored regardless.
func (p *Projects) Junk() (repo, plain func(path string) bool) {
	never := nonWorkspace()
	home := fsx.Resolved(p.config.Dir())
	repo = func(path string) bool {
		if strings.TrimSpace(path) == "" {
			return true
		}
		real := fsx.Resolved(path)
		return never[fsx.Fold(real)] || fsx.Within(fsx.Fold(real), fsx.Fold(home))
	}
	plain = func(path string) bool {
		if strings.TrimSpace(path) == "" {
			return true
		}
		real := fsx.Fold(fsx.Resolved(path))
		return never[real] || real == fsx.Fold(home)
	}
	return repo, plain
}
