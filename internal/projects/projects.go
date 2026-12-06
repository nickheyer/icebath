// Package projects is the named groups of folders of this computer sessions work in, such as a repository and the ones always opened with
// it: kept once for every profile in projects.json of the folder they share, each with a slug branches and commands name it by and a main
// folder its sessions and task worktrees start in. A session is in the project whose folder holds its own, the innermost winning, and a
// profile's sessions start in the main folder of the project it works in when nothing names a folder. Features that keep boards of tasks
// bind them to projects through hooks, and hear as sessions move into projects and projects change
package projects

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	projectsconfig "github.com/nickheyer/icebath/v2/internal/projects/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// A named group of folders of this computer sessions work in
type Project struct {
	// p_ and eight hex digits
	ID string `json:"id"`
	// Lower case handle commands, branches and the task board name it by, never changed
	Slug string `json:"slug"`
	Name string `json:"name"`
	// What it is for, empty when nothing is said
	Description string `json:"description,omitempty"`
	// Short mark shown before its name, such as an emoji, empty for none
	Icon string `json:"icon,omitempty"`
	// Main folder first, then the others in the order they were added. Never empty
	Folders []Folder  `json:"folders"`
	Created time.Time `json:"created_at"`
	// Hidden from the lists and holding no session until it is restored
	Archived bool `json:"archived,omitempty"`
}

// A folder of a project
type Folder struct {
	// Whole path, its links resolved
	Path string `json:"path"`
	// What the folder is to the project, such as web, empty for none
	Label string    `json:"label,omitempty"`
	Added time.Time `json:"added_at"`
}

// Folder its sessions start in and its tasks make their worktrees from
func (p Project) Main() string {
	if len(p.Folders) == 0 {
		return ""
	}
	return p.Folders[0].Path
}

// Name as a user reads it, its mark before it when it has one
func (p Project) Title() string {
	if p.Icon == "" {
		return p.Name
	}
	return p.Icon + " " + p.Name
}

// Paths of the project's folders, the main one first
func (p Project) paths() []string {
	paths := make([]string, 0, len(p.Folders))
	for _, folder := range p.Folders {
		paths = append(paths, folder.Path)
	}
	return paths
}

// answers reports whether the text matches the project the same way Get does: by id, slug or name, in any case
func (p Project) answers(text string) bool {
	text = strings.Join(strings.Fields(text), " ")
	return text != "" && (strings.EqualFold(text, p.ID) || strings.ToLower(text) == p.Slug || strings.EqualFold(text, p.Name))
}

// A board of tasks a feature keeps, such as one of the task board, which a project can be bound to
type Board struct {
	Slug, Name string
	// Id of the project the board's new tasks are linked to, empty for none
	Project string
}

// What a feature that works with projects adds to them, each part left nil when it has none
type Hooks struct {
	// Boards of tasks the feature keeps that are not archived, each with the project it is bound to
	Boards func() ([]Board, error)
	// Binds the board of the slug to the project of the id, so the board's new tasks are linked to it from then on, or to none for an empty
	// id
	Bind func(ctx context.Context, board, project string) error
	// Binds the board of the slug to none while it is bound to the project of the id, as a project archived or deleted lets go of its
	// boards, a board bound to another since left as it is: whether it was let go of. A binding to none stands in where it is nil
	Unbind func(ctx context.Context, board, project string) (bool, error)
	// Hears that a session moved into a project or a project changed, such as to show again the project each session works in
	Changed func(ctx context.Context)
}

type Registrant interface {
	Hooks() Hooks
}

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Projects
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host the registry is nested in, through which plugins find, change and enter projects
func (r *Registry) Host() *Projects {
	return r.host
}

