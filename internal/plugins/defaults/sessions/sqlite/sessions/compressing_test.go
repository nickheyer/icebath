package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// compressingHolder is the summary lock holder used in compression tests.
const compressingHolder = "compression-holder-a"

// compressingRig manages an owned test store session, active epoch, and registered streamExecution at generation 0 for running
// compressionOps receipts.
type compressingRig struct {
	t       *testing.T
	dir     string
	st      *store
	epoch   authority.Epoch
	session string
}

// newCompressingRig opens an isolated store and initializes a compressingRig.
func newCompressingRig(t *testing.T) *compressingRig {
	t.Helper()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	r := &compressingRig{t: t, dir: dir, st: st, session: authoritySession(t, st)}
	if err := st.Own(t.Context(), r.session); err != nil {
		t.Fatal(err)
	}
	r.epoch = begunEpoch(t, st, "compressing")
	if _, err := (executions{st}).Register(t.Context(), r.epoch, streamExecution, r.session, 0, workers.KindCompute, streamSecret,
		false); err != nil {
		t.Fatalf("Register() = %v", err)
	}
	return r
}

// at returns a workers.Ident for streamExecution on session at sequence and generation 0.
func (r *compressingRig) at(session string, sequence int64) workers.Ident {
	return workers.Ident{Epoch: r.epoch, Execution: streamExecution, Session: session, Sequence: sequence}
}

// write executes operation from compressionOps with payload at sequence on session.
func (r *compressingRig) write(session string, sequence int64, operation, payload string) (json.RawMessage, error) {
	return r.st.receipt(r.t.Context(), r.at(session, sequence), operation, json.RawMessage(payload), r.st.compressionOps())
}

// wrote executes a compression write that must succeed and returns its response.
func (r *compressingRig) wrote(session string, sequence int64, operation, payload string) string {
	r.t.Helper()
	answer, err := r.write(session, sequence, operation, payload)
	if err != nil {
		r.t.Fatalf("%s %s at %d on %s: %v", operation, payload, sequence, session, err)
	}
	return string(answer)
}

// answers verifies that a compression write succeeds with exact response want.
func (r *compressingRig) answers(want, session string, sequence int64, operation, payload string) {
	r.t.Helper()
	if got := r.wrote(session, sequence, operation, payload); got != want {
		r.t.Fatalf("%s %s at %d on %s returned %s, want %s", operation, payload, sequence, session, got, want)
	}
}

// refused verifies that a compression write is refused with reason.
func (r *compressingRig) refused(reason, session string, sequence int64, operation, payload string) {
	r.t.Helper()
	answer, err := r.write(session, sequence, operation, payload)
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != reason {
		r.t.Fatalf("%s %s at %d on %s returned %s, %v, want %s refusal", operation, payload, sequence, session, answer, err, reason)
	}
}

// failed verifies that a compression write fails matching kind.
func (r *compressingRig) failed(kind error, session string, sequence int64, operation, payload string) error {
	r.t.Helper()
	answer, err := r.write(session, sequence, operation, payload)
	if !errors.Is(err, kind) {
		r.t.Fatalf("%s %s at %d on %s returned %s, %v, want %v", operation, payload, sequence, session, answer, err, kind)
	}
	return err
}

// sequence returns the highest recorded receipt sequence for streamExecution.
func (r *compressingRig) sequence() int {
	r.t.Helper()
	return readCount(r.t, r.st, `SELECT last_sequence FROM worker_executions WHERE execution_id = ?`, streamExecution)
}

// lock returns the stored summary lock holder for session (even if expired), or empty string if absent.
func (r *compressingRig) lock(session string) string {
	r.t.Helper()
	return fencedText(r.t, r.st, `SELECT COALESCE((SELECT holder FROM compression_locks WHERE session_id = ?), '')`, session)
}

// expiry returns the stored summary lock expiry timestamp as text.
func (r *compressingRig) expiry(session string) string {
	r.t.Helper()
	return fencedText(r.t, r.st, `SELECT expires_at FROM compression_locks WHERE session_id = ?`, session)
}

// continued closes parent with EndCompression and inserts a continuation child keeping its conversation and surface.
func (r *compressingRig) continued(parent, child string) string {
	r.t.Helper()
	fencedExec(r.t, r.st, `UPDATE sessions SET ended_at = 2, end_reason = ? WHERE id = ?`, sessions.EndCompression, parent)
	fencedExec(r.t, r.st, `INSERT INTO sessions (id, profile, source, surface, relation, conversation_id, parent_session_id, started_at)
		SELECT ?, profile, source, surface, ?, COALESCE(NULLIF(conversation_id, ''), id), id, 3 FROM sessions WHERE id = ?`, child,
		sessions.RelationContinuation, parent)
	return child
}

// compressingLease builds a lease JSON payload, omitting ttl_seconds when ttl is empty.
func compressingLease(holder, ttl string) string {
	if ttl == "" {
		return `{"holder":` + strconv.Quote(holder) + `}`
	}
	return `{"holder":` + strconv.Quote(holder) + `,"ttl_seconds":` + ttl + `}`
}

// compressingTarget builds a {"target", "holder"} cleanup payload.
func compressingTarget(target, holder string) string {
	return `{"target":` + strconv.Quote(target) + `,"holder":` + strconv.Quote(holder) + `}`
}

// compressingMessage builds a protojson message map with role and text.
func compressingMessage(role sessionsv1.Role, text string) map[string]any {
	return map[string]any{"role": role.String(), "text": text}
}

// compressingNamed builds a protojson message map including stored row id.
func compressingNamed(role sessionsv1.Role, text string, id int64) map[string]any {
	row := compressingMessage(role, text)
	row["id"] = id
	return row
}

