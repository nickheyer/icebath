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

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// The execution the receipt tests register and the secret it proves itself with
const (
	streamExecution = "exec-1"
	streamSecret    = "adoption-secret-0123456789abcdef"
)

// streamRig is a store with a session, a live epoch of this process and streamExecution registered on the session at generation 0. Its
// operations write through the receipt transaction the way the worker operations do, and runs counts how often each one ran, so a replay
// that ran nothing is told apart from a write that ran again
type streamRig struct {
	t       *testing.T
	st      *store
	epoch   authority.Epoch
	session string
	runs    map[string]int
	ops     map[string]operation
}

// newStreamRig opens a store in the folder and sets the rig up in it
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
	// A publication that moves the execution to the session the payload names and records the move
	publish := func(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
		r.runs["test.publish"]++
		child := jsonx.Text(payload.Value("child"))
		if _, err := tx.ExecContext(ctx, `UPDATE worker_executions SET session_id = ? WHERE execution_id = ?`, child, streamExecution); err != nil {
			return nil, err
		}
		return map[string]any{"value": nil, workers.AssignmentKey: map[string]any{"parent": session, "session_id": child}}, nil
	}
	r.ops = map[string]operation{
		// A change: a note on the session with the text of the payload
		"test.note": func(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
			r.runs["test.note"]++
			text := jsonx.Text(payload.Value("text"))
			if _, err := tx.ExecContext(ctx, `INSERT INTO session_notes (session_id, text, created_at) VALUES (?, ?, 1)`, session, text); err != nil {
				return nil, err
			}
			return map[string]any{"value": text}, nil
		},
		// A read of a transcript, which writes nothing and answers rows
		"test.read": func(_ context.Context, _ *sql.Tx, _ string, payload *jsonx.Object) (any, error) {
			r.runs["test.read"]++
			return map[string]any{"messages": []any{jsonx.Text(payload.Value("text"))}}, nil
		},
		// A read of the session row
		"test.view": func(_ context.Context, _ *sql.Tx, session string, _ *jsonx.Object) (any, error) {
			r.runs["test.view"]++
			return map[string]any{"session": map[string]any{"id": session}}, nil
		},
		// An update that matches the session row and leaves every value as it was
		"test.touch": func(ctx context.Context, tx *sql.Tx, session string, _ *jsonx.Object) (any, error) {
			r.runs["test.touch"]++
			_, err := tx.ExecContext(ctx, `UPDATE sessions SET title = title WHERE id = ?`, session)
			return map[string]any{"value": nil}, err
		},
		// An update that matches no row, like the renewal of a lease another holder took
		"test.miss": func(ctx context.Context, tx *sql.Tx, _ string, _ *jsonx.Object) (any, error) {
			r.runs["test.miss"]++
			_, err := tx.ExecContext(ctx, `UPDATE sessions SET title = title WHERE id = ''`)
			return map[string]any{"value": false}, err
		},
		// A note followed by the refusal of the operation, which must take the note back with it
		"test.refuse": func(ctx context.Context, tx *sql.Tx, session string, _ *jsonx.Object) (any, error) {
			r.runs["test.refuse"]++
			if _, err := tx.ExecContext(ctx, `INSERT INTO session_notes (session_id, text, created_at) VALUES (?, 'refused', 1)`, session); err != nil {
				return nil, err
			}
			return nil, fault.Refuse(fault.ReasonInvalidParams, "payload", "the operation refused the payload")
		},
		// The publication under a name of its own and under the name of the compression publication, which the receipt reads follow
		"test.publish":               publish,
		workers.OpCompressionPublish: publish,
		workers.OpFinish:             finishExecution,
	}
	return r
}

// at returns the place of a write of streamExecution on the session of the rig, at generation 0 under the epoch of the rig
func (r *streamRig) at(sequence int64) workers.Ident {
	return workers.Ident{Epoch: r.epoch, Execution: streamExecution, Session: r.session, Sequence: sequence}
}

// write runs the operation with the payload text as the write at at
func (r *streamRig) write(operation, payload string, at workers.Ident) (json.RawMessage, error) {
	return r.st.receipt(r.t.Context(), at, operation, json.RawMessage(payload), r.ops)
}

// wrote runs a write that must land and returns its answer
func (r *streamRig) wrote(operation, payload string, at workers.Ident) string {
	r.t.Helper()
	answer, err := r.write(operation, payload, at)
	if err != nil {
		r.t.Fatalf("%s at %d of %s: %v", operation, at.Sequence, at.Execution, err)
	}
	return string(answer)
}

// refused runs a write that must be refused with the reason
func (r *streamRig) refused(reason, operation, payload string, at workers.Ident) {
	r.t.Helper()
	answer, err := r.write(operation, payload, at)
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != reason {
		r.t.Fatalf("%s at %d of %s answered %s, %v, want the %s refusal", operation, at.Sequence, at.Execution, answer, err, reason)
	}
}

// notes returns how many notes the session of the rig has
func (r *streamRig) notes() int {
	r.t.Helper()
	return readCount(r.t, r.st, `SELECT COUNT(*) FROM session_notes WHERE session_id = ?`, r.session)
}

// revision returns the runtime revision of the session
func (r *streamRig) revision(session string) int {
	r.t.Helper()
	return readCount(r.t, r.st, `SELECT runtime_revision FROM sessions WHERE id = ?`, session)
}

// sequence returns the place the receipts of the execution reached
func (r *streamRig) sequence(execution string) int {
	r.t.Helper()
	return readCount(r.t, r.st, `SELECT last_sequence FROM worker_executions WHERE execution_id = ?`, execution)
}

// status returns the stored status of the execution
func (r *streamRig) status(execution string) string {
	r.t.Helper()
	return fencedText(r.t, r.st, `SELECT status FROM worker_executions WHERE execution_id = ?`, execution)
}

// stored returns the stored result of the receipt at the sequence of the execution
func (r *streamRig) stored(execution string, sequence int) string {
	r.t.Helper()
	return fencedText(r.t, r.st, `SELECT result_json FROM worker_receipts WHERE execution_id = ? AND sequence = ?`, execution, sequence)
}

// origin runs ClaimOrigin through the receipt reads of the contract, and fails the test when the read fails
func (r *streamRig) origin(execution, session string) string {
	r.t.Helper()
	var reads workers.Receipts = executions{r.st}
	origin, err := reads.ClaimOrigin(r.t.Context(), execution, session)
	if err != nil {
		r.t.Fatalf("ClaimOrigin(%q, %q) = %v", execution, session, err)
	}
	return origin
}

// target runs PublicationTarget through the receipt reads of the contract
func (r *streamRig) target(at workers.Ident, operation, payload string) (string, error) {
	var reads workers.Receipts = executions{r.st}
	return reads.PublicationTarget(r.t.Context(), at, operation, json.RawMessage(payload))
}

// targeted runs a PublicationTarget that must answer want
func (r *streamRig) targeted(want string, at workers.Ident, operation, payload string) {
	r.t.Helper()
	if got, err := r.target(at, operation, payload); err != nil || got != want {
		r.t.Fatalf("PublicationTarget of %s at %d on %s = %q, %v, want %q", operation, at.Sequence, at.Session, got, err, want)
	}
}

