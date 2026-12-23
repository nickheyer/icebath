//go:build !windows

package sessions

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// Partial recovery from an unreadable schema rebuilds rows from raw pages via sqlite3 .recover.
// Transcript tables are marked partial and uncounted, warnings note best-effort placement, and verification passes without completeness.
func TestRescueFromRawPagesIsABestEffort(t *testing.T) {
	st := rescueStore(t)
	rebuilt := salvageSource(t, 5)
	source := salvageSource(t, 5)
	smashPage(t, source, 1)
	copier, err := exec.LookPath("cp")
	if err != nil {
		t.Fatal(err)
	}
	fakeShell(t, "[ \"$1\" = --version ] && { echo '3.51.3 2026-03-13'; exit 0; }\n[ \"$1\" = -readonly ] && exit 0\nexec '"+copier+"' '"+
		rebuilt+"' \"$1\"\n")
	doc, outcome, err := st.rescueTranscripts(t.Context(), source, filepath.Join(t.TempDir(), "rescued.db"), sessions.Recovery{Partial: true})
	if err != nil {
		t.Fatal(err)
	}
	notes, _ := doc["lost_and_found"].(map[string]any)
	unreadable, _ := doc["unreadable_schemas"].([]string)
	shell, _ := doc["sqlite3_cli"].(shellRun)
	if doc["mode"] != lostAndFoundMode || doc["best_effort"] != true || !slices.Equal(unreadable, []string{"sessions", "messages"}) ||
		notes["best_effort"] != true || doc["partial"] != true || shell.Version != "3.51.3" || len(shell.Attempts) != 1 || shell.Zeroed {
		t.Fatalf("unexpected raw-page recovery report: %v", doc)
	}
	copies := doc["copy"].(map[string]*copyReport)
	for _, table := range []string{"sessions", "messages", "session_model_usage"} {
		if c := copies[table]; c.Mode != lostAndFoundMode || c.Status != "partial" || !c.Uncounted {
			t.Errorf("%s copied as %+v, want partial uncounted rebuild", table, c)
		}
	}
	checks := doc["verification"].(map[string]any)
	if !outcome.Verified || outcome.Complete || !outcome.BestEffort || outcome.Sessions != 1 || outcome.Messages != 5 || checks["healthy"] != true ||
		checks["complete"] != false || checks["loss_detected"] != true || !slices.Contains(linesOf(t, checks, "warnings"), rebuiltWarning) {
		t.Fatalf("unexpected raw-page recovery result: outcome=%+v checks=%v", outcome, checks)
	}
	if verdict, tone := rescueVerdict(outcome); tone != sessions.ToneGood || !strings.HasPrefix(verdict, "Recovered readable rows to") {
		t.Fatalf("unexpected verdict: %q", verdict)
	}
	if got := messageIDs(t, openDB(t, "file:"+outcome.Output+"?mode=ro")); !slices.Equal(got, between(1, 5)) {
		t.Fatalf("output database contains messages %v", got)
	}
}

