package skills

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Scheduler registers scheduled job suggestions from installed skill blueprints.
type Scheduler interface {
	// Suggest queues a blueprint as a job suggestion, returning false if already suggested, dismissed, or full.
	Suggest(ctx context.Context, cfg *config.Config, blueprint *Blueprint) (bool, error)
}

var ErrNoScheduler = errors.New("Job scheduling is unavailable here, so the blueprint was not offered.")

// Suggest offers an installed skill's blueprint as a scheduled job suggestion.
func (r *Registry) Suggest(ctx context.Context, cfg *config.Config, blueprint *Blueprint) (bool, error) {
	scheduler, ok := capability[Scheduler](r)
	if !ok {
		return false, ErrNoScheduler
	}
	return scheduler.Suggest(ctx, cfg, blueprint)
}

// Offer describes a skill available for installation from an offered source.
type Offer struct {
	// Declared name, defaulting to the directory name.
	Name string
	// Slash-separated directory path within the source, also used as the install path.
	Dir    string
	Files  fs.FS
	Source Source
}

// Offers returns all skills from offered sources in path order.
func (s *Scope) Offers() []Offer {
	var out []Offer
	for _, o := range s.offers() {
		out = append(out, Offer{Name: o.name, Dir: o.dir, Files: o.tree, Source: o.source})
	}
	return out
}

// Hold acquires an exclusive cross-process lock on path until release is called.
func Hold(ctx context.Context, path string) (func(), error) {
	_, release, err := hold(ctx, path)
	return release, err
}

// UpdateLock reads, mutates, and writes the profile's hub lock file under the lock record file lock and the hub lock file lock,
// so the locked-skill seal accepts icebath's own hub lock updates.
func (s *Scope) UpdateLock(ctx context.Context, change func(lock *Lock) (bool, error)) error {
	ctx, done, err := s.Writing(ctx)
	if err != nil {
		return err
	}
	defer done(lockPath(s.Dir()))
	release, err := Hold(ctx, lockPath(s.Dir())+".lock")
	if err != nil {
		return err
	}
	defer release()
	lock, err := ReadLock(s.Dir())
	if err != nil {
		return err
	}
	dirty, err := change(lock)
	if err != nil || !dirty {
		return err
	}
	return WriteLock(s.Dir(), lock)
}

// Display returns the cleaned display path for p.
func Display(p string) string {
	return filepath.Clean(p)
}

// Categories returns sorted non-hidden subdirectories of dir that contain at least one skill.
func Categories(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if !strings.HasPrefix(entry.Name(), ".") && fsx.IsDir(path) && len(skillFiles(path)) > 0 {
			out = append(out, entry.Name())
		}
	}
	slices.Sort(out)
	return out
}

// Trust reports the result of trusting or untrusting a project directory.
type Trust struct {
	// Resolved project root directory.
	Root string
	// True if the trusted list changed.
	Changed bool
	// Number of skills found in the project.
	Skills int
}

// folder resolves a configured project path relative to Cwd and verifies it is an existing directory.
func (s *Scope) folder(entry string) (string, error) {
	path := fsx.ExpandHome(s.expandVars(s.expanded(strings.TrimSpace(entry))))
	if path == "" {
		return "", errors.New("A trusted project must be a directory path, such as ~/code/project.")
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(s.Cwd, path)
	}
	root := fsx.Resolved(path)
	if !fsx.IsDir(root) {
		// Preserve variable references in error messages rather than exposing expanded values.
		if config.Referencing(entry) {
			return root, errors.New("Directory not found: " + strings.TrimSpace(entry) + ".")
		}
		return root, errors.New("Directory not found: " + root + ".")
	}
	return root, nil
}

// TrustedDirs returns configured trusted project directories.
func (s *Scope) TrustedDirs() []string {
	return list(s.Config.Get(skillsconfig.TrustedProjectDirs))
}

// TrustedWritten returns raw configured trusted project entries with variable references intact.
func (s *Scope) TrustedWritten() []string {
	return list(s.Config.Written(skillsconfig.TrustedProjectDirs))
}

// trustable deduplicates and validates project entries, allowing already-trusted paths even if removed.
func (s *Scope) trustable(entries []string) ([]string, error) {
	trusted := map[string]bool{}
	for _, entry := range s.TrustedDirs() {
		trusted[s.path(entry)] = true
	}
	kept, roots := []string{}, []string{}
	for _, entry := range entries {
		root := s.path(entry)
		if !trusted[root] {
			var err error
			if root, err = s.folder(entry); err != nil {
				return nil, err
			}
		}
		if slices.Contains(roots, root) {
			continue
		}
		roots = append(roots, root)
		// Keep variable references unexpanded so they re-evaluate on future loads.
		if config.Referencing(entry) {
			kept = append(kept, strings.TrimSpace(entry))
		} else {
			kept = append(kept, root)
		}
	}
	return kept, nil
}

// KeepTrusted validates and saves the trusted project directory list, then clears skill caches.
func (s *Scope) KeepTrusted(entries []string) error {
	kept, err := s.trustable(entries)
	if err != nil {
		return err
	}
	var value any = kept
	if len(kept) == 0 {
		value = nil
	}
	if err := s.Config.Set(skillsconfig.TrustedProjectDirs, value); err != nil {
		return err
	}
	s.registry.Forget()
	return nil
}

// SetTrusted trusts or untrusts a project directory, defaulting to the git repository containing Cwd.
func (s *Scope) SetTrusted(path string, trusted bool) (Trust, error) {
	var root string
	if strings.TrimSpace(path) != "" {
		var err error
		// Allow untrusting a previously trusted directory even if it no longer exists.
		if root, err = s.folder(path); err != nil && (trusted || root == "" || !s.Trusted(root)) {
			return Trust{Root: root}, err
		}
	} else if root = s.projectRoot(); root == "" {
		return Trust{}, errors.New("This directory is not inside a git repository. Run the command inside a project, or provide the project directory.")
	}
	// Edit raw written entries so existing variable references remain intact.
	entries := s.TrustedWritten()
	kept := slices.DeleteFunc(slices.Clone(entries), func(entry string) bool { return s.path(entry) == root })
	out := Trust{Root: root}
	switch {
	case !trusted && len(kept) < len(entries):
		out.Changed = true
		entries = kept
	case trusted && len(kept) == len(entries):
		out.Changed = true
		entries = append(entries, root)
	}
	for _, dir := range s.projectDirs(root) {
		out.Skills += len(skillFiles(dir))
	}
	if !out.Changed {
		return out, nil
	}
	return out, s.KeepTrusted(entries)
}

// Excluded reports whether any segment of slash-separated path p is in the excluded directory set.
func Excluded(p string) bool {
	return slices.ContainsFunc(strings.Split(p, "/"), excludedDir)
}

// ProjectSkillDirs returns the relative directories scanned for project-local skills.
func ProjectSkillDirs() []string {
	return []string{filepath.Join(".icebath", "skills"), filepath.Join(".agents", "skills")}
}
