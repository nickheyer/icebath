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

	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

func (s *store) journalMode(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	path, err := s.target(r)
	if err != nil {
		return err
	}
	target := strings.ToLower(r.GetMode())
	if target != sqliteconfig.WAL && target != sqliteconfig.Delete {
		return errors.New("The journal mode must be delete or wal.")
	}
	// The switch works on the file in use only while the store has it closed and this process has no read or write in flight
	if s.inUse(path) {
		return s.exclusively(func() error { return s.switchMode(ctx, r, path, target, progress) })
	}
	return s.switchMode(ctx, r, path, target, progress)
}

// switchMode switches the journal mode for the file at the path to the target mode
func (s *store) switchMode(ctx context.Context, r *sessionsv1.MaintainRequest, path, target string, progress sessions.Progress) error {
	current := headerMode(path)
	if current == target {
		return &sessions.Unneeded{Text: fmt.Sprintf("The journal mode for %s is already %s.", path, target)}
	}
	if target == sqliteconfig.WAL && slices.Contains(fsx.VMKinds, fsx.MountKind(filepath.Dir(fsx.Resolved(path)))) {
		return fmt.Errorf("The journal mode for %s was not changed, because the file is on a file system shared with a virtual machine, virtiofs "+
			"or 9p, where wal damages data without warning.", path)
	}
	// A switch under a process that holds the file loses what that process has yet to write back, so forcing it goes only past holders the
	// scan could not inspect, once every other icebath was quit by hand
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
		return fmt.Errorf("The journal mode for %s is still %s after the switch.", path, after)
	}
	progress(fmt.Sprintf("The journal mode for %s changed from %s to %s, and the file confirms it.", path, current, target), sessions.ToneGood)
	if s.inUse(path) && s.config.GetString(sqliteconfig.JournalMode) != target {
		progress(fmt.Sprintf("  Journal mode in /settings under Session storage › SQLite is %s, so icebath switches the file back the next time it "+
			"opens it. Set it to %s to keep this.", s.writtenText(sqliteconfig.JournalMode), target), sessions.ToneWarn)
	}
	return nil
}

// headerMode reads the journal mode from the file header without SQLite
func headerMode(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return "none, because the file is missing"
	}
	defer f.Close()
	header := make([]byte, 20)
	if n, _ := io.ReadFull(f, header); n < 20 || string(header[:16]) != "SQLite format 3\x00" {
		return "none, because the file is not a database"
	}
	switch {
	case header[18] == 1 && header[19] == 1:
		return sqliteconfig.Delete
	case header[18] == 2 && header[19] == 2:
		return sqliteconfig.WAL
	}
	return fmt.Sprintf("unknown, with the marks %d and %d", header[18], header[19])
}