// Partial recovery maps unrecognized rows from lost_and_found into target tables, synthesizes stand-in sessions
// for orphaned messages and usage rows, restores sqlite_sequence, and rebuilds FTS indexes. Rows placed only by column position fail health checks.
func TestRescueFromRawPagesPlacesTheRowsOfLostAndFound(t *testing.T) {
	st := rescueStore(t)
	source := salvageSource(t, 3)
	smashPage(t, source, 1)
	copier, err := exec.LookPath("cp")
	if err != nil {
		t.Fatal(err)
	}
	message := func(id int64, session, content string, at float64) []any {
		return slices.Concat([]any{id}, recordOf(t, "messages", map[string]any{"session_id": session, "role": "user", "content": content,
			"timestamp": at}))
	}
	records := [][]any{
		slices.Concat([]any{int64(1)}, recordOf(t, "sessions", map[string]any{"id": rebuiltID, "profile": "work", "source": "telegram",
			"started_at": 1.7e9, "title": "Rebuilt"})),
		message(7, rebuiltID, "payload one", 1.7e9+1),
		message(8, rebuiltID, "payload two", 1.7e9+2),
		message(9, keptID, "payload of orphaned session", 1.7e9+3),
		slices.Concat([]any{int64(2)}, recordOf(t, "session_model_usage", map[string]any{"session_id": usageID, "model": "model-a",
			"first_seen": 1.7e9 + 5})),
		{int64(3), "messages", int64(900)},
		{nil, rebuiltID, int64(7)},
	}
	rescue := func(records ...[]any) (map[string]any, rescued) {
		t.Helper()
		fakeShell(t, "[ \"$1\" = --version ] && { echo 3.51.3; exit 0; }\n[ \"$1\" = -readonly ] && exit 0\nexec '"+copier+"' '"+
			lostDB(t, records...)+"' \"$1\"\n")
		doc, outcome, err := st.rescueTranscripts(t.Context(), source, filepath.Join(t.TempDir(), "rescued.db"), sessions.Recovery{Partial: true})
		if err != nil {
			t.Fatal(err)
		}
		return doc, outcome
	}
	doc, outcome := rescue(records...)
	notes := doc["lost_and_found"].(map[string]any)
	mapped := notes["mapped"].(map[string]int64)
	cleanup := doc["orphan_cleanup"].(map[string]int64)
	ledger := doc["runtime_state"].(map[string]any)["ledger"].(carriedLedger)
	if mapped["sessions"] != 1 || mapped["messages"] != 3 || mapped["session_model_usage"] != 1 || notes["sequence_rows"] != int64(1) ||
		notes["derived_rows"] != int64(1) || notes["unrecognized_layout_rows"] != int64(0) || cleanup["sessions_reconstructed"] != 2 ||
		cleanup["messages_retained"] != 1 || ledger.Sequences["messages"] != 900 {
		t.Fatalf("unexpected placement result: notes=%v cleanup=%v ledger=%+v", notes, cleanup, ledger)
	}
	checks := doc["verification"].(map[string]any)
	if !outcome.Verified || outcome.Complete || !outcome.BestEffort || outcome.Sessions != 3 || outcome.Messages != 3 || checks["healthy"] != true ||
		len(linesOf(t, checks, "errors")) > 0 || !slices.Contains(linesOf(t, checks, "warnings"), rebuiltWarning) {
		t.Fatalf("unexpected verification result: outcome=%+v checks=%v", outcome, checks)
	}
	out := openDB(t, "file:"+outcome.Output+"?mode=ro")
	if got := firstColumn(t, out, `PRAGMA integrity_check`); !slices.Equal(got, []string{"ok"}) {
		t.Fatalf("unexpected integrity_check output: %v", got)
	}
	for query, want := range map[string]int64{
		`SELECT COUNT(*) FROM pragma_foreign_key_check`:                        0,
		`SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH 'payload'`: 3,
		`SELECT seq FROM sqlite_sequence WHERE name = 'messages'`:              900,
	} {
		if n := countOf(t, out, query); n != want {
			t.Errorf("%s = %d, want %d", query, n, want)
		}
	}
	if got := firstColumn(t, out, `SELECT id || '|' || profile || '|' || source || '|' || title FROM sessions ORDER BY id`); !slices.Equal(got,
		[]string{keptID + "|work|" + recoveredSource + "|" + fmt.Sprintf(standInTitle, 2), rebuiltID + "|work|telegram|Rebuilt",
			usageID + "|work|" + recoveredSource + "|" + fmt.Sprintf(standInTitle, 1)}) {
		t.Fatalf("unexpected output sessions: %v", got)
	}
	short := message(10, rebuiltID, "payload cut short", 1.7e9+4)[:11]
	doc, outcome = rescue(slices.Concat(records, [][]any{short})...)
	checks = doc["verification"].(map[string]any)
	if outcome.Verified || checks["healthy"] != false || doc["lost_and_found"].(map[string]any)["unrecognized_layout_rows"] != int64(1) ||
		!slices.ContainsFunc(linesOf(t, checks, "errors"), func(line string) bool { return strings.Contains(line, "matched no known schema layout") }) {
		t.Fatalf("unrecognized layout row should fail verification: outcome=%+v checks=%v", outcome, checks)
	}
}

// fakeShell writes a mock sqlite3 script to a temporary directory prepended to PATH.
func fakeShell(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "sqlite3")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return path
}

// findShell rejects sqlite3 binaries missing sqlite_dbpage or affected by the WAL-reset bug,
// and accepts patched older versions or unreadable version output.
func TestFindShellRefusesAShellWithoutRecoverOrWithTheWALResetBug(t *testing.T) {
	version := func(text string) string { return "[ \"$1\" = --version ] && { echo '" + text + "'; exit 0; }\n" }
	for _, c := range []struct {
		what, body, reason, version string
	}{
		{"missing sqlite_dbpage", version("3.51.3") + "echo 'Error: no such table: sqlite_dbpage' >&2\nexit 1\n", "no_dbpage", ""},
		{"probe exits 0 with missing sqlite_dbpage stderr", version("3.51.3") + "echo 'sqlite_dbpage is missing' >&2\nexit 0\n",
			"no_dbpage", ""},
		{"WAL-reset vulnerable version", version("3.45.1 2024-01-30 16:01:20") + "exit 0\n", "wal_reset_vulnerable", "3.45.1"},
		{"patched older release", version("3.44.6") + "exit 0\n", "", "3.44.6"},
		{"unparseable version", version("unknown") + "exit 0\n", "", ""},
	} {
		t.Run(c.what, func(t *testing.T) {
			path := fakeShell(t, c.body)
			bin, version, refusal := findShell(t.Context(), t.TempDir())
			switch {
			case c.reason == "" && (refusal != nil || bin != path || version != c.version):
				t.Fatalf("unexpected refusal for %s (%q): %+v", bin, version, refusal)
			case c.reason != "" && (refusal == nil || refusal.Reason != c.reason || refusal.Binary != path || refusal.Version != c.version ||
				!strings.Contains(refusal.Error(), path) || !strings.Contains(refusal.Error(), "3.51.3") ||
				c.reason == "wal_reset_vulnerable" && !strings.Contains(refusal.Detail, "WAL-reset")):
				t.Fatalf("unexpected refusal: %+v", refusal)
			}
		})
	}
}

