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

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// compressingHolder is the summary lock holder the tests of the compression family take the lock as
const compressingHolder = "compression-holder-a"

// compressingRig is a store with a session this process runs, a live epoch of this process and streamExecution registered on the
// session at generation 0. Its writes run the operations of compressionOps through the receipt transaction, the way the stream of a
// worker sends them
type compressingRig struct {
	t       *testing.T
	dir     string
	st      *store
	epoch   authority.Epoch
	session string
}

// newCompressingRig opens a store in a folder of its own and sets the rig up in it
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

// at returns the place of a write of streamExecution on the session at the sequence, at generation 0 under the epoch of the rig
func (r *compressingRig) at(session string, sequence int64) workers.Ident {
	return workers.Ident{Epoch: r.epoch, Execution: streamExecution, Session: session, Sequence: sequence}
}

// write runs the operation of compressionOps with the payload text as the write at the sequence on the session
func (r *compressingRig) write(session string, sequence int64, operation, payload string) (json.RawMessage, error) {
	return r.st.receipt(r.t.Context(), r.at(session, sequence), operation, json.RawMessage(payload), r.st.compressionOps())
}

// wrote runs a write that must land and returns its answer
func (r *compressingRig) wrote(session string, sequence int64, operation, payload string) string {
	r.t.Helper()
	answer, err := r.write(session, sequence, operation, payload)
	if err != nil {
		r.t.Fatalf("%s %s at %d on %s: %v", operation, payload, sequence, session, err)
	}
	return string(answer)
}

// answers runs a write that must land with the answer want
func (r *compressingRig) answers(want, session string, sequence int64, operation, payload string) {
	r.t.Helper()
	if got := r.wrote(session, sequence, operation, payload); got != want {
		r.t.Fatalf("%s %s at %d on %s answered %s, want %s", operation, payload, sequence, session, got, want)
	}
}

// refused runs a write that must be refused with the reason
func (r *compressingRig) refused(reason, session string, sequence int64, operation, payload string) {
	r.t.Helper()
	answer, err := r.write(session, sequence, operation, payload)
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != reason {
		r.t.Fatalf("%s %s at %d on %s answered %s, %v, want the %s refusal", operation, payload, sequence, session, answer, err, reason)
	}
}

// failed runs a write that must fail with an error of the kind
func (r *compressingRig) failed(kind error, session string, sequence int64, operation, payload string) error {
	r.t.Helper()
	answer, err := r.write(session, sequence, operation, payload)
	if !errors.Is(err, kind) {
		r.t.Fatalf("%s %s at %d on %s answered %s, %v, want %v", operation, payload, sequence, session, answer, err, kind)
	}
	return err
}

// sequence returns the place the receipts of the execution reached
func (r *compressingRig) sequence() int {
	r.t.Helper()
	return readCount(r.t, r.st, `SELECT last_sequence FROM worker_executions WHERE execution_id = ?`, streamExecution)
}

// lock returns the holder of the stored summary lock of the session, expired or not, and an empty string for none
func (r *compressingRig) lock(session string) string {
	r.t.Helper()
	return fencedText(r.t, r.st, `SELECT COALESCE((SELECT holder FROM compression_locks WHERE session_id = ?), '')`, session)
}

// expiry returns the stored expiry of the summary lock of the session as its text
func (r *compressingRig) expiry(session string) string {
	r.t.Helper()
	return fencedText(r.t, r.st, `SELECT expires_at FROM compression_locks WHERE session_id = ?`, session)
}

// continued stores a continuation of the session that a summary ended, and returns its id: the session ends for compression, and the
// continuation keeps its conversation and its surface
func (r *compressingRig) continued(parent, child string) string {
	r.t.Helper()
	fencedExec(r.t, r.st, `UPDATE sessions SET ended_at = 2, end_reason = ? WHERE id = ?`, sessions.EndCompression, parent)
	fencedExec(r.t, r.st, `INSERT INTO sessions (id, profile, source, surface, relation, conversation_id, parent_session_id, started_at)
		SELECT ?, profile, source, surface, ?, COALESCE(NULLIF(conversation_id, ''), id), id, 3 FROM sessions WHERE id = ?`, child,
		sessions.RelationContinuation, parent)
	return child
}

// compressingLease returns a lease payload for the holder with the ttl as its JSON text, and without ttl_seconds for an empty ttl
func compressingLease(holder, ttl string) string {
	if ttl == "" {
		return `{"holder":` + strconv.Quote(holder) + `}`
	}
	return `{"holder":` + strconv.Quote(holder) + `,"ttl_seconds":` + ttl + `}`
}

// compressingTarget returns the payload {"target", "holder"} of a cleanup
func compressingTarget(target, holder string) string {
	return `{"target":` + strconv.Quote(target) + `,"holder":` + strconv.Quote(holder) + `}`
}

// compressingMessage returns the wire row of a message: the protojson object with the proto field names, here the role and the text
func compressingMessage(role sessionsv1.Role, text string) map[string]any {
	return map[string]any{"role": role.String(), "text": text}
}

// compressingNamed returns the wire row of a message that names the stored row id
func compressingNamed(role sessionsv1.Role, text string, id int64) map[string]any {
	row := compressingMessage(role, text)
	row["id"] = id
	return row
}

// compressingPayload returns the JSON text of the defaults with the keys of over set over them and the keys of drop left out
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

// compressingStored stores the messages in the session in one write, the way an append inserts them, and returns their row ids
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

// compressingText returns a message with the role and the text
func compressingText(role sessionsv1.Role, text string) *sessionsv1.Message {
	return &sessionsv1.Message{Role: role, Text: text}
}

// compressingStates returns each row of the session in id order as its text, its active flag and its compacted flag joined by colons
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

// compressingTexts returns the text of each message that the view reads in the session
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

// compressingScan reads the one row the query reads into dest and fails the test when the read fails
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

// compressingCooldown returns the stored cooldown deadline and diagnostic of the session
func compressingCooldown(t *testing.T, st *store, session string) (sql.NullFloat64, sql.NullString) {
	t.Helper()
	var until sql.NullFloat64
	var failure sql.NullString
	compressingScan(t, st, `SELECT compression_failure_cooldown_until, compression_failure_error FROM sessions WHERE id = ?`, []any{session},
		&until, &failure)
	return until, failure
}

// The operations of the compression family are the thirteen compression state operations, the three receipted reads, the three writes
// that carry rows and turn.cleanup, upstream WORKER_COMPRESSION_HANDLERS: twenty names, each one an operation the receipt stream persists,
// and no operation of the session, execution, reservation or delegation families
func TestCompressingOpsAreTheCompressionFamily(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ops := st.compressionOps()
	want := slices.Concat(workers.CompressionOperations(), workers.ReadOperations(), workers.CompactionOperations(),
		[]string{workers.OpTurnCleanup})
	slices.Sort(want)
	if got := slices.Sorted(maps.Keys(ops)); !slices.Equal(got, want) || len(got) != 20 {
		t.Fatalf("compressionOps() holds %v, want the twenty operations %v", got, want)
	}
	persisted := workers.PersistOperations()
	for name, op := range ops {
		if op == nil || !slices.Contains(persisted, name) {
			t.Errorf("the operation %s has no handler or is no operation the stream persists", name)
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
			t.Errorf("compressionOps() holds %s, an operation of another family", name)
		}
	}
}

// The summary lock operations take, renew, read and release the lock the coordination ledger serves to the owner's own summaries: the
// acquire wins a free lock, another holder can't take it while it lives, the holder takes it again and keeps the expiry it had, a renew
// moves the expiry of the holder's lock and answers false for another holder, a cleanup by another holder leaves it, the holder's
// cleanup frees it, and an acquire against a live lock of another holder loses and leaves that lock alone (upstream
// test_compression_lock_operations_share_the_coordination_lock)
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
		t.Fatalf("taking the live lock again moved its expiry from %s to %s", expires, again)
	}
	r.answers(`{"value":true}`, r.session, 4, workers.OpLockRenew, compressingLease(compressingHolder, "60"))
	if renewed := r.expiry(r.session); renewed == expires {
		t.Fatalf("the renew left the expiry at %s", renewed)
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
		t.Fatalf("the stream is at %d, want 10", place)
	}
}

// An exact resend of a lock operation answers the outcome recorded at its place without deciding again against the holder of the lock
// now, and another payload at a place taken is admission_conflict (upstream test_compression_lock_replay_returns_the_recorded_outcome)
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
		t.Fatalf("the stream is at %d, want 2", place)
	}
}

// A renew moves the expiry of the holder's lock that lapsed to the time of the renew plus its ttl, so the lock lives again, while another
// holder's renew finds nothing. Once another holder reclaimed the lapsed lock, the first holder can neither renew it nor release it
// (upstream test_compression_lock_renew_extends_the_expiry_even_after_it_lapsed and
// test_compression_lease_cannot_be_revived_or_released_by_old_holder)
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
		t.Fatalf("the renew set the expiry to %v, want the time of the renew plus 300 seconds, between %v and %v", expires, before+300,
			after+300)
	}
	lockHolderIs(t, c, r.session, compressingHolder)
	fencedExec(t, r.st, `UPDATE compression_locks SET expires_at = 0 WHERE session_id = ?`, r.session)
	lockTaken(t, c, r.session, "new", authority.CompressionLockTTL, true)
	r.answers(`{"value":false}`, r.session, 5, workers.OpLockRenew, compressingLease(compressingHolder, "300"))
	r.answers(`{"value":null}`, r.session, 6, workers.OpCompressionCleanup, compressingTarget(r.session, compressingHolder))
	lockHolderIs(t, c, r.session, "new")
	r.answers(`{"value":"new"}`, r.session, 7, workers.OpLockHolder, `{}`)
}

