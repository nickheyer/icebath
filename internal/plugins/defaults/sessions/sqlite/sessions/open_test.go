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

	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	profilehome "github.com/lotekrelay/icebath/v2/internal/profile/home"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// A test binary never opens a database inside an icebath settings folder under the user's config directory (default or
// suffixed). Temporary settings folders and accounts without a home directory pass (upstream _ensure_test_isolation, live-system guard).
func TestTestsNeverOpenTheDatabaseOfThisComputersUser(t *testing.T) {
	t.Parallel()
	config := liveConfig()
	elsewhere := filepath.Join(t.TempDir(), profilehome.Name, "sessions.db")
	if err := isolated(elsewhere); err != nil {
		t.Fatalf("database in temporary directory was refused: %v", err)
	}
	if config == "" {
		if err := isolated(filepath.Join(string(filepath.Separator), "anywhere", profilehome.Name, "sessions.db")); err != nil {
			t.Fatalf("account without home directory refused: %v", err)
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
		t.Fatal("test opened database inside current user's settings directory")
	}
	if _, err := os.Stat(folder); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("refused open left %s (%v)", folder, err)
	}
}

// useStartHome overrides startHome with folder until the test completes.
func useStartHome(t *testing.T, dir string) {
	t.Helper()
	kept := startHome
	t.Cleanup(func() { startHome = kept })
	startHome = dir
}

// A test binary never opens a database inside the ICEBATH_HOME directory recorded at test startup and rejects it before
// creating directories. Sibling directories with a matching prefix pass (upstream _ensure_test_isolation, pre-sandbox deny roots).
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
		t.Fatalf("test requesting database in ICEBATH_HOME returned %v", err)
	}
	if _, err := os.Stat(folder); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("refused open left %s (%v)", folder, err)
	}
}

// A stamp blocked by a sibling's write lock does not fail the open: the file remains unstamped with application ID 0,
// and the next open after the lock clears stamps it (upstream _ensure_db_file_generation).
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
		t.Fatalf("open under sibling write lock stamped file %d times", n)
	}
	st.mu.Lock()
	application := st.application
	st.mu.Unlock()
	if application != 0 {
		t.Fatalf("unstamped file has application ID %d", application)
	}
	if err := held.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := st.LetGo(); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `INSERT INTO state_meta (key, value) VALUES ('stamp-later', '1')`)
	if n := readCount(t, st, `SELECT COUNT(*) FROM state_meta WHERE key = 'db_file_generation'`); n != 1 {
		t.Fatalf("open after lock cleared stamped file %d times", n)
	}
	if id := fencedText(t, st, `PRAGMA application_id`); id == "0" || id == "" {
		t.Fatalf("stamped file has application ID %q", id)
	}
	st.mu.Lock()
	application = st.application
	st.mu.Unlock()
	if application == 0 {
		t.Fatal("store recorded no application ID for stamped file")
	}
}

// While another opener holds the first-open lock, an empty file with a WAL or a text file is rejected as busy without
// being opened: the file remains intact and unlatched. Once the lock clears, the next read moves it aside and opens a
// fresh database (upstream _open_writer).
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
			t.Fatalf("%s file under sibling opener lock returned %v", c.kind, err)
		}
		if kept, err := os.ReadFile(path); err != nil || !bytes.Equal(kept, c.body) {
			release()
			t.Fatalf("%s file under sibling opener lock = %q, %v", c.kind, kept, err)
		}
		if _, err := os.Stat(path + "-wal"); c.wal && err != nil {
			release()
			t.Fatalf("log beside %s file disappeared: %v", c.kind, err)
		}
		if reason, ok := latched(path); ok {
			release()
			t.Fatalf("refused open latched %s file as damaged: %s", c.kind, reason)
		}
		release()
		if n := readCount(t, st, `SELECT COUNT(*) FROM sessions`); n != 0 {
			t.Fatalf("fresh database has %d sessions", n)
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
			t.Fatalf("%s file was not moved aside", c.kind)
		}
		if aside, err := os.ReadFile(filepath.Join(filepath.Dir(path), entries[moved].Name())); err != nil || !bytes.Equal(aside, c.body) {
			t.Fatalf("quarantined %s file = %q, %v", c.kind, aside, err)
		}
	}
}

// failingOpen wraps a connector and fails on the Nth Connect call.
type failingOpen struct {
	driver.Connector
	opens *atomic.Int32
	fail  int32
}

func (f failingOpen) Connect(ctx context.Context) (driver.Conn, error) {
	if f.opens.Add(1) == f.fail {
		return nil, errors.New("test failed reader open")
	}
	return f.Connector.Connect(ctx)
}

// When opening a reader fails, concurrent reads wait for the open reader instead of failing, no new reader opens until
// readOpenRetry elapses, and afterward the pool grows again (upstream test_read_open_failure_backs_off_but_recovers,
// test_read_conn_open_failure_marks_thread).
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
		t.Fatal("reader opened immediately after failed open")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		first.Close()
		t.Fatalf("read after failed open returned %v, want wait for open reader", err)
	}
	if !room.backingOff(time.Now()) {
		first.Close()
		t.Fatal("pool did not back off after failed reader open")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	served, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("read waiting for open reader failed: %v", err)
	}
	if stats := db.Stats(); stats.OpenConnections != 1 || stats.MaxOpenConnections != 1 {
		served.Close()
		t.Fatalf("pool during backoff has %d open readers with max %d, want 1 with max 1", stats.OpenConnections,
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
		t.Fatalf("pool after retry window has %d open readers, want 2", n)
	}
}

// Opening a file with a modified search index definition stages the old index for trash before reconciling
// instead of dropping it under the write lock, then recreates it with its triggers.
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
		t.Fatalf("open staged trash %v, want old word index data", trash)
	}
	want, err := declare(ctx)
	if err != nil {
		t.Fatal(err)
	}
	made := fencedText(t, st, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`, wordIndex.table)
	if sqlitex.Normalize(made) != sqlitex.Normalize(want.Objects[wordIndex.table].SQL) {
		t.Fatalf("open created word index SQL %q", made)
	}
	names := wordIndex.triggerNames()
	if n := readCount(t, st, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND name IN (?, ?, ?)`, names[0], names[1], names[2]); n != 3 {
		t.Fatalf("recreated word index has %d triggers", n)
	}
}
