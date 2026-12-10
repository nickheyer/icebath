package sessions

import (
	"database/sql"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// rescuedDB initializes a temporary database with foreign keys disabled (matching raw rescue output), runs stmts, and returns its path.
func rescuedDB(t *testing.T, statements ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rescued.db")
	db := declaredDB(t, "file:"+path+"?_pragma=foreign_keys(0)")
	exec := execer(t, db)
	for _, statement := range statements {
		exec(statement)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// finalized runs finalize on path and fails the test on error.
func finalized(t *testing.T, path string, partial bool) map[string]int64 {
	t.Helper()
	counts, _ := finalizedKeeping(t, path, partial)
	return counts
}

// finalizedKeeping runs finalize with an orphan archive keeper and fails the test on error.
func finalizedKeeping(t *testing.T, path string, partial bool) (map[string]int64, *keeper) {
	t.Helper()
	keep := newKeeper(t.TempDir(), "rescued.db")
	t.Cleanup(keep.discard)
	counts, err := finalize(t.Context(), path, partial, keep)
	if err != nil {
		t.Fatal(err)
	}
	return counts, keep
}

// countsAre asserts expected counter entries in counts.
func countsAre(t *testing.T, counts, want map[string]int64) {
	t.Helper()
	for key, n := range want {
		if got, there := counts[key]; !there || got != n {
			t.Errorf("finalize reported %s = %d (present=%v), want %d", key, got, there, n)
		}
	}
}

// countOf queries a single scalar integer from db.
func countOf(t *testing.T, db *sql.DB, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := db.QueryRowContext(t.Context(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// Partial rescue synthesizes stand-in sessions for orphaned messages ordered by earliest timestamp and preserves parent references and inferred profiles.
func TestFinalizeKeepsTheMessagesOfLostSessions(t *testing.T) {
	t.Parallel()
	path := rescuedDB(t,
		`INSERT INTO sessions (id, profile, source, started_at, title, title_source) VALUES
			('kept', 'work', 'cli', 100, '[recovered 1] session metadata was unreadable', 'user'), ('also-kept', 'work', 'cli', 101, NULL, NULL)`,
		`INSERT INTO sessions (id, profile, source, started_at, parent_session_id) VALUES ('child', 'home', 'cli', 300, 'lost-a')`,
		`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('kept', 'user', 'hello', 100, 'k1'),
			('lost-a', 'user', 'first', 200, 'a1'), ('lost-a', 'assistant', 'second', 201, 'a2'), ('lost-a', 'user', 'third', 202, 'a3'),
			('lost-b', 'user', 'only', 150, 'b1'), ('lost-b', 'assistant', 'reply', 151, 'b2')`,
	)
	counts := finalized(t, path, true)
	countsAre(t, counts, map[string]int64{"sessions_reconstructed": 2, "messages_retained": 5, "messages_removed": 0,
		"sessions_parent_cleared": 0, "total_removed_or_relinked": 0})
	db := openDB(t, "file:"+path)
	ctx := t.Context()
	type standIn struct {
		profile, title string
		messages       int64
		started        float64
	}
	// Earliest messages receive the first available stand-in number; profile comes from child links first, otherwise majority profile.
	for id, want := range map[string]standIn{
		"lost-a": {"home", "[recovered 3] session metadata was unreadable", 3, 200},
		"lost-b": {"work", "[recovered 2] session metadata was unreadable", 2, 150},
	} {
		var got standIn
		var source, conversation string
		if err := db.QueryRowContext(ctx, `SELECT profile, source, title, message_count, started_at, conversation_id FROM sessions WHERE id = ?`,
			id).Scan(&got.profile, &source, &got.title, &got.messages, &got.started, &conversation); err != nil {
			t.Fatalf("stand-in %s: %v", id, err)
		}
		if got != want || source != recoveredSource || conversation != id {
			t.Errorf("stand-in %s = %+v source=%s conversation=%s, want %+v source=%s conversation=%s", id, got, source,
				conversation, want, recoveredSource, id)
		}
	}
	if n := countOf(t, db, `SELECT COUNT(*) FROM messages`); n != 6 {
		t.Errorf("rescued messages count = %d, want 6", n)
	}
	if n := countOf(t, db, `SELECT COUNT(*) FROM pragma_foreign_key_check`); n != 0 {
		t.Errorf("foreign key check violations = %d", n)
	}
	if n := countOf(t, db, `SELECT COUNT(*) FROM sessions WHERE id = 'child' AND parent_session_id = 'lost-a'`); n != 1 {
		t.Error("lost session child did not retain parent link to stand-in")
	}
}

// Partial rescue clears nullable dangling links, archives and deletes cascaded orphans, prunes unused prompts, and preserves valid rows.
func TestFinalizeClearsAndRemovesOnlyWhatNamesALostRow(t *testing.T) {
	t.Parallel()
	path := rescuedDB(t,
		`INSERT INTO system_prompts (hash, prompt) VALUES ('p-kept', 'a prompt'), ('t-kept', '[]'), ('p-unused', 'a prompt no session uses')`,
		`INSERT INTO sessions (id, profile, source, started_at, system_prompt_hash, tools_hash, parent_session_id) VALUES
			('s1', 'work', 'cli', 10, 'p-kept', 't-kept', 'gone'), ('s2', 'work', 'cli', 11, 'p-lost', 't-lost', NULL)`,
		`INSERT INTO messages (id, session_id, role, content, timestamp, message_uid) VALUES (1, 's1', 'user', 'hello', 10, 'u1')`,
		`INSERT INTO message_reactions (message_id, session_id, author, emoji, at) VALUES (1, 's1', 'me', 'x', 10), (99, 's1', 'me', 'y', 11)`,
		`INSERT INTO session_notes (session_id, text, created_at) VALUES ('gone', 'a note', 10)`,
		`INSERT INTO session_model_usage (session_id, model) VALUES ('gone', 'model-a')`,
		`INSERT INTO compression_locks (session_id, holder, acquired_at, expires_at) VALUES ('gone', 'key:run', 10, 20)`,
		`INSERT INTO history_controls (session_id, binding) VALUES ('gone', 'local')`,
		`INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest) VALUES
			('turn:gone:1', 'gone', 'compute', 1, 1, 'terminal', 'digest')`,
		`INSERT INTO worker_receipts (execution_id, sequence, payload_digest, result_json) VALUES ('turn:gone:1', 1, 'digest', '{}')`,
	)
	counts, keep := finalizedKeeping(t, path, true)
	countsAre(t, counts, map[string]int64{"session_prompt_refs_cleared": 2, "sessions_parent_cleared": 1, "system_prompts_removed": 1,
		"message_reactions_removed": 1, "session_notes_removed": 1, "session_model_usage_removed": 1, "compression_locks_removed": 1,
		"history_controls_removed": 1, "worker_executions_removed": 1, "worker_receipts_removed": 1, "messages_removed": 0,
		"sessions_reconstructed": 0, "total_removed_or_relinked": 10})
	if !maps.Equal(keep.counts, map[string]int64{"message_reactions": 1, "session_notes": 1, "session_model_usage": 1, "compression_locks": 1,
		"history_controls": 1, "worker_executions": 1, "worker_receipts": 1}) {
		t.Errorf("archived orphan counts = %v, want each deleted row", keep.counts)
	}
	file, err := keep.publish(path)
	if err != nil {
		t.Fatal(err)
	}
	kept := openDB(t, "file:"+file+"?mode=ro")
	for query, want := range map[string]string{
		`SELECT unplaced_reason || '|' || unplaced_table || '|' || text FROM session_notes`:      "referenced sessions row was lost|session_notes|a note",
		`SELECT unplaced_reason || '|' || unplaced_rowid || '|' || emoji FROM message_reactions`: "referenced messages row was lost|2|y",
		`SELECT unplaced_reason || '|' || execution_id || '|' || sequence FROM worker_receipts`:  "referenced worker_executions row was lost|turn:gone:1|1",
		`SELECT unplaced_reason || '|' || holder FROM compression_locks`:                         "referenced sessions row was lost|key:run",
	} {
		if got := firstColumn(t, kept, query); !slices.Equal(got, []string{want}) {
			t.Errorf("%s = %v, want %s", query, got, want)
		}
	}
	db := openDB(t, "file:"+path)
	if n := countOf(t, db, `SELECT COUNT(*) FROM pragma_foreign_key_check`); n != 0 {
		t.Errorf("foreign key check violations = %d", n)
	}
	if prompts := firstColumn(t, db, `SELECT hash FROM system_prompts ORDER BY hash`); !slices.Equal(prompts, []string{"p-kept", "t-kept"}) {
		t.Errorf("remaining prompts = %v, want referenced prompts only", prompts)
	}
	if n := countOf(t, db, `SELECT COUNT(*) FROM sessions WHERE id = 's1' AND parent_session_id IS NULL AND system_prompt_hash = 'p-kept'
		AND tools_hash = 't-kept'`); n != 1 {
		t.Error("session with lost parent failed to clear parent link or dropped prompts")
	}
	if n := countOf(t, db, `SELECT COUNT(*) FROM sessions WHERE id = 's2' AND system_prompt_hash IS NULL AND tools_hash IS NULL`); n != 1 {
		t.Error("session retained references to missing system prompts")
	}
	if n := countOf(t, db, `SELECT COUNT(*) FROM message_reactions WHERE message_id = 1`); n != 1 {
		t.Error("reaction to kept message was unexpectedly deleted")
	}
	if n := countOf(t, db, `SELECT COUNT(*) FROM sessions`); n != 2 {
		t.Errorf("sessions count = %d, want 2 (no stand-in without orphaned messages)", n)
	}
}

// Non-partial finalize preserves foreign key targets untouched while still pruning unused system prompts.
func TestFinalizeOutsideAPartialRescueKeepsEveryLink(t *testing.T) {
	t.Parallel()
	path := rescuedDB(t,
		`INSERT INTO system_prompts (hash, prompt) VALUES ('p-unused', 'a prompt no session uses')`,
		`INSERT INTO sessions (id, profile, source, started_at, parent_session_id) VALUES ('s', 'work', 'cli', 10, 'gone')`,
		`INSERT INTO session_notes (session_id, text, created_at) VALUES ('gone', 'a note', 10)`,
	)
	counts := finalized(t, path, false)
	countsAre(t, counts, map[string]int64{"system_prompts_removed": 1, "total_removed_or_relinked": 0})
	for _, key := range []string{"sessions_reconstructed", "sessions_parent_cleared", "session_notes_removed"} {
		if _, ran := counts[key]; ran {
			t.Errorf("non-partial rescue unexpectedly reported %s", key)
		}
	}
	db := openDB(t, "file:"+path)
	if n := countOf(t, db, `SELECT COUNT(*) FROM sessions WHERE parent_session_id = 'gone'`); n != 1 {
		t.Error("non-partial rescue cleared dangling parent_session_id")
	}
	if n := countOf(t, db, `SELECT COUNT(*) FROM session_notes`); n != 1 {
		t.Error("non-partial rescue deleted orphaned session note")
	}
}

// Corrupted out-of-window timestamps are repaired using adjacent message or session timestamps, while optional session fields clear cleanly.
func TestFinalizeMendsTimesOutsideTheTrustWindow(t *testing.T) {
	t.Parallel()
	path := rescuedDB(t,
		`INSERT INTO sessions (id, profile, source, started_at, ended_at, last_activity_at, compression_failure_cooldown_until) VALUES
			('s', 'work', 'cli', 'garbage', 1e300, -5, 5.4905047707024164e+246), ('t', 'work', 'cli', 50, NULL, NULL, NULL)`,
		`INSERT INTO messages (id, session_id, role, content, timestamp, message_uid) VALUES (1, 's', 'user', 'one', 1000, 'u1'),
			(2, 's', 'user', 'two', 5.4905047707024164e+246, 'u2'), (3, 's', 'user', 'three', 3000, 'u3'), (4, 't', 'user', 'lone', -1, 'u4')`,
	)
	counts := finalized(t, path, false)
	countsAre(t, counts, map[string]int64{"timestamps_repaired": 6})
	db := openDB(t, "file:"+path)
	ctx := t.Context()
	rows, err := db.QueryContext(ctx, `SELECT timestamp FROM messages ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var times []float64
	for rows.Next() {
		var at float64
		if err := rows.Scan(&at); err != nil {
			t.Fatal(err)
		}
		times = append(times, at)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	if !slices.Equal(times, []float64{1000, 1000, 3000, 50}) {
		t.Errorf("message timestamps = %v, want [1000 1000 3000 50]", times)
	}
	var started float64
	var ended, active, cooldown sql.NullFloat64
	if err := db.QueryRowContext(ctx, `SELECT started_at, ended_at, last_activity_at, compression_failure_cooldown_until FROM sessions
		WHERE id = 's'`).Scan(&started, &ended, &active, &cooldown); err != nil {
		t.Fatal(err)
	}
	if started != 1000 || ended.Valid || active.Valid || cooldown.Valid {
		t.Errorf("session timestamps = (%v, %v, %v, %v), want 1000 and three NULLs", started, ended,
			active, cooldown)
	}
	if n := countOf(t, db, `SELECT COUNT(*) FROM sessions WHERE id = 't' AND started_at = 50`); n != 1 {
		t.Error("valid session start timestamp was modified")
	}
}

// Unparseable JSON in model_config and display_metadata is reset while valid JSON values remain intact.
func TestFinalizeResetsJSONThatDoesNotParse(t *testing.T) {
	t.Parallel()
	path := rescuedDB(t,
		`INSERT INTO sessions (id, profile, source, started_at, model_config) VALUES ('bad', 'work', 'cli', 1, '{"model": "model-a", "cw'),
			('good', 'work', 'cli', 2, '{"effort": "high"}')`,
		`INSERT INTO messages (session_id, role, content, timestamp, message_uid, display_metadata) VALUES
			('bad', 'assistant', 'a', 1, 'u1', '{"error_surface": '), ('good', 'assistant', 'b', 2, 'u2', '{"error_surface": "card"}')`,
	)
	counts := finalized(t, path, false)
	countsAre(t, counts, map[string]int64{"model_config_reset": 1, "display_metadata_reset": 1})
	db := openDB(t, "file:"+path)
	if got := firstColumn(t, db, `SELECT model_config FROM sessions ORDER BY id`); !slices.Equal(got, []string{"{}", `{"effort": "high"}`}) {
		t.Errorf("model_config values = %v", got)
	}
	if n := countOf(t, db, `SELECT COUNT(*) FROM messages WHERE session_id = 'bad' AND display_metadata IS NULL`); n != 1 {
		t.Error("invalid display_metadata JSON was preserved")
	}
	if got := firstColumn(t, db, `SELECT display_metadata FROM messages WHERE session_id = 'good'`); !slices.Equal(got,
		[]string{`{"error_surface": "card"}`}) {
		t.Errorf("valid display_metadata = %v", got)
	}
}

// reslot repairs display_slot values pointing to missing rows to reference the earliest surviving row per message_uid.
func TestFinalizeGivesALostFirstCopyItsEarliestKeptCopy(t *testing.T) {
	t.Parallel()
	path := rescuedDB(t,
		`INSERT INTO sessions (id, profile, source, started_at) VALUES ('s', 'work', 'cli', 1), ('other', 'work', 'cli', 1)`,
		`INSERT INTO messages (id, session_id, role, content, timestamp, message_uid, display_slot, active, compacted, model_only) VALUES
			(2, 's', 'user', 'the kept copy', 2, 'u', 1, 0, 1, 0), (3, 's', 'user', 'a later copy', 3, 'u', 1, 1, 0, 1),
			(4, 's', 'user', 'a whole message', 4, 'v', NULL, 1, 0, 0), (5, 's', 'user', 'its copy', 5, 'v', 4, 0, 1, 0),
			(7, 's', 'user', 'a slot of another message', 7, 'x', 4, 1, 0, 0),
			(8, 'other', 'user', 'another session', 8, 'y', NULL, 1, 0, 0), (9, 's', 'user', 'a slot in another session', 9, 'y', 8, 1, 0, 0)`,
	)
	counts := finalized(t, path, false)
	countsAre(t, counts, map[string]int64{"display_slots_reset": 4})
	db := openDB(t, "file:"+path)
	rows, err := db.QueryContext(t.Context(), `SELECT id, display_slot FROM messages ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	got := map[int64]sql.NullInt64{}
	for rows.Next() {
		var id int64
		var slot sql.NullInt64
		if err := rows.Scan(&id, &slot); err != nil {
			t.Fatal(err)
		}
		got[id] = slot
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	want := map[int64]sql.NullInt64{2: {}, 3: {Int64: 2, Valid: true}, 4: {}, 5: {Int64: 4, Valid: true}, 7: {}, 8: {}, 9: {}}
	for id, slot := range want {
		if got[id] != slot {
			t.Errorf("row %d slot = %v, want %v", id, got[id], slot)
		}
	}
	if len(got) != len(want) {
		t.Errorf("rescued rows = %v", got)
	}
}

// finalize removes transient index/file markers, rebuilds FTS indexes and counts, clears runtime owners, repairs broken conversation IDs, and resets the change feed.
func TestFinalizeRemakesWhatBelongsToTheFile(t *testing.T) {
	t.Parallel()
	path := rescuedDB(t,
		`INSERT INTO state_meta (key, value) VALUES ('fts_rebuild_high_water', '999'), ('fts_rebuild_progress', '0'), ('fts_stale', '1'),
			('db_file_generation', 'the damaged file'), ('goal:s', '{}')`,
		`INSERT INTO sessions (id, profile, source, started_at, owner, owner_since, conversation_id) VALUES
			('s', 'work', 'cli', 1, 'a process key', 1, 'gone')`,
		`INSERT INTO messages (session_id, role, content, timestamp, message_uid, tool_calls, active) VALUES
			('s', 'user', 'a needle in the rescue', 1, 'u1', NULL, 1), ('s', 'assistant', 'calling', 2, 'u2', '[{"id": "c1"}, {"id": "c2"}]', 1),
			('s', 'user', 'rewound', 3, 'u3', NULL, 0)`,
		`UPDATE sessions SET message_count = 7, tool_call_count = 9, stored_messages = 40 WHERE id = 's'`,
	)
	before := openDB(t, "file:"+path)
	// Existing FTS backfill markers prevented trigger indexing prior to rescue.
	if n := countOf(t, before, `SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH 'needle'`); n != 0 {
		t.Fatalf("pre-rescue FTS matched message %d times, want 0", n)
	}
	if err := before.Close(); err != nil {
		t.Fatal(err)
	}
	counts := finalized(t, path, false)
	countsAre(t, counts, map[string]int64{"owners_cleared": 1, "conversations_mended": 1})
	db := openDB(t, "file:"+path)
	keys := firstColumn(t, db, `SELECT key FROM state_meta ORDER BY key`)
	if !slices.Contains(keys, "goal:s") {
		t.Errorf("session state key dropped alongside markers: %v", keys)
	}
	for _, key := range keys {
		if strings.HasPrefix(key, "fts_") || key == "db_file_generation" {
			t.Errorf("transient marker %s remained", key)
		}
	}
	if n := countOf(t, db, `SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH 'needle'`); n != 1 {
		t.Errorf("rebuilt FTS matched %d times, want 1", n)
	}
	if n := countOf(t, db, `SELECT COUNT(*) FROM sessions WHERE id = 's' AND owner = '' AND owner_since IS NULL AND conversation_id = 's'
		AND message_count = 2 AND tool_call_count = 2 AND stored_messages = 3`); n != 1 {
		t.Error("session retained runtime owner, dangling conversation_id, or stale counts")
	}
	if n := countOf(t, db, `SELECT COUNT(*) FROM changes`) + countOf(t, db, `SELECT COUNT(*) FROM sqlite_sequence WHERE name = 'changes'`); n != 0 {
		t.Error("pre-rescue change feed rows remained in rescued database")
	}
}
