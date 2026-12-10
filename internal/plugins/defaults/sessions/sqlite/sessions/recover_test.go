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

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// rescueStore returns a store whose own database is in a folder of its own, apart from the files a rescue reads and writes
func rescueStore(t *testing.T) *store {
	t.Helper()
	st, _ := openTestStore(t, t.TempDir())
	return st
}

// realFolder returns the folder with its links followed, the form in which a rescue names the files in it
func realFolder(t *testing.T, dir string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return real
}

// refusedAs fails the test unless err is a rescue failure of the kind
func refusedAs(t *testing.T, err error, kind *sessions.RecoveryKind, what string) {
	t.Helper()
	if !errors.Is(err, kind) || !errors.Is(err, sessions.ErrRecovery) {
		t.Fatalf("%s gave %v, want a refusal of the kind %q", what, err, kind.Error())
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
		{"a missing source", filepath.Join(dir, "missing.db"), filepath.Join(dir, "out.db"), ""},
		{"a folder as the source", dir, filepath.Join(dir, "out.db"), ""},
		{"the source as the output", source, source, ""},
		{"a journal file of the source as the output", source, source + "-wal", ""},
		{"an output that exists", source, taken, ""},
		{"an output whose journal file exists", source, filepath.Join(dir, "journaled.db"), ""},
		{"an output in a folder that is not there", source, filepath.Join(dir, "no", "out.db"), ""},
		{"a folder as the output", source, dir + string(filepath.Separator), ""},
		{"a work folder that is not there", source, filepath.Join(dir, "out.db"), filepath.Join(dir, "nowhere")},
		{"a file as the work folder", source, filepath.Join(dir, "out.db"), taken},
	} {
		_, _, _, err := rescuePaths(c.source, c.output, c.work)
		refusedAs(t, err, sessions.ErrRecoverySafety, c.what)
	}
	resolved, output, root, err := rescuePaths(source, filepath.Join(dir, "out.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(realFolder(t, filepath.Dir(source)), "source.db"); resolved != want {
		t.Fatalf("the source is %s, want %s", resolved, want)
	}
	if output != filepath.Join(realFolder(t, dir), "out.db") || root != realFolder(t, dir) {
		t.Fatalf("the output is %s and the work folder %s", output, root)
	}
	if _, _, root, err := rescuePaths(source, "", ""); err != nil || root != realFolder(t, filepath.Dir(source)) {
		t.Fatalf("an inspection works in %s (%v), want the folder of the source", root, err)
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
		t.Fatalf("the report is %v", report)
	}
	inspection, err := rescueSpace(source, dir, "")
	if err != nil || inspection["estimated_output_bytes"] != int64(0) || inspection["shared_filesystem"] != true {
		t.Fatalf("an inspection needs %v (%v)", inspection, err)
	}
	if !rescueSameDisk(dir, t.TempDir()) {
		t.Fatal("two folders of the test folder read as two disks")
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
		{"an inspection with an output", output, sessions.Recovery{Inspect: true}},
		{"an inspection with Partial", "", sessions.Recovery{Inspect: true, Partial: true}},
		{"a rescue without an output", "", sessions.Recovery{}},
		{"a rescue with a negative batch", output, sessions.Recovery{Chunk: -1}},
	} {
		_, _, err := st.rescueTranscripts(t.Context(), source, c.output, c.recovery)
		refusedAs(t, err, sessions.ErrRecoverySafety, c.what)
	}
	if fsx.Lexists(output) {
		t.Fatal("a refused rescue wrote its output")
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
		t.Fatalf("the inspection is %v", doc)
	}
	tables := doc["tables"].(map[string]tableReport)
	for _, table := range inventory {
		if !tables[table].Available || tables[table].Rows == nil {
			t.Errorf("the inspection could not read %s: %+v", table, tables[table])
		}
	}
	if *tables["messages"].Rows != 12 || *tables["sessions"].Rows != 1 {
		t.Fatalf("the inspection counted %d messages and %d sessions", *tables["messages"].Rows, *tables["sessions"].Rows)
	}
	entries, err := os.ReadDir(filepath.Dir(source))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "source.db" {
		t.Fatalf("the inspection left %v beside the source", entries)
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
		t.Fatalf("the rescue made %+v", outcome)
	}
	if doc["operation"] != "recover" || doc["output"] != placed || doc["complete"] != true || doc["partial"] != false || doc["installed"] != false ||
		doc["source_unchanged"] != true {
		t.Fatalf("the report is %v", doc)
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
		t.Fatalf("the runtime state is %v", state)
	}
	for _, table := range runtimeTables {
		if !excluded[table].Available || excluded[table].Rows == nil {
			t.Fatalf("the runtime state reports the table %s as %+v", table, excluded[table])
		}
	}
	if left, err := filepath.Glob(filepath.Join(dir, "*.rescue-*")); err != nil || len(left) > 0 {
		t.Fatalf("the rescue left %v beside its output (%v)", left, err)
	}
	if got := messageIDs(t, openDB(t, "file:"+placed+"?mode=ro")); !slices.Equal(got, between(1, 30)) {
		t.Fatalf("the new database holds the messages %v", got)
	}
	if !slices.Contains(lines, "Rescuing the sessions and messages into a new database...") || !slices.Contains(lines, "  messages: 30 of 30 rows") {
		t.Fatalf("the progress lines are %v", lines)
	}
	if verdict, tone := rescueVerdict(outcome); tone != sessions.ToneGood || !strings.HasPrefix(verdict, "Rescued the sessions into "+placed) {
		t.Fatalf("the verdict is %q", verdict)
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
	refusedAs(t, err, sessions.ErrRecoverySource, "a rescue of a source whose messages can't be read")
	if fsx.Lexists(output) {
		t.Fatal("a refused rescue wrote its output")
	}
	doc, outcome, err := st.rescueTranscripts(t.Context(), source, output, sessions.Recovery{Partial: true})
	if err != nil {
		t.Fatal(err)
	}
	copies := doc["copy"].(map[string]*copyReport)
	if copies["messages"].Status != "failed" || copies["messages"].Mode != rangeSalvage || copies["sessions"].Status != "complete" {
		t.Fatalf("the copies are messages %+v and sessions %+v", copies["messages"], copies["sessions"])
	}
	if doc["complete"] != false || doc["partial"] != true || outcome.Complete || !outcome.AllowPartial || !fsx.IsFile(outcome.Output) {
		t.Fatalf("the report is %v and the outcome %+v", doc, outcome)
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
		t.Fatal("the store does not tell its own file from another")
	}
	opened := st.Database()
	output := filepath.Join(t.TempDir(), "rescued.db")
	_, outcome, err := st.rescueTranscripts(ctx, file, output, sessions.Recovery{})
	if err != nil {
		t.Fatal(err)
	}
	if st.Database() == opened {
		t.Fatal("the store kept its connections to the file open while the rescue copied it")
	}
	if !outcome.Unchanged {
		t.Fatal("the store's file changed while the rescue copied it")
	}
	if got := firstColumn(t, openDB(t, "file:"+outcome.Output+"?mode=ro"), `SELECT id FROM sessions`); !slices.Equal(got, []string{first.GetId()}) {
		t.Fatalf("the new database holds the sessions %v, want %s", got, first.GetId())
	}
	if _, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "cli", Surface: "cli"}); err != nil {
		t.Fatalf("the store did not open its file again after the rescue: %v", err)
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
		t.Fatalf("the copies are sessions %+v and messages %+v", copies["sessions"], copies["messages"])
	}
	cleanup := doc["orphan_cleanup"].(map[string]int64)
	if cleanup["sessions_reconstructed"] != 1 || cleanup["messages_retained"] != 10 {
		t.Fatalf("the cleanup is %v", cleanup)
	}
	if !outcome.Verified || outcome.Complete || doc["partial"] != true || outcome.Sessions != 1 || outcome.Messages != 10 {
		t.Fatalf("the rescue made %+v with the report %v", outcome, doc)
	}
	if got := messageIDs(t, openDB(t, "file:"+outcome.Output+"?mode=ro")); !slices.Equal(got, between(1, 10)) {
		t.Fatalf("the new database holds the messages %v", got)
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
		t.Fatalf("a free output gave %q (%v)", why, err)
	}
	staged = stage("taken.db.rescue-1", "rescued")
	taken := stage("taken.db", "theirs")
	if why, err := st.rescuePublish(staged, taken); err != nil || !strings.Contains(why, "appeared while the rescue ran") || read(taken) != "theirs" ||
		read(staged) != "rescued" {
		t.Fatalf("an output that appeared gave %q (%v)", why, err)
	}
	staged = stage("logged.db.rescue-1", "rescued")
	stage("logged.db-wal", "log")
	if why, err := st.rescuePublish(staged, filepath.Join(dir, "logged.db")); err != nil || why == "" || fsx.Lexists(filepath.Join(dir, "logged.db")) {
		t.Fatalf("an output whose journal file appeared gave %q (%v)", why, err)
	}
	staged = stage("journaled.db.rescue-1", "rescued")
	stage("journaled.db.rescue-1-journal", "journal")
	if _, err := st.rescuePublish(staged, filepath.Join(dir, "journaled.db")); err == nil || fsx.Lexists(filepath.Join(dir, "journaled.db")) {
		t.Fatalf("a new database with a journal file beside it was put in place (%v)", err)
	}
	file, err := st.file()
	if err != nil {
		t.Fatal(err)
	}
	if !st.canonicalOutput(file) || st.canonicalOutput(filepath.Join(dir, filepath.Base(file))) {
		t.Fatal("the database file the settings name is not told apart from another file of its name")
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
		t.Fatal("the rescue replaced the database file the settings name")
	case !existed && (why != "" || read(file) != "rescued"):
		t.Fatalf("the database file the settings name was not put in place: %q", why)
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
		t.Fatalf("the report is %s (%v)", data, err)
	}
	if !slices.Contains(lines, "The report is in "+report+".") {
		t.Fatalf("the progress lines are %v", lines)
	}
	err = st.recover(t.Context(), &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_RECOVER, Path: source, Output: filepath.Join(dir, "again.db"),
		Report: report}, progress)
	refusedAs(t, err, sessions.ErrRecoverySafety, "a rescue into a report that exists")
	err = st.recover(t.Context(), &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_RECOVER, Path: source, Output: filepath.Join(dir, "again.db"),
		Report: filepath.Join(dir, "again.db")}, progress)
	refusedAs(t, err, sessions.ErrRecoverySafety, "a report at the output")
	if fsx.Lexists(filepath.Join(dir, "again.db")) {
		t.Fatal("a refused rescue wrote its output")
	}
}

