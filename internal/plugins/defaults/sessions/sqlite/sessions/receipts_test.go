package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Execution ID and adoption secret shared by receipt stream tests.
const (
	streamExecution = "exec-1"
	streamSecret    = "adoption-secret-0123456789abcdef"
)

// streamRig sets up a test store, owned session, epoch, and registered execution
// with receipt-backed test operations that count invocations to verify replay idempotency.
type streamRig struct {
	t       *testing.T
	st      *store
	epoch   authority.Epoch
	session string
	runs    map[string]int
	ops     map[string]operation
}

// newStreamRig opens a test store in dir and initializes a streamRig.
func newStreamRig(t *testing.T, dir string) *streamRig {
	t.Helper()
	st, _ := openTestStore(t, dir)
	r := &streamRig{t: t, st: st, runs: map[string]int{}}
	r.session = authoritySession(t, st)
	r.epoch = begunEpoch(t, st, "streams")
	if _, err := (executions{st}).Register(t.Context(), r.epoch, streamExecution, r.session, 0, workers.KindCompute, streamSecret,
		false); err != nil {
		t.Fatalf("Register() = %v", err)
	}
	// Publish operation that reassigns the execution to the payload's child session and records the move.
	publish := func(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
		r.runs["test.publish"]++
		child := jsonx.Text(payload.Value("child"))
		if _, err := tx.ExecContext(ctx, `UPDATE worker_executions SET session_id = ? WHERE execution_id = ?`, child, streamExecution); err != nil {
			return nil, err
		}
		return map[string]any{"value": nil, workers.AssignmentKey: map[string]any{"parent": session, "session_id": child}}, nil
	}
	r.ops = map[string]operation{
		// Mutating operation inserting a session note.
		"test.note": func(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
			r.runs["test.note"]++
			text := jsonx.Text(payload.Value("text"))
			if _, err := tx.ExecContext(ctx, `INSERT INTO session_notes (session_id, text, created_at) VALUES (?, ?, 1)`, session, text); err != nil {
				return nil, err
			}
			return map[string]any{"value": text}, nil
		},
		// Read-only transcript query returning no database changes.
		"test.read": func(_ context.Context, _ *sql.Tx, _ string, payload *jsonx.Object) (any, error) {
			r.runs["test.read"]++
			return map[string]any{"messages": []any{jsonx.Text(payload.Value("text"))}}, nil
		},
		// Read-only session row lookup.
		"test.view": func(_ context.Context, _ *sql.Tx, session string, _ *jsonx.Object) (any, error) {
			r.runs["test.view"]++
			return map[string]any{"session": map[string]any{"id": session}}, nil
		},
		// No-op update matching the session row without changing column values.
		"test.touch": func(ctx context.Context, tx *sql.Tx, session string, _ *jsonx.Object) (any, error) {
			r.runs["test.touch"]++
			_, err := tx.ExecContext(ctx, `UPDATE sessions SET title = title WHERE id = ?`, session)
			return map[string]any{"value": nil}, err
		},
		// Update matching zero rows (simulating a stale lease renewal).
		"test.miss": func(ctx context.Context, tx *sql.Tx, _ string, _ *jsonx.Object) (any, error) {
			r.runs["test.miss"]++
			_, err := tx.ExecContext(ctx, `UPDATE sessions SET title = title WHERE id = ''`)
			return map[string]any{"value": false}, err
		},
		// Insert-then-refuse operation verifying rollback atomicity.
		"test.refuse": func(ctx context.Context, tx *sql.Tx, session string, _ *jsonx.Object) (any, error) {
			r.runs["test.refuse"]++
			if _, err := tx.ExecContext(ctx, `INSERT INTO session_notes (session_id, text, created_at) VALUES (?, 'refused', 1)`, session); err != nil {
				return nil, err
			}
			return nil, fault.Refuse(fault.ReasonInvalidParams, "payload", "operation rejected payload")
		},
		// Publication handler registered under both test and production names for receipt target tests.
		"test.publish":               publish,
		workers.OpCompressionPublish: publish,
		workers.OpFinish:             finishExecution,
	}
	return r
}

// at builds a worker Ident for streamExecution on the rig's session and epoch at sequence.
func (r *streamRig) at(sequence int64) workers.Ident {
	return workers.Ident{Epoch: r.epoch, Execution: streamExecution, Session: r.session, Sequence: sequence}
}

// write executes operation with raw JSON payload through the receipt store.
func (r *streamRig) write(operation, payload string, at workers.Ident) (json.RawMessage, error) {
	return r.st.receipt(r.t.Context(), at, operation, json.RawMessage(payload), r.ops)
}

// wrote runs write and fails the test if an error occurs.
func (r *streamRig) wrote(operation, payload string, at workers.Ident) string {
	r.t.Helper()
	answer, err := r.write(operation, payload, at)
	if err != nil {
		r.t.Fatalf("%s seq=%d exec=%s failed: %v", operation, at.Sequence, at.Execution, err)
	}
	return string(answer)
}

// refused asserts that write fails with the expected fault reason.
func (r *streamRig) refused(reason, operation, payload string, at workers.Ident) {
	r.t.Helper()
	answer, err := r.write(operation, payload, at)
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != reason {
		r.t.Fatalf("%s seq=%d exec=%s returned %s, %v, want %s refusal", operation, at.Sequence, at.Execution, answer, err, reason)
	}
}

// notes returns the number of session_notes stored for the rig's session.
func (r *streamRig) notes() int {
	r.t.Helper()
	return readCount(r.t, r.st, `SELECT COUNT(*) FROM session_notes WHERE session_id = ?`, r.session)
}

// revision returns the runtime_revision of session.
func (r *streamRig) revision(session string) int {
	r.t.Helper()
	return readCount(r.t, r.st, `SELECT runtime_revision FROM sessions WHERE id = ?`, session)
}

// sequence returns the execution's current last_sequence.
func (r *streamRig) sequence(execution string) int {
	r.t.Helper()
	return readCount(r.t, r.st, `SELECT last_sequence FROM worker_executions WHERE execution_id = ?`, execution)
}

// status returns the execution's stored status string.
func (r *streamRig) status(execution string) string {
	r.t.Helper()
	return fencedText(r.t, r.st, `SELECT status FROM worker_executions WHERE execution_id = ?`, execution)
}

// stored returns the receipt result_json at execution and sequence.
func (r *streamRig) stored(execution string, sequence int) string {
	r.t.Helper()
	return fencedText(r.t, r.st, `SELECT result_json FROM worker_receipts WHERE execution_id = ? AND sequence = ?`, execution, sequence)
}

// origin queries ClaimOrigin for execution and session.
func (r *streamRig) origin(execution, session string) string {
	r.t.Helper()
	var reads workers.Receipts = executions{r.st}
	origin, err := reads.ClaimOrigin(r.t.Context(), execution, session)
	if err != nil {
		r.t.Fatalf("ClaimOrigin(%q, %q) = %v", execution, session, err)
	}
	return origin
}

// target invokes PublicationTarget on the execution receipt reader.
func (r *streamRig) target(at workers.Ident, operation, payload string) (string, error) {
	var reads workers.Receipts = executions{r.st}
	return reads.PublicationTarget(r.t.Context(), at, operation, json.RawMessage(payload))
}

// targeted asserts that PublicationTarget resolves to want without error.
func (r *streamRig) targeted(want string, at workers.Ident, operation, payload string) {
	r.t.Helper()
	if got, err := r.target(at, operation, payload); err != nil || got != want {
		r.t.Fatalf("PublicationTarget(%s, seq=%d, session=%s) = %q, %v, want %q", operation, at.Sequence, at.Session, got, err, want)
	}
}

// publishedRig returns a streamRig running a note write at seq 1 and publishing to a new child at seq 2.
func publishedRig(t *testing.T) (*streamRig, string, string) {
	t.Helper()
	r := newStreamRig(t, t.TempDir())
	child := authoritySession(t, r.st)
	publication := `{"child":"` + child + `"}`
	r.wrote("test.note", `{"text":"usage"}`, r.at(1))
	r.wrote(workers.OpCompressionPublish, publication, r.at(2))
	return r, child, publication
}

