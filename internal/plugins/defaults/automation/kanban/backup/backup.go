package backup

import (
	"context"
	"database/sql"
	"path"
	"path/filepath"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
)

type kept struct{}

func Register(registry *backup.Registry) {
	registry.Register(kept{})
}

// The boards every profile shares, wherever the settings keep them: each board's file of tasks and what it says of itself, which a store
// opens anew once a restore replaced them, and the attachments, logs and workspaces of its tasks
func (kept) Keeps(cfg *config.Config) []backup.Kept {
	home := board.Home(cfg)
	boards := filepath.Join(home, "boards", "*")
	return []backup.Kept{
		{Path: home, Shared: true, Kind: backup.State, Database: true, Title: "Task boards"},
		{Path: filepath.Join(boards, "attachments"), Shared: true, Title: "Attachments of tasks"},
		{Path: filepath.Join(boards, "logs"), Shared: true, Title: "Logs of tasks"},
		{Path: filepath.Join(boards, "workspaces"), Shared: true, Title: "Workspaces of tasks"},
	}
}

// How many tasks the file of a board holds
func (kept) Count(ctx context.Context, at backup.Kept, file string) (int64, string, bool) {
	if !at.Database || at.Title != "Task boards" || path.Base(filepath.ToSlash(at.Path)) != "kanban.db" {
		return 0, "", false
	}
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(file)+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return 0, "", false
	}
	defer db.Close()
	var n int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks`).Scan(&n); err != nil {
		return 0, "", false
	}
	return n, "tasks", true
}
