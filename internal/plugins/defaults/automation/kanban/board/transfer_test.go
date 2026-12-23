package board

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// TestScrubAndVetOpenAFileInAFolderOfAnyName verifies scrubCopy and vetCopy in directories containing URI-special characters.
func TestScrubAndVetOpenAFileInAFolderOfAnyName(t *testing.T) {
	ctx := t.Context()
	b := testBoards(t)
	s, err := b.openStore(ctx, "main", filepath.Join(oddFolder(t), "main"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	err = s.write(ctx, func(w *tx) error {
		if _, err := w.Exec(`INSERT INTO tasks (id, title, status, claim, session, created_at) VALUES ('t_1', 'A task', ?, 'host:1', `+
			`'session-a', ?)`, Running, w.now.Unix()); err != nil {
			return err
		}
		_, err := w.Exec(`INSERT INTO subscriptions (task_id, place, chat, profile, created_at) VALUES ('t_1', 'chat', 'c-1', 'default', ?)`,
			w.now.Unix())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(oddFolder(t), "kanban.db")
	err = s.read(ctx, func(q sqlitex.Querier) error {
		_, err := q.ExecContext(ctx, `VACUUM INTO ?`, copied)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	counts, err := scrubCopy(ctx, copied)
	if err != nil {
		t.Fatalf("scrubCopy(%s) failed: %v", copied, err)
	}
	if counts["tasks"] != 1 {
		t.Fatalf("scrubCopy counted %v; want 1 task", counts)
	}
	if n := rowsIn(t, copied, "subscriptions"); n != 0 {
		t.Fatalf("scrubbed copy retains %d subscriptions", n)
	}
	uri, err := sqlitex.URI(copied, "mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	var claim, session, status string
	err = db.QueryRowContext(ctx, `SELECT claim, session, status FROM tasks WHERE id = 't_1'`).Scan(&claim, &session, &status)
	db.Close()
	if err != nil || claim != "" || session != "" || status != Ready {
		t.Fatalf("scrubbed task = (%q, %q, %q, %v); want empty claim/session and status %s", claim, session, status, err, Ready)
	}
	if err := vetCopy(ctx, copied); err != nil {
		t.Fatalf("vetCopy(%s) failed: %v", copied, err)
	}
	other := filepath.Join(oddFolder(t), "kanban.db")
	uri, err = sqlitex.URI(other, "")
	if err != nil {
		t.Fatal(err)
	}
	if db, err = sql.Open("sqlite", uri); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{"PRAGMA application_id = 7", "CREATE TABLE notes (body TEXT)"} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	db.Close()
	if err := vetCopy(ctx, other); err == nil || !strings.Contains(err.Error(), "not an icebath board") {
		t.Fatalf("vetCopy(%s) = %v; want error containing 'not an icebath board'", other, err)
	}
}