// streamExecute inserts a worker_executions row with the specified kind, status, and epoch at generation 0.
func streamExecute(t *testing.T, st *store, id, session, kind, status string, epoch authority.Epoch) {
	t.Helper()
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES (?, ?, ?, ?, 0, ?, 'digest')`, id, session, kind, int64(epoch), status)
}

// streamHeard drains all queued session change notifications currently available on changes.
func streamHeard(changes <-chan []string) []string {
	var heard []string
	for {
		select {
		case ids := <-changes:
			heard = append(heard, ids...)
		default:
			return heard
		}
	}
}

// Each sequence runs once, exact retries (even reformatted or after reopen) replay the cached answer,
// and mismatched payloads fail with admission_conflict.
func TestReceiptAnswersEachSequenceOnceAcrossReopen(t *testing.T) {
	t.Parallel()
	r := newStreamRig(t, t.TempDir())
	first := r.wrote("test.note", `{"text":"durable"}`, r.at(1))
	if first != `{"value":"durable"}` {
		t.Fatalf("first write returned %s", first)
	}
	if again := r.wrote("test.note", `{"text":"durable"}`, r.at(1)); again != first {
		t.Fatalf("retry returned %s, want %s", again, first)
	}
	if err := r.st.LetGo(); err != nil {
		t.Fatal(err)
	}
	if again := r.wrote("test.note", `{ "text" : "durable" }`, r.at(1)); again != first {
		t.Fatalf("retry after reopen returned %s, want %s", again, first)
	}
	r.refused(fault.ReasonAdmissionConflict, "test.note", `{"text":"tampered"}`, r.at(1))
	if runs, notes, sequence := r.runs["test.note"], r.notes(), r.sequence(streamExecution); runs != 1 || notes != 1 || sequence != 1 {
		t.Fatalf("after retries: runs=%d notes=%d seq=%d, want 1 each", runs, notes,
			sequence)
	}
	r.wrote("test.note", `{"text":"next"}`, r.at(2))
	if notes, sequence, status := r.notes(), r.sequence(streamExecution), r.status(streamExecution); notes != 2 || sequence != 2 ||
		status != string(workers.StatusRunning) {
		t.Fatalf("after seq 2: notes=%d seq=%d status=%s, want 2, 2, running", notes,
			sequence, status)
	}
}

// Verify invalid parameters reject ahead of epoch checks, sequences must increment by 1,
// and operation errors roll back side effects without consuming a sequence number.
func TestReceiptRefusesBeforeTheStoreAndLeavesNoGaps(t *testing.T) {
	t.Parallel()
	r := newStreamRig(t, t.TempDir())
	stale := r.at(1)
	stale.Epoch = 99
	for _, sequence := range []int64{0, -1} {
		at := stale
		at.Sequence = sequence
		r.refused(fault.ReasonInvalidParams, "test.note", `{"text":"x"}`, at)
	}
	for _, payload := range []string{``, `{`, `[1]`, `"text"`, `null`, `{"text":NaN}`, `{"text":"x"} {}`,
		`{"text":"` + strings.Repeat("x", workers.MaxPayload) + `"}`} {
		r.refused(fault.ReasonInvalidParams, "test.note", payload, stale)
	}
	for _, retired := range []string{"session.context", "turn.release", "compression.lock.release"} {
		r.refused(fault.ReasonInvalidParams, retired, `{}`, stale)
	}
	r.refused(fault.ReasonInvalidParams, "test.note", `{"text":"skipped"}`, r.at(2))
	revision := r.revision(r.session)
	r.refused(fault.ReasonInvalidParams, "test.refuse", `{}`, r.at(1))
	if notes, sequence, now := r.notes(), r.sequence(streamExecution), r.revision(r.session); notes != 0 || sequence != 0 || now != revision {
		t.Fatalf("refused writes left notes=%d seq=%d revision=%d, want 0, 0, %d", notes, sequence, now, revision)
	}
	r.wrote("test.note", `{"text":"first"}`, r.at(1))
	r.refused(fault.ReasonInvalidParams, "test.note", `{"text":"skipped"}`, r.at(3))
	r.wrote("test.note", `{"text":"second"}`, r.at(2))
	if places := fencedText(t, r.st, `SELECT group_concat(sequence, ',') FROM (SELECT sequence FROM worker_receipts WHERE execution_id = ?
		ORDER BY sequence)`, streamExecution); places != "1,2" {
		t.Fatalf("stored receipt sequences = %s, want 1,2", places)
	}
}

// Verify stale/foreign epochs and unadopted new epochs fail with stale_epoch until Adopt transfers ownership.
func TestReceiptFencesTheEpochBothWays(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	r := newStreamRig(t, dir)
	other, _ := openTestStore(t, dir)
	theirs := begunEpoch(t, other, "other")
	foreign := r.at(1)
	foreign.Epoch = theirs
	_, err := r.write("test.note", `{"text":"x"}`, foreign)
	staleEpoch(t, err, "write using foreign store epoch")
	_, err = other.receipt(t.Context(), foreign, "test.note", json.RawMessage(`{"text":"x"}`), r.ops)
	staleEpoch(t, err, "cross-process write on execution owned elsewhere")
	rotated := begunEpoch(t, r.st, "rotated")
	_, err = r.write("test.note", `{"text":"old epoch"}`, r.at(1))
	staleEpoch(t, err, "write using superseded epoch")
	ahead := r.at(1)
	ahead.Epoch = rotated
	_, err = r.write("test.note", `{"text":"unadopted"}`, ahead)
	staleEpoch(t, err, "write on new epoch before adoption")
	if notes, status := r.notes(), r.status(streamExecution); notes != 0 || status != string(workers.StatusUnknown) {
		t.Fatalf("fenced writes left notes=%d status=%s, want 0 and unknown", notes, status)
	}
	record, err := executions{r.st}.Adopt(t.Context(), rotated, streamExecution, r.session, 0, streamSecret)
	if err != nil || record.Status != workers.StatusRunning || record.Epoch != rotated {
		t.Fatalf("Adopt() = %+v, %v, want running under epoch %d", record, err, rotated)
	}
	r.wrote("test.note", `{"text":"adopted"}`, ahead)
	late := r.at(2)
	_, err = r.write("test.note", `{"text":"late"}`, late)
	staleEpoch(t, err, "write on prior epoch after adoption")
	if notes := r.notes(); notes != 1 {
		t.Fatalf("session has %d notes, want 1", notes)
	}
}

// Verify advancing runtime_generation rejects earlier executions with stale_generation until they terminate.
func TestReceiptFencesTheTurnGeneration(t *testing.T) {
	t.Parallel()
	r := newStreamRig(t, t.TempDir())
	ctx := t.Context()
	r.wrote("test.note", `{"text":"early"}`, r.at(1))
	fencedExec(t, r.st, `UPDATE sessions SET runtime_generation = 1 WHERE id = ?`, r.session)
	revision := r.revision(r.session)
	r.refused(fault.ReasonStaleGeneration, "test.note", `{"text":"late"}`, r.at(2))
	r.refused(fault.ReasonStaleGeneration, "test.note", `{"text":"early"}`, r.at(1))
	named := r.at(2)
	named.Generation = 1
	r.refused(fault.ReasonStaleGeneration, "test.note", `{"text":"late"}`, named)
	if notes, sequence, now := r.notes(), r.sequence(streamExecution), r.revision(r.session); notes != 1 || sequence != 1 || now != revision {
		t.Fatalf("stale generation writes left notes=%d seq=%d revision=%d, want 1, 1, %d", notes, sequence, now, revision)
	}
	facet := executions{r.st}
	_, err := facet.Register(ctx, r.epoch, "exec-2", r.session, 1, workers.KindCompute, streamSecret, false)
	refusedWith(t, err, fault.ReasonStaleGeneration, "registration while prior turn execution is live")
	if err := r.st.write(ctx, func(tx *sql.Tx) error { return endExecution(ctx, tx, streamExecution) }); err != nil {
		t.Fatal(err)
	}
	if _, err := facet.Register(ctx, r.epoch, "exec-2", r.session, 1, workers.KindCompute, streamSecret, false); err != nil {
		t.Fatalf("new turn registration failed: %v", err)
	}
	r.wrote("test.note", `{"text":"new turn"}`, workers.Ident{Epoch: r.epoch, Execution: "exec-2", Session: r.session, Generation: 1,
		Sequence: 1})
}

// Verify missing, cross-session, and stale-generation assignment checks evaluate ahead of epoch ownership checks.
func TestReceiptAssignmentAnswersBeforeTheOwnerEpoch(t *testing.T) {
	t.Parallel()
	r := newStreamRig(t, t.TempDir())
	elsewhere := authoritySession(t, r.st)
	assigned := func(epoch authority.Epoch) {
		t.Helper()
		ghost := r.at(1)
		ghost.Epoch, ghost.Execution = epoch, "ghost"
		r.refused(fault.ReasonNotFound, "test.note", `{"text":"x"}`, ghost)
		moved := r.at(1)
		moved.Epoch, moved.Session = epoch, elsewhere
		r.refused(fault.ReasonPermissionDenied, "test.note", `{"text":"x"}`, moved)
		turned := r.at(1)
		turned.Epoch, turned.Generation = epoch, 1
		r.refused(fault.ReasonStaleGeneration, "test.note", `{"text":"x"}`, turned)
	}
	assigned(r.epoch)
	assigned(begunEpoch(t, r.st, "rotated"))
	if notes, sequence := r.notes(), r.sequence(streamExecution); notes != 0 || sequence != 0 {
		t.Fatalf("refused writes left notes=%d seq=%d", notes, sequence)
	}
}

// Verify committed mutation receipts replay after execution.finish while mismatched retries conflict
// and new sequences fail with stale_generation without closing the session.
func TestReceiptReplayPrecedesTheTerminalRefusal(t *testing.T) {
	t.Parallel()
	r := newStreamRig(t, t.TempDir())
	first := r.wrote("test.note", `{"text":"kept"}`, r.at(1))
	r.refused(fault.ReasonInvalidParams, workers.OpFinish, `{"x":1}`, r.at(2))
	finished := r.wrote(workers.OpFinish, `{}`, r.at(2))
	if finished != `{"status":"terminal"}` {
		t.Fatalf("finish returned %s", finished)
	}
	if status := r.status(streamExecution); status != string(workers.StatusTerminal) {
		t.Fatalf("finished execution status = %s", status)
	}
	if again := r.wrote("test.note", `{"text":"kept"}`, r.at(1)); again != first {
		t.Fatalf("post-finish replay returned %s, want %s", again, first)
	}
	r.refused(fault.ReasonAdmissionConflict, "test.note", `{"text":"changed"}`, r.at(1))
	r.refused(fault.ReasonStaleGeneration, "test.note", `{"text":"late"}`, r.at(3))
	if again := r.wrote(workers.OpFinish, `{}`, r.at(2)); again != finished {
		t.Fatalf("finish replay returned %s, want %s", again, finished)
	}
	if runs, notes := r.runs["test.note"], r.notes(); runs != 1 || notes != 1 {
		t.Fatalf("runs=%d notes=%d, want 1 each", runs, notes)
	}
	// Finished execution retains its session link while LiveWorker returns false and the session stays open.
	facet := executions{r.st}
	if at, err := facet.ExecutionSession(t.Context(), streamExecution); err != nil || at != r.session {
		t.Fatalf("ExecutionSession = %q, %v, want %s", at, err, r.session)
	}
	if live, err := facet.LiveWorker(t.Context()); err != nil || live {
		t.Fatalf("LiveWorker = %v, %v, want false", live, err)
	}
	if ended := fencedText(t, r.st, `SELECT COALESCE(ended_at, '') FROM sessions WHERE id = ?`, r.session); ended != "" {
		t.Fatalf("finish closed session at %s", ended)
	}
}

// execution.finish retires read receipts (preserving digests), retains mutation receipts replayable,
// and terminates live descendant executions without touching unrelated executions.
func TestFinishRetiresReadReceiptsAndLiveDescendants(t *testing.T) {
	t.Parallel()
	r := newStreamRig(t, t.TempDir())
	child, sibling := streamExecution+workers.ChildSeparator+"aa", streamExecution+"0"
	childSession, siblingSession := authoritySession(t, r.st), authoritySession(t, r.st)
	streamExecute(t, r.st, child, childSession, "child", "running", r.epoch)
	streamExecute(t, r.st, sibling, siblingSession, "compute", "running", r.epoch)
	fencedExec(t, r.st, `INSERT INTO worker_receipts (execution_id, sequence, payload_digest, result_json) VALUES (?, 1, 'd', '{"messages":[]}')`,
		child)
	view := r.wrote("test.view", `{}`, r.at(1))
	if view != `{"session":{"id":"`+r.session+`"}}` {
		t.Fatalf("test.view returned %s", view)
	}
	r.wrote("test.read", `{"text":"row"}`, r.at(2))
	kept := r.wrote("test.note", `{"text":"kept"}`, r.at(3))
	r.wrote(workers.OpFinish, `{}`, r.at(4))
	r.refused(fault.ReasonStaleGeneration, "test.view", `{}`, r.at(1))
	r.refused(fault.ReasonStaleGeneration, "test.read", `{"text":"row"}`, r.at(2))
	r.refused(fault.ReasonAdmissionConflict, "test.read", `{"text":"other"}`, r.at(2))
	if again := r.wrote("test.note", `{"text":"kept"}`, r.at(3)); again != kept {
		t.Fatalf("mutation replay returned %s, want %s", again, kept)
	}
	for sequence, want := range map[int]string{1: retiredReceipt, 2: retiredReceipt, 3: kept, 4: `{"status":"terminal"}`} {
		if got := r.stored(streamExecution, sequence); got != want {
			t.Errorf("receipt[%d] = %s, want %s", sequence, got, want)
		}
	}
	if status, stored := r.status(child), r.stored(child, 1); status != string(workers.StatusTerminal) || stored != retiredReceipt {
		t.Fatalf("child status=%s receipt=%s, want terminal and retired", status, stored)
	}
	r.refused(fault.ReasonStaleGeneration, "test.note", `{"text":"late"}`, workers.Ident{Epoch: r.epoch, Execution: child,
		Session: childSession, Sequence: 2})
	if status := r.status(sibling); status != string(workers.StatusRunning) {
		t.Fatalf("unrelated sibling status = %s, want running", status)
	}
	if runs := r.runs["test.view"] + r.runs["test.read"]; runs != 2 {
		t.Fatalf("read operations ran %d times, want 2", runs)
	}
}

// Verify runtime_revision advances only when totalChanges increases or execution finishes, never on reads or replays.
func TestReceiptMovesTheRevisionOnlyWhenTheOperationWrote(t *testing.T) {
	t.Parallel()
	r := newStreamRig(t, t.TempDir())
	start := r.revision(r.session)
	steps := []struct {
		operation, payload string
		moved              int
	}{
		{"test.read", `{"text":"x"}`, 0},
		{"test.view", `{}`, 0},
		{"test.miss", `{}`, 0},
		{"test.note", `{"text":"x"}`, 1},
		{"test.touch", `{}`, 2},
		{workers.OpFinish, `{}`, 3},
	}
	for i, step := range steps {
		r.wrote(step.operation, step.payload, r.at(int64(i+1)))
		if now := r.revision(r.session); now != start+step.moved {
			t.Fatalf("after %s revision = %d, want %d", step.operation, now, start+step.moved)
		}
	}
	r.wrote("test.note", `{"text":"x"}`, r.at(4))
	if now := r.revision(r.session); now != start+3 {
		t.Fatalf("replay moved revision to %d", now)
	}
}

// Verify payload digests ignore key order and whitespace while distinguishing null vs omitted keys,
// int vs float, distinct operations, and lone surrogates vs valid surrogate characters.
func TestReceiptDigestTellsPayloadsApart(t *testing.T) {
	t.Parallel()
	r := newStreamRig(t, t.TempDir())
	first := r.wrote("test.note", `{"text":"😀"}`, r.at(1))
	r.refused(fault.ReasonAdmissionConflict, "test.note", "{\"text\":\"\xed\xa0\xbd\xed\xb8\x80\"}", r.at(1))
	// Representing the escaped surrogate pair using rune 92 for backslashes.
	escaped := strings.ReplaceAll(`{"text":"%ud83d%ude00"}`, "%", string(rune(92)))
	if again := r.wrote("test.note", escaped, r.at(1)); again != first {
		t.Fatalf("escaped pair %s returned %s, want %s", escaped, again, first)
	}
	r.wrote("test.note", `{"text":"a","n":1}`, r.at(2))
	r.wrote("test.note", `{"n":1, "text":"a"}`, r.at(2))
	for _, other := range []string{`{"text":"a","n":1,"extra":null}`, `{"text":"a","n":1.0}`, `{"text":"a"}`} {
		r.refused(fault.ReasonAdmissionConflict, "test.note", other, r.at(2))
	}
	r.refused(fault.ReasonAdmissionConflict, "test.read", `{"text":"a","n":1}`, r.at(2))
	if runs := r.runs["test.note"]; runs != 2 {
		t.Fatalf("test.note ran %d times, want 2", runs)
	}
}

// Exact retries for a committed publication addressed to the original parent redirect to the
// current execution session, advancing only the parent's revision.
func TestReceiptResolvesOnlyAnExactPublicationResend(t *testing.T) {
	t.Parallel()
	r := newStreamRig(t, t.TempDir())
	child := authoritySession(t, r.st)
	payload := `{"child":"` + child + `"}`
	start := r.revision(r.session)
	first := r.wrote("test.publish", payload, r.at(1))
	if on := fencedText(t, r.st, `SELECT session_id FROM worker_executions WHERE execution_id = ?`, streamExecution); on != child {
		t.Fatalf("execution session = %s, want %s", on, child)
	}
	if parent, moved := r.revision(r.session), r.revision(child); parent != start+1 || moved != 0 {
		t.Fatalf("revisions = (%d, %d), want (%d, 0)", parent, moved, start+1)
	}
	if again := r.wrote("test.publish", payload, r.at(1)); again != first {
		t.Fatalf("parent retry returned %s, want %s", again, first)
	}
	r.refused(fault.ReasonPermissionDenied, "test.publish", `{"child":"`+child+`","again":true}`, r.at(1))
	there := r.at(1)
	there.Session = child
	r.refused(fault.ReasonAdmissionConflict, "test.publish", payload, there)
	next := r.at(2)
	next.Session = child
	r.wrote("test.note", `{"text":"on the continuation"}`, next)
	r.refused(fault.ReasonPermissionDenied, "test.note", `{"text":"on the parent"}`, r.at(3))
	if runs := r.runs["test.publish"]; runs != 1 {
		t.Fatalf("test.publish ran %d times, want 1", runs)
	}
	resolved, err := receiptAssignment(t.Context(), readDB(t, r.st), r.at(1), fencedText(t, r.st,
		`SELECT payload_digest FROM worker_receipts WHERE execution_id = ? AND sequence = 1`, streamExecution))
	if err != nil || resolved.Session != child {
		t.Fatalf("receiptAssignment() = %+v, %v, want session %s", resolved, err, child)
	}
}

// Verify receipt commits notify change watchers while read-only operations emit nothing.
func TestReceiptTellsTheWatchersWhatChanged(t *testing.T) {
	r := newStreamRig(t, t.TempDir())
	changes, stop := r.st.Subscribe()
	t.Cleanup(stop)
	streamHeard(changes)
	r.wrote("test.note", `{"text":"seen"}`, r.at(1))
	if heard := streamHeard(changes); !slices.Contains(heard, r.session) {
		t.Fatalf("watcher notifications = %v, want %s", heard, r.session)
	}
	r.wrote("test.read", `{"text":"x"}`, r.at(2))
	if heard := streamHeard(changes); slices.Contains(heard, r.session) {
		t.Fatalf("read operation triggered watcher notification: %v", heard)
	}
}

// Register validates input fields ahead of epoch fences, checks session/generation, and stores the secret digest.
func TestRegisterChecksInputsThenFences(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	session := authoritySession(t, st)
	epoch := begunEpoch(t, st, "register")
	facet := executions{st}
	cases := []struct {
		field, execution, session, secret string
		kind                              workers.Kind
	}{
		{"execution_id", "", session, streamSecret, workers.KindCompute},
		{"execution_id", strings.Repeat("x", authority.IdentityMax+1), session, streamSecret, workers.KindCompute},
		{"session_id", streamExecution, "", streamSecret, workers.KindCompute},
		{"adoption_secret", streamExecution, session, "", workers.KindCompute},
		{"kind", streamExecution, session, streamSecret, "remote"},
	}
	for _, c := range cases {
		for _, at := range []authority.Epoch{epoch, 99} {
			_, err := facet.Register(ctx, at, c.execution, c.session, 0, c.kind, c.secret, false)
			if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != c.field {
				t.Fatalf("Register(%s, epoch=%d) = %v, want invalid_params on %s", c.field, at, err, c.field)
			}
		}
	}
	for _, at := range []authority.Epoch{epoch + 1, 0} {
		_, err := facet.Register(ctx, at, streamExecution, session, 0, workers.KindCron, streamSecret, false)
		staleEpoch(t, err, "registration under epoch "+at.String())
	}
	_, err := facet.Register(ctx, epoch, streamExecution, "absent", 0, workers.KindCron, streamSecret, false)
	refusedWith(t, err, fault.ReasonNotFound, "registration on missing session")
	_, err = facet.Register(ctx, epoch, streamExecution, session, 7, workers.KindCron, streamSecret, false)
	refusedWith(t, err, fault.ReasonStaleGeneration, "registration at mismatched generation")
	record, err := facet.Register(ctx, epoch, streamExecution, session, 0, workers.KindCron, streamSecret, false)
	want := workers.Record{Execution: streamExecution, Session: session, Kind: workers.KindCron, Epoch: epoch, Status: workers.StatusRegistered}
	if err != nil || record != want {
		t.Fatalf("Register() = %+v, %v, want %+v", record, err, want)
	}
	digest, err := workers.SecretDigest(streamSecret)
	if err != nil {
		t.Fatal(err)
	}
	if stored := fencedText(t, st, `SELECT adoption_digest FROM worker_executions WHERE execution_id = ?`, streamExecution); stored != digest {
		t.Fatalf("stored adoption_digest = %s, want %s", stored, digest)
	}
	// Epochs and executions are scoped per database file.
	elsewhere, _ := openTestStore(t, t.TempDir())
	there := authoritySession(t, elsewhere)
	_, err = executions{elsewhere}.Register(ctx, epoch, streamExecution, there, 0, workers.KindCron, streamSecret, false)
	staleEpoch(t, err, "registration under epoch from another database")
	theirs := begunEpoch(t, elsewhere, "elsewhere")
	if record, err := (executions{elsewhere}).Register(ctx, theirs, streamExecution, there, 0, workers.KindCron, streamSecret,
		false); err != nil || record.Session != there || record.Sequence != 0 {
		t.Fatalf("registration in second database = %+v, %v", record, err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM worker_executions`); n != 1 {
		t.Fatalf("first database worker_executions count = %d, want 1", n)
	}
}

