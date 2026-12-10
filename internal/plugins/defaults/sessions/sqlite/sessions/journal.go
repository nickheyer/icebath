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

// walSizeLimit caps the write-ahead log byte size after a checkpoint.
const walSizeLimit = 64 << 20

// User-facing notices emitted once when the database journal mode requires manual action.
const (
	deleteKeptText = "Journal mode in /settings under Session storage › SQLite is Delete, but the session database already uses WAL, so " +
		"icebath is keeping WAL. To switch, quit every other icebath process and select Delete in Journal mode in /storage."
	crossVMText = "The session database is on a VM shared directory where WAL can corrupt data if two icebath terminals write " +
		"concurrently. Quit every other icebath process and select Delete in Journal mode in /storage, or move the database to a local disk."
)

// journal configures and returns the database journal mode for the resolved filesystem of path.
func (s *store) journal(ctx context.Context, db *sql.DB, path string) (string, error) {
	return s.journalOn(ctx, db, path, fsx.MountKind(filepath.Dir(fsx.Resolved(path))))
}

// journalOn applies journal-mode rules for the given filesystem kind: existing WAL stays WAL, Delete applies only to non-WAL files,
// cross-VM filesystems stay on delete, and network filesystems enable WAL only when explicitly configured.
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
		if configured == sqliteconfig.Delete && once("delete_overridden", path, "Session database is configured for journal_mode=delete but "+
			"is already in WAL, so it stays WAL because a live downgrade under open connections can corrupt it. Quit every icebath process "+
			"using it and select Delete in Journal mode in /storage.") {
			s.registry.Tell(deleteKeptText)
		}
		if vm && once("cross_vm_fs_existing_wal", path, "WAL session database is on a cross-VM filesystem (virtiofs or 9p, such as Docker "+
			"Desktop, OrbStack, or Podman bind mounts), where WAL shared memory is not coherent across the VM boundary and concurrent writers "+
			"can silently corrupt it. Quit every icebath process using it and select Delete in Journal mode in /storage, or move it to a native "+
			"volume.") {
			s.registry.Tell(crossVMText)
		}
		if network {
			once("network_fs_existing_wal", path, "WAL session database is on a network filesystem where each WAL lock requires a network "+
				"round trip and can stall the store. Quit every icebath process using it and select Delete in Journal mode in /storage.")
		}
		return sqliteconfig.WAL, companions(ctx, conn)
	}
	if configured == sqliteconfig.Delete {
		if !known {
			return "", errors.New("icebath could not read the session database journal mode and another process may have it open, so " +
				"icebath is preserving the current mode instead of switching to delete. Close other icebath terminals and try again.")
		}
		mode, err := setMode(ctx, conn, "DELETE")
		if err != nil {
			return "", err
		}
		if mode != sqliteconfig.Delete {
			return "", fmt.Errorf("Journal mode in /settings under Session storage › SQLite is Delete, but the database journal mode "+
				"could not be set to delete (got %s).", cmp.Or(mode, "unknown"))
		}
		return mode, nil
	}
	if !known {
		once("wal_probe_unknown", path, "Could not read the session database journal mode because the database is locked or busy; "+
			"keeping the current mode.")
		return current, nil
	}
	if vm {
		once("cross_vm_fs", path, "Session database is on a cross-VM filesystem (virtiofs or 9p, such as Docker Desktop, OrbStack, or Podman bind "+
			"mounts) where WAL shared memory is not coherent across the VM boundary, so journal_mode=delete is used instead. Move it to a "+
			"native volume to restore WAL.")
		mode, err := setMode(ctx, conn, "DELETE")
		return cmp.Or(mode, sqliteconfig.Delete), err
	}
	// On a network filesystem, preserve the existing rollback journal unless WAL was explicitly configured.
	if network && !s.config.Configured(sqliteconfig.JournalMode) {
		once("network_fs_new_store", path, "Session database is on a network filesystem where WAL can stall writes, so it uses a rollback "+
			"journal. Set Journal mode to Write-ahead log in /settings under Session storage › SQLite to force WAL.")
		return cmp.Or(current, sqliteconfig.Delete), nil
	}
	mode, err := setMode(ctx, conn, "WAL")
	if err != nil {
		text := strings.ToLower(err.Error())
		if !strings.Contains(text, "locking protocol") && !strings.Contains(text, "not authorized") && !strings.Contains(text, "disk i/o error") {
			return "", err
		}
		once("wal_fallback", path, fmt.Sprintf("WAL journal mode is not supported on this filesystem (%s), so the session database falls back "+
			"to journal_mode=delete, which is slower but works on NFS, SMB, FUSE, and ZFS.", err))
		if mode, err = setMode(ctx, conn, "DELETE"); err != nil {
			once("wal_delete_fallback_failed", path, "Both WAL and delete journal modes failed; keeping the connection's current journal mode.")
			mode, _ = diskMode(ctx, conn)
		}
		return cmp.Or(mode, sqliteconfig.Delete), nil
	}
	if mode != sqliteconfig.WAL {
		once("wal_fallback", path, "WAL journal mode is not supported on this filesystem; falling back to journal_mode="+mode+".")
		return mode, nil
	}
	if current != "" && current != sqliteconfig.WAL && hasContent(ctx, conn) {
		once("journal_upgrade", path, "Session database switched from journal_mode="+current+" to WAL. Set Journal mode to "+
			"Delete in /settings under Session storage › SQLite to revert to a rollback journal.")
	}
	return mode, companions(ctx, conn)
}

// diskMode reads the database's current journal mode, returning false if unreadable.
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

// setMode changes PRAGMA journal_mode with busy_timeout=0 so any concurrent opener fails the switch rather than losing its journal.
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

// companions configures WAL size limits and full-fsync checkpoint pragmas on macOS.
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

// logged deduplicates per-process journal warnings keyed by (warningKind, path).
var logged sync.Map

// once logs text once per process for (key, path) and reports whether it logged.
func once(key, path, text string) bool {
	if _, seen := logged.LoadOrStore([2]string{key, path}, true); seen {
		return false
	}
	log.Warn().Str("path", path).Msg(text)
	return true
}
