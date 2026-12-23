package sessions

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// rescueStore returns a test store with an isolated database directory.
func rescueStore(t *testing.T) *store {
	t.Helper()
	st, _ := openTestStore(t, t.TempDir())
	return st
}

// realFolder returns dir with symlinks resolved, matching how recovery resolves file paths.
func realFolder(t *testing.T, dir string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return real
}

// refusedAs fails the test unless err matches both kind and sessions.ErrRecovery.
func refusedAs(t *testing.T, err error, kind *sessions.RecoveryKind, what string) {
	t.Helper()
	if !errors.Is(err, kind) || !errors.Is(err, sessions.ErrRecovery) {
		t.Fatalf("%s gave %v, want refusal kind %q", what, err, kind.Error())
	}
}

func TestRescuePathsRefuseEveryUnsafePath(t *testing.T) {
	t.Parallel()
	source := salvageSource(t, 3)
	dir := t.TempDir()
	taken := filepath.Join(dir, "taken.db")
	if err := os.WriteFile(taken, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "journaled.db-wal"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ what, source, output, work string }{
		{"missing source", filepath.Join(dir, "missing.db"), filepath.Join(dir, "out.db"), ""},
		{"directory as source", dir, filepath.Join(dir, "out.db"), ""},
		{"source as output", source, source, ""},
		{"source sidecar as output", source, source + "-wal", ""},
		{"existing output", source, taken, ""},
		{"output with existing sidecar", source, filepath.Join(dir, "journaled.db"), ""},
		{"output in missing directory", source, filepath.Join(dir, "no", "out.db"), ""},
		{"directory as output", source, dir + string(filepath.Separator), ""},
		{"missing work directory", source, filepath.Join(dir, "out.db"), filepath.Join(dir, "nowhere")},
		{"file as work directory", source, filepath.Join(dir, "out.db"), taken},
	} {
		_, _, _, err := rescuePaths(c.source, c.output, c.work)
		refusedAs(t, err, sessions.ErrRecoverySafety, c.what)
	}
	resolved, output, root, err := rescuePaths(source, filepath.Join(dir, "out.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(realFolder(t, filepath.Dir(source)), "source.db"); resolved != want {
		t.Fatalf("resolved source = %s, want %s", resolved, want)
	}
	if output != filepath.Join(realFolder(t, dir), "out.db") || root != realFolder(t, dir) {
		t.Fatalf("got output = %s, work = %s", output, root)
	}
	if _, _, root, err := rescuePaths(source, "", ""); err != nil || root != realFolder(t, filepath.Dir(source)) {
		t.Fatalf("inspect work dir = %s (%v), want source dir", root, err)
	}
}

func TestRescueSpaceCountsTheCopyTheOutputAndTheSpare(t *testing.T) {
	t.Parallel()
	source := salvageSource(t, 3)
	info, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(source)
	report, err := rescueSpace(source, dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	if report["source_bundle_bytes"] != info.Size() || report["estimated_output_bytes"] != info.Size() || report["headroom_bytes"] != int64(256<<20) ||
		report["shared_filesystem"] != true || report["work_dir_required_bytes"] != 2*info.Size()+256<<20 {
		t.Fatalf("unexpected space report: %v", report)
	}
	inspection, err := rescueSpace(source, dir, "")
	if err != nil || inspection["estimated_output_bytes"] != int64(0) || inspection["shared_filesystem"] != true {
		t.Fatalf("unexpected inspection space report: %v (%v)", inspection, err)
	}
	if !rescueSameDisk(dir, t.TempDir()) {
		t.Fatal("temp directories resolved as different filesystems")
	}
}

func TestRescueRefusesARequestThatAsksForTwoThings(t *testing.T) {
	t.Parallel()
	st := rescueStore(t)
	source := salvageSource(t, 3)
	output := filepath.Join(t.TempDir(), "out.db")
	for _, c := range []struct {
		what     string
		output   string
		recovery sessions.Recovery
	}{
		{"inspect with output", output, sessions.Recovery{Inspect: true}},
		{"inspect with Partial", "", sessions.Recovery{Inspect: true, Partial: true}},
		{"recover without output", "", sessions.Recovery{}},
		{"recover with negative chunk", output, sessions.Recovery{Chunk: -1}},
	} {
		_, _, err := st.rescueTranscripts(t.Context(), source, c.output, c.recovery)
		refusedAs(t, err, sessions.ErrRecoverySafety, c.what)
	}
	if fsx.Lexists(output) {
		t.Fatal("refused recovery wrote output file")
	}
}

func TestRescueInspectsWithoutWritingAnything(t *testing.T) {
	t.Parallel()
	st := rescueStore(t)
	source := salvageSource(t, 12)
	doc, _, err := st.rescueTranscripts(t.Context(), source, "", sessions.Recovery{Inspect: true})
	if err != nil {
		t.Fatal(err)
	}
	if doc["operation"] != "inspect" || doc["recoverable"] != true || doc["source_unchanged"] != true {
		t.Fatalf("unexpected inspection report: %v", doc)
	}
	tables := doc["tables"].(map[string]tableReport)
	for _, table := range inventory() {
		if !tables[table].Available || tables[table].Rows == nil {
			t.Errorf("failed to inspect %s: %+v", table, tables[table])
		}
	}
	if *tables["messages"].Rows != 12 || *tables["sessions"].Rows != 1 {
		t.Fatalf("inspected %d messages and %d sessions", *tables["messages"].Rows, *tables["sessions"].Rows)
	}
	entries, err := os.ReadDir(filepath.Dir(source))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "source.db" {
		t.Fatalf("inspection left extra files beside source: %v", entries)
	}
}

func TestRescueCopiesAHealthyDatabaseAndPutsItInPlace(t *testing.T) {
	t.Parallel()
	st := rescueStore(t)
	source := salvageSource(t, 30)
	dir := t.TempDir()
	output := filepath.Join(dir, "rescued.db")
	var lines []string
	doc, outcome, err := st.rescueTranscripts(t.Context(), source, output, sessions.Recovery{Chunk: 4,
		Progress: func(line string, _ sessions.Tone) { lines = append(lines, line) }})
	if err != nil {
		t.Fatal(err)
	}
	placed := filepath.Join(realFolder(t, dir), "rescued.db")
	if outcome.Output != placed || outcome.Requested != "" || !outcome.Complete || !outcome.Verified || outcome.Messages != 30 || outcome.Sessions != 1 {
		t.Fatalf("unexpected recovery outcome: %+v", outcome)
	}
	if doc["operation"] != "recover" || doc["output"] != placed || doc["complete"] != true || doc["partial"] != false || doc["installed"] != false ||
		doc["source_unchanged"] != true {
		t.Fatalf("unexpected recovery report: %v", doc)
	}
	copies := doc["copy"].(map[string]*copyReport)
	for _, table := range canonical {
		if copies[table] == nil || copies[table].Status != "complete" || copies[table].Mode != straightCopy {
			t.Errorf("%s copied as %+v", table, copies[table])
		}
	}
	state := doc["runtime_state"].(map[string]any)
	excluded := state["excluded_tables"].(map[string]tableReport)
	if len(excluded) != len(runtimeTables) || !excluded["changes"].Available || state["policy"] != rescuePolicy {
		t.Fatalf("unexpected runtime_state: %v", state)
	}
	for _, table := range runtimeTables {
		if !excluded[table].Available || excluded[table].Rows == nil {
			t.Fatalf("runtime_state excluded table %s = %+v", table, excluded[table])
		}
	}
	if left, err := filepath.Glob(filepath.Join(dir, "*.rescue-*")); err != nil || len(left) > 0 {
		t.Fatalf("recovery left staging files beside output: %v (%v)", left, err)
	}
	if got := messageIDs(t, openDB(t, "file:"+placed+"?mode=ro")); !slices.Equal(got, between(1, 30)) {
		t.Fatalf("output database contains messages %v", got)
	}
	if !slices.Contains(lines, "Recovering sessions and messages into a new database...") || !slices.Contains(lines, "  messages: 30 of 30 rows") {
		t.Fatalf("unexpected progress lines: %v", lines)
	}
	if verdict, tone := rescueVerdict(outcome); tone != sessions.ToneGood || !strings.HasPrefix(verdict, "Recovered sessions to "+placed) {
		t.Fatalf("unexpected verdict: %q", verdict)
	}
}

func TestRescueOfAnUnreadableTableNeedsPartial(t *testing.T) {
	t.Parallel()
	st := rescueStore(t)
	source := salvageSource(t, 20)
	db := openDB(t, "file:"+source)
	for _, index := range firstColumn(t, db, `SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = 'messages' AND sql IS NOT NULL`) {
		execer(t, db)(`DROP INDEX "` + index + `"`)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	smashRoot(t, source, "messages")
	output := filepath.Join(t.TempDir(), "rescued.db")
	_, _, err := st.rescueTranscripts(t.Context(), source, output, sessions.Recovery{})
	refusedAs(t, err, sessions.ErrRecoverySource, "recovering source with unreadable messages")
	if fsx.Lexists(output) {
		t.Fatal("refused recovery wrote output file")
	}
	doc, outcome, err := st.rescueTranscripts(t.Context(), source, output, sessions.Recovery{Partial: true})
	if err != nil {
		t.Fatal(err)
	}
	copies := doc["copy"].(map[string]*copyReport)
	if copies["messages"].Status != "failed" || copies["messages"].Mode != rangeSalvage || copies["sessions"].Status != "complete" {
		t.Fatalf("unexpected copy reports: messages=%+v sessions=%+v", copies["messages"], copies["sessions"])
	}
	if doc["complete"] != false || doc["partial"] != true || outcome.Complete || !outcome.AllowPartial || !fsx.IsFile(outcome.Output) {
		t.Fatalf("unexpected partial recovery result: doc=%v outcome=%+v", doc, outcome)
	}
}

func TestRescueOfTheStoresOwnFileClosesItsConnectionsFirst(t *testing.T) {
	t.Parallel()
	st := rescueStore(t)
	ctx := t.Context()
	first, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "cli", Surface: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	file, err := st.file()
	if err != nil {
		t.Fatal(err)
	}
	if !st.servedFile(file) || st.servedFile(salvageSource(t, 1)) {
		t.Fatal("servedFile did not distinguish store's own file from another file")
	}
	opened := st.Database()
	output := filepath.Join(t.TempDir(), "rescued.db")
	_, outcome, err := st.rescueTranscripts(ctx, file, output, sessions.Recovery{})
	if err != nil {
		t.Fatal(err)
	}
	if st.Database() == opened {
		t.Fatal("store retained open connections during snapshot copy")
	}
	if !outcome.Unchanged {
		t.Fatal("store database changed during snapshot copy")
	}
	if got := firstColumn(t, openDB(t, "file:"+outcome.Output+"?mode=ro"), `SELECT id FROM sessions`); !slices.Equal(got, []string{first.GetId()}) {
		t.Fatalf("output database contains sessions %v, want %s", got, first.GetId())
	}
	if _, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "cli", Surface: "cli"}); err != nil {
		t.Fatalf("store failed to reopen database after recovery: %v", err)
	}
}

func TestRescueKeepsMessagesWhoseSessionsCantBeRead(t *testing.T) {
	t.Parallel()
	st := rescueStore(t)
	source := salvageSource(t, 10)
	smashRoot(t, source, "sessions")
	output := filepath.Join(t.TempDir(), "rescued.db")
	doc, outcome, err := st.rescueTranscripts(t.Context(), source, output, sessions.Recovery{Partial: true})
	if err != nil {
		t.Fatal(err)
	}
	copies := doc["copy"].(map[string]*copyReport)
	if copies["sessions"].Status != "failed" || copies["messages"].Status != "complete" || copies["messages"].CopiedRows != 10 {
		t.Fatalf("unexpected copy reports: sessions=%+v messages=%+v", copies["sessions"], copies["messages"])
	}
	cleanup := doc["orphan_cleanup"].(map[string]int64)
	if cleanup["sessions_reconstructed"] != 1 || cleanup["messages_retained"] != 10 {
		t.Fatalf("unexpected orphan_cleanup: %v", cleanup)
	}
	if !outcome.Verified || outcome.Complete || doc["partial"] != true || outcome.Sessions != 1 || outcome.Messages != 10 {
		t.Fatalf("unexpected recovery result: outcome=%+v doc=%v", outcome, doc)
	}
	if got := messageIDs(t, openDB(t, "file:"+outcome.Output+"?mode=ro")); !slices.Equal(got, between(1, 10)) {
		t.Fatalf("output database contains messages %v", got)
	}
}

func TestRescuePublishNeverReplacesAFile(t *testing.T) {
	t.Parallel()
	st := rescueStore(t)
	dir := t.TempDir()
	stage := func(name, text string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	staged := stage("new.db.rescue-1", "rescued")
	if why, err := st.rescuePublish(staged, filepath.Join(dir, "new.db")); err != nil || why != "" || read(filepath.Join(dir, "new.db")) != "rescued" {
		t.Fatalf("publishing to free output returned %q (%v)", why, err)
	}
	staged = stage("taken.db.rescue-1", "rescued")
	taken := stage("taken.db", "theirs")
	if why, err := st.rescuePublish(staged, taken); err != nil || !strings.Contains(why, "appeared during recovery") || read(taken) != "theirs" ||
		read(staged) != "rescued" {
		t.Fatalf("publishing over existing output returned %q (%v)", why, err)
	}
	staged = stage("logged.db.rescue-1", "rescued")
	stage("logged.db-wal", "log")
	if why, err := st.rescuePublish(staged, filepath.Join(dir, "logged.db")); err != nil || why == "" || fsx.Lexists(filepath.Join(dir, "logged.db")) {
		t.Fatalf("publishing over output with sidecar returned %q (%v)", why, err)
	}
	staged = stage("journaled.db.rescue-1", "rescued")
	stage("journaled.db.rescue-1-journal", "journal")
	if _, err := st.rescuePublish(staged, filepath.Join(dir, "journaled.db")); err == nil || fsx.Lexists(filepath.Join(dir, "journaled.db")) {
		t.Fatalf("staged database with sidecar journal should not be published (%v)", err)
	}
	file, err := st.file()
	if err != nil {
		t.Fatal(err)
	}
	if !st.canonicalOutput(file) || st.canonicalOutput(filepath.Join(dir, filepath.Base(file))) {
		t.Fatal("canonicalOutput did not distinguish configured database path from another file with the same basename")
	}
	staged = filepath.Join(filepath.Dir(file), "settings.db.rescue-1")
	if err := os.WriteFile(staged, []byte("rescued"), 0o600); err != nil {
		t.Fatal(err)
	}
	existed := fsx.Lexists(file)
	why, err := st.rescuePublish(staged, file)
	switch {
	case err != nil:
		t.Fatal(err)
	case existed && why == "":
		t.Fatal("recovery overwrote configured database file")
	case !existed && (why != "" || read(file) != "rescued"):
		t.Fatalf("failed to publish missing configured database file: %q", why)
	}
}

func TestRecoverWritesItsReportBesideTheOutputAndNeverOverwritesOne(t *testing.T) {
	t.Parallel()
	st := rescueStore(t)
	source := salvageSource(t, 5)
	dir := t.TempDir()
	output := filepath.Join(dir, "rescued.db")
	var lines []string
	progress := func(line string, _ sessions.Tone) { lines = append(lines, line) }
	if err := st.recover(t.Context(), &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_RECOVER, Path: source, Output: output}, progress); err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(realFolder(t, dir), "rescued.db.recovery.json")
	data, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil || doc["operation"] != "recover" || doc["complete"] != true {
		t.Fatalf("unexpected report %s (%v)", data, err)
	}
	if !slices.Contains(lines, "Report written to "+report+".") {
		t.Fatalf("unexpected progress lines: %v", lines)
	}
	err = st.recover(t.Context(), &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_RECOVER, Path: source, Output: filepath.Join(dir, "again.db"),
		Report: report}, progress)
	refusedAs(t, err, sessions.ErrRecoverySafety, "recovery into existing report path")
	err = st.recover(t.Context(), &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_RECOVER, Path: source, Output: filepath.Join(dir, "again.db"),
		Report: filepath.Join(dir, "again.db")}, progress)
	refusedAs(t, err, sessions.ErrRecoverySafety, "report matching output path")
	if fsx.Lexists(filepath.Join(dir, "again.db")) {
		t.Fatal("refused recovery wrote output file")
	}
}