// publishedRig returns a rig whose execution wrote a note at place 1 and then, at place 2, a compression publication that moved it from
// the session of the rig to the child it returns with the payload of that publication
func publishedRig(t *testing.T) (*streamRig, string, string) {
	t.Helper()
	r := newStreamRig(t, t.TempDir())
	child := authoritySession(t, r.st)
	publication := `{"child":"` + child + `"}`
	r.wrote("test.note", `{"text":"usage"}`, r.at(1))
	r.wrote(workers.OpCompressionPublish, publication, r.at(2))
	return r, child, publication
}

// streamExecute inserts an execution with the kind and the status on the session under the epoch at generation 0
func streamExecute(t *testing.T, st *store, id, session, kind, status string, epoch authority.Epoch) {
	t.Helper()
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES (?, ?, ?, ?, 0, ?, 'digest')`, id, session, kind, int64(epoch), status)
}

// streamHeard returns every session id the watcher was told about so far, without waiting for more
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

// A write at a place in the stream runs once. Its exact resend answers the stored result without running the operation again, also
// after the store let go of the file and opened it again and when the payload is spaced another way, and a resend with another payload
// is admission_conflict and writes nothing. The next place takes the next write
func TestReceiptAnswersEachSequenceOnceAcrossReopen(t *testing.T) {
	t.Parallel()
	r := newStreamRig(t, t.TempDir())
	first := r.wrote("test.note", `{"text":"durable"}`, r.at(1))
	if first != `{"value":"durable"}` {
		t.Fatalf("the first write answered %s", first)
	}
	if again := r.wrote("test.note", `{"text":"durable"}`, r.at(1)); again != first {
		t.Fatalf("the resend answered %s, want %s", again, first)
	}
	if err := r.st.LetGo(); err != nil {
		t.Fatal(err)
	}
	if again := r.wrote("test.note", `{ "text" : "durable" }`, r.at(1)); again != first {
		t.Fatalf("the resend after the reopen answered %s, want %s", again, first)
	}
	r.refused(fault.ReasonAdmissionConflict, "test.note", `{"text":"tampered"}`, r.at(1))
	if runs, notes, sequence := r.runs["test.note"], r.notes(), r.sequence(streamExecution); runs != 1 || notes != 1 || sequence != 1 {
		t.Fatalf("after the resends the operation ran %d times, the session has %d notes and the stream is at %d, want 1 each", runs, notes,
			sequence)
	}
	r.wrote("test.note", `{"text":"next"}`, r.at(2))
	if notes, sequence, status := r.notes(), r.sequence(streamExecution), r.status(streamExecution); notes != 2 || sequence != 2 ||
		status != string(workers.StatusRunning) {
		t.Fatalf("after the next write the session has %d notes and the stream is at %d with status %s, want 2, 2 and running", notes,
			sequence, status)
	}
}

// Before the store a sequence below 1, an operation the stream does not run and a payload that is not a JSON object of at most
// workers.MaxPayload bytes are invalid_params, ahead of a stale epoch. In the store a write must follow the last one by exactly 1, and
// an operation that refuses takes back what it wrote and leaves its place free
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
		t.Fatalf("the refused writes left %d notes, the stream at %d and the revision at %d, want 0, 0 and %d", notes, sequence, now, revision)
	}
	r.wrote("test.note", `{"text":"first"}`, r.at(1))
	r.refused(fault.ReasonInvalidParams, "test.note", `{"text":"skipped"}`, r.at(3))
	r.wrote("test.note", `{"text":"second"}`, r.at(2))
	if places := fencedText(t, r.st, `SELECT group_concat(sequence, ',') FROM (SELECT sequence FROM worker_receipts WHERE execution_id = ?
		ORDER BY sequence)`, streamExecution); places != "1,2" {
		t.Fatalf("the stream keeps receipts at %s, want 1,2", places)
	}
}

// The epoch fences a write both ways: a caller on an epoch its process no longer holds, or on the epoch of another process, is
// stale_epoch, and so is a caller on the live epoch while another epoch still owns the execution. Only an adoption moves the execution,
// after which the write lands under the new epoch
func TestReceiptFencesTheEpochBothWays(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	r := newStreamRig(t, dir)
	other, _ := openTestStore(t, dir)
	theirs := begunEpoch(t, other, "other")
	foreign := r.at(1)
	foreign.Epoch = theirs
	_, err := r.write("test.note", `{"text":"x"}`, foreign)
	staleEpoch(t, err, "a write on the epoch of another process")
	_, err = other.receipt(t.Context(), foreign, "test.note", json.RawMessage(`{"text":"x"}`), r.ops)
	staleEpoch(t, err, "another process writing an execution this process owns")
	rotated := begunEpoch(t, r.st, "rotated")
	_, err = r.write("test.note", `{"text":"old epoch"}`, r.at(1))
	staleEpoch(t, err, "a write of the caller on its earlier epoch")
	ahead := r.at(1)
	ahead.Epoch = rotated
	_, err = r.write("test.note", `{"text":"unadopted"}`, ahead)
	staleEpoch(t, err, "a write on the new epoch while the earlier epoch owns the execution")
	if notes, status := r.notes(), r.status(streamExecution); notes != 0 || status != string(workers.StatusUnknown) {
		t.Fatalf("the fenced writes left %d notes and the execution %s, want 0 and unknown", notes, status)
	}
	record, err := executions{r.st}.Adopt(t.Context(), rotated, streamExecution, r.session, 0, streamSecret)
	if err != nil || record.Status != workers.StatusRunning || record.Epoch != rotated {
		t.Fatalf("Adopt() = %+v, %v, want the execution running under epoch %d", record, err, rotated)
	}
	r.wrote("test.note", `{"text":"adopted"}`, ahead)
	late := r.at(2)
	_, err = r.write("test.note", `{"text":"late"}`, late)
	staleEpoch(t, err, "a write on the earlier epoch after the adoption")
	if notes := r.notes(); notes != 1 {
		t.Fatalf("the session has %d notes, want the adopted one", notes)
	}
}

// A new turn moves the session's generation, and the late write of an execution of the earlier turn is stale_generation, its exact
// resend too, as is a write that names the new generation for the execution of the earlier one. The earlier execution keeps the
// conversation until it ends, and then the execution of the new turn registers and writes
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
		t.Fatalf("the late writes left %d notes, the stream at %d and the revision at %d, want 1, 1 and %d", notes, sequence, now, revision)
	}
	facet := executions{r.st}
	_, err := facet.Register(ctx, r.epoch, "exec-2", r.session, 1, workers.KindCompute, streamSecret, false)
	refusedWith(t, err, fault.ReasonStaleGeneration, "a registration while the execution of the earlier turn lives")
	if err := r.st.write(ctx, func(tx *sql.Tx) error { return endExecution(ctx, tx, streamExecution) }); err != nil {
		t.Fatal(err)
	}
	if _, err := facet.Register(ctx, r.epoch, "exec-2", r.session, 1, workers.KindCompute, streamSecret, false); err != nil {
		t.Fatalf("the execution of the new turn did not register: %v", err)
	}
	r.wrote("test.note", `{"text":"new turn"}`, workers.Ident{Epoch: r.epoch, Execution: "exec-2", Session: r.session, Generation: 1,
		Sequence: 1})
}

// The assignment answers before the owner epoch and before the receipt: a missing execution is not_found, one on another session is
// permission_denied and another generation is stale_generation, also while another epoch owns the execution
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
		t.Fatalf("the refused writes left %d notes and the stream at %d", notes, sequence)
	}
}

// After the execution.finish of an execution its mutation receipts still replay, a changed resend still conflicts and every new write
// is stale_generation. The finish itself replays its stored answer, and takes no payload but an empty object
func TestReceiptReplayPrecedesTheTerminalRefusal(t *testing.T) {
	t.Parallel()
	r := newStreamRig(t, t.TempDir())
	first := r.wrote("test.note", `{"text":"kept"}`, r.at(1))
	r.refused(fault.ReasonInvalidParams, workers.OpFinish, `{"x":1}`, r.at(2))
	finished := r.wrote(workers.OpFinish, `{}`, r.at(2))
	if finished != `{"status":"terminal"}` {
		t.Fatalf("the finish answered %s", finished)
	}
	if status := r.status(streamExecution); status != string(workers.StatusTerminal) {
		t.Fatalf("the finished execution is %s", status)
	}
	if again := r.wrote("test.note", `{"text":"kept"}`, r.at(1)); again != first {
		t.Fatalf("the resend after the finish answered %s, want %s", again, first)
	}
	r.refused(fault.ReasonAdmissionConflict, "test.note", `{"text":"changed"}`, r.at(1))
	r.refused(fault.ReasonStaleGeneration, "test.note", `{"text":"late"}`, r.at(3))
	if again := r.wrote(workers.OpFinish, `{}`, r.at(2)); again != finished {
		t.Fatalf("the resent finish answered %s, want %s", again, finished)
	}
	if runs, notes := r.runs["test.note"], r.notes(); runs != 1 || notes != 1 {
		t.Fatalf("the operation ran %d times for %d notes, want once", runs, notes)
	}
	// The finished execution still names its session, no execution runs any more, and the session itself stays open (upstream
	// test_worker_executions_contract.py:228, test_worker_operations_contract.py:109)
	facet := executions{r.st}
	if at, err := facet.ExecutionSession(t.Context(), streamExecution); err != nil || at != r.session {
		t.Fatalf("ExecutionSession() of the finished execution = %q, %v, want %s", at, err, r.session)
	}
	if live, err := facet.LiveWorker(t.Context()); err != nil || live {
		t.Fatalf("LiveWorker() once the only execution finished = %v, %v, want false", live, err)
	}
	if ended := fencedText(t, r.st, `SELECT COALESCE(ended_at, '') FROM sessions WHERE id = ?`, r.session); ended != "" {
		t.Fatalf("the finish ended the session at %s", ended)
	}
}

// The finish shrinks the read receipts of the execution to the retired marker, so their resend is stale_generation, while the digest
// stays and a changed resend still conflicts and the mutation receipts replay. Every live descendant of the execution ends with it and
// has its read receipts retired, so its late write is refused, and an execution whose id only starts like the finished one is untouched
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
		t.Fatalf("the session read answered %s", view)
	}
	r.wrote("test.read", `{"text":"row"}`, r.at(2))
	kept := r.wrote("test.note", `{"text":"kept"}`, r.at(3))
	r.wrote(workers.OpFinish, `{}`, r.at(4))
	r.refused(fault.ReasonStaleGeneration, "test.view", `{}`, r.at(1))
	r.refused(fault.ReasonStaleGeneration, "test.read", `{"text":"row"}`, r.at(2))
	r.refused(fault.ReasonAdmissionConflict, "test.read", `{"text":"other"}`, r.at(2))
	if again := r.wrote("test.note", `{"text":"kept"}`, r.at(3)); again != kept {
		t.Fatalf("the mutation receipt answered %s after the finish, want %s", again, kept)
	}
	for sequence, want := range map[int]string{1: retiredReceipt, 2: retiredReceipt, 3: kept, 4: `{"status":"terminal"}`} {
		if got := r.stored(streamExecution, sequence); got != want {
			t.Errorf("the receipt at %d stores %s, want %s", sequence, got, want)
		}
	}
	if status, stored := r.status(child), r.stored(child, 1); status != string(workers.StatusTerminal) || stored != retiredReceipt {
		t.Fatalf("the child is %s with its read receipt %s, want terminal and retired", status, stored)
	}
	r.refused(fault.ReasonStaleGeneration, "test.note", `{"text":"late"}`, workers.Ident{Epoch: r.epoch, Execution: child,
		Session: childSession, Sequence: 2})
	if status := r.status(sibling); status != string(workers.StatusRunning) {
		t.Fatalf("an execution outside the descendants is %s", status)
	}
	if runs := r.runs["test.view"] + r.runs["test.read"]; runs != 2 {
		t.Fatalf("the reads ran %d times, want 2", runs)
	}
}

// The revision of the session moves only when the operation changed a row: a read leaves it, an update that matches no row leaves it, a
// change moves it, an update that matches the row moves it with the values unchanged, the finish always moves it, and a replay leaves it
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
			t.Fatalf("after %s the revision is %d, want %d", step.operation, now, start+step.moved)
		}
	}
	r.wrote("test.note", `{"text":"x"}`, r.at(4))
	if now := r.revision(r.session); now != start+3 {
		t.Fatalf("the replay moved the revision to %d", now)
	}
}

// The digest covers the payload as JSON reads it: spacing and key order do not count, while an absent key and a key holding null, an
// int and a float of the same value, the same payload under another operation, and a split surrogate pair and its character each are
// two payloads. An escaped surrogate pair reads as its character
func TestReceiptDigestTellsPayloadsApart(t *testing.T) {
	t.Parallel()
	r := newStreamRig(t, t.TempDir())
	first := r.wrote("test.note", `{"text":"😀"}`, r.at(1))
	r.refused(fault.ReasonAdmissionConflict, "test.note", "{\"text\":\"\xed\xa0\xbd\xed\xb8\x80\"}", r.at(1))
	// The JSON text of the pair as two \u escapes, with rune 92 for each backslash
	escaped := strings.ReplaceAll(`{"text":"%ud83d%ude00"}`, "%", string(rune(92)))
	if again := r.wrote("test.note", escaped, r.at(1)); again != first {
		t.Fatalf("the escaped pair %s answered %s, want the replay %s", escaped, again, first)
	}
	r.wrote("test.note", `{"text":"a","n":1}`, r.at(2))
	r.wrote("test.note", `{"n":1, "text":"a"}`, r.at(2))
	for _, other := range []string{`{"text":"a","n":1,"extra":null}`, `{"text":"a","n":1.0}`, `{"text":"a"}`} {
		r.refused(fault.ReasonAdmissionConflict, "test.note", other, r.at(2))
	}
	r.refused(fault.ReasonAdmissionConflict, "test.read", `{"text":"a","n":1}`, r.at(2))
	if runs := r.runs["test.note"]; runs != 2 {
		t.Fatalf("the operation ran %d times, want 2", runs)
	}
}

// Only the exact resend of a publication that moved the execution, still addressed to the parent it left, resolves to the session the
// execution is on now and replays. Another payload addressed to the parent is checked against the parent, and the same payload sent to
// the continuation is no replay. The revision that moves is the parent's, the session the publication addressed
func TestReceiptResolvesOnlyAnExactPublicationResend(t *testing.T) {
	t.Parallel()
	r := newStreamRig(t, t.TempDir())
	child := authoritySession(t, r.st)
	payload := `{"child":"` + child + `"}`
	start := r.revision(r.session)
	first := r.wrote("test.publish", payload, r.at(1))
	if on := fencedText(t, r.st, `SELECT session_id FROM worker_executions WHERE execution_id = ?`, streamExecution); on != child {
		t.Fatalf("the publication left the execution on %s", on)
	}
	if parent, moved := r.revision(r.session), r.revision(child); parent != start+1 || moved != 0 {
		t.Fatalf("the publication moved the revisions to %d and %d, want %d and 0", parent, moved, start+1)
	}
	if again := r.wrote("test.publish", payload, r.at(1)); again != first {
		t.Fatalf("the resend to the parent answered %s, want %s", again, first)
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
		t.Fatalf("the publication ran %d times, want once", runs)
	}
	resolved, err := receiptAssignment(t.Context(), readDB(t, r.st), r.at(1), fencedText(t, r.st,
		`SELECT payload_digest FROM worker_receipts WHERE execution_id = ? AND sequence = 1`, streamExecution))
	if err != nil || resolved.Session != child {
		t.Fatalf("receiptAssignment() = %+v, %v, want the execution on %s", resolved, err, child)
	}
}

// The watchers of this process hear of the sessions a write changed once it committed, and a read tells them nothing
func TestReceiptTellsTheWatchersWhatChanged(t *testing.T) {
	r := newStreamRig(t, t.TempDir())
	changes, stop := r.st.Subscribe()
	t.Cleanup(stop)
	streamHeard(changes)
	r.wrote("test.note", `{"text":"seen"}`, r.at(1))
	if heard := streamHeard(changes); !slices.Contains(heard, r.session) {
		t.Fatalf("the watchers heard %v, want %s", heard, r.session)
	}
	r.wrote("test.read", `{"text":"x"}`, r.at(2))
	if heard := streamHeard(changes); slices.Contains(heard, r.session) {
		t.Fatalf("a read told the watchers of %v", heard)
	}
}

// Register checks its inputs before the store, even under a stale epoch, then fences the epoch, requires the session and its current
// generation, and makes a registered execution at sequence 0 that keeps the digest of its secret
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
				t.Fatalf("Register() with a bad %s under epoch %d = %v, want invalid_params for it", c.field, at, err)
			}
		}
	}
	for _, at := range []authority.Epoch{epoch + 1, 0} {
		_, err := facet.Register(ctx, at, streamExecution, session, 0, workers.KindCron, streamSecret, false)
		staleEpoch(t, err, "a registration under epoch "+at.String())
	}
	_, err := facet.Register(ctx, epoch, streamExecution, "absent", 0, workers.KindCron, streamSecret, false)
	refusedWith(t, err, fault.ReasonNotFound, "a registration on a missing session")
	_, err = facet.Register(ctx, epoch, streamExecution, session, 7, workers.KindCron, streamSecret, false)
	refusedWith(t, err, fault.ReasonStaleGeneration, "a registration at another generation")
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
		t.Fatalf("the execution keeps %s, want the digest of its secret %s", stored, digest)
	}
	// Epochs and executions belong to one store file: an epoch this file began fences nothing in another, which numbers its own
	elsewhere, _ := openTestStore(t, t.TempDir())
	there := authoritySession(t, elsewhere)
	_, err = executions{elsewhere}.Register(ctx, epoch, streamExecution, there, 0, workers.KindCron, streamSecret, false)
	staleEpoch(t, err, "a registration under the epoch of another store file")
	theirs := begunEpoch(t, elsewhere, "elsewhere")
	if record, err := (executions{elsewhere}).Register(ctx, theirs, streamExecution, there, 0, workers.KindCron, streamSecret,
		false); err != nil || record.Session != there || record.Sequence != 0 {
		t.Fatalf("the registration in the other store file = %+v, %v", record, err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM worker_executions`); n != 1 {
		t.Fatalf("the first store file holds %d executions, want 1", n)
	}
}