// Verify lineage queries use idx_worker_executions_session_status and idx_ledger_pending.
func TestLineageReadsUseTheirIndexes(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	db := readDB(t, st)
	listed := `'["s1","s2"]'`
	ledgerPlan(t, db, "idx_worker_executions_session_status", `SELECT DISTINCT status FROM worker_executions WHERE session_id IN
		(SELECT value FROM json_each(`+listed+`)) AND status IN ('registered', 'running', 'unknown')`)
	ledgerPlan(t, db, "idx_ledger_pending", `SELECT 1 FROM admissions WHERE session_id IN (SELECT value FROM json_each(`+listed+`))
		AND status IN ('queued', 'started', 'unknown') LIMIT 1`)
}

// lineageStatement captures a SQL query and its bind arguments.
type lineageStatement struct {
	query string
	args  []any
}

// lineageTrace wraps *sql.DB to record executed SQL statements during tests.
type lineageTrace struct {
	db   *sql.DB
	seen []lineageStatement
}

func (l *lineageTrace) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	l.seen = append(l.seen, lineageStatement{query, args})
	return l.db.ExecContext(ctx, query, args...)
}

func (l *lineageTrace) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	l.seen = append(l.seen, lineageStatement{query, args})
	return l.db.QueryContext(ctx, query, args...)
}

