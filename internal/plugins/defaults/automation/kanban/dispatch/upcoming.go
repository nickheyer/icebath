package dispatch

import (
	"context"
	"fmt"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
)

// Upcoming names a board that holds a task the dispatcher acts on without a person, so an idle server stays up for it rather than
// exiting before the task starts or settles. It reads the boards only, and a board that cannot be read returns an error, which keeps
// the server up too. Nothing is upcoming while task starting is off.
func (d *Dispatcher) Upcoming(ctx context.Context, _ *config.Config) (string, error) {
	if !d.config.GetBool(kanbanconfig.Enabled) {
		return "", nil
	}
	boards, err := d.boards.List(false)
	if err != nil {
		return "", err
	}
	for _, listed := range boards {
		if !d.boards.Made(listed.Slug) {
			continue
		}
		store := d.open(listed.Slug)
		if store == nil {
			return "", fmt.Errorf("the board %s could not be read", listed.Slug)
		}
		// The statuses the dispatcher acts on without a person: it starts scheduled and ready tasks, settles running ones and reviews
		// finished ones.
		for _, status := range []string{board.Scheduled, board.Ready, board.Running, board.Review} {
			tasks, err := store.Tasks(ctx, board.Filter{Status: status, Limit: 1})
			if err != nil {
				return "", err
			}
			if len(tasks) > 0 {
				return "kanban work on the board " + listed.Slug, nil
			}
		}
	}
	return "", nil
}