// An acquire takes over a lock that expired and a lock whose holder names a process that has ended, and loses to a live lock of a live
// process. A payload without ttl_seconds takes the lock for workers.LeaseTTL seconds (upstream
// test_compression_lock_acquire_reclaims_an_expired_holder and the dead holder cases of test_worker_leases)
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
		t.Fatalf("a lock taken without ttl_seconds lasts %v seconds, want %v", span, workers.LeaseTTL)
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

// A lock request takes a holder of identity text and a lease time from 0.1 to 3600 seconds, an int or a float: an empty or overlong
// holder, a lease time out of range, a bool, text, a value that is not finite and a key outside the request are invalid_params, and leave
// the lock free and the sequence where it was (upstream test_compression_lock_payload_checks)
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
		t.Fatalf("the refused requests left the lock to %q and the stream at %d", holder, place)
	}
	r.answers(`{"value":true}`, r.session, 1, workers.OpLockAcquire, compressingLease(compressingHolder, "0.1"))
	r.answers(`{"value":true}`, r.session, 2, workers.OpLockRenew, compressingLease(compressingHolder, "3600"))
	r.answers(`{"value":true}`, r.session, 3, workers.OpLockRenew, compressingLease(compressingHolder, "3600.0"))
}

// A cleanup deletes the summary lock the holder has on a session of the compression lineage the execution may read, and nothing more: a
// target outside that lineage, a target the store does not have, and an ancestor of another conversation are permission_denied and
// release nothing, another holder's cleanup leaves the lock, and the replay of a cleanup releases nothing again (upstream
// test_compression_cleanup_releases_only_along_the_compression_lineage)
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
		t.Fatalf("the stream is at %d, want 2", place)
	}
}

// After a publication moved the execution onto the continuation, turn.cleanup still releases the turn lease the holder took on the
// conversation through the parent, and never the lease a successor took on the continuation since. A target of another conversation is
// permission_denied (upstream test_admitted_parent_lease_releases_after_rotation_without_stealing_successor)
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
		t.Fatalf("the cleanup left %d turn leases", n)
	}
	leaseTaken(t, c, child, "successor", authority.TurnLeaseTTL, true)
	r.answers(`{"released":true}`, child, 3, workers.OpTurnCleanup, compressingTarget(r.session, "original"))
	r.refused(fault.ReasonPermissionDenied, child, 4, workers.OpTurnCleanup, compressingTarget(foreign, "successor"))
	r.refused(fault.ReasonInvalidParams, child, 4, workers.OpTurnCleanup, compressingTarget(r.session, ""))
	if holder := fencedText(t, r.st, `SELECT holder FROM session_turn_leases`); holder != "successor" {
		t.Fatalf("the turn lease is held by %s, want the successor", holder)
	}
}

// The cooldown operations write the summary failure cooldown that the owner's cooldown verbs read: a record keeps the later deadline,
// takes the one sent over none and always replaces the diagnostic, a restore writes the snapshot back as captured, a snapshot captured
// without the session row is fault.CooldownRestoreRefused with workers.CooldownAbsentText and writes nothing, a clear empties both, and
// the replay of a record applies nothing again. The owner's cooldown read reads each of those states (upstream
// test_compression_cooldown_record_restore_clear_land_on_the_messages_cooldown and test_guard_rollback_and_streaks_are_durable_receipts)
func TestCompressingCooldownRecordRestoreAndClear(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	owned := func(until time.Time, failure string) {
		t.Helper()
		read, err := r.st.CooldownSnapshot(t.Context(), r.session)
		if err != nil || !read.Until.Equal(until) || read.Error != failure {
			t.Fatalf("the owner reads the cooldown %v and %q, %v, want %v and %q", read.Until, read.Error, err, until, failure)
		}
	}
	cooldown := func(until float64, failure string) {
		t.Helper()
		stored, diagnostic := compressingCooldown(t, r.st, r.session)
		if !stored.Valid || stored.Float64 != until || !diagnostic.Valid || diagnostic.String != failure {
			t.Fatalf("the cooldown is %v and %v, want %v and %q", stored, diagnostic, until, failure)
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
		t.Fatalf("the restore of a snapshot without the session row = %v, want the refusal on %s with the absent text", err, r.session)
	}
	cooldown(1.9e9, "restored")
	if place := r.sequence(); place != 3 {
		t.Fatalf("the refused restore moved the stream to %d", place)
	}
	r.answers(`{"value":null}`, r.session, 4, workers.OpCooldownClear, `{}`)
	if stored, diagnostic := compressingCooldown(t, r.st, r.session); stored.Valid || diagnostic.Valid {
		t.Fatalf("the clear left %v and %v", stored, diagnostic)
	}
	owned(time.Time{}, "")
	r.answers(`{"value":null}`, r.session, 1, workers.OpCooldownRecord, `{"cooldown_until":2000000000.0,"error":"e1"}`)
	if stored, diagnostic := compressingCooldown(t, r.st, r.session); stored.Valid || diagnostic.Valid {
		t.Fatalf("the replay of the first record wrote %v and %v again", stored, diagnostic)
	}
	r.answers(`{"value":null}`, r.session, 5, workers.OpCooldownRecord, `{"cooldown_until":5,"error":null}`)
	if stored, diagnostic := compressingCooldown(t, r.st, r.session); !stored.Valid || stored.Float64 != 5 || diagnostic.Valid {
		t.Fatalf("a record over no deadline and without a diagnostic left %v and %v, want 5 and none", stored, diagnostic)
	}
	if place := r.sequence(); place != 5 {
		t.Fatalf("the stream is at %d, want 5", place)
	}
}

// A restore reads back what it wrote: a deadline the stored number can't hold exactly reads back as another value, so the restore is
// fault.CooldownRestoreRefused with workers.CooldownMismatchText and writes nothing. Any finite number is a deadline, negative and far
// ones and ints included, while a bool, text, null and a value that is not finite, a diagnostic that is not text, a snapshot that is not
// an object and a key set other than the operation's are invalid_params (upstream
// test_compression_cooldown_payload_checks_refuse_non_finite_and_malformed_values)
func TestCompressingCooldownRestoreVerifiesWhatItWrote(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	r.answers(`{"value":null}`, r.session, 1, workers.OpCooldownRecord, `{"cooldown_until":-1.0,"error":null}`)
	err := r.failed(fault.ErrCooldownRestoreRefused, r.session, 2, workers.OpCooldownRestore,
		`{"snapshot":{"session_exists":true,"cooldown_until":9007199254740993,"error":"x"}}`)
	var conflict *fault.Conflict
	if !errors.As(err, &conflict) || conflict.ID != r.session || conflict.Error() != workers.CooldownMismatchText {
		t.Fatalf("a restore whose read back differs = %v, want the refusal with the mismatch text", err)
	}
	if stored, diagnostic := compressingCooldown(t, r.st, r.session); !stored.Valid || stored.Float64 != -1 || diagnostic.Valid {
		t.Fatalf("the refused restore left %v and %v, want -1 and none", stored, diagnostic)
	}
	r.answers(`{"value":null}`, r.session, 2, workers.OpCooldownRestore, `{"snapshot":{"session_exists":true,"cooldown_until":2e11,"error":null}}`)
	if stored, _ := compressingCooldown(t, r.st, r.session); stored.Float64 != 2e11 {
		t.Fatalf("the far deadline was stored as %v", stored)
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
		t.Fatalf("the refused payloads left %v and %v with the stream at %d", stored, diagnostic, r.sequence())
	}
}

// The counter operations set the fallback streak, the ineffective count and the recovery deadline the owner's counter verbs read. A count
// is an int of at least 0, and the recovery deadline any finite number, written as sent, or null, which disarms it. A negative count, a
// float, a bool, null for a count, text, an int past the int64 range and a value that is not finite are invalid_params. The owner's
// counter read reads each value written, and a recovery deadline at or below 0 as a clock that is not armed, while the context read of the
// session answers the deadline as written (upstream test_compression_counters_land_on_the_lineage_counters and
// test_guard_rollback_and_streaks_are_durable_receipts)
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
			t.Fatalf("the owner reads the counters %+v, %v, want %+v", read, err, want)
		}
	}
	r.answers(`{"value":null}`, r.session, 1, workers.OpFallback, `{"value":3}`)
	r.answers(`{"value":null}`, r.session, 2, workers.OpIneffective, `{"value":2}`)
	r.answers(`{"value":null}`, r.session, 3, workers.OpRecovery, `{"value":2000000000.0}`)
	if fallback, ineffective, deadline := counters(); fallback != 3 || ineffective != 2 || !deadline.Valid || deadline.Float64 != 2e9 {
		t.Fatalf("the counters are %d, %d and %v, want 3, 2 and 2e9", fallback, ineffective, deadline)
	}
	owner(sessions.Counters{Fallback: 3, Ineffective: 2, Recovery: fromSeconds(2e9)})
	r.answers(`{"value":null}`, r.session, 4, workers.OpRecovery, `{"value":null}`)
	r.answers(`{"value":null}`, r.session, 5, workers.OpFallback, `{"value":0}`)
	if fallback, _, deadline := counters(); fallback != 0 || deadline.Valid {
		t.Fatalf("the streak is %d and the deadline %v, want 0 and none", fallback, deadline)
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
		t.Fatalf("the refused payloads left the streak at %d and the stream at %d", fallback, r.sequence())
	}
	r.answers(`{"value":null}`, r.session, 6, workers.OpRecovery, `{"value":-5.0}`)
	if _, _, deadline := counters(); !deadline.Valid || deadline.Float64 != -5 {
		t.Fatalf("the recovery deadline is %v, want -5 as sent", deadline)
	}
	owner(sessions.Counters{Ineffective: 2})
	var read workers.SessionContext
	if err := read.UnmarshalJSON([]byte(r.wrote(r.session, 7, workers.OpCompressionContext, compressingTargetRead(r.session)))); err != nil ||
		read.Compression.Recovery == nil || *read.Compression.Recovery != -5 {
		t.Fatalf("the context answers the recovery deadline %v, %v, want -5 as written", read.Compression.Recovery, err)
	}
	r.answers(`{"value":null}`, r.session, 8, workers.OpRecovery, `{"value":7}`)
	r.answers(`{"value":null}`, r.session, 9, workers.OpIneffective, `{"value":0}`)
	if _, ineffective, deadline := counters(); ineffective != 0 || deadline.Float64 != 7 {
		t.Fatalf("the count is %d and the deadline %v, want 0 and 7", ineffective, deadline)
	}
	owner(sessions.Counters{Recovery: fromSeconds(7)})
}

