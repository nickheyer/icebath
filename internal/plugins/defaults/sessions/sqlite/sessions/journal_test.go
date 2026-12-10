package sessions

import (
	"database/sql"
	"path/filepath"
	"testing"

	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// The journal of a store follows its file system, as upstream's sqlite_support does: a folder shared with a virtual machine never starts a
// write-ahead log, a network file system starts one only when Journal mode was chosen, a store that has one keeps it, and a file system of
// this computer takes one
func TestTheJournalFollowsItsFileSystem(t *testing.T) {
	t.Parallel()
	wal, rollback := sqliteconfig.WAL, sqliteconfig.Delete
	for _, c := range []struct {
		name string
		// The file system the store is on, the journal the file has, whether Journal mode was chosen, and the journal it takes
		kind, from string
		chosen     bool
		want       string
	}{
		{"a network file system keeps a rollback journal by default", "nfs4", rollback, false, rollback},
		{"a network share of Windows keeps a rollback journal by default", fsx.RemoteKind, rollback, false, rollback},
		{"a network file system takes the write-ahead log chosen", "cifs", rollback, true, wal},
		{"a folder shared with a virtual machine keeps a rollback journal though one was chosen", "virtiofs", rollback, true, rollback},
		{"a write-ahead log on a network file system stays", "sshfs", wal, false, wal},
		{"a file system of this computer takes the write-ahead log", "ext4", rollback, false, wal},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, _ := openTestStore(t, t.TempDir())
			if c.chosen {
				if err := st.config.Set(sqliteconfig.JournalMode, wal); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(t.TempDir(), "state.db")
			uri, err := sqlitex.URI(path, "")
			if err != nil {
				t.Fatal(err)
			}
			db, err := sql.Open("sqlite", uri)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			if _, err := db.ExecContext(t.Context(), "PRAGMA journal_mode="+c.from+"; CREATE TABLE kept (id INTEGER)"); err != nil {
				t.Fatal(err)
			}
			mode, err := st.journalOn(t.Context(), db, path, c.kind)
			if err != nil {
				t.Fatal(err)
			}
			var held string
			if err := db.QueryRowContext(t.Context(), "PRAGMA journal_mode").Scan(&held); err != nil {
				t.Fatal(err)
			}
			if mode != c.want || held != c.want {
				t.Fatalf("on %s, from %s with Journal mode chosen %v, the store takes %s and the file holds %s, want %s", c.kind, c.from, c.chosen,
					mode, held, c.want)
			}
		})
	}
}
