package sessions

import (
	"database/sql"
	"path/filepath"
	"testing"

	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Verifies journalOn mode selection across local, network, and VM filesystems.
func TestTheJournalFollowsItsFileSystem(t *testing.T) {
	t.Parallel()
	wal, rollback := sqliteconfig.WAL, sqliteconfig.Delete
	for _, c := range []struct {
		name string
		// kind is the mount type, from is the initial journal mode, chosen indicates explicit JournalMode config, and want is the expected mode.
		kind, from string
		chosen     bool
		want       string
	}{
		{"network filesystem keeps rollback journal by default", "nfs4", rollback, false, rollback},
		{"Windows remote share keeps rollback journal by default", fsx.RemoteKind, rollback, false, rollback},
		{"network filesystem uses explicitly configured WAL", "cifs", rollback, true, wal},
		{"VM shared directory stays on rollback journal even when WAL is configured", "virtiofs", rollback, true, rollback},
		{"existing WAL on network filesystem stays WAL", "sshfs", wal, false, wal},
		{"local filesystem enables WAL", "ext4", rollback, false, wal},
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
				t.Fatalf("kind=%s from=%s chosen=%v: journalOn=%s pragma=%s, want %s", c.kind, c.from, c.chosen,
					mode, held, c.want)
			}
		})
	}
}