// The watermark is the newest active row of the session, 0 for none, the watermark the owner's own read answers, and its replay answers
// the watermark recorded then. A row that is no longer active and a row of another session do not count (upstream
// test_compression_watermark_reads_the_active_watermark_and_replays_it)
func TestCompressingWatermarkReplaysItsAnswer(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	value := func(id int64) string { return `{"value":` + strconv.FormatInt(id, 10) + `}` }
	owner := func(want int64) {
		t.Helper()
		if read, err := r.st.Watermark(t.Context(), r.session); err != nil || read != want {
			t.Fatalf("the owner reads the watermark %d, %v, want %d", read, err, want)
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

// The reopen is the orphan reopen of the lineage inside the receipt: a session no summary ended, a session a live summary lock holds, a
// session ended for another reason and a session a continuation follows stay as they are, while a session a summary ended with only an
// expired lock left on it is reopened and loses that lock. A replay answers the outcome recorded then (upstream
// test_compression_reopen_is_the_lineage_reopen_inside_the_receipt and test_reopen_orphaned_parent_does_not_steal_live_or_published_continuations)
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
		t.Fatalf("a reopen under a live lock left the session ended for %q", ended)
	}
	fencedExec(t, r.st, `UPDATE compression_locks SET expires_at = 0 WHERE session_id = ?`, r.session)
	r.answers(`{"value":true}`, r.session, 3, workers.OpReopen, `{}`)
	if ended, open := reason(), readCount(t, r.st, `SELECT COUNT(*) FROM sessions WHERE id = ? AND ended_at IS NULL`, r.session); ended != "" ||
		open != 1 || r.lock(r.session) != "" {
		t.Fatalf("the reopen left the end %q, %d open rows and the lock of %q", ended, open, r.lock(r.session))
	}
	r.answers(`{"value":false}`, r.session, 2, workers.OpReopen, `{}`)
	r.answers(`{"value":true}`, r.session, 3, workers.OpReopen, `{}`)
	r.answers(`{"value":false}`, r.session, 4, workers.OpReopen, `{}`)
	fencedExec(t, r.st, `UPDATE sessions SET ended_at = 4, end_reason = ? WHERE id = ?`, sessions.EndNewSession, r.session)
	r.answers(`{"value":false}`, r.session, 5, workers.OpReopen, `{}`)
	if ended := reason(); ended != sessions.EndNewSession {
		t.Fatalf("a reopen of a session ended for a new session left the end %q", ended)
	}
	r.continued(r.session, "compressing-published")
	r.answers(`{"value":false}`, r.session, 6, workers.OpReopen, `{}`)
	if ended := reason(); ended != sessions.EndCompression {
		t.Fatalf("a reopen beside a published continuation left the end %q", ended)
	}
	r.refused(fault.ReasonInvalidParams, r.session, 7, workers.OpReopen, `{"x":1}`)
}

// The boundary read answers only for the chat of the session, its own routing key and surface label exactly: any other pair is
// permission_denied. It answers the conversation generation the ends of that chat counted, the one the owner's read answers, null before
// any, and its replay answers the generation recorded then. The same key under another surface is another chat, and a session without a routing key has none, whether
// the key is sent empty or null, while a null key is no key of a session that has one (upstream
// test_compression_boundary_reads_only_the_worker_peer)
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
			t.Fatalf("the reset of %s left the generation at %s", earlier, generation)
		}
	}
	r.answers(`{"value":2}`, r.session, 2, workers.OpBoundary, peer(key, "telegram"))
	if generation, err := r.st.ConversationGeneration(t.Context(), "telegram", key); err != nil || generation != 2 {
		t.Fatalf("the owner reads the conversation generation %d, %v, want the 2 the boundary read answered", generation, err)
	}
	r.answers(`{"value":null}`, r.session, 1, workers.OpBoundary, peer(key, "telegram"))
	fencedExec(t, r.st, `INSERT INTO conversation_generations (source, session_key, generation) VALUES ('api', ?, 9)`, key)
	r.answers(`{"value":2}`, r.session, 3, workers.OpBoundary, peer(key, "telegram"))
	fencedExec(t, r.st, `UPDATE sessions SET session_key = NULL WHERE id = ?`, r.session)
	r.answers(`{"value":null}`, r.session, 4, workers.OpBoundary, peer("", "telegram"))
	r.answers(`{"value":null}`, r.session, 5, workers.OpBoundary, `{"session_key":null,"source":"telegram"}`)
	r.refused(fault.ReasonPermissionDenied, r.session, 6, workers.OpBoundary, `{"session_key":null,"source":"api"}`)
	if place := r.sequence(); place != 5 {
		t.Fatalf("the stream is at %d, want 5", place)
	}
}

// compressingTargetRead returns the payload of a context read or a lineage read of the target
func compressingTargetRead(target string) string {
	return `{"target":` + strconv.Quote(target) + `}`
}

// compressingHistoryRead returns the payload of a history read of the target with the named switches on and the others off
func compressingHistoryRead(t *testing.T, target string, on ...string) string {
	t.Helper()
	payload := map[string]any{"target": target, "include_ancestors": false, "include_inactive": false, "repair_alternation": false,
		"include_row_ids": false, "include_compacted": false}
	for _, key := range on {
		payload[key] = true
	}
	return compressingPayload(t, payload, nil)
}

// compressingHistory decodes the answer of a history read
func compressingHistory(t *testing.T, answer string) []*sessionsv1.Message {
	t.Helper()
	var read workers.History
	if err := read.UnmarshalJSON([]byte(answer)); err != nil {
		t.Fatalf("the history answer %s: %v", answer, err)
	}
	return read.Messages
}

// compressingRead fails the test unless the messages have the texts and the row ids
func compressingRead(t *testing.T, what string, messages []*sessionsv1.Message, texts []string, ids []int64) {
	t.Helper()
	got, rows := make([]string, len(messages)), make([]int64, len(messages))
	for i, m := range messages {
		got[i], rows[i] = m.GetText(), m.GetId()
	}
	if !slices.Equal(got, texts) || !slices.Equal(rows, ids) {
		t.Fatalf("%s read %q with the rows %v, want %q with the rows %v", what, got, rows, texts, ids)
	}
}

// The context read answers the whole record of a session the execution may read: the record the store reads, with the runtime revision
// and generation, the fork point, the billing route and mode, the project and the transport profile filled in, beside the stored system
// prompt, the stored tool list, where a tool list the session keys by its hash stands over the plain name list, and the summary state the
// session keeps, which an ancestor holds for itself. An ancestor is
// readable too, a session of another tree is permission_denied, the replay answers the record recorded then, and a read leaves the
// revision of the session alone (upstream test_session_context_is_the_session_row_and_replays_the_recorded_row,
// test_reads_authorize_ancestors_and_the_compression_chain_only and test_reads_leave_the_revision_alone)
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
		t.Fatalf("the context record is %v", record)
	}
	if read.SystemPrompt != "prefix\n" || read.Tools != `["t1","t2"]` {
		t.Fatalf("the context has the prompt %q and the tools %q", read.SystemPrompt, read.Tools)
	}
	if state := read.Compression; state.CooldownUntil == nil || *state.CooldownUntil != 2e9 || state.CooldownError == nil ||
		*state.CooldownError != "boom" || state.Fallback != 2 || state.Ineffective != 3 || state.Overload != 4 || state.Recovery == nil ||
		*state.Recovery != 2e9+100 {
		t.Fatalf("the context has the summary state %+v", state)
	}
	ancestor := r.wrote(r.session, 2, workers.OpCompressionContext, compressingTargetRead(root))
	var above workers.SessionContext
	if err := above.UnmarshalJSON([]byte(ancestor)); err != nil || above.Session.GetId() != root {
		t.Fatalf("the context of the ancestor is %s, %v", ancestor, err)
	}
	if above.Compression != (workers.CompressionState{}) {
		t.Fatalf("the context of the ancestor has the summary state %+v, want its own, which holds nothing", above.Compression)
	}
	if now := readCount(t, r.st, `SELECT runtime_revision FROM sessions WHERE id = ?`, r.session); now != revision {
		t.Fatalf("the reads moved the revision from %d to %d", revision, now)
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
		t.Fatalf("the context with a tool pin has the tools %q and the title %q, %v", pinned.Tools, pinned.Session.GetTitle(), err)
	}
	if place := r.sequence(); place != 3 {
		t.Fatalf("the stream is at %d, want 3", place)
	}
}