// When messages has a damaged interior leaf page, row counts still succeed via an index, so non-partial recovery fails verification.
// Partial mode salvages surrounding pages cleanly without exceeding query limits and leaves the work directory empty.
func TestRescueSalvagesAroundADamagedLeafAndChecksOut(t *testing.T) {
	t.Parallel()
	st := rescueStore(t)
	source := salvageSource(t, 400)
	pages := leafRanges(t, source, "messages")
	if len(pages) < 5 {
		t.Fatalf("messages table has %d leaf pages, want at least 5", len(pages))
	}
	hit := pages[len(pages)/2]
	smashPage(t, source, hit.page)
	dir := t.TempDir()
	doc, outcome, err := st.rescueTranscripts(t.Context(), source, filepath.Join(dir, "full.db"), sessions.Recovery{})
	if err != nil {
		t.Fatal(err)
	}
	if messages := doc["copy"].(map[string]*copyReport)["messages"]; outcome.Verified || outcome.Complete || doc["verified"] != false ||
		messages.Status != "partial" || messages.Mode != straightCopy {
		t.Fatalf("non-partial recovery produced outcome=%+v messages=%+v", outcome, messages)
	}
	work := t.TempDir()
	doc, outcome, err = st.rescueTranscripts(t.Context(), source, filepath.Join(dir, "partial.db"), sessions.Recovery{Partial: true, Chunk: 8,
		Work: work})
	if err != nil {
		t.Fatal(err)
	}
	want := slices.Concat(between(1, hit.first-1), between(hit.last+1, 400))
	messages := doc["copy"].(map[string]*copyReport)["messages"]
	if !outcome.Verified || outcome.Complete || doc["partial"] != true || doc["installed"] != false || doc["source_unchanged"] != true ||
		messages.Status != "partial" || messages.Mode != rangeSalvage || len(messages.Skipped) == 0 || messages.QueryLimit ||
		messages.CopiedRows != int64(len(want)) {
		t.Fatalf("partial recovery produced outcome=%+v messages=%+v", outcome, messages)
	}
	checks := doc["verification"].(map[string]any)
	if !reflect.DeepEqual(checks["integrity_check"], []string{"ok"}) || !reflect.DeepEqual(checks["foreign_key_check"], [][]any{}) ||
		checks["table_counts"].(map[string]int64)["sessions"] != 1 {
		t.Fatalf("unexpected verification checks: %v", checks)
	}
	if got := messageIDs(t, openDB(t, "file:"+outcome.Output+"?mode=ro")); !slices.Equal(got, want) {
		t.Fatalf("recovered %d messages, want %d outside damaged page", len(got), len(want))
	}
	if left, err := os.ReadDir(work); err != nil || len(left) > 0 {
		t.Fatalf("recovery left files in work directory: %v (%v)", left, err)
	}
}

