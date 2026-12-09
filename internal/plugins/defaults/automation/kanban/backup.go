package kanban

import (
	"context"
	"database/sql"
	"path"
	"path/filepath"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// The boards every profile shares, wherever the settings keep them: each board's file of tasks and what it says of itself, which a store
// opens again once a restore replaced them, and the attachments, logs and workspaces of its tasks
func (kept) Keeps(cfg *config.Config) []backup.Kept {
	home := board.Home(cfg)
	boards := filepath.Join(home, "boards", "*")
	return []backup.Kept{
		{Path: home, Shared: true, Kind: backup.State, Database: true, Title: "Task boards"},
		{Path: filepath.Join(boards, "attachments"), Shared: true, Title: "Task attachments"},
		{Path: filepath.Join(boards, "logs"), Shared: true, Title: "Task logs"},
		{Path: filepath.Join(boards, "workspaces"), Shared: true, Title: "Task workspaces"},
	}
}

// How many tasks and task events the file of a board holds, both read on one connection in one read transaction so they agree. A file
// that is no board, or that can't be read, is not counted, which never means it holds none
func (kept) Tally(ctx context.Context, at backup.Kept, file string) ([]backup.Tally, bool) {
	if !at.Database || at.Title != "Task boards" || path.Base(filepath.ToSlash(at.Path)) != "kanban.db" {
		return nil, false
	}
	uri, err := sqlitex.URI(file, "mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, false
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, false
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, false
	}
	defer tx.Rollback()
	var tasks, events int64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks`).Scan(&tasks); err != nil {
		return nil, false
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_events`).Scan(&events); err != nil {
		return nil, false
	}
	return []backup.Tally{{N: tasks, What: "tasks"}, {N: events, What: "events"}}, true
}