// The lineage read answers the facts of the target the lineage reads give: the compression lineage, the root of its tree, the tip, the
// resume target, the declared scope identity with the surface trimmed and the tool rotation root, beside the sessions the execution may
// read, which its own session decides, its lineage from the root and then its compression chain. Its replay answers the view recorded
// then, and a session of another tree is permission_denied (upstream test_lineage_view_equals_the_lineage_reads_for_the_target and
// test_lineage_view_replays_the_recorded_view)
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
			t.Fatalf("the lineage answer %s: %v", answer, err)
		}
		return read
	}
	before := r.wrote(r.session, 1, workers.OpCompressionLineage, compressingTargetRead(r.session))
	if tip := view(before).Tip; tip != r.session {
		t.Fatalf("the tip before the continuation is %s", tip)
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
			t.Fatalf("the lineage view of %s is %+v, want %+v", target, got, want)
		}
	}
	r.refused(fault.ReasonPermissionDenied, r.session, 5, workers.OpCompressionLineage, compressingTargetRead(foreign))
	r.refused(fault.ReasonInvalidParams, r.session, 5, workers.OpCompressionLineage, compressingTargetRead(""))
	if place := r.sequence(); place != 4 {
		t.Fatalf("the stream is at %d, want 4", place)
	}
}

// The walks behind the lineage read: the ancestry climbs every relation from the root to the session, the resume target goes below the
// tip to the deepest continuation that holds a message, also below a session that ended at a boundary, the tool rotation root climbs
// only tool sessions a summary continued, and the declared scope is a fork for any relation but a continuation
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
	compressingStored(t, st, "w-below", compressingText(sessionsv1.Role_ROLE_USER, "held"))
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

// A history read answers each switch the way the store reads the conversation: the active rows without row ids, every row with them, the
// view the user sees, and the role order mended. With ancestors it reads the resume lineage that ends at the target, so the target's own
// read never reaches the continuation after it, while the continuation's read starts at the session it continues. The replay answers the
// messages recorded then, and a switch that is not a bool is invalid_params (upstream
// test_history_equals_read_conversation_and_replays_the_recorded_messages)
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
		compressingRead(t, "the history read "+strconv.Itoa(i+1), compressingHistory(t, answers[i]), step.texts, step.ids)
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
		t.Fatalf("the stream is at %d, want 8", place)
	}
}

// Over a lineage, a message a continuation copied from its parent reads once: the model view takes the copy of the latest session, the
// view the user sees shows the copy at the place of the message, and the read of every row keeps both rows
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
		compressingRead(t, "the lineage read "+strconv.Itoa(i+1), compressingHistory(t, answer), step.texts, step.ids)
	}
}

// The view the user sees hides a message whose newest row was removed, even where an older row of it was folded and still shows in a
// plain display read, while the read of every row in that view keeps one row of each message, removed ones included, and the model view
// reads only the active rows
func TestCompressingHistoryHidesARemovedMessageInTheUserView(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	stored := compressingStored(t, r.st, r.session, compressingText(sessionsv1.Role_ROLE_USER, "A"),
		compressingText(sessionsv1.Role_ROLE_ASSISTANT, "B"), &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "C", Uid: "compressing-uid-c"})
	again := compressingStored(t, r.st, r.session, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "C", Uid: "compressing-uid-c"})[0]
	fencedExec(t, r.st, `UPDATE messages SET active = 0, compacted = 1 WHERE id IN (?, ?)`, stored[0], stored[2])
	fencedExec(t, r.st, `UPDATE messages SET active = 0, compacted = 0 WHERE id IN (?, ?)`, stored[1], again)
	if shown := compressingTexts(t, r.st, r.session, sessions.Display); !slices.Equal(shown, []string{"A", "C"}) {
		t.Fatalf("the plain display read shows %q", shown)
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
		compressingRead(t, "the read "+strconv.Itoa(i+1), compressingHistory(t, answer), step.texts, step.ids)
	}
}

// After the finish of the execution, the receipts of its context and history reads are retired, so their late replay is
// stale_generation, while the receipt of a lineage read, whose answer has neither a session nor messages, still replays (upstream
// test_worker_receipt_contract terminal compaction)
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

// The repair of a history read mends the role order in four passes: assistant messages that follow each other merge, tool results that
// answer no call before them drop, calls no result right after them answers are pruned, and plain user messages that follow each other
// merge. A message a pass takes out leaves its row on the message that stands for it, so a compaction of the mended list still names every
// stored row it covers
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
		t.Fatalf("two assistant messages merged into %v", merged)
	}
	merged = mergeAssistants([]*sessionsv1.Message{assistant("", 1, "c1"), assistant("", 2, "c2")})
	if len(merged) != 1 || !slices.Equal(callIDs(merged[0]), []string{"c1", "c2"}) || !slices.Equal(merged[0].GetAbsorbedIds(), []int64{2}) {
		t.Fatalf("two calling assistant messages merged into %v", merged)
	}
	reasoned := assistant("two", 2)
	reasoned.Reasoning = "why"
	if merged = mergeAssistants([]*sessionsv1.Message{assistant("one", 1), reasoned}); merged[0].GetReasoning() != "why" {
		t.Fatalf("the merge left the reasoning %q", merged[0].GetReasoning())
	}
	checked := assistant("check", 1)
	checked.FinishReason = "verification_required"
	merged = mergeAssistants([]*sessionsv1.Message{checked, assistant("final", 2)})
	if len(merged) != 1 || merged[0].GetText() != "final" || !slices.Equal(merged[0].GetAbsorbedIds(), []int64{1}) {
		t.Fatalf("an answer that asked for verification merged into %v, want the next answer in its place", merged)
	}
	kept := dropStrayResults([]*sessionsv1.Message{user("q", 1), result("ghost", 2)})
	if len(kept) != 1 || !slices.Equal(kept[0].GetAbsorbedIds(), []int64{2}) {
		t.Fatalf("a result of no call left %v", kept)
	}
	kept = dropStrayResults([]*sessionsv1.Message{assistant("", 1, "call_1|item_1"), result("call_1", 2), result("call_1", 3)})
	if len(kept) != 2 || kept[1].GetId() != 2 || !slices.Equal(kept[1].GetAbsorbedIds(), []int64{3}) {
		t.Fatalf("a call answered by one spelling of its id, then answered again, left %v", kept)
	}
	kept = dropStrayResults([]*sessionsv1.Message{result("ghost", 1), user("q", 2)})
	if len(kept) != 1 || kept[0].GetId() != 2 || !slices.Equal(kept[0].GetAbsorbedIds(), []int64{1}) {
		t.Fatalf("a leading stray result left %v", kept)
	}
	kept = pruneUnanswered([]*sessionsv1.Message{assistant("", 1, "c1", "c2"), result("c1", 2), assistant("", 3, "c3"), assistant("say", 4, "c4"),
		user("next", 5)})
	if len(kept) != 4 || !slices.Equal(callIDs(kept[0]), []string{"c1"}) || !slices.Equal(kept[1].GetAbsorbedIds(), []int64{3}) ||
		kept[2].GetText() != "say" || len(kept[2].GetToolCalls()) != 0 || kept[3].GetText() != "next" {
		t.Fatalf("the prune of unanswered calls left %v", kept)
	}
	users := mergeUsers([]*sessionsv1.Message{user("a", 1), user("b", 2)})
	if len(users) != 1 || users[0].GetText() != "a\n\nb" || !slices.Equal(users[0].GetAbsorbedIds(), []int64{2}) ||
		!slices.Equal(users[0].GetAbsorbed(), []string{"u2"}) {
		t.Fatalf("two user messages merged into %v", users)
	}
	summary, steer, heard, pictured := user("summary", 1), user("steer", 1), user("heard", 1), user("picture", 1)
	summary.Summary, steer.Display, heard.Observed = true, steerDisplay, true
	pictured.Media = []*sessionsv1.Media{{MimeType: "image/png"}}
	for _, first := range []*sessionsv1.Message{summary, steer, heard, pictured} {
		if apart := mergeUsers([]*sessionsv1.Message{first, user("b", 2)}); len(apart) != 2 {
			t.Errorf("a user message after %q merged into %v", first.GetText(), apart)
		}
	}
	mended := alternated([]*sessionsv1.Message{user("a", 1), user("b", 2), assistant("one", 3), assistant("two", 4), result("ghost", 5)})
	if len(mended) != 2 || mended[0].GetText() != "a\n\nb" || mended[1].GetText() != "one\ntwo" ||
		!slices.Equal(mended[1].GetAbsorbedIds(), []int64{4, 5}) {
		t.Fatalf("the repair mended the order into %v", mended)
	}
}

