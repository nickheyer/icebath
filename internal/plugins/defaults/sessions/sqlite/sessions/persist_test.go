package sessions

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// persistCopyWait is how long the copy of the file taken inside a receipt transaction waits for a step to get through
const persistCopyWait = 10 * time.Second

// persistRig is a compressing rig whose writes go through Persist, the one entry the receipt stream of an execution writes its session by
type persistRig struct {
	*compressingRig
}

// newPersistRig sets a rig up in a folder of its own
func newPersistRig(t *testing.T) *persistRig {
	t.Helper()
	return &persistRig{compressingRig: newCompressingRig(t)}
}

// facet returns the executions facet of the store as the worker contract declares it
func (r *persistRig) facet() workers.Executions {
	return executions{r.st}
}

// send runs Persist with the operation and the payload text as the write at at
func (r *persistRig) send(at workers.Ident, operation, payload string) (json.RawMessage, error) {
	return r.facet().Persist(r.t.Context(), at, operation, json.RawMessage(payload))
}

// sent runs a Persist that must land and returns its answer
func (r *persistRig) sent(at workers.Ident, operation, payload string) string {
	r.t.Helper()
	answer, err := r.send(at, operation, payload)
	if err != nil {
		r.t.Fatalf("Persist(%s, %s) at %d on %s: %v", operation, payload, at.Sequence, at.Session, err)
	}
	return string(answer)
}

// revision returns the runtime revision of the rig session
func (r *persistRig) revision() int {
	r.t.Helper()
	return readCount(r.t, r.st, `SELECT runtime_revision FROM sessions WHERE id = ?`, r.session)
}

// persistAt is a producer that sends every write at one place of the stream of the rig through Persist, so a typed verb sends again the
// write a raw payload committed at that place, or the other way round
type persistAt struct {
	r  *persistRig
	at workers.Ident
}

// Persist sends the write at the place of the producer
func (p persistAt) Persist(ctx context.Context, operation string, payload json.RawMessage) (json.RawMessage, error) {
	return p.r.facet().Persist(ctx, p.at, operation, payload)
}

// persistCrash is a receipted write the crash cases run: the operation with its payload, and the query that reads on the rig session what
// the write changes, with what it reads before the write and once the write landed
type persistCrash struct {
	name, operation, payload string
	query, before, landed    string
}

// persistCrashes returns the crash cases, upstream CRASH_OPERATIONS: the summary fallback streak, a transcript append and a main usage
// report
func persistCrashes() []persistCrash {
	return []persistCrash{
		{"fallback", workers.OpFallback, `{"value":7}`,
			`SELECT COALESCE(compression_fallback_streak, 0) FROM sessions WHERE id = ?`, "0", "7"},
		{"append", workers.OpTranscriptAppend, `{"messages":[{"role":"ROLE_ASSISTANT","text":"crash-window"}]}`,
			`SELECT COUNT(*) FROM messages WHERE session_id = ? AND content = 'crash-window'`, "0", "1"},
		{"usage", workers.OpMainUsage, `{"input_tokens":11,"api_call_count":1,"model":"model-x"}`,
			`SELECT COALESCE(input_tokens, 0) FROM sessions WHERE id = ?`, "0", "11"},
	}
}

// landsOnce sends the write of the crash case at place 1 twice and fails the test unless the first send lands the whole write and the
// second answers the same bytes: each send is one committed write transaction of the store, and after each the change reads as landed,
// the store keeps one receipt, the stream is at 1 and the revision of the session moved by one from revision
func (r *persistRig) landsOnce(c persistCrash, revision int) {
	r.t.Helper()
	var first string
	for attempt := range 2 {
		committed := r.st.writes.Load()
		answer := r.sent(r.at(r.session, 1), c.operation, c.payload)
		if n := r.st.writes.Load() - committed; n != 1 {
			r.t.Fatalf("send %d of %s committed %d write transactions, want 1", attempt+1, c.name, n)
		}
		if attempt == 0 {
			first = answer
		} else if answer != first {
			r.t.Fatalf("the resend of %s answered %s, want the first answer %s", c.name, answer, first)
		}
		if got := fencedText(r.t, r.st, c.query, r.session); got != c.landed {
			r.t.Fatalf("after send %d of %s the change reads %s, want %s", attempt+1, c.name, got, c.landed)
		}
		receipts := readCount(r.t, r.st, `SELECT COUNT(*) FROM worker_receipts`)
		if sequence, now := r.sequence(), r.revision(); receipts != 1 || sequence != 1 || now != revision+1 {
			r.t.Fatalf("after send %d of %s the store keeps %d receipts with the stream at %d and the revision at %d, want 1, 1 and %d",
				attempt+1, c.name, receipts, sequence, now, revision+1)
		}
	}
}