// Rows rejected by the destination schema (such as a session missing started_at) are recorded as skipped/rejected
// while partial recovery retains remaining rows and passes verification.
func TestRescueSkipsARowTheNewDatabaseRefuses(t *testing.T) {
	t.Parallel()
	st := rescueStore(t)
	source := scratch(t,
		`CREATE TABLE sessions (id TEXT PRIMARY KEY, profile TEXT NOT NULL, source TEXT NOT NULL, started_at REAL)`,
		`CREATE TABLE messages (id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL, role TEXT NOT NULL, content TEXT,
			timestamp REAL NOT NULL, message_uid TEXT NOT NULL)`,
		`INSERT INTO sessions VALUES ('s1', 'default', 'cli', 1700000000), ('phantom', 'default', 'cli', NULL),
			('s2', 'default', 'cli', 1700000002)`,
		`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('s1', 'user', 'one', 1700000001, 'u1'),
			('s2', 'user', 'two', 1700000003, 'u2')`)
	output := filepath.Join(t.TempDir(), "rescued.db")
	doc, outcome, err := st.rescueTranscripts(t.Context(), source, output, sessions.Recovery{Partial: true, Chunk: 16})
	if err != nil {
		t.Fatal(err)
	}
	rows := doc["copy"].(map[string]*copyReport)["sessions"]
	if rows.Status != "partial" || rows.CopiedRows != 2 || rows.Rejected != 1 || len(rows.Skipped) != 1 || rows.Skipped[0].Low != 2 ||
		rows.Skipped[0].High != 2 || !strings.Contains(rows.Skipped[0].Error, "refused the row") {
		t.Fatalf("unexpected sessions copy report: %+v", rows)
	}
	if !outcome.Verified || outcome.Complete || doc["partial"] != true {
		t.Fatalf("unexpected partial recovery result: outcome=%+v doc=%v", outcome, doc)
	}
	out := openDB(t, "file:"+outcome.Output+"?mode=ro")
	if got := firstColumn(t, out, `SELECT id FROM sessions ORDER BY id`); !slices.Equal(got, []string{"s1", "s2"}) {
		t.Fatalf("output database contains sessions %v", got)
	}
	if got := firstColumn(t, out, `SELECT COUNT(*) FROM messages`); !slices.Equal(got, []string{"2"}) {
		t.Fatalf("output database contains %v messages, want 2", got)
	}
}

