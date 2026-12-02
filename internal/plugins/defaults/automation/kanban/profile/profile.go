package profile

import (
	"context"
	"errors"
	"slices"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/dispatch"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The task board as profiles come and go: an attempt of a profile going on here holds its folder from a rename or a delete; a renamed
// profile keeps its tasks, runs and follows on every board and its place in the settings of the board under its new name; a deleted one
// takes the follows of its chats and sessions and its place in those settings with it. The boards are shared by every profile, so none of
// this lies in the profile's folder. The attempts of a profile end through the runner host, whose registrant the dispatcher is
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

// Drops the follows of the profile's chats and sessions on every board, archived ones too, which nothing can tell once the profile is
// gone, and the profile from the settings of the board. Its tasks keep its name, so a person gives them to another profile rather than the
// board running them as one they were not meant for
func (r registrant) Delete(name string) error {
	var errs []error
	if _, err := r.boards.Unfollow(context.Background(), name); err != nil {
		errs = append(errs, &profile.StoreError{Store: "the task board", Err: err})
	}
	if err := r.settle(name, ""); err != nil {
		errs = append(errs, &profile.StoreError{Store: "the settings of the task board", Err: err})
	}
	return errors.Join(errs...)
}

// Gives the new name to the profile's tasks, runs and follows on every board and to its place in the settings of the board, saying how
// many tasks and follows moved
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
		lines = append(lines, "Moved "+strs.And(moved)+" of the task board to the new name.")
	}
	if err := r.settle(old, renamed); err != nil {
		errs = append(errs, &profile.StoreError{Store: "the settings of the task board", Err: err})
	}
	return lines, errors.Join(errs...)
}

// Puts the new name, or none for a profile deleted, in the place of the profile in the settings of the board that name profiles: the
// default profile and the planner go back to theirs without it, and it leaves the allowed profiles. A deleted profile that was the only
// one allowed stays, so no profile starts tasks it was never allowed to
func (r registrant) settle(name, renamed string) error {
	return settle(r.boards.Settings(""), name, renamed)
}

// Puts the new name, or none, in the place of the profile in the shared settings of the board, as settle says. Each setting is changed as
// it is written: a profile named by a reference to a variable is the variable's to change, so the reference stays as it is written and no
// variable's value is written in its place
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
	allowed := cast.ToStringSlice(cfg.Written(kanbanconfig.Profiles))
	if !slices.Contains(allowed, name) {
		return errors.Join(errs...)
	}
	var kept []string
	for _, each := range allowed {
		switch {
		case each != name:
			kept = append(kept, each)
		case renamed != "":
			kept = append(kept, renamed)
		}
	}
	if len(kept) > 0 {
		errs = append(errs, cfg.Set(kanbanconfig.Profiles, strs.Unique(kept)))
	}
	return errors.Join(errs...)
}