// A source whose messages table has a damaged middle page still counts its rows through an index, so a rescue without Partial copies
// what it can read and the new database does not check out. With Partial the rows around the page are kept, the first and the last
// message among them, the skipped row ids are reported without reaching the query limit, the new database checks out as incomplete, and
// the work folder is left empty. Upstream: test_cli_allow_partial_salvages_rows_across_a_corrupt_leaf,
// test_recover_of_a_damaged_leaf_reports_the_same_failed_copy, test_partial_recovery_salvages_the_same_rows_around_a_damaged_leaf,
// test_recover_reports_progress_by_chunk_into_a_given_work_dir_as_the_legacy
func TestRescueSalvagesAroundADamagedLeafAndChecksOut(t *testing.T) {
	t.Parallel()
	st := rescueStore(t)
	source := salvageSource(t, 400)
	pages := leafRanges(t, source, "messages")
	if len(pages) < 5 {
		t.Fatalf("the messages table has %d leaf pages, want at least 5", len(pages))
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
		t.Fatalf("a rescue without Partial made %+v and copied the messages as %+v", outcome, messages)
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
		t.Fatalf("the partial rescue made %+v and copied the messages as %+v", outcome, messages)
	}
	checks := doc["verification"].(map[string]any)
	if !reflect.DeepEqual(checks["integrity_check"], []string{"ok"}) || !reflect.DeepEqual(checks["foreign_key_check"], [][]any{}) ||
		checks["table_counts"].(map[string]int64)["sessions"] != 1 {
		t.Fatalf("the checks are %v", checks)
	}
	if got := messageIDs(t, openDB(t, "file:"+outcome.Output+"?mode=ro")); !slices.Equal(got, want) {
		t.Fatalf("the new database holds %d messages, want the %d off the damaged page", len(got), len(want))
	}
	if left, err := os.ReadDir(work); err != nil || len(left) > 0 {
		t.Fatalf("the rescue left %v in its work folder (%v)", left, err)
	}
}

