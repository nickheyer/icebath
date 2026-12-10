package sessions

import (
	"database/sql"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// spillAppend appends the messages to the session and fails the test when the append fails
func spillAppend(t *testing.T, st *store, id string, messages ...*sessionsv1.Message) {
	t.Helper()
	if err := st.Own(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := st.Disown(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}()
	if err := st.Append(t.Context(), id, messages...); err != nil {
		t.Fatal(err)
	}
}

// spillRecorded returns the names of the spill candidates of the store, sorted, and fails the test unless each candidate is keyed by the
// folder of saved results and its name and stores the name as JSON text
func spillRecorded(t *testing.T, st *store) []string {
	t.Helper()
	retired, err := st.RetiredSpill(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for key, name := range retired {
		if key != spillKeyPrefix+name {
			t.Fatalf("the spill candidate of %q is keyed %q", name, key)
		}
		if raw := fencedText(t, st, `SELECT value_json FROM retired_media WHERE key = ? AND kind = 'spillover'`, key); raw != `"`+name+`"` {
			t.Fatalf("the spill candidate %s stores %s", key, raw)
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// A delete records, in its own write, one candidate for each saved tool result that the rows of the session and of the subagent session
// its walk reaches name: a host path, a path under the home folder, a Windows path as it is in the text sent for a row and escaped in JSON
// text, two names in one row, the second with the full stop the name rule keeps, and a row only the model reads that no window shows. A
// pointer at a sandbox's own folder or at a command's output and the bare folder word name nothing, and a session the delete leaves records
// nothing. A later delete that names a recorded result keeps the one candidate (upstream test_spillover_retirement_contract.py
// test_a_delete_records_every_archive_its_rows_and_its_delegates_rows_name)
func TestDeleteRecordsTheSavedResultsItsRowsName(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	root, keep := authoritySession(t, st), authoritySession(t, st)
	child := besideSession(t, st, "default", root)
	spillAppend(t, st, root,
		plainMessage(sessionsv1.Role_ROLE_USER, "Saved to /home/u/.icebath/profiles/default/cache/spillover/out-1.txt"),
		plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "see ~/.icebath/profiles/default/cache/spillover/out-2.txt"),
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "short", Sent: `full text in C:\Users\u\.icebath\cache\spillover\out-3.txt`},
		plainMessage(sessionsv1.Role_ROLE_ASSISTANT, `{"text": "C:\\Users\\u\\cache\\spillover\\out-4.txt"}`),
		plainMessage(sessionsv1.Role_ROLE_USER, "/tmp/icebath-results/sandbox.txt, cache/terminal-output/out-9.log and the word spillover alone"),
		plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "spillover/a.txt then spillover/b.log."),
		plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "spillover/unseen.txt"))
	fencedExec(t, st, `UPDATE messages SET model_only = 1, display_kind = 'hidden', active = 0 WHERE content = 'spillover/unseen.txt'`)
	spillAppend(t, st, child, plainMessage(sessionsv1.Role_ROLE_USER, "spillover/child.txt"))
	spillAppend(t, st, keep, plainMessage(sessionsv1.Role_ROLE_USER, "spillover/keep.txt"))
	if got := spillRecorded(t, st); len(got) != 0 {
		t.Fatalf("the store holds the spill candidates %v before any delete", got)
	}
	removed, err := st.Delete(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{root, child}; !sameIDs(removed, want) {
		t.Fatalf("Delete() removed %v, want %v", removed, want)
	}
	want := []string{"a.txt", "b.log.", "child.txt", "out-1.txt", "out-2.txt", "out-3.txt", "out-4.txt", "unseen.txt"}
	if got := spillRecorded(t, st); !slices.Equal(got, want) {
		t.Fatalf("the delete recorded %v, want %v", got, want)
	}
	again := authoritySession(t, st)
	spillAppend(t, st, again, plainMessage(sessionsv1.Role_ROLE_USER, "spillover/out-1.txt again"))
	if _, err := st.Delete(ctx, again); err != nil {
		t.Fatal(err)
	}
	if got := spillRecorded(t, st); !slices.Equal(got, want) {
		t.Fatalf("a later delete naming a recorded result left %v, want %v", got, want)
	}
}

// A delete that the store still matches records the saved results of what it removes, one whose check fails deletes nothing and records
// nothing, and a delete refused for live work records nothing either, because the record shares the write that rolls back
func TestOnlyACommittedDeleteRecordsSavedResults(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	checked, busy := authoritySession(t, st), authoritySession(t, st)
	spillAppend(t, st, checked, plainMessage(sessionsv1.Role_ROLE_USER, "spillover/checked.txt"))
	spillAppend(t, st, busy, plainMessage(sessionsv1.Role_ROLE_USER, "spillover/busy.txt"))
	if removed, err := st.DeleteChecked(ctx, checked, sessions.DeleteCheck{Targets: []string{"another"}}); err != nil || len(removed) != 0 {
		t.Fatalf("DeleteChecked() with other targets = %v, %v", removed, err)
	}
	if got := spillRecorded(t, st); len(got) != 0 {
		t.Fatalf("a delete that removed nothing recorded %v", got)
	}
	ledgerInsert(t, st, "busy-input", busy, "[]", "queued", "", nil, nil)
	_, err := st.Delete(ctx, busy)
	refusedWith(t, err, fault.ReasonSessionBusy, "a delete of a session with a queued input")
	if got := spillRecorded(t, st); len(got) != 0 {
		t.Fatalf("a refused delete recorded %v", got)
	}
	if removed, err := st.DeleteChecked(ctx, checked, sessions.DeleteCheck{}); err != nil || !slices.Equal(removed, []string{checked}) {
		t.Fatalf("DeleteChecked() = %v, %v", removed, err)
	}
	if got := spillRecorded(t, st); !slices.Equal(got, []string{"checked.txt"}) {
		t.Fatalf("the checked delete recorded %v", got)
	}
}

// A profile delete records the saved results of every session it removes, named in the text of a row and in the text sent for it, and
// the sessions of another profile record nothing (upstream test_spillover_retirement_contract.py
// test_a_bulk_delete_records_the_archives_of_the_sessions_it_removes)
func TestProfileDeleteRecordsTheSavedResultsOfItsSessions(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	first, second, kept := besideSession(t, st, "work", ""), besideSession(t, st, "work", ""), authoritySession(t, st)
	spillAppend(t, st, first, plainMessage(sessionsv1.Role_ROLE_USER, "spillover/many-1.txt"))
	spillAppend(t, st, second, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "short", Sent: "spillover/many-2.txt"})
	spillAppend(t, st, kept, plainMessage(sessionsv1.Role_ROLE_USER, "spillover/many-3.txt"))
	if err := st.Clear(t.Context(), "work"); err != nil {
		t.Fatal(err)
	}
	if got := spillRecorded(t, st); !slices.Equal(got, []string{"many-1.txt", "many-2.txt"}) {
		t.Fatalf("the profile delete recorded %v", got)
	}
}

// The write of a sweep records the saved results of the sessions it removes and nothing of the ones it leaves, and the delete command of
// the runtime authority records those of its targets inside its write (upstream test_spillover_retirement_contract.py
// test_a_prune_records_the_archives_of_the_ended_sessions_it_removes and test_a_runtime_delete_records_the_archives_of_its_targets)
func TestSweepsAndRuntimeDeletesRecordSavedResults(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	old, open, commanded := authoritySession(t, st), authoritySession(t, st), authoritySession(t, st)
	spillAppend(t, st, old, plainMessage(sessionsv1.Role_ROLE_USER, "spillover/old.txt"))
	spillAppend(t, st, open, plainMessage(sessionsv1.Role_ROLE_USER, "spillover/open.txt"))
	spillAppend(t, st, commanded, plainMessage(sessionsv1.Role_ROLE_USER, "spillover/mut.txt"))
	retiringIn(t, st, func(tx *sql.Tx) error {
		swept, err := retirePrunable(ctx, tx, []string{old}, "", nil)
		if err != nil {
			return err
		}
		return deleteRows(ctx, tx, swept)
	})
	if got := spillRecorded(t, st); !slices.Equal(got, []string{"old.txt"}) {
		t.Fatalf("the sweep recorded %v", got)
	}
	retiringIn(t, st, func(tx *sql.Tx) error {
		_, err := st.deleteInTransaction(ctx, tx, commanded, "", false, nil)
		return err
	})
	if got := spillRecorded(t, st); !slices.Equal(got, []string{"mut.txt", "old.txt"}) {
		t.Fatalf("the runtime delete left %v", got)
	}
}

// The names the messages point at are read from every row of the store: each session of each profile, in the text of a row or in the
// text sent for it, and rows of every visibility, a rewound row, a folded one, one only the model reads and a hidden one alike. A row
// without a pointer and the bare folder word give nothing, and a store with no message gives no name (upstream
// test_message_verbs_contract.py test_has_any_message_and_spillover_reference_rows_read_the_whole_scope; defect 7.12)
func TestSpillReferencesReadEveryRow(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	if got, err := st.SpillReferences(ctx); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("SpillReferences() of an empty store = %v, %v", got, err)
	}
	home, moved := authoritySession(t, st), besideSession(t, st, "work", "")
	spillAppend(t, st, home,
		plainMessage(sessionsv1.Role_ROLE_USER, "see /tmp/spillover/abc.txt"),
		plainMessage(sessionsv1.Role_ROLE_USER, "nothing to see"),
		plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "spillover/rewound.txt"),
		plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "spillover/folded.txt"),
		plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "spillover/model.txt"),
		plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "spillover/hidden.txt"))
	spillAppend(t, st, moved,
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "short", Sent: "full text in spillover/def.txt"},
		plainMessage(sessionsv1.Role_ROLE_USER, "spillover again"))
	fencedExec(t, st, `UPDATE messages SET active = 0, compacted = 0 WHERE content = 'spillover/rewound.txt'`)
	fencedExec(t, st, `UPDATE messages SET active = 0, compacted = 1 WHERE content = 'spillover/folded.txt'`)
	fencedExec(t, st, `UPDATE messages SET model_only = 1 WHERE content = 'spillover/model.txt'`)
	fencedExec(t, st, `UPDATE messages SET display_kind = 'hidden' WHERE content = 'spillover/hidden.txt'`)
	got, err := st.SpillReferences(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"abc.txt", "def.txt", "folded.txt", "hidden.txt", "model.txt", "rewound.txt"}
	if names := slices.Sorted(maps.Keys(got)); !slices.Equal(names, want) || !got["abc.txt"] {
		t.Fatalf("SpillReferences() = %v, want %v", names, want)
	}
}

