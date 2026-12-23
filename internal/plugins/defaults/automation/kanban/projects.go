package kanban

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/lotekrelay/icebath/v2/internal/projects"
)

// registrant integrates shared task boards with the project registry.
type registrant struct {
	boards *board.Boards
}

func registerProjects(registry *projects.Registry, boards *board.Boards) {
	registry.Register(registrant{boards: boards})
}

func (r registrant) Hooks() projects.Hooks {
	return projects.Hooks{Boards: r.list, Bind: r.bind, Unbind: r.unbind}
}

// list returns non-archived boards with their bound project IDs.
func (r registrant) list() ([]projects.Board, error) {
	boards, err := r.boards.List(false)
	if err != nil {
		return nil, err
	}
	out := make([]projects.Board, len(boards))
	for i, found := range boards {
		out[i] = projects.Board{Slug: found.Slug, Name: found.Name, Project: found.Project}
	}
	return out, nil
}

// bind associates a board with a project ID, or clears the binding when empty.
func (r registrant) bind(_ context.Context, slug, project string) error {
	_, err := r.boards.Change(slug, board.BoardSpec{Project: &project})
	return err
}

// unbind clears the board's project binding if it is still bound to project.
func (r registrant) unbind(_ context.Context, slug, project string) (bool, error) {
	return r.boards.Unbind(slug, project)
}