// A history read with the repair switch mends the stored rows before it answers: two user rows in a row read as one message that keeps
// the first row's id, names the second row among the rows it absorbed and counts the stored rows it merged
func TestCompressingHistoryRepairNamesTheRowsItMerged(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	stored := compressingStored(t, r.st, r.session, compressingText(sessionsv1.Role_ROLE_USER, "a"), compressingText(sessionsv1.Role_ROLE_USER, "b"))
	plain := compressingHistory(t, r.wrote(r.session, 1, workers.OpCompressionHistory, compressingHistoryRead(t, r.session, "include_row_ids")))
	compressingRead(t, "the read without the repair", plain, []string{"a", "b"}, stored)
	mended := compressingHistory(t, r.wrote(r.session, 2, workers.OpCompressionHistory, compressingHistoryRead(t, r.session, "include_row_ids",
		"repair_alternation")))
	compressingRead(t, "the repaired read", mended, []string{"a\n\nb"}, stored[:1])
	if !slices.Equal(mended[0].GetAbsorbedIds(), stored[1:]) || mended[0].GetMerged() != 2 || mended[0].GetVersion() != "" {
		t.Fatalf("the merged message absorbed %v, counts %d merged rows and has the version %q", mended[0].GetAbsorbedIds(),
			mended[0].GetMerged(), mended[0].GetVersion())
	}
}

// A history read reads what every replay read of the store reads: an assistant message with tool calls whose whole text is a bare tool
// marker reads as no text and loses its version, while the stored row keeps its text and a marker without tool calls stays, and the view
// the user sees carries the reactions of each message it shows, in the order they came and without a reaction its author took back,
// whether or not the read keeps the row ids (upstream _rows_to_conversation through _strip_stale_tool_call_markers)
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
		compressingRead(t, "the read "+strconv.Itoa(i+1), read, texts, ids)
		if read[1].GetVersion() != "" || len(read[1].GetToolCalls()) != 1 {
			t.Fatalf("the read %d left the blanked message the version %q and %d calls", i+1, read[1].GetVersion(), len(read[1].GetToolCalls()))
		}
		display := slices.Contains(on, "include_compacted")
		var emoji []string
		for _, m := range read {
			for _, reaction := range m.GetReactions() {
				emoji = append(emoji, reaction.GetAuthor()+":"+reaction.GetEmoji())
			}
		}
		if want := []string{"user:+1", "user:eyes"}; display && !slices.Equal(emoji, want) || !display && len(emoji) != 0 {
			t.Fatalf("the read %d carries the reactions %q", i+1, emoji)
		}
		if display && (len(read[0].GetReactions()) != 1 || len(read[3].GetReactions()) != 1) {
			t.Fatalf("the read %d put the reactions on the wrong messages: %v", i+1, read)
		}
	}
	if states := compressingStates(t, r.st, r.session); states[1] != "[memory]:1:0" {
		t.Fatalf("the stored marker row reads %q", states[1])
	}
}

// Every history read hands each user and assistant message the text a load reads: recalled memory a model echoed into its reply and the
// spaces around a text are left out, and a message whose text that changes loses its version, in the model view, the view the user sees,
// every row and one row for each message among every row alike, while the stored rows keep both texts as appended (upstream
// _rows_to_conversation through _loaded_view_content, test_get_messages_as_conversation_strips_leaked_memory_context)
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
		what := "the read with " + strings.Join(on, ", ")
		compressingRead(t, what, read, []string{"ask", "Visible answer"}, stored)
		for _, m := range read {
			if m.GetVersion() != "" {
				t.Fatalf("%s left the message %d the version %q", what, m.GetId(), m.GetVersion())
			}
		}
	}
	kept, err := r.st.Messages(t.Context(), r.session, sessions.All)
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 2 || kept[0].GetText() != "  ask \n" || kept[1].GetText() != leaked {
		t.Fatalf("the stored rows read %v, want both texts as appended", kept)
	}
}

// publication returns the payload of a publication of the continuation child from the rig session: the fourteen keys of
// workers.Publication with one summary message, the rig's lock holder and the lock checked and renewed for 300 seconds, with the keys of
// over set over them and the keys of drop left out
func (r *compressingRig) publication(child string, over map[string]any, drop ...string) string {
	r.t.Helper()
	return compressingPayload(r.t, map[string]any{
		"child_session_id": child, "source": "app", "messages": []any{compressingMessage(sessionsv1.Role_ROLE_ASSISTANT, "summary")},
		"model": nil, "model_config": nil, "system_prompt": nil, "cwd": nil, "profile_name": nil, "compression_lock_holder": compressingHolder,
		"require_compression_lease": true, "require_lease_refresh": true, "lease_ttl_seconds": 300, "watermark": nil, "watermark_ceiling": nil,
	}, over, drop...)
}

// archive returns the payload of an in-place compaction of the rig session: the nine keys of workers.Compaction with one summary
// message and no lock, watermark, tail or held rows, with the keys of over set over them and the keys of drop left out
func (r *compressingRig) archive(over map[string]any, drop ...string) string {
	r.t.Helper()
	return compressingPayload(r.t, map[string]any{
		"messages": []any{compressingMessage(sessionsv1.Role_ROLE_ASSISTANT, "summary")}, "model_config_patch": nil, "watermark": nil,
		"lock_holder": nil, "tail_count": 0, "carried_messages": []any{}, "covered_ids": nil, "unresolved_held": nil, "held_for_cas": nil,
	}, over, drop...)
}

// appendPayload returns the payload of an append under the summary lock and the turn lease: the four keys of workers.CompressionAppend
// with one handoff message, no holders and a lease time of 300 seconds, with the keys of over set over them and the keys of drop left out
func (r *compressingRig) appendPayload(over map[string]any, drop ...string) string {
	r.t.Helper()
	return compressingPayload(r.t, map[string]any{
		"messages": []any{compressingMessage(sessionsv1.Role_ROLE_ASSISTANT, "handoff")}, "compression_lock_holder": nil,
		"turn_lease_holder": nil, "turn_lease_ttl_seconds": 300,
	}, over, drop...)
}

// compressingCarried returns the wire row of a message that carries the stored message over: its role, its text and its uid, which a
// compaction keeps for every message it carries
func compressingCarried(m *sessionsv1.Message) map[string]any {
	row := compressingMessage(m.GetRole(), m.GetText())
	row["uid"] = m.GetUid()
	return row
}

// An archive is the in-place compaction of the session inside the receipt, under the summary lock: the rows up to the watermark fold,
// the row the kept tail carries and the row stored past the watermark are taken out, the messages are stored in their place and a copy of
// the later row follows them, the patch lands on the model settings, and the answer counts the active rows with the row state of each
// message. The replay answers the recorded result and writes nothing, and another payload at its place is admission_conflict (upstream
// test_compaction_is_the_messages_compact_inside_the_receipt and test_watermarked_compaction_preserves_foreign_tail_and_rejects_stale_holder)
func TestCompressingArchiveIsTheCompactionInsideTheReceipt(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	keep := compressingText(sessionsv1.Role_ROLE_USER, "keep")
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
		t.Fatalf("the compacted session has %d active rows, want 3", len(active))
	}
	compressingRead(t, "the compacted session", active, []string{"summary", "keep", "late"}, []int64{active[0].GetId(), active[1].GetId(),
		active[2].GetId()})
	if active[1].GetUid() != keep.GetUid() {
		t.Fatalf("the kept tail has the uid %s, want the uid %s of the row it carries", active[1].GetUid(), keep.GetUid())
	}
	if result.Value != 3 || len(result.Annotations) != 2 {
		t.Fatalf("the archive answered %s, want 3 active rows and two annotations", first)
	}
	for i, annotation := range result.Annotations {
		if annotation.Row == nil || *annotation.Row != active[i].GetId() || annotation.UID != active[i].GetUid() {
			t.Fatalf("annotation %d is %+v, want the row %d with the uid %s", i, annotation, active[i].GetId(), active[i].GetUid())
		}
	}
	if states := compressingStates(t, r.st, r.session); !slices.Equal(states, []string{"a:0:1", "b:0:1", "keep:0:0", "late:0:0", "summary:1:0",
		"keep:1:0", "late:1:0"}) {
		t.Fatalf("the rows after the archive are %q", states)
	}
	if anchor := fencedText(t, r.st, `SELECT json_extract(model_config, '$._usage_anchor') FROM sessions WHERE id = ?`, r.session); anchor != "5" {
		t.Fatalf("the patch left the usage anchor %q", anchor)
	}
	r.answers(first, r.session, 1, workers.OpCompressionArchive, payload)
	if states := compressingStates(t, r.st, r.session); len(states) != 7 {
		t.Fatalf("the replay wrote rows: %q", states)
	}
	r.refused(fault.ReasonAdmissionConflict, r.session, 1, workers.OpCompressionArchive, r.archive(nil))
	if place := r.sequence(); place != 1 {
		t.Fatalf("the stream is at %d, want 1", place)
	}
}