// When sqlite3 rejects the damaged snapshot due to header corruption, recovery zeroes the header on the snapshot
// copy and retries without modifying the damaged source file.
func TestRescueFromRawPagesClearsARefusedHeaderAndTriesAgain(t *testing.T) {
	st := rescueStore(t)
	rebuilt := salvageSource(t, 4)
	source := salvageSource(t, 4)
	smashPage(t, source, 1)
	copier, err := exec.LookPath("cp")
	if err != nil {
		t.Fatal(err)
	}
	mark := filepath.Join(t.TempDir(), "read")
	fakeShell(t, "[ \"$1\" = --version ] && { echo 3.51.3; exit 0; }\n"+
		"case \"$2\" in */probe.db) exit 0;; esac\n"+
		"if [ \"$1\" = -readonly ]; then\n"+
		"\tif [ \"$(od -An -tx1 -N1 \"$2\" | tr -d ' \\n')\" = 00 ]; then touch '"+mark+"'; exit 0; fi\n"+
		"\ti=0; while [ $i -lt 5000 ]; do echo \"page $i is unreadable as a database page\" >&2; i=$((i+1)); done\n"+
		"\techo 'Error: file is not a database' >&2\n\texit 26\nfi\n"+
		"cat > /dev/null\n[ -f '"+mark+"' ] && exec '"+copier+"' '"+rebuilt+"' \"$1\"\nexit 0\n")
	doc, outcome, err := st.rescueTranscripts(t.Context(), source, filepath.Join(t.TempDir(), "rescued.db"), sessions.Recovery{Partial: true})
	if err != nil {
		t.Fatal(err)
	}
	shell, _ := doc["sqlite3_cli"].(shellRun)
	notes, _ := doc["lost_and_found"].(map[string]any)
	checks := doc["verification"].(map[string]any)
	commands := []string{".recover --ignore-freelist", ".recover", ".recover --ignore-freelist"}
	if !shell.Zeroed || len(shell.Attempts) != len(commands) || notes["header_zeroed"] != true || doc["source_unchanged"] != true ||
		!slices.Contains(linesOf(t, checks, "warnings"), headerWarning) || outcome.Messages != 4 {
		t.Fatalf("unexpected header-zeroing recovery: outcome=%+v shell=%+v checks=%v", outcome, shell, checks)
	}
	for i, a := range shell.Attempts {
		refused := i < 2
		if a.Command != commands[i] || a.Usable == refused || refused && (a.Dump != 26 || len(a.DumpTail) != tailRunes ||
			!strings.HasSuffix(strings.TrimSpace(a.DumpTail), "Error: file is not a database")) {
			t.Errorf("attempt %d = %+v", i, a)
		}
	}
	data, err := os.ReadFile(source)
	if err != nil || data[0] != 0xde {
		t.Fatalf("source file was modified or unreadable: (%v)", err)
	}
}

// Separate filesystems for work and output directories must each reserve space only for their own artifact plus headroom.
func TestRescueSpaceOnTwoDisksCountsEachDiskApart(t *testing.T) {
	t.Parallel()
	source := salvageSource(t, 3)
	info, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(source)
	if rescueSameDisk(dir, "/dev") {
		t.Fatal("test directory and /dev reported the same device")
	}
	report, err := rescueSpace(source, dir, "/dev")
	if err != nil {
		refusedAs(t, err, sessions.ErrRecoverySafety, "recovery with insufficient output disk space")
		if !strings.Contains(err.Error(), "/dev") {
			t.Errorf("error %q missing short disk path", err)
		}
	}
	each := info.Size() + 256<<20
	if _, read := report["output_dir_free_bytes"]; report["shared_filesystem"] != false || report["work_dir_required_bytes"] != each ||
		report["output_dir_required_bytes"] != each || report["output_dir"] != "/dev" || report["estimated_output_bytes"] != info.Size() || !read {
		t.Fatalf("unexpected disk space report: %v", report)
	}
}