// The lineage-wide reads probe one index per session: the live executions through the session and status index, and the inputs through
// the pending index of the ledger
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

// lineageStatement is one statement a lineageTrace ran, with its arguments
type lineageStatement struct {
	query string
	args  []any
}

// lineageTrace runs the statements of the steps it is handed on the database and keeps each one, so a test reads the very statements
// a step ran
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

// The live executions of a whole runtime lineage are one read of worker_executions, and that very statement goes through the session and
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
		t.Fatalf("the reopened store has %d session and status indexes of the executions, want 1", n)
	}
	lineage, err := runtimeLineage(ctx, trace.db, root)
	if err != nil || len(lineage) != 3 {
		t.Fatalf("the lineage of the chain is %v, %v, want its three sessions", lineage, err)
	}
	states, err := liveWorkers(ctx, trace, root)
	if err != nil || len(states) != 0 {
		t.Fatalf("liveWorkers() = %v, %v, want no live execution", states, err)
	}
	var probes []lineageStatement
	for _, statement := range trace.seen {
		if strings.Contains(statement.query, "FROM worker_executions") {
			probes = append(probes, statement)
		}
	}
	if len(probes) != 1 {
		t.Fatalf("the live work of the lineage took %d reads of the executions, want 1: %v", len(probes), probes)
	}
	ledgerPlan(t, trace.db, "idx_worker_executions_session_status", probes[0].query, probes[0].args...)
}

