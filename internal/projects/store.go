package projects

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// lockWait bounds how long mutations wait for the projects file lock.
const lockWait = 10 * time.Second

// stamp tracks the settled file version from the last Snapshot read.
type stamp struct {
	version string
}

// same reports whether the cached file version still matches a settled file.
func (s stamp) same(version string, settled bool) bool {
	return settled && s.version != "" && s.version == version
}

// file is the JSON schema for projects.json.
type file struct {
	Projects []Project `json:"projects"`
}

// path returns the shared projects.json path.
func (p *Projects) path() string {
	return filepath.Join(p.config.Dir(), "projects.json")
}

// lock acquires the projects file lock.
func (p *Projects) lock(ctx context.Context) (func(), error) {
	path := filepath.Join(p.config.Dir(), ".projects.lock")
	release, err := fsx.Lock(ctx, path, lockWait)
	switch {
	case err == nil:
		return release, nil
	case errors.Is(err, os.ErrDeadlineExceeded):
		return nil, errors.New("Another icebath process is updating projects, so this change was skipped. Try again.")
	case ctx.Err() != nil:
		return nil, err
	}
	return nil, fmt.Errorf("Cannot acquire projects lock %s: %s. Verify write access in %s and try again.", path,
		reason(err), filepath.Dir(path))
}

// holding runs step while holding the projects file lock.
func (p *Projects) holding(ctx context.Context, step func() error) error {
	release, err := p.lock(ctx)
	if err != nil {
		return err
	}
	defer release()
	return step()
}

// Snapshot stores an immutable copy of projects.json with an index by folded project ID.
type Snapshot struct {
	projects []Project
	// ids maps folded IDs (matching strings.EqualFold) to slice indices.
	ids map[string]int
}

// snapshot builds a Snapshot and ID index for projects.
func snapshot(projects []Project) Snapshot {
	ids := make(map[string]int, len(projects))
	for i, project := range projects {
		if _, taken := ids[fold(project.ID)]; !taken {
			ids[fold(project.ID)] = i
		}
	}
	return Snapshot{projects: projects, ids: ids}
}

// fold maps each rune to its minimum simple-fold rune so keys match strings.EqualFold.
func fold(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	for _, r := range text {
		least := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			least = min(least, next)
		}
		b.WriteRune(least)
	}
	return b.String()
}

// ByID looks up a cloned project by ID (including archived projects) case-insensitively.
func (s Snapshot) ByID(id string) (Project, bool) {
	if id = strings.TrimSpace(id); id == "" {
		return Project{}, false
	}
	at, ok := s.ids[fold(id)]
	if !ok {
		return Project{}, false
	}
	return clone(s.projects[at]), true
}

// List returns cloned projects in creation order, optionally including archived projects.
func (s Snapshot) List(archived bool) []Project {
	if archived {
		return copied(s.projects)
	}
	kept := s.projects[:0:0]
	for _, project := range s.projects {
		if !project.Archived {
			kept = append(kept, clone(project))
		}
	}
	return kept
}

// Snapshot returns the current projects snapshot, reloading only when projects.json changes. A reload that finds a version this
// process neither read nor wrote raises a projects change, so a write by another icebath process reaches this one's clients.
func (p *Projects) Snapshot() (Snapshot, error) {
	// The change is raised after the lock is released, so a listener that reads projects again cannot deadlock.
	moved := false
	defer func() {
		if moved {
			p.changes.Load().Raise(hooks.Change{Topic: hooks.ChangedProjects})
		}
	}()
	p.mu.Lock()
	defer p.mu.Unlock()
	path := p.path()
	version, settled := fsx.Settled(path)
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		p.kept, p.stamp = Snapshot{}, stamp{}
		moved = p.saw("")
		return Snapshot{}, nil
	} else if err != nil {
		return Snapshot{}, unreadable(path, reason(err))
	}
	if p.stamp.same(version, settled) {
		return p.kept, nil
	}
	projects, err := read(path)
	if errors.Is(err, fs.ErrNotExist) {
		p.kept, p.stamp = Snapshot{}, stamp{}
		moved = p.saw("")
		return Snapshot{}, nil
	}
	if err != nil {
		return Snapshot{}, unreadable(path, reason(err))
	}
	// Cache version only when settled before read so concurrent writes invalidate it.
	p.kept, p.stamp = snapshot(projects), stamp{}
	if settled {
		p.stamp = stamp{version: version}
	}
	moved = p.saw(version)
	return p.kept, nil
}

// saw records version, or "" for no file, as the projects.json this process knows, and reports whether it replaced what this process
// knew, which only another process's write or removal does (requires p.mu). The first look of the process reports nothing moved.
func (p *Projects) saw(version string) bool {
	moved := p.looked && version != p.seen
	p.seen, p.looked = version, true
	return moved
}

