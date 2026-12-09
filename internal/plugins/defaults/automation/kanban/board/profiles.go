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

// Gives the new name of a renamed profile to every task given to it or made by it, every run it ran and every follow of its chats and
// sessions on the boards, each board in one write, so its tasks start as it, its next attempt goes on in the session an interrupted one
// left and its follows are told as before. The folders boards were archived to too, so a board brought back works as it did: how many
// tasks and follows moved. A board that can't be opened or written is named in the error and the others move all the same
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
				errs = append(errs, fmt.Errorf("the board %s: %w", board.Slug, err))
			} else {
				given, heard := 0, 0
				err = s.write(ctx, func(t *tx) error {
					var err error
					given, heard, err = renameIn(ctx, t, old, renamed)
					return err
				})
				if err != nil {
					errs = append(errs, fmt.Errorf("the board %s: %w", board.Slug, err))
				} else {
					tasks, follows = tasks+given, follows+heard
				}
			}
		}
		// A board archived before, under the slug of this one or of a board archived now, keeps its tasks for when it comes back
		for _, folder := range b.archives(board.Slug) {
			given, heard := 0, 0
			err := b.aside(ctx, filepath.Join(folder, "kanban.db"), func(q sqlitex.Querier) error {
				var err error
				given, heard, err = renameIn(ctx, q, old, renamed)
				return err
			})
			if err != nil {
				errs = append(errs, fmt.Errorf("the board %s archived to %s: %w", board.Slug, folder, err))
				continue
			}
			tasks, follows = tasks+given, follows+heard
		}
	}
	return tasks, follows, errors.Join(errs...)
}

// Puts the new name of a profile in the place of the old in the tasks, runs and follows the querier reaches. How many tasks and follows
// took it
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
	if _, err := q.ExecContext(ctx, `UPDATE task_runs SET profile = ? WHERE profile = ?`, renamed, old); err != nil {
		return 0, 0, err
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

// Drops every follow of the chats and sessions of a deleted profile on the boards, the folders boards were archived to too, so nothing is
// told through a profile that is gone and no profile made later under its name hears of tasks it never followed: how many. A board that
// can't be opened or written is named in the error and the follows of the others go all the same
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
				errs = append(errs, fmt.Errorf("the board %s: %w", board.Slug, err))
			} else {
				gone := 0
				err = s.write(ctx, func(t *tx) error {
					var err error
					gone, err = unfollowIn(ctx, t, profile)
					return err
				})
				if err != nil {
					errs = append(errs, fmt.Errorf("the board %s: %w", board.Slug, err))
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
				errs = append(errs, fmt.Errorf("the board %s archived to %s: %w", board.Slug, folder, err))
				continue
			}
			dropped += gone
		}
	}
	return dropped, errors.Join(errs...)
}

// Drops the follows of the profile the querier reaches. How many
func unfollowIn(ctx context.Context, q sqlitex.Querier, profile string) (int, error) {
	gone, err := q.ExecContext(ctx, `DELETE FROM subscriptions WHERE profile = ?`, profile)
	if err != nil {
		return 0, err
	}
	n, err := gone.RowsAffected()
	return int(n), err
}

// Runs the change on the file of a board archived to a folder, which no store opens: on connections of its own closed after, in one
// transaction. Nothing for a folder with no file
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
