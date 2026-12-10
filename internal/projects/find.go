package projects

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	projectsconfig "github.com/nickheyer/icebath/v2/internal/projects/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// List returns all projects oldest first, optionally including archived projects.
func (p *Projects) List(archived bool) ([]Project, error) {
	kept, err := p.Snapshot()
	if err != nil {
		return nil, err
	}
	return kept.List(archived), nil
}

// Get finds a project (including archived) by ID, slug, or case-insensitive name.
func (p *Projects) Get(ref string) (Project, error) {
	kept, err := p.Snapshot()
	if err != nil {
		return Project{}, err
	}
	projects := kept.projects
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return Project{}, errors.New("Provide the project name, slug, or ID.")
	}
	if found, ok := kept.ByID(ref); ok {
		return found, nil
	}
	if at := slugged(projects, strings.ToLower(ref)); at >= 0 {
		return clone(projects[at]), nil
	}
	name := strings.Join(strings.Fields(ref), " ")
	var hits []Project
	for _, project := range projects {
		if strings.EqualFold(project.Name, name) {
			hits = append(hits, project)
		}
	}
	switch len(hits) {
	case 0:
		return Project{}, &Unknown{Ref: ref, Slugs: slugs(projects)}
	case 1:
		return clone(hits[0]), nil
	}
	return Project{}, fmt.Errorf("Multiple projects are named %s: %s. Specify a slug.", hits[0].Name, strs.And(slugs(hits)))
}

// live returns an unarchived project by ID, or an error if missing or archived.
func (p *Projects) live(id string) (Project, error) {
	kept, err := p.Snapshot()
	if err != nil {
		return Project{}, err
	}
	at, err := index(kept.projects, id)
	if err != nil {
		return Project{}, err
	}
	if kept.projects[at].Archived {
		return Project{}, fmt.Errorf("Project %s is archived. Restore it in /projects first.", kept.projects[at].Title())
	}
	return clone(kept.projects[at]), nil
}

// Of: finds the unarchived project containing path, matching the deepest folder.
func (p *Projects) Of(path string) (Project, bool) {
	if p == nil {
		return Project{}, false
	}
	path = strings.TrimSpace(path)
	if path == "" || !filepath.IsAbs(path) {
		return Project{}, false
	}
	kept, err := p.Snapshot()
	if err != nil {
		return Project{}, false
	}
	found, ok := within(kept.projects, path, p.resolved(path))
	return clone(found), ok
}

// realAt caches a resolved symlink path and timestamp.
type realAt struct {
	real string
	at   time.Time
}

// Cache TTL and max entry count for resolved folder paths.
const (
	realFor  = 2 * time.Second
	realKept = 256
)

// resolved returns the symlink-resolved path for path using a short-lived cache.
func (p *Projects) resolved(path string) string {
	now := time.Now()
	p.realMu.Lock()
	kept, ok := p.real[path]
	p.realMu.Unlock()
	if ok && now.Sub(kept.at) < realFor {
		return kept.real
	}
	// Resolve symlinks outside the lock to avoid holding it during disk I/O.
	real := fsx.Resolved(path)
	p.realMu.Lock()
	for folder, was := range p.real {
		if now.Sub(was.at) >= realFor {
			delete(p.real, folder)
		}
	}
	if p.real == nil || len(p.real) >= realKept {
		p.real = map[string]realAt{}
	}
	p.real[path] = realAt{real: real, at: now}
	p.realMu.Unlock()
	return real
}

// within finds the deepest unarchived project folder matching real or raw path.
func within(projects []Project, path, real string) (Project, bool) {
	if key(real) != key(path) {
		if found, ok := innermost(projects, real); ok {
			return found, true
		}
	}
	return innermost(projects, path)
}

// innermost finds the deepest unarchived project folder containing path.
func innermost(projects []Project, path string) (Project, bool) {
	var found Project
	longest := -1
	for _, project := range projects {
		if project.Archived {
			continue
		}
		for _, folder := range project.Folders {
			if depth := len(key(folder.Path)); depth > longest && holds(folder.Path, path) {
				found, longest = project, depth
			}
		}
	}
	return found, longest >= 0
}