// A tail that claims more rows than the transcript holds takes every row it reaches out of the transcript, so none of them stays folded
// beside the copy the tail carries (upstream test_a_carried_tail_longer_than_the_transcript_rewinds_every_row)
func TestCompressingArchiveTailLongerThanTheTranscriptRewindsEveryRow(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	rows := []*sessionsv1.Message{compressingText(sessionsv1.Role_ROLE_USER, "a"), compressingText(sessionsv1.Role_ROLE_USER, "b"),
		compressingText(sessionsv1.Role_ROLE_USER, "c")}
	compressingStored(t, r.st, r.session, rows...)
	r.wrote(r.session, 1, workers.OpCompressionArchive, r.archive(map[string]any{"messages": []any{compressingCarried(rows[0]),
		compressingCarried(rows[1]), compressingCarried(rows[2])}, "tail_count": 5}))
	if states := compressingStates(t, r.st, r.session); !slices.Equal(states, []string{"a:0:0", "b:0:0", "c:0:0", "a:1:0", "b:1:0", "c:1:0"}) {
		t.Fatalf("the rows after the archive are %q", states)
	}
}

// The payload checks of an archive refuse before any row moves and leave the sequence free: a patch key outside workers.Sidecars, a
// negative or fractional tail, an empty lock holder, a negative watermark, a covered id below 1, a held list that is not a list of
// messages, a row with a key the message model lacks or without a role, more rows than workers.MaxBatch and a key set other than the
// archive's are invalid_params, and a row that names a stored row of another session is permission_denied. A lock the holder no longer
// has refuses with fault.ErrCompressionInProgress and a held row another writer rewrote with fault.ErrHeldRowRewritten, both with nothing
// written, while an archive without a lock folds every active row (upstream test_compaction_payload_checks_refuse_before_the_sequence_advances,
// test_compaction_without_the_compression_lease_commits_nothing and test_in_place_archive_without_a_lease_persists_from_a_worker)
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
		t.Fatalf("the refused archives left the rows %q and the stream at %d", states, place)
	}
	var result workers.ArchiveResult
	if err := result.UnmarshalJSON([]byte(r.wrote(r.session, 1, workers.OpCompressionArchive, r.archive(nil)))); err != nil || result.Value != 1 {
		t.Fatalf("the archive without a lock answered %+v, %v", result, err)
	}
	if texts, folded := compressingTexts(t, r.st, r.session, sessions.Model), readCount(t, r.st,
		`SELECT COUNT(*) FROM messages WHERE session_id = ? AND compacted = 1`, r.session); !slices.Equal(texts, []string{"summary"}) || folded != 2 {
		t.Fatalf("the archive without a lock left %q with %d folded rows", texts, folded)
	}
	held := compressingStored(t, r.st, r.session, compressingText(sessionsv1.Role_ROLE_USER, "c"))[0]
	fencedExec(t, r.st, `UPDATE messages SET content = 'c2' WHERE id = ?`, held)
	r.failed(fault.ErrHeldRowRewritten, r.session, 2, workers.OpCompressionArchive, r.archive(map[string]any{"held_for_cas": []any{
		compressingNamed(sessionsv1.Role_ROLE_USER, "c", held)}}))
	if texts := compressingTexts(t, r.st, r.session, sessions.Model); !slices.Equal(texts, []string{"summary", "c2"}) || r.sequence() != 1 {
		t.Fatalf("the refused archive left %q with the stream at %d", texts, r.sequence())
	}
	r.wrote(r.session, 2, workers.OpCompressionArchive, r.archive(map[string]any{"held_for_cas": []any{
		compressingNamed(sessionsv1.Role_ROLE_USER, "c2", held)}}))
	r.wrote(r.session, 3, workers.OpCompressionAppend, r.appendPayload(map[string]any{"messages": []any{
		compressingMessage(sessionsv1.Role_ROLE_USER, "after")}}))
	if texts := compressingTexts(t, r.st, r.session, sessions.Model); !slices.Equal(texts, []string{"summary", "after"}) {
		t.Fatalf("the transcript after the archives is %q", texts)
	}
}

// A publication is the publication of the continuation inside the receipt, which moves the execution onto it: the parent ends for
// compression, the continuation takes its record, folder, surface, tool list and standing goal, the publication's messages and the rows
// stored past the watermark, the model and the system prompt sent, and the turn generation of the execution, while the execution and the
// started input of its turn follow it. The continuation shares the turn lease of its parent, the execution writes there and no longer to
// the parent, its claim stays bound to the parent, the lost acknowledgement sent again to the parent replays, the same publication sent
// to the continuation is another request, and the settlement of the input ends the execution on the continuation (upstream
// test_publication_moves_the_conversation_and_the_worker_in_one_receipt, test_publication_inherits_intent_without_creating_a_new_fork and
// test_publication_child_continues_the_parents_whole_tool_pin)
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
		t.Fatalf("the continuation has the rows %v, %v, want two", rows, err)
	}
	compressingRead(t, "the continuation", rows, []string{"summary", "late"}, []int64{rows[0].GetId(), rows[1].GetId()})
	if result.Parent != r.session || result.Session != child || len(result.Annotations) != 1 || result.Annotations[0].Row == nil ||
		*result.Annotations[0].Row != rows[0].GetId() {
		t.Fatalf("the publication answered %s", first)
	}
	if parent := fencedText(t, r.st, `SELECT end_reason || ':' || owner FROM sessions WHERE id = ?`, r.session); parent != sessions.EndCompression+":" {
		t.Fatalf("the parent is %q, want ended for compression with no owner", parent)
	}
	if got := fencedText(t, r.st, `SELECT parent_session_id || ':' || relation || ':' || cwd || ':' || surface || ':' || runtime_generation || ':' ||
		model || ':' || tool_names FROM sessions WHERE id = ?`, child); got != r.session+":continuation:/work:app:0:model-b:"+`["read_file"]` {
		t.Fatalf("the continuation is %q", got)
	}
	if prompt := fencedText(t, r.st, `SELECT p.prompt FROM sessions s JOIN system_prompts p ON p.hash = s.system_prompt_hash WHERE s.id = ?`,
		child); prompt != "PREFIX" {
		t.Fatalf("the continuation has the system prompt %q", prompt)
	}
	goal := `SELECT COALESCE(json_extract(model_config, '$._goal.goal'), '') FROM sessions WHERE id = ?`
	if moved, left := fencedText(t, r.st, goal, child), fencedText(t, r.st, goal, r.session); moved != "ship it" || left != "" {
		t.Fatalf("the goal is %q on the continuation and %q on the parent", moved, left)
	}
	if on := fencedText(t, r.st, `SELECT session_id FROM worker_executions WHERE execution_id = ?`, streamExecution); on != child {
		t.Fatalf("the execution is on %s", on)
	}
	lineage := `SELECT lineage_json FROM admissions WHERE admission_id = ?`
	if started, queued := fencedText(t, r.st, lineage, "compressing-input"), fencedText(t, r.st, lineage, "compressing-queued"); started !=
		`["`+r.session+`","`+child+`"]` || queued != `["`+r.session+`"]` {
		t.Fatalf("the inputs have the lineages %s and %s", started, queued)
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
		t.Fatalf("the replay wrote %q", again)
	}
	r.refused(fault.ReasonAdmissionConflict, child, 1, workers.OpCompressionPublish, payload)
	if _, err := r.st.Ledger().Settle(ctx, authority.Fence{Epoch: r.epoch}, "compressing-input", authority.OutcomeCompleted, nil, nil,
		nil); err != nil {
		t.Fatalf("Settle() = %v", err)
	}
	r.refused(fault.ReasonStaleGeneration, child, 3, workers.OpLockHolder, `{}`)
}

// Every refusal of a publication commits nothing: the continuation is not made, the parent is not closed, the goal stays and the execution
// stays on the parent with its place free. A surface, folder or profile other than the parent's, a lineage marker the parent does not
// have, a child id a session has and a row of another session are permission_denied, a child id a delete retired is the
// *fault.Retired of the deletion fence, a lock the holder lost is fault.ErrCompressionBusy, a parent that ended at a boundary and an
// empty handoff are fault.ErrCompressionPublishRefused, and a payload outside the publication's form is invalid_params (upstream
// test_publication_refusals_commit_nothing and test_publication_refusal_from_the_payload_as_sent_is_the_typed_verbs)
func TestCompressingPublishRefusalsCommitNothing(t *testing.T) {
	t.Parallel()
	child := "compressing-child"
	refusedFor := func(reason string) func(*testing.T, error) {
		return func(t *testing.T, err error) {
			t.Helper()
			if refusal, ok := fault.Refused(err); !ok || refusal.Reason != reason {
				t.Fatalf("the publication answered %v, want the %s refusal", err, reason)
			}
		}
	}
	kindOf := func(kind error) func(*testing.T, error) {
		return func(t *testing.T, err error) {
			t.Helper()
			if !errors.Is(err, kind) {
				t.Fatalf("the publication answered %v, want %v", err, kind)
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
				t.Fatalf("the publication of a retired id answered %v, want the deletion fence", err)
			}
		}},
		{"lease", func(r *compressingRig) string {
			lockReleased(r.t, r.st.Coordination(), r.session, compressingHolder)
			lockTaken(r.t, r.st.Coordination(), r.session, "other", authority.CompressionLockTTL, true)
			return r.publication(child, nil)
		}, func(t *testing.T, err error) {
			t.Helper()
			if !errors.Is(err, fault.ErrCompressionBusy) || errors.Is(err, fault.ErrCompressionInProgress) {
				t.Fatalf("the publication without the lock answered %v, want the lost lease", err)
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
				t.Fatalf("the refused publication made %d continuations", n)
			}
			if reason := fencedText(t, r.st, `SELECT COALESCE(end_reason, '') FROM sessions WHERE id = ?`, r.session); reason == sessions.EndCompression {
				t.Fatal("the refused publication closed the parent")
			}
			if goal := fencedText(t, r.st, `SELECT COALESCE(json_extract(model_config, '$._goal.goal'), '') FROM sessions WHERE id = ?`,
				r.session); goal != "ship it" {
				t.Fatalf("the refused publication left the parent the goal %q", goal)
			}
			if on := fencedText(t, r.st, `SELECT session_id FROM worker_executions WHERE execution_id = ?`, streamExecution); on != r.session ||
				r.sequence() != 0 {
				t.Fatalf("the refused publication left the execution on %s at %d", on, r.sequence())
			}
			if holder := r.wrote(r.session, 1, workers.OpLockHolder, `{}`); holder != `{"value":"`+compressingHolder+`"}` &&
				holder != `{"value":"other"}` {
				t.Fatalf("the lock holder read on the parent answered %s", holder)
			}
		})
	}
}

