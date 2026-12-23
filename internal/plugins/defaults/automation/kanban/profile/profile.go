package profile

import (
	"context"
	"errors"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/dispatch"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// registrant hooks profile lifecycle events (active-worker checks, renames, deletes) into the shared task boards and kanban settings.
type registrant struct {
	boards     *board.Boards
	dispatcher *dispatch.Dispatcher
}

func Register(registry *profile.Registry, boards *board.Boards, dispatcher *dispatch.Dispatcher) {
	registry.Register(registrant{boards: boards, dispatcher: dispatcher})
}

func (r registrant) Holds(name string) string {
	return r.dispatcher.Holds(name)
}

// Delete removes the profile's subscriptions across all boards and clears its references in kanban settings.
// Existing tasks retain the deleted profile name so an operator can reassign them explicitly.
func (r registrant) Delete(name string) error {
	var errs []error
	if _, err := r.boards.Unfollow(context.Background(), name); err != nil {
		errs = append(errs, &profile.StoreError{Store: "the task board", Err: err})
	}
	if err := r.settle(name, ""); err != nil {
		errs = append(errs, &profile.StoreError{Store: "the task board settings", Err: err})
	}
	return errors.Join(errs...)
}

// Move updates tasks, runs, subscriptions, and kanban settings when a profile is renamed.
func (r registrant) Move(old, renamed string) ([]string, error) {
	var errs []error
	tasks, follows, err := r.boards.Rename(context.Background(), old, renamed)
	if err != nil {
		errs = append(errs, &profile.StoreError{Store: "the task board", Err: err})
	}
	var lines []string
	var moved []string
	if tasks > 0 {
		moved = append(moved, strs.Count(tasks, "task"))
	}
	if follows > 0 {
		moved = append(moved, strs.Count(follows, "follow"))
	}
	if len(moved) > 0 {
		lines = append(lines, "Moved "+strs.And(moved)+" on the task board to the new profile name.")
	}
	if err := r.settle(old, renamed); err != nil {
		errs = append(errs, &profile.StoreError{Store: "the task board settings", Err: err})
	}
	return lines, errors.Join(errs...)
}

// settle updates or clears profile references in shared kanban settings.
// If deleting the last allowed profile, the entry is retained so other profiles do not unexpectedly become eligible.
func (r registrant) settle(name, renamed string) error {
	return settle(r.boards.Settings(""), name, renamed)
}

// settle updates literal profile references in cfg while preserving env-var references such as ${VAR}.
func settle(cfg *config.Config, name, renamed string) error {
	var errs []error
	for _, key := range []string{kanbanconfig.DefaultAssignee, kanbanconfig.Planner} {
		if cast.ToString(cfg.Written(key)) != name {
			continue
		}
		var value any
		if renamed != "" {
			value = renamed
		}
		errs = append(errs, cfg.Set(key, value))
	}
	if kept, named := cfg.Replaced(kanbanconfig.Profiles, name, renamed); named && len(kept) > 0 {
		errs = append(errs, cfg.Set(kanbanconfig.Profiles, kept))
	}
	return errors.Join(errs...)
}
