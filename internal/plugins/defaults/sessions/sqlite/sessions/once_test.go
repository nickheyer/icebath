package sessions

import (
	"errors"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// onceStored runs AppendOnce and fails the test on an error
func onceStored(t *testing.T, st *store, id, key, text string) (int64, bool) {
	t.Helper()
	row, stored, err := st.AppendOnce(t.Context(), id, key, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text, Display: "hidden"})
	if err != nil {
		t.Fatal(err)
	}
	return row, stored
}

// A detached result lands once per key as a user row that keeps its key: a replay with other text returns the first row, also after the
// row was rewound, and the session counts the one row. An empty key is refused (upstream test_message_verbs_contract.py:78 and
// test_reference_message_parity.py:75)
func TestAppendOnceStoresAResultOnce(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t)
	key, err := sessions.DeliveryKey("task-1", "")
	if err != nil {
		t.Fatal(err)
	}
	first, stored := onceStored(t, st, id, key, "done")
	if first == 0 || !stored {
		t.Fatalf("the first delivery answered %d, %v", first, stored)
	}
	if again, stored := onceStored(t, st, id, key, "done, said again"); again != first || stored {
		t.Fatalf("the replay answered %d, %v, want %d", again, stored, first)
	}
	rows := pruneRows(t, st, id, sessions.All)
	if len(rows) != 1 || rows[0].GetRole() != sessionsv1.Role_ROLE_USER || rows[0].GetOnce() != key || rows[0].GetText() != "done" ||
		rows[0].GetDisplay() != "hidden" {
		t.Fatalf("the session stores %v", rows)
	}
	if n := readCount(t, st, `SELECT message_count FROM sessions WHERE id = ?`, id); n != 1 {
		t.Errorf("the session counts %d messages, want 1", n)
	}
	if _, err := st.Deactivate(t.Context(), id, first); err != nil {
		t.Fatal(err)
	}
	if again, stored := onceStored(t, st, id, key, "done"); again != first || stored {
		t.Errorf("a replay over the rewound row answered %d, %v", again, stored)
	}
	note, err := sessions.CompletionKey("adm-1")
	if err != nil {
		t.Fatal(err)
	}
	if row, stored := onceStored(t, st, id, note, "finished"); row == first || !stored {
		t.Errorf("a completion note answered %d, %v", row, stored)
	}
	if _, _, err := st.AppendOnce(t.Context(), id, "", &sessionsv1.Message{Text: "x"}); err == nil {
		t.Error("an empty key was accepted")
	} else if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams {
		t.Errorf("an empty key refused with %v", err)
	}
	if _, _, err := st.AppendOnce(t.Context(), "missing", key+"x", &sessionsv1.Message{Text: "x"}); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("a missing session answered %v", err)
	}
}