// The names are read from every row that points at a saved result, with no cap on the rows (upstream test_message_verbs_contract.py
// test_spillover_reference_rows_have_no_row_cap and test_message_reference_reads.py
// test_spillover_reference_rows_stream_every_referencing_row)
func TestSpillReferencesHaveNoRowCap(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	session := authoritySession(t, st)
	spillAppend(t, st, session, plainMessage(sessionsv1.Role_ROLE_USER, "nothing to see"))
	fencedExec(t, st, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 20002)
		INSERT INTO messages (session_id, role, content, timestamp, message_uid) SELECT ?, 'tool', 'spillover/bulk-' || i || '.txt', 0, 'bulk-' || i
		FROM n`, session)
	got, err := st.SpillReferences(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 20002 || !got["bulk-1.txt"] || !got["bulk-20002.txt"] {
		t.Fatalf("SpillReferences() read %d names, want 20002", len(got))
	}
}

// The spill candidates read back by their keys with the names they store, a value that is not JSON text naming no file, and a key that
// is a SHA-256 digest in hex as a name stays apart from the media candidate with that key. Forgetting takes the spill candidates with the
// keys and leaves a media candidate, a key no candidate has and every other spill candidate
func TestRetiredSpillAndForgetSpill(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	digest := strings.Repeat("a", 64)
	fencedExec(t, st, `INSERT INTO retired_media (key, kind, value_json) VALUES (?, 'media', '{"path": "/media/a.png"}')`, digest)
	session := authoritySession(t, st)
	spillAppend(t, st, session, plainMessage(sessionsv1.Role_ROLE_USER, "spillover/x.txt and spillover/"+digest))
	if _, err := st.Delete(ctx, session); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `INSERT INTO retired_media (key, kind, value_json) VALUES ('spill-1.txt', 'spillover', '"spill-1.txt"'),
		('cache/spillover/odd', 'spillover', '42')`)
	retired, err := st.RetiredSpill(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{spillKeyPrefix + "x.txt": "x.txt", spillKeyPrefix + digest: digest, "spill-1.txt": "spill-1.txt",
		"cache/spillover/odd": ""}
	if !maps.Equal(retired, want) {
		t.Fatalf("RetiredSpill() = %v, want %v", retired, want)
	}
	if err := st.ForgetSpill(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.ForgetSpill(ctx, []string{digest, "absent", spillKeyPrefix + "x.txt", "spill-1.txt", "cache/spillover/odd"}); err != nil {
		t.Fatal(err)
	}
	if retired, err = st.RetiredSpill(ctx); err != nil || !maps.Equal(retired, map[string]string{spillKeyPrefix + digest: digest}) {
		t.Fatalf("RetiredSpill() after ForgetSpill() = %v, %v", retired, err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM retired_media WHERE key = ? AND kind = 'media'`, digest); n != 1 {
		t.Fatalf("ForgetSpill() took the media candidate under the key it was given")
	}
}