// A continuation keeps the lineage markers of its parent: settings sent with the same marker land beside it, and settings sent without
// it still carry it, along with the other settings of the parent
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
		t.Fatalf("the continuation has the settings %q", got)
	}
	if got := fencedText(t, r.st, settings, grandchild); got != "origin-x:w:1" {
		t.Fatalf("the next continuation has the settings %q", got)
	}
}

// An append under the turn lease writes like any transcript append and answers the count with the row state of each message: a turn
// lease another holder has, or none, is fault.ErrTurnLeaseLost with nothing written, an expired lease the holder still names is renewed
// for the lease time sent, an append without a turn holder reads no lease, the summary lock of another holder fences no append, and a
// message that names a stored row of the session is that row and is not stored again. Malformed holders, lease times and rows are
// invalid_params, and a row of another session is permission_denied (upstream
// test_compression_append_writes_under_the_turn_lease_with_its_ttl and test_compression_append_payload_checks)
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
		t.Fatalf("the append left the rows %v, %v, want one", active, err)
	}
	handoff := active[0].GetId()
	if result.Count != 1 || len(result.Annotations) != 1 || result.Annotations[0].Row == nil || *result.Annotations[0].Row != handoff {
		t.Fatalf("the append answered %s", first)
	}
	r.failed(fault.ErrTurnLeaseLost, r.session, 2, workers.OpCompressionAppend, r.appendPayload(map[string]any{"messages": message("late"),
		"turn_lease_holder": "someone-else"}))
	if texts, place := compressingTexts(t, r.st, r.session, sessions.Model), r.sequence(); !slices.Equal(texts, []string{"handoff"}) || place != 1 {
		t.Fatalf("the refused append left %q with the stream at %d", texts, place)
	}
	r.answers(first, r.session, 1, workers.OpCompressionAppend, payload)
	fencedExec(t, r.st, `UPDATE session_turn_leases SET expires_at = 0`)
	r.wrote(r.session, 2, workers.OpCompressionAppend, r.appendPayload(map[string]any{"messages": message("renewed"), "turn_lease_holder": "turn",
		"turn_lease_ttl_seconds": 30}))
	var expires float64
	compressingScan(t, r.st, `SELECT expires_at FROM session_turn_leases WHERE holder = 'turn'`, nil, &expires)
	if floor := float64(time.Now().Unix()) + 20; expires < floor {
		t.Fatalf("the expired lease was renewed until %v, want at least %v", expires, floor)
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
		t.Fatalf("the append of a stored row answered %s, %v", adopted, err)
	}
	if want := `{"_content_only":true,"text":"handoff"}`; string(named.Annotations[0].Canonical) != want {
		t.Fatalf("the append of a stored row lent %s, want %s", named.Annotations[0].Canonical, want)
	}
	if texts := compressingTexts(t, r.st, r.session, sessions.Model); !slices.Equal(texts, []string{"handoff", "renewed", "free", "locked"}) {
		t.Fatalf("the transcript is %q", texts)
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
		t.Fatalf("the stream is at %d, want 5", place)
	}
}

// A worker's append to a session a summary closed is the *fault.CompressionClosed that names the tip to write to, the continuation when
// one follows and the session itself otherwise, and it never reopens the session: not under a live summary lock, not with only an
// expired lock left and not with no lock at all, which only the store's own append and compression.reopen do. A session that ended for
// another reason takes the rows and keeps its end, and the append counts the rows it stored and stamps no activity, which the worker
// stamps through session.activity (upstream worker_compression_append, which runs _append_messages_in_transaction under the guards of
// _check_transcript_write_guards)
func TestCompressingAppendToASessionASummaryClosed(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	c := r.st.Coordination()
	closedAt := func(sequence int64, tip string) {
		t.Helper()
		err := r.failed(fault.ErrCompressionClosed, r.session, sequence, workers.OpCompressionAppend, r.appendPayload(nil))
		var closed *fault.CompressionClosed
		if !errors.As(err, &closed) || closed.Session != r.session || closed.Tip != tip {
			t.Fatalf("the append to the closed session = %v, want the tip %s", err, tip)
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
		t.Fatalf("the refused append took the expired lock away, leaving %q", holder)
	}
	lockReleased(t, c, r.session, "compressor")
	closedAt(1, r.session)
	if state := fencedText(t, r.st, ended, r.session); state != sessions.EndCompression+":1:0:"+activity {
		t.Fatalf("the refused appends left the session %s", state)
	}
	if texts := compressingTexts(t, r.st, r.session, sessions.All); len(texts) != 0 || r.sequence() != 0 {
		t.Fatalf("the refused appends wrote %q and moved the stream to %d", texts, r.sequence())
	}
	fencedExec(t, r.st, `UPDATE sessions SET end_reason = ? WHERE id = ?`, sessions.EndNewSession, r.session)
	r.wrote(r.session, 1, workers.OpCompressionAppend, r.appendPayload(map[string]any{"messages": []any{
		compressingMessage(sessionsv1.Role_ROLE_USER, "after")}}))
	if state := fencedText(t, r.st, ended, r.session); state != sessions.EndNewSession+":1:1:"+activity {
		t.Fatalf("the append to a session ended for a new session left it %s, want its end kept, one row counted and no activity stamp",
			state)
	}
	if texts := compressingTexts(t, r.st, r.session, sessions.Model); !slices.Equal(texts, []string{"after"}) {
		t.Fatalf("the transcript is %q", texts)
	}
}

// compressingProducer sends each write of the typed verbs of package workers to the receipt transaction as the next place of the stream
// of streamExecution on its session, the way a worker's stream does, and keeps the place a refusal left free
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

// Each typed verb of package workers runs on its handler: the payload a verb sends is the payload its handler takes, a lease without a
// TTL included, and the answer the handler records is the answer the verb reads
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
		t.Fatalf("RestoreCooldown() of an absent snapshot = %v", err)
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
		t.Fatalf("the counters are %d, %d, %v and the cooldown %v", fallback, ineffective, recovery, until)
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
		t.Fatalf("the verbs left the lock of %q and the stream at %d, want none and 20", lock, place)
	}
}

// The value rules of the payloads: a number is an int of the int64 range or a finite float, never a bool, text or an int past the range;
// a count is an int of at least 0; a lease time is a number from 0.1 to 3600; a watermark is null or a count; identity text is not empty
// and at most authority.IdentityMax characters; a stored float matches the number sent only when it holds it exactly; and a key set
// refuses a missing key and a key the operation does not take, naming the key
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
		refusedWith(t, err, fault.ReasonInvalidParams, "a watermark of "+strconv.Quote(jsonx.Text(bad)))
	}
	if text, err := compressionText("holder", "h"); err != nil || text != "h" {
		t.Errorf("compressionText(h) = %q, %v", text, err)
	}
	for _, bad := range []any{"", strings.Repeat("x", authority.IdentityMax+1), 5, nil} {
		_, err := compressionText("holder", bad)
		refusedWith(t, err, fault.ReasonInvalidParams, "an identity text of "+strconv.Quote(jsonx.Text(bad)))
	}
	if text, err := optionalText("error", nil); text != nil || err != nil {
		t.Errorf("optionalText(nil) = %v, %v", text, err)
	}
	if text, err := optionalText("error", "e"); err != nil || text == nil || *text != "e" {
		t.Errorf("optionalText(e) = %v, %v", text, err)
	}
	_, err := optionalText("error", 5)
	refusedWith(t, err, fault.ReasonInvalidParams, "a diagnostic that is not text")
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
		t.Errorf("a key the operation does not take was refused as %+v", refusal)
	}
	if refusal, ok := fault.Refused(compressionKeys(jsonx.NewObject("ttl_seconds", 1), []string{"holder"}, "ttl_seconds")); !ok ||
		refusal.Field != "holder" {
		t.Errorf("a missing key was refused as %+v", refusal)
	}
	if err := compressionKeys(jsonx.NewObject("holder", "h"), []string{"holder"}, "ttl_seconds"); err != nil {
		t.Errorf("a payload without its optional key was refused: %v", err)
	}
}

