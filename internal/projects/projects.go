// Package projects manages named groups of workspace folders shared across profiles in projects.json.
package projects

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	projectsconfig "github.com/nickheyer/icebath/v2/internal/projects/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Project represents a named group of workspace folders.
type Project struct {
	// ID is p_ followed by eight hex digits.
	ID string `json:"id"`
	// Slug is the immutable lowercase identifier used in commands, branches, and boards.
	Slug string `json:"slug"`
	Name string `json:"name"`
	// Description summarizes the project purpose.
	Description string `json:"description,omitempty"`
	// Icon is an optional short prefix such as an emoji.
	Icon string `json:"icon,omitempty"`
	// Color is an optional accent color such as #4f8cff.
	Color string `json:"color,omitempty"`
	// Folders lists workspace paths in order, with the main folder first.
	Folders []Folder  `json:"folders"`
	Created time.Time `json:"created_at"`
	// Archived hides the project from active lists until restored.
	Archived bool `json:"archived,omitempty"`
}

// Folder represents a directory belonging to a project.
type Folder struct {
	// Path is the resolved absolute directory path.
	Path string `json:"path"`
	// Label is an optional role tag such as web.
	Label string    `json:"label,omitempty"`
	Added time.Time `json:"added_at"`
}

// Main returns the project's primary directory path.
func (p Project) Main() string {
	if len(p.Folders) == 0 {
		return ""
	}
	return p.Folders[0].Path
}

// Title returns the project name prefixed with its icon if set.
func (p Project) Title() string {
	if p.Icon == "" {
		return p.Name
	}
	return p.Icon + " " + p.Name
}

// paths returns the project's folder paths with the main folder first.
func (p Project) paths() []string {
	paths := make([]string, 0, len(p.Folders))
	for _, folder := range p.Folders {
		paths = append(paths, folder.Path)
	}
	return paths
}

// answers reports whether text matches the project by ID, slug, or name.
func (p Project) answers(text string) bool {
	text = strings.Join(strings.Fields(text), " ")
	return text != "" && (strings.EqualFold(text, p.ID) || strings.ToLower(text) == p.Slug || strings.EqualFold(text, p.Name))
}

// Board represents a task board that can be bound to a project.
type Board struct {
	Slug, Name string
	// Project is the bound project ID, or empty if unbound.
	Project string
}

// Hooks defines callbacks provided by features that integrate with projects.
type Hooks struct {
	// Boards lists unarchived task boards and their bound project IDs.
	Boards func() ([]Board, error)
	// Bind associates a task board with a project ID, or clears the binding when project is empty.
	Bind func(ctx context.Context, board, project string) error
	// Unbind clears a task board binding only if it is currently bound to project.
	Unbind func(ctx context.Context, board, project string) (bool, error)
	// Changed notifies listeners when projects or session memberships change.
	Changed func(ctx context.Context)
}

type Registrant interface {
	Hooks() Hooks
}

type Registry struct {
	registrants []Registrant
	// host is the owning Projects instance, or nil on the root registry.
	host *Projects
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host returns the owning Projects instance.
func (r *Registry) Host() *Projects {
	return r.host
}

// Hooks aggregates board and change hooks across all registered extensions.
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
				return fmt.Errorf("Board %s does not support project binding.", slug)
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
				return false, fmt.Errorf("Board %s does not support project binding.", slug)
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

// keeper finds the registrant that owns the named board.
func (r *Registry) keeper(board string) (Hooks, string, error) {
	if board = strings.TrimSpace(board); board == "" {
		return Hooks{}, "", errors.New("Specify the task board slug.")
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

// noBoard builds an error when a requested board slug is not found.
func noBoard(board string, known []string, err error) error {
	switch {
	case err != nil:
		return fmt.Errorf("Board %s could not be found because some task boards failed to load: %w", board, err)
	case len(known) == 0:
		return fmt.Errorf("Board %s does not exist. No task boards are configured.", board)
	}
	return fmt.Errorf("Board %s does not exist. Available boards: %s.", board, strs.And(known))
}

type Projects struct {
	Registry
	config *config.Config
	// sessions moves into projects and refreshes prompts on project updates.
	sessions *sessions.Sessions
	// terminal updates working directory tracking when sessions move.
	terminal *terminal.Terminal
	// mu guards the cached projects.json snapshot, its file stamp, and the last file version this process saw.
	mu    sync.Mutex
	kept  Snapshot
	stamp stamp
	// Version of projects.json this process last read or wrote ("" for no file), and whether it has looked at all, so a reload that
	// finds another version knows another process wrote it
	seen   string
	looked bool
	// changes carries the projects change signal to clients, nil until compose hands it over.
	changes atomic.Pointer[hooks.Changes]
	// realMu caches symlink-resolved directory paths for fast project lookups.
	realMu sync.Mutex
	real   map[string]realAt
	// moving and guard are optional callbacks for session moves and folder access checks.
	moving func(ctx context.Context, cfg *config.Config, moved Moved)
	guard  func(cfg *config.Config, path string) string
}

// Moving registers a listener for session directory changes.
func (p *Projects) Moving(fn func(ctx context.Context, cfg *config.Config, moved Moved)) {
	p.moving = fn
}

// Changing hands the projects host the carrier it raises a projects change on when another process rewrote projects.json.
func (p *Projects) Changing(changes *hooks.Changes) {
	p.changes.Store(changes)
}

// Guarding registers a folder access validator.
func (p *Projects) Guarding(unreadable func(cfg *config.Config, path string) string) {
	p.guard = unreadable
}

// New creates a Projects manager and registers its configuration settings.
func New(cfg *config.Config, stores *sessions.Sessions, host *terminal.Terminal) *Projects {
	p := &Projects{config: cfg, sessions: stores, terminal: host}
	p.Registry.host = p
	projectsconfig.Register(cfg, p.options)
	cfg.Guard(projectsconfig.Active, config.Guard{Check: p.checkActive, Write: p.writeActive})
	return p
}

// Register attaches a project hook registrant.
func (p *Projects) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = p
	}
	p.Registry.Register(registrant)
}
