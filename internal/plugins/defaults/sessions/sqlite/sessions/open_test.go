package sessions

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"modernc.org/sqlite"

	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	profilehome "github.com/nickheyer/icebath/v2/internal/profile/home"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// A test binary never opens a database inside an icebath settings folder in the config folder of the account that runs it, the default
// one or one with a suffix, and the store refuses such a path before it makes any folder there. Paths elsewhere pass, a temporary
// settings folder named like the default one included, and an account the system names no home folder for leaves nothing to guard
// (upstream _ensure_test_isolation, the live-system guard)
func TestTestsNeverOpenTheDatabaseOfThisComputersUser(t *testing.T) {
	t.Parallel()
	config := liveConfig()
	elsewhere := filepath.Join(t.TempDir(), profilehome.Name, "sessions.db")
	if err := isolated(elsewhere); err != nil {
		t.Fatalf("a database in a temporary folder was refused: %v", err)
	}
	if config == "" {
		if err := isolated(filepath.Join(string(filepath.Separator), "anywhere", profilehome.Name, "sessions.db")); err != nil {
			t.Fatalf("an account without a home folder refused %v", err)
		}
		return
	}
	for path, refused := range map[string]bool{
		filepath.Join(config, profilehome.Name, "sessions.db"):                                true,
		filepath.Join(config, profilehome.Name+"-beta", "profiles", "work", "sessions.db"):    true,
		filepath.Join(config, "another-program", "sessions.db"):                               false,
		filepath.Join(filepath.Dir(config), "elsewhere-"+profilehome.Name, "sessions.db"):     false,
		filepath.Join(config, profilehome.Name+"-k14-isolation", "nested", "deep", "file.db"): true,
	} {
		if err := isolated(path); (err != nil) != refused {
			t.Errorf("isolated(%s) = %v, want refused %t", path, err, refused)
		}
	}
	st, _ := openTestStore(t, t.TempDir())
	folder := filepath.Join(config, profilehome.Name+"-k14-isolation")
	if err := st.config.Set(sqliteconfig.Path, filepath.Join(folder, "sessions.db")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.read(t.Context()); err == nil {
		t.Fatal("a test opened the database in the settings folder of this computer's user")
	}
	if _, err := os.Stat(folder); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the refused open left %s (%v)", folder, err)
	}
}

// useStartHome makes the folder the one ICEBATH_HOME named when the tests started, until the test ends
func useStartHome(t *testing.T, dir string) {
	t.Helper()
	kept := startHome
	t.Cleanup(func() { startHome = kept })
	startHome = dir
}

// A test binary never opens a database inside the settings folder ICEBATH_HOME named when the tests started, at any depth, and the store
// refuses such a path naming the variable before it makes any folder there. A folder beside it whose name only starts the same passes
// (upstream _ensure_test_isolation, the extra deny roots of the pre-sandbox home)
func TestTestsNeverOpenTheDatabaseInTheHomeTheVariableNamed(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	useStartHome(t, home)
	for path, refused := range map[string]bool{
		filepath.Join(home, "sessions.db"):                     true,
		filepath.Join(home, "profiles", "work", "sessions.db"): true,
		filepath.Join(root, "home-beside", "sessions.db"):      false,
		filepath.Join(root, "sessions.db"):                     false,
	} {
		if err := isolated(path); (err != nil) != refused {
			t.Errorf("isolated(%s) = %v, want refused %t", path, err, refused)
		}
	}
	st, _ := openTestStore(t, t.TempDir())
	folder := filepath.Join(home, "profiles", "nested")
	if err := st.config.Set(sqliteconfig.Path, filepath.Join(folder, "sessions.db")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.read(t.Context()); err == nil || !strings.Contains(err.Error(), profilehome.Variable) {
		t.Fatalf("a test asking for the database in the home the variable named answered %v", err)
	}
	if _, err := os.Stat(folder); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the refused open left %s (%v)", folder, err)
	}
}

