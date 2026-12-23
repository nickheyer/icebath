package sessions

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// Generated session ID formats recognized during recovery.
const (
	keptID    = "20250101_120000_bbbbbb"
	rebuiltID = "20250102_120000_aaaaaa"
	usageID   = "20250103_120000_cccccc"
)

// recordOf builds a recovered row slice for table in its declared column order, leaving omitted columns NULL.
func recordOf(t *testing.T, table string, values map[string]any) []any {
	t.Helper()
	columns, err := declaredColumns(table)
	if err != nil {
		t.Fatal(err)
	}
	for column := range values {
		if !slices.Contains(columns, column) {
			t.Fatalf("%s has no column %s", table, column)
		}
	}
	cells := make([]any, len(columns))
	for i, column := range columns {
		cells[i] = values[column]
	}
	return cells
}

// lostDB creates a synthetic lost_and_found database containing records (each prefixed by rowid).
func lostDB(t *testing.T, records ...[]any) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), lostFile)
	db := openDB(t, "file:"+path)
	run := execer(t, db)
	columns := []string{"rootpgno INTEGER", "pgno INTEGER", "nfield INTEGER", "id INTEGER"}
	for i := range 90 {
		columns = append(columns, "c"+strconv.Itoa(i))
	}
	run(`CREATE TABLE lost_and_found (` + strings.Join(columns, ", ") + `)`)
	for _, record := range records {
		cells := record[1:]
		args := slices.Concat([]any{nil, nil, int64(len(cells)), record[0]}, cells)
		run(`INSERT INTO lost_and_found VALUES (`+marks(4+len(cells))+strings.Repeat(", NULL", 90-len(cells))+`)`, args...)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// lostRow constructs a lostRecord with rowid 1 for kindOf tests.
func lostRow(cells ...any) lostRecord {
	return lostRecord{nfield: len(cells), counted: true, id: int64(1), cells: cells}
}

// Verify resetBug rejects vulnerable SQLite versions and accepts fixed releases.
func TestShellGateIsTheLibraryGate(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		version    string
		vulnerable bool
	}{
		{"3.6.23", false}, {"3.7.0", true}, {"3.8.0", true}, {"3.44.5", true}, {"3.44.6", false}, {"3.44.7", false}, {"3.44.9", false},
		{"3.45.0", true}, {"3.45.1", true}, {"3.46.1", true}, {"3.50.4", true}, {"3.50.6", true}, {"3.50.7", false}, {"3.50.8", false},
		{"3.51.0", true}, {"3.51.2", true}, {"3.51.3", false}, {"3.51.4", false}, {"3.52.0", false}, {"3.53.1", false}, {"4.0.0", false},
	} {
		if got := resetBug(c.version); got != c.vulnerable {
			t.Errorf("version %s vulnerable = %v, want %v", c.version, got, c.vulnerable)
		}
	}
}

// Verify unexecutable sqlite3 binaries report no version.
func TestShellVersionOfAShellThatCantRun(t *testing.T) {
	t.Parallel()
	if version, known := shellVersion(t.Context(), filepath.Join(t.TempDir(), "sqlite3")); known {
		t.Fatalf("missing binary reported version %v", version)
	}
}

// Verify findShell rejects missing sqlite3 on PATH with install instructions.
func TestFindShellRefusesWhenNoShellIsOnPath(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, _, refusal := findShell(t.Context(), t.TempDir())
	if refusal == nil || refusal.Reason != "missing" || !strings.Contains(refusal.Error(), "sqlite3") ||
		!strings.Contains(refusal.Error(), "3.51.3") {
		t.Fatalf("unexpected refusal: %+v", refusal)
	}
}

func TestTypeConflictsFollowTheDeclaredType(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		value    any
		declared string
		conflict bool
	}{
		{nil, "INTEGER", false}, {int64(3), "INTEGER", false}, {"3", "INTEGER", true}, {3.5, "INTEGER", true},
		{"text", "TEXT", false}, {int64(3), "TEXT", true}, {[]byte("x"), "TEXT", true},
		{1.5, "REAL", false}, {int64(1700000000), "REAL", false}, {"1.5", "REAL", true},
		{[]byte("x"), "BLOB", false}, {"anything", "", false},
	} {
		if got := typeConflicts(c.value, c.declared); got != c.conflict {
			t.Errorf("%#v in %s conflicts %v, want %v", c.value, c.declared, got, c.conflict)
		}
	}
}

