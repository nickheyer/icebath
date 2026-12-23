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

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// persistCopyWait is how long the snapshot copy waits inside a receipt transaction before timing out.
const persistCopyWait = 10 * time.Second

// persistRig wraps a compression test rig routing all writes through Persist.
type persistRig struct {
	*compressingRig
}

// newPersistRig initializes a persistRig in a temporary directory.
func newPersistRig(t *testing.T) *persistRig {
	t.Helper()
	return &persistRig{compressingRig: newCompressingRig(t)}
}

// facet returns the executions facet of the store.
func (r *persistRig) facet() workers.Executions {
	return executions{r.st}
}

// send calls Persist with operation and payload at sequence point at.
func (r *persistRig) send(at workers.Ident, operation, payload string) (json.RawMessage, error) {
	return r.facet().Persist(r.t.Context(), at, operation, json.RawMessage(payload))
}

// sent runs Persist expecting success and returns the stored answer.
func (r *persistRig) sent(at workers.Ident, operation, payload string) string {
	r.t.Helper()
	answer, err := r.send(at, operation, payload)
	if err != nil {
		r.t.Fatalf("Persist(%s, %s) at %d on %s: %v", operation, payload, at.Sequence, at.Session, err)
	}
	return string(answer)
}

// revision returns the session's runtime_revision.
func (r *persistRig) revision() int {
	r.t.Helper()
	return readCount(r.t, r.st, `SELECT runtime_revision FROM sessions WHERE id = ?`, r.session)
}

// persistAt adapts Persist to send a write at producer sequence at.
type persistAt struct {
	r  *persistRig
	at workers.Ident
}

// Persist executes the write at at.
func (p persistAt) Persist(ctx context.Context, operation string, payload json.RawMessage) (json.RawMessage, error) {
	return p.r.facet().Persist(ctx, p.at, operation, payload)
}

// persistCrash defines a crash-recovery test case with operation, payload, and expected pre/post query results.
type persistCrash struct {
	name, operation, payload string
	query, before, landed    string
}

// persistCrashes returns the upstream CRASH_OPERATIONS cases: summary fallback streak, transcript append, and main usage.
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

// landsOnce sends a crash case twice at sequence 1, verifying atomic single-write commit, identical resend bytes, and 1 receipt/revision bump.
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
			r.t.Fatalf("resend of %s returned %s, want %s", c.name, answer, first)
		}
		if got := fencedText(r.t, r.st, c.query, r.session); got != c.landed {
			r.t.Fatalf("after send %d of %s state = %s, want %s", attempt+1, c.name, got, c.landed)
		}
		receipts := readCount(r.t, r.st, `SELECT COUNT(*) FROM worker_receipts`)
		if sequence, now := r.sequence(), r.revision(); receipts != 1 || sequence != 1 || now != revision+1 {
			r.t.Fatalf("after send %d of %s receipts=%d sequence=%d revision=%d, want 1, 1, %d",
				attempt+1, c.name, receipts, sequence, now, revision+1)
		}
	}
}

// persistStored dumps all rows of all ordinary tables in the open database.
func persistStored(t *testing.T, st *store) []string {
	t.Helper()
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	return persistTables(t, db)
}

