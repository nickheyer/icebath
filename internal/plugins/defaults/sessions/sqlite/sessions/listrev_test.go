package sessions

import (
	"bytes"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// listProbe is the wait that the watcher of a session list gives the list reads (upstream busy_timeout_s=0.05)
const listProbe = 50 * time.Millisecond

// listStamp reads the session list revision and the cookie of the store with the wait of listProbe, and fails the test when the read fails
func listStamp(t *testing.T, st *store) (int64, int64, bool) {
	t.Helper()
	revision, cookie, kept, err := st.ListRevision(t.Context(), listProbe)
	if err != nil {
		t.Fatal(err)
	}
	return revision, cookie, kept
}

// listDigestOf reads the digest of the session list of the store with the wait of listProbe, and fails the test when the read fails
func listDigestOf(t *testing.T, st *store) ([]string, []byte) {
	t.Helper()
	fields, digest, err := st.ListDigest(t.Context(), listProbe)
	if err != nil {
		t.Fatal(err)
	}
	return fields, digest
}

// omitListRevision drops the three triggers that move the session list revision and deletes the revision, which leaves a file that keeps
// no revision (upstream omit_session_list_revision)
func omitListRevision(exec func(query string, args ...any)) {
	for _, name := range listTriggers {
		exec(`DROP TRIGGER IF EXISTS ` + name)
	}
	exec(`DELETE FROM state_meta WHERE key = ?`, listRevisionKey)
}

// journalStore opens a store whose file keeps the journal mode given, a write-ahead log or a rollback journal
func journalStore(t *testing.T, mode string) *store {
	t.Helper()
	if mode == sqliteconfig.Delete {
		return rollbackStore(t)
	}
	st, _ := openTestStore(t, t.TempDir())
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('hk3-open', '1')`)
	if got := modeOf(st); got != mode {
		t.Fatalf("the store opened its file in journal mode %q, want %q", got, mode)
	}
	return st
}

// The session list revision starts at zero and moves when a session is made and when a listed column changes. An activity stamp and a
// change to another column leave it as it was, and the schema cookie read with it moves with a change to the schema alone. Without one of
// the three triggers, or without the state_meta table, the file keeps no revision, and the triggers made again bring back the count where
// it was. Both journal modes read it the same way (upstream session_projection_revision,
// test_session_projection_digest_matches_legacy_probe and test_sidebar_membership_mutation_lineage_inheritance_and_revision_bump)
func TestListRevisionCountsListChangesOnly(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{sqliteconfig.WAL, sqliteconfig.Delete} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			st := journalStore(t, mode)
			write := storeExec(t, st)
			start, cookie, kept := listStamp(t, st)
			if !kept || start != 0 {
				t.Fatalf("a store with no session answered the revision %d, kept %v, want 0 and kept", start, kept)
			}
			id := madeSession(t, st)
			made, same, kept := listStamp(t, st)
			if !kept || made <= start || same != cookie {
				t.Fatalf("a new session moved the revision from %d to %d and the cookie from %d to %d, kept %v", start, made, cookie, same,
					kept)
			}
			if err := st.Touch(ctx, id, time.Time{}, "reading a file", "agent"); err != nil {
				t.Fatal(err)
			}
			write(`UPDATE sessions SET input_tokens = input_tokens + 5 WHERE id = ?`, id)
			if stamped, _, _ := listStamp(t, st); stamped != made {
				t.Errorf("an activity stamp and a token count moved the revision from %d to %d", made, stamped)
			}
			if _, err := st.SetTitle(ctx, id, "Renamed", sessions.TitleUser); err != nil {
				t.Fatal(err)
			}
			titled, _, _ := listStamp(t, st)
			if titled <= made {
				t.Errorf("a new title left the revision at %d, from %d", titled, made)
			}
			write(`CREATE TABLE hk3_scratch (a)`)
			if again, moved, kept := listStamp(t, st); !kept || again != titled || moved == cookie {
				t.Errorf("a new table answered the revision %d and the cookie %d, kept %v, want %d and a cookie other than %d", again, moved,
					kept, titled, cookie)
			}
			write(`DROP TRIGGER ` + listUpdate)
			if revision, cookie, kept := listStamp(t, st); kept || revision != 0 || cookie != 0 {
				t.Errorf("without the update trigger the file answered the revision %d and the cookie %d, kept %v", revision, cookie, kept)
			}
			write(housekeepingSchema)
			if back, _, kept := listStamp(t, st); !kept || back != titled {
				t.Errorf("with the triggers made again the revision is %d, kept %v, want %d", back, kept, titled)
			}
			write(`DROP TABLE state_meta`)
			if revision, cookie, kept := listStamp(t, st); kept || revision != 0 || cookie != 0 {
				t.Errorf("without the state_meta table the file answered the revision %d and the cookie %d, kept %v", revision, cookie, kept)
			}
		})
	}
}

// The list reads wait for another process's lock only as long as their caller says. Behind an exclusive lock they give up with contention
// long before the wait every read has, and every reader waits as long as every read does once they are done. Once the lock is gone they
// answer (upstream busy_timeout_s of session_projection_revision and session_projection_digest, whose probe puts back the wait of the
// connection it borrowed)
func TestListReadsGiveUpAfterTheirWait(t *testing.T) {
	t.Parallel()
	st := rollbackStore(t)
	ctx := t.Context()
	madeSession(t, st)
	// The reads before the lock leave a reader open in the pool, so the reads behind it take that reader and open none
	if _, _, kept := listStamp(t, st); !kept {
		t.Fatal("the revision is not kept before the lock")
	}
	listDigestOf(t, st)
	address, err := sqlitex.URI(st.path, "_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatal(err)
	}
	blocker, err := sql.Open("sqlite", address)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	held, err := blocker.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if _, err := held.ExecContext(ctx, `BEGIN EXCLUSIVE`); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	_, _, kept, revisionErr := st.ListRevision(ctx, listProbe)
	fields, digest, digestErr := st.ListDigest(ctx, listProbe)
	waited := time.Since(started)
	if _, err := held.ExecContext(ctx, `ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(revisionErr, fault.ErrContention) || kept {
		t.Errorf("the revision behind another connection's exclusive lock answered kept %v, %v", kept, revisionErr)
	}
	if !errors.Is(digestErr, fault.ErrContention) || fields != nil || digest != nil {
		t.Errorf("the digest behind another connection's exclusive lock answered %v, %x, %v", fields, digest, digestErr)
	}
	if waited >= connBusy {
		t.Errorf("two list reads with a wait of %s each waited %s behind the lock", listProbe, waited)
	}
	reader := readerOf(st)
	conns := make([]*sql.Conn, 0, readPool)
	defer func() {
		for _, conn := range conns {
			conn.Close()
		}
	}()
	for range readPool {
		conn, err := reader.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, conn)
		var busy int64
		if err := conn.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busy); err != nil {
			t.Fatal(err)
		}
		if busy != connBusy.Milliseconds() {
			t.Errorf("a reader waits %d ms for a lock after the list reads, want %d", busy, connBusy.Milliseconds())
		}
	}
	// Every reader goes back to the pool before the reads that follow take one
	for _, conn := range conns {
		conn.Close()
	}
	conns = nil
	if _, _, kept := listStamp(t, st); !kept {
		t.Error("the revision is not kept once the lock is gone")
	}
	if fields, digest := listDigestOf(t, st); !slices.Equal(fields, listFields) || len(digest) != 16 {
		t.Errorf("once the lock is gone the digest names %v and has %d bytes", fields, len(digest))
	}
}

