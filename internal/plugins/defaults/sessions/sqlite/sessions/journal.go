package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// walSizeLimit is the byte cap for the write-ahead log after a checkpoint
const walSizeLimit = 64 << 20

// Notices shown to the user once, when the file's journal mode needs the user to act
const (
	deleteKeptText = "Journal mode in /settings under Session storage › SQLite is Delete, but the session database already uses a write-ahead log, so " +
		"icebath keeps the write-ahead log. To switch, quit every other icebath, then pick Delete in Journal mode in /storage."
	crossVMText = "The session database is in a folder shared with a virtual machine, where a write-ahead log can damage the database when " +
		"two icebath terminals write at once. Quit every other icebath, then pick Delete in Journal mode in /storage, or move the " +
		"database onto a local disk."
)

// journal sets and returns the file's journal mode for the file system of the folder the file is in once every link to it is followed,
// since SQLite keeps the log beside the file a link leads to
func (s *store) journal(ctx context.Context, db *sql.DB, path string) (string, error) {
	return s.journalOn(ctx, db, path, fsx.MountKind(filepath.Dir(fsx.Resolved(path))))
}

// journalOn sets and returns the file's journal mode on a file system of the kind given. A WAL file always stays in WAL, because switching
// it under other processes would unlink the log they still use. The store sets delete only on a file not in WAL, and WAL only where the
// file system can share its memory and, on a network file system, only when Journal mode was chosen
func (s *store) journalOn(ctx context.Context, db *sql.DB, path, kind string) (string, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	current, known := diskMode(ctx, conn)
	configured := s.config.GetString(sqliteconfig.JournalMode)
	vm, network := slices.Contains(fsx.VMKinds, kind), slices.Contains(fsx.NetworkKinds, kind)
	if current == sqliteconfig.WAL {
		if configured == sqliteconfig.Delete && once("delete_overridden", path, "The session database is configured for journal_mode=delete but "+
			"the file is already in WAL, so it stays WAL, since a live downgrade under open connections can corrupt it. To apply "+
			"journal_mode=delete, quit every icebath process using it and pick Delete in Journal mode in /storage.") {
			s.registry.Tell(deleteKeptText)
		}
		if vm && once("cross_vm_fs_existing_wal", path, "The WAL session database is on a cross-VM file system (virtiofs or 9p, as Docker "+
			"Desktop, OrbStack and Podman bind mounts are), whose shared memory is not coherent across the VM boundary, so concurrent writers "+
			"can silently corrupt it. Quit every icebath process using it and pick Delete in Journal mode in /storage, or move it onto a native "+
			"volume.") {
			s.registry.Tell(crossVMText)
		}
		if network {
			once("network_fs_existing_wal", path, "The WAL session database is on a network file system, where each lock of the write-ahead log "+
				"is a trip to the server that can hold the store up for many seconds. Quit every icebath process using it and pick Delete in "+
				"Journal mode in /storage.")
		}
		return sqliteconfig.WAL, companions(ctx, conn)
	}
	if configured == sqliteconfig.Delete {
		if !known {
			return "", errors.New("icebath could not check the session database's journal mode, and another process may have the file open, so " +
				"icebath keeps the current mode instead of switching to delete. Close the other icebath terminals and try again.")
		}
		mode, err := setMode(ctx, conn, "DELETE")
		if err != nil {
			return "", err
		}
		if mode != sqliteconfig.Delete {
			return "", fmt.Errorf("Journal mode in /settings under Session storage › SQLite is Delete, but the session database's journal mode "+
				"could not be set to delete. It is %s.", cmp.Or(mode, "unknown"))
		}
		return mode, nil
	}
	if !known {
		once("wal_probe_unknown", path, "Could not read the session database's journal mode because the database is locked or busy. The file "+
			"keeps its current mode, because another connection may have the file locked.")
		return current, nil
	}
	if vm {
		once("cross_vm_fs", path, "The session database is on a cross-VM file system (virtiofs or 9p, as Docker Desktop, OrbStack and Podman bind "+
			"mounts are), whose WAL shared memory is not coherent across the VM boundary, so journal_mode=delete is used instead. Move it onto a "+
			"native volume to restore WAL.")
		mode, err := setMode(ctx, conn, "DELETE")
		return cmp.Or(mode, sqliteconfig.Delete), err
	}
	// On a network file system no mode is set unless Journal mode was chosen, so a new file keeps the rollback journal SQLite starts it in and
	// a file in another rollback journal keeps that one
	if network && !s.config.Configured(sqliteconfig.JournalMode) {
		once("network_fs_new_store", path, "The session database is on a network file system, where a write-ahead log can hold it up, so it keeps "+
			"a rollback journal. Set Journal mode to Write-ahead log in /settings under Session storage › SQLite to use one there.")
		return cmp.Or(current, sqliteconfig.Delete), nil
	}
	mode, err := setMode(ctx, conn, "WAL")
	if err != nil {
		text := strings.ToLower(err.Error())
		if !strings.Contains(text, "locking protocol") && !strings.Contains(text, "not authorized") && !strings.Contains(text, "disk i/o error") {
			return "", err
		}
		once("wal_fallback", path, fmt.Sprintf("WAL journal mode is not supported on this file system (%s), so the session database falls back "+
			"to journal_mode=delete, which is slower but works on NFS, SMB, FUSE and ZFS.", err))
		if mode, err = setMode(ctx, conn, "DELETE"); err != nil {
			once("wal_delete_fallback_failed", path, "Both WAL and delete journal modes failed, so the session database continues in the "+
				"connection's current journal mode.")
			mode, _ = diskMode(ctx, conn)
		}
		return cmp.Or(mode, sqliteconfig.Delete), nil
	}
	if mode != sqliteconfig.WAL {
		once("wal_fallback", path, "WAL journal mode is not supported on this file system, so the session database falls back to journal_mode="+
			mode+".")
		return mode, nil
	}
	if current != "" && current != sqliteconfig.WAL && hasContent(ctx, conn) {
		once("journal_upgrade", path, "The session database was in journal_mode="+current+" and has been switched to WAL. Set Journal mode to "+
			"Delete in /settings under Session storage › SQLite to go back to a rollback journal.")
	}
	return mode, companions(ctx, conn)
}

