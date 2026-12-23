package backup

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// oddFolder creates a directory containing URI-reserved characters (?, #, %20) to test SQLite URI escaping.
func oddFolder(t *testing.T) string {
	t.Helper()
	name := "a#b%20c"
	if runtime.GOOS != "windows" {
		name += "?d"
	}
	dir := filepath.Join(t.TempDir(), name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestCheckAndCountOpenADatabaseInAFolderOfAnyName verifies Check and Tally handle special characters in directory paths.
func TestCheckAndCountOpenADatabaseInAFolderOfAnyName(t *testing.T) {
	dir := oddFolder(t)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: sessionsconfig.Key, Title: "Sessions"}})
	sqliteconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	path := file(cfg)
	if filepath.Dir(path) != dir {
		t.Fatalf("file(cfg) = %q, want path inside %q", path, dir)
	}
	uri, err := sqlitex.URI(path, "")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{"CREATE TABLE sessions (id TEXT)", "CREATE TABLE messages (id TEXT)",
		"INSERT INTO sessions VALUES ('one'), ('two'), ('three')", "INSERT INTO messages VALUES ('a'), ('b'), ('c'), ('d'), ('e')"} {
		if _, err := db.Exec(statement); err != nil {
			db.Close()
			t.Fatalf("%s on %s failed: %v", statement, path, err)
		}
	}
	db.Close()
	at := backup.Kept{Path: path, Shared: true, Kind: backup.State, Database: true, Title: "Sessions"}
	if problem := (kept{}).Check(t.Context(), cfg, at, path); problem != "" {
		t.Fatalf("Check(%s) = %q, want empty", path, problem)
	}
	found, ok := (kept{}).Tally(t.Context(), at, path)
	want := []backup.Tally{{N: 3, What: "sessions"}, {N: 5, What: "messages"}}
	if !ok || !slices.Equal(found, want) {
		t.Fatalf("Tally(%s) = (%v, %v), want (%v, true)", path, found, ok, want)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "a")); err == nil {
		t.Fatal("created truncated file at # boundary")
	}
}

// TestTallyLeavesUncountedWhatHoldsNoSessions verifies Tally returns false for missing, non-session, and corrupt files.
func TestTallyLeavesUncountedWhatHoldsNoSessions(t *testing.T) {
	dir := t.TempDir()
	at := backup.Kept{Path: "sessions.db", Shared: true, Kind: backup.State, Database: true, Title: "Sessions"}
	plain, zeroed, counted := filepath.Join(dir, "plain.db"), filepath.Join(dir, "zeroed.db"), filepath.Join(dir, "sessions.db")
	numbered(t, counted, 1, 1)
	uri, err := sqlitex.URI(plain, "")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("CREATE TABLE notes (x TEXT)")
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(zeroed, make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(dir, "missing.db"), plain, zeroed} {
		if found, ok := (kept{}).Tally(t.Context(), at, path); ok {
			t.Fatalf("Tally(%s) = %v, want false", filepath.Base(path), found)
		}
	}
	other := backup.Kept{Path: "other.db", Shared: true, Kind: backup.State, Database: true, Title: "Other"}
	if found, ok := (kept{}).Tally(t.Context(), other, counted); ok {
		t.Fatalf("Tally(non-session) = %v, want false", found)
	}
	if found, ok := (kept{}).Tally(t.Context(), at, counted); !ok || len(found) != 2 || found[0].N != 0 || found[1].N != 0 {
		t.Fatalf("Tally(empty) = (%v, %v), want 0 sessions and 0 messages", found, ok)
	}
}

// settings initializes a config pointing to the SQLite database at path.
func settings(t *testing.T, path string) *config.Config {
	t.Helper()
	dir := filepath.Dir(path)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: sessionsconfig.Key, Title: "Sessions"}})
	sqliteconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if got := file(cfg); got != path {
		t.Fatalf("file(cfg) = %q, want %q", got, path)
	}
	return cfg
}