// Hooks of every registrant: the boards of them all, a binding and a letting go by the one that keeps the board, and every hearing in turn
func (r *Registry) Hooks() Hooks {
	return Hooks{
		Boards: func() ([]Board, error) {
			var boards []Board
			var errs []error
			for _, registrant := range r.registrants {
				if list := registrant.Hooks().Boards; list != nil {
					found, err := list()
					boards = append(boards, found...)
					errs = append(errs, err)
				}
			}
			return boards, errors.Join(errs...)
		},
		Bind: func(ctx context.Context, board, project string) error {
			hooks, slug, err := r.keeper(board)
			switch {
			case err != nil:
				return err
			case hooks.Bind == nil:
				return fmt.Errorf("The board %s belongs to a feature that does not bind boards to projects.", slug)
			}
			return hooks.Bind(ctx, slug, project)
		},
		Unbind: func(ctx context.Context, board, project string) (bool, error) {
			hooks, slug, err := r.keeper(board)
			switch {
			case err != nil:
				return false, err
			case hooks.Unbind != nil:
				return hooks.Unbind(ctx, slug, project)
			case hooks.Bind == nil:
				return false, fmt.Errorf("The board %s belongs to a feature that does not bind boards to projects.", slug)
			}
			if err := hooks.Bind(ctx, slug, ""); err != nil {
				return false, err
			}
			return true, nil
		},
		Changed: func(ctx context.Context) {
			for _, registrant := range r.registrants {
				if changed := registrant.Hooks().Changed; changed != nil {
					changed(ctx)
				}
			}
		},
	}
}

// Hooks of the registrant that keeps the board of the slug, in any case, and the slug as it lists the board: an error the user reads
// when no registrant does
func (r *Registry) keeper(board string) (Hooks, string, error) {
	if board = strings.TrimSpace(board); board == "" {
		return Hooks{}, "", errors.New("Give the task board's slug.")
	}
	var known []string
	var errs []error
	for _, registrant := range r.registrants {
		hooks := registrant.Hooks()
		if hooks.Boards == nil {
			continue
		}
		found, err := hooks.Boards()
		errs = append(errs, err)
		for _, kept := range found {
			if strings.EqualFold(kept.Slug, board) {
				return hooks, kept.Slug, nil
			}
			known = append(known, kept.Slug)
		}
	}
	return Hooks{}, "", noBoard(board, known, errors.Join(errs...))
}

// Refusal of a board no feature keeps, naming the boards there are, or why they could not all be read
func noBoard(board string, known []string, err error) error {
	switch {
	case err != nil:
		return fmt.Errorf("The board %s was not found because some task boards could not be read: %w", board, err)
	case len(known) == 0:
		return fmt.Errorf("There is no board %s. No task boards exist here.", board)
	}
	return fmt.Errorf("There is no board %s. The boards are %s.", board, strs.And(known))
}

type Projects struct {
	Registry
	config *config.Config
	// Store whose sessions move into projects and whose prompts are built again as projects change
	sessions *sessions.Sessions
	// Terminal whose commands of a session move with it
	terminal *terminal.Terminal
	// Guards what was kept of projects.json: the projects as it held them when last read, and what tells whether it was written since
	mu    sync.Mutex
	kept  Snapshot
	stamp stamp
	// Folders with their links followed, as they led when each was last looked at, kept a moment for what asks again and again which
	// project a folder is in
	realMu sync.Mutex
	real   map[string]realAt
	// What hears of each session that moved to another folder, and why the tools of a profile may not read a folder. nil for nothing
	moving func(ctx context.Context, cfg *config.Config, moved Moved)
	guard  func(cfg *config.Config, path string) string
}

// Hands over what hears of each session that moved to another folder, such as the hook point on_session_move
func (p *Projects) Moving(fn func(ctx context.Context, cfg *config.Config, moved Moved)) {
	p.moving = fn
}

// Hands over why the tools of a profile may not read a path, empty when they may, which a session may not move into a folder against
func (p *Projects) Guarding(unreadable func(cfg *config.Config, path string) string) {
	p.guard = unreadable
}

// Registers the setting of the project each profile works in, owned by the host
func New(cfg *config.Config, stores *sessions.Sessions, host *terminal.Terminal) *Projects {
	p := &Projects{config: cfg, sessions: stores, terminal: host}
	p.Registry.host = p
	projectsconfig.Register(cfg, p.options)
	cfg.Guard(projectsconfig.Active, config.Guard{Check: p.checkActive, Write: p.writeActive})
	return p
}

// Adds a registrant. A registry nested in the host reaches it through Host
func (p *Projects) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = p
	}
	p.Registry.Register(registrant)
}