// Healthy database recovery preserves delivery_obligations and all message identity/tool-call UID columns.
func TestRescueKeepsOwedRepliesAndMessageIdentity(t *testing.T) {
	t.Parallel()
	st := rescueStore(t)
	source := salvageSource(t, 3)
	db := openDB(t, "file:"+source)
	run := execer(t, db)
	run(`UPDATE messages SET absorbed_message_uids = '["b1"]' WHERE id = 1`)
	run(`UPDATE messages SET role = 'assistant', tool_calls = '[{"id": "call_1"}]', tool_call_uids = '{"call_1": "x1"}' WHERE id = 2`)
	run(`UPDATE messages SET role = 'tool', tool_call_id = 'call_1', tool_call_uid = 'x1' WHERE id = 3`)
	run(`INSERT INTO delivery_obligations (obligation_id, session_key, platform, chat_id, content, state, attempts, created_at, updated_at, owner,
		profile) VALUES ('ob-pending', 'telegram:1:chat-1', 'telegram', 'chat-1', 'owed reply', 'pending', 0, 1720000000, 1720000000,
		'a process key', 'default'), ('ob-delivered', 'telegram:1:chat-1', 'telegram', 'chat-1', 'already sent', 'delivered', 1, 1720000000,
		1720000001, NULL, 'default')`)
	identity := `SELECT id || '|' || message_uid || '|' || COALESCE(absorbed_message_uids, '') || '|' || COALESCE(tool_call_uids, '') || '|' ||
		COALESCE(tool_call_uid, '') FROM messages ORDER BY id`
	owed := `SELECT obligation_id || '|' || state || '|' || content || '|' || attempts || '|' || COALESCE(owner, '') || '|' || profile
		FROM delivery_obligations ORDER BY obligation_id`
	wantIdentity, wantOwed := firstColumn(t, db, identity), firstColumn(t, db, owed)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	doc, outcome, err := st.rescueTranscripts(t.Context(), source, filepath.Join(t.TempDir(), "rescued.db"), sessions.Recovery{})
	if err != nil {
		t.Fatal(err)
	}
	if c := doc["copy"].(map[string]*copyReport)["delivery_obligations"]; !outcome.Complete || !outcome.Verified || c.Status != "complete" ||
		c.CopiedRows != 2 || doc["verification"].(map[string]any)["table_counts"].(map[string]int64)["delivery_obligations"] != 2 {
		t.Fatalf("unexpected delivery_obligations result: outcome=%+v copy=%+v", outcome, c)
	}
	out := openDB(t, "file:"+outcome.Output+"?mode=ro")
	if got := firstColumn(t, out, identity); !slices.Equal(got, wantIdentity) {
		t.Errorf("messages identity mismatch: got %v, want %v", got, wantIdentity)
	}
	if got := firstColumn(t, out, owed); !slices.Equal(got, wantOwed) {
		t.Errorf("delivery_obligations mismatch: got %v, want %v", got, wantOwed)
	}
}

