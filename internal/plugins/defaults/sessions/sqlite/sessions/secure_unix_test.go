//go:build !windows

package sessions

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Store database, WAL, and SHM files are created with 0600 permissions regardless of umask, and loose permissions are tightened on reopen.
func TestStoreFilesAreOwnerOnlyUnderAnyUmask(t *testing.T) {
	previous := syscall.Umask(0)
	t.Cleanup(func() { syscall.Umask(previous) })
	st, _ := openTestStore(t, t.TempDir())
	path := filepath.Join(t.TempDir(), "sessions.db")
	if err := st.config.Set(sqliteconfig.Path, path); err != nil {
		t.Fatal(err)
	}
	ownerOnly := func(when string) {
		t.Helper()
		for _, file := range []string{path, path + "-wal", path + "-shm"} {
			info, err := os.Stat(file)
			if errors.Is(err, fs.ErrNotExist) && file != path {
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			if perm := info.Mode().Perm(); perm != 0o600 {
				t.Errorf("%s %s mode = %v, want 0600", when, file, perm)
			}
		}
	}
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('g6j2-umask', '1')`)
	ownerOnly("under umask 0")
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('g6j2-tightened', '1')`)
	ownerOnly("after reopen")
}

// Symlinks at -wal or -shm fail with *sqlitex.Planted without following the link or modifying the symlink target's mode.
func TestStoreRefusesALinkPlantedAtItsLog(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	for _, suffix := range []string{"-wal", "-shm"} {
		folder := t.TempDir()
		path := filepath.Join(folder, "sessions.db")
		target := filepath.Join(folder, "target.db")
		if err := os.WriteFile(target, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(target, 0o666); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path+suffix); err != nil {
			t.Fatal(err)
		}
		if err := st.config.Set(sqliteconfig.Path, path); err != nil {
			t.Fatal(err)
		}
		_, done, err := st.read(t.Context())
		if err == nil {
			done()
			t.Fatalf("opened database with planted %s symlink", suffix)
		}
		if planted, ok := errors.AsType[*sqlitex.Planted](err); !ok || planted.Path != path+suffix {
			t.Fatalf("open with planted %s symlink = %v, want *sqlitex.Planted", suffix, err)
		}
		info, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o666 {
			t.Errorf("refused open changed %s symlink target mode to %v", suffix, perm)
		}
	}
}

// Dangling symlinks at the database path fail closed without creating the target file.
func TestStoreRefusesADanglingLinkAtItsPath(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	folder := t.TempDir()
	target := filepath.Join(folder, "unmounted", "sessions.db")
	if err := os.Mkdir(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(folder, "sessions.db")
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if err := st.config.Set(sqliteconfig.Path, path); err != nil {
		t.Fatal(err)
	}
	_, done, err := st.read(t.Context())
	if err == nil {
		done()
		t.Fatal("opened database through dangling symlink")
	}
	if _, ok := errors.AsType[*sqlitex.Planted](err); !ok {
		t.Fatalf("open through dangling symlink = %v, want *sqlitex.Planted", err)
	}
	if _, err := os.Lstat(target); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("refused open created target %s (%v)", target, err)
	}
}

// Operator symlinks pointing to an existing database file on another path work normally and preserve the symlink.
func TestStoreOpensThroughTheUsersOwnLink(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	folder := t.TempDir()
	moved := filepath.Join(folder, "dataset", "sessions.db")
	if err := os.Mkdir(filepath.Dir(moved), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := st.config.Set(sqliteconfig.Path, moved); err != nil {
		t.Fatal(err)
	}
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('g6j2-moved', '1')`)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(folder, "sessions.db")
	if err := os.Symlink(moved, link); err != nil {
		t.Fatal(err)
	}
	if err := st.config.Set(sqliteconfig.Path, link); err != nil {
		t.Fatal(err)
	}
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('g6j2-through-link', '1')`)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := openDB(t, "file:"+moved).QueryRowContext(t.Context(), `SELECT COUNT(*) FROM state_meta WHERE key IN ('g6j2-moved',
		'g6j2-through-link')`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("target database row count = %d, want 2", n)
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&fs.ModeSymlink == 0 {
		t.Errorf("open replaced operator symlink (%v)", err)
	}
}