// Active returns the unarchived project configured for new sessions in cfg, if any.
func (p *Projects) Active(cfg *config.Config) (Project, bool) {
	value := strings.TrimSpace(cfg.GetString(projectsconfig.Active))
	if value == "" {
		return Project{}, false
	}
	// Allow manual slugs or names in config via Get.
	project, err := p.Get(value)
	if err != nil || project.Archived {
		return Project{}, false
	}
	return project, true
}

// Folder returns the active project's main folder for cfg, or empty if unset or missing on disk.
func (p *Projects) Folder(cfg *config.Config) string {
	project, ok := p.Active(cfg)
	if !ok || !fsx.IsDir(project.Main()) {
		return ""
	}
	return project.Main()
}

// Use sets the active project for cfg by ID, or clears it if id is empty.
func (p *Projects) Use(cfg *config.Config, id string) error {
	if id = strings.TrimSpace(id); id == "" {
		if err := cfg.Set(projectsconfig.Active, ""); err != nil {
			return err
		}
	} else if err := p.holding(context.Background(), func() error {
		project, err := p.live(id)
		if err != nil {
			return err
		}
		return cfg.Set(projectsconfig.Active, project.ID)
	}); err != nil {
		return err
	}
	p.Hooks().Changed(context.Background())
	return nil
}

// Boards returns all task boards bound to project id.
func (p *Projects) Boards(id string) ([]Board, error) {
	if id = strings.TrimSpace(id); id == "" {
		return nil, nil
	}
	boards, err := p.Hooks().Boards()
	var bound []Board
	for _, board := range boards {
		if board.Project == id {
			bound = append(bound, board)
		}
	}
	return bound, err
}

// options returns unarchived projects as config select options.
func (p *Projects) options() []config.Option {
	projects, err := p.List(false)
	if err != nil {
		return nil
	}
	options := make([]config.Option, 0, len(projects))
	for _, project := range projects {
		options = append(options, config.Option{Value: project.ID, Title: project.Title(), About: filepath.Clean(project.Main())})
	}
	return options
}

// chosen resolves an unarchived project value by ID, slug, or name.
func (p *Projects) chosen(value any) (Project, bool, error) {
	text := ""
	if value != nil {
		text = strings.TrimSpace(fmt.Sprint(value))
	}
	if text == "" {
		return Project{}, false, nil
	}
	project, err := p.Get(text)
	if err != nil {
		return Project{}, false, err
	}
	if project.Archived {
		return Project{}, false, fmt.Errorf("Project %s is archived. Restore it in /projects first.", project.Title())
	}
	return project, true, nil
}

// judged validates an active project setting value, reporting raw variable references on error.
func (p *Projects) judged(cfg *config.Config, value any) (Project, bool, error) {
	written, _ := value.(string)
	if !config.Referencing(written) {
		return p.chosen(value)
	}
	project, ok, err := p.chosen(cfg.Expanded(written))
	if err != nil {
		return Project{}, false, fmt.Errorf("%s is not a valid project for new sessions. Choose a project in /projects or set the variable to "+
			"a project ID.", strings.TrimSpace(written))
	}
	return project, ok, nil
}

// checkActive validates the active project setting.
func (p *Projects) checkActive(cfg *config.Config, _ string, value any) error {
	_, _, err := p.judged(cfg, value)
	return err
}

// writeActive normalizes active project values to project IDs, leaving empty values and variable references as written.
func (p *Projects) writeActive(cfg *config.Config, key string, value any) (bool, error) {
	if _, ok, err := p.judged(cfg, value); err != nil || !ok {
		return false, err
	}
	if written, _ := value.(string); config.Referencing(written) {
		return false, nil
	}
	return true, p.holding(context.Background(), func() error {
		project, _, err := p.chosen(value)
		if err != nil {
			return err
		}
		return cfg.Set(key, project.ID)
	})
}