// persistTables reads all rows across all ordinary tables (including FTS shadow tables) in sorted order.
func persistTables(t *testing.T, q querier) []string {
	t.Helper()
	var dump []string
	tables := firstColumn(t, q, `SELECT name FROM sqlite_master WHERE type = 'table' AND COALESCE(sql, '') NOT LIKE 'CREATE VIRTUAL TABLE%'
		ORDER BY name`)
	for _, table := range tables {
		rows, err := q.QueryContext(t.Context(), `SELECT * FROM `+sqlitex.Quote(table))
		if err != nil {
			t.Fatalf("reading table %s: %v", table, err)
		}
		columns, err := rows.Columns()
		if err != nil {
			rows.Close()
			t.Fatalf("reading columns of %s: %v", table, err)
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

// persistDiff formats row differences between before and after dumps.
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

// persistSpaced pretty-prints JSON payload across multiple lines.
func persistSpaced(t *testing.T, payload string) string {
	t.Helper()
	var out bytes.Buffer
	if err := json.Indent(&out, []byte(payload), "", "  "); err != nil {
		t.Fatalf("indenting %s: %v", payload, err)
	}
	return out.String()
}

// Persist's handler table matches workers.PersistOperations (sessionOps + compressionOps + execution.finish),
// excluding ReserveChild and Ledger-only operations.
func TestPersistTableIsEveryPersistOperation(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ops := st.persistOps()
	want := slices.Sorted(slices.Values(workers.PersistOperations()))
	if len(slices.Compact(slices.Clone(want))) != len(want) {
		t.Fatalf("workers.PersistOperations() contains duplicate operation: %q", want)
	}
	if got := slices.Sorted(maps.Keys(ops)); !slices.Equal(got, want) {
		t.Fatalf("Persist operations = %q, want %q", got, want)
	}
	for name, op := range ops {
		if op == nil {
			t.Errorf("Persist table missing operation %s", name)
		}
	}
	for _, name := range append(workers.DelegationOperations(), workers.OpChildReserve) {
		if _, held := ops[name]; held {
			t.Errorf("Persist table includes %s which belongs to its own verb", name)
		}
	}
}

// Store declares Receipts capability via persists.earnsReceipts().
func TestPersistEarnsTheReceiptsCapability(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	if !st.Capabilities().Receipts {
		t.Fatal("store with receipt stream does not declare Receipts capability")
	}
	if _, earned := any(st).(receipting); !earned {
		t.Fatal("store missing earnsReceipts")
	}
	if facts := declared(st); facts != st.Capabilities() || !facts.Receipts {
		t.Fatalf("declared capabilities %+v differ from Capabilities() %+v", facts, st.Capabilities())
	}
}

// Unknown operations, invalid JSON, and non-object/oversized payloads fail with invalid_params before hitting the store
// without advancing stream sequence (upstream test_persist_operation_refuses_operations_outside_its_table_before_the_store).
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
				t.Fatalf("Persist(%q) at %d returned %v, want invalid_params for operation", operation, at.Sequence, err)
			}
		}
	}
	for _, payload := range []string{`[]`, `null`, `"x"`, `{`, ``} {
		_, err := r.send(stale, workers.OpFinish, payload)
		refusedWith(t, err, fault.ReasonInvalidParams, "execution.finish with payload "+payload+" under stale epoch")
	}
	if sequence, receipts := r.sequence(), readCount(t, r.st, `SELECT COUNT(*) FROM worker_receipts`); sequence != 0 || receipts != 0 {
		t.Fatalf("refusals left sequence=%d, receipts=%d; want 0, 0", sequence, receipts)
	}
}

// Invalid payloads hit stream fences first (stale_epoch before invalid_params) without advancing sequence
// (upstream test_persist_operation_fences_before_the_payload_shape).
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
		t.Fatalf("refused payloads advanced sequence to %d", sequence)
	}
}