// A row that the new database refuses, here a session without a start, is skipped as one row id and counted as refused, and the partial
// rescue keeps every other row and still checks out. Upstream: test_partial_recovery_skips_phantom_row_rejected_by_destination_schema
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
		t.Fatalf("the sessions copied as %+v", rows)
	}
	if !outcome.Verified || outcome.Complete || doc["partial"] != true {
		t.Fatalf("the rescue made %+v with the report %v", outcome, doc)
	}
	out := openDB(t, "file:"+outcome.Output+"?mode=ro")
	if got := firstColumn(t, out, `SELECT id FROM sessions ORDER BY id`); !slices.Equal(got, []string{"s1", "s2"}) {
		t.Fatalf("the new database holds the sessions %v", got)
	}
	if got := firstColumn(t, out, `SELECT COUNT(*) FROM messages`); !slices.Equal(got, []string{"2"}) {
		t.Fatalf("the new database holds %v messages, want 2", got)
	}
}

// A rescue of a healthy database keeps every reply a chat is owed and every message with its uid, the uids it absorbed and the uids of
// its tool calls. Upstream: test_recovery_copies_delivery_obligations, test_recover_carries_message_identity_columns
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
		t.Fatalf("the rescue made %+v and copied the owed replies as %+v", outcome, c)
	}
	out := openDB(t, "file:"+outcome.Output+"?mode=ro")
	if got := firstColumn(t, out, identity); !slices.Equal(got, wantIdentity) {
		t.Errorf("the messages are %v, want %v", got, wantIdentity)
	}
	if got := firstColumn(t, out, owed); !slices.Equal(got, wantOwed) {
		t.Errorf("the owed replies are %v, want %v", got, wantOwed)
	}
}