// A stamp that a sibling's write lock refuses never fails the open: the open goes on with the file unstamped and the application id read
// as zero, and the next open once the lock is gone stamps the file (upstream _ensure_db_file_generation, whose errors are logged and the
// open goes on)
func TestAStampTheWriteLockRefusesLeavesTheOpenGoing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	path, err := st.file()
	if err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `DELETE FROM state_meta WHERE key = 'db_file_generation'`)
	fencedExec(t, st, `PRAGMA application_id=0`)
	if err := st.LetGo(); err != nil {
		t.Fatal(err)
	}
	uri, err := sqlitex.URI(path, "_pragma=busy_timeout(0)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	other.SetMaxOpenConns(1)
	held, err := other.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = 'db_file_generation'`); n != 0 {
		t.Fatalf("the open under another writer's lock stamped the file %d times", n)
	}
	st.mu.Lock()
	application := st.application
	st.mu.Unlock()
	if application != 0 {
		t.Fatalf("the unstamped file reads the application id %d", application)
	}
	if err := held.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := st.LetGo(); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `INSERT INTO state_meta (key, value) VALUES ('stamp-later', '1')`)
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = 'db_file_generation'`); n != 1 {
		t.Fatalf("the open after the lock went stamped the file %d times", n)
	}
	if id := fencedText(t, st, `PRAGMA application_id`); id == "0" || id == "" {
		t.Fatalf("the stamped file reads the application id %q", id)
	}
	st.mu.Lock()
	application = st.application
	st.mu.Unlock()
	if application == 0 {
		t.Fatal("the store records no application id for the stamped file")
	}
}

