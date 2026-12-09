package backup

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// run runs the statements on the database at path, made when it is not there
func run(t *testing.T, path string, statements ...string) {
	t.Helper()
	address, err := sqlitex.URI(path, "_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", address)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, statement := range statements {
		if _, err := db.ExecContext(t.Context(), statement); err != nil {
			t.Fatalf("%s on %s failed: %v", statement, path, err)
		}
	}
}

// word reads the one word the table kept of the database at path holds, and the tables the database has
func word(t *testing.T, path string) (string, []string) {
	t.Helper()
	address, err := sqlitex.URI(path, "mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", address)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var found string
	if err := db.QueryRowContext(t.Context(), `SELECT word FROM kept`).Scan(&found); err != nil {
		t.Fatalf("the word of %s can't be read: %v", path, err)
	}
	rows, err := db.QueryContext(t.Context(), `SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	return found, tables
}

// raising is a registrant that keeps the numbers of its databases from going back as a test sees it: its first call, before the restore
// starts, changes nothing, and its call inside the restore, while the restore holds the database, adds a table to the copy SQLite is
// reading, as a raise of numbers handed out meanwhile changes that copy. With refuse set, every call refuses the restore
type raising struct {
	calls  *int
	refuse error
}

func (raising) Keeps(*config.Config) []Kept { return nil }

func (r raising) Floor(ctx context.Context, _ *config.Config, _ Kept, staged, _ string) (bool, error) {
	*r.calls++
	if r.refuse != nil {
		return false, r.refuse
	}
	if *r.calls < 2 {
		return false, nil
	}
	address, err := sqlitex.URI(staged, "mode=rw&_pragma=busy_timeout(5000)")
	if err != nil {
		return false, err
	}
	db, err := sql.Open("sqlite", address)
	if err != nil {
		return false, err
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `CREATE TABLE raised (n INTEGER)`); err != nil {
		return false, err
	}
	return true, nil
}

// A restore of a database from a snapshot goes through a private copy that the registrants keeping numbers from going back raise: once
// before the restore, and again while the restore holds the database, after the step that runs first saw the database as it was. A change
// of the copy at that moment lands whole, its first page included, because SQLite starts its copy over. A registrant that refuses stops the
// restore with the database unchanged. The snapshot is read only as bytes, so nothing is left beside it and it stays as it was
func TestRestoreCopyRaisesTheCopyWhileTheDatabaseIsHeld(t *testing.T) {
	dir := t.TempDir()
	live, snapshot := filepath.Join(dir, "live", "state.db"), filepath.Join(dir, "snapshot", "state.db")
	for _, folder := range []string{filepath.Dir(live), filepath.Dir(snapshot)} {
		if err := os.Mkdir(folder, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	run(t, live, `PRAGMA journal_mode = WAL`, `CREATE TABLE kept (word TEXT)`, `INSERT INTO kept VALUES ('live')`)
	run(t, snapshot, `CREATE TABLE kept (word TEXT)`, `INSERT INTO kept VALUES ('snapshot')`)
	taken, err := os.ReadFile(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	entry := Entry{Name: "shared/state.db", Kind: "state", Database: true}

	refusing := planHost(t)
	calls := 0
	refusing.Register(raising{calls: &calls, refuse: errors.New("the numbers can't be read")})
	if err := refusing.restoreCopy(t.Context(), entry, snapshot, live, nil); err == nil {
		t.Fatal("a restore a registrant refused went on")
	}
	if found, _ := word(t, live); found != "live" {
		t.Fatalf("a refused restore changed the database: it holds %q", found)
	}

	b := planHost(t)
	calls = 0
	b.Register(raising{calls: &calls})
	seen := ""
	before := func() error {
		seen, _ = word(t, live)
		return nil
	}
	if err := b.restoreCopy(t.Context(), entry, snapshot, live, before); err != nil {
		t.Fatalf("the restore failed: %v", err)
	}
	if calls != 2 {
		t.Errorf("the registrant was asked %d times; want once before the restore and once while it holds the database", calls)
	}
	if seen != "live" {
		t.Errorf("the step that runs first saw %q; want the database as it was", seen)
	}
	found, tables := word(t, live)
	if found != "snapshot" || len(tables) != 2 || tables[0] != "kept" || tables[1] != "raised" {
		t.Fatalf("the restored database holds %q with the tables %v; want the snapshot with the table the raise added", found, tables)
	}
	entries, err := os.ReadDir(filepath.Dir(snapshot))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("the folder of the snapshot holds %d files after the restore; want the snapshot alone", len(entries))
	}
	if after, err := os.ReadFile(snapshot); err != nil || !bytes.Equal(after, taken) {
		t.Errorf("the snapshot changed in the restore (%v)", err)
	}
	left, err := os.ReadDir(filepath.Dir(live))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range left {
		if stagedName.MatchString(entry.Name()) {
			t.Errorf("the restore left its private copy %s beside the database", entry.Name())
		}
	}
}

// The health of a database tells damage from a check that could not run. A sound database is healthy, a file that is no database is
// damaged and says why, and a database that could not be read at the moment is left as it is: it is not called damaged, so nothing
// is restored over a database that was only busy
func TestHealthTellsDamageFromACheckThatCouldNotRun(t *testing.T) {
	b := planHost(t)
	dir := t.TempDir()
	sound := filepath.Join(dir, "sound.db")
	address, err := sqlitex.URI(sound, "")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", address)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{`CREATE TABLE kept (word TEXT)`, `INSERT INTO kept VALUES ('one')`} {
		if _, err := db.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(dir, "broken.db")
	if err := os.WriteFile(broken, bytes.Repeat([]byte("not a database "), 100), 0o600); err != nil {
		t.Fatal(err)
	}
	if problem := b.health(t.Context(), member{name: "sound.db", path: sound, database: true, title: "Sound"}); problem != "" {
		t.Errorf("a sound database is called damaged: %q", problem)
	}
	if problem := b.health(t.Context(), member{name: "broken.db", path: broken, database: true, title: "Broken"}); problem == "" {
		t.Error("a file that is no database is called healthy")
	}
	// A check under a context that has ended can't read the database, which says nothing of its bytes
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if verdict := sqlitex.Check(ended, sound, true, true, checkLimit); verdict.Valid != sqlitex.Unknown {
		t.Fatalf("a check that could not run answered %v, want the verdict that tells nothing", verdict.Valid)
	}
	if problem := b.health(ended, member{name: "sound.db", path: sound, database: true, title: "Sound"}); problem != "" {
		t.Errorf("a database that could not be checked at the moment is called damaged: %q", problem)
	}
}

// An emergency copy before an update is a whole copy beside the database under a name of the moment and this process, made through a
// staging name. Only the two newest by name stay, a staging copy older than two hours goes first, and a younger one, which a copy still
// running may be writing, stays (upstream preflight_backup)
func TestEmergencyCopyKeepsTheNewestTwo(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	run(t, path, `CREATE TABLE kept (word TEXT)`, `INSERT INTO kept VALUES ('one')`)
	prefix := "state.db" + emergencyInfix
	older := []string{prefix + "2026-01-01T00-00-00-000000Z-1.bak", prefix + "2026-01-02T00-00-00-000000Z-1.bak",
		prefix + "2026-01-03T00-00-00-000000Z-1.bak"}
	stale, young := prefix+"2026-01-04T00-00-00-000000Z-7.partial", prefix+"2026-01-05T00-00-00-000000Z-8.partial"
	for _, name := range append(slices.Clone(older), stale, young) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(filepath.Join(dir, stale), past, past); err != nil {
		t.Fatal(err)
	}
	made, size, err := emergencyCopy(t.Context(), path)
	if err != nil {
		t.Fatalf("the emergency copy failed: %v", err)
	}
	if filepath.Dir(made) != dir || !strings.HasPrefix(filepath.Base(made), prefix) || !strings.HasSuffix(made, "-"+strconv.Itoa(os.Getpid())+".bak") {
		t.Fatalf("the emergency copy is at %s; want one beside the database named for the moment and this process", made)
	}
	if info, err := os.Stat(made); err != nil || info.Size() != size {
		t.Fatalf("the emergency copy measures %v (%v); want the %d bytes reported", info, err, size)
	}
	if found, _ := word(t, made); found != "one" {
		t.Fatalf("the emergency copy holds %q; want the database's word", found)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	for _, gone := range append(older[:2:2], stale) {
		if slices.Contains(names, gone) {
			t.Errorf("%s stayed", gone)
		}
	}
	for _, kept := range []string{older[2], young, filepath.Base(made), "state.db"} {
		if !slices.Contains(names, kept) {
			t.Errorf("%s went", kept)
		}
	}
	for _, name := range names {
		if strings.HasPrefix(name, prefix) && strings.Contains(name, "-"+strconv.Itoa(os.Getpid())+".partial") {
			t.Errorf("the staging copy %s stayed", name)
		}
	}
}

// A restore that leaves a database fewer records of any sort it counts says so with every sort and both counts, and one that leaves as many
// or more of each says nothing (upstream: a session store shrinks when its messages do, a board when its tasks or events do)
func TestShrunkNamesEverySortOfAStoreThatHoldsFewer(t *testing.T) {
	was := []Tally{{N: 4, What: "sessions"}, {N: 1052, What: "messages"}}
	if got, want := shrunk("shared/sessions.db", was, []Tally{{N: 4, What: "sessions"}, {N: 40, What: "messages"}}),
		"shared/sessions.db has 4 sessions and 40 messages now, 4 and 1,052 before."; got != want {
		t.Errorf("shrunk = %q; want %q", got, want)
	}
	if got := shrunk("shared/sessions.db", was, []Tally{{N: 5, What: "sessions"}, {N: 1052, What: "messages"}}); got != "" {
		t.Errorf("a store with as many records or more is called shrunk: %q", got)
	}
	if got, want := shrunk("tasks.db", []Tally{{N: 2, What: "tasks"}}, []Tally{{N: 1, What: "tasks"}}),
		"tasks.db has 1 task now, 2 before."; got != want {
		t.Errorf("shrunk = %q; want %q", got, want)
	}
}