// An empty file misses sessions and messages tables and is refused before writing any output.
func TestRescueRefusesASourceWithoutItsTables(t *testing.T) {
	t.Parallel()
	st := rescueStore(t)
	source := filepath.Join(t.TempDir(), "empty.db")
	if err := os.WriteFile(source, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "rescued.db")
	work := t.TempDir()
	_, _, err := st.rescueTranscripts(t.Context(), source, output, sessions.Recovery{Work: work})
	refusedAs(t, err, sessions.ErrRecoverySource, "recovery of empty file")
	if !strings.HasPrefix(err.Error(), "Cannot read sessions and messages tables: required table sessions is not completely readable") {
		t.Fatalf("unexpected error message: %q", err)
	}
	if fsx.Lexists(output) {
		t.Fatal("refused recovery wrote output file")
	}
	if left, err := os.ReadDir(work); err != nil || len(left) > 0 {
		t.Fatalf("refused recovery left files in work directory: %v (%v)", left, err)
	}
}

// An unreadable schema inspects as non-recoverable, and without the sqlite3 CLI available, partial recovery
// refuses while naming the unreadable tables and required CLI command, and writes no output.
func TestRescueFromRawPagesNeedsTheShell(t *testing.T) {
	st := rescueStore(t)
	source := salvageSource(t, 5)
	smashPage(t, source, 1)
	doc, _, err := st.rescueTranscripts(t.Context(), source, "", sessions.Recovery{Inspect: true})
	if err != nil || doc["recoverable"] != false {
		t.Fatalf("unexpected inspect result for unreadable schema: %v (%v)", doc, err)
	}
	t.Setenv("PATH", t.TempDir())
	output := filepath.Join(t.TempDir(), "rescued.db")
	_, _, err = st.rescueTranscripts(t.Context(), source, output, sessions.Recovery{Partial: true})
	refusedAs(t, err, sessions.ErrRecoverySource, "raw-page recovery without sqlite3 CLI")
	for _, words := range []string{"Schema for sessions and messages is unreadable", "sqlite3", ".recover"} {
		if !strings.Contains(err.Error(), words) {
			t.Errorf("error %q missing %q", err, words)
		}
	}
	if fsx.Lexists(output) {
		t.Fatal("refused recovery wrote output file")
	}
}