// Typed verbs and raw Persist requests generate identical payload digests and share receipts idempotently
// (upstream test_persist_operation_shares_the_typed_verbs_receipt).
func TestPersistSharesTheReceiptOfTheTypedVerbs(t *testing.T) {
	t.Parallel()
	r := newPersistRig(t)
	ctx := t.Context()
	raw := r.sent(r.at(r.session, 1), workers.OpTranscriptAppend, `{"messages":[{"role":"ROLE_ASSISTANT","text":"work"}]}`)
	var stored workers.AppendResult
	if err := json.Unmarshal([]byte(raw), &stored); err != nil || stored.Count != 1 || len(stored.Annotations) != 1 ||
		stored.Annotations[0].Row == nil {
		t.Fatalf("raw append returned %s, %v, want 1 row and annotation", raw, err)
	}
	typed, err := workers.AppendTranscript(ctx, persistAt{r: r, at: r.at(r.session, 1)},
		[]*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "work"}}, nil)
	if err != nil {
		t.Fatalf("typed resend of raw append: %v", err)
	}
	if typed.Count != 1 || len(typed.Annotations) != 1 || typed.Annotations[0].Row == nil ||
		*typed.Annotations[0].Row != *stored.Annotations[0].Row || typed.Annotations[0].UID != stored.Annotations[0].UID {
		t.Fatalf("typed resend returned %+v, want %s", typed, raw)
	}
	role, err := workers.TailRole(ctx, persistAt{r: r, at: r.at(r.session, 2)})
	if err != nil || role == "" {
		t.Fatalf("typed read tail_role = %q, %v", role, err)
	}
	if again := r.sent(r.at(r.session, 2), workers.OpTailRole, `{}`); again != `{"value":`+strconv.Quote(role)+`}` {
		t.Fatalf("raw resend of typed read returned %s, want %s", again, role)
	}
	_, err = r.send(r.at(r.session, 2), workers.OpTailRole, `{"other":1}`)
	refusedWith(t, err, fault.ReasonAdmissionConflict, "different payload at sequence of typed read")
	if rows, sequence := readCount(t, r.st, `SELECT COUNT(*) FROM messages WHERE session_id = ? AND content = 'work'`, r.session),
		r.sequence(); rows != 1 || sequence != 2 {
		t.Fatalf("transcript has %d rows and sequence=%d, want 1 and 2", rows, sequence)
	}
}

// Resending exact, whitespace-varied, or key-reordered Persist payloads replays identical bytes even after reopen;
// execution.finish retires row-bearing read receipts as stale_generation while preserving mutations and scalar reads.
func TestPersistReplaysTheFirstAnswer(t *testing.T) {
	t.Parallel()
	r := newPersistRig(t)
	compressingStored(t, r.st, r.session, compressingText(sessionsv1.Role_ROLE_USER, "a"))
	steps := []struct {
		operation, payload, reordered string
		// rows marks a row-bearing read retired on execution.finish.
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
				t.Fatalf("resend %s of %s returned %s, want %s", payload, step.operation, again, first[i])
			}
		}
	}
	if rows, sequence := readCount(t, r.st, `SELECT COUNT(*) FROM messages WHERE session_id = ? AND content = 'work'`, r.session),
		r.sequence(); rows != 1 || sequence != len(steps) {
		t.Fatalf("after resends transcript has %d rows and sequence=%d, want 1 and %d", rows, sequence,
			len(steps))
	}
	if err := r.st.LetGo(); err != nil {
		t.Fatal(err)
	}
	reopened := persistStored(t, r.st)
	for i, step := range steps {
		if again := r.sent(r.at(r.session, int64(i+1)), step.operation, step.payload); again != first[i] {
			t.Fatalf("resend of %s after reopen returned %s, want %s", step.operation, again, first[i])
		}
	}
	if after := persistStored(t, r.st); !slices.Equal(after, reopened) {
		t.Fatalf("resends after reopen mutated store:\n%s", persistDiff(reopened, after))
	}
	finish := r.at(r.session, int64(len(steps)+1))
	finished := r.sent(finish, workers.OpFinish, `{}`)
	if finished != `{"status":"terminal"}` {
		t.Fatalf("finish returned %s", finished)
	}
	if again := r.sent(finish, workers.OpFinish, persistSpaced(t, `{}`)); again != finished {
		t.Fatalf("resent finish returned %s, want %s", again, finished)
	}
	for i, step := range steps {
		at := r.at(r.session, int64(i+1))
		if step.rows {
			_, err := r.send(at, step.operation, step.payload)
			refusedWith(t, err, fault.ReasonStaleGeneration, "resend of read "+step.operation+" after finish")
			continue
		}
		if again := r.sent(at, step.operation, step.payload); again != first[i] {
			t.Fatalf("resend of %s after finish returned %s, want %s", step.operation, again, first[i])
		}
	}
	_, err := r.send(r.at(r.session, int64(len(steps)+2)), workers.OpTailRole, `{}`)
	refusedWith(t, err, fault.ReasonStaleGeneration, "new write after finish")
}