func (l *lineageTrace) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	l.seen = append(l.seen, lineageStatement{query, args})
	return l.db.QueryRowContext(ctx, query, args...)
}

// Live executions across an entire runtime lineage run one read from worker_executions, and that statement uses the session and
// status index, also after the index was dropped from the file and the store opened the file again (upstream
// test_worker_lineage_index.py:9)
func TestLineageWorkerProbeIsOneIndexedRead(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	root := authoritySession(t, st)
	fencedExec(t, st, `UPDATE sessions SET ended_at = 2, end_reason = ? WHERE id = ?`, sessions.EndCompression, root)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, relation, conversation_id, parent_session_id, started_at, ended_at, end_reason)
		VALUES ('c1', 'default', 'app', ?1, ?2, ?2, 3, 4, ?3), ('c2', 'default', 'app', ?1, ?2, 'c1', 5, NULL, NULL)`,
		sessions.RelationContinuation, root, sessions.EndCompression)
	fencedExec(t, st, `DROP INDEX idx_worker_executions_session_status`)
	if err := st.LetGo(); err != nil {
		t.Fatal(err)
	}
	trace := &lineageTrace{db: readDB(t, st)}
	if n := readCount(t, st, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_worker_executions_session_status'`); n != 1 {
		t.Fatalf("reopened store has %d session and status execution indexes, want 1", n)
	}
	lineage, err := runtimeLineage(ctx, trace.db, root)
	if err != nil || len(lineage) != 3 {
		t.Fatalf("chain lineage = %v, %v, want three sessions", lineage, err)
	}
	states, err := liveWorkers(ctx, trace, root)
	if err != nil || len(states) != 0 {
		t.Fatalf("liveWorkers() = %v, %v, want empty result", states, err)
	}
	var probes []lineageStatement
	for _, statement := range trace.seen {
		if strings.Contains(statement.query, "FROM worker_executions") {
			probes = append(probes, statement)
		}
	}
	if len(probes) != 1 {
		t.Fatalf("lineage live-work query took %d execution reads, want 1: %v", len(probes), probes)
	}
	ledgerPlan(t, trace.db, "idx_worker_executions_session_status", probes[0].query, probes[0].args...)
}

// Register replays exact duplicates and rejects mismatches (kind, secret, session, newer epoch) with admission_conflict.
func TestRegisterReplaysExactDuplicatesAndConflictsOnAnyMismatch(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	session, other := authoritySession(t, st), authoritySession(t, st)
	epoch := begunEpoch(t, st, "register")
	facet := executions{st}
	first, err := facet.Register(ctx, epoch, streamExecution, session, 0, workers.KindCompute, streamSecret, false)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := facet.Register(ctx, epoch, streamExecution, session, 0, workers.KindCompute, streamSecret, false); err != nil ||
		again != first {
		t.Fatalf("duplicate Register returned %+v, %v, want %+v", again, err, first)
	}
	for what, register := range map[string]func() error{
		"mismatched kind": func() error {
			_, err := facet.Register(ctx, epoch, streamExecution, session, 0, workers.KindKanban, streamSecret, false)
			return err
		},
		"mismatched secret": func() error {
			_, err := facet.Register(ctx, epoch, streamExecution, session, 0, workers.KindCompute, "a-different-secret-0123456789", false)
			return err
		},
		"mismatched session": func() error {
			_, err := facet.Register(ctx, epoch, streamExecution, other, 0, workers.KindCompute, streamSecret, false)
			return err
		},
	} {
		refusedWith(t, register(), fault.ReasonAdmissionConflict, what)
	}
	rotated := begunEpoch(t, st, "rotated")
	_, err = facet.Register(ctx, rotated, streamExecution, session, 0, workers.KindCompute, streamSecret, false)
	refusedWith(t, err, fault.ReasonAdmissionConflict, "duplicate registration under newer epoch")
}

