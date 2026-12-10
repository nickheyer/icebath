//go:build !windows

package sessions

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// The store makes its database file and the files of its log owner-only whatever the umask of the process, and tightens a database file it
// finds open to others when it opens the file again (upstream test_writable_state_db_is_owner_only_under_permissive_umask and
// test_writable_state_db_tightens_existing_loose_mode)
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
				t.Errorf("%s %s has the mode %v, want 0600", when, file, perm)
			}
		}
	}
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('g6j2-umask', '1')`)
	ownerOnly("under a umask of 0")
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('g6j2-tightened', '1')`)
	ownerOnly("once the store opened it again,")
}

// A link planted at the place of the write-ahead log or the shared memory of the database fails the open with *sqlitex.Planted before
// SQLite can follow it, and the mode of what the link leads to stays as it was (upstream test_planted_symlink_fails_closed)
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
			t.Fatalf("the store opened a database whose %s is a planted link", suffix)
		}
		if planted, ok := errors.AsType[*sqlitex.Planted](err); !ok || planted.Path != path+suffix {
			t.Fatalf("the open with a link planted at %s answered %v", suffix, err)
		}
		info, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o666 {
			t.Errorf("the refused open changed the mode of what the link at %s leads to to %v", suffix, perm)
		}
	}
}

// A link at the database path whose target is missing, as on a volume that is not mounted, is refused before anything is made behind it
// (upstream test_holder_open_refuses_dangling_link)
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
		t.Fatal("the store opened a database through a link whose target is missing")
	}
	if _, ok := errors.AsType[*sqlitex.Planted](err); !ok {
		t.Fatalf("the open through a dangling link answered %v", err)
	}
	if _, err := os.Lstat(target); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the refused open left %s behind the link (%v)", target, err)
	}
}

// A database the user moved to other storage and linked back keeps working through the link: the rows land in the file the link leads to,
// and the link stays a link (upstream test_backend_opens_through_operator_store_link)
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
		t.Errorf("the file the link leads to holds %d of the rows written before and through the link, want 2", n)
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&fs.ModeSymlink == 0 {
		t.Errorf("the open through the link replaced it (%v)", err)
	}
}