// While another opener holds the first-open lock, an empty file left beside its log and a file of text are refused as busy without being
// opened: the file stays at the path as it was, and nothing is latched as damage for the path. Once the lock is free the next read moves
// the file aside and opens a fresh database (upstream _open_writer, which checks the header when the lock was not taken)
func TestADamagedFileWaitsForTheOpenerThatHoldsTheFirstOpenLock(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		kind string
		body []byte
		wal  bool
	}{{sqlitex.Zeroed, nil, true}, {sqlitex.NotADatabase, []byte("these are notes, not a database\n"), false}} {
		ctx := t.Context()
		st, _ := openTestStore(t, t.TempDir())
		path, err := st.file()
		if err != nil {
			t.Fatal(err)
		}
		if err := st.LetGo(); err != nil {
			t.Fatal(err)
		}
		for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
			if err := os.Remove(path + suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, c.body, 0o600); err != nil {
			t.Fatal(err)
		}
		if c.wal {
			if err := os.WriteFile(path+"-wal", []byte("log"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		release, err := fsx.Lock(ctx, path+".quarantine.lock", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.read(ctx); !errors.Is(err, fault.ErrContention) {
			release()
			t.Fatalf("a %s file under another opener's lock answered %v", c.kind, err)
		}
		if kept, err := os.ReadFile(path); err != nil || !bytes.Equal(kept, c.body) {
			release()
			t.Fatalf("the %s file under another opener's lock reads %q, %v", c.kind, kept, err)
		}
		if _, err := os.Stat(path + "-wal"); c.wal && err != nil {
			release()
			t.Fatalf("the log beside the %s file went: %v", c.kind, err)
		}
		if reason, ok := latched(path); ok {
			release()
			t.Fatalf("the refused open latched the %s file as damaged: %s", c.kind, reason)
		}
		release()
		if n := readCount(t, st, `SELECT COUNT(*) FROM sessions`); n != 0 {
			t.Fatalf("the fresh database holds %d sessions", n)
		}
		entries, err := os.ReadDir(filepath.Dir(path))
		if err != nil {
			t.Fatal(err)
		}
		prefix := filepath.Base(path) + "." + c.kind + "-"
		moved := slices.IndexFunc(entries, func(entry fs.DirEntry) bool {
			return strings.HasPrefix(entry.Name(), prefix) && strings.HasSuffix(entry.Name(), ".bak")
		})
		if moved < 0 {
			t.Fatalf("the %s file was not moved aside", c.kind)
		}
		if aside, err := os.ReadFile(filepath.Join(filepath.Dir(path), entries[moved].Name())); err != nil || !bytes.Equal(aside, c.body) {
			t.Fatalf("the %s file moved aside reads %q, %v", c.kind, aside, err)
		}
	}
}

// failingOpen opens reader connections through the connector it wraps, and fails the open whose number it is given
type failingOpen struct {
	driver.Connector
	opens *atomic.Int32
	fail  int32
}

func (f failingOpen) Connect(ctx context.Context) (driver.Conn, error) {
	if f.opens.Add(1) == f.fail {
		return nil, errors.New("the test fails this open of a reader")
	}
	return f.Connector.Connect(ctx)
}

// After an open of a reader fails, a read that finds the open reader busy waits for it instead of failing, and is served once the reader
// is free; no reader opens until readOpenRetry passes, and after it the pool grows again (upstream
// test_read_open_failure_backs_off_but_recovers, test_read_conn_open_failure_marks_thread)
func TestReadersBackOffAfterAnOpenFails(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('readers-back-off', '1')`)
	path, err := st.file()
	if err != nil {
		t.Fatal(err)
	}
	uri, err := sqlitex.URI(path, "mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	connector, err := sqlite.NewConnector(uri)
	if err != nil {
		t.Fatal(err)
	}
	room := &headroom{path: path}
	db := sql.OpenDB(spare{Connector: failingOpen{Connector: noting{Connector: connector, path: path}, opens: &atomic.Int32{}, fail: 2}, room: room})
	defer db.Close()
	db.SetMaxOpenConns(readPool)
	db.SetMaxIdleConns(readPool)
	room.pool.Store(db)
	first, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	waiting, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	second, err := db.Conn(waiting)
	cancel()
	if err == nil {
		second.Close()
		first.Close()
		t.Fatal("a reader opened right after an open failed")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		first.Close()
		t.Fatalf("a read after a failed open answered %v, want a wait for the open reader", err)
	}
	if !room.backingOff(time.Now()) {
		first.Close()
		t.Fatal("the pool does not back off after an open of a reader failed")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	served, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("the read waiting for the open reader was not served: %v", err)
	}
	if stats := db.Stats(); stats.OpenConnections != 1 || stats.MaxOpenConnections != 1 {
		served.Close()
		t.Fatalf("while backing off the pool has %d readers open under a limit of %d, want 1 under 1", stats.OpenConnections,
			stats.MaxOpenConnections)
	}
	if err := served.Close(); err != nil {
		t.Fatal(err)
	}
	room.mu.Lock()
	room.failed = room.failed.Add(-readOpenRetry)
	room.mu.Unlock()
	var burst []*sql.Conn
	defer func() {
		for _, conn := range burst {
			conn.Close()
		}
	}()
	for range 2 {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		burst = append(burst, conn)
	}
	if n := db.Stats().OpenConnections; n != 2 {
		t.Fatalf("once the retry window passed the pool has %d readers open, want 2", n)
	}
}

// An open of a file whose search index differs from the declared one takes the index out as trash before the reconcile, instead of
// dropping it under the write lock, and makes the declared index again with its triggers
func TestOpenTakesAChangedIndexOutAsTrash(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	upkeepRows(t, st, 3)
	storeExec(t, st)(`DROP TABLE ` + wordIndex.table)
	storeExec(t, st)(`CREATE VIRTUAL TABLE ` + wordIndex.table + ` USING fts5(content)`)
	if err := st.LetGo(); err != nil {
		t.Fatal(err)
	}
	if trash := trashOf(t, st); !slices.ContainsFunc(trash, func(name string) bool { return strings.HasSuffix(name, "_"+wordIndex.table+"_data") }) {
		t.Fatalf("the open left the trash %v, want the data of the changed word index", trash)
	}
	want, err := declare(ctx)
	if err != nil {
		t.Fatal(err)
	}
	made := fencedText(t, st, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`, wordIndex.table)
	if sqlitex.Normalize(made) != sqlitex.Normalize(want.Objects[wordIndex.table].SQL) {
		t.Fatalf("the open made the word index as %q", made)
	}
	names := wordIndex.triggerNames()
	if n := readCount(t, st, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND name IN (?, ?, ?)`, names[0], names[1], names[2]); n != 3 {
		t.Fatalf("the word index made again has %d of its triggers", n)
	}
}
