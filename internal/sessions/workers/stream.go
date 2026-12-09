package workers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// The resend rules of a stream. A write whose outcome is unknown goes again, the same entry at the same place, while ResendWindow,
// counted from the first attempt of the send, still has room for another attempt as slow as the slowest one so far. That is a forecast
// and not a deadline: an attempt in flight is never cut short.
const (
	// ResendWindow is how long after the first attempt of a send a write whose outcome is unknown may still go again
	ResendWindow = 180 * time.Second
	// ResendPause is the least time from the start of an attempt to the start of the next one, and the pause before an attempt that
	// follows a store that could not be reached
	ResendPause = time.Second
)

// ErrPendingReceipt is the answer to a call on a stream whose context ended while another write of the stream held it, its receipt
// still pending: a stream sends one write at a time and in order. Nothing was sent for the call and its write took no place in the
// stream. Flush answers it too when its context ends before the write being sent lands. A kind of fault.ErrConflict.
var ErrPendingReceipt = fault.ErrConflict.With("An earlier save of the same work was still waiting for the session store, so this " +
	"save was not made. Try again once that one is saved.")

// Stopped is the answer to a write the stream did not take, because an earlier write of the stream failed and its failure stands: the
// stream takes no new write while it does, so nothing lands out of order. Err is that failure, and errors.Is and errors.As find it
// through Stopped. Retry sends the failed write again, Adopt moves the stream to a new epoch and sends it there, and either one clears
// the failure once the write lands.
type Stopped struct {
	Err error
}

func (e *Stopped) Error() string { return e.Err.Error() }
func (e *Stopped) Unwrap() error { return e.Err }

// streamAnswerText is the sentence for a store answer that does not match the stream it answers
const streamAnswerText = "The session store answered for running work with a record that does not match that work, so icebath " +
	"stopped saving it. Check the store with Repair in /storage."

// streamAnswer returns the permanent store failure for an answer that does not match the stream, with err saying what differs
func streamAnswer(err error) error {
	return &fault.StoreError{Kind: fault.ErrPermanent, Text: streamAnswerText, Err: err}
}

// Opening is what a stream starts from: the execution and where it writes, the proof it holds, and the values the owner reads apart
// from any payload.
type Opening struct {
	// Execution, Session and Generation name the execution and where it writes: its id, the session it is assigned to at the open, and
	// the turn generation it is fenced to
	Execution, Session string
	Generation         authority.Generation
	// Proof is what the execution proves itself with: the secret of a registered execution, and the claim of a reserved one. Only the
	// stream holds it, and it presents it on the open and on Adopt
	Proof string
	// Process is the running key of this process. Every ledger write carries it as the key of its Process, whose probe verdict stays
	// empty, because a stream always runs in the process its key names
	Process string
	// Claim is the claim a child.reserve sent through Persist reserves its child under. ReserveChild takes a claim of its own for each
	// child. A zero claim allows no child, so the store answers such a reservation with RefusedDepth
	Claim ChildClaim
}

