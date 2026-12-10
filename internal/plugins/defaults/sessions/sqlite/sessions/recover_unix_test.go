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

	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// A partial rescue of a source whose table layout can't be read rebuilds the rows from the raw pages with the sqlite3 shell. Its copies of
// the transcript tables are partial and held to no count, it reports the tables it could not read and the notes of the rebuild, it warns
// that the rows were placed by guess, and it checks out but is never complete. The sqlite3 here is a script that answers the calls of
// the rescue the way a safe shell that rebuilt every row does: it reports a fixed version, its probe and the read of the damaged copy
// print nothing, and the load writes the rebuilt database. Upstream: _recover_via_lost_and_found,
// test_lost_and_found_lane_recovers_schema_unreadable_source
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
		t.Fatalf("the report of a rescue from the raw pages is %v", doc)
	}
	copies := doc["copy"].(map[string]*copyReport)
	for _, table := range []string{"sessions", "messages", "session_model_usage"} {
		if c := copies[table]; c.Mode != lostAndFoundMode || c.Status != "partial" || !c.Uncounted {
			t.Errorf("%s copied as %+v, want a partial rebuild that no count holds", table, c)
		}
	}
	checks := doc["verification"].(map[string]any)
	if !outcome.Verified || outcome.Complete || !outcome.BestEffort || outcome.Sessions != 1 || outcome.Messages != 5 || checks["healthy"] != true ||
		checks["complete"] != false || checks["loss_detected"] != true || !slices.Contains(linesOf(t, checks, "warnings"), rebuiltWarning) {
		t.Fatalf("the rescue from the raw pages made %+v with the checks %v", outcome, checks)
	}
	if verdict, tone := rescueVerdict(outcome); tone != sessions.ToneGood || !strings.HasPrefix(verdict, "Rescued what could be read into") {
		t.Fatalf("the verdict is %q", verdict)
	}
	if got := messageIDs(t, openDB(t, "file:"+outcome.Output+"?mode=ro")); !slices.Equal(got, between(1, 5)) {
		t.Fatalf("the new database holds the messages %v", got)
	}
}

// A rebuild whose rows .recover could tie to no table leaves them in lost_and_found, and a partial rescue places them: the session and the
// messages by name, a stand-in for the lost session of a message and one for the lost session of a usage row, the number that
// sqlite_sequence kept, and the search indexes built again over every message. The new database checks out with every link whole, while a
// row that went in by position makes it fail its checks. The sqlite3 here is a script whose load writes the lost_and_found database.
// Upstream: test_lost_and_found_lane_recovers_schema_unreadable_source, test_mapper_rebuilds_sessiondb_from_synthetic_lost_and_found,
// test_recovery_lane_refuses_to_verify_when_rows_matched_no_layout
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
		message(9, keptID, "payload of a lost session", 1.7e9+3),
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
		t.Fatalf("the rescue placed %v with the cleanup %v and the ledger %+v", notes, cleanup, ledger)
	}
	checks := doc["verification"].(map[string]any)
	if !outcome.Verified || outcome.Complete || !outcome.BestEffort || outcome.Sessions != 3 || outcome.Messages != 3 || checks["healthy"] != true ||
		len(linesOf(t, checks, "errors")) > 0 || !slices.Contains(linesOf(t, checks, "warnings"), rebuiltWarning) {
		t.Fatalf("the rescue made %+v with the checks %v", outcome, checks)
	}
	out := openDB(t, "file:"+outcome.Output+"?mode=ro")
	if got := firstColumn(t, out, `PRAGMA integrity_check`); !slices.Equal(got, []string{"ok"}) {
		t.Fatalf("the integrity check of the new database says %v", got)
	}
	for query, want := range map[string]int64{
		`SELECT COUNT(*) FROM pragma_foreign_key_check`:                        0,
		`SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH 'payload'`: 3,
		`SELECT seq FROM sqlite_sequence WHERE name = 'messages'`:              900,
	} {
		if n := countOf(t, out, query); n != want {
			t.Errorf("%s reads %d, want %d", query, n, want)
		}
	}
	if got := firstColumn(t, out, `SELECT id || '|' || profile || '|' || source || '|' || title FROM sessions ORDER BY id`); !slices.Equal(got,
		[]string{keptID + "|work|" + recoveredSource + "|" + fmt.Sprintf(standInTitle, 2), rebuiltID + "|work|telegram|Rebuilt",
			usageID + "|work|" + recoveredSource + "|" + fmt.Sprintf(standInTitle, 1)}) {
		t.Fatalf("the sessions of the new database are %v", got)
	}
	short := message(10, rebuiltID, "payload cut short", 1.7e9+4)[:11]
	doc, outcome = rescue(slices.Concat(records, [][]any{short})...)
	checks = doc["verification"].(map[string]any)
	if outcome.Verified || checks["healthy"] != false || doc["lost_and_found"].(map[string]any)["unrecognized_layout_rows"] != int64(1) ||
		!slices.ContainsFunc(linesOf(t, checks, "errors"), func(line string) bool { return strings.Contains(line, "matched no column order") }) {
		t.Fatalf("a rescue with a row placed by position made %+v with the checks %v", outcome, checks)
	}
}