// The exact registration sent again answers the row as it is, and any difference is admission_conflict: another kind, another secret,
// another session, and the same registration under a newer epoch, which only an adoption reaches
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
		t.Fatalf("the resent registration answered %+v, %v, want %+v", again, err, first)
	}
	for what, register := range map[string]func() error{
		"another kind": func() error {
			_, err := facet.Register(ctx, epoch, streamExecution, session, 0, workers.KindKanban, streamSecret, false)
			return err
		},
		"another secret": func() error {
			_, err := facet.Register(ctx, epoch, streamExecution, session, 0, workers.KindCompute, "a-different-secret-0123456789", false)
			return err
		},
		"another session": func() error {
			_, err := facet.Register(ctx, epoch, streamExecution, other, 0, workers.KindCompute, streamSecret, false)
			return err
		},
	} {
		refusedWith(t, register(), fault.ReasonAdmissionConflict, what)
	}
	rotated := begunEpoch(t, st, "rotated")
	_, err = facet.Register(ctx, rotated, streamExecution, session, 0, workers.KindCompute, streamSecret, false)
	refusedWith(t, err, fault.ReasonAdmissionConflict, "the same registration under a newer epoch")
}

// One live execution holds the whole runtime lineage of its session: a second registration on the session, on its continuation and on
// a local conversation and the session it routes to are each stale_generation, while a branch, a conversation of its own, registers.
// The queue of the local conversation waits behind the execution on the session it routes to. The lineage of a session that a local
// conversation ran through reaches the conversation from the session, and the other way round, and a session whose conversation receipt
// is torn has no lineage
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
	refusedWith(t, register("exec-2", session), fault.ReasonStaleGeneration, "a second execution on the session")
	fencedExec(t, st, `UPDATE sessions SET ended_at = 2, end_reason = 'compression' WHERE id = ?`, session)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, relation, conversation_id, parent_session_id, started_at)
		VALUES ('continued', 'default', 'app', 'continuation', ?, ?, 3), ('branched', 'default', 'app', 'branch', 'branched', ?, 4)`,
		session, session, session)
	refusedWith(t, register("exec-continued", "continued"), fault.ReasonStaleGeneration, "an execution on the continuation")
	if err := register("exec-branched", "branched"); err != nil {
		t.Fatalf("an execution on a branch did not register: %v", err)
	}
	// A local conversation that a reset moved to a new session: its receipt targets that session and lists both, and the new session
	// keeps the creation id of the conversation as its chat id and names the session the reset ended in its model settings
	logical, physical := authority.LocalID("default", "local:p", "r"), "physical"
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, conversation_id, started_at, ended_at, end_reason)
		VALUES (?, 'default', 'app', ?, 5, 6, ?)`, logical, logical, sessions.EndReset)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, conversation_id, parent_session_id, chat_id, model_config, started_at)
		VALUES (?, 'default', 'app', ?, ?, ?, json_object(?, ?), 7)`, physical, physical, logical, logical, resetMarker, logical)
	fencedExec(t, st, `INSERT INTO session_receipts (session_id, profile, principal_id, request_id, route, target_id, entry_json,
		policy_json, lineage_json, created_at) VALUES (?, 'default', 'local:p', 'r', 'local:route', ?, '{}', '{}', ?, 1)`, logical, physical,
		`["`+logical+`","`+physical+`"]`)
	if err := register("exec-physical", physical); err != nil {
		t.Fatalf("an execution on the session a local conversation routes to did not register: %v", err)
	}
	refusedWith(t, register("exec-logical", logical), fault.ReasonStaleGeneration, "an execution on the local conversation")
	// The queue of the local conversation waits behind the execution on the session it routes to: the claim takes nothing and the input
	// stays queued (upstream test_worker_lineage_exclusion.py:40)
	ledgerInsert(t, st, "later", logical, "[]", "queued", "", nil, nil)
	if claimed, moved, err := (ledger{st}).Claim(ctx, epoch, logical, nil, authority.QueueHead{}); err != nil || claimed != nil || moved {
		t.Fatalf("a claim on the local conversation beside the execution on its routed session = %+v, %v, %v, want nothing", claimed, moved,
			err)
	}
	if status := fencedText(t, st, `SELECT status FROM admissions WHERE admission_id = 'later'`); status != "queued" {
		t.Fatalf("the input waiting behind the execution is %s, want queued", status)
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
			t.Errorf("the lineage of %s is %v, want %v", id, got, wanted)
		}
	}
	states, err := liveWorkers(ctx, db, logical)
	if err != nil || len(states) != 1 || !states[string(workers.StatusRegistered)] {
		t.Fatalf("liveWorkers() = %v, %v, want the registered execution on the routed session", states, err)
	}
	if states, err := liveWorkers(ctx, db, "branched"); err != nil || len(states) != 1 || !states[string(workers.StatusRegistered)] {
		t.Fatalf("liveWorkers() of the branch = %v, %v, want its own registered execution", states, err)
	}
	// A receipt whose lineage does not end at its target does not validate
	broken := authority.LocalID("default", "local:p", "broken")
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, conversation_id, started_at) VALUES (?, 'default', 'app', ?, 8)`, broken,
		broken)
	fencedExec(t, st, `INSERT INTO session_receipts (session_id, profile, principal_id, request_id, route, target_id, entry_json,
		policy_json, created_at) VALUES (?, 'default', 'local:p', 'broken', 'local:broken', ?, '{}', '{}', 1)`, broken, physical)
	_, err = runtimeLineage(ctx, db, broken)
	refusedWith(t, err, fault.ReasonStorageUnavailable, "the lineage of a receipt that does not validate")
	refusedWith(t, register("exec-broken", broken), fault.ReasonStorageUnavailable, "a registration on a receipt that does not validate")
	// A session whose chat id names a receipt whose stored lineage is not a list of session ids can't tell whether it belongs to that
	// conversation, so its lineage is storage_unavailable and nothing registers on it, while a read of the session still goes through
	torn := authority.LocalID("default", "local:p", "torn")
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, conversation_id, started_at) VALUES (?, 'default', 'app', ?, 9)`, torn, torn)
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, conversation_id, chat_id, started_at) VALUES ('stray', 'default', 'app',
		'stray', ?, 10)`, torn)
	fencedExec(t, st, `INSERT INTO session_receipts (session_id, profile, principal_id, request_id, route, target_id, entry_json,
		policy_json, lineage_json, created_at) VALUES (?, 'default', 'local:p', 'torn', 'local:torn', 'stray', '{}', '{}', 'not a list', 1)`,
		torn)
	_, err = runtimeLineage(ctx, db, "stray")
	refusedWith(t, err, fault.ReasonStorageUnavailable, "the lineage of a session whose conversation receipt is torn")
	refusedWith(t, register("exec-stray", "stray"), fault.ReasonStorageUnavailable,
		"a registration on a session whose conversation receipt is torn")
	if owner, err := receiptOwner(ctx, db, "stray"); err != nil || owner != "stray" {
		t.Fatalf("receiptOwner() of the session beside a torn receipt = %q, %v, want the session itself", owner, err)
	}
}

