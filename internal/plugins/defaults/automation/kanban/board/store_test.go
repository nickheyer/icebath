package board

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// testBoards creates a Boards instance backed by a temporary directory.
func testBoards(t *testing.T) *Boards {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	kanbanconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return New(cfg, nil, nil, nil, nil)
}

// oddFolder creates a directory containing URI-reserved characters (#, %20, and ? on non-Windows).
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

// rowsIn counts rows in table from a read-only SQLite connection.
func rowsIn(t *testing.T, path, table string) int {
	t.Helper()
	uri, err := sqlitex.URI(path, "mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		t.Fatalf("failed to count rows in %s (%s): %v", table, path, err)
	}
	return n
}

// TestAStoreKeepsItsFileInAFolderOfAnyName verifies store open, write, and reopen in directories with URI-special characters.
func TestAStoreKeepsItsFileInAFolderOfAnyName(t *testing.T) {
	ctx := t.Context()
	b := testBoards(t)
	dir := oddFolder(t)
	folder := filepath.Join(dir, "main")
	s, err := b.openStore(ctx, "main", folder)
	if err != nil {
		t.Fatal(err)
	}
	err = s.write(ctx, func(w *tx) error {
		_, err := w.Exec(`INSERT INTO tasks (id, title, status, created_at) VALUES ('t_1', 'A task', ?, ?)`, Ready, w.now.Unix())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.close(); err != nil {
		t.Fatal(err)
	}
	s, err = b.openStore(ctx, "main", folder)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	var tasks int
	if err := s.db.Load().QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks`).Scan(&tasks); err != nil || tasks != 1 {
		t.Fatalf("reopened board task count = %d, err = %v; want 1, nil", tasks, err)
	}
	path := filepath.Join(folder, "kanban.db")
	if n := rowsIn(t, path, "tasks"); n != 1 {
		t.Fatalf("%s task count = %d; want 1", path, n)
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(dir), "a")); err == nil {
		t.Fatal("SQLite truncated database path at #")
	}
}

// TestBoardShapesAndLookups verifies that validSlug accepts exactly what ^[a-z0-9][a-z0-9_-]{0,63}$ accepts, the attachment limit
// message and its identity, the run failure labels, the sort clauses with their listed names, contracts, and repairable index errors.
func TestBoardShapesAndLookups(t *testing.T) {
	slug := regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	slugs := []string{"", "a", "0", "_", "-", "a_", "a-", "A", "aB", "a b", "a/b", "a.b", "a\n", "é", strings.Repeat("a", 64),
		strings.Repeat("a", 65), "a" + strings.Repeat("-", 63), "default"}
	for c := range 256 {
		slugs = append(slugs, string([]byte{byte(c)}), "a"+string([]byte{byte(c)}))
	}
	for _, text := range slugs {
		if got, want := validSlug(text), slug.MatchString(text); got != want {
			t.Errorf("validSlug(%q) = %v, want %v", text, got, want)
		}
	}
	if want := "The file exceeds the " + strs.Size(AttachmentLimit) + " attachment limit. Attach a smaller file."; ErrTooLarge.Error() != want ||
		!errors.Is(fmt.Errorf("upload: %w", ErrTooLarge), ErrTooLarge) || errors.Is(errors.New(want), ErrTooLarge) {
		t.Errorf("ErrTooLarge = %q, want %q matching only wrapped ErrTooLarge errors", ErrTooLarge, want)
	}
	for outcome, want := range map[string]string{OutcomeSpawnFailed: "spawn", OutcomeTimedOut: "timeout", OutcomeCrashed: "crash",
		OutcomeCompleted: "", OutcomeBlocked: "", "": ""} {
		if got := failureLabel(outcome); got != want {
			t.Errorf("failureLabel(%q) = %q, want %q", outcome, got, want)
		}
	}
	clauses := map[string]string{
		"assignee":       "assignee ASC, created_at ASC, id ASC",
		"completed-desc": "completed_at DESC NULLS LAST, id DESC",
		"created":        "created_at ASC, id ASC",
		"created-desc":   "created_at DESC, id DESC",
		"priority":       "priority ASC, created_at ASC, id ASC",
		"priority-desc":  "priority DESC, created_at ASC, id ASC",
		"status":         "status ASC, created_at ASC, id ASC",
		"title":          "title ASC, id ASC",
		"updated":        "started_at DESC NULLS LAST, created_at DESC, id DESC",
	}
	for name, want := range clauses {
		if got, ok := sortClause(name); !ok || got != want {
			t.Errorf("sortClause(%q) = %q, %v, want %q", name, got, ok, want)
		}
	}
	if got, ok := sortClause("newest"); ok {
		t.Errorf("sortClause(newest) = %q, want a refusal", got)
	}
	if names, want := sortNames(), slices.Sorted(maps.Keys(clauses)); !slices.Equal(names, want) || priorityOrder != clauses["priority-desc"] {
		t.Errorf("sortNames() = %v, want %v with the priority-desc clause as the default", names, want)
	}
	pull := "https://github.com/acme/web/pull/12"
	for text, want := range map[string]string{"": localOnly, " acme/web ": "acme/web", pull: pull, "acme": "", "https://github.com/acme/web/pull/0": "",
		"http://github.com/acme/web/pull/1": ""} {
		if got, err := Contract(text); got != want || (err == nil) != (want != "") {
			t.Errorf("Contract(%q) = %q, %v, want %q", text, got, err, want)
		}
	}
	errs := []string{"wrong # of entries in index idx_a", "row 4 missing from index idx_b", "row 9 missing from index idx_a"}
	if got := indexOnly(errs); !slices.Equal(got, []string{"idx_a", "idx_b"}) {
		t.Errorf("indexOnly = %v, want idx_a and idx_b", got)
	}
	if got := indexOnly([]string{"wrong # of entries in index idx_a", "page 3 is never used"}); got != nil {
		t.Errorf("indexOnly with a page error = %v, want nil", got)
	}
}