// persistStored returns every row of the file the store has open, as persistTables reads them
func persistStored(t *testing.T, st *store) []string {
	t.Helper()
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	return persistTables(t, db)
}

// persistTables returns every row of every ordinary table of the database, the tables behind the search indexes included, each as its
// table name and its column values, sorted, so two files that hold the same rows give the same list
func persistTables(t *testing.T, q querier) []string {
	t.Helper()
	var dump []string
	tables := firstColumn(t, q, `SELECT name FROM sqlite_master WHERE type = 'table' AND COALESCE(sql, '') NOT LIKE 'CREATE VIRTUAL TABLE%'
		ORDER BY name`)
	for _, table := range tables {
		rows, err := q.QueryContext(t.Context(), `SELECT * FROM `+sqlitex.Quote(table))
		if err != nil {
			t.Fatalf("reading the table %s: %v", table, err)
		}
		columns, err := rows.Columns()
		if err != nil {
			rows.Close()
			t.Fatalf("reading the columns of %s: %v", table, err)
		}
		for rows.Next() {
			values := make([]any, len(columns))
			targets := make([]any, len(columns))
			for i := range values {
				targets[i] = &values[i]
			}
			if err := rows.Scan(targets...); err != nil {
				rows.Close()
				t.Fatalf("reading a row of %s: %v", table, err)
			}
			row := table
			for i, value := range values {
				row += fmt.Sprintf(" %s=%#v", columns[i], value)
			}
			dump = append(dump, row)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			t.Fatalf("reading the rows of %s: %v", table, err)
		}
	}
	slices.Sort(dump)
	return dump
}

// persistDiff returns the rows that only one of the two dumps holds, each marked with the dump it is in
func persistDiff(want, got []string) string {
	var out []string
	for _, row := range want {
		if !slices.Contains(got, row) {
			out = append(out, "- "+row)
		}
	}
	for _, row := range got {
		if !slices.Contains(want, row) {
			out = append(out, "+ "+row)
		}
	}
	return strings.Join(out, "\n")
}

// persistSpaced returns the payload text indented over several lines: the same JSON object, written another way
func persistSpaced(t *testing.T, payload string) string {
	t.Helper()
	var out bytes.Buffer
	if err := json.Indent(&out, []byte(payload), "", "  "); err != nil {
		t.Fatalf("indenting %s: %v", payload, err)
	}
	return out.String()
}

// The table Persist runs holds exactly the operations of workers.PersistOperations, each once and each with its operation: the session
// family and the compression family together, with execution.finish from the session family. No operation that only ReserveChild or
// Ledger runs is in it
func TestPersistTableIsEveryPersistOperation(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ops := st.persistOps()
	want := slices.Sorted(slices.Values(workers.PersistOperations()))
	if len(slices.Compact(slices.Clone(want))) != len(want) {
		t.Fatalf("workers.PersistOperations() names an operation twice: %q", want)
	}
	if got := slices.Sorted(maps.Keys(ops)); !slices.Equal(got, want) {
		t.Fatalf("the table of Persist is %q, want %q", got, want)
	}
	for name, op := range ops {
		if op == nil {
			t.Errorf("the table of Persist has no operation for %s", name)
		}
	}
	for _, name := range append(workers.DelegationOperations(), workers.OpChildReserve) {
		if _, held := ops[name]; held {
			t.Errorf("the table of Persist runs %s, which only a verb of its own runs", name)
		}
	}
}

// The store declares the Receipts capability once the executions facet commits each composite change together with its receipt, through
// the earning method of persist.go
func TestPersistEarnsTheReceiptsCapability(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	if !st.Capabilities().Receipts {
		t.Fatal("the store with the receipt stream does not declare Receipts")
	}
	if _, earned := any(st).(receipting); !earned {
		t.Fatal("the store has no earnsReceipts")
	}
	if facts := declared(st); facts != st.Capabilities() || !facts.Receipts {
		t.Fatalf("the declared facts %+v differ from Capabilities() %+v", facts, st.Capabilities())
	}
}

