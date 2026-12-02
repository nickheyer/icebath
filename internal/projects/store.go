package projects

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// How long a change waits for another icebath to let go of the lock of the projects
const lockWait = 10 * time.Second

// How long after a change of projects.json its size and time of change may still not tell it from a change right after it, as a file
// system may keep the time of change to the second or two
const settle = 2 * time.Second

// What tells whether projects.json was written since it was last read: the file read, its size and time of change then, and when it was
// read
type stamp struct {
	file os.FileInfo
	size int64
	at   time.Time
	read time.Time
}

// Whether the facts are those of the file read and unchanged since: the same file of the same size and time of change, read long enough
// after that change that no later one could keep its time. A file read within that time, or before its time of change as a clock set back
// has it, is read again
func (s stamp) same(info os.FileInfo) bool {
	return s.file != nil && os.SameFile(s.file, info) && info.Size() == s.size && info.ModTime().Equal(s.at) && s.read.Sub(s.at) >= settle
}

// The file as it is written: the projects in the order they were made
type file struct {
	Projects []Project `json:"projects"`
}

// Path of projects.json, in the folder every profile shares
func (p *Projects) path() string {
	return filepath.Join(p.config.Dir(), "projects.json")
}

// Takes the lock of the projects, waiting for another icebath that holds it: an error the person reads when it held it too long or the lock
// can't be taken
func (p *Projects) lock(ctx context.Context) (func(), error) {
	path := filepath.Join(p.config.Dir(), ".projects.lock")
	release, err := fsx.Lock(ctx, path, lockWait)
	switch {
	case err == nil:
		return release, nil
	case errors.Is(err, os.ErrDeadlineExceeded):
		return nil, errors.New("Another icebath is changing the projects, so this change was not made. Try it again.")
	case ctx.Err() != nil:
		return nil, err
	}
	return nil, fmt.Errorf("The lock of the projects %s can't be taken: %s. Check that you may write in %s, then try again.", path,
		reason(err), filepath.Dir(path))
}

// Runs the step under the lock of the projects, so no other window or icebath archives or deletes a project between what the step reads of
// it and what it does
func (p *Projects) holding(ctx context.Context, step func() error) error {
	release, err := p.lock(ctx)
	if err != nil {
		return err
	}
	defer release()
	return step()
}

// The projects as projects.json held them at one read, oldest first, shared by every read of it and never changed in place, with the place
// of each among them by its id
type Snapshot struct {
	projects []Project
	// Place of the project of each id, folded as strings.EqualFold folds it, the first of a fold winning
	ids map[string]int
}

// Snapshot of the projects, each id placed by its fold
func snapshot(projects []Project) Snapshot {
	ids := make(map[string]int, len(projects))
	for i, project := range projects {
		if _, taken := ids[fold(project.ID)]; !taken {
			ids[fold(project.ID)] = i
		}
	}
	return Snapshot{projects: projects, ids: ids}
}

// Text with each letter the least of those strings.EqualFold takes for it, so two texts fold the same exactly when EqualFold matches them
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

// Project of the id, archived ones too, found by its id alone in any case as Get finds it, a copy of its own; false for none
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

// Every project, oldest first, the archived ones too when asked, each a copy of its own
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

// Projects as the file holds them now, none when there is no file or it holds nothing, read again only once the file changed: a caller that
// only reads looks projects up in it with no copy of them all
func (p *Projects) Snapshot() (Snapshot, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	path := p.path()
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		p.kept, p.stamp = Snapshot{}, stamp{}
		return Snapshot{}, nil
	}
	if err != nil {
		return Snapshot{}, unreadable(path, reason(err))
	}
	if p.stamp.same(info) {
		return p.kept, nil
	}
	projects, now, err := read(path)
	if errors.Is(err, fs.ErrNotExist) {
		p.kept, p.stamp = Snapshot{}, stamp{}
		return Snapshot{}, nil
	}
	if err != nil {
		return Snapshot{}, unreadable(path, reason(err))
	}
	p.kept, p.stamp = snapshot(projects), now
	return p.kept, nil
}

// Projects as the file holds them, oldest first, none when there is no file or it holds nothing: read again only once the file changed, and
// handed out as a copy no caller changes the kept ones through
func (p *Projects) load() ([]Project, error) {
	kept, err := p.Snapshot()
	if err != nil {
		return nil, err
	}
	return copied(kept.projects), nil
}

