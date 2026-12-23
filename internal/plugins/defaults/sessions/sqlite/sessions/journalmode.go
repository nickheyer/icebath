package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

func (s *store) journalMode(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	path, err := s.target(r)
	if err != nil {
		return err
	}
	target := strings.ToLower(r.GetMode())
	if target != sqliteconfig.WAL && target != sqliteconfig.Delete {
		return errors.New("journal mode must be delete or wal")
	}
	// Close the active store pool while switching an in-use database so no in-process reads or writes are running.
	if s.inUse(path) {
		return s.exclusively(func() error { return s.switchMode(ctx, r, path, target, progress) })
	}
	return s.switchMode(ctx, r, path, target, progress)
}

// switchMode switches the SQLite journal mode of path to target.
func (s *store) switchMode(ctx context.Context, r *sessionsv1.MaintainRequest, path, target string, progress sessions.Progress) error {
	current := headerMode(path)
	if current == target {
		return &sessions.Unneeded{Text: fmt.Sprintf("Journal mode for %s is already %s.", path, target)}
	}
	if target == sqliteconfig.WAL && slices.Contains(fsx.VMKinds, fsx.MountKind(filepath.Dir(fsx.Resolved(path)))) {
		return fmt.Errorf("Journal mode for %s was not changed because it is on a VM shared filesystem (virtiofs or 9p), "+
			"where WAL risks silent data corruption.", path)
	}
	// Refuse if another process has the file open; force only bypasses uninspectable process checks.
	if err := exclusive("Switching the journal mode", path, r.GetForce()); err != nil {
		return err
	}
	uri, err := sqlitex.URI(path, url.Values{"_pragma": {"busy_timeout(0)"}}.Encode())
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		db.Close()
		return err
	}
	_, err = setMode(ctx, conn, strings.ToUpper(target))
	conn.Close()
	db.Close()
	if err != nil {
		return err
	}
	after := headerMode(path)
	if after != target {
		return fmt.Errorf("Journal mode for %s remained %s after switching.", path, after)
	}
	progress(fmt.Sprintf("Switched journal mode for %s from %s to %s.", path, current, target), sessions.ToneGood)
	if s.inUse(path) && s.config.GetString(sqliteconfig.JournalMode) != target {
		progress(fmt.Sprintf("  Journal mode in /settings under Session storage › SQLite is %s, so icebath will revert the mode on next open; "+
			"update the setting to %s to preserve this change.", s.writtenText(sqliteconfig.JournalMode), target), sessions.ToneWarn)
	}
	return nil
}

// headerMode reads the journal mode from the SQLite file header without opening SQLite.
func headerMode(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return "none (file missing)"
	}
	defer f.Close()
	header := make([]byte, 20)
	if n, _ := io.ReadFull(f, header); n < 20 || string(header[:16]) != "SQLite format 3\x00" {
		return "none (not a SQLite database)"
	}
	switch {
	case header[18] == 1 && header[19] == 1:
		return sqliteconfig.Delete
	case header[18] == 2 && header[19] == 2:
		return sqliteconfig.WAL
	}
	return fmt.Sprintf("unknown (format bytes %d, %d)", header[18], header[19])
}
