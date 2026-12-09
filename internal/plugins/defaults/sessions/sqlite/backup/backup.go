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

// sequenced are the tables whose AUTOINCREMENT numbers a restore keeps from going back: the epochs of the processes that write the store
// and the admission ledger. A number handed out once is never handed out again, also after a restore of an older copy
var sequenced = []string{"runtime_epochs", "admissions"}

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

// Whether the entry is a database of sessions, as its title tells
func sessions(at backup.Kept) bool {
	return at.Database && at.Title == "Sessions"
}

// reading runs read on one connection to the database at path that can't write, which waits up to five seconds for a connection that
// holds the database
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

// A database of sessions holds the tables of the sessions and their messages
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
		return "SQLite can't read its tables: " + err.Error()
	case tables < 2:
		return "it holds no sessions and messages tables, so it is no database of sessions"
	}
	return ""
}

// How many sessions and messages a database of sessions holds, both read on one connection so they agree. A database that is not one of
// sessions, or that can't be read, is not counted, which never means it holds none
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

// Raises the epoch and admission numbers of the private copy at staged to those the database of sessions at live handed out, where those of
// live are higher, in one transaction, so a restore of the copy over live never hands a number out again. A live that is not there has
// handed none out. A live whose numbers can't be read refuses the restore, and so does a copy without the table of numbers while live has
// some, since the store would number from one again
func (kept) Floor(ctx context.Context, cfg *config.Config, at backup.Kept, staged, live string) (bool, error) {
	if !mine(cfg, at) {
		return false, nil
	}
	want, err := numbers(ctx, live)
	if err != nil {
		return false, fmt.Errorf("The epoch and admission numbers of the session database at %s can't be read, so a restore over it is "+
			"refused, because it could hand a number out again. Use Rescue in /storage to copy its sessions into a separate new database "+
			"instead. SQLite said: %s.", live, strings.TrimSuffix(err.Error(), "."))
	}
	have, err := numbers(ctx, staged)
	if err != nil {
		return false, fmt.Errorf("The epoch and admission numbers of the copy of the session database restored over %s can't be read, so "+
			"it was not restored. SQLite said: %s.", live, strings.TrimSuffix(err.Error(), "."))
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
		return false, fmt.Errorf("The epoch and admission numbers of the copy of the session database restored over %s could not be raised "+
			"to those it handed out, so it was not restored: %s", live, err.Error())
	}
	return true, nil
}

// numbers reads the AUTOINCREMENT numbers of the sequenced tables of the database at path on a connection that can't write. A file that is
// not there, and a database without the table of numbers, has none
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

// raised raises the AUTOINCREMENT numbers of the private copy at path to those in raise, in one transaction on a connection of its own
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
		return errors.New("the copy has no table of epoch and admission numbers, so the store would number them from one again. Use " +
			"Rescue in /storage to copy its sessions into a separate new database instead.")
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