// An operation outside the table of Persist is an invalid_params refusal for operation before the store: ahead of the sequence check, of
// a stale epoch and of the payload, which is not even read. child.reserve and the delegation operations have verbs of their own, and
// session.context, turn.release and compression.lock.release have no producer. A payload that is not a JSON object is invalid_params
// before the store too, and none of the refusals takes a place in the stream (upstream
// test_persist_operation_refuses_operations_outside_its_table_before_the_store)
func TestPersistRefusesOperationsOutsideItsTableBeforeTheStore(t *testing.T) {
	t.Parallel()
	r := newPersistRig(t)
	stale := r.at(r.session, 1)
	stale.Epoch = r.epoch + 7
	unplaced := stale
	unplaced.Sequence = 0
	outside := slices.Concat([]string{workers.OpChildReserve, "session.context", "turn.release", "compression.lock.release", "no.such", ""},
		workers.DelegationOperations())
	for _, operation := range outside {
		for _, at := range []workers.Ident{stale, unplaced} {
			_, err := r.send(at, operation, `not json`)
			if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "operation" {
				t.Fatalf("Persist(%q) at %d answered %v, want the invalid_params refusal for operation", operation, at.Sequence, err)
			}
		}
	}
	for _, payload := range []string{`[]`, `null`, `"x"`, `{`, ``} {
		_, err := r.send(stale, workers.OpFinish, payload)
		refusedWith(t, err, fault.ReasonInvalidParams, "execution.finish with the payload "+payload+" under a stale epoch")
	}
	if sequence, receipts := r.sequence(), readCount(t, r.st, `SELECT COUNT(*) FROM worker_receipts`); sequence != 0 || receipts != 0 {
		t.Fatalf("the refusals left the stream at %d with %d receipts, want 0 and 0", sequence, receipts)
	}
}

// A payload that no typed verb could send still meets the fences first: under a stale epoch it is stale_epoch, and under the live epoch
// the operation refuses it as invalid_params, with the place of the stream left free (upstream
// test_persist_operation_fences_before_the_payload_shape)
func TestPersistFencesBeforeThePayloadShape(t *testing.T) {
	t.Parallel()
	r := newPersistRig(t)
	stale := r.at(r.session, 1)
	stale.Epoch = r.epoch + 7
	for _, c := range []struct{ operation, payload string }{
		{workers.OpMainUsage, `{"unknown_key":1}`},
		{workers.OpCreate, `{}`},
		{workers.OpTranscriptAppend, `{"messages":[],"extra":1}`},
		{workers.OpFallback, `{"value":-1}`},
		{workers.OpCompressionPublish, `{}`},
	} {
		_, err := r.send(stale, c.operation, c.payload)
		staleEpoch(t, err, c.operation+" "+c.payload+" under a stale epoch")
		_, err = r.send(r.at(r.session, 1), c.operation, c.payload)
		refusedWith(t, err, fault.ReasonInvalidParams, c.operation+" "+c.payload+" under the live epoch")
	}
	if sequence := r.sequence(); sequence != 0 {
		t.Fatalf("the refused payloads moved the stream to %d", sequence)
	}
}

// A typed verb sends the payload a raw request sends, so the two share one receipt: the typed resend of a raw append replays it, the raw
// resend of a typed read replays that, and another payload at the place of the read conflicts. The transcript holds the one row and the
// stream took two places (upstream test_persist_operation_shares_the_typed_verbs_receipt)
func TestPersistSharesTheReceiptOfTheTypedVerbs(t *testing.T) {
	t.Parallel()
	r := newPersistRig(t)
	ctx := t.Context()
	raw := r.sent(r.at(r.session, 1), workers.OpTranscriptAppend, `{"messages":[{"role":"ROLE_ASSISTANT","text":"work"}]}`)
	var stored workers.AppendResult
	if err := json.Unmarshal([]byte(raw), &stored); err != nil || stored.Count != 1 || len(stored.Annotations) != 1 ||
		stored.Annotations[0].Row == nil {
		t.Fatalf("the raw append answered %s, %v, want one row and its annotation", raw, err)
	}
	typed, err := workers.AppendTranscript(ctx, persistAt{r: r, at: r.at(r.session, 1)},
		[]*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "work"}}, nil)
	if err != nil {
		t.Fatalf("the typed resend of the raw append: %v", err)
	}
	if typed.Count != 1 || len(typed.Annotations) != 1 || typed.Annotations[0].Row == nil ||
		*typed.Annotations[0].Row != *stored.Annotations[0].Row || typed.Annotations[0].UID != stored.Annotations[0].UID {
		t.Fatalf("the typed resend answered %+v, want the raw answer %s", typed, raw)
	}
	role, err := workers.TailRole(ctx, persistAt{r: r, at: r.at(r.session, 2)})
	if err != nil || role == "" {
		t.Fatalf("the typed read of the tail role = %q, %v", role, err)
	}
	if again := r.sent(r.at(r.session, 2), workers.OpTailRole, `{}`); again != `{"value":`+strconv.Quote(role)+`}` {
		t.Fatalf("the raw resend of the typed read answered %s, want the role %s", again, role)
	}
	_, err = r.send(r.at(r.session, 2), workers.OpTailRole, `{"other":1}`)
	refusedWith(t, err, fault.ReasonAdmissionConflict, "another payload at the place of the typed read")
	if rows, sequence := readCount(t, r.st, `SELECT COUNT(*) FROM messages WHERE session_id = ? AND content = 'work'`, r.session),
		r.sequence(); rows != 1 || sequence != 2 {
		t.Fatalf("the transcript holds %d rows of the append and the stream is at %d, want 1 and 2", rows, sequence)
	}
}