// Process termination inside a receipt transaction rolls back all changes cleanly on disk, allowing exact resends to commit once
// afterward (upstream test_a_process_killed_inside_the_receipt_transaction_rolls_back_then_replays_exactly).
func TestPersistEndedInsideTheReceiptPublishesNothing(t *testing.T) {
	t.Parallel()
	for _, c := range persistCrashes() {
		t.Run(c.name, func(t *testing.T) {
			r := newPersistRig(t)
			ctx := t.Context()
			if got := fencedText(t, r.st, c.query, r.session); got != c.before {
				t.Fatalf("pre-write state = %s, want %s", got, c.before)
			}
			before, revision := persistStored(t, r.st), r.revision()
			r.st.mu.Lock()
			path := r.st.path
			r.st.mu.Unlock()
			image := filepath.Join(t.TempDir(), "image.db")
			ended := errors.New("process terminated inside receipt transaction")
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
				t.Fatalf("aborted receipt transaction returned %v, want process termination error", err)
			}
			if inside.String != c.landed {
				t.Fatalf("in-transaction state = %s, want %s", inside.String, c.landed)
			}
			address, err := sqlitex.URI(image, "_pragma=busy_timeout(5000)")
			if err != nil {
				t.Fatal(err)
			}
			if left := persistTables(t, openDB(t, address)); !slices.Equal(left, before) {
				t.Fatalf("backup file after aborted process differs from pre-write store:\n%s", persistDiff(before, left))
			}
			if after := persistStored(t, r.st); !slices.Equal(after, before) {
				t.Fatalf("aborted write mutated store:\n%s", persistDiff(before, after))
			}
			r.landsOnce(c, revision)
		})
	}
}

// Trigger failures on receipt insert, stream update, or revision update roll back atomically across reopen, and exact resends commit once
// (upstream test_verb_is_one_transaction of test_worker_verbs.py and test_worker_leases.py).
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
					t.Fatalf("write failing %s returned %v, want permanent failure", failing, err)
				}
				if after := persistStored(t, r.st); !slices.Equal(after, before) {
					t.Fatalf("write failing %s mutated store:\n%s", failing, persistDiff(before, after))
				}
				fencedExec(t, r.st, `DROP TRIGGER persist_refused`)
			}
			if err := r.st.LetGo(); err != nil {
				t.Fatal(err)
			}
			if got := fencedText(t, r.st, c.query, r.session); got != c.before {
				t.Fatalf("after failed writes reopened state = %s, want %s", got, c.before)
			}
			receipts := readCount(t, r.st, `SELECT COUNT(*) FROM worker_receipts`)
			if sequence, now := r.sequence(), r.revision(); receipts != 0 || sequence != 0 || now != revision {
				t.Fatalf("after failed writes reopened file has receipts=%d sequence=%d revision=%d, "+
					"want 0, 0, %d", receipts, sequence, now, revision)
			}
			r.landsOnce(c, revision)
		})
	}
}