// diskMode reads the file's journal mode. It returns false when the mode can't be read
func diskMode(ctx context.Context, conn *sql.Conn) (string, bool) {
	for range 4 {
		var mode string
		err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode)
		if err == nil {
			return strings.ToLower(mode), true
		}
		if !strings.Contains(strings.ToLower(err.Error()), "disk i/o error") {
			return "", false
		}
		time.Sleep(50 * time.Millisecond)
	}
	return "", false
}

// setMode sets the journal mode without waiting for the lock, so any other opener makes it fail instead of having its log unlinked
// underneath it
func setMode(ctx context.Context, conn *sql.Conn, mode string) (string, error) {
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout=0"); err != nil {
		return "", err
	}
	defer conn.ExecContext(ctx, "PRAGMA busy_timeout=5000")
	var got string
	if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode="+mode).Scan(&got); err != nil {
		return "", err
	}
	return strings.ToLower(got), nil
}

// companions applies the settings that every WAL activation needs: the log size cap and, on macOS, checkpoints that reach the disk
func companions(ctx context.Context, conn *sql.Conn) error {
	conn.ExecContext(ctx, fmt.Sprintf("PRAGMA journal_size_limit=%d", walSizeLimit))
	if runtime.GOOS == "darwin" {
		conn.ExecContext(ctx, "PRAGMA checkpoint_fullfsync=1")
		conn.ExecContext(ctx, "PRAGMA synchronous=FULL")
	}
	return nil
}

func hasContent(ctx context.Context, conn *sql.Conn) bool {
	var pages int64
	return conn.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages) == nil && pages > 1
}

// Warnings about each database already logged by this process, by the kind of warning and the path of the database
var logged sync.Map

// once logs a warning of the kind about the database at the path once per process for each database, so a server that keeps the stores
// of several profiles warns about each of them, and reports whether this call logged it
func once(key, path, text string) bool {
	if _, seen := logged.LoadOrStore([2]string{key, path}, true); seen {
		return false
	}
	log.Warn().Str("path", path).Msg(text)
	return true
}
