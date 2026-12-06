package kanban

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/nickheyer/icebath/v2/internal/projects"
)

// The boards of the task board as projects bind them: listed with the project each is bound to, bound as a project asks, and let go of as
// a project archived or deleted lets go of its boards
type registrant struct {
	boards *board.Boards
}

func registerProjects(registry *projects.Registry, boards *board.Boards) {
	registry.Register(registrant{boards: boards})
}

func (r registrant) Hooks() projects.Hooks {
	return projects.Hooks{Boards: r.list, Bind: r.bind, Unbind: r.unbind}
}

// Boards that are not archived, each with the project its new tasks are linked to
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

// Binds the board to the project of the id, or to none
func (r registrant) bind(_ context.Context, slug, project string) error {
	_, err := r.boards.Change(slug, board.BoardSpec{Project: &project})
	return err
}

// Binds the board to none while it is bound to the project of the id, a board bound to another since left as it is: whether it was let go
// of
func (r registrant) unbind(_ context.Context, slug, project string) (bool, error) {
	return r.boards.Unbind(slug, project)
}