// The context read carries the summary state as stored: a cooldown deadline the record operation wrote reads back as the same epoch time
// to the last bit, beside its diagnostic and the start of the session as the store reads it, and a cleared cooldown reads as none (upstream
// test_the_context_carries_epoch_times_exactly)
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
				t.Fatalf("the context has the cooldown %+v, want %v and the diagnostic", state, until)
			}
			stored, err := r.st.Get(t.Context(), r.session)
			if err != nil {
				t.Fatal(err)
			}
			if !read.Session.GetCreated().AsTime().Equal(stored.GetCreated().AsTime()) {
				t.Fatalf("the context has the start %v, the store reads %v", read.Session.GetCreated().AsTime(), stored.GetCreated().AsTime())
			}
			r.answers(`{"value":null}`, r.session, 3, workers.OpCooldownClear, `{}`)
			if state := contextAt(4).Compression; state.CooldownUntil != nil || state.CooldownError != nil {
				t.Fatalf("the context after the clear has the cooldown %+v", state)
			}
		})
	}
}

// After a publication moved the execution onto the continuation, a cleanup from the continuation releases the summary lock the holder took
// on the parent, and a cleanup for another holder leaves it (upstream test_rotation_cleanup_releases_only_its_original_compression_holder)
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

// A publication from a branch, a subagent or a fork continues it and makes no fork of its own: the continuation is a continuation of the
// parent, the parent keeps its own relation and parent, the compression lineage of the continuation is the parent and the continuation, and
// the continuation shares the turn lease of its parent (upstream test_publication_inherits_intent_without_creating_a_new_fork)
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
				t.Fatalf("the continuation is %q, want a continuation of %s", got, r.session)
			}
			if got := fencedText(t, r.st, row, r.session); got != root+":"+relation {
				t.Fatalf("the parent is %q, want the %s of %s it was", got, relation, root)
			}
			if lineage, err := r.st.Lineage(t.Context(), child); err != nil || !slices.Equal(lineage, []string{r.session, child}) {
				t.Fatalf("Lineage() of the continuation = %v, %v, want the parent and the continuation", lineage, err)
			}
			leaseTaken(t, c, r.session, "parent", authority.TurnLeaseTTL, true)
			leaseTaken(t, c, child, "child", authority.TurnLeaseTTL, false)
		})
	}
}

// A publication of a local conversation moves its receipt and its route onto the continuation in the receipt that moves the execution. A
// route that no longer targets the parent refuses the publication as admission_conflict with nothing written: no continuation, the parent
// open, the receipt on the parent and the place free, which the same publication takes once the route targets the parent again (upstream
// test_publication_moves_a_local_binding_onto_the_child and test_publication_refuses_a_route_that_left_the_parent_and_commits_nothing)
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
		t.Fatalf("the refused publication left %d continuations, the receipt %+v (%v) and the stream at %d", n, receipt, err, r.sequence())
	}
	fencedExec(t, st, `UPDATE gateway_routing SET entry_json = json_set(entry_json, '$.session_id', ?) WHERE session_key = ?`, binding.Session,
		binding.Route)
	r.wrote(r.session, 1, workers.OpCompressionPublish, payload)
	receipt, err = (bindings{st}).Receipt(ctx, binding.Session)
	if err != nil || receipt.Target() != child || !slices.Equal(receipt.Lineage, []string{binding.Session, child}) {
		t.Fatalf("after the publication the receipt is %+v (%v), want it on %s", receipt, err, child)
	}
	if got := fencedText(t, st, route, binding.Route); got != child {
		t.Fatalf("the route targets %q, want the continuation %s", got, child)
	}
}

// A history read answers what the owner's conversation read answers for the same session, the same sessions and the same view, for each
// request of the upstream case on the session and on its continuation: the active rows, every row with the row ids, the view the user sees
// over the resume lineage, and the active rows over the resume lineage with the row ids and the role order mended. Without row ids each
// message loses its id, and the mended order is the one alternated gives the owner's read (upstream
// test_history_equals_read_conversation_and_replays_the_recorded_messages)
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
				t.Fatalf("the history read %+v answered %d messages, the conversation read %d", request, len(got), len(want))
			}
			for j := range want {
				if !proto.Equal(got[j], want[j]) {
					t.Fatalf("message %d of the history read %+v is %v, the conversation read has %v", j, request, got[j], want[j])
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
			t.Errorf("the read %s has the texts %q, want %q", key, texts[key], want)
		}
	}
}

// Each compression operation and each receipted read meets the fences before its work: an epoch no process began is stale_epoch, an
// execution the store does not have is not_found and a place other than the next one is invalid_params, and only then does a payload check
// refuse. A target of another tree is permission_denied for each of the three reads. None of them takes the lock, writes a cooldown or a
// counter, or leaves a receipt, so the first place still takes a read of the continuation on the compression chain of the session. Once
// the execution finished, a new write of either kind is stale_generation (upstream test_compression_operations_fence_before_any_domain_work,
// test_reads_fence_and_validate_before_reading and test_reads_authorize_ancestors_and_the_compression_chain_only)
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
	staleEpoch(t, send(unbegun, workers.OpLockAcquire, compressingLease(compressingHolder, "")), "a lock acquire under an epoch no process began")
	staleEpoch(t, send(unbegun, workers.OpCompressionContext, compressingTargetRead(r.session)), "a context read under an epoch no process began")
	ghost := r.at(r.session, 1)
	ghost.Execution = "ghost"
	refusedWith(t, send(ghost, workers.OpCooldownRecord, `{"cooldown_until":2000000000.0,"error":null}`), fault.ReasonNotFound,
		"a cooldown record of an execution the store does not have")
	refusedWith(t, send(ghost, workers.OpCompressionLineage, compressingTargetRead(r.session)), fault.ReasonNotFound,
		"a lineage read of an execution the store does not have")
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
		t.Fatalf("the refused writes left the lock of %q, the cooldown %v, the streak %d, %d receipts and the stream at %d", holder, until,
			fallback, receipts, r.sequence())
	}
	var read workers.SessionContext
	if err := read.UnmarshalJSON([]byte(r.wrote(r.session, 1, workers.OpCompressionContext, compressingTargetRead(child)))); err != nil ||
		read.Session.GetId() != child {
		t.Fatalf("the context read of the continuation answered %v, %v", read.Session, err)
	}
	if _, err := r.st.receipt(t.Context(), r.at(r.session, 2), workers.OpFinish, json.RawMessage(`{}`),
		map[string]operation{workers.OpFinish: finishExecution}); err != nil {
		t.Fatal(err)
	}
	r.refused(fault.ReasonStaleGeneration, r.session, 3, workers.OpLockHolder, `{}`)
	r.refused(fault.ReasonStaleGeneration, r.session, 3, workers.OpCompressionLineage, compressingTargetRead(r.session))
}

// The revision of the session moves only when a compression operation changed a row: the watermark, the lock holder, a renew that finds no
// lock, the boundary and the three reads leave it, a counter set to the value it holds moves it because the update matched the row,
// another value moves it again, and the finish always moves it (upstream test_the_revision_moves_only_when_the_operation_wrote and
// test_reads_leave_the_revision_alone)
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
			t.Fatalf("after %s %s the revision is %d, want %d", step.operation, step.payload, now, start+step.moved)
		}
	}
	if _, err := r.st.receipt(t.Context(), r.at(r.session, int64(len(steps)+1)), workers.OpFinish, json.RawMessage(`{}`),
		map[string]operation{workers.OpFinish: finishExecution}); err != nil {
		t.Fatal(err)
	}
	if now := revision(); now != start+3 {
		t.Fatalf("after the finish the revision is %d, want %d", now, start+3)
	}
}

// A write cut off inside its receipt transaction after its operation ran publishes nothing: an acquire leaves in place the lock of an
// ended holder it took over, a cooldown record leaves no deadline, a cleanup leaves the lock, and no receipt is stored, so the next place
// is still invalid_params and the resend of the acquire lands once. The resend of a read cut off that way reads afresh, because no answer
// was stored for it to replay (upstream test_compression_crash_window_publishes_nothing_then_retries_exactly_once,
// test_a_read_that_fails_before_its_receipt_leaves_the_sequence_free and the lock cases of test_worker_leases test_verb_is_one_transaction)
func TestCompressingCrashWindowPublishesNothing(t *testing.T) {
	t.Parallel()
	r := newCompressingRig(t)
	c := r.st.Coordination()
	stop := errors.New("the process ended inside the receipt transaction")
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
			t.Fatalf("%s cut off inside its transaction answered %v, want the end of its process", operation, err)
		}
	}
	gone := authority.LeaseHolder(endedKey(t, r.dir), "compress")
	lockTaken(t, c, r.session, gone, authority.CompressionLockTTL, true)
	cut(1, workers.OpLockAcquire, compressingLease(compressingHolder, ""))
	if holder := r.lock(r.session); holder != gone {
		t.Fatalf("the cut off acquire left the lock to %q, want the ended holder %q it took the lock from", holder, gone)
	}
	cut(1, workers.OpCooldownRecord, `{"cooldown_until":2000000000.0,"error":"e"}`)
	if until, failure := compressingCooldown(t, r.st, r.session); until.Valid || failure.Valid {
		t.Fatalf("the cut off record left the cooldown %v and %v", until, failure)
	}
	if receipts, place := readCount(t, r.st, `SELECT COUNT(*) FROM worker_receipts`), r.sequence(); receipts != 0 || place != 0 {
		t.Fatalf("the cut off writes left %d receipts and the stream at %d", receipts, place)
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
		t.Fatalf("the resend of the cut off read answered the title %q, %v, want the title after the crash", read.Session.GetTitle(), err)
	}
}