// fakeShell writes a sqlite3 shell script with the body into a folder of its own, puts the folder first on PATH, and returns the script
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

// A shell that can't run .recover, or whose version has the WAL-reset bug, is refused with the shell and what to install, and a safe
// version, a fixed release of an older line, or a version that can't be read is taken. Upstream: find_sqlite3_cli,
// find_sqlite3_cli_refusal, _cli_supports_recover, is_sqlite_wal_reset_vulnerable
func TestFindShellRefusesAShellWithoutRecoverOrWithTheWALResetBug(t *testing.T) {
	version := func(text string) string { return "[ \"$1\" = --version ] && { echo '" + text + "'; exit 0; }\n" }
	for _, c := range []struct {
		what, body, reason, version string
	}{
		{"a shell without sqlite_dbpage", version("3.51.3") + "echo 'Error: no such table: sqlite_dbpage' >&2\nexit 1\n", "no_dbpage", ""},
		{"a shell whose probe ends well and says sqlite_dbpage is missing", version("3.51.3") + "echo 'sqlite_dbpage is missing' >&2\nexit 0\n",
			"no_dbpage", ""},
		{"a shell with the WAL-reset bug", version("3.45.1 2024-01-30 16:01:20") + "exit 0\n", "wal_reset_vulnerable", "3.45.1"},
		{"a fixed release of an older line", version("3.44.6") + "exit 0\n", "", "3.44.6"},
		{"a shell whose version can't be read", version("unknown") + "exit 0\n", "", ""},
	} {
		t.Run(c.what, func(t *testing.T) {
			path := fakeShell(t, c.body)
			bin, version, refusal := findShell(t.Context(), t.TempDir())
			switch {
			case c.reason == "" && (refusal != nil || bin != path || version != c.version):
				t.Fatalf("the shell %s of version %q was refused with %+v", bin, version, refusal)
			case c.reason != "" && (refusal == nil || refusal.Reason != c.reason || refusal.Binary != path || refusal.Version != c.version ||
				!strings.Contains(refusal.Error(), path) || !strings.Contains(refusal.Error(), "3.51.3") ||
				c.reason == "wal_reset_vulnerable" && !strings.Contains(refusal.Detail, "WAL-reset")):
				t.Fatalf("the refusal is %+v", refusal)
			}
		})
	}
}

// A shell that refuses the damaged copy as not a database gets the copy with its header cleared, and both commands run again. The rescue
// keeps every attempt with the end of what the shell printed, which is more than a pipe holds, warns that the header was cleared, and never
// changes the damaged file. The script refuses the copy while its first byte is not zero, as a shell refuses a file whose header is
// damaged, and the load writes the rebuilt database once the read went well. Upstream:
// test_lost_and_found_lane_recovers_page1_header_damaged_source, test_recover_attempts_survive_dump_stderr_beyond_pipe_buffer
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
		"\ti=0; while [ $i -lt 5000 ]; do echo \"page $i of the copy can't be read as a page of a database\" >&2; i=$((i+1)); done\n"+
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
		t.Fatalf("the rescue made %+v with the shell run %+v and the checks %v", outcome, shell, checks)
	}
	for i, a := range shell.Attempts {
		refused := i < 2
		if a.Command != commands[i] || a.Usable == refused || refused && (a.Dump != 26 || len(a.DumpTail) != tailRunes ||
			!strings.HasSuffix(strings.TrimSpace(a.DumpTail), "Error: file is not a database")) {
			t.Errorf("attempt %d is %+v", i, a)
		}
	}
	data, err := os.ReadFile(source)
	if err != nil || data[0] != 0xde {
		t.Fatalf("the damaged file changed (%v)", err)
	}
}

// A work folder and an output folder on two file systems each need room for their own part and the spare: the work disk the copy of
// the damaged files, the output disk the new database. /dev is a file system of its own on every unix, apart from the test folder.
// Upstream: _disk_space_preflight, the branch of separate filesystems
func TestRescueSpaceOnTwoDisksCountsEachDiskApart(t *testing.T) {
	t.Parallel()
	source := salvageSource(t, 3)
	info, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(source)
	if rescueSameDisk(dir, "/dev") {
		t.Fatal("the test folder and /dev read as one disk")
	}
	report, err := rescueSpace(source, dir, "/dev")
	if err != nil {
		refusedAs(t, err, sessions.ErrRecoverySafety, "a rescue whose output disk is short")
		if !strings.Contains(err.Error(), "/dev") {
			t.Errorf("the refusal %q does not name the short disk", err)
		}
	}
	each := info.Size() + 256<<20
	if _, read := report["output_dir_free_bytes"]; report["shared_filesystem"] != false || report["work_dir_required_bytes"] != each ||
		report["output_dir_required_bytes"] != each || report["output_dir"] != "/dev" || report["estimated_output_bytes"] != info.Size() || !read {
		t.Fatalf("the report is %v", report)
	}
}