// Verify readPlacement populates NOT NULL fallbacks while preserving rowid and identity columns.
func TestPlacementReadsWhatEachColumnTakesForAnEmptyCell(t *testing.T) {
	t.Parallel()
	out := declaredDB(t, "file:"+filepath.Join(t.TempDir(), "out.db"))
	messages, err := readPlacement(t.Context(), out, "messages")
	if err != nil {
		t.Fatal(err)
	}
	if messages.alias != "id" || !slices.Equal(messages.fixed, []string{"session_id", "role"}) || messages.subs["active"] != int64(1) ||
		messages.subs["timestamp"] != int64(0) || messages.substituted("session_id") || messages.substituted("id") {
		t.Fatalf("unexpected messages placement: %+v", messages)
	}
	first, second := messages.substitute("message_uid"), messages.substitute("message_uid")
	if uid, ok := first.(string); !ok || len(uid) != 32 || first == second {
		t.Fatalf("message_uid substitutions = %v, %v; want two distinct 32-char UIDs", first, second)
	}
	retired, err := readPlacement(t.Context(), out, "retired_sessions")
	if err != nil {
		t.Fatal(err)
	}
	if retired.alias != "" || !slices.Equal(retired.fixed, []string{"session_id"}) || !slices.Equal(retired.required, []string{"session_id",
		"retired_at", "expires"}) || retired.subs["expires"] != int64(0) || retired.subs["retired_at"] != int64(0) {
		t.Fatalf("unexpected retired_sessions placement: %+v", retired)
	}
	if missing, err := readPlacement(t.Context(), out, "no_such_table"); err != nil || missing != nil {
		t.Fatalf("missing table returned placement %+v (%v)", missing, err)
	}
}

// Verify kindOf classifies recovered rows by structural cells and unique layout matches, rejecting invalid sentinels or ambiguities.
func TestRebuiltRowsGoToTheTableTheirCellsName(t *testing.T) {
	t.Parallel()
	out := declaredDB(t, "file:"+filepath.Join(t.TempDir(), "out.db"))
	m, err := newMapper(t.Context(), out, 90, nil)
	if err != nil {
		t.Fatal(err)
	}
	session := recordOf(t, "sessions", map[string]any{"id": rebuiltID, "profile": "default", "source": "cli", "started_at": 1.7e9})
	foreign := slices.Clone(session)
	foreign[2] = "Not A Source"
	unknown := slices.Clone(session)
	unknown[0] = "s1"
	message := recordOf(t, "messages", map[string]any{"session_id": rebuiltID, "role": "user", "timestamp": 1.7e9})
	narrated := slices.Clone(message)
	narrated[2] = "narrator"
	usage := recordOf(t, "session_model_usage", map[string]any{"session_id": usageID, "model": "model-a"})
	unnamed := slices.Clone(usage)
	unnamed[1] = ""
	for _, c := range []struct {
		what  string
		cells []any
		table string
	}{
		{"valid session", session, "sessions"},
		{"invalid session source", foreign, ""},
		{"unrecognized session id", unknown, ""},
		{"truncated session row", session[:30], ""},
		{"valid message", message, "messages"},
		{"truncated message row", message[:10], "messages"},
		{"invalid message role", narrated, ""},
		{"valid usage row", usage, "session_model_usage"},
		{"usage row missing model", unnamed, ""},
		{"retired session row", []any{rebuiltID, 1.7e9, int64(1)}, "retired_sessions"},
		{"runtime epoch row", []any{nil, "holder-a", "instance-a", 1.7e9, nil}, "runtime_epochs"},
	} {
		if got, _ := m.kindOf(lostRow(c.cells...)); got != c.table {
			t.Errorf("%s mapped to %q, want %q", c.what, got, c.table)
		}
	}
	table, fits := m.kindOf(lostRow(rebuiltID, `{"key": "value"}`))
	if table != "" || !slices.Contains(fits, "api_bindings") || !slices.Contains(fits, "history_controls") {
		t.Fatalf("ambiguous row mapped to %q (fits %v)", table, fits)
	}
	if table, fits := m.kindOf(lostRecord{}); table != "" || fits != nil {
		t.Fatalf("uncounted record mapped to %q", table)
	}
	if !derived(lostRecord{counted: true, cells: []any{rebuiltID, int64(4)}}) || !derived(lostRow(nil, []byte{1, 2})) || derived(lostRow(nil, "x")) {
		t.Fatal("index and FTS shadow entries were not distinguished from table rows")
	}
	if !derived(lostRow("table", "sessions", "sessions", int64(4), "CREATE TABLE sessions (id TEXT PRIMARY KEY)")) ||
		!derived(lostRow("index", "idx_sessions_source", "sessions", int64(9), nil)) || derived(lostRow(nil, "holder-a", "instance-a", 1.7e9, nil)) ||
		derived(lostRow("notes", "sessions", "sessions", int64(4), "text")) || derived(lostRow()) {
		t.Fatal("sqlite_master entries were not distinguished from table rows")
	}
}