// The runtime lineage walks one compression step per round, and the last of its lineageRounds rounds must find nothing new: a chain of
// lineageRounds sessions is read whole from either end and from its middle, and a chain one session longer is refused as
// storage_unavailable from its first session while its middle is still read whole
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
	chain("whole-", lineageRounds)
	chain("long-", lineageRounds+1)
	db := readDB(t, st)
	for _, from := range []string{"whole-1", "whole-500", "whole-" + strconv.Itoa(lineageRounds)} {
		lineage, err := runtimeLineage(ctx, db, from)
		if err != nil || len(lineage) != lineageRounds {
			t.Fatalf("the lineage from %s holds %d sessions, %v, want %d", from, len(lineage), err, lineageRounds)
		}
	}
	_, err := runtimeLineage(ctx, db, "long-1")
	refusedWith(t, err, fault.ReasonStorageUnavailable, "a chain one session past the rounds of the walk")
	if lineage, err := runtimeLineage(ctx, db, "long-500"); err != nil || len(lineage) != lineageRounds+1 {
		t.Fatalf("the lineage from the middle of the longer chain holds %d sessions, %v, want %d", len(lineage), err, lineageRounds+1)
	}
}

// An idle registration waits while an input is queued, started or unknown in the conversation, and a plain one does not wait for a
// queued input. An input with an unknown outcome blocks every registration as unknown_execution, and an execution with an unknown
// outcome holds the conversation like any live one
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
	refusedWith(t, register("exec-idle", queued, true), fault.ReasonStaleGeneration, "an idle registration behind a queued input")
	if err := register("exec-plain", queued, false); err != nil {
		t.Fatalf("a registration behind a queued input: %v", err)
	}
	lost := authoritySession(t, st)
	ledgerInsert(t, st, "lost-input", lost, "[]", "unknown", "", int64(epoch), 0)
	err := register("exec-lost", lost, false)
	var unknown *fault.UnknownExecution
	if !errors.As(err, &unknown) || unknown.ID != lost {
		t.Fatalf("a registration behind an unknown input = %v, want unknown_execution for %s", err, lost)
	}
	refusedWith(t, register("exec-lost", lost, true), fault.ReasonStaleGeneration, "an idle registration behind an unknown input")
	held := authoritySession(t, st)
	streamExecute(t, st, "lost-run", held, "compute", "unknown", epoch)
	refusedWith(t, register("exec-held", held, false), fault.ReasonStaleGeneration, "a registration beside an unknown execution")
}