// The digest names the listed columns that the sessions table has and is 16 bytes. An activity stamp, the triggers dropped and a change to
// a column the list does not show leave it as it was, and a new title or a change to any listed column moves it. It reads the sessions in
// the order of their ids, so the order they were written in does not count. Without a listed column the digest names the others and
// moves, and without the sessions table there is no digest (upstream session_projection_digest,
// test_session_projection_digest_tracks_the_listed_columns_only and test_session_projection_digest_matches_legacy_probe)
func TestListDigestFollowsTheListedColumnsOnly(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	write := storeExec(t, st)
	id := madeSession(t, st)
	fields, first := listDigestOf(t, st)
	if !slices.Equal(fields, listFields) || len(first) != 16 {
		t.Fatalf("the digest names %v and has %d bytes, want %v and 16", fields, len(first), listFields)
	}
	if err := st.Touch(ctx, id, time.Time{}, "reading a file", "agent"); err != nil {
		t.Fatal(err)
	}
	if _, stamped, err := st.ListDigest(ctx, time.Second); err != nil || !bytes.Equal(stamped, first) {
		t.Errorf("an activity stamp moved the digest from %x to %x, %v", first, stamped, err)
	}
	if _, err := st.SetTitle(ctx, id, "Renamed", sessions.TitleUser); err != nil {
		t.Fatal(err)
	}
	_, titled := listDigestOf(t, st)
	if bytes.Equal(titled, first) {
		t.Error("a new title left the digest as it was")
	}
	omitListRevision(write)
	if _, _, kept := listStamp(t, st); kept {
		t.Error("the file keeps a revision without its triggers")
	}
	if _, omitted := listDigestOf(t, st); !bytes.Equal(omitted, titled) {
		t.Errorf("the dropped triggers moved the digest from %x to %x", titled, omitted)
	}
	// One session of the two is changed column by column. The other is the parent the changed parent_session_id names, and the prompt is
	// the one the changed prompt and tools hashes name
	write(`INSERT INTO system_prompts (hash, prompt) VALUES ('1', 'A prompt.')`)
	write(`INSERT INTO sessions (id, profile, source, started_at) VALUES ('1', 'default', 'cli', 1), ('s', 'default', 'cli', 1)`)
	row := readCount(t, st, `SELECT rowid FROM sessions WHERE id = 's'`)
	moved := func(column string) string {
		quoted := `"` + column + `"`
		return `UPDATE sessions SET ` + quoted + ` = CASE WHEN ` + quoted + ` IS NULL THEN 1 ` +
			`WHEN typeof(` + quoted + `) IN ('integer', 'real') THEN ` + quoted + ` + 1 ELSE ` + quoted + ` || '-moved' END WHERE rowid = ?`
	}
	_, digest := listDigestOf(t, st)
	for _, field := range listFields {
		write(moved(field), row)
		_, next := listDigestOf(t, st)
		if bytes.Equal(next, digest) {
			t.Errorf("a change to %s left the digest as it was", field)
		}
		digest = next
	}
	columns := func() []string {
		db, done, err := st.read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer done()
		return firstColumn(t, db, `SELECT name FROM pragma_table_info('sessions')`)
	}()
	for _, column := range columns {
		if slices.Contains(listFields, column) {
			continue
		}
		write(moved(column), row)
		if _, next := listDigestOf(t, st); !bytes.Equal(next, digest) {
			t.Errorf("a change to %s moved the digest", column)
			digest = next
		}
	}
	// The second pair of rows takes the row ids of the first in the other order
	write(`INSERT INTO sessions (id, profile, source, started_at) VALUES ('o-b', 'default', 'cli', 2)`)
	write(`INSERT INTO sessions (id, profile, source, started_at) VALUES ('o-a', 'default', 'cli', 2)`)
	_, written := listDigestOf(t, st)
	write(`DELETE FROM sessions WHERE id IN ('o-a', 'o-b')`)
	write(`INSERT INTO sessions (id, profile, source, started_at) VALUES ('o-a', 'default', 'cli', 2)`)
	write(`INSERT INTO sessions (id, profile, source, started_at) VALUES ('o-b', 'default', 'cli', 2)`)
	if _, rewritten := listDigestOf(t, st); !bytes.Equal(rewritten, written) {
		t.Errorf("the same sessions written in another order moved the digest from %x to %x", written, rewritten)
	}
	write(`ALTER TABLE sessions DROP COLUMN last_read_at`)
	want := slices.DeleteFunc(slices.Clone(listFields), func(field string) bool { return field == "last_read_at" })
	if fields, dropped := listDigestOf(t, st); !slices.Equal(fields, want) || len(dropped) != 16 || bytes.Equal(dropped, written) {
		t.Errorf("without last_read_at the digest names %v and reads %x, want %v and a digest other than %x", fields, dropped, want, written)
	}
	write(`DROP TABLE sessions`)
	if fields, digest, err := st.ListDigest(ctx, listProbe); err != nil || fields != nil || digest != nil {
		t.Errorf("a file without a sessions table answered the digest %v, %x, %v", fields, digest, err)
	}
	if _, _, kept := listStamp(t, st); kept {
		t.Error("a file without a sessions table keeps a revision")
	}
}

