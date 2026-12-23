package board

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Rename updates assignee, creator, comment author, run profile, event payload, and subscription references from old to renamed across
// active and archived boards.
func (b *Boards) Rename(ctx context.Context, old, renamed string) (tasks, follows int, err error) {
	if old == "" || renamed == "" || old == renamed {
		return 0, 0, nil
	}
	boards, err := b.List(true)
	if err != nil {
		return 0, 0, err
	}
	var errs []error
	for _, board := range boards {
		if !board.Archived {
			s, err := b.Open(board.Slug)
			if err != nil {
				errs = append(errs, fmt.Errorf("board %s: %w", board.Slug, err))
			} else {
				given, heard := 0, 0
				err = s.write(ctx, func(t *tx) error {
					var err error
					given, heard, err = renameIn(ctx, t, old, renamed)
					return err
				})
				if err != nil {
					errs = append(errs, fmt.Errorf("board %s: %w", board.Slug, err))
				} else {
					tasks, follows = tasks+given, follows+heard
				}
			}
		}
		// Update archived board snapshots so restoring them preserves renamed profile references.
		for _, folder := range b.archives(board.Slug) {
			given, heard := 0, 0
			err := b.aside(ctx, filepath.Join(folder, "kanban.db"), func(q sqlitex.Querier) error {
				var err error
				given, heard, err = renameIn(ctx, q, old, renamed)
				return err
			})
			if err != nil {
				errs = append(errs, fmt.Errorf("archived board %s (%s): %w", board.Slug, folder, err))
				continue
			}
			tasks, follows = tasks+given, follows+heard
		}
	}
	return tasks, follows, errors.Join(errs...)
}

// renameIn replaces profile references in tasks, comments, runs, event payloads, and subscriptions, returning updated task and
// subscription counts.
func renameIn(ctx context.Context, q sqlitex.Querier, old, renamed string) (int, int, error) {
	assigned, err := q.ExecContext(ctx, `UPDATE tasks SET assignee = ? WHERE assignee = ?`, renamed, old)
	if err != nil {
		return 0, 0, err
	}
	given, err := assigned.RowsAffected()
	if err != nil {
		return 0, 0, err
	}
	if _, err := q.ExecContext(ctx, `UPDATE tasks SET created_by = ? WHERE created_by = ?`, renamed, old); err != nil {
		return 0, 0, err
	}
	if _, err := q.ExecContext(ctx, `UPDATE task_comments SET author = ? WHERE author = ?`, renamed, old); err != nil {
		return 0, 0, err
	}
	if _, err := q.ExecContext(ctx, `UPDATE task_runs SET profile = ? WHERE profile = ?`, renamed, old); err != nil {
		return 0, 0, err
	}
	for _, field := range []string{"$.implementer", "$.reviewer", "$.root_assignee", "$.author"} {
		if _, err := q.ExecContext(ctx, `UPDATE task_events SET payload = json_set(payload, ?, ?) `+
			`WHERE json_valid(payload) AND json_extract(payload, ?) = ?`, field, renamed, field, old); err != nil {
			return 0, 0, err
		}
	}
	followed, err := q.ExecContext(ctx, `UPDATE subscriptions SET profile = ? WHERE profile = ?`, renamed, old)
	if err != nil {
		return 0, 0, err
	}
	heard, err := followed.RowsAffected()
	if err != nil {
		return 0, 0, err
	}
	return int(given), int(heard), nil
}

// Pins makes the model pins of kanban tasks follow a provider the profile of their assignee renamed or removed, as a provider.Follower of
// the provider registry (FollowProvider).
type Pins struct {
	Boards *Boards
}

// Specs declares no provider kinds: Pins registers only to be told of provider changes.
func (Pins) Specs() []provider.Spec { return nil }

// Follow makes the tasks assigned to the profile cfg is for follow change (FollowProvider). A change of an account changes nothing here:
// tasks pin no account. Following the same change again changes nothing, so a change a crash interrupted is followed once more safely
// (provider.Registry.Changes).
func (p Pins) Follow(ctx context.Context, cfg *config.Config, change provider.Change) ([]string, error) {
	if change.Account != "" {
		return nil, nil
	}
	moved, err := p.Boards.FollowProvider(ctx, cfg.Profile(), change.Provider, change.To)
	if moved == 0 {
		return nil, err
	}
	return []string{strs.Count(moved, "kanban task")}, err
}