// numbered creates a test database with the sequenced tables and inserts the specified row counts.
func numbered(t *testing.T, path string, epochs, admissions int) {
	t.Helper()
	uri, err := sqlitex.URI(path, "")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	statements := []string{"CREATE TABLE sessions (id TEXT)", "CREATE TABLE messages (id TEXT)",
		"CREATE TABLE runtime_epochs (epoch INTEGER PRIMARY KEY AUTOINCREMENT, holder TEXT)",
		"CREATE TABLE admissions (seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT)"}
	for range epochs {
		statements = append(statements, "INSERT INTO runtime_epochs (holder) VALUES ('p')")
	}
	for range admissions {
		statements = append(statements, "INSERT INTO admissions (id) VALUES ('a')")
	}
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("%s on %s failed: %v", statement, path, err)
		}
	}
}

// TestFloorKeepsEpochAndAdmissionNumbersFromGoingBack verifies Floor advances sequences to live levels, ignores missing or unrelated databases, and rejects unreadable live databases.
func TestFloorKeepsEpochAndAdmissionNumbersFromGoingBack(t *testing.T) {
	dir := t.TempDir()
	live, staged := filepath.Join(dir, "sessions.db"), filepath.Join(dir, ".sessions.db.restore")
	cfg := settings(t, live)
	at := backup.Kept{Path: "sessions.db", Shared: true, Kind: backup.State, Database: true, Title: "Sessions"}
	numbered(t, live, 7, 40)
	numbered(t, staged, 3, 55)
	raisedAny, err := (kept{}).Floor(t.Context(), cfg, at, staged, live)
	if err != nil || !raisedAny {
		t.Fatalf("Floor = (%v, %v), want (true, nil)", raisedAny, err)
	}
	got, err := numbers(t.Context(), staged)
	if err != nil {
		t.Fatal(err)
	}
	if got["runtime_epochs"] != 7 || got["admissions"] != 55 {
		t.Fatalf("sequences = %v, want runtime_epochs=7 admissions=55", got)
	}
	uri, err := sqlitex.URI(staged, "")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	var epoch int64
	err = db.QueryRow("INSERT INTO runtime_epochs (holder) VALUES ('q') RETURNING epoch").Scan(&epoch)
	db.Close()
	if err != nil || epoch != 8 {
		t.Fatalf("next epoch = %d (%v), want 8", epoch, err)
	}
	if raisedAny, err := (kept{}).Floor(t.Context(), cfg, at, staged, live); err != nil || raisedAny {
		t.Fatalf("Floor(already higher) = (%v, %v), want (false, nil)", raisedAny, err)
	}
	if raisedAny, err := (kept{}).Floor(t.Context(), cfg, at, staged, filepath.Join(dir, "missing", "sessions.db")); err != nil || raisedAny {
		t.Fatalf("Floor(missing live) = (%v, %v), want (false, nil)", raisedAny, err)
	}
	other := backup.Kept{Path: "other.db", Shared: true, Kind: backup.State, Database: true, Title: "Other"}
	if raisedAny, err := (kept{}).Floor(t.Context(), cfg, other, staged, live); err != nil || raisedAny {
		t.Fatalf("Floor(unrelated) = (%v, %v), want (false, nil)", raisedAny, err)
	}
	// Corrupt live database must block restore.
	elsewhere := filepath.Join(dir, "elsewhere")
	if err := os.Mkdir(elsewhere, 0o700); err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(elsewhere, "sessions.db")
	if err := os.WriteFile(broken, []byte(strings.Repeat("not a database ", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (kept{}).Floor(t.Context(), settings(t, broken), at, staged, broken); err == nil {
		t.Fatal("expected Floor to fail on unreadable live database")
	}
}

// TestFloorRefusesACopyWithoutNumbers verifies Floor rejects a staged database missing sqlite_sequence when live has sequences.
func TestFloorRefusesACopyWithoutNumbers(t *testing.T) {
	dir := t.TempDir()
	live, staged := filepath.Join(dir, "sessions.db"), filepath.Join(dir, ".sessions.db.restore")
	cfg := settings(t, live)
	at := backup.Kept{Path: "sessions.db", Shared: true, Kind: backup.State, Database: true, Title: "Sessions"}
	numbered(t, live, 2, 0)
	uri, err := sqlitex.URI(staged, "")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("CREATE TABLE sessions (id TEXT)")
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (kept{}).Floor(t.Context(), cfg, at, staged, live); err == nil {
		t.Fatal("expected Floor to fail when staged database is missing sqlite_sequence")
	}
}