// Every write Persist runs answers its first answer to each resend, from every family of its table: the exact text, the same object
// spaced over several lines or with its keys in another order, and the exact text after the store let go of the file and opened it again
// each answer the same bytes, and none of them runs its operation again. After execution.finish, which replays its own answer, every
// change and every read without rows still replays, while the receipt of a read that carried rows is retired, so its resend is
// stale_generation, and so is a new write
func TestPersistReplaysTheFirstAnswer(t *testing.T) {
	t.Parallel()
	r := newPersistRig(t)
	compressingStored(t, r.st, r.session, compressingText(sessionsv1.Role_ROLE_USER, "a"))
	steps := []struct {
		operation, payload, reordered string
		// rows is a read whose answer carries rows, which the finish retires
		rows bool
	}{
		{workers.OpTitle, `{"title":"Persisted","source":"user"}`, `{"source":"user","title":"Persisted"}`, false},
		{workers.OpTranscriptAppend, `{"messages":[{"role":"ROLE_ASSISTANT","text":"work"}]}`,
			`{"messages":[{"text":"work","role":"ROLE_ASSISTANT"}]}`, false},
		{workers.OpTailRole, `{}`, ``, false},
		{workers.OpFallback, `{"value":3}`, ``, false},
		{workers.OpCompressionLineage, compressingTargetRead(r.session), ``, false},
		{workers.OpCompressionHistory, compressingHistoryRead(t, r.session), ``, true},
		{workers.OpCompressionArchive, r.archive(nil), ``, false},
		{workers.OpAuxUsage, `{"task":"title","input_tokens":3}`, `{"input_tokens":3,"task":"title"}`, false},
	}
	first := make([]string, len(steps))
	for i, step := range steps {
		at := r.at(r.session, int64(i+1))
		first[i] = r.sent(at, step.operation, step.payload)
		resends := []string{step.payload, persistSpaced(t, step.payload)}
		if step.reordered != "" {
			resends = append(resends, step.reordered)
		}
		for _, payload := range resends {
			if again := r.sent(at, step.operation, payload); again != first[i] {
				t.Fatalf("the resend %s of %s answered %s, want the first answer %s", payload, step.operation, again, first[i])
			}
		}
	}
	if rows, sequence := readCount(t, r.st, `SELECT COUNT(*) FROM messages WHERE session_id = ? AND content = 'work'`, r.session),
		r.sequence(); rows != 1 || sequence != len(steps) {
		t.Fatalf("after the resends the transcript holds %d rows of the append and the stream is at %d, want 1 and %d", rows, sequence,
			len(steps))
	}
	if err := r.st.LetGo(); err != nil {
		t.Fatal(err)
	}
	reopened := persistStored(t, r.st)
	for i, step := range steps {
		if again := r.sent(r.at(r.session, int64(i+1)), step.operation, step.payload); again != first[i] {
			t.Fatalf("the resend of %s after the reopen answered %s, want the first answer %s", step.operation, again, first[i])
		}
	}
	if after := persistStored(t, r.st); !slices.Equal(after, reopened) {
		t.Fatalf("the resends after the reopen changed the store:\n%s", persistDiff(reopened, after))
	}
	finish := r.at(r.session, int64(len(steps)+1))
	finished := r.sent(finish, workers.OpFinish, `{}`)
	if finished != `{"status":"terminal"}` {
		t.Fatalf("the finish answered %s", finished)
	}
	if again := r.sent(finish, workers.OpFinish, persistSpaced(t, `{}`)); again != finished {
		t.Fatalf("the resent finish answered %s, want %s", again, finished)
	}
	for i, step := range steps {
		at := r.at(r.session, int64(i+1))
		if step.rows {
			_, err := r.send(at, step.operation, step.payload)
			refusedWith(t, err, fault.ReasonStaleGeneration, "the resend of the read "+step.operation+" after the finish")
			continue
		}
		if again := r.sent(at, step.operation, step.payload); again != first[i] {
			t.Fatalf("the resend of %s after the finish answered %s, want the first answer %s", step.operation, again, first[i])
		}
	}
	_, err := r.send(r.at(r.session, int64(len(steps)+2)), workers.OpTailRole, `{}`)
	refusedWith(t, err, fault.ReasonStaleGeneration, "a new write after the finish")
}