// Stream is the receipt stream of one execution in the process that runs it, and the Producer every typed verb of this package writes
// through. It sends one write at a time, in the order the writes came, each at the next place of the stream, and answers the result the
// store recorded for it, so a replay and a first answer are the same bytes. Writes from several goroutines wait their turn, and a write
// whose context ends while it waits answers ErrPendingReceipt. The stream runs no goroutine of its own.
//
// The write being sent is the pending entry, the journal of the stream. The journal lives in memory, because the producer and the owner
// of an execution are one process: a journal that outlived a crash could only be sent into an execution that takeover already ended.
// The entry is a copy of the payload as sent, so a caller that changes its bytes afterwards changes nothing that goes again.
//
// An attempt that ends without a known outcome goes again within ResendWindow: the store gave up waiting for its write lock, or a
// failing or full disk ended the write, which may have committed or not, and the receipt of the same entry at the same place answers
// either way. A store that can't be reached is sent the entry again after ResendPause, but only once an earlier attempt of the entry
// ended without a known outcome. Any other failure, a refusal above all, ends the sends at once.
//
// A failure is sticky: the entry stays pending, and every later write answers Stopped with the failure and sends nothing, until Retry
// sends the entry again or Adopt moves the stream to a new epoch and sends it there. One failure is not sticky: when the context of the
// caller ended before or while the entry went to the store, the failure is the caller's and not the store's, so the next write, or
// Flush, sends the pending entry again first and then goes on.
type Stream struct {
	store Executions
	// process is the identity every ledger write carries, claim the claim of a child.reserve sent through Persist, and proof what the
	// execution proves itself with
	process Process
	claim   ChildClaim
	proof   string
	// origin is the session the claim of the execution is bound to
	origin string
	// turn is held by the one call that sends, from the check of the failure to the end of its send
	turn chan struct{}
	// mu guards at, which the accessors read while a write is sent. The holder of turn owns every other field
	mu sync.Mutex
	at Ident
	// pending is the entry being sent or whose send failed, nil once every write landed
	pending *pendingWrite
	// failure is the failure that stands, and left reports that the context of its caller ended, so the entry goes again before the next
	// write
	failure error
	left    bool
}

// pendingWrite is the entry of one write: its operation, its payload as sent and, for child.reserve, the claim its child is reserved under
type pendingWrite struct {
	operation string
	payload   json.RawMessage
	claim     ChildClaim
}

// NewStream opens the stream of an execution. The claim check runs first: VerifyClaim proves the execution with the proof at its
// session and generation, so a stream opens only for an execution its proof holds, and a terminal execution, which takes no write, is
// a stale_generation refusal. Then ClaimOrigin records the session the claim of the execution is bound to. The stream writes under the
// epoch that owns the execution, from the place after its last receipt. An execution with an unknown outcome opens too: the store
// refuses its writes as stale_epoch until Adopt moves it. Refusals and failures of the two reads pass through, and a record that does
// not match the opening is a permanent store failure.
func NewStream(ctx context.Context, store Executions, opening Opening) (*Stream, error) {
	record, err := store.VerifyClaim(ctx, opening.Execution, opening.Session, opening.Generation, opening.Proof)
	if err != nil {
		return nil, err
	}
	if err := record.Check(); err != nil {
		return nil, streamAnswer(fmt.Errorf("the claim check answered a record that fails its check: %v", err))
	}
	if record.Execution != opening.Execution || record.Session != opening.Session || record.Generation != opening.Generation {
		return nil, streamAnswer(fmt.Errorf("the claim check of execution %q on session %q at generation %s answered execution %q on "+
			"session %q at generation %s", opening.Execution, opening.Session, opening.Generation, record.Execution, record.Session,
			record.Generation))
	}
	if !record.Status.Live() {
		return nil, &fault.Stale{Kind: fault.StaleGeneration, Entity: "worker_execution", ID: record.Execution, Field: "status",
			Detail: "the execution is terminal and takes no write"}
	}
	origin, err := store.ClaimOrigin(ctx, record.Execution, record.Session)
	if err != nil {
		return nil, err
	}
	return &Stream{
		store:   store,
		process: Process{Key: opening.Process},
		claim:   opening.Claim,
		proof:   opening.Proof,
		origin:  origin,
		turn:    make(chan struct{}, 1),
		at: Ident{Epoch: record.Epoch, Execution: record.Execution, Session: record.Session, Generation: record.Generation,
			Sequence: record.Sequence + 1},
	}, nil
}

// At returns the coordinates of the next write of the stream: the epoch it writes under, the execution, the session it writes, which a
// publication moves to its continuation, the generation, and the place the next write takes. While a write is pending, the place is the
// place of that write.
func (s *Stream) At() Ident {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.at
}

// Origin returns the session the claim of the execution is bound to: the session the execution started on, which a publication does
// not move.
func (s *Stream) Origin() string {
	return s.origin
}