// Adopt answers a missing execution, another session and another generation in that order, refuses a secret that is not identity text
// before the store, and a wrong secret or a retired epoch with nothing changed. On proof it moves the execution and the input of its
// turn, which takeover left unknown, under the new epoch as running and started, and the execution writes there. A terminal execution
// is stale_generation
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
			t.Fatalf("%s left the execution %s", what, got)
		}
	}
	unchanged("the takeover")
	_, err := facet.Adopt(ctx, rotated, "ghost", session, 0, streamSecret)
	refusedWith(t, err, fault.ReasonNotFound, "the adoption of a missing execution")
	_, err = facet.Adopt(ctx, rotated, streamExecution, elsewhere, 0, streamSecret)
	refusedWith(t, err, fault.ReasonPermissionDenied, "the adoption on another session")
	_, err = facet.Adopt(ctx, rotated, streamExecution, session, 3, streamSecret)
	refusedWith(t, err, fault.ReasonStaleGeneration, "the adoption at another generation")
	_, err = facet.Adopt(ctx, 99, streamExecution, session, 0, "")
	refusedWith(t, err, fault.ReasonInvalidParams, "the adoption with an empty secret")
	_, err = facet.Adopt(ctx, rotated, streamExecution, session, 0, "wrong-secret-0123456789abcd")
	var denied *fault.ProofRejected
	if !errors.As(err, &denied) {
		t.Fatalf("the adoption with a wrong secret = %v, want permission_denied", err)
	}
	unchanged("the wrong secret")
	_, err = facet.Adopt(ctx, epoch, streamExecution, session, 0, streamSecret)
	staleEpoch(t, err, "the adoption under the retired epoch")
	unchanged("the retired epoch")
	if status := fencedText(t, st, `SELECT status FROM admissions WHERE admission_id = 'input'`); status != "unknown" {
		t.Fatalf("the takeover left the input %s", status)
	}
	record, err := facet.Adopt(ctx, rotated, streamExecution, session, 0, streamSecret)
	want := workers.Record{Execution: streamExecution, Session: session, Kind: workers.KindCompute, Epoch: rotated, Status: workers.StatusRunning}
	if err != nil || record != want {
		t.Fatalf("Adopt() = %+v, %v, want %+v", record, err, want)
	}
	if got := fencedText(t, st, `SELECT status || ':' || owner_epoch || ':' || generation FROM admissions WHERE admission_id = 'input'`); got !=
		"started:"+rotated.String()+":0" {
		t.Fatalf("the input of the adopted execution is %s", got)
	}
	ops := map[string]operation{workers.OpFinish: finishExecution}
	answer, err := st.receipt(ctx, workers.Ident{Epoch: rotated, Execution: streamExecution, Session: session, Sequence: 1}, workers.OpFinish,
		json.RawMessage(`{}`), ops)
	if err != nil || string(answer) != `{"status":"terminal"}` {
		t.Fatalf("the adopted execution finished with %s, %v", answer, err)
	}
	_, err = facet.Adopt(ctx, rotated, streamExecution, session, 0, streamSecret)
	refusedWith(t, err, fault.ReasonStaleGeneration, "the adoption of a terminal execution")
}

// An execution reserved for an input is adopted only under the epoch that reserved it, so a late handshake can't revive an input that
// takeover left unknown, and an execution whose turn two inputs claim is admission_conflict with nothing moved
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
	staleEpoch(t, err, "the adoption of an execution another epoch reserved")
	if _, err := facet.Register(ctx, rotated, "exec-paired", pairedOn, 0, workers.KindCompute, streamSecret, false); err != nil {
		t.Fatal(err)
	}
	ledgerInsert(t, st, "one", pairedOn, "[]", "started", "", int64(rotated), 0)
	ledgerInsert(t, st, "two", linkedFrom, `["`+pairedOn+`"]`, "started", "", int64(rotated), 0)
	_, err = facet.Adopt(ctx, rotated, "exec-paired", pairedOn, 0, streamSecret)
	refusedWith(t, err, fault.ReasonAdmissionConflict, "the adoption of an execution two inputs claim")
	if status := fencedText(t, st, `SELECT status FROM worker_executions WHERE execution_id = 'exec-paired'`); status != "registered" {
		t.Fatalf("the refused adoption left the execution %s", status)
	}
	// The execution ReserveAdmission reserved for a running input proves itself with the claim of its scope: after the takeover of the
	// epoch that reserved it the claim check still answers it, unknown, and its adoption under the new epoch is stale_epoch all the same
	// (upstream test_worker_executions_contract.py:188)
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
		t.Fatalf("the claim check of the reserved execution after the takeover = %+v, %v, want it unknown under epoch %d", record, err,
			rotated)
	}
	_, err = facet.Adopt(ctx, third, scope.Execution, scope.Session, scope.Generation, claim)
	staleEpoch(t, err, "the adoption under a new epoch of an execution reserved for an input")
	if status := fencedText(t, st, `SELECT status || ':' || owner_epoch FROM worker_executions WHERE execution_id = ?`, scope.Execution); status !=
		"unknown:"+rotated.String() {
		t.Fatalf("the refused adoption left the reserved execution %s", status)
	}
}

// A reset ends every unknown execution on its sessions that no input reserved, with its descendants and its read receipts retired, and
// leaves an unknown execution reserved for an input, a running one and one on another session as they are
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
			t.Errorf("the execution %s is %s, want %s", id, got, want)
		}
	}
	for sequence, want := range map[int]string{1: retiredReceipt, 2: `{"count":1}`} {
		if got := fencedText(t, st, `SELECT result_json FROM worker_receipts WHERE execution_id = ? AND sequence = ?`, orphan, sequence); got !=
			want {
			t.Errorf("the receipt at %d stores %s, want %s", sequence, got, want)
		}
	}
}

// The retired marker is read as JSON, so its spacing does not count, and any other object is a result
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

// A stored answer that is not JSON text can be neither replayed nor told apart from the retired marker, so the exact resend at its place
// is storage_unavailable and runs nothing, while a resend with another payload is admission_conflict, the digest coming first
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
		t.Fatalf("the refused resends ran the operation %d times for %d notes with the stream at %d, want 0, 0 and 1", runs, notes, sequence)
	}
}

// A stored execution with a kind or status the contract does not have is refused as storage_unavailable, and never answered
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
		refusedWith(t, err, fault.ReasonStorageUnavailable, "the record of a row outside the contract")
	}
}

// A failure after the operation wrote, here the insert of the receipt that a trigger refuses, takes back everything the attempt wrote:
// the change of the operation, the place in the stream and the revision. The same write sent again then lands once and replays after a
// reopen. A lone surrogate is part of the digest, so the text with the replacement character in its place is another payload
func TestReceiptRollsBackTheOperationWithAFailedReceipt(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"once", "a\xed\xa0\x80b"} {
		r := newStreamRig(t, t.TempDir())
		payload := `{"text":"` + text + `"}`
		revision := r.revision(r.session)
		fencedExec(t, r.st, `CREATE TRIGGER receipt_refused BEFORE INSERT ON worker_receipts BEGIN SELECT RAISE(ABORT, 'receipt refused'); END`)
		_, err := r.write("test.note", payload, r.at(1))
		if !errors.Is(err, fault.ErrPermanent) {
			t.Fatalf("the write of %q whose receipt failed = %v, want the permanent store failure", text, err)
		}
		if runs, notes, sequence, now := r.runs["test.note"], r.notes(), r.sequence(streamExecution), r.revision(r.session); runs != 1 ||
			notes != 0 || sequence != 0 || now != revision {
			t.Fatalf("the failed receipt of %q ran the operation %d times and left %d notes, the stream at %d and the revision at %d, want 1, "+
				"0, 0 and %d", text, runs, notes, sequence, now, revision)
		}
		if n := readCount(t, r.st, `SELECT COUNT(*) FROM worker_receipts`); n != 0 {
			t.Fatalf("the failed receipt of %q left %d receipts", text, n)
		}
		fencedExec(t, r.st, `DROP TRIGGER receipt_refused`)
		first := r.wrote("test.note", payload, r.at(1))
		if err := r.st.LetGo(); err != nil {
			t.Fatal(err)
		}
		if again := r.wrote("test.note", payload, r.at(1)); again != first {
			t.Fatalf("the resend of %q after the reopen answered %s, want %s", text, again, first)
		}
		if text != "once" {
			r.refused(fault.ReasonAdmissionConflict, "test.note", "{\"text\":\"a\xef\xbf\xbdb\"}", r.at(1))
		}
		if runs, notes, sequence, now := r.runs["test.note"], r.notes(), r.sequence(streamExecution), r.revision(r.session); runs != 2 ||
			notes != 1 || sequence != 1 || now != revision+1 {
			t.Fatalf("after the write of %q landed the operation ran %d times for %d notes, the stream is at %d and the revision at %d, "+
				"want 2, 1, 1 and %d", text, runs, notes, sequence, now, revision+1)
		}
	}
}