// compressingPayload marshals defaults merged with over and minus keys in drop.
func compressingPayload(t *testing.T, defaults, over map[string]any, drop ...string) string {
	t.Helper()
	payload := maps.Clone(defaults)
	maps.Copy(payload, over)
	for _, key := range drop {
		delete(payload, key)
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// compressingStored inserts messages into session in one write and returns their row IDs.
func compressingStored(t *testing.T, st *store, session string, list ...*sessionsv1.Message) []int64 {
	t.Helper()
	if err := st.write(t.Context(), func(tx *sql.Tx) error {
		for _, m := range list {
			if err := insert(t.Context(), tx, session, m); err != nil {
				return err
			}
		}
		return recount(t.Context(), tx, session)
	}); err != nil {
		t.Fatal(err)
	}
	ids := make([]int64, len(list))
	for i, m := range list {
		ids[i] = m.GetId()
	}
	return ids
}

// compressingText constructs a Message with role and text.
func compressingText(role sessionsv1.Role, text string) *sessionsv1.Message {
	return &sessionsv1.Message{Role: role, Text: text}
}

// compressingStates returns session message rows in ID order formatted as "content:active:compacted".
func compressingStates(t *testing.T, st *store, session string) []string {
	t.Helper()
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	rows, err := db.QueryContext(t.Context(), `SELECT COALESCE(content, '') || ':' || active || ':' || compacted FROM messages WHERE session_id = ?
		ORDER BY id`, session)
	if err != nil {
		t.Fatal(err)
	}
	states, err := collect(rows)
	if err != nil {
		t.Fatal(err)
	}
	return states
}

// compressingTexts returns message texts read via view for session.
func compressingTexts(t *testing.T, st *store, session string, view sessions.View) []string {
	t.Helper()
	list, err := st.Messages(t.Context(), session, view)
	if err != nil {
		t.Fatal(err)
	}
	texts := make([]string, len(list))
	for i, m := range list {
		texts[i] = m.GetText()
	}
	return texts
}

// compressingScan scans one query row into dest or fails the test.
func compressingScan(t *testing.T, st *store, query string, args []any, dest ...any) {
	t.Helper()
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if err := db.QueryRowContext(t.Context(), query, args...).Scan(dest...); err != nil {
		t.Fatalf("%s %v: %v", query, args, err)
	}
}

// compressingCooldown reads the stored cooldown deadline and error text for session.
func compressingCooldown(t *testing.T, st *store, session string) (sql.NullFloat64, sql.NullString) {
	t.Helper()
	var until sql.NullFloat64
	var failure sql.NullString
	compressingScan(t, st, `SELECT compression_failure_cooldown_until, compression_failure_error FROM sessions WHERE id = ?`, []any{session},
		&until, &failure)
	return until, failure
}

// Verify compressionOps registers the 20 compression, read, compaction, and turn.cleanup operations (all persisted, no other families).
func TestCompressingOpsAreTheCompressionFamily(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ops := st.compressionOps()
	want := slices.Concat(workers.CompressionOperations(), workers.ReadOperations(), workers.CompactionOperations(),
		[]string{workers.OpTurnCleanup})
	slices.Sort(want)
	if got := slices.Sorted(maps.Keys(ops)); !slices.Equal(got, want) || len(got) != 20 {
		t.Fatalf("compressionOps() keys = %v, want 20 operations %v", got, want)
	}
	persisted := workers.PersistOperations()
	for name, op := range ops {
		if op == nil || !slices.Contains(persisted, name) {
			t.Errorf("operation %s has nil handler or is not in PersistOperations", name)
		}
	}
	others := slices.Concat(workers.SessionOperations(), workers.DelegationOperations(), []string{workers.OpChildReserve})
	for _, name := range workers.ExecutionOperations() {
		if name != workers.OpTurnCleanup {
			others = append(others, name)
		}
	}
	for _, name := range others {
		if _, held := ops[name]; held {
			t.Errorf("compressionOps() contains non-compression operation %s", name)
		}
	}
}

// Verify summary lock acquire, renew, holder, and cleanup operations share coordination locks and replay cleanly.
func TestCompressingLockSharesTheCoordinationLock(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	c := r.st.Coordination()
	r.answers(`{"value":true}`, r.session, 1, workers.OpLockAcquire, compressingLease(compressingHolder, "300"))
	lockHolderIs(t, c, r.session, compressingHolder)
	lockTaken(t, c, r.session, "other", authority.CompressionLockTTL, false)
	r.answers(`{"value":"`+compressingHolder+`"}`, r.session, 2, workers.OpLockHolder, `{}`)
	expires := r.expiry(r.session)
	r.answers(`{"value":true}`, r.session, 3, workers.OpLockAcquire, compressingLease(compressingHolder, "3600"))
	if again := r.expiry(r.session); again != expires {
		t.Fatalf("re-acquiring live lock changed expiry from %s to %s", expires, again)
	}
	r.answers(`{"value":true}`, r.session, 4, workers.OpLockRenew, compressingLease(compressingHolder, "60"))
	if renewed := r.expiry(r.session); renewed == expires {
		t.Fatalf("renew left expiry unchanged at %s", renewed)
	}
	r.answers(`{"value":false}`, r.session, 5, workers.OpLockRenew, compressingLease("other", "60"))
	r.answers(`{"value":null}`, r.session, 6, workers.OpCompressionCleanup, compressingTarget(r.session, "other"))
	lockHolderIs(t, c, r.session, compressingHolder)
	r.answers(`{"value":null}`, r.session, 7, workers.OpCompressionCleanup, compressingTarget(r.session, compressingHolder))
	lockHolderIs(t, c, r.session, "")
	r.answers(`{"value":null}`, r.session, 8, workers.OpLockHolder, `{}`)
	lockTaken(t, c, r.session, "other", authority.CompressionLockTTL, true)
	r.answers(`{"value":false}`, r.session, 9, workers.OpLockAcquire, compressingLease(compressingHolder, "300"))
	r.answers(`{"value":"other"}`, r.session, 10, workers.OpLockHolder, `{}`)
	lockHolderIs(t, c, r.session, "other")
	if place := r.sequence(); place != 10 {
		t.Fatalf("sequence = %d, want 10", place)
	}
}

// Verify replayed lock operations return recorded outcomes without re-evaluating current lock state.
func TestCompressingLockReplaysTheRecordedOutcome(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	c := r.st.Coordination()
	lease := compressingLease(compressingHolder, "300")
	r.answers(`{"value":true}`, r.session, 1, workers.OpLockAcquire, lease)
	r.answers(`{"value":"`+compressingHolder+`"}`, r.session, 2, workers.OpLockHolder, `{}`)
	lockReleased(t, c, r.session, compressingHolder)
	lockTaken(t, c, r.session, "other", authority.CompressionLockTTL, true)
	r.answers(`{"value":true}`, r.session, 1, workers.OpLockAcquire, lease)
	r.answers(`{"value":"`+compressingHolder+`"}`, r.session, 2, workers.OpLockHolder, `{}`)
	lockHolderIs(t, c, r.session, "other")
	r.refused(fault.ReasonAdmissionConflict, r.session, 1, workers.OpLockAcquire, compressingLease(compressingHolder, "60"))
	r.refused(fault.ReasonAdmissionConflict, r.session, 2, workers.OpCompressionCleanup, compressingTarget(r.session, compressingHolder))
	if place := r.sequence(); place != 2 {
		t.Fatalf("sequence = %d, want 2", place)
	}
}

// Verify renew extends an expired same-holder lock, and a prior holder cannot renew or release after another holder claims the lock.
func TestCompressingLockRenewRevivesALapsedLock(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	c := r.st.Coordination()
	r.answers(`{"value":true}`, r.session, 1, workers.OpLockAcquire, compressingLease(compressingHolder, "300"))
	fencedExec(t, r.st, `UPDATE compression_locks SET expires_at = 0 WHERE session_id = ?`, r.session)
	lockHolderIs(t, c, r.session, "")
	r.answers(`{"value":null}`, r.session, 2, workers.OpLockHolder, `{}`)
	r.answers(`{"value":false}`, r.session, 3, workers.OpLockRenew, compressingLease("other", "300"))
	before := now()
	r.answers(`{"value":true}`, r.session, 4, workers.OpLockRenew, compressingLease(compressingHolder, "300"))
	after := now()
	var expires float64
	compressingScan(t, r.st, `SELECT expires_at FROM compression_locks WHERE session_id = ?`, []any{r.session}, &expires)
	if expires < before+300 || expires > after+300 {
		t.Fatalf("renew set expiry to %v, want between %v and %v", expires, before+300, after+300)
	}
	lockHolderIs(t, c, r.session, compressingHolder)
	fencedExec(t, r.st, `UPDATE compression_locks SET expires_at = 0 WHERE session_id = ?`, r.session)
	lockTaken(t, c, r.session, "new", authority.CompressionLockTTL, true)
	r.answers(`{"value":false}`, r.session, 5, workers.OpLockRenew, compressingLease(compressingHolder, "300"))
	r.answers(`{"value":null}`, r.session, 6, workers.OpCompressionCleanup, compressingTarget(r.session, compressingHolder))
	lockHolderIs(t, c, r.session, "new")
	r.answers(`{"value":"new"}`, r.session, 7, workers.OpLockHolder, `{}`)
}

// Verify that acquire reclaims expired locks or locks owned by dead processes, defaults TTL to workers.LeaseTTL, and respects live locks.
func TestCompressingLockReclaimsAnExpiredOrEndedHolder(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	c := r.st.Coordination()
	lockTaken(t, c, r.session, "short", -time.Second, true)
	r.answers(`{"value":null}`, r.session, 1, workers.OpLockHolder, `{}`)
	r.answers(`{"value":true}`, r.session, 2, workers.OpLockAcquire, compressingLease(compressingHolder, ""))
	lockHolderIs(t, c, r.session, compressingHolder)
	var span float64
	compressingScan(t, r.st, `SELECT expires_at - acquired_at FROM compression_locks WHERE session_id = ?`, []any{r.session}, &span)
	if math.Abs(span-workers.LeaseTTL) > 0.001 {
		t.Fatalf("default lock duration = %v seconds, want %v", span, workers.LeaseTTL)
	}
	lockReleased(t, c, r.session, compressingHolder)
	ended := authority.LeaseHolder(endedKey(t, r.dir), "compress")
	lockTaken(t, c, r.session, ended, authority.CompressionLockTTL, true)
	r.answers(`{"value":true}`, r.session, 3, workers.OpLockAcquire, compressingLease(compressingHolder, "30"))
	lockHolderIs(t, c, r.session, compressingHolder)
	lockReleased(t, c, r.session, compressingHolder)
	live := authority.LeaseHolder(r.st.self(), "compress")
	lockTaken(t, c, r.session, live, authority.CompressionLockTTL, true)
	r.answers(`{"value":false}`, r.session, 4, workers.OpLockAcquire, compressingLease(compressingHolder, "30"))
	lockHolderIs(t, c, r.session, live)
}

// Verify lock operations validate holder identity and TTL bounds [0.1, 3600] without advancing sequence on invalid_params.
func TestCompressingLockPayloadChecks(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	for _, operation := range []string{workers.OpLockAcquire, workers.OpLockRenew} {
		for _, payload := range []string{
			compressingLease("", "300"),
			compressingLease(strings.Repeat("h", authority.IdentityMax+1), "300"),
			compressingLease(compressingHolder, "0.05"),
			compressingLease(compressingHolder, "3601"),
			compressingLease(compressingHolder, "true"),
			compressingLease(compressingHolder, `"300"`),
			compressingLease(compressingHolder, "null"),
			compressingLease(compressingHolder, "NaN"),
			compressingLease(compressingHolder, "Infinity"),
			compressingLease(compressingHolder, "1e999"),
			`{"holder":5,"ttl_seconds":300}`,
			`{"ttl_seconds":300}`,
			`{"holder":"h","ttl_seconds":300,"extra":1}`,
		} {
			r.refused(fault.ReasonInvalidParams, r.session, 1, operation, payload)
		}
	}
	r.refused(fault.ReasonInvalidParams, r.session, 1, workers.OpLockHolder, `{"holder":"h"}`)
	if holder, place := r.lock(r.session), r.sequence(); holder != "" || place != 0 {
		t.Fatalf("refused lock requests left holder=%q, sequence=%d", holder, place)
	}
	r.answers(`{"value":true}`, r.session, 1, workers.OpLockAcquire, compressingLease(compressingHolder, "0.1"))
	r.answers(`{"value":true}`, r.session, 2, workers.OpLockRenew, compressingLease(compressingHolder, "3600"))
	r.answers(`{"value":true}`, r.session, 3, workers.OpLockRenew, compressingLease(compressingHolder, "3600.0"))
}

// Verify compression.cleanup deletes only same-holder locks within the session's readable compression lineage.
func TestCompressingCleanupFollowsTheCompressionLineageOnly(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	c := r.st.Coordination()
	root, foreign := authoritySession(t, r.st), authoritySession(t, r.st)
	fencedExec(t, r.st, `UPDATE sessions SET parent_session_id = ?, relation = ? WHERE id = ?`, root, sessions.RelationSubagent, r.session)
	child := r.continued(r.session, "compressing-child")
	for _, session := range []string{child, foreign, root} {
		lockTaken(t, c, session, compressingHolder, authority.CompressionLockTTL, true)
	}
	for _, target := range []string{foreign, "compressing-missing", root} {
		r.refused(fault.ReasonPermissionDenied, r.session, 1, workers.OpCompressionCleanup, compressingTarget(target, compressingHolder))
		r.refused(fault.ReasonPermissionDenied, r.session, 1, workers.OpTurnCleanup, compressingTarget(target, compressingHolder))
	}
	for _, payload := range []string{compressingTarget("", compressingHolder), compressingTarget(child, ""), `{"target":"` + child + `"}`,
		`{"target":"` + child + `","holder":"h","extra":1}`} {
		r.refused(fault.ReasonInvalidParams, r.session, 1, workers.OpCompressionCleanup, payload)
	}
	for _, session := range []string{foreign, root} {
		lockHolderIs(t, c, session, compressingHolder)
	}
	r.answers(`{"value":null}`, r.session, 1, workers.OpCompressionCleanup, compressingTarget(child, "other"))
	lockHolderIs(t, c, child, compressingHolder)
	r.answers(`{"value":null}`, r.session, 2, workers.OpCompressionCleanup, compressingTarget(child, compressingHolder))
	lockHolderIs(t, c, child, "")
	lockTaken(t, c, child, compressingHolder, authority.CompressionLockTTL, true)
	r.answers(`{"value":null}`, r.session, 2, workers.OpCompressionCleanup, compressingTarget(child, compressingHolder))
	lockHolderIs(t, c, child, compressingHolder)
	if place := r.sequence(); place != 2 {
		t.Fatalf("sequence = %d, want 2", place)
	}
}

// Verify turn.cleanup releases parent conversation turn leases after continuation without removing a successor's lease.
func TestCompressingTurnCleanupFollowsTheConversationAfterAMove(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	c := r.st.Coordination()
	foreign := authoritySession(t, r.st)
	leaseTaken(t, c, r.session, "original", authority.TurnLeaseTTL, true)
	lockTaken(t, c, r.session, compressingHolder, authority.CompressionLockTTL, true)
	child := "compressing-child"
	r.wrote(r.session, 1, workers.OpCompressionPublish, r.publication(child, nil))
	r.answers(`{"released":true}`, child, 2, workers.OpTurnCleanup, compressingTarget(r.session, "original"))
	if n := readCount(t, r.st, `SELECT COUNT(*) FROM session_turn_leases`); n != 0 {
		t.Fatalf("turn cleanup left %d turn leases", n)
	}
	leaseTaken(t, c, child, "successor", authority.TurnLeaseTTL, true)
	r.answers(`{"released":true}`, child, 3, workers.OpTurnCleanup, compressingTarget(r.session, "original"))
	r.refused(fault.ReasonPermissionDenied, child, 4, workers.OpTurnCleanup, compressingTarget(foreign, "successor"))
	r.refused(fault.ReasonInvalidParams, child, 4, workers.OpTurnCleanup, compressingTarget(r.session, ""))
	if holder := fencedText(t, r.st, `SELECT holder FROM session_turn_leases`); holder != "successor" {
		t.Fatalf("turn lease holder = %s, want successor", holder)
	}
}

// Verify cooldown.record, cooldown.restore, and cooldown.clear update, verify, clear, and replay session cooldown state.
func TestCompressingCooldownRecordRestoreAndClear(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	owned := func(until time.Time, failure string) {
		t.Helper()
		read, err := r.st.CooldownSnapshot(t.Context(), r.session)
		if err != nil || !read.Until.Equal(until) || read.Error != failure {
			t.Fatalf("CooldownSnapshot = %v, %q, err=%v, want %v and %q", read.Until, read.Error, err, until, failure)
		}
	}
	cooldown := func(until float64, failure string) {
		t.Helper()
		stored, diagnostic := compressingCooldown(t, r.st, r.session)
		if !stored.Valid || stored.Float64 != until || !diagnostic.Valid || diagnostic.String != failure {
			t.Fatalf("cooldown = %v, %v, want %v and %q", stored, diagnostic, until, failure)
		}
		owned(fromSeconds(until), failure)
	}
	r.answers(`{"value":null}`, r.session, 1, workers.OpCooldownRecord, `{"cooldown_until":2000000000.0,"error":"e1"}`)
	cooldown(2e9, "e1")
	r.answers(`{"value":null}`, r.session, 2, workers.OpCooldownRecord, `{"cooldown_until":1900000000.0,"error":"e2"}`)
	cooldown(2e9, "e2")
	r.answers(`{"value":null}`, r.session, 3, workers.OpCooldownRestore,
		`{"snapshot":{"session_exists":true,"cooldown_until":1900000000.0,"error":"restored"}}`)
	cooldown(1.9e9, "restored")
	err := r.failed(fault.ErrCooldownRestoreRefused, r.session, 4, workers.OpCooldownRestore,
		`{"snapshot":{"session_exists":false,"cooldown_until":null,"error":null}}`)
	var conflict *fault.Conflict
	if !errors.As(err, &conflict) || conflict.Entity != "session" || conflict.ID != r.session || conflict.Error() != workers.CooldownAbsentText {
		t.Fatalf("restore of absent session snapshot = %v, want CooldownAbsentText conflict on %s", err, r.session)
	}
	cooldown(1.9e9, "restored")
	if place := r.sequence(); place != 3 {
		t.Fatalf("refused restore advanced sequence to %d", place)
	}
	r.answers(`{"value":null}`, r.session, 4, workers.OpCooldownClear, `{}`)
	if stored, diagnostic := compressingCooldown(t, r.st, r.session); stored.Valid || diagnostic.Valid {
		t.Fatalf("clear left cooldown %v and %v", stored, diagnostic)
	}
	owned(time.Time{}, "")
	r.answers(`{"value":null}`, r.session, 1, workers.OpCooldownRecord, `{"cooldown_until":2000000000.0,"error":"e1"}`)
	if stored, diagnostic := compressingCooldown(t, r.st, r.session); stored.Valid || diagnostic.Valid {
		t.Fatalf("replayed record overwrote cooldown with %v and %v", stored, diagnostic)
	}
	r.answers(`{"value":null}`, r.session, 5, workers.OpCooldownRecord, `{"cooldown_until":5,"error":null}`)
	if stored, diagnostic := compressingCooldown(t, r.st, r.session); !stored.Valid || stored.Float64 != 5 || diagnostic.Valid {
		t.Fatalf("record with null error left %v and %v, want 5 and null", stored, diagnostic)
	}
	if place := r.sequence(); place != 5 {
		t.Fatalf("sequence = %d, want 5", place)
	}
}

// Verify cooldown.restore verifies read-back precision (failing with CooldownMismatchText on lossy int64) and rejects invalid payloads.
func TestCompressingCooldownRestoreVerifiesWhatItWrote(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	r.answers(`{"value":null}`, r.session, 1, workers.OpCooldownRecord, `{"cooldown_until":-1.0,"error":null}`)
	err := r.failed(fault.ErrCooldownRestoreRefused, r.session, 2, workers.OpCooldownRestore,
		`{"snapshot":{"session_exists":true,"cooldown_until":9007199254740993,"error":"x"}}`)
	var conflict *fault.Conflict
	if !errors.As(err, &conflict) || conflict.ID != r.session || conflict.Error() != workers.CooldownMismatchText {
		t.Fatalf("lossy cooldown restore = %v, want CooldownMismatchText conflict", err)
	}
	if stored, diagnostic := compressingCooldown(t, r.st, r.session); !stored.Valid || stored.Float64 != -1 || diagnostic.Valid {
		t.Fatalf("refused restore left %v and %v, want -1 and null", stored, diagnostic)
	}
	r.answers(`{"value":null}`, r.session, 2, workers.OpCooldownRestore, `{"snapshot":{"session_exists":true,"cooldown_until":2e11,"error":null}}`)
	if stored, _ := compressingCooldown(t, r.st, r.session); stored.Float64 != 2e11 {
		t.Fatalf("large deadline stored as %v", stored)
	}
	r.answers(`{"value":null}`, r.session, 3, workers.OpCooldownRestore, `{"snapshot":{"session_exists":true,"cooldown_until":7,"error":"seven"}}`)
	for _, c := range []struct{ operation, payload string }{
		{workers.OpCooldownRecord, `{"cooldown_until":true,"error":null}`},
		{workers.OpCooldownRecord, `{"cooldown_until":"1","error":null}`},
		{workers.OpCooldownRecord, `{"cooldown_until":null,"error":null}`},
		{workers.OpCooldownRecord, `{"cooldown_until":NaN,"error":null}`},
		{workers.OpCooldownRecord, `{"cooldown_until":Infinity,"error":null}`},
		{workers.OpCooldownRecord, `{"cooldown_until":1,"error":5}`},
		{workers.OpCooldownRecord, `{"cooldown_until":1}`},
		{workers.OpCooldownRecord, `{"cooldown_until":1,"error":null,"extra":1}`},
		{workers.OpCooldownRestore, `{"snapshot":{"session_exists":"yes","cooldown_until":null,"error":null}}`},
		{workers.OpCooldownRestore, `{"snapshot":{"session_exists":true,"cooldown_until":NaN,"error":null}}`},
		{workers.OpCooldownRestore, `{"snapshot":{"session_exists":true,"cooldown_until":"1","error":null}}`},
		{workers.OpCooldownRestore, `{"snapshot":{"session_exists":true,"cooldown_until":null,"error":5}}`},
		{workers.OpCooldownRestore, `{"snapshot":{"session_exists":true,"cooldown_until":null}}`},
		{workers.OpCooldownRestore, `{"snapshot":{"session_exists":true,"cooldown_until":null,"error":null,"extra":1}}`},
		{workers.OpCooldownRestore, `{"snapshot":5}`},
		{workers.OpCooldownRestore, `{}`},
		{workers.OpCooldownClear, `{"x":1}`},
	} {
		r.refused(fault.ReasonInvalidParams, r.session, 4, c.operation, c.payload)
	}
	if stored, diagnostic := compressingCooldown(t, r.st, r.session); stored.Float64 != 7 || diagnostic.String != "seven" || r.sequence() != 3 {
		t.Fatalf("refused cooldown payloads left %v, %v, sequence=%d", stored, diagnostic, r.sequence())
	}
}

// Verify compression counters and recovery deadline validate inputs and propagate to Counters and CompressionContext.
func TestCompressingCountersAndTheRecoveryDeadline(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	counters := func() (int64, int64, sql.NullFloat64) {
		t.Helper()
		var fallback, ineffective int64
		var deadline sql.NullFloat64
		compressingScan(t, r.st, `SELECT compression_fallback_streak, compression_ineffective_count, compression_recovery_deadline FROM sessions
			WHERE id = ?`, []any{r.session}, &fallback, &ineffective, &deadline)
		return fallback, ineffective, deadline
	}
	owner := func(want sessions.Counters) {
		t.Helper()
		if read, err := r.st.Counters(t.Context(), r.session); err != nil || read.Fallback != want.Fallback || read.Ineffective !=
			want.Ineffective || read.Overload != want.Overload || !read.Recovery.Equal(want.Recovery) {
			t.Fatalf("Counters = %+v, err=%v, want %+v", read, err, want)
		}
	}
	r.answers(`{"value":null}`, r.session, 1, workers.OpFallback, `{"value":3}`)
	r.answers(`{"value":null}`, r.session, 2, workers.OpIneffective, `{"value":2}`)
	r.answers(`{"value":null}`, r.session, 3, workers.OpRecovery, `{"value":2000000000.0}`)
	if fallback, ineffective, deadline := counters(); fallback != 3 || ineffective != 2 || !deadline.Valid || deadline.Float64 != 2e9 {
		t.Fatalf("counters = %d, %d, %v, want 3, 2, 2e9", fallback, ineffective, deadline)
	}
	owner(sessions.Counters{Fallback: 3, Ineffective: 2, Recovery: fromSeconds(2e9)})
	r.answers(`{"value":null}`, r.session, 4, workers.OpRecovery, `{"value":null}`)
	r.answers(`{"value":null}`, r.session, 5, workers.OpFallback, `{"value":0}`)
	if fallback, _, deadline := counters(); fallback != 0 || deadline.Valid {
		t.Fatalf("fallback=%d, deadline=%v, want 0 and null", fallback, deadline)
	}
	owner(sessions.Counters{Ineffective: 2})
	for _, c := range []struct{ operation, payload string }{
		{workers.OpFallback, `{"value":-1}`},
		{workers.OpFallback, `{"value":true}`},
		{workers.OpFallback, `{"value":null}`},
		{workers.OpFallback, `{"value":1.0}`},
		{workers.OpFallback, `{"value":1.5}`},
		{workers.OpFallback, `{"value":"3"}`},
		{workers.OpFallback, `{"value":99999999999999999999}`},
		{workers.OpFallback, `{}`},
		{workers.OpFallback, `{"value":1,"extra":1}`},
		{workers.OpIneffective, `{"value":-1}`},
		{workers.OpIneffective, `{"value":1.0}`},
		{workers.OpIneffective, `{"value":null}`},
		{workers.OpRecovery, `{"value":"soon"}`},
		{workers.OpRecovery, `{"value":true}`},
		{workers.OpRecovery, `{"value":NaN}`},
		{workers.OpRecovery, `{"value":Infinity}`},
		{workers.OpRecovery, `{"value":99999999999999999999}`},
	} {
		r.refused(fault.ReasonInvalidParams, r.session, 6, c.operation, c.payload)
	}
	if fallback, _, _ := counters(); fallback != 0 || r.sequence() != 5 {
		t.Fatalf("refused counter payloads left fallback=%d, sequence=%d", fallback, r.sequence())
	}
	r.answers(`{"value":null}`, r.session, 6, workers.OpRecovery, `{"value":-5.0}`)
	if _, _, deadline := counters(); !deadline.Valid || deadline.Float64 != -5 {
		t.Fatalf("recovery deadline = %v, want -5", deadline)
	}
	owner(sessions.Counters{Ineffective: 2})
	var read workers.SessionContext
	if err := read.UnmarshalJSON([]byte(r.wrote(r.session, 7, workers.OpCompressionContext, compressingTargetRead(r.session)))); err != nil ||
		read.Compression.Recovery == nil || *read.Compression.Recovery != -5 {
		t.Fatalf("context recovery = %v, err=%v, want -5", read.Compression.Recovery, err)
	}
	r.answers(`{"value":null}`, r.session, 8, workers.OpRecovery, `{"value":7}`)
	r.answers(`{"value":null}`, r.session, 9, workers.OpIneffective, `{"value":0}`)
	if _, ineffective, deadline := counters(); ineffective != 0 || deadline.Float64 != 7 {
		t.Fatalf("ineffective=%d, deadline=%v, want 0 and 7", ineffective, deadline)
	}
	owner(sessions.Counters{Recovery: fromSeconds(7)})
}

// Verify compression.watermark returns the latest active message ID for the session (or 0) and replays recorded results.
func TestCompressingWatermarkReplaysItsAnswer(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	value := func(id int64) string { return `{"value":` + strconv.FormatInt(id, 10) + `}` }
	owner := func(want int64) {
		t.Helper()
		if read, err := r.st.Watermark(t.Context(), r.session); err != nil || read != want {
			t.Fatalf("Watermark = %d, err=%v, want %d", read, err, want)
		}
	}
	r.answers(value(0), r.session, 1, workers.OpWatermark, `{}`)
	first := compressingStored(t, r.st, r.session, compressingText(sessionsv1.Role_ROLE_USER, "hello"))[0]
	r.answers(value(first), r.session, 2, workers.OpWatermark, `{}`)
	owner(first)
	second := compressingStored(t, r.st, r.session, compressingText(sessionsv1.Role_ROLE_ASSISTANT, "hi"))[0]
	r.answers(value(first), r.session, 2, workers.OpWatermark, `{}`)
	r.answers(value(0), r.session, 1, workers.OpWatermark, `{}`)
	owner(second)
	r.answers(value(second), r.session, 3, workers.OpWatermark, `{}`)
	fencedExec(t, r.st, `UPDATE messages SET active = 0 WHERE id = ?`, second)
	compressingStored(t, r.st, authoritySession(t, r.st), compressingText(sessionsv1.Role_ROLE_USER, "elsewhere"))
	r.answers(value(first), r.session, 4, workers.OpWatermark, `{}`)
	owner(first)
	r.refused(fault.ReasonInvalidParams, r.session, 5, workers.OpWatermark, `{"x":1}`)
}

// Verify compression.reopen only reopens compression-closed sessions with no continuation and no live summary lock, clearing expired locks.
func TestCompressingReopenNeedsNoLiveLockAndNoContinuation(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	c := r.st.Coordination()
	reason := func() string {
		t.Helper()
		return fencedText(t, r.st, `SELECT COALESCE(end_reason, '') FROM sessions WHERE id = ?`, r.session)
	}
	r.answers(`{"value":false}`, r.session, 1, workers.OpReopen, `{}`)
	fencedExec(t, r.st, `UPDATE sessions SET ended_at = 2, end_reason = ? WHERE id = ?`, sessions.EndCompression, r.session)
	lockTaken(t, c, r.session, "compressor", authority.CompressionLockTTL, true)
	r.answers(`{"value":false}`, r.session, 2, workers.OpReopen, `{}`)
	if ended := reason(); ended != sessions.EndCompression {
		t.Fatalf("reopen under live lock left end_reason=%q", ended)
	}
	fencedExec(t, r.st, `UPDATE compression_locks SET expires_at = 0 WHERE session_id = ?`, r.session)
	r.answers(`{"value":true}`, r.session, 3, workers.OpReopen, `{}`)
	if ended, open := reason(), readCount(t, r.st, `SELECT COUNT(*) FROM sessions WHERE id = ? AND ended_at IS NULL`, r.session); ended != "" ||
		open != 1 || r.lock(r.session) != "" {
		t.Fatalf("reopen left end_reason=%q, open=%d, lock=%q", ended, open, r.lock(r.session))
	}
	r.answers(`{"value":false}`, r.session, 2, workers.OpReopen, `{}`)
	r.answers(`{"value":true}`, r.session, 3, workers.OpReopen, `{}`)
	r.answers(`{"value":false}`, r.session, 4, workers.OpReopen, `{}`)
	fencedExec(t, r.st, `UPDATE sessions SET ended_at = 4, end_reason = ? WHERE id = ?`, sessions.EndNewSession, r.session)
	r.answers(`{"value":false}`, r.session, 5, workers.OpReopen, `{}`)
	if ended := reason(); ended != sessions.EndNewSession {
		t.Fatalf("reopen of new-session end left end_reason=%q", ended)
	}
	r.continued(r.session, "compressing-published")
	r.answers(`{"value":false}`, r.session, 6, workers.OpReopen, `{}`)
	if ended := reason(); ended != sessions.EndCompression {
		t.Fatalf("reopen with published continuation left end_reason=%q", ended)
	}
	r.refused(fault.ReasonInvalidParams, r.session, 7, workers.OpReopen, `{"x":1}`)
}

// Verify compression.boundary enforces matching routing key and surface and returns conversation generation from bumpConversation.
func TestCompressingBoundaryReadsOnlyTheSessionChat(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	key := "agent:main:telegram:dm:1"
	fencedExec(t, r.st, `UPDATE sessions SET surface = 'telegram', session_key = ? WHERE id = ?`, key, r.session)
	peer := func(key, source string) string {
		return `{"session_key":` + strconv.Quote(key) + `,"source":` + strconv.Quote(source) + `}`
	}
	for _, payload := range []string{peer(key, "api"), peer("agent:main:telegram:dm:2", "telegram"), peer(key+" ", "telegram"),
		`{"session_key":5,"source":"telegram"}`, `{"session_key":null,"source":"telegram"}`, `{"session_key":"` + key + `","source":null}`} {
		r.refused(fault.ReasonPermissionDenied, r.session, 1, workers.OpBoundary, payload)
	}
	r.refused(fault.ReasonInvalidParams, r.session, 1, workers.OpBoundary, `{"session_key":"`+key+`"}`)
	r.answers(`{"value":null}`, r.session, 1, workers.OpBoundary, peer(key, "telegram"))
	for i, earlier := range []string{"compressing-earlier-1", "compressing-earlier-2"} {
		fencedExec(t, r.st, `INSERT INTO sessions (id, profile, source, surface, session_key, started_at) VALUES (?, 'default', 'telegram', 'telegram',
			?, 1)`, earlier, key)
		if err := r.st.write(t.Context(), func(tx *sql.Tx) error { return bumpConversation(t.Context(), tx, earlier, sessions.EndReset) }); err != nil {
			t.Fatal(err)
		}
		if generation := fencedText(t, r.st, `SELECT generation FROM conversation_generations WHERE source = 'telegram' AND session_key = ?`,
			key); generation != strconv.Itoa(i+1) {
			t.Fatalf("resetting %s left generation=%s", earlier, generation)
		}
	}
	r.answers(`{"value":2}`, r.session, 2, workers.OpBoundary, peer(key, "telegram"))
	if generation, err := r.st.ConversationGeneration(t.Context(), "telegram", key); err != nil || generation != 2 {
		t.Fatalf("ConversationGeneration = %d, err=%v, want 2", generation, err)
	}
	r.answers(`{"value":null}`, r.session, 1, workers.OpBoundary, peer(key, "telegram"))
	fencedExec(t, r.st, `INSERT INTO conversation_generations (source, session_key, generation) VALUES ('api', ?, 9)`, key)
	r.answers(`{"value":2}`, r.session, 3, workers.OpBoundary, peer(key, "telegram"))
	fencedExec(t, r.st, `UPDATE sessions SET session_key = NULL WHERE id = ?`, r.session)
	r.answers(`{"value":null}`, r.session, 4, workers.OpBoundary, peer("", "telegram"))
	r.answers(`{"value":null}`, r.session, 5, workers.OpBoundary, `{"session_key":null,"source":"telegram"}`)
	r.refused(fault.ReasonPermissionDenied, r.session, 6, workers.OpBoundary, `{"session_key":null,"source":"api"}`)
	if place := r.sequence(); place != 5 {
		t.Fatalf("sequence = %d, want 5", place)
	}
}

// compressingTargetRead builds a {"target"} read payload.
func compressingTargetRead(target string) string {
	return `{"target":` + strconv.Quote(target) + `}`
}

// compressingHistoryRead builds a history read payload with the specified boolean flags enabled.
func compressingHistoryRead(t *testing.T, target string, on ...string) string {
	t.Helper()
	payload := map[string]any{"target": target, "include_ancestors": false, "include_inactive": false, "repair_alternation": false,
		"include_row_ids": false, "include_compacted": false}
	for _, key := range on {
		payload[key] = true
	}
	return compressingPayload(t, payload, nil)
}

// compressingHistory unmarshals a history read response.
func compressingHistory(t *testing.T, answer string) []*sessionsv1.Message {
	t.Helper()
	var read workers.History
	if err := read.UnmarshalJSON([]byte(answer)); err != nil {
		t.Fatalf("unmarshal history %s: %v", answer, err)
	}
	return read.Messages
}

// compressingRead checks that messages match expected texts and row IDs.
func compressingRead(t *testing.T, what string, messages []*sessionsv1.Message, texts []string, ids []int64) {
	t.Helper()
	got, rows := make([]string, len(messages)), make([]int64, len(messages))
	for i, m := range messages {
		got[i], rows[i] = m.GetText(), m.GetId()
	}
	if !slices.Equal(got, texts) || !slices.Equal(rows, ids) {
		t.Fatalf("%s returned texts %q and ids %v, want %q and %v", what, got, rows, texts, ids)
	}
}

// Verify compression.context returns full session metadata, system prompt, tools (preferring pinned hash), and compression state without
// changing runtime_revision.
func TestCompressingContextIsTheWholeRecordAndReplays(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	root, foreign := authoritySession(t, r.st), authoritySession(t, r.st)
	fencedExec(t, r.st, `UPDATE sessions SET parent_session_id = ?, relation = ?, title = 'worker title', billing_provider = 'prov',
		billing_base_url = 'https://b', billing_mode = 'm', model_config = '{"k":"v"}', project_id = 'p1', transport_profile = 'tp',
		fork_after_row_id = 7 WHERE id = ?`, root, sessions.RelationSubagent, r.session)
	if err := r.st.write(t.Context(), func(tx *sql.Tx) error {
		return storePrompt(t.Context(), tx, r.session, "prefix\n", []string{"t1", "t2"})
	}); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, r.st, `UPDATE sessions SET compression_failure_cooldown_until = 2000000000.0, compression_failure_error = 'boom',
		compression_fallback_streak = 2, compression_ineffective_count = 3, compression_overload_streak = 4,
		compression_recovery_deadline = 2000000100.0 WHERE id = ?`, r.session)
	revision := readCount(t, r.st, `SELECT runtime_revision FROM sessions WHERE id = ?`, r.session)
	first := r.wrote(r.session, 1, workers.OpCompressionContext, compressingTargetRead(r.session))
	var read workers.SessionContext
	if err := read.UnmarshalJSON([]byte(first)); err != nil {
		t.Fatal(err)
	}
	record := read.Session
	if record.GetId() != r.session || record.GetParentId() != root || record.GetRelation() != sessions.RelationSubagent ||
		record.GetTitle() != "worker title" || record.GetProvider() != "prov" || record.GetBaseUrl() != "https://b" ||
		record.GetBillingMode() != "m" || record.GetModelConfig() != `{"k":"v"}` || record.GetProjectId() != "p1" ||
		record.GetTransportProfile() != "tp" || record.GetForkAfterRowId() != 7 || record.GetRuntimeRevision() != int64(revision) ||
		record.GetRuntimeGeneration() != 0 {
		t.Fatalf("context session record = %v", record)
	}
	if read.SystemPrompt != "prefix\n" || read.Tools != `["t1","t2"]` {
		t.Fatalf("context prompt=%q, tools=%q", read.SystemPrompt, read.Tools)
	}
	if state := read.Compression; state.CooldownUntil == nil || *state.CooldownUntil != 2e9 || state.CooldownError == nil ||
		*state.CooldownError != "boom" || state.Fallback != 2 || state.Ineffective != 3 || state.Overload != 4 || state.Recovery == nil ||
		*state.Recovery != 2e9+100 {
		t.Fatalf("context compression state = %+v", state)
	}
	ancestor := r.wrote(r.session, 2, workers.OpCompressionContext, compressingTargetRead(root))
	var above workers.SessionContext
	if err := above.UnmarshalJSON([]byte(ancestor)); err != nil || above.Session.GetId() != root {
		t.Fatalf("ancestor context = %s, err=%v", ancestor, err)
	}
	if above.Compression != (workers.CompressionState{}) {
		t.Fatalf("ancestor compression state = %+v, want zero", above.Compression)
	}
	if now := readCount(t, r.st, `SELECT runtime_revision FROM sessions WHERE id = ?`, r.session); now != revision {
		t.Fatalf("reads changed runtime_revision from %d to %d", revision, now)
	}
	fencedExec(t, r.st, `UPDATE sessions SET title = 'renamed' WHERE id = ?`, r.session)
	r.answers(first, r.session, 1, workers.OpCompressionContext, compressingTargetRead(r.session))
	r.refused(fault.ReasonAdmissionConflict, r.session, 1, workers.OpCompressionContext, compressingTargetRead(root))
	r.refused(fault.ReasonPermissionDenied, r.session, 3, workers.OpCompressionContext, compressingTargetRead(foreign))
	for _, payload := range []string{compressingTargetRead(""), `{"target":5}`, `{}`, `{"target":"` + r.session + `","extra":1}`} {
		r.refused(fault.ReasonInvalidParams, r.session, 3, workers.OpCompressionContext, payload)
	}
	fencedExec(t, r.st, `INSERT INTO system_prompts (hash, prompt) VALUES ('compressing-pin', '{"version":"v1"}')`)
	fencedExec(t, r.st, `UPDATE sessions SET tools_hash = 'compressing-pin' WHERE id = ?`, r.session)
	var pinned workers.SessionContext
	if err := pinned.UnmarshalJSON([]byte(r.wrote(r.session, 3, workers.OpCompressionContext, compressingTargetRead(r.session)))); err != nil ||
		pinned.Tools != `{"version":"v1"}` || pinned.Session.GetTitle() != "renamed" {
		t.Fatalf("pinned tool context tools=%q, title=%q, err=%v", pinned.Tools, pinned.Session.GetTitle(), err)
	}
	if place := r.sequence(); place != 3 {
		t.Fatalf("sequence = %d, want 3", place)
	}
}

// Verify compression.lineage returns readable sessions, compression lineage, root, tip, resume target, declared scope, and tool root.
func TestCompressingLineageViewMatchesTheLineageReads(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	root, foreign := authoritySession(t, r.st), authoritySession(t, r.st)
	fencedExec(t, r.st, `UPDATE sessions SET parent_session_id = ?, relation = ?, surface = ' contract ' WHERE id = ?`, root,
		sessions.RelationSubagent, r.session)
	view := func(answer string) workers.LineageView {
		t.Helper()
		var read workers.LineageView
		if err := read.UnmarshalJSON([]byte(answer)); err != nil {
			t.Fatalf("unmarshal lineage %s: %v", answer, err)
		}
		return read
	}
	before := r.wrote(r.session, 1, workers.OpCompressionLineage, compressingTargetRead(r.session))
	if tip := view(before).Tip; tip != r.session {
		t.Fatalf("tip before continuation = %s", tip)
	}
	child := r.continued(r.session, "compressing-child")
	r.answers(before, r.session, 1, workers.OpCompressionLineage, compressingTargetRead(r.session))
	readable := []string{root, r.session, r.session, child}
	for i, want := range []workers.LineageView{
		{Readable: readable, Lineage: []string{r.session, child}, Root: root, Tip: child, Resume: child, Fork: true, Source: "contract",
			ToolRoot: r.session},
		{Readable: readable, Lineage: []string{root}, Root: root, Tip: root, Resume: root, Fork: false, Source: "app", ToolRoot: root},
		{Readable: readable, Lineage: []string{r.session, child}, Root: root, Tip: child, Resume: child, Fork: false, Source: "contract",
			ToolRoot: child},
	} {
		target := []string{r.session, root, child}[i]
		got := view(r.wrote(r.session, int64(i+2), workers.OpCompressionLineage, compressingTargetRead(target)))
		if !slices.Equal(got.Readable, want.Readable) || !slices.Equal(got.Lineage, want.Lineage) || got.Root != want.Root || got.Tip != want.Tip ||
			got.Resume != want.Resume || got.Fork != want.Fork || got.Source != want.Source || got.ToolRoot != want.ToolRoot {
			t.Fatalf("lineage view for %s = %+v, want %+v", target, got, want)
		}
	}
	r.refused(fault.ReasonPermissionDenied, r.session, 5, workers.OpCompressionLineage, compressingTargetRead(foreign))
	r.refused(fault.ReasonInvalidParams, r.session, 5, workers.OpCompressionLineage, compressingTargetRead(""))
	if place := r.sequence(); place != 4 {
		t.Fatalf("sequence = %d, want 4", place)
	}
}

// Verify ancestryOf, resumeFrom, toolRotationRoot, and declaredScope helper walks.
func TestCompressingLineageWalks(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	add := func(id, surface, relation, parent, reason string) {
		t.Helper()
		fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, relation, conversation_id, parent_session_id, started_at, ended_at,
			end_reason) VALUES (?, 'default', 'app', ?, ?, ?, NULLIF(?, ''), 1, CASE WHEN ? = '' THEN NULL ELSE 2 END, NULLIF(?, ''))`, id, surface,
			relation, id, parent, reason, reason)
	}
	add("w-root", "app", "", "", "")
	add("w-branch", "app", sessions.RelationBranch, "w-root", "")
	add("w-open", "app", "", "", "")
	add("w-below", "app", sessions.RelationContinuation, "w-open", "")
	add("w-stop", "app", "", "", sessions.EndNewSession)
	add("w-after", "app", sessions.RelationContinuation, "w-stop", "")
	add("t-1", toolSurface, "", "", sessions.EndCompression)
	add("t-2", toolSurface, sessions.RelationContinuation, "t-1", sessions.EndCompression)
	add("t-3", toolSurface, sessions.RelationContinuation, "t-2", "")
	add("t-other", "app", "", "", sessions.EndCompression)
	add("t-mixed", toolSurface, sessions.RelationContinuation, "t-other", "")
	compressingStored(t, st, "w-below", compressingText(sessionsv1.Role_ROLE_USER, "retained"))
	compressingStored(t, st, "w-after", compressingText(sessionsv1.Role_ROLE_USER, "past the boundary"))
	db := readDB(t, st)
	for id, want := range map[string][]string{"w-branch": {"w-root", "w-branch"}, "w-root": {"w-root"}, "absent": {"absent"}, "": {""}} {
		if got, err := ancestryOf(ctx, db, id); err != nil || !slices.Equal(got, want) {
			t.Errorf("ancestryOf(%q) = %v, %v, want %v", id, got, err, want)
		}
	}
	for id, want := range map[string]string{"w-open": "w-below", "w-stop": "w-after", "w-root": "w-root"} {
		if got, err := resumeFrom(ctx, db, id); err != nil || got != want {
			t.Errorf("resumeFrom(%q) = %q, %v, want %q", id, got, err, want)
		}
	}
	for id, want := range map[string]string{"t-3": "t-1", "t-2": "t-1", "t-1": "t-1", "t-mixed": "t-mixed", "w-below": "w-below", "absent": "absent"} {
		if got, err := toolRotationRoot(ctx, db, id); err != nil || got != want {
			t.Errorf("toolRotationRoot(%q) = %q, %v, want %q", id, got, err, want)
		}
	}
	for id, want := range map[string]bool{"w-branch": true, "w-below": false, "w-root": false, "absent": false} {
		if fork, _, err := declaredScope(ctx, db, id); err != nil || fork != want {
			t.Errorf("declaredScope(%q) = %v, %v, want %v", id, fork, err, want)
		}
	}
}

// Verify compression.history handles all five boolean flags, enforces authorization, replays recorded messages, and validates parameters.
func TestCompressingHistoryReadsEachSwitch(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	foreign := authoritySession(t, r.st)
	parent := compressingStored(t, r.st, r.session, compressingText(sessionsv1.Role_ROLE_USER, "hello"),
		compressingText(sessionsv1.Role_ROLE_ASSISTANT, "hi"))
	child := r.continued(r.session, "compressing-child")
	again := compressingStored(t, r.st, child, compressingText(sessionsv1.Role_ROLE_USER, "again"))[0]
	both, everything := []string{"hello", "hi"}, []string{"hello", "hi", "again"}
	steps := []struct {
		target string
		on     []string
		texts  []string
		ids    []int64
	}{
		{r.session, nil, both, []int64{0, 0}},
		{r.session, []string{"include_inactive", "include_row_ids"}, both, parent},
		{r.session, []string{"include_compacted", "include_ancestors"}, both, []int64{0, 0}},
		{r.session, []string{"repair_alternation", "include_ancestors", "include_row_ids"}, both, parent},
		{child, nil, []string{"again"}, []int64{0}},
		{child, []string{"include_inactive", "include_row_ids"}, []string{"again"}, []int64{again}},
		{child, []string{"include_compacted", "include_ancestors"}, everything, []int64{0, 0, 0}},
		{child, []string{"repair_alternation", "include_ancestors", "include_row_ids"}, everything, append(slices.Clone(parent), again)},
	}
	answers := make([]string, len(steps))
	for i, step := range steps {
		answers[i] = r.wrote(r.session, int64(i+1), workers.OpCompressionHistory, compressingHistoryRead(t, step.target, step.on...))
		compressingRead(t, "history read "+strconv.Itoa(i+1), compressingHistory(t, answers[i]), step.texts, step.ids)
	}
	compressingStored(t, r.st, child, compressingText(sessionsv1.Role_ROLE_ASSISTANT, "late"))
	r.answers(answers[4], r.session, 5, workers.OpCompressionHistory, compressingHistoryRead(t, child))
	r.refused(fault.ReasonAdmissionConflict, r.session, 1, workers.OpCompressionHistory, compressingHistoryRead(t, r.session, "include_inactive"))
	r.refused(fault.ReasonPermissionDenied, r.session, 9, workers.OpCompressionHistory, compressingHistoryRead(t, foreign))
	for _, payload := range []string{
		`{"target":"` + child + `","include_ancestors":false,"include_inactive":false,"repair_alternation":false,"include_row_ids":1,` +
			`"include_compacted":false}`,
		`{"target":"` + child + `","include_ancestors":false,"include_inactive":false,"repair_alternation":false,"include_row_ids":false}`,
		`{"target":"` + child + `","include_ancestors":false,"include_inactive":false,"repair_alternation":false,"include_row_ids":false,` +
			`"include_compacted":false,"extra":true}`,
		compressingHistoryRead(t, ""),
	} {
		r.refused(fault.ReasonInvalidParams, r.session, 9, workers.OpCompressionHistory, payload)
	}
	if place := r.sequence(); place != 8 {
		t.Fatalf("sequence = %d, want 8", place)
	}
}

// Verify history reads deduplicate parent messages copied into continuations in model/display views while keeping all rows when
// include_inactive is true.
func TestCompressingHistoryReadsALaterCopyOnce(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	hello, hi := compressingText(sessionsv1.Role_ROLE_USER, "hello"), compressingText(sessionsv1.Role_ROLE_ASSISTANT, "hi")
	parent := compressingStored(t, r.st, r.session, hello, hi)
	child := r.continued(r.session, "compressing-child")
	copied := compressingStored(t, r.st, child, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "hi", Uid: hi.GetUid()},
		compressingText(sessionsv1.Role_ROLE_USER, "again"))
	for i, step := range []struct {
		on    []string
		texts []string
		ids   []int64
	}{
		{[]string{"include_ancestors", "include_row_ids"}, []string{"hello", "hi", "again"}, []int64{parent[0], copied[0], copied[1]}},
		{[]string{"include_ancestors", "include_compacted", "include_row_ids"}, []string{"hello", "hi", "again"},
			[]int64{parent[0], copied[0], copied[1]}},
		{[]string{"include_ancestors", "include_inactive", "include_row_ids"}, []string{"hello", "hi", "hi", "again"},
			[]int64{parent[0], parent[1], copied[0], copied[1]}},
	} {
		answer := r.wrote(r.session, int64(i+1), workers.OpCompressionHistory, compressingHistoryRead(t, child, step.on...))
		compressingRead(t, "lineage read "+strconv.Itoa(i+1), compressingHistory(t, answer), step.texts, step.ids)
	}
}

// Verify that display history omits messages if their newest row was deleted even when an older compacted row exists.
func TestCompressingHistoryHidesARemovedMessageInTheUserView(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	stored := compressingStored(t, r.st, r.session, compressingText(sessionsv1.Role_ROLE_USER, "A"),
		compressingText(sessionsv1.Role_ROLE_ASSISTANT, "B"), &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "C", Uid: "compressing-uid-c"})
	again := compressingStored(t, r.st, r.session, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "C", Uid: "compressing-uid-c"})[0]
	fencedExec(t, r.st, `UPDATE messages SET active = 0, compacted = 1 WHERE id IN (?, ?)`, stored[0], stored[2])
	fencedExec(t, r.st, `UPDATE messages SET active = 0, compacted = 0 WHERE id IN (?, ?)`, stored[1], again)
	if shown := compressingTexts(t, r.st, r.session, sessions.Display); !slices.Equal(shown, []string{"A", "C"}) {
		t.Fatalf("plain display read = %q", shown)
	}
	for i, step := range []struct {
		on    []string
		texts []string
		ids   []int64
	}{
		{[]string{"include_compacted", "include_row_ids"}, []string{"A"}, []int64{stored[0]}},
		{[]string{"include_compacted", "include_inactive", "include_row_ids"}, []string{"A", "B", "C"}, []int64{stored[0], stored[1], again}},
		{[]string{"include_inactive", "include_row_ids"}, []string{"A", "B", "C", "C"}, []int64{stored[0], stored[1], stored[2], again}},
		{nil, []string{}, []int64{}},
	} {
		answer := r.wrote(r.session, int64(i+1), workers.OpCompressionHistory, compressingHistoryRead(t, r.session, step.on...))
		compressingRead(t, "read "+strconv.Itoa(i+1), compressingHistory(t, answer), step.texts, step.ids)
	}
}

// Verify context and history read receipts retire on execution finish (stale_generation) while lineage read receipts remain replayable.
func TestCompressingReadReceiptsAfterTheFinish(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	r.wrote(r.session, 1, workers.OpCompressionContext, compressingTargetRead(r.session))
	lineage := r.wrote(r.session, 2, workers.OpCompressionLineage, compressingTargetRead(r.session))
	r.wrote(r.session, 3, workers.OpCompressionHistory, compressingHistoryRead(t, r.session))
	if _, err := r.st.receipt(t.Context(), r.at(r.session, 4), workers.OpFinish, json.RawMessage(`{}`),
		map[string]operation{workers.OpFinish: finishExecution}); err != nil {
		t.Fatal(err)
	}
	r.refused(fault.ReasonStaleGeneration, r.session, 1, workers.OpCompressionContext, compressingTargetRead(r.session))
	r.answers(lineage, r.session, 2, workers.OpCompressionLineage, compressingTargetRead(r.session))
	r.refused(fault.ReasonStaleGeneration, r.session, 3, workers.OpCompressionHistory, compressingHistoryRead(t, r.session))
	r.refused(fault.ReasonStaleGeneration, r.session, 5, workers.OpLockHolder, `{}`)
}

// Verify alternated repairs role ordering across four passes and preserves absorbed/retired row metadata for compaction tracking.
func TestCompressingRepairMendsTheRoleOrder(t *testing.T) {
	t.Parallel()
	message := func(role sessionsv1.Role, text string, id int64, calls ...string) *sessionsv1.Message {
		m := &sessionsv1.Message{Role: role, Text: text, Id: id, Uid: "u" + strconv.FormatInt(id, 10)}
		for _, call := range calls {
			m.ToolCalls = append(m.ToolCalls, &sessionsv1.ToolCall{Id: call})
		}
		return m
	}
	result := func(call string, id int64) *sessionsv1.Message {
		m := message(sessionsv1.Role_ROLE_TOOL, "result", id)
		m.ToolCallId = call
		return m
	}
	user := func(text string, id int64) *sessionsv1.Message { return message(sessionsv1.Role_ROLE_USER, text, id) }
	assistant := func(text string, id int64, calls ...string) *sessionsv1.Message {
		return message(sessionsv1.Role_ROLE_ASSISTANT, text, id, calls...)
	}
	callIDs := func(m *sessionsv1.Message) []string {
		var ids []string
		for _, call := range m.GetToolCalls() {
			ids = append(ids, call.GetId())
		}
		return ids
	}
	merged := mergeAssistants([]*sessionsv1.Message{assistant("one", 1), assistant("two", 2)})
	if len(merged) != 1 || merged[0].GetText() != "one\ntwo" || !slices.Equal(merged[0].GetAbsorbedIds(), []int64{2}) ||
		!slices.Equal(merged[0].GetAbsorbed(), []string{"u2"}) || merged[0].GetVersion() != "" {
		t.Fatalf("merged assistants = %v", merged)
	}
	merged = mergeAssistants([]*sessionsv1.Message{assistant("", 1, "c1"), assistant("", 2, "c2")})
	if len(merged) != 1 || !slices.Equal(callIDs(merged[0]), []string{"c1", "c2"}) || !slices.Equal(merged[0].GetAbsorbedIds(), []int64{2}) {
		t.Fatalf("merged calling assistants = %v", merged)
	}
	reasoned := assistant("two", 2)
	reasoned.Reasoning = "why"
	if merged = mergeAssistants([]*sessionsv1.Message{assistant("one", 1), reasoned}); merged[0].GetReasoning() != "why" {
		t.Fatalf("merged reasoning = %q, want why", merged[0].GetReasoning())
	}
	checked := assistant("check", 1)
	checked.FinishReason = "verification_required"
	merged = mergeAssistants([]*sessionsv1.Message{checked, assistant("final", 2)})
	if len(merged) != 1 || merged[0].GetText() != "final" || !slices.Equal(merged[0].GetAbsorbedIds(), []int64{1}) {
		t.Fatalf("superseded verification merge = %v, want next assistant", merged)
	}
	kept := dropStrayResults([]*sessionsv1.Message{user("q", 1), result("ghost", 2)})
	if len(kept) != 1 || !slices.Equal(kept[0].GetAbsorbedIds(), []int64{2}) {
		t.Fatalf("dropStrayResults = %v", kept)
	}
	kept = dropStrayResults([]*sessionsv1.Message{assistant("", 1, "call_1|item_1"), result("call_1", 2), result("call_1", 3)})
	if len(kept) != 2 || kept[1].GetId() != 2 || !slices.Equal(kept[1].GetAbsorbedIds(), []int64{3}) {
		t.Fatalf("duplicate call result drop = %v", kept)
	}
	kept = dropStrayResults([]*sessionsv1.Message{result("ghost", 1), user("q", 2)})
	if len(kept) != 1 || kept[0].GetId() != 2 || !slices.Equal(kept[0].GetAbsorbedIds(), []int64{1}) {
		t.Fatalf("leading stray result drop = %v", kept)
	}
	kept = pruneUnanswered([]*sessionsv1.Message{assistant("", 1, "c1", "c2"), result("c1", 2), assistant("", 3, "c3"), assistant("reply", 4, "c4"),
		user("next", 5)})
	if len(kept) != 4 || !slices.Equal(callIDs(kept[0]), []string{"c1"}) || !slices.Equal(kept[1].GetAbsorbedIds(), []int64{3}) ||
		kept[2].GetText() != "reply" || len(kept[2].GetToolCalls()) != 0 || kept[3].GetText() != "next" {
		t.Fatalf("pruneUnanswered = %v", kept)
	}
	users := mergeUsers([]*sessionsv1.Message{user("a", 1), user("b", 2)})
	if len(users) != 1 || users[0].GetText() != "a\n\nb" || !slices.Equal(users[0].GetAbsorbedIds(), []int64{2}) ||
		!slices.Equal(users[0].GetAbsorbed(), []string{"u2"}) {
		t.Fatalf("merged users = %v", users)
	}
	summary, steer, observed, pictured := user("summary", 1), user("steer", 1), user("observed", 1), user("picture", 1)
	summary.Summary, steer.Display, observed.Observed = true, steerDisplay, true
	pictured.Media = []*sessionsv1.Media{{MimeType: "image/png"}}
	for _, first := range []*sessionsv1.Message{summary, steer, observed, pictured} {
		if apart := mergeUsers([]*sessionsv1.Message{first, user("b", 2)}); len(apart) != 2 {
			t.Errorf("user message after %q merged unexpectedly: %v", first.GetText(), apart)
		}
	}
	mended := alternated([]*sessionsv1.Message{user("a", 1), user("b", 2), assistant("one", 3), assistant("two", 4), result("ghost", 5)})
	if len(mended) != 2 || mended[0].GetText() != "a\n\nb" || mended[1].GetText() != "one\ntwo" ||
		!slices.Equal(mended[1].GetAbsorbedIds(), []int64{4, 5}) {
		t.Fatalf("alternated = %v", mended)
	}
}

// Verify history repair merges consecutive user rows and populates ID, AbsorbedIds, Merged count, and clears Version.
func TestCompressingHistoryRepairNamesTheRowsItMerged(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	stored := compressingStored(t, r.st, r.session, compressingText(sessionsv1.Role_ROLE_USER, "a"), compressingText(sessionsv1.Role_ROLE_USER, "b"))
	plain := compressingHistory(t, r.wrote(r.session, 1, workers.OpCompressionHistory, compressingHistoryRead(t, r.session, "include_row_ids")))
	compressingRead(t, "unrepaired read", plain, []string{"a", "b"}, stored)
	mended := compressingHistory(t, r.wrote(r.session, 2, workers.OpCompressionHistory, compressingHistoryRead(t, r.session, "include_row_ids",
		"repair_alternation")))
	compressingRead(t, "repaired read", mended, []string{"a\n\nb"}, stored[:1])
	if !slices.Equal(mended[0].GetAbsorbedIds(), stored[1:]) || mended[0].GetMerged() != 2 || mended[0].GetVersion() != "" {
		t.Fatalf("merged message absorbed=%v, merged=%d, version=%q", mended[0].GetAbsorbedIds(),
			mended[0].GetMerged(), mended[0].GetVersion())
	}
}

// Verify history blanks bare tool markers on assistant messages with tool calls and attaches active reactions in display view.
func TestCompressingHistoryBlanksAToolMarkerAndCarriesReactions(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	marked := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "[memory]", ToolCalls: []*sessionsv1.ToolCall{{Id: "c1", Name: "memory"}}}
	answer := compressingText(sessionsv1.Role_ROLE_TOOL, "done")
	answer.ToolCallId = "c1"
	stored := compressingStored(t, r.st, r.session, compressingText(sessionsv1.Role_ROLE_USER, "go"), marked, answer,
		compressingText(sessionsv1.Role_ROLE_ASSISTANT, "[memory]"))
	fencedExec(t, r.st, `INSERT INTO message_reactions (message_id, session_id, author, emoji, at, seen) VALUES (?1, ?2, 'user', '+1', 1, 0),
		(?1, ?2, 'other', '', 2, 1), (?3, ?2, 'user', 'eyes', 3, 1)`, stored[0], r.session, stored[3])
	texts := []string{"go", "", "done", "[memory]"}
	for i, on := range [][]string{{"include_row_ids"}, {"include_compacted", "include_row_ids"}, {"include_compacted"}} {
		read := compressingHistory(t, r.wrote(r.session, int64(i+1), workers.OpCompressionHistory, compressingHistoryRead(t, r.session, on...)))
		ids := stored
		if !slices.Contains(on, "include_row_ids") {
			ids = []int64{0, 0, 0, 0}
		}
		compressingRead(t, "read "+strconv.Itoa(i+1), read, texts, ids)
		if read[1].GetVersion() != "" || len(read[1].GetToolCalls()) != 1 {
			t.Fatalf("read %d blanked message version=%q, calls=%d", i+1, read[1].GetVersion(), len(read[1].GetToolCalls()))
		}
		display := slices.Contains(on, "include_compacted")
		var emoji []string
		for _, m := range read {
			for _, reaction := range m.GetReactions() {
				emoji = append(emoji, reaction.GetAuthor()+":"+reaction.GetEmoji())
			}
		}
		if want := []string{"user:+1", "user:eyes"}; display && !slices.Equal(emoji, want) || !display && len(emoji) != 0 {
			t.Fatalf("read %d reactions = %q", i+1, emoji)
		}
		if display && (len(read[0].GetReactions()) != 1 || len(read[3].GetReactions()) != 1) {
			t.Fatalf("read %d placed reactions on wrong messages: %v", i+1, read)
		}
	}
	if states := compressingStates(t, r.st, r.session); states[1] != "[memory]:1:0" {
		t.Fatalf("stored marker row = %q", states[1])
	}
}

// Verify all history read modes apply loadedView stripping (recalled memory and surrounding whitespace) without modifying stored rows.
func TestCompressingHistoryReadsTheLoadedView(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	leaked := "<memory-context>\nstale memory\n</memory-context>\n\nVisible answer"
	stored := compressingStored(t, r.st, r.session, compressingText(sessionsv1.Role_ROLE_USER, "  ask \n"),
		compressingText(sessionsv1.Role_ROLE_ASSISTANT, leaked))
	reads := [][]string{{"include_row_ids"}, {"include_compacted", "include_row_ids"}, {"include_inactive", "include_row_ids"},
		{"include_compacted", "include_inactive", "include_row_ids"}}
	for i, on := range reads {
		read := compressingHistory(t, r.wrote(r.session, int64(i+1), workers.OpCompressionHistory, compressingHistoryRead(t, r.session, on...)))
		what := "read with " + strings.Join(on, ", ")
		compressingRead(t, what, read, []string{"ask", "Visible answer"}, stored)
		for _, m := range read {
			if m.GetVersion() != "" {
				t.Fatalf("%s left message %d with version %q", what, m.GetId(), m.GetVersion())
			}
		}
	}
	kept, err := r.st.Messages(t.Context(), r.session, sessions.All)
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 2 || kept[0].GetText() != "  ask \n" || kept[1].GetText() != leaked {
		t.Fatalf("stored rows = %v, want original appended texts", kept)
	}
}

// publication builds a compression.publish payload with overrides and optional dropped keys.
func (r *compressingRig) publication(child string, over map[string]any, drop ...string) string {
	r.t.Helper()
	return compressingPayload(r.t, map[string]any{
		"child_session_id": child, "source": "app", "messages": []any{compressingMessage(sessionsv1.Role_ROLE_ASSISTANT, "summary")},
		"model": nil, "model_config": nil, "system_prompt": nil, "cwd": nil, "profile_name": nil, "compression_lock_holder": compressingHolder,
		"require_compression_lease": true, "require_lease_refresh": true, "lease_ttl_seconds": 300, "watermark": nil, "watermark_ceiling": nil,
	}, over, drop...)
}

// archive builds a compression.archive payload with overrides and optional dropped keys.
func (r *compressingRig) archive(over map[string]any, drop ...string) string {
	r.t.Helper()
	return compressingPayload(r.t, map[string]any{
		"messages": []any{compressingMessage(sessionsv1.Role_ROLE_ASSISTANT, "summary")}, "model_config_patch": nil, "watermark": nil,
		"lock_holder": nil, "tail_count": 0, "carried_messages": []any{}, "covered_ids": nil, "unresolved_held": nil, "held_for_cas": nil,
	}, over, drop...)
}

// appendPayload builds a compression.append payload with overrides and optional dropped keys.
func (r *compressingRig) appendPayload(over map[string]any, drop ...string) string {
	r.t.Helper()
	return compressingPayload(r.t, map[string]any{
		"messages": []any{compressingMessage(sessionsv1.Role_ROLE_ASSISTANT, "handoff")}, "compression_lock_holder": nil,
		"turn_lease_holder": nil, "turn_lease_ttl_seconds": 300,
	}, over, drop...)
}

// compressingCarried builds a preserved protojson message map retaining its UID.
func compressingCarried(m *sessionsv1.Message) map[string]any {
	row := compressingMessage(m.GetRole(), m.GetText())
	row["uid"] = m.GetUid()
	return row
}

// Verify that compression.archive runs compactTx in-place under the summary lock, retains preserved tails and post-watermark rows, applies
// sidecar patch, and replays cleanly.
func TestCompressingArchiveIsTheCompactionInsideTheReceipt(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	keep := compressingText(sessionsv1.Role_ROLE_USER, "stay")
	stored := compressingStored(t, r.st, r.session, compressingText(sessionsv1.Role_ROLE_USER, "a"),
		compressingText(sessionsv1.Role_ROLE_USER, "b"), keep)
	compressingStored(t, r.st, r.session, compressingText(sessionsv1.Role_ROLE_USER, "late"))
	lockTaken(t, r.st.Coordination(), r.session, compressingHolder, authority.CompressionLockTTL, true)
	payload := r.archive(map[string]any{"messages": []any{compressingMessage(sessionsv1.Role_ROLE_ASSISTANT, "summary"),
		compressingCarried(keep)}, "watermark": stored[2], "lock_holder": compressingHolder, "tail_count": 1,
		"model_config_patch": map[string]any{"_usage_anchor": 5}})
	first := r.wrote(r.session, 1, workers.OpCompressionArchive, payload)
	var result workers.ArchiveResult
	if err := result.UnmarshalJSON([]byte(first)); err != nil {
		t.Fatal(err)
	}
	active, err := r.st.Messages(t.Context(), r.session, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 3 {
		t.Fatalf("compacted session active rows = %d, want 3", len(active))
	}
	compressingRead(t, "compacted session", active, []string{"summary", "stay", "late"}, []int64{active[0].GetId(), active[1].GetId(),
		active[2].GetId()})
	if active[1].GetUid() != keep.GetUid() {
		t.Fatalf("preserved tail uid = %s, want %s", active[1].GetUid(), keep.GetUid())
	}
	if result.Value != 3 || len(result.Annotations) != 2 {
		t.Fatalf("archive result = %s, want 3 active rows and 2 annotations", first)
	}
	for i, annotation := range result.Annotations {
		if annotation.Row == nil || *annotation.Row != active[i].GetId() || annotation.UID != active[i].GetUid() {
			t.Fatalf("annotation %d = %+v, want row %d with uid %s", i, annotation, active[i].GetId(), active[i].GetUid())
		}
	}
	if states := compressingStates(t, r.st, r.session); !slices.Equal(states, []string{"a:0:1", "b:0:1", "stay:0:0", "late:0:0", "summary:1:0",
		"stay:1:0", "late:1:0"}) {
		t.Fatalf("rows after archive = %q", states)
	}
	if anchor := fencedText(t, r.st, `SELECT json_extract(model_config, '$._usage_anchor') FROM sessions WHERE id = ?`, r.session); anchor != "5" {
		t.Fatalf("usage anchor = %q, want 5", anchor)
	}
	r.answers(first, r.session, 1, workers.OpCompressionArchive, payload)
	if states := compressingStates(t, r.st, r.session); len(states) != 7 {
		t.Fatalf("replay modified rows: %q", states)
	}
	r.refused(fault.ReasonAdmissionConflict, r.session, 1, workers.OpCompressionArchive, r.archive(nil))
	if place := r.sequence(); place != 1 {
		t.Fatalf("sequence = %d, want 1", place)
	}
}

// Verify that preserved tails exceeding transcript length rewind every reached row instead of leaving older copies compacted.
func TestCompressingArchiveTailLongerThanTheTranscriptRewindsEveryRow(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	rows := []*sessionsv1.Message{compressingText(sessionsv1.Role_ROLE_USER, "a"), compressingText(sessionsv1.Role_ROLE_USER, "b"),
		compressingText(sessionsv1.Role_ROLE_USER, "c")}
	compressingStored(t, r.st, r.session, rows...)
	r.wrote(r.session, 1, workers.OpCompressionArchive, r.archive(map[string]any{"messages": []any{compressingCarried(rows[0]),
		compressingCarried(rows[1]), compressingCarried(rows[2])}, "tail_count": 5}))
	if states := compressingStates(t, r.st, r.session); !slices.Equal(states, []string{"a:0:0", "b:0:0", "c:0:0", "a:1:0", "b:1:0", "c:1:0"}) {
		t.Fatalf("rows after archive = %q", states)
	}
}

// Verify archive payload validation, lock holder enforcement, and CAS checks reject invalid requests without advancing sequence.
func TestCompressingArchiveRefusalsCommitNothing(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	c := r.st.Coordination()
	elsewhere := compressingStored(t, r.st, authoritySession(t, r.st), compressingText(sessionsv1.Role_ROLE_USER, "x"))[0]
	compressingStored(t, r.st, r.session, compressingText(sessionsv1.Role_ROLE_USER, "a"), compressingText(sessionsv1.Role_ROLE_USER, "b"))
	many := make([]any, workers.MaxBatch+1)
	for i := range many {
		many[i] = compressingMessage(sessionsv1.Role_ROLE_USER, "x")
	}
	for _, payload := range []string{
		r.archive(map[string]any{"model_config_patch": map[string]any{"model": "m"}}),
		r.archive(map[string]any{"model_config_patch": []any{}}),
		r.archive(map[string]any{"tail_count": -1}),
		r.archive(map[string]any{"tail_count": 1.5}),
		r.archive(map[string]any{"tail_count": nil}),
		r.archive(map[string]any{"lock_holder": ""}),
		r.archive(map[string]any{"watermark": -1}),
		r.archive(map[string]any{"watermark": true}),
		r.archive(map[string]any{"covered_ids": []any{0}}),
		r.archive(map[string]any{"covered_ids": []any{true}}),
		r.archive(map[string]any{"covered_ids": 5}),
		r.archive(map[string]any{"carried_messages": 5}),
		r.archive(map[string]any{"carried_messages": []any{5}}),
		r.archive(map[string]any{"unresolved_held": []any{"x"}}),
		r.archive(map[string]any{"held_for_cas": map[string]any{}}),
		r.archive(map[string]any{"messages": []any{map[string]any{"role": "ROLE_USER", "text": "x", "extra": 1}}}),
		r.archive(map[string]any{"messages": []any{map[string]any{"text": "x"}}}),
		r.archive(map[string]any{"messages": many}),
		r.archive(map[string]any{"messages": "x"}),
		r.archive(map[string]any{"messages": []any{map[string]any{"role": "ROLE_USER", "text": "x", "merged": -1}}}),
		r.archive(map[string]any{"messages": []any{map[string]any{"role": "ROLE_USER", "text": "x", "unnamed": -1}}}),
		r.archive(map[string]any{"messages": []any{map[string]any{"role": "ROLE_USER", "text": "x", "absorbedIds": []any{0}}}}),
		r.archive(map[string]any{"unresolved_held": []any{map[string]any{"role": "ROLE_USER", "text": "x", "merged": -2}}}),
		r.archive(map[string]any{"carried_messages": []any{map[string]any{"role": "ROLE_USER", "text": "x", "id": -3}}}),
		r.archive(nil, "tail_count"),
		r.archive(map[string]any{"extra": 1}),
	} {
		r.refused(fault.ReasonInvalidParams, r.session, 1, workers.OpCompressionArchive, payload)
	}
	r.refused(fault.ReasonPermissionDenied, r.session, 1, workers.OpCompressionArchive, r.archive(map[string]any{"messages": []any{
		compressingNamed(sessionsv1.Role_ROLE_USER, "x", elsewhere)}}))
	before := []string{"a:1:0", "b:1:0"}
	lockTaken(t, c, r.session, "other", authority.CompressionLockTTL, true)
	r.failed(fault.ErrCompressionInProgress, r.session, 1, workers.OpCompressionArchive, r.archive(map[string]any{"lock_holder": compressingHolder}))
	lockReleased(t, c, r.session, "other")
	lockTaken(t, c, r.session, compressingHolder, -time.Second, true)
	r.failed(fault.ErrCompressionInProgress, r.session, 1, workers.OpCompressionArchive, r.archive(map[string]any{"lock_holder": compressingHolder}))
	if states, place := compressingStates(t, r.st, r.session), r.sequence(); !slices.Equal(states, before) || place != 0 {
		t.Fatalf("refused archives left rows=%q, sequence=%d", states, place)
	}
	var result workers.ArchiveResult
	if err := result.UnmarshalJSON([]byte(r.wrote(r.session, 1, workers.OpCompressionArchive, r.archive(nil)))); err != nil || result.Value != 1 {
		t.Fatalf("lockless archive result = %+v, err=%v", result, err)
	}
	if texts, folded := compressingTexts(t, r.st, r.session, sessions.Model), readCount(t, r.st,
		`SELECT COUNT(*) FROM messages WHERE session_id = ? AND compacted = 1`, r.session); !slices.Equal(texts, []string{"summary"}) || folded != 2 {
		t.Fatalf("lockless archive left texts=%q, folded=%d", texts, folded)
	}
	held := compressingStored(t, r.st, r.session, compressingText(sessionsv1.Role_ROLE_USER, "c"))[0]
	fencedExec(t, r.st, `UPDATE messages SET content = 'c2' WHERE id = ?`, held)
	r.failed(fault.ErrHeldRowRewritten, r.session, 2, workers.OpCompressionArchive, r.archive(map[string]any{"held_for_cas": []any{
		compressingNamed(sessionsv1.Role_ROLE_USER, "c", held)}}))
	if texts := compressingTexts(t, r.st, r.session, sessions.Model); !slices.Equal(texts, []string{"summary", "c2"}) || r.sequence() != 1 {
		t.Fatalf("refused archive left texts=%q, sequence=%d", texts, r.sequence())
	}
	r.wrote(r.session, 2, workers.OpCompressionArchive, r.archive(map[string]any{"held_for_cas": []any{
		compressingNamed(sessionsv1.Role_ROLE_USER, "c2", held)}}))
	r.wrote(r.session, 3, workers.OpCompressionAppend, r.appendPayload(map[string]any{"messages": []any{
		compressingMessage(sessionsv1.Role_ROLE_USER, "after")}}))
	if texts := compressingTexts(t, r.st, r.session, sessions.Model); !slices.Equal(texts, []string{"summary", "after"}) {
		t.Fatalf("transcript after archives = %q", texts)
	}
}

// Verify compression.publish creates a continuation, inherits parent metadata/goal/tools/turn lease, moves execution and started
// admissions, and replays on the parent.
func TestCompressingPublishMovesTheConversationAndTheExecution(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	ctx := t.Context()
	c := r.st.Coordination()
	fencedExec(t, r.st, `UPDATE sessions SET cwd = '/work', tool_names = '["read_file"]', model_config = ? WHERE id = ?`,
		`{"_goal":{"goal":"ship it","status":"active"}}`, r.session)
	mark := compressingStored(t, r.st, r.session, compressingText(sessionsv1.Role_ROLE_USER, "a"))[0]
	compressingStored(t, r.st, r.session, compressingText(sessionsv1.Role_ROLE_USER, "late"))
	ledgerInsert(t, r.st, "compressing-input", r.session, `["`+r.session+`"]`, "started", "", int64(r.epoch), 0)
	ledgerInsert(t, r.st, "compressing-queued", r.session, `["`+r.session+`"]`, "queued", "", nil, nil)
	lockTaken(t, c, r.session, compressingHolder, authority.CompressionLockTTL, true)
	child := "compressing-child"
	payload := r.publication(child, map[string]any{"model": "model-b", "system_prompt": "PREFIX", "cwd": "/work", "profile_name": "default",
		"watermark": mark})
	first := r.wrote(r.session, 1, workers.OpCompressionPublish, payload)
	var result workers.PublishResult
	if err := result.UnmarshalJSON([]byte(first)); err != nil {
		t.Fatal(err)
	}
	rows, err := r.st.Messages(ctx, child, sessions.Model)
	if err != nil || len(rows) != 2 {
		t.Fatalf("continuation rows = %v, err=%v, want 2", rows, err)
	}
	compressingRead(t, "continuation", rows, []string{"summary", "late"}, []int64{rows[0].GetId(), rows[1].GetId()})
	if result.Parent != r.session || result.Session != child || len(result.Annotations) != 1 || result.Annotations[0].Row == nil ||
		*result.Annotations[0].Row != rows[0].GetId() {
		t.Fatalf("publication result = %s", first)
	}
	if parent := fencedText(t, r.st, `SELECT end_reason || ':' || owner FROM sessions WHERE id = ?`, r.session); parent != sessions.EndCompression+":" {
		t.Fatalf("parent state = %q, want closed by compression with empty owner", parent)
	}
	if got := fencedText(t, r.st, `SELECT parent_session_id || ':' || relation || ':' || cwd || ':' || surface || ':' || runtime_generation || ':' ||
		model || ':' || tool_names FROM sessions WHERE id = ?`, child); got != r.session+":continuation:/work:app:0:model-b:"+`["read_file"]` {
		t.Fatalf("continuation columns = %q", got)
	}
	if prompt := fencedText(t, r.st, `SELECT p.prompt FROM sessions s JOIN system_prompts p ON p.hash = s.system_prompt_hash WHERE s.id = ?`,
		child); prompt != "PREFIX" {
		t.Fatalf("continuation system prompt = %q", prompt)
	}
	goal := `SELECT COALESCE(json_extract(model_config, '$._goal.goal'), '') FROM sessions WHERE id = ?`
	if moved, left := fencedText(t, r.st, goal, child), fencedText(t, r.st, goal, r.session); moved != "ship it" || left != "" {
		t.Fatalf("goal on child=%q, parent=%q", moved, left)
	}
	if on := fencedText(t, r.st, `SELECT session_id FROM worker_executions WHERE execution_id = ?`, streamExecution); on != child {
		t.Fatalf("execution session = %s, want %s", on, child)
	}
	lineage := `SELECT lineage_json FROM admissions WHERE admission_id = ?`
	if started, queued := fencedText(t, r.st, lineage, "compressing-input"), fencedText(t, r.st, lineage, "compressing-queued"); started !=
		`["`+r.session+`","`+child+`"]` || queued != `["`+r.session+`"]` {
		t.Fatalf("admission lineages started=%s, queued=%s", started, queued)
	}
	leaseTaken(t, c, r.session, "turn-a", authority.TurnLeaseTTL, true)
	leaseTaken(t, c, child, "turn-b", authority.TurnLeaseTTL, false)
	r.answers(`{"value":null}`, child, 2, workers.OpLockHolder, `{}`)
	r.refused(fault.ReasonPermissionDenied, r.session, 3, workers.OpLockHolder, `{}`)
	if origin, err := (executions{r.st}).ClaimOrigin(ctx, streamExecution, child); err != nil || origin != r.session {
		t.Fatalf("ClaimOrigin() = %q, %v, want %s", origin, err, r.session)
	}
	r.answers(first, r.session, 1, workers.OpCompressionPublish, payload)
	if again := compressingTexts(t, r.st, child, sessions.All); !slices.Equal(again, []string{"summary", "late"}) {
		t.Fatalf("replay wrote %q", again)
	}
	r.refused(fault.ReasonAdmissionConflict, child, 1, workers.OpCompressionPublish, payload)
	if _, err := r.st.Ledger().Settle(ctx, authority.Fence{Epoch: r.epoch}, "compressing-input", authority.OutcomeCompleted, nil, nil,
		nil); err != nil {
		t.Fatalf("Settle() = %v", err)
	}
	r.refused(fault.ReasonStaleGeneration, child, 3, workers.OpLockHolder, `{}`)
}

// Verify publication refusals (mismatched parent facets, retired child ID, lost lock, closed parent, empty messages, invalid fields)
// commit nothing.
func TestCompressingPublishRefusalsCommitNothing(t *testing.T) {
	t.Parallel()
	child := "compressing-child"
	refusedFor := func(reason string) func(*testing.T, error) {
		return func(t *testing.T, err error) {
			t.Helper()
			if refusal, ok := fault.Refused(err); !ok || refusal.Reason != reason {
				t.Fatalf("publication error = %v, want %s refusal", err, reason)
			}
		}
	}
	kindOf := func(kind error) func(*testing.T, error) {
		return func(t *testing.T, err error) {
			t.Helper()
			if !errors.Is(err, kind) {
				t.Fatalf("publication error = %v, want %v", err, kind)
			}
		}
	}
	denied, invalid := refusedFor(fault.ReasonPermissionDenied), refusedFor(fault.ReasonInvalidParams)
	for _, c := range []struct {
		name  string
		setup func(r *compressingRig) string
		check func(*testing.T, error)
	}{
		{"source", func(r *compressingRig) string { return r.publication(child, map[string]any{"source": "elsewhere"}) }, denied},
		{"cwd", func(r *compressingRig) string { return r.publication(child, map[string]any{"cwd": "/elsewhere"}) }, denied},
		{"profile", func(r *compressingRig) string { return r.publication(child, map[string]any{"profile_name": "another"}) }, denied},
		{"marker", func(r *compressingRig) string {
			return r.publication(child, map[string]any{"model_config": map[string]any{"_delegate_from": "x"}})
		}, denied},
		{"taken", func(r *compressingRig) string { return r.publication(r.session, nil) }, denied},
		{"foreign", func(r *compressingRig) string { return r.publication(authoritySession(r.t, r.st), nil) }, denied},
		{"row", func(r *compressingRig) string {
			elsewhere := compressingStored(r.t, r.st, authoritySession(r.t, r.st), compressingText(sessionsv1.Role_ROLE_USER, "x"))[0]
			return r.publication(child, map[string]any{"messages": []any{compressingNamed(sessionsv1.Role_ROLE_USER, "x", elsewhere)}})
		}, denied},
		{"retired", func(r *compressingRig) string {
			fencedExec(r.t, r.st, `INSERT INTO retired_sessions (session_id, retired_at) VALUES (?, 1)`, child)
			return r.publication(child, nil)
		}, func(t *testing.T, err error) {
			t.Helper()
			var retired *fault.Retired
			if refusal, ok := fault.Refused(err); !errors.As(err, &retired) || retired.Session != child || !ok ||
				refusal.Reason != fault.ReasonSessionDeleted {
				t.Fatalf("retired child publication = %v, want Retired deletion fence", err)
			}
		}},
		{"lease", func(r *compressingRig) string {
			lockReleased(r.t, r.st.Coordination(), r.session, compressingHolder)
			lockTaken(r.t, r.st.Coordination(), r.session, "other", authority.CompressionLockTTL, true)
			return r.publication(child, nil)
		}, func(t *testing.T, err error) {
			t.Helper()
			if !errors.Is(err, fault.ErrCompressionBusy) || errors.Is(err, fault.ErrCompressionInProgress) {
				t.Fatalf("lost-lease publication = %v, want ErrCompressionBusy (not ErrCompressionInProgress)", err)
			}
		}},
		{"ended", func(r *compressingRig) string {
			fencedExec(r.t, r.st, `UPDATE sessions SET ended_at = 2, end_reason = ? WHERE id = ?`, sessions.EndNewSession, r.session)
			return r.publication(child, nil)
		}, kindOf(fault.ErrCompressionPublishRefused)},
		{"empty", func(r *compressingRig) string { return r.publication(child, map[string]any{"messages": []any{}}) },
			kindOf(fault.ErrCompressionPublishRefused)},
		{"lease flag", func(r *compressingRig) string {
			return r.publication(child, map[string]any{"require_compression_lease": false})
		}, invalid},
		{"refresh flag", func(r *compressingRig) string {
			return r.publication(child, map[string]any{"require_lease_refresh": "yes"})
		}, invalid},
		{"ttl", func(r *compressingRig) string { return r.publication(child, map[string]any{"lease_ttl_seconds": 0.05}) }, invalid},
		{"holder", func(r *compressingRig) string {
			return r.publication(child, map[string]any{"compression_lock_holder": nil})
		}, invalid},
		{"watermark", func(r *compressingRig) string { return r.publication(child, map[string]any{"watermark": -1}) }, invalid},
		{"ceiling", func(r *compressingRig) string { return r.publication(child, map[string]any{"watermark_ceiling": 1.5}) }, invalid},
		{"model", func(r *compressingRig) string { return r.publication(child, map[string]any{"model": 5}) }, invalid},
		{"prompt", func(r *compressingRig) string { return r.publication(child, map[string]any{"system_prompt": 5}) }, invalid},
		{"settings", func(r *compressingRig) string { return r.publication(child, map[string]any{"model_config": []any{}}) }, invalid},
		{"child id", func(r *compressingRig) string { return r.publication("", nil) }, invalid},
		{"keys", func(r *compressingRig) string { return r.publication(child, nil, "watermark_ceiling") }, invalid},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newCompressingRig(t)
			fencedExec(t, r.st, `UPDATE sessions SET model_config = ? WHERE id = ?`, `{"_goal":{"goal":"ship it","status":"active"}}`, r.session)
			compressingStored(t, r.st, r.session, compressingText(sessionsv1.Role_ROLE_USER, "a"))
			lockTaken(t, r.st.Coordination(), r.session, compressingHolder, authority.CompressionLockTTL, true)
			payload := c.setup(r)
			_, err := r.write(r.session, 1, workers.OpCompressionPublish, payload)
			c.check(t, err)
			if n := readCount(t, r.st, `SELECT COUNT(*) FROM sessions WHERE parent_session_id = ? AND relation = ?`, r.session,
				sessions.RelationContinuation); n != 0 {
				t.Fatalf("refused publication created %d continuations", n)
			}
			if reason := fencedText(t, r.st, `SELECT COALESCE(end_reason, '') FROM sessions WHERE id = ?`, r.session); reason == sessions.EndCompression {
				t.Fatal("refused publication closed parent")
			}
			if goal := fencedText(t, r.st, `SELECT COALESCE(json_extract(model_config, '$._goal.goal'), '') FROM sessions WHERE id = ?`,
				r.session); goal != "ship it" {
				t.Fatalf("refused publication left parent goal=%q", goal)
			}
			if on := fencedText(t, r.st, `SELECT session_id FROM worker_executions WHERE execution_id = ?`, streamExecution); on != r.session ||
				r.sequence() != 0 {
				t.Fatalf("refused publication left execution on %s at sequence %d", on, r.sequence())
			}
			if holder := r.wrote(r.session, 1, workers.OpLockHolder, `{}`); holder != `{"value":"`+compressingHolder+`"}` &&
				holder != `{"value":"other"}` {
				t.Fatalf("parent lock holder after refusal = %s", holder)
			}
		})
	}
}

// Verify published continuations preserve parent lineage markers alongside new model_config settings.
func TestCompressingPublishKeepsTheParentsLineageMarkers(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	c := r.st.Coordination()
	fencedExec(t, r.st, `UPDATE sessions SET model_config = '{"_branched_from":"origin-x","onboarding":1}' WHERE id = ?`, r.session)
	lockTaken(t, c, r.session, compressingHolder, authority.CompressionLockTTL, true)
	child, grandchild := "compressing-child", "compressing-grandchild"
	r.wrote(r.session, 1, workers.OpCompressionPublish, r.publication(child, map[string]any{"model_config": map[string]any{
		"_branched_from": "origin-x", "k": "v"}}))
	lockTaken(t, c, child, compressingHolder, authority.CompressionLockTTL, true)
	r.wrote(child, 2, workers.OpCompressionPublish, r.publication(grandchild, map[string]any{"model_config": map[string]any{"k": "w"}}))
	settings := `SELECT json_extract(model_config, '$._branched_from') || ':' || json_extract(model_config, '$.k') || ':' ||
		json_extract(model_config, '$.onboarding') FROM sessions WHERE id = ?`
	if got := fencedText(t, r.st, settings, child); got != "origin-x:v:1" {
		t.Fatalf("child model_config = %q", got)
	}
	if got := fencedText(t, r.st, settings, grandchild); got != "origin-x:w:1" {
		t.Fatalf("grandchild model_config = %q", got)
	}
}

// Verify compression.append enforces turn leases with TTL renewal, ignores foreign summary locks, adopts or repairs named rows, and validates
// payloads.
func TestCompressingAppendWritesUnderTheTurnLease(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	c := r.st.Coordination()
	elsewhere := compressingStored(t, r.st, authoritySession(t, r.st), compressingText(sessionsv1.Role_ROLE_USER, "x"))[0]
	leaseTaken(t, c, r.session, "turn", authority.TurnLeaseTTL, true)
	message := func(text string) []any { return []any{compressingMessage(sessionsv1.Role_ROLE_ASSISTANT, text)} }
	payload := r.appendPayload(map[string]any{"compression_lock_holder": compressingHolder, "turn_lease_holder": "turn",
		"turn_lease_ttl_seconds": 30})
	first := r.wrote(r.session, 1, workers.OpCompressionAppend, payload)
	var result workers.AppendResult
	if err := json.Unmarshal([]byte(first), &result); err != nil {
		t.Fatal(err)
	}
	active, err := r.st.Messages(t.Context(), r.session, sessions.Model)
	if err != nil || len(active) != 1 {
		t.Fatalf("append rows = %v, err=%v, want 1", active, err)
	}
	handoff := active[0].GetId()
	if result.Count != 1 || len(result.Annotations) != 1 || result.Annotations[0].Row == nil || *result.Annotations[0].Row != handoff {
		t.Fatalf("append result = %s", first)
	}
	r.failed(fault.ErrTurnLeaseLost, r.session, 2, workers.OpCompressionAppend, r.appendPayload(map[string]any{"messages": message("late"),
		"turn_lease_holder": "someone-else"}))
	if texts, place := compressingTexts(t, r.st, r.session, sessions.Model), r.sequence(); !slices.Equal(texts, []string{"handoff"}) || place != 1 {
		t.Fatalf("refused append left texts=%q, sequence=%d", texts, place)
	}
	r.answers(first, r.session, 1, workers.OpCompressionAppend, payload)
	fencedExec(t, r.st, `UPDATE session_turn_leases SET expires_at = 0`)
	r.wrote(r.session, 2, workers.OpCompressionAppend, r.appendPayload(map[string]any{"messages": message("renewed"), "turn_lease_holder": "turn",
		"turn_lease_ttl_seconds": 30}))
	var expires float64
	compressingScan(t, r.st, `SELECT expires_at FROM session_turn_leases WHERE holder = 'turn'`, nil, &expires)
	if floor := float64(time.Now().Unix()) + 20; expires < floor {
		t.Fatalf("renewed turn lease expires_at = %v, want >= %v", expires, floor)
	}
	fencedExec(t, r.st, `DELETE FROM session_turn_leases`)
	r.failed(fault.ErrTurnLeaseLost, r.session, 3, workers.OpCompressionAppend, r.appendPayload(map[string]any{"messages": message("lost"),
		"turn_lease_holder": "turn"}))
	r.wrote(r.session, 3, workers.OpCompressionAppend, r.appendPayload(map[string]any{"messages": message("free")}))
	lockTaken(t, c, r.session, "other", authority.CompressionLockTTL, true)
	r.wrote(r.session, 4, workers.OpCompressionAppend, r.appendPayload(map[string]any{"messages": message("locked"),
		"compression_lock_holder": compressingHolder}))
	adopted := r.wrote(r.session, 5, workers.OpCompressionAppend, r.appendPayload(map[string]any{"messages": []any{
		compressingNamed(sessionsv1.Role_ROLE_ASSISTANT, "handoff", handoff)}}))
	var named workers.AppendResult
	if err := json.Unmarshal([]byte(adopted), &named); err != nil || named.Count != 0 || len(named.Annotations) != 1 ||
		named.Annotations[0].Row == nil || *named.Annotations[0].Row != handoff {
		t.Fatalf("append of stored row = %s, err=%v", adopted, err)
	}
	if want := `{"_content_only":true,"text":"handoff"}`; string(named.Annotations[0].Canonical) != want {
		t.Fatalf("append of stored row canonical = %s, want %s", named.Annotations[0].Canonical, want)
	}
	if texts := compressingTexts(t, r.st, r.session, sessions.Model); !slices.Equal(texts, []string{"handoff", "renewed", "free", "locked"}) {
		t.Fatalf("transcript = %q", texts)
	}
	for _, over := range []map[string]any{
		{"compression_lock_holder": ""},
		{"turn_lease_holder": strings.Repeat("x", authority.IdentityMax+1)},
		{"turn_lease_holder": 5},
		{"turn_lease_ttl_seconds": 0.05},
		{"turn_lease_ttl_seconds": 3601},
		{"turn_lease_ttl_seconds": true},
		{"turn_lease_ttl_seconds": nil},
		{"messages": []any{map[string]any{"role": "ROLE_USER", "text": "x", "unknown": 1}}},
		{"messages": []any{map[string]any{"role": "ROLE_UNSPECIFIED", "text": "x"}}},
		{"extra": 1},
	} {
		r.refused(fault.ReasonInvalidParams, r.session, 6, workers.OpCompressionAppend, r.appendPayload(over))
	}
	r.refused(fault.ReasonInvalidParams, r.session, 6, workers.OpCompressionAppend, r.appendPayload(nil, "turn_lease_ttl_seconds"))
	r.refused(fault.ReasonInvalidParams, r.session, 6, workers.OpCompressionAppend,
		`{"messages":[],"compression_lock_holder":null,"turn_lease_holder":null,"turn_lease_ttl_seconds":NaN}`)
	r.refused(fault.ReasonPermissionDenied, r.session, 6, workers.OpCompressionAppend, r.appendPayload(map[string]any{"messages": []any{
		compressingNamed(sessionsv1.Role_ROLE_USER, "x", elsewhere)}}))
	if place := r.sequence(); place != 5 {
		t.Fatalf("sequence = %d, want 5", place)
	}
}

// Verify compression.append rejects compression-closed sessions with CompressionClosed (naming tip) without reopening, while allowing
// non-compression ends without activity stamps.
func TestCompressingAppendToASessionASummaryClosed(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	c := r.st.Coordination()
	closedAt := func(sequence int64, tip string) {
		t.Helper()
		err := r.failed(fault.ErrCompressionClosed, r.session, sequence, workers.OpCompressionAppend, r.appendPayload(nil))
		var closed *fault.CompressionClosed
		if !errors.As(err, &closed) || closed.Session != r.session || closed.Tip != tip {
			t.Fatalf("append to closed session = %v, want tip %s", err, tip)
		}
	}
	ended := `SELECT COALESCE(end_reason, '') || ':' || (ended_at IS NOT NULL) || ':' || message_count || ':' || COALESCE(last_activity_at, 0)
		FROM sessions WHERE id = ?`
	activity := fencedText(t, r.st, `SELECT COALESCE(last_activity_at, 0) FROM sessions WHERE id = ?`, r.session)
	child := r.continued(r.session, "compressing-child")
	closedAt(1, child)
	fencedExec(t, r.st, `UPDATE sessions SET relation = ? WHERE id = ?`, sessions.RelationBranch, child)
	lockTaken(t, c, r.session, "compressor", authority.CompressionLockTTL, true)
	closedAt(1, r.session)
	fencedExec(t, r.st, `UPDATE compression_locks SET expires_at = 0 WHERE session_id = ?`, r.session)
	closedAt(1, r.session)
	if holder := r.lock(r.session); holder != "compressor" {
		t.Fatalf("refused append removed expired lock, leaving %q", holder)
	}
	lockReleased(t, c, r.session, "compressor")
	closedAt(1, r.session)
	if state := fencedText(t, r.st, ended, r.session); state != sessions.EndCompression+":1:0:"+activity {
		t.Fatalf("refused appends left session state=%s", state)
	}
	if texts := compressingTexts(t, r.st, r.session, sessions.All); len(texts) != 0 || r.sequence() != 0 {
		t.Fatalf("refused appends wrote %q, sequence=%d", texts, r.sequence())
	}
	fencedExec(t, r.st, `UPDATE sessions SET end_reason = ? WHERE id = ?`, sessions.EndNewSession, r.session)
	r.wrote(r.session, 1, workers.OpCompressionAppend, r.appendPayload(map[string]any{"messages": []any{
		compressingMessage(sessionsv1.Role_ROLE_USER, "after")}}))
	if state := fencedText(t, r.st, ended, r.session); state != sessions.EndNewSession+":1:1:"+activity {
		t.Fatalf("append to new-session end left state=%s, want EndNewSession with 1 message and unchanged activity", state)
	}
	if texts := compressingTexts(t, r.st, r.session, sessions.Model); !slices.Equal(texts, []string{"after"}) {
		t.Fatalf("transcript = %q", texts)
	}
}

// compressingProducer sends typed worker package requests through r.st.receipt sequentially without advancing sequence on refusal.
type compressingProducer struct {
	r        *compressingRig
	session  string
	sequence int64
}

func (p *compressingProducer) Persist(ctx context.Context, operation string, payload json.RawMessage) (json.RawMessage, error) {
	answer, err := p.r.st.receipt(ctx, p.r.at(p.session, p.sequence+1), operation, payload, p.r.st.compressionOps())
	if err == nil {
		p.sequence++
	}
	return answer, err
}

// Verify that every typed helper in package workers integrates with its compressionOps handler.
func TestCompressingTypedVerbsRunOnTheHandlers(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	ctx := t.Context()
	p := &compressingProducer{r: r, session: r.session}
	holder := compressingHolder
	if won, err := workers.AcquireCompressionLock(ctx, p, workers.Lease{Holder: holder}); err != nil || !won {
		t.Fatalf("AcquireCompressionLock() = %v, %v", won, err)
	}
	if got, err := workers.CompressionLockHolder(ctx, p); err != nil || got != holder {
		t.Fatalf("CompressionLockHolder() = %q, %v", got, err)
	}
	if renewed, err := workers.RenewCompressionLock(ctx, p, workers.Lease{Holder: holder, TTL: 60}); err != nil || !renewed {
		t.Fatalf("RenewCompressionLock() = %v, %v", renewed, err)
	}
	failure := "boom"
	if err := workers.RecordCooldown(ctx, p, workers.Cooldown{Until: 2e9, Error: &failure}); err != nil {
		t.Fatal(err)
	}
	if err := workers.RestoreCooldown(ctx, p, workers.Snapshot{}); !errors.Is(err, fault.ErrCooldownRestoreRefused) {
		t.Fatalf("RestoreCooldown(empty) = %v, want ErrCooldownRestoreRefused", err)
	}
	if err := workers.ClearCooldown(ctx, p); err != nil {
		t.Fatal(err)
	}
	deadline := 2e9
	for _, err := range []error{workers.SetFallbackStreak(ctx, p, 2), workers.SetIneffectiveCount(ctx, p, 1),
		workers.SetRecoveryDeadline(ctx, p, &deadline), workers.SetRecoveryDeadline(ctx, p, nil)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	var fallback, ineffective int64
	var recovery, until sql.NullFloat64
	compressingScan(t, r.st, `SELECT compression_fallback_streak, compression_ineffective_count, compression_recovery_deadline,
		compression_failure_cooldown_until FROM sessions WHERE id = ?`, []any{r.session}, &fallback, &ineffective, &recovery, &until)
	if fallback != 2 || ineffective != 1 || recovery.Valid || until.Valid {
		t.Fatalf("counters=%d,%d recovery=%v cooldown=%v", fallback, ineffective, recovery, until)
	}
	hello := compressingStored(t, r.st, r.session, compressingText(sessionsv1.Role_ROLE_USER, "hello"))[0]
	if watermark, err := workers.CompressionWatermark(ctx, p); err != nil || watermark != hello {
		t.Fatalf("CompressionWatermark() = %d, %v, want %d", watermark, err, hello)
	}
	if reopened, err := workers.ReopenOrphanedCompression(ctx, p); err != nil || reopened {
		t.Fatalf("ReopenOrphanedCompression() = %v, %v", reopened, err)
	}
	if generation, crossed, err := workers.CompressionBoundary(ctx, p, workers.Peer{Source: "app"}); err != nil || crossed || generation != 0 {
		t.Fatalf("CompressionBoundary() = %d, %v, %v", generation, crossed, err)
	}
	if read, err := workers.CompressionContext(ctx, p, r.session); err != nil || read.Session.GetId() != r.session {
		t.Fatalf("CompressionContext() = %+v, %v", read, err)
	}
	if view, err := workers.CompressionLineage(ctx, p, r.session); err != nil || view.Tip != r.session ||
		!slices.Equal(view.Readable, []string{r.session, r.session}) {
		t.Fatalf("CompressionLineage() = %+v, %v", view, err)
	}
	if messages, err := workers.CompressionHistory(ctx, p, workers.HistoryRead{Target: r.session, RowIDs: true}); err != nil ||
		len(messages) != 1 || messages[0].GetId() != hello {
		t.Fatalf("CompressionHistory() = %v, %v", messages, err)
	}
	appended, err := workers.AppendCompressionTranscript(ctx, p, workers.CompressionAppend{Messages: []*sessionsv1.Message{
		compressingText(sessionsv1.Role_ROLE_USER, "more")}, TTL: workers.LeaseTTL})
	if err != nil || appended.Count != 1 {
		t.Fatalf("AppendCompressionTranscript() = %+v, %v", appended, err)
	}
	archived, err := workers.CompactTranscript(ctx, p, workers.Compaction{Messages: []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "summary", Summary: true}}, Holder: &holder})
	if err != nil || archived.Value != 1 || len(archived.Annotations) != 1 {
		t.Fatalf("CompactTranscript() = %+v, %v", archived, err)
	}
	publication := workers.NewPublication("compressing-child", "app", []*sessionsv1.Message{compressingText(sessionsv1.Role_ROLE_ASSISTANT, "next")})
	publication.Holder, publication.Refresh = &holder, true
	published, err := workers.PublishCompressionChild(ctx, p, publication)
	if err != nil || published.Parent != r.session || published.Session != "compressing-child" {
		t.Fatalf("PublishCompressionChild() = %+v, %v", published, err)
	}
	p.session = published.Session
	if err := workers.CleanupTurnLease(ctx, p, r.session, "nobody"); err != nil {
		t.Fatal(err)
	}
	if err := workers.CleanupCompressionLock(ctx, p, r.session, holder); err != nil {
		t.Fatal(err)
	}
	if lock, place := r.lock(r.session), r.sequence(); lock != "" || place != 20 || p.sequence != 20 {
		t.Fatalf("verbs left lock=%q, sequence=%d, want empty and 20", lock, place)
	}
}

// Verify compressionNumber, compressionCount, compressionLease, compressionWatermark, compressionText, optionalText, sameNumber, and
// compressionKeys.
func TestCompressingValueRules(t *testing.T) {
	t.Parallel()
	huge := new(big.Int).Lsh(big.NewInt(1), 70)
	for _, c := range []struct {
		value  any
		finite bool
	}{
		{int64(5), true}, {2.5, true}, {math.NaN(), false}, {math.Inf(1), false}, {math.Inf(-1), false}, {true, false}, {"1", false},
		{huge, false}, {nil, false},
	} {
		if _, ok := compressionNumber(c.value); ok != c.finite {
			t.Errorf("compressionNumber(%v) = %v, want %v", c.value, ok, c.finite)
		}
	}
	for _, c := range []struct {
		value any
		count bool
	}{
		{int64(0), true}, {int64(7), true}, {int64(-1), false}, {1.0, false}, {true, false}, {nil, false}, {huge, false},
	} {
		if _, ok := compressionCount(c.value); ok != c.count {
			t.Errorf("compressionCount(%v) = %v, want %v", c.value, ok, c.count)
		}
	}
	for _, c := range []struct {
		value any
		ok    bool
	}{
		{0.1, true}, {3600.0, true}, {int64(3600), true}, {int64(1), true}, {0.05, false}, {3600.5, false}, {int64(0), false},
		{math.NaN(), false}, {math.Inf(1), false}, {true, false}, {nil, false}, {"300", false},
	} {
		if _, err := compressionLease("ttl_seconds", c.value); (err == nil) != c.ok {
			t.Errorf("compressionLease(%v) = %v, want ok %v", c.value, err, c.ok)
		}
	}
	if mark, err := compressionWatermark("watermark", nil); mark != nil || err != nil {
		t.Errorf("compressionWatermark(nil) = %v, %v", mark, err)
	}
	if mark, err := compressionWatermark("watermark", int64(0)); err != nil || mark == nil || *mark != 0 {
		t.Errorf("compressionWatermark(0) = %v, %v", mark, err)
	}
	for _, bad := range []any{int64(-1), 1.5, true, "1"} {
		_, err := compressionWatermark("watermark", bad)
		refusedWith(t, err, fault.ReasonInvalidParams, "watermark "+strconv.Quote(jsonx.Text(bad)))
	}
	if text, err := compressionText("holder", "h"); err != nil || text != "h" {
		t.Errorf("compressionText(h) = %q, %v", text, err)
	}
	for _, bad := range []any{"", strings.Repeat("x", authority.IdentityMax+1), 5, nil} {
		_, err := compressionText("holder", bad)
		refusedWith(t, err, fault.ReasonInvalidParams, "identity text "+strconv.Quote(jsonx.Text(bad)))
	}
	if text, err := optionalText("error", nil); text != nil || err != nil {
		t.Errorf("optionalText(nil) = %v, %v", text, err)
	}
	if text, err := optionalText("error", "e"); err != nil || text == nil || *text != "e" {
		t.Errorf("optionalText(e) = %v, %v", text, err)
	}
	_, err := optionalText("error", 5)
	refusedWith(t, err, fault.ReasonInvalidParams, "non-string error")
	for _, c := range []struct {
		sent   any
		stored float64
		same   bool
	}{
		{int64(5), 5, true}, {2.5, 2.5, true}, {int64(9007199254740993), 9007199254740992, false}, {2.5, 2.25, false}, {true, 1, false},
	} {
		if got := sameNumber(c.sent, c.stored); got != c.same {
			t.Errorf("sameNumber(%v, %v) = %v, want %v", c.sent, c.stored, got, c.same)
		}
	}
	payload := jsonx.NewObject("holder", "h", "extra", 1)
	if refusal, ok := fault.Refused(compressionKeys(payload, []string{"holder"}, "ttl_seconds")); !ok ||
		refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "extra" {
		t.Errorf("unknown payload key refused as %+v", refusal)
	}
	if refusal, ok := fault.Refused(compressionKeys(jsonx.NewObject("ttl_seconds", 1), []string{"holder"}, "ttl_seconds")); !ok ||
		refusal.Field != "holder" {
		t.Errorf("missing required key refused as %+v", refusal)
	}
	if err := compressionKeys(jsonx.NewObject("holder", "h"), []string{"holder"}, "ttl_seconds"); err != nil {
		t.Errorf("payload omitting optional key failed: %v", err)
	}
}

// Verify compression.context preserves exact float64 cooldown deadlines, Created timestamps, and cleared cooldowns.
func TestCompressingContextCarriesTheSummaryStateExactly(t *testing.T) {
	t.Parallel()
	for _, until := range []float64{1790639758.6100938, 1790639758.6100934} {
		t.Run(strconv.FormatFloat(until, 'f', -1, 64), func(t *testing.T) {
			r := newCompressingRig(t)
			contextAt := func(sequence int64) workers.SessionContext {
				t.Helper()
				var read workers.SessionContext
				if err := read.UnmarshalJSON([]byte(r.wrote(r.session, sequence, workers.OpCompressionContext, compressingTargetRead(r.session)))); err != nil {
					t.Fatal(err)
				}
				return read
			}
			r.answers(`{"value":null}`, r.session, 1, workers.OpCooldownRecord,
				`{"cooldown_until":`+strconv.FormatFloat(until, 'g', -1, 64)+`,"error":"precise"}`)
			read := contextAt(2)
			if state := read.Compression; state.CooldownUntil == nil || *state.CooldownUntil != until || state.CooldownError == nil ||
				*state.CooldownError != "precise" {
				t.Fatalf("context cooldown = %+v, want %v and diagnostic", state, until)
			}
			stored, err := r.st.Get(t.Context(), r.session)
			if err != nil {
				t.Fatal(err)
			}
			if !read.Session.GetCreated().AsTime().Equal(stored.GetCreated().AsTime()) {
				t.Fatalf("context created=%v, store=%v", read.Session.GetCreated().AsTime(), stored.GetCreated().AsTime())
			}
			r.answers(`{"value":null}`, r.session, 3, workers.OpCooldownClear, `{}`)
			if state := contextAt(4).Compression; state.CooldownUntil != nil || state.CooldownError != nil {
				t.Fatalf("context cooldown after clear = %+v", state)
			}
		})
	}
}

// Verify compression.cleanup from a continuation releases only the matching holder's summary lock on the parent.
func TestCompressingCleanupReleasesOnlyItsHolderAfterAMove(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	c := r.st.Coordination()
	lockTaken(t, c, r.session, compressingHolder, authority.CompressionLockTTL, true)
	child := "compressing-child"
	r.wrote(r.session, 1, workers.OpCompressionPublish, r.publication(child, nil))
	lockHolderIs(t, c, r.session, compressingHolder)
	r.answers(`{"value":null}`, child, 2, workers.OpCompressionCleanup, compressingTarget(r.session, "wrong"))
	lockHolderIs(t, c, r.session, compressingHolder)
	r.answers(`{"value":null}`, child, 3, workers.OpCompressionCleanup, compressingTarget(r.session, compressingHolder))
	lockHolderIs(t, c, r.session, "")
}

// Verify publications from forks, branches, or subagents create continuations inheriting parent turn leases and lineage.
func TestCompressingPublishFromAForkContinuesIt(t *testing.T) {
	t.Parallel()
	for _, relation := range []string{sessions.RelationBranch, sessions.RelationSubagent, sessions.RelationFork} {
		t.Run(relation, func(t *testing.T) {
			r := newCompressingRig(t)
			c := r.st.Coordination()
			root := authoritySession(t, r.st)
			fencedExec(t, r.st, `UPDATE sessions SET parent_session_id = ?, relation = ? WHERE id = ?`, root, relation, r.session)
			lockTaken(t, c, r.session, compressingHolder, authority.CompressionLockTTL, true)
			child := "compressing-child"
			r.wrote(r.session, 1, workers.OpCompressionPublish, r.publication(child, nil))
			row := `SELECT parent_session_id || ':' || relation FROM sessions WHERE id = ?`
			if got := fencedText(t, r.st, row, child); got != r.session+":"+sessions.RelationContinuation {
				t.Fatalf("continuation = %q, want %s:%s", got, r.session, sessions.RelationContinuation)
			}
			if got := fencedText(t, r.st, row, r.session); got != root+":"+relation {
				t.Fatalf("parent = %q, want %s:%s", got, root, relation)
			}
			if lineage, err := r.st.Lineage(t.Context(), child); err != nil || !slices.Equal(lineage, []string{r.session, child}) {
				t.Fatalf("Lineage() = %v, err=%v, want parent and child", lineage, err)
			}
			leaseTaken(t, c, r.session, "parent", authority.TurnLeaseTTL, true)
			leaseTaken(t, c, child, "child", authority.TurnLeaseTTL, false)
		})
	}
}

// Verify local conversation publication moves binding receipts and gateway routes atomically, refusing when the route no longer targets
// the parent.
func TestCompressingPublishMovesALocalConversation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	epoch := begunEpoch(t, st, "compressing")
	binding := localBinding("req-compressing")
	reservedLocal(t, st, epoch, binding)
	if err := st.Own(ctx, binding.Session); err != nil {
		t.Fatal(err)
	}
	if _, err := (executions{st}).Register(ctx, epoch, streamExecution, binding.Session, 0, workers.KindCompute, streamSecret,
		false); err != nil {
		t.Fatalf("Register() = %v", err)
	}
	r := &compressingRig{t: t, dir: dir, st: st, epoch: epoch, session: binding.Session}
	lockTaken(t, st.Coordination(), r.session, compressingHolder, authority.CompressionLockTTL, true)
	child := "compressing-child"
	payload := r.publication(child, map[string]any{"source": nil})
	route := `SELECT json_extract(entry_json, '$.session_id') FROM gateway_routing WHERE session_key = ?`
	fencedExec(t, st, `UPDATE gateway_routing SET entry_json = json_set(entry_json, '$.session_id', 'elsewhere') WHERE session_key = ?`,
		binding.Route)
	r.refused(fault.ReasonAdmissionConflict, r.session, 1, workers.OpCompressionPublish, payload)
	receipt, err := (bindings{st}).Receipt(ctx, binding.Session)
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE id = ?`, child); n != 0 || err != nil || receipt.Target() != binding.Session ||
		fencedText(t, st, `SELECT COALESCE(end_reason, '') FROM sessions WHERE id = ?`, r.session) != "" || r.sequence() != 0 {
		t.Fatalf("refused publication left count=%d, receipt=%+v (%v), sequence=%d", n, receipt, err, r.sequence())
	}
	fencedExec(t, st, `UPDATE gateway_routing SET entry_json = json_set(entry_json, '$.session_id', ?) WHERE session_key = ?`, binding.Session,
		binding.Route)
	r.wrote(r.session, 1, workers.OpCompressionPublish, payload)
	receipt, err = (bindings{st}).Receipt(ctx, binding.Session)
	if err != nil || receipt.Target() != child || !slices.Equal(receipt.Lineage, []string{binding.Session, child}) {
		t.Fatalf("post-publication receipt = %+v (%v), want target %s", receipt, err, child)
	}
	if got := fencedText(t, st, route, binding.Route); got != child {
		t.Fatalf("route targets %q, want %s", got, child)
	}
}