// Persist sends the operation with its payload as the next write of the stream and answers the result the store recorded for it. The
// payload goes as sent, its bytes unchanged. An operation of DelegationOperations goes to Executions.Ledger with the Process of the
// stream, child.reserve to Executions.ReserveChild with the Claim of the opening, and every other operation to Executions.Persist, which
// refuses an operation outside PersistOperations.
//
// A failure that stands answers Stopped and sends nothing, and a failure whose caller left first has its entry sent again before this
// write. A payload that is not JSON text is an invalid_params refusal for payload: nothing is sent and nothing stands. A payload longer
// than MaxPayload bytes is an invalid_params refusal for payload that stands as a failure, though it takes no place in the stream,
// because the stream holds no entry that large.
func (s *Stream) Persist(ctx context.Context, operation string, payload json.RawMessage) (json.RawMessage, error) {
	return s.write(ctx, operation, payload, s.claim)
}

// ReserveChild runs child.reserve on the stream with ReservePayload of secret, reserves the child under claim, which the owner read for
// this child, and answers the reservation. A refused reservation is a committed receipt that answers its code, not an error. A stored
// answer with neither a child nor a code is a permanent store failure.
func (s *Stream) ReserveChild(ctx context.Context, secret string, claim ChildClaim) (ChildReservation, error) {
	payload, err := authority.Canonical(ReservePayload(secret))
	if err != nil {
		return ChildReservation{}, err
	}
	raw, err := s.write(ctx, OpChildReserve, payload, claim)
	if err != nil {
		return ChildReservation{}, err
	}
	var reservation ChildReservation
	if err := json.Unmarshal(raw, &reservation); err != nil {
		return ChildReservation{}, opUnreadable(OpChildReserve, err)
	}
	switch {
	case reservation.Refused != "" && reservation.Child == nil:
	case reservation.Refused == "" && reservation.Child != nil && reservation.Child.Session != "" && reservation.Child.Execution != "":
	default:
		return ChildReservation{}, opUnreadable(OpChildReserve, errors.New("the answer holds neither a child nor a refusal code"))
	}
	return reservation, nil
}

// Retry sends the pending entry again, the same write at the same place, under the resend rules of every write, and answers its stored
// result. Once the entry lands, the failure that stood is cleared and the stream takes new writes. With no pending entry Retry clears the
// failure that stood and answers nil. A failure of the entry stands like the failure of any write.
func (s *Stream) Retry(ctx context.Context) (json.RawMessage, error) {
	if !s.take(ctx) {
		return nil, ErrPendingReceipt
	}
	defer s.give()
	return s.send(ctx)
}

// Flush waits for the write being sent and answers whether every write of the stream landed: nil when each did, and Stopped with the
// failure that stands otherwise. A failure whose caller left first has its entry sent again here, and Flush answers how that send ends.
// When ctx ends before the write being sent lands, Flush answers ErrPendingReceipt.
func (s *Stream) Flush(ctx context.Context) error {
	if !s.take(ctx) {
		return ErrPendingReceipt
	}
	defer s.give()
	return s.clear(ctx)
}

