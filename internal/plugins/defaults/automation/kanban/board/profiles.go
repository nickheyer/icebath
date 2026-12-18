package board

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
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