// Projects the file at the path holds, and what tells the file as it was read: its facts are taken from the open file the bytes come from,
// so both are of one file however another icebath replaces it
func read(path string) ([]Project, stamp, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, stamp{}, err
	}
	defer f.Close()
	began := time.Now()
	info, err := f.Stat()
	if err != nil {
		return nil, stamp{}, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, stamp{}, err
	}
	var held file
	if len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &held); err != nil {
			return nil, stamp{}, err
		}
	}
	if err := check(held.Projects); err != nil {
		return nil, stamp{}, err
	}
	return held.Projects, stamp{file: info, size: info.Size(), at: info.ModTime(), read: began}, nil
}

// Why projects written into the file by hand can't be kept as they are, nil when they can: each needs an id and a slug no other has, a
// name, and folders by their whole paths no other project holds, and no name, mark, label or what it is for holds a control character,
// such as an escape a terminal acts on, as none typed anywhere may. The paths are cleaned on the way
func check(projects []Project) error {
	ids, slugs, owners := map[string]bool{}, map[string]bool{}, map[string]string{}
	for i := range projects {
		project := &projects[i]
		switch {
		case project.ID == "":
			return errors.New("a project has no id")
		case ids[strings.ToLower(project.ID)]:
			return fmt.Errorf("two projects have the id %s", project.ID)
		case !slugPattern.MatchString(project.Slug) || reserved(project.Slug) != nil:
			return fmt.Errorf("the project %s has the slug %s, which a project can't have", project.ID, strconv.Quote(project.Slug))
		case slugs[project.Slug]:
			return fmt.Errorf("two projects have the slug %s", project.Slug)
		case strings.TrimSpace(project.Name) == "":
			return fmt.Errorf("the project %s has no name", project.Slug)
		case controls(project.Name, false) || controls(project.Icon, false) || controls(project.Description, true):
			return fmt.Errorf("the project %s has a control character in its name, mark or what it is for", project.Slug)
		case len(project.Folders) == 0:
			return fmt.Errorf("the project %s has no folder", project.Slug)
		}
		ids[strings.ToLower(project.ID)], slugs[project.Slug] = true, true
		for j := range project.Folders {
			folder := &project.Folders[j]
			switch {
			case !filepath.IsAbs(folder.Path):
				return fmt.Errorf("the folder %s of the project %s is not a whole path", strconv.Quote(folder.Path), project.Slug)
			case controls(folder.Label, false):
				return fmt.Errorf("the folder %s of the project %s has a control character in its label", strconv.Quote(folder.Path),
					project.Slug)
			}
			folder.Path = filepath.Clean(folder.Path)
			switch owner, held := owners[key(folder.Path)]; {
			case held && owner == project.Slug:
				return fmt.Errorf("the project %s has the folder %s twice", project.Slug, folder.Path)
			case held:
				return fmt.Errorf("the folder %s is a folder of both %s and %s", folder.Path, owner, project.Slug)
			}
			owners[key(folder.Path)] = project.Slug
		}
	}
	return nil
}

// Refusal of a projects file that can't be read, or holds what no projects can be
func unreadable(path string, err error) error {
	return fmt.Errorf("The projects file %s can't be read: %s. Fix or move it to keep projects again.", path, err)
}

// What failed on the file system, without the step and the path the text around it names
func reason(err error) error {
	if failure, ok := errors.AsType[*fs.PathError](err); ok {
		return failure.Err
	}
	return err
}

// Copy of the projects, each with a list of folders of its own
func copied(projects []Project) []Project {
	projects = slices.Clone(projects)
	for i := range projects {
		projects[i].Folders = slices.Clone(projects[i].Folders)
	}
	return projects
}

// Copy of the project with a list of folders of its own
func clone(project Project) Project {
	project.Folders = slices.Clone(project.Folders)
	return project
}

// Writes the projects whole, so the next read takes them from the file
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
		return fmt.Errorf("The projects file %s can't be written: %s. Check that you may write in %s, then try again.", path, reason(err),
			filepath.Dir(path))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.kept, p.stamp = Snapshot{}, stamp{}
	return nil
}

// Changes the projects under the lock of the file, reading them again first as another icebath may have written them, and saves what change
// returns when it returns no error: every check that depends on the other projects runs inside change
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
