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

	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// listProbe sets the lock-wait timeout used by session list watcher probes (upstream busy_timeout_s=0.05).
const listProbe = 50 * time.Millisecond

func listStamp(t *testing.T, st *store) (int64, int64, bool) {
	t.Helper()
	revision, cookie, kept, err := st.ListRevision(t.Context(), listProbe)
	if err != nil {
		t.Fatal(err)
	}
	return revision, cookie, kept
}

func listDigestOf(t *testing.T, st *store) ([]string, []byte) {
	t.Helper()
	fields, digest, err := st.ListDigest(t.Context(), listProbe)
	if err != nil {
		t.Fatal(err)
	}
	return fields, digest
}

// omitListRevision drops list revision triggers and metadata (upstream omit_session_list_revision).
func omitListRevision(exec func(query string, args ...any)) {
	for _, name := range listTriggers {
		exec(`DROP TRIGGER IF EXISTS ` + name)
	}
	exec(`DELETE FROM state_meta WHERE key = ?`, listRevisionKey)
}

func journalStore(t *testing.T, mode string) *store {
	t.Helper()
	if mode == sqliteconfig.Delete {
		return rollbackStore(t)
	}
	st, _ := openTestStore(t, t.TempDir())
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('hk3-open', '1')`)
	if got := modeOf(st); got != mode {
		t.Fatalf("journal mode = %q, want %q", got, mode)
	}
	return st
}

// TestListRevisionCountsListChangesOnly verifies ListRevision increments only on list-visible column mutations across WAL and DELETE
// journal modes, tracks schema cookies, and degrades when triggers/state_meta are absent (upstream session_projection_revision,
// test_session_projection_digest_matches_legacy_probe, test_sidebar_membership_mutation_lineage_inheritance_and_revision_bump).
func TestListRevisionCountsListChangesOnly(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{sqliteconfig.WAL, sqliteconfig.Delete} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			st := journalStore(t, mode)
			write := storeExec(t, st)
			start, cookie, kept := listStamp(t, st)
			if !kept || start != 0 {
				t.Fatalf("empty store ListRevision = %d, kept=%v, want 0, true", start, kept)
			}
			id := madeSession(t, st)
			made, same, kept := listStamp(t, st)
			if !kept || made <= start || same != cookie {
				t.Fatalf("after Create: rev=%d->%d cookie=%d->%d kept=%v", start, made, cookie, same, kept)
			}
			if err := st.Touch(ctx, id, time.Time{}, "reading a file", "agent"); err != nil {
				t.Fatal(err)
			}
			write(`UPDATE sessions SET input_tokens = input_tokens + 5 WHERE id = ?`, id)
			if stamped, _, _ := listStamp(t, st); stamped != made {
				t.Errorf("non-listed updates altered revision from %d to %d", made, stamped)
			}
			if _, err := st.SetTitle(ctx, id, "Renamed", sessions.TitleUser); err != nil {
				t.Fatal(err)
			}
			titled, _, _ := listStamp(t, st)
			if titled <= made {
				t.Errorf("title change did not advance revision (%d <= %d)", titled, made)
			}
			write(`CREATE TABLE hk3_scratch (a)`)
			if again, moved, kept := listStamp(t, st); !kept || again != titled || moved == cookie {
				t.Errorf("after DDL: rev=%d (want %d) cookie=%d (want != %d) kept=%v", again, titled, moved, cookie, kept)
			}
			write(`DROP TRIGGER ` + listUpdate)
			if revision, cookie, kept := listStamp(t, st); kept || revision != 0 || cookie != 0 {
				t.Errorf("without update trigger: rev=%d cookie=%d kept=%v, want 0, 0, false", revision, cookie, kept)
			}
			write(housekeepingSchema())
			if back, _, kept := listStamp(t, st); !kept || back != titled {
				t.Errorf("after restoring triggers: rev=%d kept=%v, want %d, true", back, kept, titled)
			}
			write(`DROP TABLE state_meta`)
			if revision, cookie, kept := listStamp(t, st); kept || revision != 0 || cookie != 0 {
				t.Errorf("without state_meta: rev=%d cookie=%d kept=%v, want 0, 0, false", revision, cookie, kept)
			}
		})
	}
}

// TestListReadsGiveUpAfterTheirWait checks bounded lock waits and busy_timeout restoration on pooled reader connections (upstream
// busy_timeout_s for session_projection_revision and session_projection_digest).
func TestListReadsGiveUpAfterTheirWait(t *testing.T) {
	t.Parallel()
	st := rollbackStore(t)
	ctx := t.Context()
	madeSession(t, st)
	// Warm the reader pool before acquiring the external exclusive lock.
	if _, _, kept := listStamp(t, st); !kept {
		t.Fatal("expected list revision to be tracked")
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
		t.Errorf("ListRevision under lock = kept=%v err=%v, want ErrContention", kept, revisionErr)
	}
	if !errors.Is(digestErr, fault.ErrContention) || fields != nil || digest != nil {
		t.Errorf("ListDigest under lock = %v, %x, %v, want ErrContention", fields, digest, digestErr)
	}
	if waited >= connBusy {
		t.Errorf("two list probes with %s budget waited %s", listProbe, waited)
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
			t.Errorf("reader busy_timeout = %d ms, want %d ms", busy, connBusy.Milliseconds())
		}
	}
	// Return readers to the pool before issuing subsequent reads.
	for _, conn := range conns {
		conn.Close()
	}
	conns = nil
	if _, _, kept := listStamp(t, st); !kept {
		t.Error("ListRevision did not recover after lock release")
	}
	if fields, digest := listDigestOf(t, st); !slices.Equal(fields, listFields) || len(digest) != 16 {
		t.Errorf("post-lock digest: fields=%v len=%d", fields, len(digest))
	}
}

// TestListDigestFollowsTheListedColumnsOnly verifies ListDigest hashes every listFields column deterministically by session ID and
// ignores non-listed columns or row insertion order (upstream session_projection_digest,
// test_session_projection_digest_tracks_the_listed_columns_only, test_session_projection_digest_matches_legacy_probe).
func TestListDigestFollowsTheListedColumnsOnly(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	write := storeExec(t, st)
	id := madeSession(t, st)
	fields, first := listDigestOf(t, st)
	if !slices.Equal(fields, listFields) || len(first) != 16 {
		t.Fatalf("ListDigest = fields=%v len=%d, want %v len 16", fields, len(first), listFields)
	}
	if err := st.Touch(ctx, id, time.Time{}, "reading a file", "agent"); err != nil {
		t.Fatal(err)
	}
	if _, stamped, err := st.ListDigest(ctx, time.Second); err != nil || !bytes.Equal(stamped, first) {
		t.Errorf("Touch altered digest from %x to %x (%v)", first, stamped, err)
	}
	if _, err := st.SetTitle(ctx, id, "Renamed", sessions.TitleUser); err != nil {
		t.Fatal(err)
	}
	_, titled := listDigestOf(t, st)
	if bytes.Equal(titled, first) {
		t.Error("title update did not change digest")
	}
	omitListRevision(write)
	if _, _, kept := listStamp(t, st); kept {
		t.Error("expected kept=false after dropping list revision triggers")
	}
	if _, omitted := listDigestOf(t, st); !bytes.Equal(omitted, titled) {
		t.Errorf("dropping triggers altered digest from %x to %x", titled, omitted)
	}
	// Seed referenced prompt and parent rows for column-by-column mutation checks.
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
			t.Errorf("updating listed column %s did not change digest", field)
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
			t.Errorf("updating non-listed column %s changed digest", column)
			digest = next
		}
	}
	// Re-insert pair in reverse order to confirm digest independence from rowid order.
	write(`INSERT INTO sessions (id, profile, source, started_at) VALUES ('o-b', 'default', 'cli', 2)`)
	write(`INSERT INTO sessions (id, profile, source, started_at) VALUES ('o-a', 'default', 'cli', 2)`)
	_, written := listDigestOf(t, st)
	write(`DELETE FROM sessions WHERE id IN ('o-a', 'o-b')`)
	write(`INSERT INTO sessions (id, profile, source, started_at) VALUES ('o-a', 'default', 'cli', 2)`)
	write(`INSERT INTO sessions (id, profile, source, started_at) VALUES ('o-b', 'default', 'cli', 2)`)
	if _, rewritten := listDigestOf(t, st); !bytes.Equal(rewritten, written) {
		t.Errorf("insertion order altered digest from %x to %x", written, rewritten)
	}
	write(`ALTER TABLE sessions DROP COLUMN last_read_at`)
	want := slices.DeleteFunc(slices.Clone(listFields), func(field string) bool { return field == "last_read_at" })
	if fields, dropped := listDigestOf(t, st); !slices.Equal(fields, want) || len(dropped) != 16 || bytes.Equal(dropped, written) {
		t.Errorf("after dropping last_read_at: fields=%v digest=%x, want %v and changed digest", fields, dropped, want)
	}
	write(`DROP TABLE sessions`)
	if fields, digest, err := st.ListDigest(ctx, listProbe); err != nil || fields != nil || digest != nil {
		t.Errorf("without sessions table ListDigest = %v, %x, %v, want nil, nil, nil", fields, digest, err)
	}
	if _, _, kept := listStamp(t, st); kept {
		t.Error("expected kept=false without sessions table")
	}
}

// TestListStampMovesWhenARestoreTiesTheRevision verifies schema cookie and digest invalidation when a backup restores an identical revision
// or omits triggers (upstream test_in_place_restore_invalidates_the_session_list).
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
				t.Fatalf("live store ListRevision = %d, kept=%v, want non-zero, true", revision, kept)
			}
			_, digest := listDigestOf(t, st)
			snapshot := filepath.Join(t.TempDir(), "snapshot.db")
			if copied, err := st.Admin().BackupTo(ctx, snapshot, 0); err != nil || !copied {
				t.Fatalf("BackupTo = %v, %v", copied, err)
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
				t.Fatalf("RestoreFrom = %v, %v", restored, err)
			}
			if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE title = 'Restored'`); n != 1 {
				t.Fatalf("restored session count = %d, want 1", n)
			}
			after, moved, kept := listStamp(t, st)
			if !kept || after != want || moved == cookie {
				t.Errorf("post-restore ListRevision = rev=%d cookie=%d kept=%v, want rev=%d cookie!=%d kept=true",
					after, moved, kept, want, cookie)
			}
			if _, restored := listDigestOf(t, st); bytes.Equal(restored, digest) {
				t.Error("restored rows did not change digest")
			}
		})
	}
}