// A file that holds no table at all is a source without the sessions and messages a rescue needs, which is refused before anything is
// written. Upstream: test_an_unrecoverable_source_raises_the_contract_source_error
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
	refusedAs(t, err, sessions.ErrRecoverySource, "a rescue of an empty file")
	if !strings.HasPrefix(err.Error(), "The tables of sessions and messages can't be read: required table sessions is not completely readable") {
		t.Fatalf("the refusal reads %q", err)
	}
	if fsx.Lexists(output) {
		t.Fatal("a refused rescue wrote its output")
	}
	if left, err := os.ReadDir(work); err != nil || len(left) > 0 {
		t.Fatalf("the refused rescue left %v in its work folder (%v)", left, err)
	}
}

// A source whose table layout can't be read inspects as not recoverable. A partial rescue of it rebuilds the rows from the raw pages with
// the sqlite3 shell, and without the shell it refuses, names the tables it can't read and the shell it needs, and writes nothing.
// Upstream: test_unreadable_schema_without_cli_names_the_sqlite3_requirement,
// test_schema_unreadable_source_without_a_salvage_shell_refuses_the_same, test_inspect_only_of_a_damaged_source_reports_the_same
func TestRescueFromRawPagesNeedsTheShell(t *testing.T) {
	st := rescueStore(t)
	source := salvageSource(t, 5)
	smashPage(t, source, 1)
	doc, _, err := st.rescueTranscripts(t.Context(), source, "", sessions.Recovery{Inspect: true})
	if err != nil || doc["recoverable"] != false {
		t.Fatalf("the inspection of a source with an unreadable layout is %v (%v)", doc, err)
	}
	t.Setenv("PATH", t.TempDir())
	output := filepath.Join(t.TempDir(), "rescued.db")
	_, _, err = st.rescueTranscripts(t.Context(), source, output, sessions.Recovery{Partial: true})
	refusedAs(t, err, sessions.ErrRecoverySource, "a rescue from the raw pages without the sqlite3 shell")
	for _, words := range []string{"The layout of sessions and messages can't be read", "sqlite3", ".recover"} {
		if !strings.Contains(err.Error(), words) {
			t.Errorf("the refusal %q does not say %q", err, words)
		}
	}
	if fsx.Lexists(output) {
		t.Fatal("a refused rescue wrote its output")
	}
}

// A source that changes while the rescue reads it fails a check of the new database: the copy is no longer complete, the rescue is not
// verified, and the verdict says the new database may lack what was written meanwhile. Upstream: _recovery_report with on_source_change
func TestRescueOfASourceThatChangesIsNotVerified(t *testing.T) {
	t.Parallel()
	st := rescueStore(t)
	source := salvageSource(t, 5)
	changed := false
	progress := func(line string, _ sessions.Tone) {
		// The first line of a copied table comes after the private copy was made, so a write now is one the rescue can't have read
		if changed || !strings.HasPrefix(line, "  ") {
			return
		}
		changed = true
		if err := os.WriteFile(source+"-journal", []byte("a write meanwhile"), 0o600); err != nil {
			t.Error(err)
		}
	}
	doc, outcome, err := st.rescueTranscripts(t.Context(), source, filepath.Join(t.TempDir(), "rescued.db"), sessions.Recovery{Progress: progress})
	if err != nil {
		t.Fatal(err)
	}
	checks := doc["verification"].(map[string]any)
	said := "The damaged database changed while the rescue read it, so the new database may lack what was written to it meanwhile."
	if !changed || outcome.Unchanged || outcome.Verified || outcome.Complete || doc["source_unchanged"] != false || doc["verified"] != false ||
		checks["complete"] != false || checks["healthy"] != true || !slices.Contains(linesOf(t, checks, "errors"), said) {
		t.Fatalf("a rescue of a source that changed made %+v with the checks %v", outcome, checks)
	}
	if _, tone := rescueVerdict(outcome); tone != sessions.ToneBad {
		t.Fatal("the verdict on a rescue of a source that changed is not bad")
	}
}

// The fingerprint of a database names each of its files that is there, the main file and each journal file, with its size and version,
// so a change to any of them, a journal file that appears included, is seen. Upstream: _source_fingerprint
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
		t.Fatalf("the fingerprint is %+v", before)
	}
	if !unchangedSince(path, before) {
		t.Fatal("a database that did not change reads as changed")
	}
	if err := os.WriteFile(path+"-wal", []byte("a longer log"), 0o600); err != nil {
		t.Fatal(err)
	}
	if unchangedSince(path, before) {
		t.Fatal("a change to the write-ahead log was not seen")
	}
	after, _ := bundleFingerprint(path)
	if err := os.WriteFile(path+"-journal", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if unchangedSince(path, after) {
		t.Fatal("a journal file that appeared was not seen")
	}
}