// FollowProvider makes the model pins of the tasks assigned to profile follow a provider of that profile renamed, from from to to, or
// removed, with to empty: a pin naming the provider takes its new name, or is cleared, model and provider both, so the task runs on its
// assignee's default model, as a session's pick of a removed provider is dropped. Its other settings stay as they are. It covers active
// and archived boards, as Rename does, records the change in each task's log and tells the task's hooks of it, and reports how many
// tasks of active boards changed. Following the same change again changes nothing.
func (b *Boards) FollowProvider(ctx context.Context, profile, from, to string) (int, error) {
	if profile == "" || from == "" || from == to {
		return 0, nil
	}
	boards, err := b.List(true)
	if err != nil {
		return 0, err
	}
	var errs []error
	moved := 0
	for _, board := range boards {
		// A board nobody made yet, as the default board is until its first task, holds no task to follow, and is not made for this.
		if !board.Archived && b.Made(board.Slug) {
			s, err := b.Open(board.Slug)
			if err != nil {
				errs = append(errs, fmt.Errorf("board %s: %w", board.Slug, err))
			} else {
				n := 0
				err = s.write(ctx, func(t *tx) error {
					var err error
					n, err = t.followProvider(profile, from, to)
					return err
				})
				if err != nil {
					errs = append(errs, fmt.Errorf("board %s: %w", board.Slug, err))
				} else {
					moved += n
				}
			}
		}
		// Archived board snapshots follow too, so a board restored later pins the provider by the name it has.
		for _, folder := range b.archives(board.Slug) {
			err := b.aside(ctx, filepath.Join(folder, "kanban.db"), func(q sqlitex.Querier) error { return providerIn(ctx, q, profile, from, to) })
			if err != nil {
				errs = append(errs, fmt.Errorf("archived board %s (%s): %w", board.Slug, folder, err))
			}
		}
	}
	return moved, errors.Join(errs...)
}

// followProvider is FollowProvider for the tasks of one active board, within its write transaction, returning how many changed.
func (t *tx) followProvider(profile, from, to string) (int, error) {
	rows, err := t.Query(`SELECT id FROM tasks WHERE assignee = ? AND provider = ? ORDER BY id`, profile, from)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	actor := "provider " + from + " renamed"
	if to == "" {
		actor = "provider " + from + " removed"
	}
	for _, id := range ids {
		task, err := t.task(id)
		if err != nil {
			return 0, err
		}
		model, changed := task.Model, []string{"provider"}
		if to == "" && model != "" {
			model, changed = "", []string{"model", "provider"}
		}
		if _, err := t.Exec(`UPDATE tasks SET model = ?, provider = ? WHERE id = ?`, model, to, id); err != nil {
			return 0, err
		}
		if err := t.event(id, 0, EventModel, map[string]any{"model": model, "provider": to, "effort": task.Effort, "actor": actor}); err != nil {
			return 0, err
		}
		t.fire(task.Assignee, id, hooks.BoardTaskUpdated{Board: t.about(task), Assignee: task.Assignee, Run: task.Run, Changed: changed})
	}
	return len(ids), nil
}

// providerIn is FollowProvider for the tasks of an archived board snapshot.
func providerIn(ctx context.Context, q sqlitex.Querier, profile, from, to string) error {
	if to != "" {
		_, err := q.ExecContext(ctx, `UPDATE tasks SET provider = ? WHERE assignee = ? AND provider = ?`, to, profile, from)
		return err
	}
	_, err := q.ExecContext(ctx, `UPDATE tasks SET provider = '', model = '' WHERE assignee = ? AND provider = ?`, profile, from)
	return err
}

// Unfollow deletes all subscriptions belonging to profile across active and archived boards.
func (b *Boards) Unfollow(ctx context.Context, profile string) (int, error) {
	if profile == "" {
		return 0, nil
	}
	boards, err := b.List(true)
	if err != nil {
		return 0, err
	}
	var errs []error
	dropped := 0
	for _, board := range boards {
		if !board.Archived {
			s, err := b.Open(board.Slug)
			if err != nil {
				errs = append(errs, fmt.Errorf("board %s: %w", board.Slug, err))
			} else {
				gone := 0
				err = s.write(ctx, func(t *tx) error {
					var err error
					gone, err = unfollowIn(ctx, t, profile)
					return err
				})
				if err != nil {
					errs = append(errs, fmt.Errorf("board %s: %w", board.Slug, err))
				} else {
					dropped += gone
				}
			}
		}
		for _, folder := range b.archives(board.Slug) {
			gone := 0
			err := b.aside(ctx, filepath.Join(folder, "kanban.db"), func(q sqlitex.Querier) error {
				var err error
				gone, err = unfollowIn(ctx, q, profile)
				return err
			})
			if err != nil {
				errs = append(errs, fmt.Errorf("archived board %s (%s): %w", board.Slug, folder, err))
				continue
			}
			dropped += gone
		}
	}
	return dropped, errors.Join(errs...)
}

// unfollowIn deletes subscriptions for profile and returns the number removed.
func unfollowIn(ctx context.Context, q sqlitex.Querier, profile string) (int, error) {
	gone, err := q.ExecContext(ctx, `DELETE FROM subscriptions WHERE profile = ?`, profile)
	if err != nil {
		return 0, err
	}
	n, err := gone.RowsAffected()
	return int(n), err
}

// aside runs change in a transaction against an uncached archived board database.
func (b *Boards) aside(ctx context.Context, path string, change func(q sqlitex.Querier) error) error {
	if !fsx.IsFile(path) {
		return nil
	}
	uri, err := b.source(path)
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return err
	}
	defer db.Close()
	begun, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer begun.Rollback()
	if err := change(begun); err != nil {
		return err
	}
	return begun.Commit()
}