// If the source mutates while recovery runs, verification marks the copy incomplete/unverified and reports the risk.
func TestRescueOfASourceThatChangesIsNotVerified(t *testing.T) {
	t.Parallel()
	st := rescueStore(t)
	source := salvageSource(t, 5)
	changed := false
	progress := func(line string, _ sessions.Tone) {
		// Indented progress lines occur after snapshotting, so modifying source here happens concurrently with recovery.
		if changed || !strings.HasPrefix(line, "  ") {
			return
		}
		changed = true
		if err := os.WriteFile(source+"-journal", []byte("concurrent write"), 0o600); err != nil {
			t.Error(err)
		}
	}
	doc, outcome, err := st.rescueTranscripts(t.Context(), source, filepath.Join(t.TempDir(), "rescued.db"), sessions.Recovery{Progress: progress})
	if err != nil {
		t.Fatal(err)
	}
	checks := doc["verification"].(map[string]any)
	msg := "The damaged database changed while recovery read it, so the new database may be missing concurrent writes."
	if !changed || outcome.Unchanged || outcome.Verified || outcome.Complete || doc["source_unchanged"] != false || doc["verified"] != false ||
		checks["complete"] != false || checks["healthy"] != true || !slices.Contains(linesOf(t, checks, "errors"), msg) {
		t.Fatalf("unexpected result for mutated source: outcome=%+v checks=%v", outcome, checks)
	}
	if _, tone := rescueVerdict(outcome); tone != sessions.ToneBad {
		t.Fatal("expected bad verdict tone for mutated source")
	}
}

// bundleFingerprint tracks size and version for the main database and every journal sidecar file,
// detecting edits and newly created sidecar files.
func TestBundleFingerprintNamesEveryFileOfTheDatabase(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.db")
	for name, text := range map[string]string{path: "main file", path + "-wal": "log"} {
		if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	before, _ := bundleFingerprint(path)
	if keys := slices.Sorted(maps.Keys(before)); !slices.Equal(keys, []string{"main", "main-wal"}) || before["main"].Size != 9 ||
		before["main-wal"].Size != 3 || before["main"].Version == "" || before["main-wal"].Version == "" {
		t.Fatalf("unexpected fingerprint: %+v", before)
	}
	if !unchangedSince(path, before) {
		t.Fatal("unchanged database reported as changed")
	}
	if err := os.WriteFile(path+"-wal", []byte("a longer log"), 0o600); err != nil {
		t.Fatal(err)
	}
	if unchangedSince(path, before) {
		t.Fatal("WAL modification was not detected")
	}
	after, _ := bundleFingerprint(path)
	if err := os.WriteFile(path+"-journal", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if unchangedSince(path, after) {
		t.Fatal("newly created journal file was not detected")
	}
}
