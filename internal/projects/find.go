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

// Every project, oldest first, the archived ones too when asked
func (p *Projects) List(archived bool) ([]Project, error) {
	kept, err := p.Snapshot()
	if err != nil {
		return nil, err
	}
	return kept.List(archived), nil
}

// Project the text names, archived ones too: its id, else its slug, else its name in any case; an *Unknown when none does, and an error
// naming their slugs when several projects have the name
func (p *Projects) Get(ref string) (Project, error) {
	kept, err := p.Snapshot()
	if err != nil {
		return Project{}, err
	}
	projects := kept.projects
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return Project{}, errors.New("Name the project by its name, slug or id.")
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
	return Project{}, fmt.Errorf("The projects %s are all named %s. Name one by its slug.", strs.And(slugs(hits)), hits[0].Name)
}

// Project of the id as the file holds it now, which must not be archived: an *Unknown when there is none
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
		return Project{}, fmt.Errorf("The project %s is archived. Restore it on /projects first.", kept.projects[at].Title())
	}
	return clone(kept.projects[at]), nil
}

// Project not archived one of whose folders holds the path, its links resolved, the innermost folder winning; false for none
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

// Where a folder led with its links followed, and when that was looked at
type realAt struct {
	real string
	at   time.Time
}

// How long where a folder leads is kept, and how many folders at most: a page that asks every few seconds which project its session's
// folder is in follows its links once in that time, and a link made to lead elsewhere shows on the reading after
const (
	realFor  = 2 * time.Second
	realKept = 256
)

// The path with its links followed, as fsx.Resolved follows them, looked at again once what was kept of it is older than a moment
func (p *Projects) resolved(path string) string {
	now := time.Now()
	p.realMu.Lock()
	kept, ok := p.real[path]
	p.realMu.Unlock()
	if ok && now.Sub(kept.at) < realFor {
		return kept.real
	}
	// The links are followed without the lock held, as that reads the disk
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

// Project not archived among the projects one of whose folders holds the folder, the innermost winning: the folder with its links resolved
// first, else as it is written, such as through a link that a folder of a project became; false for none
func within(projects []Project, path, real string) (Project, bool) {
	if key(real) != key(path) {
		if found, ok := innermost(projects, real); ok {
			return found, true
		}
	}
	return innermost(projects, path)
}

// Project not archived among the projects one of whose folders holds the path, the innermost folder winning; false for none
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

// Project the profile of the settings works in, as Where new sessions start names it by its id; false for none, or one archived or deleted
func (p *Projects) Active(cfg *config.Config) (Project, bool) {
	value := strings.TrimSpace(cfg.GetString(projectsconfig.Active))
	if value == "" {
		return Project{}, false
	}
	// A slug or a name written into the settings file by hand names the project as the setting's guard takes it
	project, err := p.Get(value)
	if err != nil || project.Archived {
		return Project{}, false
	}
	return project, true
}

// Main folder of the project the profile of the settings works in, where its sessions start when nothing names a folder; empty for none, or
// for a main folder gone from this computer
func (p *Projects) Folder(cfg *config.Config) string {
	project, ok := p.Active(cfg)
	if !ok || !fsx.IsDir(project.Main()) {
		return ""
	}
	return project.Main()
}

// Has the profile of the settings work in the project of the id, so its new sessions start in its main folder, or in none for an empty id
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

// Boards of tasks bound to the project of the id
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

// Projects not archived as the setting of the project each profile works in offers them: by id, with the title and the main folder
func (p *Projects) options() []config.Option {
	projects, err := p.List(false)
	if err != nil {
		return nil
	}
	options := make([]config.Option, 0, len(projects))
	for _, project := range projects {
		options = append(options, config.Option{Value: project.ID, Title: project.Title(), About: fsx.Tilde(project.Main())})
	}
	return options
}

// Project not archived a value of Where new sessions start names, by its id, slug or name; false for no value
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
		return Project{}, false, fmt.Errorf("The project %s is archived. Restore it on /projects first.", project.Title())
	}
	return project, true, nil
}

// Project a write of Where new sessions start names, as chosen finds it: one written as a reference to a variable is the project the
// variable names, and a refusal of it names the reference, never the variable's value
func (p *Projects) judged(cfg *config.Config, value any) (Project, bool, error) {
	written, _ := value.(string)
	if !config.Referencing(written) {
		return p.chosen(value)
	}
	project, ok, err := p.chosen(cfg.Expanded(written))
	if err != nil {
		return Project{}, false, fmt.Errorf("%s names no project new sessions can start in. Pick one on /projects, or set the variable to the "+
			"id of one.", strings.TrimSpace(written))
	}
	return project, ok, nil
}

// Why a value of Where new sessions start can't be kept: it names no project, or one archived
func (p *Projects) checkActive(cfg *config.Config, _ string, value any) error {
	_, _, err := p.judged(cfg, value)
	return err
}

// Keeps a value of Where new sessions start as the id of the project it names, so a slug or name typed in /settings is kept as the id,
// under the lock of the projects so none is archived meanwhile; no value is left to the write every setting has, and so is a reference to
// a variable, which is kept as it is written and names the project the variable gives each time it is read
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