// Single stream flow: acquire/renew/cleanup turn lease, batch append (including surrogate normalization), resend/conflict/scope checks,
// ID adoption with annotations, and execution finish (upstream test_runtime_worker_operations.py test_structured_worker_receipts_are_atomic_and_scoped).
func TestPersistStructuredReceiptsAreAtomicAndScoped(t *testing.T) {
	t.Parallel()
	r := newPersistRig(t)
	foreign := authoritySession(t, r.st)
	if got := r.sent(r.at(r.session, 1), workers.OpTurnAcquire, `{"holder":"worker-lease","ttl_seconds":300}`); got != `{"value":true}` {
		t.Fatalf("turn.acquire returned %s", got)
	}
	// lone escapes a UTF-16 lone surrogate, normalized to the replacement character in UTF-8.
	lone, replaced := "\\"+"ud800", "\xef\xbf\xbd"
	batch := `{"messages":[{"role":"ROLE_USER","text":"hello` + lone + `","sent":"wire"},` +
		`{"role":"ROLE_ASSISTANT","reasoning":"private reason","tool_calls":[{"id":"call1","name":"terminal","arguments":"{}"}]},` +
		`{"role":"ROLE_TOOL","text":"tool-marker","tool_call_id":"call1","tool_name":"terminal"}],"turn_lease_holder":"worker-lease"}`
	receipt := r.sent(r.at(r.session, 2), workers.OpTranscriptAppend, batch)
	var appended workers.AppendResult
	if err := json.Unmarshal([]byte(receipt), &appended); err != nil || appended.Count != 3 || len(appended.Annotations) != 3 {
		t.Fatalf("batch returned %s, %v", receipt, err)
	}
	for _, note := range appended.Annotations {
		if note.Row == nil || *note.Row <= 0 {
			t.Fatalf("batch returned row without id: %s", receipt)
		}
	}
	if again := r.sent(r.at(r.session, 2), workers.OpTranscriptAppend, batch); again != receipt {
		t.Fatalf("batch resend returned %s, want %s", again, receipt)
	}
	_, err := r.send(r.at(r.session, 2), workers.OpTranscriptAppend, `{"messages":[{"role":"ROLE_USER","text":"different"}]}`)
	refusedWith(t, err, fault.ReasonAdmissionConflict, "different batch at same sequence")
	_, err = r.send(r.at(foreign, 3), workers.OpTranscriptAppend, batch)
	refusedWith(t, err, fault.ReasonPermissionDenied, "batch addressed to another session")
	stale := r.at(r.session, 3)
	stale.Generation = 1
	_, err = r.send(stale, workers.OpTranscriptAppend, batch)
	refusedWith(t, err, fault.ReasonStaleGeneration, "batch at stale generation")
	stored := pruneRows(t, r.st, r.session, sessions.All)
	if len(stored) != 3 || stored[0].GetText() != "hello"+replaced || stored[0].GetSent() != "wire" ||
		stored[1].GetReasoning() != "private reason" || stored[2].GetToolCallId() != "call1" || stored[2].GetText() != "tool-marker" {
		t.Fatalf("session rows = %v", stored)
	}
	_, err = r.send(r.at(r.session, 3), "SQL", `{"sql":"DELETE FROM messages"}`)
	refusedWith(t, err, fault.ReasonInvalidParams, "unknown operation")
	if got := r.sent(r.at(r.session, 3), workers.OpTurnRenew, `{"holder":"worker-lease","ttl_seconds":300}`); got != `{"value":true}` {
		t.Fatalf("turn.renew returned %s", got)
	}
	cleanup := `{"target":"` + r.session + `","holder":"worker-lease"}`
	if got := r.sent(r.at(r.session, 4), workers.OpTurnCleanup, cleanup); got != `{"released":true}` {
		t.Fatalf("turn.cleanup returned %s", got)
	}
	if n := readCount(t, r.st, `SELECT COUNT(*) FROM session_turn_leases`); n != 0 {
		t.Fatalf("turn.cleanup left %d leases", n)
	}
	var winner, repaired workers.AppendResult
	answer := r.sent(r.at(r.session, 5), workers.OpTranscriptAppend, `{"messages":[{"role":"ROLE_ASSISTANT","text":"canonical winner`+lone+`"}]}`)
	if err := json.Unmarshal([]byte(answer), &winner); err != nil || winner.Count != 1 || winner.Annotations[0].Row == nil {
		t.Fatalf("winner write returned %s, %v", answer, err)
	}
	row := *winner.Annotations[0].Row
	answer = r.sent(r.at(r.session, 6), workers.OpTranscriptAppend, `{"messages":[{"role":"ROLE_ASSISTANT","text":"loser","id":`+
		strconv.FormatInt(row, 10)+`}]}`)
	if err := json.Unmarshal([]byte(answer), &repaired); err != nil || repaired.Count != 0 || repaired.Annotations[0].Row == nil ||
		*repaired.Annotations[0].Row != row || repaired.Annotations[0].Snapshot == "" {
		t.Fatalf("row matched by id returned %s, %v", answer, err)
	}
	var lent struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(repaired.Annotations[0].Canonical, &lent); err != nil || lent.Text != "canonical winner"+replaced {
		t.Fatalf("adopted row annotated %s, %v", repaired.Annotations[0].Canonical, err)
	}
	finished := r.sent(r.at(r.session, 7), workers.OpFinish, `{}`)
	if finished != `{"status":"terminal"}` {
		t.Fatalf("finish returned %s", finished)
	}
	if again := r.sent(r.at(r.session, 7), workers.OpFinish, `{}`); again != finished {
		t.Fatalf("resent finish returned %s, want %s", again, finished)
	}
	_, err = r.send(r.at(r.session, 8), workers.OpMainUsage, `{"input_tokens":1}`)
	refusedWith(t, err, fault.ReasonStaleGeneration, "usage report after finish")
}