// Live executions block competing registrations across their runtime lineage (continuations and routed targets)
// while allowing independent branches, and fail closed with storage_unavailable when receipts or lineages are malformed.
func TestRegisterHoldsOneLiveWorkerPerRuntimeLineage(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	session := authoritySession(t, st)
	epoch := begunEpoch(t, st, "lineage")
	facet := executions{st}
	register := func(execution, session string) error {
		_, err := facet.Register(ctx, epoch, execution, session, 0, workers.KindCompute, streamSecret, false)
		return err
	}
	if err := register(streamExecution, session); err != nil {
		t.Fatal(err)
	}
	refusedWith(t, register("exec-2", session), fault.ReasonStaleGeneration, "second execution on session")
	fencedExec(t, st, `UPDATE sessions SET ended_at = 2, end_reason = 'compression' WHERE id = ?`, session)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, relation, conversation_id, parent_session_id, started_at)
		VALUES ('continued', 'default', 'app', 'continuation', ?, ?, 3), ('branched', 'default', 'app', 'branch', 'branched', ?, 4)`,
		session, session, session)
	refusedWith(t, register("exec-continued", "continued"), fault.ReasonStaleGeneration, "execution on continuation")
	if err := register("exec-branched", "branched"); err != nil {
		t.Fatalf("branch execution registration failed: %v", err)
	}
	// Local conversation reset to a physical session: receipt points to target and physical stores logical chat_id and reset marker.
	logical, physical := authority.LocalID("default", "local:p", "r"), "physical"
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, conversation_id, started_at, ended_at, end_reason)
		VALUES (?, 'default', 'app', ?, 5, 6, ?)`, logical, logical, sessions.EndReset)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, conversation_id, parent_session_id, chat_id, model_config, started_at)
		VALUES (?, 'default', 'app', ?, ?, ?, json_object(?, ?), 7)`, physical, physical, logical, logical, resetMarker, logical)
	fencedExec(t, st, `INSERT INTO session_receipts (session_id, profile, principal_id, request_id, route, target_id, entry_json,
		policy_json, lineage_json, created_at) VALUES (?, 'default', 'local:p', 'r', 'local:route', ?, '{}', '{}', ?, 1)`, logical, physical,
		`["`+logical+`","`+physical+`"]`)
	if err := register("exec-physical", physical); err != nil {
		t.Fatalf("routed session registration failed: %v", err)
	}
	refusedWith(t, register("exec-logical", logical), fault.ReasonStaleGeneration, "execution on logical conversation")
	// Logical queue claim waits while execution runs on its routed target.
	ledgerInsert(t, st, "later", logical, "[]", "queued", "", nil, nil)
	if claimed, moved, err := (ledger{st}).Claim(ctx, epoch, logical, nil, authority.QueueHead{}); err != nil || claimed != nil || moved {
		t.Fatalf("Claim on busy local conversation = %+v, %v, %v, want nil", claimed, moved,
			err)
	}
	if status := fencedText(t, st, `SELECT status FROM admissions WHERE admission_id = 'later'`); status != "queued" {
		t.Fatalf("queued input status = %s, want queued", status)
	}
	db := readDB(t, st)
	for id, want := range map[string][]string{
		session:     {session, "continued"},
		"continued": {session, "continued"},
		"branched":  {"branched"},
		logical:     {logical, physical},
		physical:    {logical, physical},
	} {
		lineage, err := runtimeLineage(ctx, db, id)
		if err != nil {
			t.Fatal(err)
		}
		if got, wanted := slices.Sorted(maps.Keys(lineage)), slices.Sorted(slices.Values(want)); !slices.Equal(got, wanted) {
			t.Errorf("lineage(%s) = %v, want %v", id, got, wanted)
		}
	}
	states, err := liveWorkers(ctx, db, logical)
	if err != nil || len(states) != 1 || !states[string(workers.StatusRegistered)] {
		t.Fatalf("liveWorkers() = %v, %v, want registered on routed target", states, err)
	}
	if states, err := liveWorkers(ctx, db, "branched"); err != nil || len(states) != 1 || !states[string(workers.StatusRegistered)] {
		t.Fatalf("branch liveWorkers() = %v, %v, want own registered execution", states, err)
	}
	// Receipts with lineages not terminating at target_id are rejected.
	broken := authority.LocalID("default", "local:p", "broken")
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, conversation_id, started_at) VALUES (?, 'default', 'app', ?, 8)`, broken,
		broken)
	fencedExec(t, st, `INSERT INTO session_receipts (session_id, profile, principal_id, request_id, route, target_id, entry_json,
		policy_json, created_at) VALUES (?, 'default', 'local:p', 'broken', 'local:broken', ?, '{}', '{}', 1)`, broken, physical)
	_, err = runtimeLineage(ctx, db, broken)
	refusedWith(t, err, fault.ReasonStorageUnavailable, "invalid receipt lineage")
	refusedWith(t, register("exec-broken", broken), fault.ReasonStorageUnavailable, "registration on invalid receipt")
	// Malformed receipt lineage fails runtimeLineage and Register with storage_unavailable while receiptOwner still resolves the session.
	torn := authority.LocalID("default", "local:p", "torn")
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, conversation_id, started_at) VALUES (?, 'default', 'app', ?, 9)`, torn, torn)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, conversation_id, chat_id, started_at) VALUES ('stray', 'default', 'app',
		'stray', ?, 10)`, torn)
	fencedExec(t, st, `INSERT INTO session_receipts (session_id, profile, principal_id, request_id, route, target_id, entry_json,
		policy_json, lineage_json, created_at) VALUES (?, 'default', 'local:p', 'torn', 'local:torn', 'stray', '{}', '{}', 'not a list', 1)`,
		torn)
	_, err = runtimeLineage(ctx, db, "stray")
	refusedWith(t, err, fault.ReasonStorageUnavailable, "malformed receipt lineage")
	refusedWith(t, register("exec-stray", "stray"), fault.ReasonStorageUnavailable,
		"registration with malformed receipt lineage")
	if owner, err := receiptOwner(ctx, db, "stray"); err != nil || owner != "stray" {
		t.Fatalf("receiptOwner(stray) = %q, %v, want stray", owner, err)
	}
}

