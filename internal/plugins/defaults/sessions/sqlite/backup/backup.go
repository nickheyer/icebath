package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

type kept struct{}

func Register(registry *backup.Registry) {
	registry.Register(kept{})
}

// sequenced lists tables with AUTOINCREMENT sequences that must not regress on restore.
var sequenced = []string{"runtime_epochs", "admissions"}

// file returns the cleaned absolute SQLite database path from config, or "" if invalid.
func file(cfg *config.Config) string {
	path := fsx.ExpandHome(strings.TrimSpace(cfg.GetString(sqliteconfig.Path)))
	if !filepath.IsAbs(path) {
		return ""
	}
	return filepath.Clean(path)
}

// Keeps returns the shared SQLite session database entry for backups.
func (kept) Keeps(cfg *config.Config) []backup.Kept {
	path := file(cfg)
	if path == "" {
		return nil
	}
	return []backup.Kept{{Path: path, Shared: true, Kind: backup.State, Database: true, Title: "Sessions"}}
}

// mine reports whether at refers to the configured session database.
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

// sessions reports whether at is a Sessions database backup entry.
func sessions(at backup.Kept) bool {
	return at.Database && at.Title == "Sessions"
}

// reading runs read on a single read-only SQLite connection with a 5s busy timeout.
func reading(path string, read func(db *sql.DB) error) error {
	uri, err := sqlitex.URI(path, "mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	return read(db)
}

// Check verifies that the session database contains the sessions and messages tables.
func (kept) Check(ctx context.Context, cfg *config.Config, at backup.Kept, path string) string {
	if !mine(cfg, at) {
		return ""
	}
	var tables int
	err := reading(path, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN ('sessions', 'messages')`).
			Scan(&tables)
	})
	switch {
	case err != nil:
		return "SQLite could not read its tables: " + err.Error()
	case tables < 2:
		return "missing sessions and messages tables, so it is not a valid session database"
	}
	return ""
}

// Tally counts sessions and messages in a single read-only transaction, returning false if the file is missing or unreadable.
func (kept) Tally(ctx context.Context, at backup.Kept, path string) ([]backup.Tally, bool) {
	if !sessions(at) || !fsx.IsFile(path) {
		return nil, false
	}
	var rows, messages int64
	err := reading(path, func(db *sql.DB) error {
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&rows); err != nil {
			return err
		}
		return db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages`).Scan(&messages)
	})
	if err != nil {
		return nil, false
	}
	return []backup.Tally{{N: rows, What: "sessions"}, {N: messages, What: "messages"}}, true
}

// Floor raises AUTOINCREMENT sequences in staged to at least live's values so restored databases do not reuse epoch or admission IDs.
// It returns an error if either database cannot be read or staged is missing sqlite_sequence.
func (kept) Floor(ctx context.Context, cfg *config.Config, at backup.Kept, staged, live string) (bool, error) {
	if !mine(cfg, at) {
		return false, nil
	}
	want, err := numbers(ctx, live)
	if err != nil {
		return false, fmt.Errorf("Cannot read epoch and admission sequences from the session database at %s. Restore refused to prevent "+
			"ID reuse. Use Rescue in /storage to copy sessions into a new database instead. SQLite error: %s.", live, strings.TrimSuffix(err.Error(), "."))
	}
	have, err := numbers(ctx, staged)
	if err != nil {
		return false, fmt.Errorf("Cannot read epoch and admission sequences from the backup copy for %s. Restore aborted. SQLite error: %s.",
			live, strings.TrimSuffix(err.Error(), "."))
	}
	raise := map[string]int64{}
	for _, table := range sequenced {
		if want[table] > have[table] {
			raise[table] = want[table]
		}
	}
	if len(raise) == 0 {
		return false, nil
	}
	if err := raised(ctx, staged, raise); err != nil {
		return false, fmt.Errorf("Failed to raise epoch and admission sequences in the backup copy for %s. Restore aborted: %s", live, err.Error())
	}
	return true, nil
}

// numbers reads the AUTOINCREMENT sequences for sequenced tables from path, returning an empty map if missing.
func numbers(ctx context.Context, path string) (map[string]int64, error) {
	found := map[string]int64{}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return found, nil
	}
	err := reading(path, func(db *sql.DB) error {
		var present int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'sqlite_sequence'`).
			Scan(&present); err != nil || present == 0 {
			return err
		}
		rows, err := db.QueryContext(ctx, `SELECT name, seq FROM sqlite_sequence WHERE name IN (?, ?)`, sequenced[0], sequenced[1])
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			var seq sql.NullInt64
			if err := rows.Scan(&name, &seq); err != nil {
				return err
			}
			found[name] = max(found[name], seq.Int64)
		}
		return rows.Err()
	})
	return found, err
}

// raised updates sqlite_sequence in path to at least the values in raise within a single transaction.
func raised(ctx context.Context, path string, raise map[string]int64) error {
	uri, err := sqlitex.URI(path, "mode=rw&_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var present int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'sqlite_sequence'`).
		Scan(&present); err != nil {
		return err
	}
	if present == 0 {
		return errors.New("backup copy is missing the sqlite_sequence table for epoch and admission IDs. Use Rescue in /storage to copy " +
			"sessions into a new database instead.")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, table := range sequenced {
		floor, ok := raise[table]
		if !ok {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO sqlite_sequence (name, seq) SELECT ?, ? WHERE NOT EXISTS (SELECT 1 FROM sqlite_sequence `+
			`WHERE name = ?)`, table, floor, table); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sqlite_sequence SET seq = MAX(seq, ?) WHERE name = ?`, floor, table); err != nil {
			return err
		}
	}
	return tx.Commit()
}