// A copy restored over the file can carry the revision the file had over other rows. SQLite moves the cookie of the file it restores into,
// so the stamp moves all the same, and the digest moves with the rows. A copy that kept no revision gets the triggers again when the store
// opens the restored file, so the revision is kept again and starts over (upstream test_in_place_restore_invalidates_the_session_list,
// equal-revision and legacy-reopened-before-poll)
func TestListStampMovesWhenARestoreTiesTheRevision(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		omit bool
	}{{"tied", false}, {"omitted", true}} {
		t.Run(c.name, func(t *testing.T) {
			ctx := t.Context()
			st, _ := openTestStore(t, t.TempDir())
			id := madeSession(t, st)
			if _, err := st.SetTitle(ctx, id, "Original", sessions.TitleUser); err != nil {
				t.Fatal(err)
			}
			revision, cookie, kept := listStamp(t, st)
			if !kept || revision == 0 {
				t.Fatalf("the live file answered the revision %d, kept %v", revision, kept)
			}
			_, digest := listDigestOf(t, st)
			snapshot := filepath.Join(t.TempDir(), "snapshot.db")
			if copied, err := st.Admin().BackupTo(ctx, snapshot, 0); err != nil || !copied {
				t.Fatalf("the copy answered %v, %v", copied, err)
			}
			raw := openDB(t, "file:"+snapshot)
			edit := execer(t, raw)
			edit(`UPDATE sessions SET title = 'Restored' WHERE id = ?`, id)
			want := revision
			if c.omit {
				omitListRevision(edit)
				want = 0
			} else {
				edit(`UPDATE state_meta SET value = ? WHERE key = ?`, strconv.FormatInt(revision, 10), listRevisionKey)
			}
			if err := raw.Close(); err != nil {
				t.Fatal(err)
			}
			if restored, err := st.Admin().RestoreFrom(ctx, snapshot, nil); err != nil || !restored {
				t.Fatalf("the restore answered %v, %v", restored, err)
			}
			if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE title = 'Restored'`); n != 1 {
				t.Fatalf("the restored file holds %d sessions with the title of the copy, want 1", n)
			}
			after, moved, kept := listStamp(t, st)
			if !kept || after != want || moved == cookie {
				t.Errorf("after the restore the file answered the revision %d and the cookie %d, kept %v, want %d and a cookie other than %d",
					after, moved, kept, want, cookie)
			}
			if _, restored := listDigestOf(t, st); bytes.Equal(restored, digest) {
				t.Error("the restored rows left the digest as it was")
			}
		})
	}
}