// Filed reports whether id belongs to an existing, unarchived project.
func (p *Projects) Filed(id string) bool {
	snapshot, err := p.Snapshot()
	if err != nil {
		return false
	}
	project, ok := snapshot.ByID(id)
	return ok && !project.Archived
}

// load returns a mutable clone of all projects from the current snapshot.
func (p *Projects) load() ([]Project, error) {
	kept, err := p.Snapshot()
	if err != nil {
		return nil, err
	}
	return copied(kept.projects), nil
}

// read parses and validates projects.json at path.
func read(path string) ([]Project, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var held file
	if len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &held); err != nil {
			return nil, err
		}
	}
	if err := check(held.Projects); err != nil {
		return nil, err
	}
	return held.Projects, nil
}

// check validates hand-edited projects and cleans their folder paths.
func check(projects []Project) error {
	ids, slugs, owners := map[string]bool{}, map[string]bool{}, map[string]string{}
	slugShape := slugPattern()
	for i := range projects {
		project := &projects[i]
		switch {
		case project.ID == "":
			return errors.New("a project is missing an ID")
		case ids[strings.ToLower(project.ID)]:
			return fmt.Errorf("duplicate project ID %s", project.ID)
		case !slugShape.MatchString(project.Slug) || reserved(project.Slug) != nil:
			return fmt.Errorf("project %s has invalid slug %s", project.ID, strconv.Quote(project.Slug))
		case slugs[project.Slug]:
			return fmt.Errorf("duplicate project slug %s", project.Slug)
		case strings.TrimSpace(project.Name) == "":
			return fmt.Errorf("project %s is missing a name", project.Slug)
		case controls(project.Name, false) || controls(project.Icon, false) || controls(project.Description, true):
			return fmt.Errorf("project %s contains a control character in its name, icon, or description", project.Slug)
		case len(project.Folders) == 0:
			return fmt.Errorf("project %s must include at least one folder", project.Slug)
		}
		ids[strings.ToLower(project.ID)], slugs[project.Slug] = true, true
		for j := range project.Folders {
			folder := &project.Folders[j]
			switch {
			case !filepath.IsAbs(folder.Path):
				return fmt.Errorf("folder %s in project %s is not an absolute path", strconv.Quote(folder.Path), project.Slug)
			case controls(folder.Label, false):
				return fmt.Errorf("folder %s in project %s contains a control character in its label", strconv.Quote(folder.Path),
					project.Slug)
			}
			folder.Path = filepath.Clean(folder.Path)
			switch owner, held := owners[key(folder.Path)]; {
			case held && owner == project.Slug:
				return fmt.Errorf("project %s lists folder %s more than once", project.Slug, folder.Path)
			case held:
				return fmt.Errorf("folder %s belongs to both %s and %s", folder.Path, owner, project.Slug)
			}
			owners[key(folder.Path)] = project.Slug
		}
	}
	return nil
}

// unreadable wraps a projects.json read or validation error.
func unreadable(path string, err error) error {
	return fmt.Errorf("Cannot read projects file %s: %s. Fix or remove it to manage projects again.", path, err)
}

// reason strips PathError wrappers so errors report the underlying cause.
func reason(err error) error {
	if failure, ok := errors.AsType[*fs.PathError](err); ok {
		return failure.Err
	}
	return err
}

// copied returns a deep clone of projects.
func copied(projects []Project) []Project {
	projects = slices.Clone(projects)
	for i := range projects {
		projects[i].Folders = slices.Clone(projects[i].Folders)
	}
	return projects
}

// clone returns a copy of project with a cloned Folders slice.
func clone(project Project) Project {
	project.Folders = slices.Clone(project.Folders)
	return project
}

// save atomically writes projects.json and invalidates the snapshot cache.
func (p *Projects) save(projects []Project) error {
	if projects == nil {
		projects = []Project{}
	}
	data, err := json.MarshalIndent(file{Projects: projects}, "", "  ")
	if err != nil {
		return err
	}
	path := p.path()
	if err := fsx.Replace(path, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("Cannot write projects file %s: %s. Verify write access in %s and try again.", path, reason(err),
			filepath.Dir(path))
	}
	written, _ := fsx.Settled(path)
	p.mu.Lock()
	defer p.mu.Unlock()
	// This process's own write is announced by the projects registrants, so the reload that follows it raises nothing.
	p.kept, p.stamp, p.seen, p.looked = Snapshot{}, stamp{}, written, true
	return nil
}

// change reloads, transforms, and atomically writes projects while holding the file lock.
func (p *Projects) change(ctx context.Context, change func(projects []Project) ([]Project, error)) ([]Project, error) {
	release, err := p.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	projects, err := p.load()
	if err != nil {
		return nil, err
	}
	if projects, err = change(projects); err != nil {
		return nil, err
	}
	if err := p.save(projects); err != nil {
		return nil, err
	}
	return copied(projects), nil
}