// Verify runtimeLineage traverses up to lineageRounds compression hops before failing with storage_unavailable.
func TestRuntimeLineageWalksAtMostItsRounds(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	chain := func(prefix string, length int) {
		t.Helper()
		fencedExec(t, st, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
			INSERT INTO sessions (id, profile, source, relation, conversation_id, parent_session_id, started_at, ended_at, end_reason)
			SELECT ? || i, 'default', 'app', CASE WHEN i = 1 THEN '' ELSE ? END, ? || '1', CASE WHEN i = 1 THEN NULL ELSE ? || (i - 1) END, i, i,
			CASE WHEN i < ? THEN ? END FROM n`, length, prefix, sessions.RelationContinuation, prefix, prefix, length, sessions.EndCompression)
	}
	chain("full-", lineageRounds)
	chain("long-", lineageRounds+1)
	db := readDB(t, st)
	for _, from := range []string{"full-1", "full-500", "full-" + strconv.Itoa(lineageRounds)} {
		lineage, err := runtimeLineage(ctx, db, from)
		if err != nil || len(lineage) != lineageRounds {
			t.Fatalf("runtimeLineage(%s) count = %d, %v, want %d", from, len(lineage), err, lineageRounds)
		}
	}
	_, err := runtimeLineage(ctx, db, "long-1")
	refusedWith(t, err, fault.ReasonStorageUnavailable, "chain exceeding lineageRounds")
	if lineage, err := runtimeLineage(ctx, db, "long-500"); err != nil || len(lineage) != lineageRounds+1 {
		t.Fatalf("runtimeLineage(long-500) count = %d, %v, want %d", len(lineage), err, lineageRounds+1)
	}
}

// Verify requireIdle rejects pending inputs while plain registration only blocks on unknown inputs or live executions.
func TestRegisterWaitsForIdleAndFailsClosedOnUnknownWork(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	epoch := begunEpoch(t, st, "idle")
	facet := executions{st}
	register := func(execution, session string, idle bool) error {
		_, err := facet.Register(ctx, epoch, execution, session, 0, workers.KindCompute, streamSecret, idle)
		return err
	}
	queued := authoritySession(t, st)
	ledgerInsert(t, st, "queued-input", queued, "[]", "queued", "", nil, nil)
	refusedWith(t, register("exec-idle", queued, true), fault.ReasonStaleGeneration, "idle registration with queued input")
	if err := register("exec-plain", queued, false); err != nil {
		t.Fatalf("plain registration with queued input failed: %v", err)
	}
	lost := authoritySession(t, st)
	ledgerInsert(t, st, "lost-input", lost, "[]", "unknown", "", int64(epoch), 0)
	err := register("exec-lost", lost, false)
	var unknown *fault.UnknownExecution
	if !errors.As(err, &unknown) || unknown.ID != lost {
		t.Fatalf("registration behind unknown input = %v, want *fault.UnknownExecution(%s)", err, lost)
	}
	refusedWith(t, register("exec-lost", lost, true), fault.ReasonStaleGeneration, "idle registration with unknown input")
	held := authoritySession(t, st)
	streamExecute(t, st, "lost-run", held, "compute", "unknown", epoch)
	refusedWith(t, register("exec-locked", held, false), fault.ReasonStaleGeneration, "registration alongside unknown execution")
}

// Adopt checks missing/session/generation/secret/epoch in order, promotes unknown executions and inputs to running/started,
// and rejects terminal executions.
func TestAdoptMovesTheExecutionAndItsInputOnProof(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	session, elsewhere := authoritySession(t, st), authoritySession(t, st)
	epoch := begunEpoch(t, st, "boot")
	facet := executions{st}
	ledgerInsert(t, st, "input", session, "[]", "started", "", int64(epoch), 0)
	if _, err := facet.Register(ctx, epoch, streamExecution, session, 0, workers.KindCompute, streamSecret, false); err != nil {
		t.Fatal(err)
	}
	rotated := begunEpoch(t, st, "replacement")
	unchanged := func(what string) {
		t.Helper()
		if got := fencedText(t, st, `SELECT status || ':' || owner_epoch FROM worker_executions WHERE execution_id = ?`, streamExecution); got !=
			"unknown:"+epoch.String() {
			t.Fatalf("%s modified execution to %s", what, got)
		}
	}
	unchanged("takeover")
	_, err := facet.Adopt(ctx, rotated, "ghost", session, 0, streamSecret)
	refusedWith(t, err, fault.ReasonNotFound, "adopt missing execution")
	_, err = facet.Adopt(ctx, rotated, streamExecution, elsewhere, 0, streamSecret)
	refusedWith(t, err, fault.ReasonPermissionDenied, "adopt mismatched session")
	_, err = facet.Adopt(ctx, rotated, streamExecution, session, 3, streamSecret)
	refusedWith(t, err, fault.ReasonStaleGeneration, "adopt mismatched generation")
	_, err = facet.Adopt(ctx, 99, streamExecution, session, 0, "")
	refusedWith(t, err, fault.ReasonInvalidParams, "adopt empty secret")
	_, err = facet.Adopt(ctx, rotated, streamExecution, session, 0, "wrong-secret-0123456789abcd")
	var denied *fault.ProofRejected
	if !errors.As(err, &denied) {
		t.Fatalf("adopt wrong secret = %v, want *fault.ProofRejected", err)
	}
	unchanged("wrong secret")
	_, err = facet.Adopt(ctx, epoch, streamExecution, session, 0, streamSecret)
	staleEpoch(t, err, "adopt under retired epoch")
	unchanged("retired epoch")
	if status := fencedText(t, st, `SELECT status FROM admissions WHERE admission_id = 'input'`); status != "unknown" {
		t.Fatalf("takeover input status = %s, want unknown", status)
	}
	record, err := facet.Adopt(ctx, rotated, streamExecution, session, 0, streamSecret)
	want := workers.Record{Execution: streamExecution, Session: session, Kind: workers.KindCompute, Epoch: rotated, Status: workers.StatusRunning}
	if err != nil || record != want {
		t.Fatalf("Adopt() = %+v, %v, want %+v", record, err, want)
	}
	if got := fencedText(t, st, `SELECT status || ':' || owner_epoch || ':' || generation FROM admissions WHERE admission_id = 'input'`); got !=
		"started:"+rotated.String()+":0" {
		t.Fatalf("adopted execution input = %s", got)
	}
	ops := map[string]operation{workers.OpFinish: finishExecution}
	answer, err := st.receipt(ctx, workers.Ident{Epoch: rotated, Execution: streamExecution, Session: session, Sequence: 1}, workers.OpFinish,
		json.RawMessage(`{}`), ops)
	if err != nil || string(answer) != `{"status":"terminal"}` {
		t.Fatalf("finish after Adopt = %s, %v", answer, err)
	}
	_, err = facet.Adopt(ctx, rotated, streamExecution, session, 0, streamSecret)
	refusedWith(t, err, fault.ReasonStaleGeneration, "adopt terminal execution")
}

// Verify reserved admission executions cannot be adopted across epochs, and multiple started inputs cause admission_conflict.
func TestAdoptRefusesAReservedExecutionOfAnotherEpochAndTwoInputs(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	reservedOn, pairedOn, linkedFrom := authoritySession(t, st), authoritySession(t, st), authoritySession(t, st)
	epoch := begunEpoch(t, st, "boot")
	facet := executions{st}
	reserved := workers.AdmissionExecution("input-a")
	if _, err := facet.Register(ctx, epoch, reserved, reservedOn, 0, workers.KindCompute, streamSecret, false); err != nil {
		t.Fatal(err)
	}
	rotated := begunEpoch(t, st, "replacement")
	_, err := facet.Adopt(ctx, rotated, reserved, reservedOn, 0, streamSecret)
	staleEpoch(t, err, "adopt reserved execution under another epoch")
	if _, err := facet.Register(ctx, rotated, "exec-paired", pairedOn, 0, workers.KindCompute, streamSecret, false); err != nil {
		t.Fatal(err)
	}
	ledgerInsert(t, st, "one", pairedOn, "[]", "started", "", int64(rotated), 0)
	ledgerInsert(t, st, "two", linkedFrom, `["`+pairedOn+`"]`, "started", "", int64(rotated), 0)
	_, err = facet.Adopt(ctx, rotated, "exec-paired", pairedOn, 0, streamSecret)
	refusedWith(t, err, fault.ReasonAdmissionConflict, "adopt execution claimed by two inputs")
	if status := fencedText(t, st, `SELECT status FROM worker_executions WHERE execution_id = 'exec-paired'`); status != "registered" {
		t.Fatalf("refused adoption left status = %s, want registered", status)
	}
	// Reserved admission executions pass VerifyClaim under their claim token while remaining blocked from adoption under a newer epoch.
	throughInput := authoritySession(t, st)
	startedInput(t, st, "input-b", throughInput, rotated, 1)
	scope, err := facet.ReserveAdmission(ctx, reserveOf(rotated, "input-b"))
	if err != nil {
		t.Fatalf("ReserveAdmission() = %v", err)
	}
	claim := scopeClaim(t, scope, reservedPrincipal)
	third := begunEpoch(t, st, "third")
	if record, err := facet.VerifyClaim(ctx, scope.Execution, scope.Session, scope.Generation, claim); err != nil ||
		record.Status != workers.StatusUnknown || record.Epoch != rotated {
		t.Fatalf("VerifyClaim after takeover = %+v, %v, want unknown under epoch %d", record, err,
			rotated)
	}
	_, err = facet.Adopt(ctx, third, scope.Execution, scope.Session, scope.Generation, claim)
	staleEpoch(t, err, "adopt reserved admission execution under newer epoch")
	if status := fencedText(t, st, `SELECT status || ':' || owner_epoch FROM worker_executions WHERE execution_id = ?`, scope.Execution); status !=
		"unknown:"+rotated.String() {
		t.Fatalf("refused adoption modified reserved execution to %s", status)
	}
}

// Verify discardOrphans terminates unreserved unknown executions and their descendants/read receipts while leaving others intact.
func TestDiscardOrphansEndsOnlyUnknownWorkWithoutAnInput(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	session, other := authoritySession(t, st), authoritySession(t, st)
	epoch := begunEpoch(t, st, "reset")
	orphan, reserved := "orphan", workers.AdmissionExecution("input")
	child := orphan + workers.ChildSeparator + "aa"
	for _, e := range []struct{ id, session, kind, status string }{
		{orphan, session, "compute", "unknown"},
		{child, session, "child", "running"},
		{reserved, session, "compute", "unknown"},
		{"live", session, "cron", "running"},
		{"elsewhere", other, "compute", "unknown"},
	} {
		streamExecute(t, st, e.id, e.session, e.kind, e.status, epoch)
	}
	fencedExec(t, st, `INSERT INTO worker_receipts (execution_id, sequence, payload_digest, result_json) VALUES (?, 1, 'd', '{"messages":[]}'),
		(?, 2, 'd', '{"count":1}')`, orphan, orphan)
	if err := st.write(ctx, func(tx *sql.Tx) error { return discardOrphans(ctx, tx, []string{session}) }); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{orphan: "terminal", child: "terminal", reserved: "unknown", "live": "running",
		"elsewhere": "unknown"} {
		if got := fencedText(t, st, `SELECT status FROM worker_executions WHERE execution_id = ?`, id); got != want {
			t.Errorf("execution %s status = %s, want %s", id, got, want)
		}
	}
	for sequence, want := range map[int]string{1: retiredReceipt, 2: `{"count":1}`} {
		if got := fencedText(t, st, `SELECT result_json FROM worker_receipts WHERE execution_id = ? AND sequence = ?`, orphan, sequence); got !=
			want {
			t.Errorf("receipt[%d] = %s, want %s", sequence, got, want)
		}
	}
}

// Verify isRetired parses the exact retired marker JSON regardless of whitespace.
func TestIsRetiredReadsTheMarkerAsJSON(t *testing.T) {
	t.Parallel()
	for result, want := range map[string]bool{
		retiredReceipt:                   true,
		`{ "retired" : true }`:           true,
		`{"retired":false}`:              false,
		`{"retired":true,"messages":[]}`: false,
		`{"messages":[]}`:                false,
		`{"status":"terminal"}`:          false,
		`not json`:                       false,
	} {
		if got := isRetired(result); got != want {
			t.Errorf("isRetired(%s) = %v, want %v", result, got, want)
		}
	}
}

// Verify corrupt non-JSON receipt results reject exact retries with storage_unavailable while changed payloads fail with admission_conflict.
func TestReceiptRefusesAStoredResultThatIsNotJSON(t *testing.T) {
	t.Parallel()
	r := newStreamRig(t, t.TempDir())
	payload := `{"text":"torn"}`
	_, digest, err := receiptDigest(r.session, "test.note", json.RawMessage(payload))
	if err != nil {
		t.Fatal(err)
	}
	fencedExec(t, r.st, `INSERT INTO worker_receipts (execution_id, sequence, payload_digest, result_json) VALUES (?, 1, ?, 'torn')`,
		streamExecution, digest)
	fencedExec(t, r.st, `UPDATE worker_executions SET last_sequence = 1, status = 'running' WHERE execution_id = ?`, streamExecution)
	r.refused(fault.ReasonStorageUnavailable, "test.note", payload, r.at(1))
	r.refused(fault.ReasonAdmissionConflict, "test.note", `{"text":"other"}`, r.at(1))
	if runs, notes, sequence := r.runs["test.note"], r.notes(), r.sequence(streamExecution); runs != 0 || notes != 0 || sequence != 1 {
		t.Fatalf("refused retries: runs=%d notes=%d seq=%d, want 0, 0, 1", runs, notes, sequence)
	}
}

// Verify malformed persisted execution rows reject decoding with storage_unavailable.
func TestExecutionRecordRefusesAStoredRowOutsideTheContract(t *testing.T) {
	t.Parallel()
	good := executionRow{ID: streamExecution, Session: "s", Kind: string(workers.KindChild), Status: string(workers.StatusTerminal), Sequence: 4}
	if record, err := good.record(); err != nil || record.Kind != workers.KindChild || record.Sequence != 4 {
		t.Fatalf("record() = %+v, %v", record, err)
	}
	for _, bad := range []executionRow{
		{ID: streamExecution, Kind: "thread", Status: string(workers.StatusRunning)},
		{ID: streamExecution, Kind: string(workers.KindCron), Status: "paused"},
		{ID: streamExecution, Kind: string(workers.KindCron), Status: string(workers.StatusRunning), Sequence: -1},
	} {
		_, err := bad.record()
		refusedWith(t, err, fault.ReasonStorageUnavailable, "out-of-contract execution row")
	}
}

// Verify receipt insert failures roll back operation side effects and revision bumps,
// allowing clean retries while distinguishing lone surrogates in payload digests.
func TestReceiptRollsBackTheOperationWithAFailedReceipt(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"once", "a\xed\xa0\x80b"} {
		r := newStreamRig(t, t.TempDir())
		payload := `{"text":"` + text + `"}`
		revision := r.revision(r.session)
		fencedExec(t, r.st, `CREATE TRIGGER receipt_refused BEFORE INSERT ON worker_receipts BEGIN SELECT RAISE(ABORT, 'receipt refused'); END`)
		_, err := r.write("test.note", payload, r.at(1))
		if !errors.Is(err, fault.ErrPermanent) {
			t.Fatalf("failed receipt write (%q) = %v, want ErrPermanent", text, err)
		}
		if runs, notes, sequence, now := r.runs["test.note"], r.notes(), r.sequence(streamExecution), r.revision(r.session); runs != 1 ||
			notes != 0 || sequence != 0 || now != revision {
			t.Fatalf("failed receipt (%q) state: runs=%d notes=%d seq=%d rev=%d, want 1, 0, 0, %d",
				text, runs, notes, sequence, now, revision)
		}
		if n := readCount(t, r.st, `SELECT COUNT(*) FROM worker_receipts`); n != 0 {
			t.Fatalf("failed receipt (%q) left %d rows", text, n)
		}
		fencedExec(t, r.st, `DROP TRIGGER receipt_refused`)
		first := r.wrote("test.note", payload, r.at(1))
		if err := r.st.LetGo(); err != nil {
			t.Fatal(err)
		}
		if again := r.wrote("test.note", payload, r.at(1)); again != first {
			t.Fatalf("retry after reopen (%q) returned %s, want %s", text, again, first)
		}
		if text != "once" {
			r.refused(fault.ReasonAdmissionConflict, "test.note", "{\"text\":\"a\xef\xbf\xbdb\"}", r.at(1))
		}
		if runs, notes, sequence, now := r.runs["test.note"], r.notes(), r.sequence(streamExecution), r.revision(r.session); runs != 2 ||
			notes != 1 || sequence != 1 || now != revision+1 {
			t.Fatalf("committed write (%q) state: runs=%d notes=%d seq=%d rev=%d, want 2, 1, 1, %d",
				text, runs, notes, sequence, now, revision+1)
		}
	}
}

// Verify execution epoch ownership checks precede receipt replay and terminal status checks.
func TestReceiptOwnerEpochAnswersBeforeTheReplayAndTheEnd(t *testing.T) {
	t.Parallel()
	r := newStreamRig(t, t.TempDir())
	ctx := t.Context()
	facet := executions{r.st}
	first := r.wrote("test.note", `{"text":"kept"}`, r.at(1))
	rotated := begunEpoch(t, r.st, "rotated")
	moved := r.at(1)
	moved.Epoch = rotated
	_, err := r.write("test.note", `{"text":"kept"}`, moved)
	staleEpoch(t, err, "exact retry on new epoch before adoption")
	_, err = r.write("test.note", `{"text":"kept"}`, r.at(1))
	staleEpoch(t, err, "exact retry on retired epoch")
	if _, err := facet.Adopt(ctx, rotated, streamExecution, r.session, 0, streamSecret); err != nil {
		t.Fatalf("Adopt() = %v", err)
	}
	if again := r.wrote("test.note", `{"text":"kept"}`, moved); again != first {
		t.Fatalf("post-adoption retry returned %s, want %s", again, first)
	}
	if runs := r.runs["test.note"]; runs != 1 {
		t.Fatalf("test.note ran %d times, want 1", runs)
	}
	ended := r.at(2)
	ended.Epoch = rotated
	r.wrote(workers.OpFinish, `{}`, ended)
	third := begunEpoch(t, r.st, "third")
	if got := fencedText(t, r.st, `SELECT status || ':' || owner_epoch FROM worker_executions WHERE execution_id = ?`, streamExecution); got !=
		"terminal:"+rotated.String() {
		t.Fatalf("epoch takeover changed terminal execution to %s", got)
	}
	late := r.at(3)
	late.Epoch = third
	_, err = r.write("test.note", `{"text":"late"}`, late)
	staleEpoch(t, err, "write under newer epoch to ended execution")
	resent := ended
	resent.Epoch = third
	_, err = r.write(workers.OpFinish, `{}`, resent)
	staleEpoch(t, err, "finish retry under newer epoch")
	_, err = facet.Adopt(ctx, third, streamExecution, r.session, 0, streamSecret)
	refusedWith(t, err, fault.ReasonStaleGeneration, "adopt ended execution under newer epoch")
	if runs, notes := r.runs["test.note"], r.notes(); runs != 1 || notes != 1 {
		t.Fatalf("runs=%d notes=%d, want 1 each", runs, notes)
	}
}

// Adopt rejects an invalid adoption secret without mutating the execution row.
func TestAdoptWithAWrongSecretChangesNothing(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	session := authoritySession(t, st)
	epoch := begunEpoch(t, st, "proof")
	facet := executions{st}
	original, err := facet.Register(ctx, epoch, streamExecution, session, 0, workers.KindCompute, streamSecret, false)
	if err != nil {
		t.Fatal(err)
	}
	_, err = facet.Adopt(ctx, epoch, streamExecution, session, 0, "wrong-secret-0123456789abcd")
	var denied *fault.ProofRejected
	if !errors.As(err, &denied) || !errors.Is(err, fault.ErrProofRejected) {
		t.Fatalf("adopt wrong secret = %v, want *fault.ProofRejected", err)
	}
	if again, err := facet.Register(ctx, epoch, streamExecution, session, 0, workers.KindCompute, streamSecret, false); err != nil ||
		again != original || again.Status != workers.StatusRegistered {
		t.Fatalf("post-refusal Register = %+v, %v, want %+v", again, err, original)
	}
}

// Verify adopting an unknown execution preserves its active turn across Recover and Settle
// and transitions both input and execution cleanly on settlement.
func TestAdoptionKeepsTheTurnThroughRecoveryAndSettlement(t *testing.T) {
	t.Parallel()
	for _, recoverFirst := range []bool{false, true} {
		r := newStreamRig(t, t.TempDir())
		ctx := t.Context()
		inputs := r.st.Ledger()
		ledgerInsert(t, r.st, "input", r.session, "[]", "started", "", int64(r.epoch), 0)
		rotated := begunEpoch(t, r.st, "replacement")
		if recoverFirst {
			if _, err := inputs.Recover(ctx, rotated); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := (executions{r.st}).Adopt(ctx, rotated, streamExecution, r.session, 0, streamSecret); err != nil {
			t.Fatalf("Adopt(recoverFirst=%v) = %v", recoverFirst, err)
		}
		if marked, err := inputs.Recover(ctx, rotated); err != nil || marked != 0 {
			t.Fatalf("Recover after adoption = %d, %v, want 0", marked, err)
		}
		if got := fencedText(t, r.st, `SELECT status || ':' || owner_epoch || ':' || generation FROM admissions WHERE admission_id = 'input'`); got !=
			"started:"+rotated.String()+":0" {
			t.Fatalf("adopted execution input = %s", got)
		}
		if status := r.status(streamExecution); status != string(workers.StatusRunning) {
			t.Fatalf("adopted execution status = %s, want running", status)
		}
		if claimed, _, err := inputs.Claim(ctx, rotated, r.session, nil, authority.QueueHead{}); err != nil || claimed != nil {
			t.Fatalf("Claim while adopted turn is active = %+v, %v, want nil", claimed, err)
		}
		at := r.at(1)
		at.Epoch = rotated
		first := r.wrote("test.note", `{"text":"committed"}`, at)
		settled, err := inputs.Settle(ctx, authority.Fence{Epoch: rotated}, "input", authority.OutcomeCompleted, nil, nil, nil)
		if err != nil || settled.Status != authority.AdmissionTerminal {
			t.Fatalf("Settle() = %+v, %v, want terminal", settled, err)
		}
		if status := r.status(streamExecution); status != string(workers.StatusTerminal) {
			t.Fatalf("post-settle execution status = %s, want terminal", status)
		}
		revision := r.revision(r.session)
		if again := r.wrote("test.note", `{"text":"committed"}`, at); again != first {
			t.Fatalf("post-settle retry returned %s, want %s", again, first)
		}
		if runs, notes, sequence, now := r.runs["test.note"], r.notes(), r.sequence(streamExecution), r.revision(r.session); runs != 1 ||
			notes != 1 || sequence != 1 || now != revision {
			t.Fatalf("replay state: runs=%d notes=%d seq=%d rev=%d, want 1, 1, 1, %d",
				runs, notes, sequence, now, revision)
		}
		late := at
		late.Sequence = 2
		r.refused(fault.ReasonStaleGeneration, "test.note", `{"text":"late"}`, late)
	}
}

// ResolveUnknown atomically terminates the unknown turn's execution before allowing queued claims,
// rolls back cleanly on trigger failure, and blocks later adoptions or late writes across store reopen.
func TestUnknownResolutionEndsTheExecutionBeforeTheQueueMoves(t *testing.T) {
	t.Parallel()
	for _, refuseEnd := range []bool{false, true} {
		st, l, epoch, session := admOpen(t)
		ctx := t.Context()
		facet := executions{st}
		first := admAdmit(t, l, admInput(epoch, session, "first", "first"), true)
		claimed := admClaim(t, l, epoch, session, first.ID)
		if _, err := facet.Register(ctx, epoch, "worker", session, claimed.Generation, workers.KindCompute, streamSecret, false); err != nil {
			t.Fatal(err)
		}
		follower := admAdmit(t, l, admInput(epoch, session, "next", "next"), true)
		rotated := begunEpoch(t, st, "replacement")
		if _, err := l.Recover(ctx, rotated); err != nil {
			t.Fatal(err)
		}
		row := `SELECT s.runtime_revision || ':' || s.runtime_generation || ':' || (SELECT COUNT(*) FROM messages m WHERE m.session_id = s.id)
			FROM sessions s WHERE s.id = ?`
		worker := `SELECT status || ':' || owner_epoch FROM worker_executions WHERE execution_id = 'worker'`
		before := fencedText(t, st, row, session)
		if refuseEnd {
			fencedExec(t, st, `CREATE TRIGGER refuse_end BEFORE UPDATE OF status ON worker_executions BEGIN SELECT RAISE(ABORT, 'end refused'); END`)
			_, err := l.ResolveUnknown(ctx, rotated, first.ID, claimed.Generation, "", nil)
			if !errors.Is(err, fault.ErrPermanent) {
				t.Fatalf("failed ResolveUnknown = %v, want ErrPermanent", err)
			}
			if status, now, ended := admStatus(t, st, first.ID), fencedText(t, st, row, session), fencedText(t, st, worker); status != "unknown:" ||
				now != before || ended != "unknown:"+epoch.String() {
				t.Fatalf("failed resolution state: turn=%q session=%s execution=%s, want unknown, %s, unknown:%d",
					status, now, ended, before, epoch)
			}
			fencedExec(t, st, `DROP TRIGGER refuse_end`)
		}
		resolved, err := l.ResolveUnknown(ctx, rotated, first.ID, claimed.Generation, "", nil)
		if err != nil || resolved.Status != authority.AdmissionTerminal || resolved.Outcome != authority.OutcomeInterrupted {
			t.Fatalf("ResolveUnknown() = %+v, %v, want interrupted", resolved, err)
		}
		if ended := fencedText(t, st, worker); ended != "terminal:"+epoch.String() {
			t.Fatalf("resolved execution state = %s, want terminal", ended)
		}
		if err := st.LetGo(); err != nil {
			t.Fatal(err)
		}
		_, err = facet.Adopt(ctx, rotated, "worker", session, claimed.Generation, streamSecret)
		refusedWith(t, err, fault.ReasonStaleGeneration, "adopt resolved execution")
		late := workers.Ident{Epoch: rotated, Execution: "worker", Session: session, Generation: claimed.Generation, Sequence: 1}
		_, err = facet.Persist(ctx, late, workers.OpTranscriptAppend, json.RawMessage(`{"messages":[{"role":"ROLE_ASSISTANT","text":"late"}]}`))
		staleEpoch(t, err, "late write after resolution")
		if n := readCount(t, st, `SELECT COUNT(*) FROM messages WHERE session_id = ?`, session); n != 0 {
			t.Fatalf("session message count = %d after late write, want 0", n)
		}
		admClaim(t, l, rotated, session, follower.ID)
	}
}

// ClaimOrigin returns the session passed in until a publication receipt records a move,
// after which it always returns the execution's original parent session.
func TestClaimOriginFollowsTheEarliestPublication(t *testing.T) {
	t.Parallel()
	r := newStreamRig(t, t.TempDir())
	child, grandchild := authoritySession(t, r.st), authoritySession(t, r.st)
	if got := r.origin(streamExecution, r.session); got != r.session {
		t.Fatalf("initial origin = %s, want %s", got, r.session)
	}
	r.wrote("test.note", `{"text":"usage"}`, r.at(1))
	if got := r.origin(streamExecution, r.session); got != r.session {
		t.Fatalf("origin after non-move receipt = %s, want %s", got, r.session)
	}
	r.wrote(workers.OpCompressionPublish, `{"child":"`+child+`"}`, r.at(2))
	for _, asked := range []string{child, "anything"} {
		if got := r.origin(streamExecution, asked); got != r.session {
			t.Fatalf("origin(%s) after publication = %s, want %s", asked, got, r.session)
		}
	}
	for _, execution := range []string{"exec-other", ""} {
		if got := r.origin(execution, child); got != child {
			t.Fatalf("origin(exec=%q) = %s, want %s", execution, got, child)
		}
	}
	next := r.at(3)
	next.Session = child
	r.wrote(workers.OpCompressionPublish, `{"child":"`+grandchild+`"}`, next)
	if got := r.origin(streamExecution, grandchild); got != r.session {
		t.Fatalf("origin after second publication = %s, want original parent %s", got, r.session)
	}
}

// PublicationTarget redirects only exact publication receipt retries sent to the original parent,
// checking all other requests against the addressed session without side effects.
func TestPublicationTargetFollowsOnlyTheExactCommittedPublication(t *testing.T) {
	t.Parallel()
	r, child, publication := publishedRig(t)
	parent, moved, sequence := r.revision(r.session), r.revision(child), r.sequence(streamExecution)
	r.targeted(child, r.at(2), workers.OpCompressionPublish, publication)
	for _, c := range []struct {
		sequence int64
		payload  string
	}{
		{2, `{"child":"` + child + `","source":"other"}`},
		{3, publication},
		{1, publication},
	} {
		_, err := r.target(r.at(c.sequence), workers.OpCompressionPublish, c.payload)
		refusedWith(t, err, fault.ReasonPermissionDenied, "publication "+c.payload+" seq="+strconv.FormatInt(c.sequence, 10))
	}
	current := r.at(3)
	current.Session = child
	r.targeted(child, current, workers.OpCompressionPublish, publication)
	if runs, onParent, onChild, place := r.runs["test.publish"], r.revision(r.session), r.revision(child), r.sequence(streamExecution); runs !=
		1 || onParent != parent || onChild != moved || place != sequence {
		t.Fatalf("reads modified state: runs=%d parentRev=%d childRev=%d seq=%d, want 1, %d, %d, %d",
			runs, onParent, onChild, place, parent, moved, sequence)
	}
}

// PublicationTarget returns the addressed session immediately for non-publish operations without querying receipts.
func TestPublicationTargetAnswersOtherOperationsWithoutReading(t *testing.T) {
	t.Parallel()
	r, _, publication := publishedRig(t)
	ghost := workers.Ident{Execution: "exec-other", Session: r.session, Generation: 9, Sequence: 2}
	for _, operation := range []string{workers.OpMainUsage, "compression.lock", "", "test.publish"} {
		r.targeted(r.session, ghost, operation, publication)
		r.targeted(r.session, ghost, operation, `{`)
	}
}

// ClaimOrigin preserves the original parent across chained publications and each prior publish retry
// redirects to the latest target while rejecting retries addressed directly to the intermediate child.
func TestPublicationTargetKeepsTheOriginAndTheFirstReplay(t *testing.T) {
	t.Parallel()
	r, child, first := publishedRig(t)
	grandchild := authoritySession(t, r.st)
	second := `{"child":"` + grandchild + `"}`
	onChild := r.at(3)
	onChild.Session = child
	r.wrote(workers.OpCompressionPublish, second, onChild)
	if got := r.origin(streamExecution, grandchild); got != r.session {
		t.Fatalf("origin after second publication = %s, want %s", got, r.session)
	}
	r.targeted(grandchild, r.at(2), workers.OpCompressionPublish, first)
	r.targeted(grandchild, onChild, workers.OpCompressionPublish, second)
	resent := r.at(2)
	resent.Session = child
	_, err := r.target(resent, workers.OpCompressionPublish, first)
	refusedWith(t, err, fault.ReasonPermissionDenied, "first publish payload sent to moved child")
}

// PublicationTarget checks addressed assignment before any publish move, treating oversized or array
// payloads like ordinary non-replay requests and rejecting invalid JSON.
func TestPublicationTargetBeforeAnyMoveIsTheAddressedAssignment(t *testing.T) {
	t.Parallel()
	r := newStreamRig(t, t.TempDir())
	child := authoritySession(t, r.st)
	publication := `{"child":"` + child + `"}`
	for _, payload := range []string{publication, `[1]`, `{"child":"` + strings.Repeat("x", workers.MaxPayload) + `"}`} {
		r.targeted(r.session, r.at(1), workers.OpCompressionPublish, payload)
	}
	there := r.at(1)
	there.Session = child
	_, err := r.target(there, workers.OpCompressionPublish, publication)
	refusedWith(t, err, fault.ReasonPermissionDenied, "publish addressed to wrong session")
	_, err = r.target(r.at(1), workers.OpCompressionPublish, `{`)
	refusedWith(t, err, fault.ReasonInvalidParams, "publish with invalid JSON payload")
}

// PublicationTarget check precedence: not_found -> permission_denied -> stale_generation after replay resolution.
func TestPublicationTargetResolutionOrder(t *testing.T) {
	t.Parallel()
	r, child, publication := publishedRig(t)
	for _, execution := range []string{"exec-other", ""} {
		at := r.at(2)
		at.Execution, at.Generation = execution, 9
		_, err := r.target(at, workers.OpCompressionPublish, publication)
		refusedWith(t, err, fault.ReasonNotFound, "publish for missing execution "+strconv.Quote(execution))
	}
	stale := r.at(2)
	stale.Generation = 9
	_, err := r.target(stale, workers.OpCompressionPublish, `{"child":"`+child+`","source":"other"}`)
	refusedWith(t, err, fault.ReasonPermissionDenied, "mismatched publish to parent at stale generation")
	_, err = r.target(stale, workers.OpCompressionPublish, publication)
	refusedWith(t, err, fault.ReasonStaleGeneration, "exact publish replay at stale generation")
}
