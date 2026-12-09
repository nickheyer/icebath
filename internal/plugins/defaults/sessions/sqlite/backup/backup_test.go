package backup

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// A folder whose name holds the characters a URI gives a meaning of its own: ?, # and an escape, with ? left out on Windows, which allows
// no ? in a name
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

// A database of sessions in a folder of such a name is checked and counted, and not a file cut short at the first of those characters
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
		t.Fatalf("the settings name the database %q; want one in %q", path, dir)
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
		t.Fatalf("Check of the database of sessions at %s found %q", path, problem)
	}
	found, ok := (kept{}).Tally(t.Context(), at, path)
	want := []backup.Tally{{N: 3, What: "sessions"}, {N: 5, What: "messages"}}
	if !ok || !slices.Equal(found, want) {
		t.Fatalf("Tally of the database of sessions at %s = %v %v; want %v", path, found, ok, want)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "a")); err == nil {
		t.Fatal("a file named as the folder cut short at # was made")
	}
}

// A database that is not there, one without the tables of sessions and messages, and a file that holds no database are not counted, which
// never means they hold no sessions, and neither is a database that is not one of sessions (upstream test_session_row_counts_match)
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
			t.Fatalf("Tally of %s = %v; want no count", filepath.Base(path), found)
		}
	}
	other := backup.Kept{Path: "other.db", Shared: true, Kind: backup.State, Database: true, Title: "Other"}
	if found, ok := (kept{}).Tally(t.Context(), other, counted); ok {
		t.Fatalf("Tally of a database that is not one of sessions = %v; want no count", found)
	}
	if found, ok := (kept{}).Tally(t.Context(), at, counted); !ok || len(found) != 2 || found[0].N != 0 || found[1].N != 0 {
		t.Fatalf("Tally of a database of sessions with none = %v %v; want 0 sessions and 0 messages", found, ok)
	}
}

// settings returns the settings of a profile whose database of sessions is the file at path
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
		t.Fatalf("the settings name the database %q; want %q", got, path)
	}
	return cfg
}

// numbered makes a database at path with the two sequenced tables, numbering epochs to epochs and admissions to admissions, none for 0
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

// A restore of an older copy of the database of sessions keeps the epoch and admission numbers from going back: the copy is raised to the
// numbers the database it goes over handed out, each table on its own, and an insert into the copy then takes the next number. A copy
// whose numbers reach those already is left as it is, a database that is not there has handed none out, a database that is not the one
// the settings name is not touched, and a database whose numbers can't be read refuses the restore
func TestFloorKeepsEpochAndAdmissionNumbersFromGoingBack(t *testing.T) {
	dir := t.TempDir()
	live, staged := filepath.Join(dir, "sessions.db"), filepath.Join(dir, ".sessions.db.restore")
	cfg := settings(t, live)
	at := backup.Kept{Path: "sessions.db", Shared: true, Kind: backup.State, Database: true, Title: "Sessions"}
	numbered(t, live, 7, 40)
	numbered(t, staged, 3, 55)
	raisedAny, err := (kept{}).Floor(t.Context(), cfg, at, staged, live)
	if err != nil || !raisedAny {
		t.Fatalf("Floor over a database with higher epoch numbers = %v %v; want a raise", raisedAny, err)
	}
	got, err := numbers(t.Context(), staged)
	if err != nil {
		t.Fatal(err)
	}
	if got["runtime_epochs"] != 7 || got["admissions"] != 55 {
		t.Fatalf("the copy hands out numbers after %v; want epochs after 7 and admissions after 55", got)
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
		t.Fatalf("the next epoch of the raised copy is %d (%v); want 8", epoch, err)
	}
	if raisedAny, err := (kept{}).Floor(t.Context(), cfg, at, staged, live); err != nil || raisedAny {
		t.Fatalf("Floor of a copy whose numbers reach the database's = %v %v; want nothing raised", raisedAny, err)
	}
	if raisedAny, err := (kept{}).Floor(t.Context(), cfg, at, staged, filepath.Join(dir, "missing", "sessions.db")); err != nil || raisedAny {
		t.Fatalf("Floor over a database that is not there = %v %v; want nothing raised", raisedAny, err)
	}
	other := backup.Kept{Path: "other.db", Shared: true, Kind: backup.State, Database: true, Title: "Other"}
	if raisedAny, err := (kept{}).Floor(t.Context(), cfg, other, staged, live); err != nil || raisedAny {
		t.Fatalf("Floor of a database the settings do not name = %v %v; want nothing", raisedAny, err)
	}
	// A database of sessions of another installation whose file is no database
	elsewhere := filepath.Join(dir, "elsewhere")
	if err := os.Mkdir(elsewhere, 0o700); err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(elsewhere, "sessions.db")
	if err := os.WriteFile(broken, []byte(strings.Repeat("not a database ", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (kept{}).Floor(t.Context(), settings(t, broken), at, staged, broken); err == nil {
		t.Fatal("Floor over a database whose numbers can't be read let the restore go on")
	}
}

// A copy without the table of numbers is refused while the database it goes over handed numbers out, since the store would number from
// one again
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
		t.Fatal("a copy without the table of numbers was let over a database that handed numbers out")
	}
}