// A continuation finds the result its parent stored before the summary, and a new result for the closed parent refuses with the tip and
// writes nothing to either session (upstream test_message_verbs_contract.py:78 and test_reference_message_parity.py:98)
func TestAppendOnceLooksOverTheCompressionLineage(t *testing.T) {
	t.Parallel()
	st, parent := pruneOwned(t)
	key, err := sessions.CompletionKey("adm-2")
	if err != nil {
		t.Fatal(err)
	}
	first, _ := onceStored(t, st, parent, key, "finished")
	child, err := st.Create(t.Context(), &sessionsv1.Session{Profile: "default", Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	pruneExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, parent)
	pruneExec(t, st, `UPDATE sessions SET parent_session_id = ?, relation = ? WHERE id = ?`, parent, sessions.RelationContinuation, child.GetId())
	if row, stored := onceStored(t, st, child.GetId(), key, "finished again"); row != first || stored {
		t.Fatalf("the continuation answered %d, %v, want the parent's row %d", row, stored, first)
	}
	if row, stored := onceStored(t, st, parent, key, "finished"); row != first || stored {
		t.Fatalf("a replay into the closed parent answered %d, %v", row, stored)
	}
	other, err := sessions.CompletionKey("adm-3")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = st.AppendOnce(t.Context(), parent, other, &sessionsv1.Message{Text: "new"})
	var closed *fault.CompressionClosed
	if !errors.As(err, &closed) || closed.Session != parent || closed.Tip != child.GetId() {
		t.Fatalf("a new result for the closed parent answered %v", err)
	}
	if n := mendRowCount(t, st, parent) + mendRowCount(t, st, child.GetId()); n != 1 {
		t.Errorf("the lineage stores %d rows, want 1", n)
	}
}

// A summary ended a session only when the session has an end time with that reason (upstream _ended_by_compression): a session that names
// the reason without an end time, as an import of a transcript without an end leaves it, takes a new result, while the same reason with an
// end time refuses with the tip and writes nothing
func TestAppendOnceTakesASummaryEndWithoutATime(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t)
	key, err := sessions.CompletionKey("adm-untimed")
	if err != nil {
		t.Fatal(err)
	}
	pruneExec(t, st, `UPDATE sessions SET ended_at = NULL, end_reason = ? WHERE id = ?`, sessions.EndCompression, id)
	row, stored, err := st.AppendOnce(t.Context(), id, key, &sessionsv1.Message{Text: "finished"})
	if err != nil || row == 0 || !stored {
		t.Fatalf("a result for a session whose summary end has no time answered %d, %v, %v", row, stored, err)
	}
	pruneExec(t, st, `UPDATE sessions SET ended_at = 1 WHERE id = ?`, id)
	later, err := sessions.CompletionKey("adm-timed")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = st.AppendOnce(t.Context(), id, later, &sessionsv1.Message{Text: "later"})
	var closed *fault.CompressionClosed
	if !errors.As(err, &closed) || closed.Session != id || closed.Tip != id {
		t.Fatalf("a result for a session a summary ended answered %v", err)
	}
	if n := mendRowCount(t, st, id); n != 1 {
		t.Errorf("the session stores %d rows, want 1", n)
	}
}

// A new result refuses with a lost turn lease while a live turn lease is held on the conversation or a live process runs a turn on an
// input of the session, and a replay is still answered. Once the turn ends the result is stored (upstream test_message_verbs_contract.py:97)
func TestAppendOnceWaitsForARunningTurn(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id := pruneOwned(t)
	key, err := sessions.DeliveryKey("task-2", "notice")
	if err != nil {
		t.Fatal(err)
	}
	first, _ := onceStored(t, st, id, key, "early")
	if won, err := (coordination{st}).TryTurnLease(ctx, id, "live", time.Minute, 0); err != nil || !won {
		t.Fatalf("TryTurnLease = %v, %v", won, err)
	}
	fresh := func() error {
		_, _, err := st.AppendOnce(ctx, id, key+"-later", &sessionsv1.Message{Text: "later"})
		return err
	}
	if err := fresh(); !errors.Is(err, fault.ErrTurnLeaseLost) {
		t.Fatalf("a new result under a turn lease answered %v", err)
	}
	if row, stored := onceStored(t, st, id, key, "early"); row != first || stored {
		t.Fatalf("a replay under a turn lease answered %d, %v", row, stored)
	}
	pruneExec(t, st, `DELETE FROM session_turn_leases`)
	pruneExec(t, st, `INSERT INTO runtime_epochs (holder, instance, began_at) SELECT ?1, 'test', 0
		WHERE NOT EXISTS (SELECT 1 FROM runtime_epochs WHERE holder = ?1 AND retired_at IS NULL)`, st.self())
	pruneExec(t, st, `INSERT INTO admissions (admission_id, request_id, principal_id, session_id, lineage_json, payload_json, payload_digest, intent,
		status, owner_epoch, generation, created_at) SELECT 'adm-run', 'req', 'local:test', ?, '[]', '{}', 'digest', 'queue', 'started', epoch, 1, 0
		FROM runtime_epochs WHERE holder = ? AND retired_at IS NULL`, id, st.self())
	if err := fresh(); !errors.Is(err, fault.ErrTurnLeaseLost) {
		t.Fatalf("a new result while a turn runs answered %v", err)
	}
	pruneExec(t, st, `UPDATE runtime_epochs SET retired_at = 1 WHERE holder = ?`, st.self())
	if err := fresh(); err != nil {
		t.Fatalf("a new result after the turn's process retired answered %v", err)
	}
	if n := mendRowCount(t, st, id); n != 2 {
		t.Errorf("the session stores %d rows, want 2", n)
	}
}