// A process that ends inside the receipt transaction publishes nothing. The write is cut off after its operation changed the session
// inside the transaction and before its receipt went in, and a copy of the file taken through SQLite at that moment, which is what the
// file holds for whoever opens it after such an end, reads row for row as the store read before the write: no change of the operation, no
// receipt, the stream at 0 and the revision where it was. The cut off attempt left the store that way too, and the exact resend then lands
// the whole write once and replays it (upstream test_a_process_killed_inside_the_receipt_transaction_rolls_back_then_replays_exactly, with
// the transcript and usage cases of its CRASH_OPERATIONS)
func TestPersistEndedInsideTheReceiptPublishesNothing(t *testing.T) {
	t.Parallel()
	for _, c := range persistCrashes() {
		t.Run(c.name, func(t *testing.T) {
			r := newPersistRig(t)
			ctx := t.Context()
			if got := fencedText(t, r.st, c.query, r.session); got != c.before {
				t.Fatalf("before the write the change reads %s, want %s", got, c.before)
			}
			before, revision := persistStored(t, r.st), r.revision()
			r.st.mu.Lock()
			path := r.st.path
			r.st.mu.Unlock()
			image := filepath.Join(t.TempDir(), "image.db")
			ended := errors.New("the process ended inside the receipt transaction")
			var inside sql.NullString
			ops := r.st.persistOps()
			run := ops[c.operation]
			ops[c.operation] = func(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
				if _, err := run(ctx, tx, session, payload); err != nil {
					return nil, err
				}
				if err := tx.QueryRowContext(ctx, c.query, session).Scan(&inside); err != nil {
					return nil, err
				}
				if err := sqlitex.Copy(ctx, path, image, persistCopyWait); err != nil {
					return nil, err
				}
				return nil, ended
			}
			if _, err := r.st.receipt(ctx, r.at(r.session, 1), c.operation, json.RawMessage(c.payload), ops); !errors.Is(err, ended) {
				t.Fatalf("the write cut off inside its transaction answered %v, want the end of its process", err)
			}
			if inside.String != c.landed {
				t.Fatalf("inside the transaction the change read %s, want %s", inside.String, c.landed)
			}
			address, err := sqlitex.URI(image, "_pragma=busy_timeout(5000)")
			if err != nil {
				t.Fatal(err)
			}
			if left := persistTables(t, openDB(t, address)); !slices.Equal(left, before) {
				t.Fatalf("the file the ended process left differs from the store before the write:\n%s", persistDiff(before, left))
			}
			if after := persistStored(t, r.st); !slices.Equal(after, before) {
				t.Fatalf("the cut off write left the store changed:\n%s", persistDiff(before, after))
			}
			r.landsOnce(c, revision)
		})
	}
}

// A failure at any statement of the receipt transaction after the operation ran takes back everything the write did: the insert of the
// receipt, the move of the stream on the execution and the move of the revision on the session, each refused in turn by a trigger, leave
// every table as it was, and nothing of the write survives the store letting go of the file. The exact resend then lands the whole write
// once and replays it (upstream test_verb_is_one_transaction of test_worker_verbs.py and test_worker_leases.py)
func TestPersistRollsBackAtEveryStatementOfTheReceipt(t *testing.T) {
	t.Parallel()
	for _, c := range persistCrashes() {
		t.Run(c.name, func(t *testing.T) {
			r := newPersistRig(t)
			revision := r.revision()
			for _, failing := range []string{
				`BEFORE INSERT ON worker_receipts`,
				`BEFORE UPDATE ON worker_executions`,
				`BEFORE UPDATE OF runtime_revision ON sessions`,
			} {
				fencedExec(t, r.st, `CREATE TRIGGER persist_refused `+failing+`
					BEGIN SELECT RAISE(ABORT, 'the write was refused for the test'); END`)
				before := persistStored(t, r.st)
				if _, err := r.send(r.at(r.session, 1), c.operation, c.payload); !errors.Is(err, fault.ErrPermanent) {
					t.Fatalf("the write refused %s answered %v, want the permanent store failure", failing, err)
				}
				if after := persistStored(t, r.st); !slices.Equal(after, before) {
					t.Fatalf("the write refused %s left the store changed:\n%s", failing, persistDiff(before, after))
				}
				fencedExec(t, r.st, `DROP TRIGGER persist_refused`)
			}
			if err := r.st.LetGo(); err != nil {
				t.Fatal(err)
			}
			if got := fencedText(t, r.st, c.query, r.session); got != c.before {
				t.Fatalf("after the refused writes the reopened file reads the change as %s, want %s", got, c.before)
			}
			receipts := readCount(t, r.st, `SELECT COUNT(*) FROM worker_receipts`)
			if sequence, now := r.sequence(), r.revision(); receipts != 0 || sequence != 0 || now != revision {
				t.Fatalf("after the refused writes the reopened file keeps %d receipts with the stream at %d and the revision at %d, "+
					"want 0, 0 and %d", receipts, sequence, now, revision)
			}
			r.landsOnce(c, revision)
		})
	}
}

