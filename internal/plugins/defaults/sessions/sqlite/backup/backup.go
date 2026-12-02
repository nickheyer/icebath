package backup

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type kept struct{}

func Register(registry *backup.Registry) {
	registry.Register(kept{})
}

// File of the database the settings of the profile name, empty when they name none whole
func file(cfg *config.Config) string {
	path := fsx.ExpandHome(strings.TrimSpace(cfg.GetString(sqliteconfig.Path)))
	if !filepath.IsAbs(path) {
		return ""
	}
	return filepath.Clean(path)
}

// The database of the sessions of every profile, wherever the settings keep it
func (kept) Keeps(cfg *config.Config) []backup.Kept {
	path := file(cfg)
	if path == "" {
		return nil
	}
	return []backup.Kept{{Path: path, Shared: true, Kind: backup.State, Database: true, Title: "Sessions"}}
}

// Whether the entry names the database the settings name
func mine(cfg *config.Config, at backup.Kept) bool {
	path := file(cfg)
	if path == "" || !at.Database {
		return false
	}
	if filepath.IsAbs(at.Path) {
		return fsx.Resolved(at.Path) == fsx.Resolved(path)
	}
	return at.Shared && fsx.Resolved(filepath.Join(cfg.Dir(), filepath.FromSlash(at.Path))) == fsx.Resolved(path)
}

// A database of sessions holds the tables of the sessions and their messages
func (kept) Check(ctx context.Context, cfg *config.Config, at backup.Kept, path string) string {
	if !mine(cfg, at) {
		return ""
	}
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return err.Error()
	}
	defer db.Close()
	var tables int
	err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN ('sessions', 'messages')`).Scan(&tables)
	switch {
	case err != nil:
		return "SQLite can't read its tables: " + err.Error()
	case tables < 2:
		return "it holds no sessions and messages tables, so it is no database of sessions"
	}
	return ""
}

// How many sessions a database of sessions holds
func (kept) Count(ctx context.Context, at backup.Kept, path string) (int64, string, bool) {
	if !at.Database || at.Title != "Sessions" {
		return 0, "", false
	}
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return 0, "", false
	}
	defer db.Close()
	var n int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&n); err != nil {
		return 0, "", false
	}
	return n, "sessions", true
}