// Verify inferLayouts rejects column orders contradicted by row invariants or cell validators.
func TestLayoutInferenceTurnsDownAnOrderTheRowsContradict(t *testing.T) {
	t.Parallel()
	out := declaredDB(t, "file:"+filepath.Join(t.TempDir(), "out.db"))
	m, err := newMapper(t.Context(), out, 90, nil)
	if err != nil {
		t.Fatal(err)
	}
	evidence := func(table string, rows ...[]any) *layoutEvidence {
		e := &layoutEvidence{widths: map[int]bool{}, held: map[int][][]bool{}}
		for _, row := range rows {
			e.add(table, row)
		}
		return e
	}
	columns, err := declaredColumns("sessions")
	if err != nil {
		t.Fatal(err)
	}
	session := recordOf(t, "sessions", map[string]any{"id": rebuiltID, "profile": "default", "source": "cli", "started_at": 1.7e9,
		"handoff_state": "failed", "handoff_error": "the chat app refused"})
	layouts := m.inferLayouts("sessions", evidence("sessions", session))
	if !slices.Equal(layouts[len(columns)], columns) {
		t.Fatalf("unexpected sessions layout: %v", layouts)
	}
	stateless := recordOf(t, "sessions", map[string]any{"id": rebuiltID, "profile": "default", "source": "cli", "started_at": 1.7e9,
		"handoff_error": "chat app refused"})
	if layouts := m.inferLayouts("sessions", evidence("sessions", session, stateless)); len(layouts) != 0 {
		t.Fatalf("handoff_error without handoff_state unexpectedly inferred layouts: %v", layouts)
	}
	early := recordOf(t, "messages", map[string]any{"session_id": rebuiltID, "role": "user", "timestamp": 5.0})
	if layouts := m.inferLayouts("messages", evidence("messages", early)); len(layouts) != 0 {
		t.Fatalf("pre-2001 message timestamp unexpectedly inferred layouts: %v", layouts)
	}
	message := recordOf(t, "messages", map[string]any{"session_id": rebuiltID, "role": "user", "timestamp": 1.7e9})
	if layouts := m.inferLayouts("messages", evidence("messages", message[:12])); len(layouts) != 0 {
		t.Fatalf("unknown width unexpectedly inferred layouts: %v", layouts)
	}
}