// One stream runs structured writes of the whole table on its session: the turn lease taken, a batch of three rows appended under it,
// with a user row whose text holds a lone surrogate stored with the replacement character, the reasoning of the reply kept and the tool
// result with its call id, each row answered with its row id, the exact resend replayed and another payload at its place conflicting, the
// same write addressed to another session refused as permission_denied and at another generation as stale_generation, an operation
// outside the table refused, the lease renewed and released on the session, a row named by its id adopted with its stored text lent, and
// the finish replayed, after which a new write is stale_generation (upstream test_runtime_worker_operations.py
// test_structured_worker_receipts_are_atomic_and_scoped)
func TestPersistStructuredReceiptsAreAtomicAndScoped(t *testing.T) {
	t.Parallel()
	r := newPersistRig(t)
	foreign := authoritySession(t, r.st)
	if got := r.sent(r.at(r.session, 1), workers.OpTurnAcquire, `{"holder":"worker-lease","ttl_seconds":300}`); got != `{"value":true}` {
		t.Fatalf("the turn acquire answered %s", got)
	}
	// lone is the JSON escape of a lone surrogate, and replaced the replacement character in UTF-8
	lone, replaced := "\\"+"ud800", "\xef\xbf\xbd"
	batch := `{"messages":[{"role":"ROLE_USER","text":"hello` + lone + `","sent":"wire"},` +
		`{"role":"ROLE_ASSISTANT","reasoning":"private reason","tool_calls":[{"id":"call1","name":"terminal","arguments":"{}"}]},` +
		`{"role":"ROLE_TOOL","text":"tool-marker","tool_call_id":"call1","tool_name":"terminal"}],"turn_lease_holder":"worker-lease"}`
	receipt := r.sent(r.at(r.session, 2), workers.OpTranscriptAppend, batch)
	var appended workers.AppendResult
	if err := json.Unmarshal([]byte(receipt), &appended); err != nil || appended.Count != 3 || len(appended.Annotations) != 3 {
		t.Fatalf("the batch answered %s, %v", receipt, err)
	}
	for _, note := range appended.Annotations {
		if note.Row == nil || *note.Row <= 0 {
			t.Fatalf("the batch answered a row without its id: %s", receipt)
		}
	}
	if again := r.sent(r.at(r.session, 2), workers.OpTranscriptAppend, batch); again != receipt {
		t.Fatalf("the resend of the batch answered %s, want %s", again, receipt)
	}
	_, err := r.send(r.at(r.session, 2), workers.OpTranscriptAppend, `{"messages":[{"role":"ROLE_USER","text":"different"}]}`)
	refusedWith(t, err, fault.ReasonAdmissionConflict, "another batch at the place of the batch")
	_, err = r.send(r.at(foreign, 3), workers.OpTranscriptAppend, batch)
	refusedWith(t, err, fault.ReasonPermissionDenied, "the batch addressed to another session")
	stale := r.at(r.session, 3)
	stale.Generation = 1
	_, err = r.send(stale, workers.OpTranscriptAppend, batch)
	refusedWith(t, err, fault.ReasonStaleGeneration, "the batch at another generation")
	stored := pruneRows(t, r.st, r.session, sessions.All)
	if len(stored) != 3 || stored[0].GetText() != "hello"+replaced || stored[0].GetSent() != "wire" ||
		stored[1].GetReasoning() != "private reason" || stored[2].GetToolCallId() != "call1" || stored[2].GetText() != "tool-marker" {
		t.Fatalf("the session holds %v", stored)
	}
	_, err = r.send(r.at(r.session, 3), "SQL", `{"sql":"DELETE FROM messages"}`)
	refusedWith(t, err, fault.ReasonInvalidParams, "an operation outside the table")
	if got := r.sent(r.at(r.session, 3), workers.OpTurnRenew, `{"holder":"worker-lease","ttl_seconds":300}`); got != `{"value":true}` {
		t.Fatalf("the turn renew answered %s", got)
	}
	cleanup := `{"target":"` + r.session + `","holder":"worker-lease"}`
	if got := r.sent(r.at(r.session, 4), workers.OpTurnCleanup, cleanup); got != `{"released":true}` {
		t.Fatalf("the turn cleanup answered %s", got)
	}
	if n := readCount(t, r.st, `SELECT COUNT(*) FROM session_turn_leases`); n != 0 {
		t.Fatalf("the cleanup left %d turn leases", n)
	}
	var winner, repaired workers.AppendResult
	answer := r.sent(r.at(r.session, 5), workers.OpTranscriptAppend, `{"messages":[{"role":"ROLE_ASSISTANT","text":"canonical winner`+lone+`"}]}`)
	if err := json.Unmarshal([]byte(answer), &winner); err != nil || winner.Count != 1 || winner.Annotations[0].Row == nil {
		t.Fatalf("the winner answered %s, %v", answer, err)
	}
	row := *winner.Annotations[0].Row
	answer = r.sent(r.at(r.session, 6), workers.OpTranscriptAppend, `{"messages":[{"role":"ROLE_ASSISTANT","text":"loser","id":`+
		strconv.FormatInt(row, 10)+`}]}`)
	if err := json.Unmarshal([]byte(answer), &repaired); err != nil || repaired.Count != 0 || repaired.Annotations[0].Row == nil ||
		*repaired.Annotations[0].Row != row || repaired.Annotations[0].Snapshot == "" {
		t.Fatalf("the row named by its id answered %s, %v", answer, err)
	}
	var lent struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(repaired.Annotations[0].Canonical, &lent); err != nil || lent.Text != "canonical winner"+replaced {
		t.Fatalf("the adopted row lent %s, %v", repaired.Annotations[0].Canonical, err)
	}
	finished := r.sent(r.at(r.session, 7), workers.OpFinish, `{}`)
	if finished != `{"status":"terminal"}` {
		t.Fatalf("the finish answered %s", finished)
	}
	if again := r.sent(r.at(r.session, 7), workers.OpFinish, `{}`); again != finished {
		t.Fatalf("the resent finish answered %s, want %s", again, finished)
	}
	_, err = r.send(r.at(r.session, 8), workers.OpMainUsage, `{"input_tokens":1}`)
	refusedWith(t, err, fault.ReasonStaleGeneration, "a usage report after the finish")
}