// Verify compression.history matches Store.Conversation across all flag combinations on both session and continuation.
func TestCompressingHistoryEqualsTheConversationRead(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	ctx := t.Context()
	compressingStored(t, r.st, r.session, compressingText(sessionsv1.Role_ROLE_USER, "hello"),
		compressingText(sessionsv1.Role_ROLE_ASSISTANT, "hi"))
	child := r.continued(r.session, "compressing-child")
	compressingStored(t, r.st, child, compressingText(sessionsv1.Role_ROLE_USER, "again"))
	requests := []workers.HistoryRead{
		{},
		{Inactive: true, RowIDs: true},
		{Compacted: true, Ancestors: true},
		{Repair: true, Ancestors: true, RowIDs: true},
	}
	texts := map[string][]string{}
	sequence := int64(0)
	for _, target := range []string{r.session, child} {
		for i, request := range requests {
			request.Target = target
			sequence++
			view := sessions.Model
			switch {
			case request.Inactive:
				view = sessions.All
			case request.Compacted:
				view = sessions.Display
			}
			want, err := r.st.Conversation(ctx, target, view, request.Ancestors)
			if err != nil {
				t.Fatalf("Conversation(%s, %d, %v) = %v", target, view, request.Ancestors, err)
			}
			if !request.RowIDs {
				for _, m := range want {
					m.Id = 0
				}
			}
			if request.Repair {
				want = alternated(want)
			}
			payload, err := json.Marshal(request.Payload())
			if err != nil {
				t.Fatal(err)
			}
			got := compressingHistory(t, r.wrote(r.session, sequence, workers.OpCompressionHistory, string(payload)))
			if len(got) != len(want) {
				t.Fatalf("history read %+v returned %d messages, Conversation returned %d", request, len(got), len(want))
			}
			for j := range want {
				if !proto.Equal(got[j], want[j]) {
					t.Fatalf("message %d for %+v = %v, Conversation = %v", j, request, got[j], want[j])
				}
			}
			for _, m := range got {
				texts[target+":"+strconv.Itoa(i)] = append(texts[target+":"+strconv.Itoa(i)], m.GetText())
			}
		}
	}
	for key, want := range map[string][]string{r.session + ":0": {"hello", "hi"}, child + ":0": {"again"},
		child + ":2": {"hello", "hi", "again"}, child + ":3": {"hello", "hi", "again"}} {
		if !slices.Equal(texts[key], want) {
			t.Errorf("read %s texts = %q, want %q", key, texts[key], want)
		}
	}
}