// Starting or claiming a turn bumps execution_generation, marking prior execution writes, resends, and finishes stale_generation
// (defect 7.16; upstream test_runtime_worker.py test_worker_receipts_require_exact_sequence_assignment_and_adoption).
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
		t.Fatalf("issued turn reply: %v", err)
	}
	ended := early
	ended.Sequence = 2
	if err := send(ended, workers.OpFinish, `{}`); err != nil {
		t.Fatalf("issued turn finish: %v", err)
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
		t.Fatalf("claimed turn reply: %v", err)
	}
	done := running
	done.Sequence = 2
	if err := send(done, workers.OpFinish, `{}`); err != nil {
		t.Fatalf("claimed turn finish: %v", err)
	}
	admSettle(t, l, claimed)
	next, err := facet.StartTurn(ctx, epoch, workers.TurnExecution(session), session, workers.KindCompute, reservedSecret)
	if err != nil || next.Generation != scope.Generation+1 {
		t.Fatalf("turn after claimed = %+v, %v", next, err)
	}
	after := running
	after.Sequence = 3
	refusedWith(t, send(running, workers.OpTranscriptAppend, reply("claimed turn")), fault.ReasonStaleGeneration,
		"resend of claimed turn reply")
	refusedWith(t, send(after, workers.OpTranscriptAppend, reply("late")), fault.ReasonStaleGeneration, "late reply of claimed turn")
	replies := opsRows(t, st, `SELECT content FROM messages WHERE session_id = ? AND role = 'assistant' ORDER BY id`, session)
	if !slices.Equal(replies, []string{"issued turn", "claimed turn"}) {
		t.Fatalf("session replies = %q", replies)
	}
}

// Publishing a continuation moves execution to the continuation while the queued FIFO waits on the original session until completion
// (upstream test_runtime_worker_compression_admission.py test_fifo_stays_blocked_while_its_worker_lives_on_a_compression_child).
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
		t.Fatalf("execution on %s, want continuation", on)
	}
	if claimed, moved, err := l.Claim(t.Context(), r.epoch, r.session, nil, authority.QueueHead{}); err != nil || claimed != nil || moved {
		t.Fatalf("claim while execution on continuation = %+v, %v, %v, want nil", claimed, moved, err)
	}
	if status := admStatus(t, r.st, follower.ID); status != "queued:" {
		t.Fatalf("queued input status = %s, want queued", status)
	}
	r.sent(r.at(child, 2), workers.OpFinish, `{}`)
	admClaim(t, l, r.epoch, r.session, follower.ID)
}

// Failed compression.publish preconditions return fault.ErrCompressionPublishRefused on the target session without mutating
// state or advancing stream sequence (upstream persist_operation).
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
		t.Fatalf("refused publication returned %v, want fault.ErrCompressionPublishRefused on %s", err, r.session)
	}
	if after := persistStored(t, r.st); !slices.Equal(after, before) {
		t.Fatalf("refused publication mutated store:\n%s", persistDiff(before, after))
	}
	if sequence := r.sequence(); sequence != 0 {
		t.Fatalf("refused publication advanced stream to %d", sequence)
	}
}