// A turn that starts moves the generation of its session in the write that starts its execution, so once the next turn started, every
// write of the execution of an earlier turn is stale_generation, its exact resends and its finish included: the execution of a turn the
// process issued itself, and the execution of a claimed input. Each turn's own writes land at its generation, and the transcript holds the
// replies of the two turns alone (defect 7.16; upstream test_runtime_worker.py
// test_worker_receipts_require_exact_sequence_assignment_and_adoption, the claim at its end)
func TestPersistRefusesTheWritesOfAnEarlierTurn(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	facet, l := executions{st}, ledger{st}
	epoch := begunEpoch(t, st, "turns")
	session := authoritySession(t, st)
	if err := st.Own(ctx, session); err != nil {
		t.Fatal(err)
	}
	send := func(at workers.Ident, operation, payload string) error {
		_, err := facet.Persist(ctx, at, operation, json.RawMessage(payload))
		return err
	}
	reply := func(text string) string { return `{"messages":[{"role":"ROLE_ASSISTANT","text":"` + text + `"}]}` }
	issued, err := facet.StartTurn(ctx, epoch, workers.TurnExecution(session), session, workers.KindCompute, reservedSecret)
	if err != nil {
		t.Fatalf("StartTurn() = %v", err)
	}
	early := workers.Ident{Epoch: epoch, Execution: issued.Execution, Session: session, Generation: issued.Generation, Sequence: 1}
	if err := send(early, workers.OpTranscriptAppend, reply("issued turn")); err != nil {
		t.Fatalf("the issued turn's reply: %v", err)
	}
	ended := early
	ended.Sequence = 2
	if err := send(ended, workers.OpFinish, `{}`); err != nil {
		t.Fatalf("the issued turn's finish: %v", err)
	}
	in := admAdmit(t, l, admInput(epoch, session, "req-1", "next"), true)
	claimed, _, scope, err := facet.ClaimTurn(ctx, reserveOf(epoch, in.ID), session, workers.KindCompute, nil)
	if err != nil || claimed == nil || scope.Generation != issued.Generation+1 {
		t.Fatalf("ClaimTurn() = %+v, %+v, %v, want the input at generation %d", claimed, scope, err, issued.Generation+1)
	}
	late := early
	late.Sequence = 3
	for _, c := range []struct {
		name               string
		at                 workers.Ident
		operation, payload string
	}{
		{"the resend of the issued turn's reply", early, workers.OpTranscriptAppend, reply("issued turn")},
		{"the resend of the issued turn's finish", ended, workers.OpFinish, `{}`},
		{"a late reply of the issued turn", late, workers.OpTranscriptAppend, reply("late")},
	} {
		refusedWith(t, send(c.at, c.operation, c.payload), fault.ReasonStaleGeneration, c.name)
	}
	running := workers.Ident{Epoch: epoch, Execution: scope.Execution, Session: session, Generation: scope.Generation, Sequence: 1}
	if err := send(running, workers.OpTranscriptAppend, reply("claimed turn")); err != nil {
		t.Fatalf("the claimed turn's reply: %v", err)
	}
	done := running
	done.Sequence = 2
	if err := send(done, workers.OpFinish, `{}`); err != nil {
		t.Fatalf("the claimed turn's finish: %v", err)
	}
	admSettle(t, l, claimed)
	next, err := facet.StartTurn(ctx, epoch, workers.TurnExecution(session), session, workers.KindCompute, reservedSecret)
	if err != nil || next.Generation != scope.Generation+1 {
		t.Fatalf("the turn after the claimed one = %+v, %v", next, err)
	}
	after := running
	after.Sequence = 3
	refusedWith(t, send(running, workers.OpTranscriptAppend, reply("claimed turn")), fault.ReasonStaleGeneration,
		"the resend of the claimed turn's reply")
	refusedWith(t, send(after, workers.OpTranscriptAppend, reply("late")), fault.ReasonStaleGeneration, "a late reply of the claimed turn")
	replies := opsRows(t, st, `SELECT content FROM messages WHERE session_id = ? AND role = 'assistant' ORDER BY id`, session)
	if !slices.Equal(replies, []string{"issued turn", "claimed turn"}) {
		t.Fatalf("the session holds the replies %q", replies)
	}
}