// Verify compression writes and reads validate epoch, execution existence, sequence, and target lineage before executing domain work.
func TestCompressingOperationsFenceBeforeTheirWork(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	foreign := authoritySession(t, r.st)
	child := r.continued(r.session, "compressing-child")
	send := func(at workers.Ident, operation, payload string) error {
		_, err := r.st.receipt(t.Context(), at, operation, json.RawMessage(payload), r.st.compressionOps())
		return err
	}
	unbegun := r.at(r.session, 1)
	unbegun.Epoch = r.epoch + 1
	staleEpoch(t, send(unbegun, workers.OpLockAcquire, compressingLease(compressingHolder, "")), "lock acquire with unbegun epoch")
	staleEpoch(t, send(unbegun, workers.OpCompressionContext, compressingTargetRead(r.session)), "context read with unbegun epoch")
	ghost := r.at(r.session, 1)
	ghost.Execution = "ghost"
	refusedWith(t, send(ghost, workers.OpCooldownRecord, `{"cooldown_until":2000000000.0,"error":null}`), fault.ReasonNotFound,
		"cooldown record for unknown execution")
	refusedWith(t, send(ghost, workers.OpCompressionLineage, compressingTargetRead(r.session)), fault.ReasonNotFound,
		"lineage read for unknown execution")
	r.refused(fault.ReasonInvalidParams, r.session, 2, workers.OpFallback, `{"value":1}`)
	r.refused(fault.ReasonInvalidParams, r.session, 2, workers.OpCompressionHistory, compressingHistoryRead(t, r.session))
	r.refused(fault.ReasonInvalidParams, r.session, 1, workers.OpCompressionCleanup, compressingTarget(r.session, ""))
	r.refused(fault.ReasonInvalidParams, r.session, 1, workers.OpCompressionContext, compressingTargetRead(""))
	for _, operation := range []string{workers.OpCompressionContext, workers.OpCompressionLineage} {
		r.refused(fault.ReasonPermissionDenied, r.session, 1, operation, compressingTargetRead(foreign))
	}
	r.refused(fault.ReasonPermissionDenied, r.session, 1, workers.OpCompressionHistory, compressingHistoryRead(t, foreign))
	until, _ := compressingCooldown(t, r.st, r.session)
	fallback := readCount(t, r.st, `SELECT compression_fallback_streak FROM sessions WHERE id = ?`, r.session)
	receipts := readCount(t, r.st, `SELECT COUNT(*) FROM worker_receipts`)
	if holder := r.lock(r.session); holder != "" || until.Valid || fallback != 0 || receipts != 0 || r.sequence() != 0 {
		t.Fatalf("refused operations left lock=%q, cooldown=%v, fallback=%d, receipts=%d, sequence=%d", holder, until,
			fallback, receipts, r.sequence())
	}
	var read workers.SessionContext
	if err := read.UnmarshalJSON([]byte(r.wrote(r.session, 1, workers.OpCompressionContext, compressingTargetRead(child)))); err != nil ||
		read.Session.GetId() != child {
		t.Fatalf("continuation context = %v, err=%v", read.Session, err)
	}
	if _, err := r.st.receipt(t.Context(), r.at(r.session, 2), workers.OpFinish, json.RawMessage(`{}`),
		map[string]operation{workers.OpFinish: finishExecution}); err != nil {
		t.Fatal(err)
	}
	r.refused(fault.ReasonStaleGeneration, r.session, 3, workers.OpLockHolder, `{}`)
	r.refused(fault.ReasonStaleGeneration, r.session, 3, workers.OpCompressionLineage, compressingTargetRead(r.session))
}