// Adopt moves the execution of the stream under epoch and sends the pending entry there. The proof of the stream is the adoption secret,
// so the adoption is verified apart from the stream: Executions.Adopt checks the proof, and the stream takes the record it answers only
// when that record is this execution, running under epoch at the generation of the stream, on the session it was adopted on, at the
// place the stream reached with its pending write landed or not. While a publication is pending, its outcome decides that session:
// PublicationTarget answers where the publication left the execution, the continuation when it committed and the session the stream
// writes when it did not, and the execution is adopted there. The pending entry then goes again under epoch at its own place and to its
// own session, so a publication that committed replays and moves the stream onto the continuation, and one that did not runs.
//
// An epoch older than the epoch of the stream is a stale_epoch refusal before the store. A refusal or failure of the store, and a record
// that does not match, which is a permanent store failure, leave the stream as it was. Once the record is taken, the failure that stood is
// cleared, and Adopt answers the record with the outcome of the pending entry, whose failure then stands like any other.
func (s *Stream) Adopt(ctx context.Context, epoch authority.Epoch) (Record, error) {
	if !s.take(ctx) {
		return Record{}, ErrPendingReceipt
	}
	defer s.give()
	at := s.At()
	if epoch < at.Epoch {
		return Record{}, &fault.Stale{Kind: fault.StaleEpoch, Entity: "epoch", ID: epoch.String(), Field: "epoch",
			Detail: "the epoch is older than the epoch the stream writes under"}
	}
	session := at.Session
	if s.pending != nil && s.pending.operation == OpCompressionPublish {
		target, err := s.store.PublicationTarget(ctx, at, OpCompressionPublish, s.pending.payload)
		if err != nil {
			return Record{}, err
		}
		session = target
	}
	record, err := s.store.Adopt(ctx, epoch, at.Execution, session, at.Generation, s.proof)
	if err != nil {
		return Record{}, err
	}
	if err := s.adopted(record, epoch, session, at); err != nil {
		return Record{}, err
	}
	s.mu.Lock()
	s.at.Epoch = epoch
	s.mu.Unlock()
	s.failure, s.left = nil, false
	_, err = s.send(ctx)
	return record, err
}

// adopted returns nil when record is the adoption the stream asked for at at: a record a store may return, of this execution at its
// generation, running under epoch on session, whose last receipt is the place before the pending write or, while a write is pending, that
// write itself. Otherwise it returns a permanent store failure that says what differs
func (s *Stream) adopted(record Record, epoch authority.Epoch, session string, at Ident) error {
	if err := record.Check(); err != nil {
		return streamAnswer(fmt.Errorf("the adoption answered a record that fails its check: %v", err))
	}
	landed := record.Sequence == at.Sequence-1 || s.pending != nil && record.Sequence == at.Sequence
	if record.Execution != at.Execution || record.Generation != at.Generation || record.Epoch != epoch || record.Status != StatusRunning ||
		record.Session != session || !landed {
		return streamAnswer(fmt.Errorf("the adoption of execution %q on session %q at generation %s under epoch %s, with the stream at "+
			"place %d, answered %+v", at.Execution, session, at.Generation, epoch, at.Sequence, record))
	}
	return nil
}

// write takes the turn of the stream and sends one write, with the claim a child.reserve reserves its child under
func (s *Stream) write(ctx context.Context, operation string, payload json.RawMessage, claim ChildClaim) (json.RawMessage, error) {
	if !s.take(ctx) {
		return nil, ErrPendingReceipt
	}
	defer s.give()
	if err := s.clear(ctx); err != nil {
		return nil, err
	}
	if !json.Valid(payload) {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "payload", "the payload is not JSON text")
	}
	if len(payload) > MaxPayload {
		s.failure, s.left = fault.Refuse(fault.ReasonInvalidParams, "payload", "the payload is larger than 4 MiB"), false
		return nil, s.failure
	}
	s.pending = &pendingWrite{operation: operation, payload: bytes.Clone(payload), claim: claim}
	return s.send(ctx)
}

// clear gets the holder of the turn past a failure: nil when no failure stands, the pending entry sent again when the caller of the
// failure left, and Stopped with the failure when it stands or when that send fails
func (s *Stream) clear(ctx context.Context) error {
	switch {
	case s.failure == nil:
		return nil
	case !s.left:
		return &Stopped{Err: s.failure}
	}
	if _, err := s.send(ctx); err != nil {
		return &Stopped{Err: err}
	}
	return nil
}

// send sends the pending entry until it lands or its sends end, and answers its stored result. A landed entry clears the failure that
// stood, and the failure that ends the sends stands with the entry still pending. With no pending entry it clears the failure that stood
// and answers nil
func (s *Stream) send(ctx context.Context) (json.RawMessage, error) {
	if s.pending == nil {
		s.failure, s.left = nil, false
		return nil, nil
	}
	result, left, err := s.attempts(ctx)
	if err == nil {
		err = s.land(result)
	}
	if err != nil {
		s.failure, s.left = err, left
		return nil, err
	}
	s.failure, s.left = nil, false
	return result, nil
}

