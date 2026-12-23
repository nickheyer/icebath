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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// run executes SQL statements against the SQLite database at path.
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

// word reads the single word stored in table kept and lists all tables in path.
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
		t.Fatalf("failed to read word from %s: %v", path, err)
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

// raising is a test Floorer that adds a table to the staged copy on its second call (under the live DB lock).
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

// Verify restoreCopy stages a temporary copy, runs Floor before and under the write lock,
// rejects refused restores cleanly, and leaves the source snapshot unmodified.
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
	refusing.Register(raising{calls: &calls, refuse: errors.New("monotonic floor check failed")})
	if err := refusing.restoreCopy(t.Context(), entry, snapshot, live, nil); err == nil {
		t.Fatal("expected refused restore to fail")
	}
	if found, _ := word(t, live); found != "live" {
		t.Fatalf("refused restore modified live database: got %q", found)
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
		t.Fatalf("restoreCopy failed: %v", err)
	}
	if calls != 2 {
		t.Errorf("Floor called %d times, want 2", calls)
	}
	if seen != "live" {
		t.Errorf("before callback saw %q, want %q", seen, "live")
	}
	found, tables := word(t, live)
	if found != "snapshot" || len(tables) != 2 || tables[0] != "kept" || tables[1] != "raised" {
		t.Fatalf("restored database has word=%q tables=%v, want word=%q with [kept raised]", found, tables, "snapshot")
	}
	entries, err := os.ReadDir(filepath.Dir(snapshot))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("snapshot directory has %d files after restore, want 1", len(entries))
	}
	if after, err := os.ReadFile(snapshot); err != nil || !bytes.Equal(after, taken) {
		t.Errorf("snapshot file changed during restore (%v)", err)
	}
	left, err := os.ReadDir(filepath.Dir(live))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range left {
		if stagedName().MatchString(entry.Name()) {
			t.Errorf("leftover staged file %s in live directory", entry.Name())
		}
	}
}

// Verify health distinguishes database corruption from inconclusive checks (such as a canceled context).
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
		t.Errorf("healthy database reported damaged: %q", problem)
	}
	if problem := b.health(t.Context(), member{name: "broken.db", path: broken, database: true, title: "Broken"}); problem == "" {
		t.Error("corrupt file reported healthy")
	}
	// A canceled context produces an inconclusive check rather than false corruption.
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if verdict := sqlitex.Check(ended, sound, true, true, checkLimit); verdict.Valid != sqlitex.Unknown {
		t.Fatalf("inconclusive check returned %v, want Unknown", verdict.Valid)
	}
	if problem := b.health(ended, member{name: "sound.db", path: sound, database: true, title: "Sound"}); problem != "" {
		t.Errorf("inconclusive check reported damaged: %q", problem)
	}
}

// Verify emergencyCopy retains the two newest copies, cleans stale staging files older than 2 hours,
// and leaves recent staging files from other runs untouched.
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
		t.Fatalf("emergencyCopy failed: %v", err)
	}
	if filepath.Dir(made) != dir || !strings.HasPrefix(filepath.Base(made), prefix) || !strings.HasSuffix(made, "-"+strconv.Itoa(os.Getpid())+".bak") {
		t.Fatalf("unexpected emergency copy path %s", made)
	}
	if info, err := os.Stat(made); err != nil || info.Size() != size {
		t.Fatalf("emergency copy size mismatch: stat=%v err=%v want=%d", info, err, size)
	}
	if found, _ := word(t, made); found != "one" {
		t.Fatalf("emergency copy content = %q, want %q", found, "one")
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
			t.Errorf("expected %s to be pruned", gone)
		}
	}
	for _, kept := range []string{older[2], young, filepath.Base(made), "state.db"} {
		if !slices.Contains(names, kept) {
			t.Errorf("expected %s to remain", kept)
		}
	}
	for _, name := range names {
		if strings.HasPrefix(name, prefix) && strings.Contains(name, "-"+strconv.Itoa(os.Getpid())+".partial") {
			t.Errorf("leftover staging file %s", name)
		}
	}
}

// Verify shrunk reports a message whenever any counted record type shrinks, and returns "" otherwise.
func TestShrunkNamesEverySortOfAStoreThatHoldsFewer(t *testing.T) {
	was := []Tally{{N: 4, What: "sessions"}, {N: 1052, What: "messages"}}
	if got, want := shrunk("shared/sessions.db", was, []Tally{{N: 4, What: "sessions"}, {N: 40, What: "messages"}}),
		"shared/sessions.db has 4 sessions and 40 messages now, 4 and 1,052 before."; got != want {
		t.Errorf("shrunk = %q; want %q", got, want)
	}
	if got := shrunk("shared/sessions.db", was, []Tally{{N: 5, What: "sessions"}, {N: 1052, What: "messages"}}); got != "" {
		t.Errorf("expected empty result when counts did not shrink, got %q", got)
	}
	if got, want := shrunk("tasks.db", []Tally{{N: 2, What: "tasks"}}, []Tally{{N: 1, What: "tasks"}}),
		"tasks.db has 1 task now, 2 before."; got != want {
		t.Errorf("shrunk = %q; want %q", got, want)
	}
}