// Verify runtime_revision advances only when a compression operation writes state or finishes an execution.
func TestCompressingRevisionMovesOnlyWhenTheOperationWrote(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	revision := func() int {
		t.Helper()
		return readCount(t, r.st, `SELECT runtime_revision FROM sessions WHERE id = ?`, r.session)
	}
	compressingStored(t, r.st, r.session, compressingText(sessionsv1.Role_ROLE_USER, "hello"))
	start := revision()
	steps := []struct {
		operation, payload string
		moved              int
	}{
		{workers.OpWatermark, `{}`, 0},
		{workers.OpLockHolder, `{}`, 0},
		{workers.OpLockRenew, compressingLease("nobody", ""), 0},
		{workers.OpBoundary, `{"session_key":"","source":"app"}`, 0},
		{workers.OpCompressionContext, compressingTargetRead(r.session), 0},
		{workers.OpCompressionLineage, compressingTargetRead(r.session), 0},
		{workers.OpCompressionHistory, compressingHistoryRead(t, r.session, "include_compacted", "include_ancestors"), 0},
		{workers.OpCompressionHistory, compressingHistoryRead(t, r.session, "include_inactive", "include_row_ids"), 0},
		{workers.OpFallback, `{"value":0}`, 1},
		{workers.OpFallback, `{"value":2}`, 2},
	}
	for i, step := range steps {
		r.wrote(r.session, int64(i+1), step.operation, step.payload)
		if now := revision(); now != start+step.moved {
			t.Fatalf("after %s %s revision = %d, want %d", step.operation, step.payload, now, start+step.moved)
		}
	}
	if _, err := r.st.receipt(t.Context(), r.at(r.session, int64(len(steps)+1)), workers.OpFinish, json.RawMessage(`{}`),
		map[string]operation{workers.OpFinish: finishExecution}); err != nil {
		t.Fatal(err)
	}
	if now := revision(); now != start+3 {
		t.Fatalf("after finish revision = %d, want %d", now, start+3)
	}
}