// A publication moves the execution onto the continuation while the queue stays with the session its inputs were sent to, and that queue
// waits while the execution lives on the continuation: a claim of the session takes nothing and leaves the input queued, and once the
// execution finished there the claim takes the input (upstream test_runtime_worker_compression_admission.py
// test_fifo_stays_blocked_while_its_worker_lives_on_a_compression_child)
func TestPersistQueueWaitsForAnExecutionOnTheContinuation(t *testing.T) {
	t.Parallel()
	r := newPersistRig(t)
	l := ledger{r.st}
	compressingStored(t, r.st, r.session, compressingText(sessionsv1.Role_ROLE_USER, "kept"))
	follower := admAdmit(t, l, admInput(r.epoch, r.session, "follower", "next"), true)
	lockTaken(t, r.st.Coordination(), r.session, compressingHolder, authority.CompressionLockTTL, true)
	child := "persist-continuation"
	r.sent(r.at(r.session, 1), workers.OpCompressionPublish, r.publication(child, nil))
	if on := fencedText(t, r.st, `SELECT session_id FROM worker_executions WHERE execution_id = ?`, streamExecution); on != child {
		t.Fatalf("the execution is on %s, want the continuation", on)
	}
	if claimed, moved, err := l.Claim(t.Context(), r.epoch, r.session, nil, authority.QueueHead{}); err != nil || claimed != nil || moved {
		t.Fatalf("a claim while the execution lives on the continuation = %+v, %v, %v, want nothing", claimed, moved, err)
	}
	if status := admStatus(t, r.st, follower.ID); status != "queued:" {
		t.Fatalf("the input waiting behind the execution is %s, want queued", status)
	}
	r.sent(r.at(child, 2), workers.OpFinish, `{}`)
	admClaim(t, l, r.epoch, r.session, follower.ID)
}

// A publication that its own preconditions refuse, here on a parent that ended at a boundary, answers fault.ErrCompressionPublishRefused
// on the session the write addressed, with nothing written and the place of the stream free (upstream persist_operation, which answers
// the precondition refusal of compression.publish as CompressionPublishRefused on the session)
func TestPersistAnswersARefusedPublicationOnItsSession(t *testing.T) {
	t.Parallel()
	r := newPersistRig(t)
	compressingStored(t, r.st, r.session, compressingText(sessionsv1.Role_ROLE_USER, "a"))
	lockTaken(t, r.st.Coordination(), r.session, compressingHolder, authority.CompressionLockTTL, true)
	fencedExec(t, r.st, `UPDATE sessions SET ended_at = 2, end_reason = ? WHERE id = ?`, sessions.EndNewSession, r.session)
	before := persistStored(t, r.st)
	_, err := r.send(r.at(r.session, 1), workers.OpCompressionPublish, r.publication("persist-child", nil))
	var conflict *fault.Conflict
	if !errors.Is(err, fault.ErrCompressionPublishRefused) || !errors.As(err, &conflict) || conflict.Entity != "session" ||
		conflict.ID != r.session {
		t.Fatalf("the refused publication answered %v, want fault.ErrCompressionPublishRefused on %s", err, r.session)
	}
	if after := persistStored(t, r.st); !slices.Equal(after, before) {
		t.Fatalf("the refused publication changed the store:\n%s", persistDiff(before, after))
	}
	if sequence := r.sequence(); sequence != 0 {
		t.Fatalf("the refused publication moved the stream to %d", sequence)
	}
}