// The epoch that owns the execution is checked before the stored receipt and before the end of the execution: before the adoption the
// exact resend of a committed receipt under the new epoch is stale_epoch and runs nothing, after it the receipt that the earlier epoch
// committed replays under the new one, and once the execution ended, a write under a later epoch is stale_epoch rather than
// stale_generation while its adoption is stale_generation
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
	staleEpoch(t, err, "the exact resend under the new epoch before the adoption")
	_, err = r.write("test.note", `{"text":"kept"}`, r.at(1))
	staleEpoch(t, err, "the exact resend under the retired epoch")
	if _, err := facet.Adopt(ctx, rotated, streamExecution, r.session, 0, streamSecret); err != nil {
		t.Fatalf("Adopt() = %v", err)
	}
	if again := r.wrote("test.note", `{"text":"kept"}`, moved); again != first {
		t.Fatalf("the resend under the new epoch after the adoption answered %s, want %s", again, first)
	}
	if runs := r.runs["test.note"]; runs != 1 {
		t.Fatalf("the operation ran %d times, want once", runs)
	}
	ended := r.at(2)
	ended.Epoch = rotated
	r.wrote(workers.OpFinish, `{}`, ended)
	third := begunEpoch(t, r.st, "third")
	if got := fencedText(t, r.st, `SELECT status || ':' || owner_epoch FROM worker_executions WHERE execution_id = ?`, streamExecution); got !=
		"terminal:"+rotated.String() {
		t.Fatalf("the takeover of the epoch left the ended execution %s", got)
	}
	late := r.at(3)
	late.Epoch = third
	_, err = r.write("test.note", `{"text":"late"}`, late)
	staleEpoch(t, err, "a write under a later epoch to an execution an earlier epoch ended")
	resent := ended
	resent.Epoch = third
	_, err = r.write(workers.OpFinish, `{}`, resent)
	staleEpoch(t, err, "the finish sent again under a later epoch")
	_, err = facet.Adopt(ctx, third, streamExecution, r.session, 0, streamSecret)
	refusedWith(t, err, fault.ReasonStaleGeneration, "the adoption of an ended execution under a later epoch")
	if runs, notes := r.runs["test.note"], r.notes(); runs != 1 || notes != 1 {
		t.Fatalf("the operation ran %d times for %d notes, want once", runs, notes)
	}
}

// An adoption whose secret does not prove the execution is permission_denied and changes nothing: the exact registration sent again
// still answers the execution as it was registered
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
		t.Fatalf("the adoption with a wrong secret = %v, want permission_denied", err)
	}
	if again, err := facet.Register(ctx, epoch, streamExecution, session, 0, workers.KindCompute, streamSecret, false); err != nil ||
		again != original || again.Status != workers.StatusRegistered {
		t.Fatalf("the registration after the refused adoption answered %+v, %v, want %+v", again, err, original)
	}
}

// An execution adopted under a new epoch keeps the turn of its input: a recovery before or after the adoption leaves the input started
// under the new epoch at its generation, the queue of the session claims nothing while it runs, the write of the execution lands, and the
// settlement of the input ends the execution, after which its receipt replays with nothing written and a new write is stale_generation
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
			t.Fatalf("Adopt() with a recovery first %v = %v", recoverFirst, err)
		}
		if marked, err := inputs.Recover(ctx, rotated); err != nil || marked != 0 {
			t.Fatalf("Recover() after the adoption = %d, %v, want nothing marked", marked, err)
		}
		if got := fencedText(t, r.st, `SELECT status || ':' || owner_epoch || ':' || generation FROM admissions WHERE admission_id = 'input'`); got !=
			"started:"+rotated.String()+":0" {
			t.Fatalf("the input of the adopted execution is %s", got)
		}
		if status := r.status(streamExecution); status != string(workers.StatusRunning) {
			t.Fatalf("the adopted execution is %s", status)
		}
		if claimed, _, err := inputs.Claim(ctx, rotated, r.session, nil, authority.QueueHead{}); err != nil || claimed != nil {
			t.Fatalf("Claim() while the adopted turn runs = %+v, %v, want nothing", claimed, err)
		}
		at := r.at(1)
		at.Epoch = rotated
		first := r.wrote("test.note", `{"text":"committed"}`, at)
		settled, err := inputs.Settle(ctx, authority.Fence{Epoch: rotated}, "input", authority.OutcomeCompleted, nil, nil, nil)
		if err != nil || settled.Status != authority.AdmissionTerminal {
			t.Fatalf("Settle() = %+v, %v, want the input terminal", settled, err)
		}
		if status := r.status(streamExecution); status != string(workers.StatusTerminal) {
			t.Fatalf("the settlement left the execution %s", status)
		}
		revision := r.revision(r.session)
		if again := r.wrote("test.note", `{"text":"committed"}`, at); again != first {
			t.Fatalf("the resend after the settlement answered %s, want %s", again, first)
		}
		if runs, notes, sequence, now := r.runs["test.note"], r.notes(), r.sequence(streamExecution), r.revision(r.session); runs != 1 ||
			notes != 1 || sequence != 1 || now != revision {
			t.Fatalf("the replay ran the operation %d times for %d notes with the stream at %d and the revision at %d, want 1, 1, 1 and %d",
				runs, notes, sequence, now, revision)
		}
		late := at
		late.Sequence = 2
		r.refused(fault.ReasonStaleGeneration, "test.note", `{"text":"late"}`, late)
	}
}