// Verify failed receipt transactions after handler execution roll back all writes and allow subsequent retries to execute cleanly.
func TestCompressingCrashWindowPublishesNothing(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	c := r.st.Coordination()
	stop := errors.New("simulated crash inside receipt transaction")
	cut := func(sequence int64, operation, payload string) {
		t.Helper()
		ops := r.st.compressionOps()
		run := ops[operation]
		ops[operation] = func(ctx context.Context, tx *sql.Tx, session string, sent *jsonx.Object) (any, error) {
			if _, err := run(ctx, tx, session, sent); err != nil {
				return nil, err
			}
			return nil, stop
		}
		if _, err := r.st.receipt(t.Context(), r.at(r.session, sequence), operation, json.RawMessage(payload), ops); !errors.Is(err, stop) {
			t.Fatalf("%s aborted inside transaction returned %v, want stop", operation, err)
		}
	}
	gone := authority.LeaseHolder(endedKey(t, r.dir), "compress")
	lockTaken(t, c, r.session, gone, authority.CompressionLockTTL, true)
	cut(1, workers.OpLockAcquire, compressingLease(compressingHolder, ""))
	if holder := r.lock(r.session); holder != gone {
		t.Fatalf("aborted acquire left lock=%q, want dead holder %q", holder, gone)
	}
	cut(1, workers.OpCooldownRecord, `{"cooldown_until":2000000000.0,"error":"e"}`)
	if until, failure := compressingCooldown(t, r.st, r.session); until.Valid || failure.Valid {
		t.Fatalf("aborted cooldown record left %v and %v", until, failure)
	}
	if receipts, place := readCount(t, r.st, `SELECT COUNT(*) FROM worker_receipts`), r.sequence(); receipts != 0 || place != 0 {
		t.Fatalf("aborted writes left %d receipts and sequence=%d", receipts, place)
	}
	r.refused(fault.ReasonInvalidParams, r.session, 2, workers.OpLockHolder, `{}`)
	r.answers(`{"value":true}`, r.session, 1, workers.OpLockAcquire, compressingLease(compressingHolder, ""))
	lockHolderIs(t, c, r.session, compressingHolder)
	cut(2, workers.OpCompressionCleanup, compressingTarget(r.session, compressingHolder))
	lockHolderIs(t, c, r.session, compressingHolder)
	fencedExec(t, r.st, `UPDATE sessions SET title = 'before the crash' WHERE id = ?`, r.session)
	cut(2, workers.OpCompressionContext, compressingTargetRead(r.session))
	fencedExec(t, r.st, `UPDATE sessions SET title = 'after the crash' WHERE id = ?`, r.session)
	var read workers.SessionContext
	if err := read.UnmarshalJSON([]byte(r.wrote(r.session, 2, workers.OpCompressionContext, compressingTargetRead(r.session)))); err != nil ||
		read.Session.GetTitle() != "after the crash" {
		t.Fatalf("retried read returned title %q, err=%v, want after-crash title", read.Session.GetTitle(), err)
	}
}