// attempts sends the pending entry until an attempt answers or the resend rules end the sends, and answers the stored result or the
// failure that ends them. left reports that the context of the caller ended before or during the sends, so the failure is the caller's
func (s *Stream) attempts(ctx context.Context) (result json.RawMessage, left bool, err error) {
	at := s.At()
	started := time.Now()
	var slowest time.Duration
	silent := false
	for {
		if ctx.Err() != nil {
			if err == nil {
				err = ctx.Err()
			}
			return nil, true, err
		}
		attempt := time.Now()
		result, err = s.deliver(ctx, at, s.pending)
		if err == nil {
			return result, false, nil
		}
		if ctx.Err() != nil {
			return nil, true, err
		}
		took := time.Since(attempt)
		var pause time.Duration
		switch {
		case errors.Is(err, fault.ErrTransient):
			// No known outcome. An attempt that failed at once waits out the rest of the pause, so the store is not asked again in a loop
			slowest, silent = max(slowest, took), true
			pause = ResendPause - took
		case silent && errors.Is(err, fault.ErrUnavailable):
			pause = ResendPause
		default:
			return nil, false, err
		}
		remaining := ResendWindow - time.Since(started)
		if pause > 0 && remaining >= slowest {
			if !streamWait(ctx, min(pause, remaining)) {
				return nil, true, err
			}
			remaining = ResendWindow - time.Since(started)
		}
		if remaining <= 0 || remaining < slowest {
			return nil, false, err
		}
		log.Warn().Str("execution", at.Execution).Int64("sequence", at.Sequence).Dur("window", remaining).Err(err).
			Msg("A worker write ended without a known outcome, so the same write is sent to the session store again")
	}
}

// deliver makes one attempt of the entry w at at: the ledger entry point with the Process of the stream for a ledger operation, the child
// reservation with the claim of the entry for child.reserve, whose answer comes back in its wire form, and Persist for any other one
func (s *Stream) deliver(ctx context.Context, at Ident, w *pendingWrite) (json.RawMessage, error) {
	if err := at.Check(); err != nil {
		return nil, err
	}
	switch {
	case w.operation == OpChildReserve:
		reservation, err := s.store.ReserveChild(ctx, at, w.payload, w.claim)
		if err != nil {
			return nil, err
		}
		return json.Marshal(reservation)
	case slices.Contains(DelegationOperations(), w.operation):
		return s.store.Ledger(ctx, at, s.process, w.operation, w.payload)
	}
	return s.store.Persist(ctx, at, w.operation, w.payload)
}

// land ends the pending entry with its stored result: the stream moves to the next place, and a publication moves it onto the
// continuation its result records. A publication result without a readable worker assignment, or one that moved the execution away from
// another session than the one the stream writes, is a permanent store failure, and the entry stays pending
func (s *Stream) land(result json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending.operation == OpCompressionPublish {
		var published PublishResult
		if err := published.UnmarshalJSON(result); err != nil {
			return err
		}
		if published.Parent != s.at.Session {
			return streamAnswer(fmt.Errorf("the publication moved the execution away from session %q, and the stream writes session %q",
				published.Parent, s.at.Session))
		}
		s.at.Session = published.Session
	}
	s.at.Sequence++
	s.pending = nil
	return nil
}

// take waits for the turn of the stream and reports true once the caller holds it. A free turn is taken even when ctx ended, so the call
// goes on and its ended context is handled like that of any send. A turn another call holds is waited for until ctx ends, and then take
// reports false
func (s *Stream) take(ctx context.Context) bool {
	select {
	case s.turn <- struct{}{}:
		return true
	default:
	}
	select {
	case s.turn <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

// give hands the turn of the stream on
func (s *Stream) give() {
	<-s.turn
}

// streamWait waits d and reports true, or reports false at once when ctx ends first
func streamWait(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