// The resolution of a turn that takeover left unknown ends the execution of the turn in the same write: when that end fails, the
// resolution commits nothing, so the turn stays unknown and the session and the execution stay as they were. Once it lands, also after the
// store let go of the file, the execution can't be adopted (stale_generation), its late write under the new epoch is stale_epoch and lands
// nothing, and the queue claims the next input (upstream test_runtime_adoption.py:52)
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
				t.Fatalf("the resolution whose execution could not end = %v, want the permanent store failure", err)
			}
			if status, now, ended := admStatus(t, st, first.ID), fencedText(t, st, row, session), fencedText(t, st, worker); status != "unknown:" ||
				now != before || ended != "unknown:"+epoch.String() {
				t.Fatalf("the failed resolution left the turn %q, the session %s and the execution %s, want unknown, %s and unknown under %d",
					status, now, ended, before, epoch)
			}
			fencedExec(t, st, `DROP TRIGGER refuse_end`)
		}
		resolved, err := l.ResolveUnknown(ctx, rotated, first.ID, claimed.Generation, "", nil)
		if err != nil || resolved.Status != authority.AdmissionTerminal || resolved.Outcome != authority.OutcomeInterrupted {
			t.Fatalf("ResolveUnknown() = %+v, %v, want the turn interrupted", resolved, err)
		}
		if ended := fencedText(t, st, worker); ended != "terminal:"+epoch.String() {
			t.Fatalf("the resolution left the execution %s, want it terminal", ended)
		}
		if err := st.LetGo(); err != nil {
			t.Fatal(err)
		}
		_, err = facet.Adopt(ctx, rotated, "worker", session, claimed.Generation, streamSecret)
		refusedWith(t, err, fault.ReasonStaleGeneration, "the adoption of the execution the resolution ended")
		late := workers.Ident{Epoch: rotated, Execution: "worker", Session: session, Generation: claimed.Generation, Sequence: 1}
		_, err = facet.Persist(ctx, late, workers.OpTranscriptAppend, json.RawMessage(`{"messages":[{"role":"ROLE_ASSISTANT","text":"late"}]}`))
		staleEpoch(t, err, "the late write of the execution the resolution ended")
		if n := readCount(t, st, `SELECT COUNT(*) FROM messages WHERE session_id = ?`, session); n != 0 {
			t.Fatalf("the session holds %d messages after the late write, want none", n)
		}
		admClaim(t, l, rotated, session, follower.ID)
	}
}

// ClaimOrigin answers the session it is asked about until a receipt of the execution records a move, and from then on the session the
// earliest publication left, whatever session it is asked about and after a second publication too. Another execution, or an id no
// receipt carries, answers the session it is asked about, and nothing is checked
func TestClaimOriginFollowsTheEarliestPublication(t *testing.T) {
	t.Parallel()
	r := newStreamRig(t, t.TempDir())
	child, grandchild := authoritySession(t, r.st), authoritySession(t, r.st)
	if got := r.origin(streamExecution, r.session); got != r.session {
		t.Fatalf("the origin before any receipt is %s, want %s", got, r.session)
	}
	r.wrote("test.note", `{"text":"usage"}`, r.at(1))
	if got := r.origin(streamExecution, r.session); got != r.session {
		t.Fatalf("the origin after a receipt that records no move is %s, want %s", got, r.session)
	}
	r.wrote(workers.OpCompressionPublish, `{"child":"`+child+`"}`, r.at(2))
	for _, asked := range []string{child, "anything"} {
		if got := r.origin(streamExecution, asked); got != r.session {
			t.Fatalf("the origin asked about %s after the publication is %s, want %s", asked, got, r.session)
		}
	}
	for _, execution := range []string{"exec-other", ""} {
		if got := r.origin(execution, child); got != child {
			t.Fatalf("the origin of execution %q is %s, want %s", execution, got, child)
		}
	}
	next := r.at(3)
	next.Session = child
	r.wrote(workers.OpCompressionPublish, `{"child":"`+grandchild+`"}`, next)
	if got := r.origin(streamExecution, grandchild); got != r.session {
		t.Fatalf("the origin after a second publication is %s, want the session the execution started on, %s", got, r.session)
	}
}

// Only the exact publication that committed at its place, sent again to the parent it left, resolves to the session the execution is on
// now. Another payload at that place, the same payload at a place it did not take, and the place of another receipt are each checked
// against the parent and refused as permission_denied, a request addressed to the session the execution is on resolves to it, and none
// of the reads writes anything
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
		refusedWith(t, err, fault.ReasonPermissionDenied, "the publication "+c.payload+" at place "+strconv.FormatInt(c.sequence, 10))
	}
	current := r.at(3)
	current.Session = child
	r.targeted(child, current, workers.OpCompressionPublish, publication)
	if runs, onParent, onChild, place := r.runs["test.publish"], r.revision(r.session), r.revision(child), r.sequence(streamExecution); runs !=
		1 || onParent != parent || onChild != moved || place != sequence {
		t.Fatalf("the reads ran the publication %d times and left the revisions at %d and %d and the stream at %d, want 1, %d, %d and %d",
			runs, onParent, onChild, place, parent, moved, sequence)
	}
}

// Every operation but compression.publish answers the session it addresses without a read: an execution no row has, a generation no
// session has and a payload that is not JSON text change nothing
func TestPublicationTargetAnswersOtherOperationsWithoutReading(t *testing.T) {
	t.Parallel()
	r, _, publication := publishedRig(t)
	ghost := workers.Ident{Execution: "exec-other", Session: r.session, Generation: 9, Sequence: 2}
	for _, operation := range []string{workers.OpMainUsage, "compression.lock", "", "test.publish"} {
		r.targeted(r.session, ghost, operation, publication)
		r.targeted(r.session, ghost, operation, `{`)
	}
}

// A second publication keeps the claim on the session the execution started on, and each committed publication sent again to the
// session it left resolves to the session the execution is on now. The first publication sent to the session it moved the execution to
// is no replay: its digest covers the session it addresses, so it is checked there and refused
func TestPublicationTargetKeepsTheOriginAndTheFirstReplay(t *testing.T) {
	t.Parallel()
	r, child, first := publishedRig(t)
	grandchild := authoritySession(t, r.st)
	second := `{"child":"` + grandchild + `"}`
	onChild := r.at(3)
	onChild.Session = child
	r.wrote(workers.OpCompressionPublish, second, onChild)
	if got := r.origin(streamExecution, grandchild); got != r.session {
		t.Fatalf("the origin after the second publication is %s, want %s", got, r.session)
	}
	r.targeted(grandchild, r.at(2), workers.OpCompressionPublish, first)
	r.targeted(grandchild, onChild, workers.OpCompressionPublish, second)
	resent := r.at(2)
	resent.Session = child
	_, err := r.target(resent, workers.OpCompressionPublish, first)
	refusedWith(t, err, fault.ReasonPermissionDenied, "the first publication sent to the session it moved the execution to")
}

// Before any move a publication request is the assignment of the session it addresses: its own session answers and another session is
// permission_denied. A payload that no receipt can hold, a list or one past workers.MaxPayload, is checked the same way, and text that is
// not JSON is invalid_params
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
	refusedWith(t, err, fault.ReasonPermissionDenied, "a publication addressed to a session the execution is not on")
	_, err = r.target(r.at(1), workers.OpCompressionPublish, `{`)
	refusedWith(t, err, fault.ReasonInvalidParams, "a publication whose payload is not JSON text")
}

// The checks of a publication request run in order: a missing or empty execution is not_found ahead of a stale generation, another
// payload addressed to the parent is permission_denied ahead of a stale generation, and the exact replay resolves onto the session the
// execution is on before the generation is checked there
func TestPublicationTargetResolutionOrder(t *testing.T) {
	t.Parallel()
	r, child, publication := publishedRig(t)
	for _, execution := range []string{"exec-other", ""} {
		at := r.at(2)
		at.Execution, at.Generation = execution, 9
		_, err := r.target(at, workers.OpCompressionPublish, publication)
		refusedWith(t, err, fault.ReasonNotFound, "a publication request of execution "+strconv.Quote(execution))
	}
	stale := r.at(2)
	stale.Generation = 9
	_, err := r.target(stale, workers.OpCompressionPublish, `{"child":"`+child+`","source":"other"}`)
	refusedWith(t, err, fault.ReasonPermissionDenied, "another payload addressed to the parent at a stale generation")
	_, err = r.target(stale, workers.OpCompressionPublish, publication)
	refusedWith(t, err, fault.ReasonStaleGeneration, "the exact replay at a stale generation")
}