// Verify mapLostAndFound inserts classifiable rows, preserves conflicts and unmapped rows in keeper,
// finalizes active epochs, and creates placeholder sessions for orphaned usage rows.
func TestMapLostAndFoundPlacesEveryRowItCanAndKeepsTheRest(t *testing.T) {
	t.Parallel()
	outPath := filepath.Join(t.TempDir(), "out.db")
	out := declaredDB(t, "file:"+outPath)
	execer(t, out)(`INSERT INTO sessions (id, profile, source, started_at) VALUES (?, 'work', 'cli', 1700000000)`, keptID)
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	session := recordOf(t, "sessions", map[string]any{"id": rebuiltID, "profile": "", "source": "telegram", "started_at": 1.7e9 + 10,
		"title": "Rebuilt"})
	twin := recordOf(t, "sessions", map[string]any{"id": keptID, "profile": "work", "source": "cli", "started_at": 1.7e9, "title": "Twin"})
	message := func(content string, at float64) []any {
		return recordOf(t, "messages", map[string]any{"session_id": rebuiltID, "role": "user", "content": content, "timestamp": at})
	}
	short := message("cut short", 1.7e9+13)[:10]
	short[2] = "assistant"
	usage := recordOf(t, "session_model_usage", map[string]any{"session_id": usageID, "model": "model-a", "first_seen": 1.7e9 + 5})
	lost := lostDB(t,
		slices.Concat([]any{int64(1)}, session),
		slices.Concat([]any{int64(7)}, message("hello", 1.7e9+11)),
		slices.Concat([]any{int64(8)}, message("again", 1.7e9+12)),
		slices.Concat([]any{int64(9)}, short),
		slices.Concat([]any{int64(2)}, usage),
		slices.Concat([]any{int64(3)}, twin),
		[]any{int64(4), "hello", int64(3), "x"},
		[]any{int64(5), nil, []byte{1, 2, 3}},
		[]any{nil, rebuiltID, int64(7)},
		[]any{int64(6), nil, "writer", rebuiltID, 1.7e9},
		[]any{int64(41), nil, "holder-a", "instance-a", 1.7e9, nil},
	)
	dir := t.TempDir()
	keep := newKeeper(dir, "out.db")
	t.Cleanup(keep.discard)
	notes := map[string]any{}
	placed, err := mapLostAndFound(t.Context(), lost, outPath, 3, notes, keep, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if placed.Placed["sessions"] != 1 || placed.Placed["messages"] != 3 || placed.Placed["session_model_usage"] != 1 ||
		placed.Placed["runtime_epochs"] != 1 || !slices.Equal(placed.Unprofiled, []string{rebuiltID}) || !slices.Contains(placed.Ledger.Retired, 41) {
		t.Fatalf("unexpected mapping result: %+v", placed)
	}
	widths, _ := notes["unrecognized_layout_widths"].(map[string][]int)
	excluded, _ := notes["excluded_rows"].(map[string]int64)
	if notes["mapped_by_layout"] != int64(5) || notes["unrecognized_layout_rows"] != int64(1) || !slices.Equal(widths["messages"], []int{10}) ||
		notes["insert_conflicts"] != int64(1) || notes["unmapped_rows"] != int64(1) || notes["derived_rows"] != int64(2) || excluded["changes"] != 1 ||
		!slices.Equal(notes["lost_and_found_tables"].([]string), []string{"lost_and_found"}) {
		t.Fatalf("unexpected notes: %v", notes)
	}
	if keep.total() != 2 || keep.counts["lost_and_found"] != 2 {
		t.Fatalf("unexpected keeper counts: %v", keep.counts)
	}
	made, usageRows, err := standInUsage(t.Context(), outPath, placed.Unprofiled)
	if err != nil {
		t.Fatal(err)
	}
	if made != 1 || usageRows != 1 {
		t.Fatalf("standInUsage created %d sessions and kept %d usage rows", made, usageRows)
	}
	db := openDB(t, "file:"+outPath+"?mode=ro")
	if got := messageIDs(t, db); !slices.Equal(got, []int64{7, 8, 9}) {
		t.Fatalf("unexpected message IDs: %v", got)
	}
	uids := firstColumn(t, db, `SELECT message_uid FROM messages ORDER BY id`)
	if len(uids) != 3 || len(uids[0]) != 32 || uids[0] == uids[1] || uids[1] == uids[2] {
		t.Fatalf("unexpected message UIDs: %v", uids)
	}
	if got := firstColumn(t, db, `SELECT id || '|' || profile || '|' || source || '|' || COALESCE(title, '') FROM sessions ORDER BY id`); !slices.Equal(got,
		[]string{keptID + "|work|cli|", rebuiltID + "|work|telegram|Rebuilt", usageID + "|work|" + recoveredSource + "|[recovered 1] session metadata was unreadable"}) {
		t.Fatalf("unexpected sessions: %v", got)
	}
	if got := firstColumn(t, db, `SELECT CAST(started_at AS INTEGER) FROM sessions WHERE id = ?`, usageID); !slices.Equal(got, []string{"1700000005"}) {
		t.Fatalf("placeholder started_at = %v, want earliest usage time", got)
	}
	if got := firstColumn(t, db, `SELECT epoch || '|' || (retired_at IS NOT NULL) FROM runtime_epochs`); !slices.Equal(got, []string{"41|1"}) {
		t.Fatalf("unexpected epochs: %v", got)
	}
	file, err := keep.publish(outPath)
	if err != nil {
		t.Fatal(err)
	}
	kept := openDB(t, "file:"+file+"?mode=ro")
	if got := firstColumn(t, kept, `SELECT unplaced_rowid || '|' || unplaced_table || '|' || unplaced_reason FROM lost_and_found ORDER BY unplaced_rowid`); len(got) != 2 ||
		!strings.HasPrefix(got[0], "3|sessions|target database already has a row in sessions") || !strings.HasPrefix(got[1], "4||record matches no table schema") {
		t.Fatalf("unexpected kept rows: %v", got)
	}
}

// Verify all generated session ID formats pass knownID and keep sessions layout inference intact.
func TestEveryMintedIDShapeKeepsTheSessionsLayout(t *testing.T) {
	t.Parallel()
	minted := []string{"cron_0b36145ae5c7_20260626_100059", "cron_job-1_20260707_195958", "bg_124526_be5bed", "room_" +
		strings.Repeat("0123456789abcdef", 2), "bg_be5bed", "api_1790000000_0123abcd", "api-0123456789abcdef", "run_" +
		strings.Repeat("0123456789abcdef", 2), "0b36145a-e5c7-4d2a-9f00-0123456789ab"}
	for _, id := range minted {
		if !knownID(id) {
			t.Errorf("knownID(%q) = false, want true", id)
		}
	}
	for _, cell := range []any{"", "s", "session-key", "cron_abc_20260101", "cron_abc_20260101_100500_extra", "bg_123456_ABCDEF",
		"room_" + strings.Repeat("g", 32), "/Users/someone/path", "https://example.com", `{"json": true}`, "assistant", "20260101_100500",
		"api_123_0123abcd", "0b36145a-e5c7-1d2a-9f00-0123456789ab", int64(20260101), nil} {
		if knownID(cell) {
			t.Errorf("knownID(%#v) = true, want false", cell)
		}
	}
	var records [][]any
	for i, parent := range minted {
		source := "cli"
		if strings.HasPrefix(parent, "cron_") {
			source = "cron"
		}
		child := "20260101_1200" + strconv.Itoa(10+i) + "_kid" + strconv.Itoa(100+i)
		records = append(records,
			slices.Concat([]any{int64(2*i + 1)}, recordOf(t, "sessions", map[string]any{"id": parent, "profile": "default", "source": source,
				"started_at": 1.7e9 + float64(i), "cwd": "/home/someone"})),
			slices.Concat([]any{int64(2*i + 2)}, recordOf(t, "sessions", map[string]any{"id": child, "profile": "default", "source": "cli",
				"started_at": 1.7e9 + float64(i), "parent_session_id": parent})))
	}
	outPath := filepath.Join(t.TempDir(), "out.db")
	if err := declaredDB(t, "file:"+outPath).Close(); err != nil {
		t.Fatal(err)
	}
	keep := newKeeper(t.TempDir(), "out.db")
	t.Cleanup(keep.discard)
	notes := map[string]any{}
	if _, err := mapLostAndFound(t.Context(), lostDB(t, records...), outPath, 7, notes, keep, quiet); err != nil {
		t.Fatal(err)
	}
	columns, err := declaredColumns("sessions")
	if err != nil {
		t.Fatal(err)
	}
	inferred := notes["inferred_layouts"].(map[string]map[string][]any)["sessions"][strconv.Itoa(len(columns))]
	names := make([]string, len(inferred))
	for i, name := range inferred {
		names[i], _ = name.(string)
	}
	if mapped := notes["mapped"].(map[string]int64); mapped["sessions"] != int64(len(records)) || notes["unrecognized_layout_rows"] != int64(0) ||
		!slices.Equal(names, columns) || keep.total() != 0 {
		t.Fatalf("unexpected notes: %v", notes)
	}
}

// Verify mapLostAndFound restores sqlite_sequence floors (excluding changes) while distinguishing two-column table rows.
func TestMapLostAndFoundCarriesTheSequenceNumbers(t *testing.T) {
	t.Parallel()
	outPath := filepath.Join(t.TempDir(), "out.db")
	if err := declaredDB(t, "file:"+outPath).Close(); err != nil {
		t.Fatal(err)
	}
	lost := lostDB(t,
		[]any{int64(1), "messages", int64(500)},
		[]any{int64(2), "runtime_epochs", int64(9)},
		[]any{int64(3), "changes", int64(77)},
		[]any{int64(4), "telegram:1:chat-1", int64(2)},
	)
	keep := newKeeper(t.TempDir(), "out.db")
	t.Cleanup(keep.discard)
	notes := map[string]any{}
	placed, err := mapLostAndFound(t.Context(), lost, outPath, 10, notes, keep, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(placed.Ledger.Sequences, map[string]int64{"messages": 500, "runtime_epochs": 9}) || notes["sequence_rows"] != int64(3) ||
		placed.Placed["gateway_hygiene_state"] != 1 || keep.total() != 0 {
		t.Fatalf("unexpected placement: %+v, notes: %v", placed, notes)
	}
	db := openDB(t, "file:"+outPath+"?mode=ro")
	if got := firstColumn(t, db, `SELECT session_key || '|' || failure_streak FROM gateway_hygiene_state`); !slices.Equal(got,
		[]string{"telegram:1:chat-1|2"}) {
		t.Fatalf("unexpected hygiene streaks: %v", got)
	}
	if got := firstColumn(t, db, `SELECT name || '|' || seq FROM sqlite_sequence WHERE name IN ('messages', 'runtime_epochs', 'changes')
		ORDER BY name`); !slices.Equal(got, []string{"messages|500", "runtime_epochs|9"}) {
		t.Fatalf("unexpected sqlite_sequence entries: %v", got)
	}
}

// Verify standInUsage resolves profiles for unprofiled sessions and deduplicates colliding titles.
func TestStandInUsageGivesACollidingTitleItsNextNumber(t *testing.T) {
	t.Parallel()
	outPath := filepath.Join(t.TempDir(), "out.db")
	out := declaredDB(t, "file:"+outPath)
	execer(t, out)(`INSERT INTO sessions (id, profile, source, started_at, title) VALUES (?, 'work', 'cli', 1700000000, 'Plans'),
		(?, '', 'cli', 1700000001, 'Plans'), (?, '', 'cli', 1700000002, 'Notes #3')`, keptID, rebuiltID, usageID)
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	if made, _, err := standInUsage(t.Context(), outPath, []string{rebuiltID, usageID}); err != nil || made != 0 {
		t.Fatalf("standInUsage created %d sessions (%v)", made, err)
	}
	got := firstColumn(t, openDB(t, "file:"+outPath+"?mode=ro"), `SELECT id || '|' || profile || '|' || title FROM sessions ORDER BY id`)
	if !slices.Equal(got, []string{keptID + "|work|Plans", rebuiltID + "|work|Plans #2", usageID + "|work|Notes #3"}) {
		t.Fatalf("unexpected sessions: %v", got)
	}
}

// Verify keeper avoids overwriting existing files, renames colliding columns, and cleans up on discard.
func TestKeeperNeverReplacesAFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	empty := newKeeper(dir, "none.db")
	if file, err := empty.publish(filepath.Join(dir, "none.db")); err != nil || file != "" {
		t.Fatalf("empty keeper published %q (%v)", file, err)
	}
	keep := newKeeper(dir, "rescued.db")
	if err := keep.keep(ctx, "sessions", []string{"id", "unplaced_reason"}, []any{"s1", "theirs"}, "why", "sessions", int64(2)); err != nil {
		t.Fatal(err)
	}
	// Rows from the same table with different column sets (such as finalize vs copy) get a separate kept table.
	if err := keep.keep(ctx, "sessions", []string{"id", "profile"}, []any{"s2", "work"}, "missing parent", "sessions", int64(3)); err != nil {
		t.Fatal(err)
	}
	if keep.counts["sessions"] != 2 {
		t.Fatalf("unexpected keeper counts: %v", keep.counts)
	}
	final := filepath.Join(dir, "rescued.db")
	file, err := keep.publish(final)
	if err != nil || file != final+".unplaced.db" {
		t.Fatalf("published kept rows to %q (%v)", file, err)
	}
	published := openDB(t, "file:"+file+"?mode=ro")
	got := firstColumn(t, published, `SELECT unplaced_reason || '|' || unplaced_table || '|' || unplaced_rowid || '|' || id || '|' ||
		unplaced_reason_1 FROM sessions`)
	if !slices.Equal(got, []string{"why|sessions|2|s1|theirs"}) {
		t.Fatalf("unexpected kept row: %v", got)
	}
	if got := firstColumn(t, published, `SELECT unplaced_reason || '|' || unplaced_rowid || '|' || id || '|' || profile FROM sessions_2`); !slices.Equal(got,
		[]string{"missing parent|3|s2|work"}) {
		t.Fatalf("unexpected kept row in sessions_2: %v", got)
	}
	taken := filepath.Join(dir, "taken.db")
	if err := os.WriteFile(taken+".unplaced.db", []byte("theirs"), 0o600); err != nil {
		t.Fatal(err)
	}
	second := newKeeper(dir, "taken.db")
	if err := second.keep(ctx, "notes", []string{"text"}, []any{"x"}, "why", "", nil); err != nil {
		t.Fatal(err)
	}
	file, err = second.publish(taken)
	if data, _ := os.ReadFile(taken + ".unplaced.db"); err != nil || !strings.HasPrefix(filepath.Base(file), "taken.db.unplaced-") || string(data) != "theirs" {
		t.Fatalf("keeper overwrote existing file or failed: %q (%v)", file, err)
	}
	failed := newKeeper(dir, "failed.db")
	if err := failed.keep(ctx, "notes", []string{"text"}, []any{"x"}, "why", "", nil); err != nil {
		t.Fatal(err)
	}
	failed.discard()
	if left, err := filepath.Glob(filepath.Join(dir, "failed.db*")); err != nil || len(left) > 0 {
		t.Fatalf("discarded keeper left files: %v (%v)", left, err)
	}
}

// Verify rescueTranscripts routes rejected rows into the unplaced companion database.
func TestRescueKeepsTheRowsTheNewDatabaseRefuses(t *testing.T) {
	t.Parallel()
	st := rescueStore(t)
	source := scratch(t,
		`CREATE TABLE sessions (id TEXT PRIMARY KEY, profile TEXT NOT NULL, source TEXT NOT NULL, started_at REAL)`,
		`CREATE TABLE messages (id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL, role TEXT NOT NULL, content TEXT,
			timestamp REAL NOT NULL, message_uid TEXT NOT NULL)`,
		`INSERT INTO sessions VALUES ('s1', 'default', 'cli', 1700000000), ('phantom', 'default', 'cli', NULL)`,
		`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('s1', 'user', 'one', 1700000001, 'u1')`)
	doc, outcome, err := st.rescueTranscripts(t.Context(), source, filepath.Join(t.TempDir(), "rescued.db"), sessions.Recovery{Partial: true})
	if err != nil {
		t.Fatal(err)
	}
	report := doc["unplaced"].(map[string]any)
	if outcome.Unplaced != 1 || outcome.UnplacedFile != outcome.Output+".unplaced.db" || report["total"] != int64(1) || report["file"] != outcome.UnplacedFile {
		t.Fatalf("unexpected outcome: %+v, report: %v", outcome, report)
	}
	got := firstColumn(t, openDB(t, "file:"+outcome.UnplacedFile+"?mode=ro"), `SELECT unplaced_rowid || '|' || id || '|' || unplaced_table FROM sessions`)
	if !slices.Equal(got, []string{"2|phantom|sessions"}) {
		t.Fatalf("unexpected kept rows: %v", got)
	}
	if verdict, _ := rescueVerdict(outcome); !strings.Contains(verdict, "1 row that the new database could not take was kept in "+outcome.UnplacedFile+".") {
		t.Fatalf("unexpected verdict: %q", verdict)
	}
}
