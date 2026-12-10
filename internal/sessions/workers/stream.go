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

// Stream resend timing parameters. Uncertain writes retry while ResendWindow
// retains room for another attempt as slow as the slowest attempt so far.
const (
	// ResendWindow is the retry window from the first attempt of a write with an uncertain outcome.
	ResendWindow = 180 * time.Second
	// ResendPause is the minimum delay between attempts and the pause after an unreachable store error.
	ResendPause = time.Second
)

// ErrPendingReceipt is returned when a caller context cancels while waiting behind an in-flight write.
var ErrPendingReceipt = fault.ErrConflict.With("An earlier save for the same work is still waiting for the session store, " +
	"so this save was skipped. Try again once it completes.")

// Stopped is returned when a stream refuses new writes because an earlier write failed.
// Retry or Adopt clears the sticky failure once the pending write lands.
type Stopped struct {
	Err error
}

func (e *Stopped) Error() string { return e.Err.Error() }
func (e *Stopped) Unwrap() error { return e.Err }

// streamAnswerText is the permanent StoreError message when the store returns an incompatible record.
const streamAnswerText = "The session store returned a record that does not match the active work, so icebath " +
	"stopped saving. Run Repair in /storage to inspect the store."

// streamAnswer wraps err as a permanent fault.StoreError with streamAnswerText.
func streamAnswer(err error) error {
	return &fault.StoreError{Kind: fault.ErrPermanent, Text: streamAnswerText, Err: err}
}

// Opening contains the initial coordinates, proof, process key, and child claim for opening a Stream.
type Opening struct {
	// Execution, Session, and Generation identify the execution and its initial fenced session state.
	Execution, Session string
	Generation         authority.Generation
	// Proof is the execution secret or reserved claim presented on open and Adopt.
	Proof string
	// Process is the running key of this process attached to delegation ledger writes.
	Process string
	// Claim is the child reservation claim used when child.reserve is sent via Persist.
	Claim ChildClaim
}

// Stream serializes ordered receipt writes for a single execution and implements Producer.
// Uncertain transient failures retry within ResendWindow; other failures stick until Retry or Adopt.
// Caller context cancellations are non-sticky and resend before subsequent writes.
type Stream struct {
	store Executions
	// process, claim, and proof store verified execution credentials and child limits.
	process Process
	claim   ChildClaim
	proof   string
	// origin is the session ID where the execution started.
	origin string
	// turn serializes stream writes and Flush/Retry/Adopt calls.
	turn chan struct{}
	// mu guards at for concurrent reads while turn is locked.
	mu sync.Mutex
	at Ident
	// pending stores the in-flight or failed write entry until it lands.
	pending *pendingWrite
	// failure stores the active sticky or caller-canceled error; left marks caller cancellation.
	failure error
	left    bool
}

// pendingWrite buffers one queued operation, its raw payload, and child reservation claim.
type pendingWrite struct {
	operation string
	payload   json.RawMessage
	claim     ChildClaim
}

// NewStream verifies the execution claim, resolves its claim origin, and opens a Stream.
// Terminal executions return fault.ErrStaleGeneration; mismatched records return a permanent StoreError.
func NewStream(ctx context.Context, store Executions, opening Opening) (*Stream, error) {
	record, err := store.VerifyClaim(ctx, opening.Execution, opening.Session, opening.Generation, opening.Proof)
	if err != nil {
		return nil, err
	}
	if err := record.Check(); err != nil {
		return nil, streamAnswer(fmt.Errorf("claim check returned an invalid record: %v", err))
	}
	if record.Execution != opening.Execution || record.Session != opening.Session || record.Generation != opening.Generation {
		return nil, streamAnswer(fmt.Errorf("claim check for execution %q on session %q at generation %s returned execution %q on "+
			"session %q at generation %s", opening.Execution, opening.Session, opening.Generation, record.Execution, record.Session,
			record.Generation))
	}
	if !record.Status.Live() {
		return nil, &fault.Stale{Kind: fault.StaleGeneration, Entity: "worker_execution", ID: record.Execution, Field: "status",
			Detail: "execution is terminal and no longer writable"}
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

// At returns the current receipt coordinates for the next (or pending) write.
func (s *Stream) At() Ident {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.at
}

// Origin returns the initial session ID bound to the execution claim.
func (s *Stream) Origin() string {
	return s.origin
}

// Persist sends operation and payload on the stream and returns the stored receipt result.
// Delegation operations route to Executions.Ledger, OpChildReserve to ReserveChild, and all others to Persist.
func (s *Stream) Persist(ctx context.Context, operation string, payload json.RawMessage) (json.RawMessage, error) {
	return s.write(ctx, operation, payload, s.claim)
}

// ReserveChild runs child.reserve on the stream with secret and claim, returning the ChildReservation.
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
		return ChildReservation{}, opUnreadable(OpChildReserve, errors.New("response contains neither a child nor a refusal code"))
	}
	return reservation, nil
}

// Retry resends the pending write if any, clearing any sticky failure once it lands.
func (s *Stream) Retry(ctx context.Context) (json.RawMessage, error) {
	if !s.take(ctx) {
		return nil, ErrPendingReceipt
	}
	defer s.give()
	return s.send(ctx)
}

// Flush waits for any in-flight write and resends caller-canceled pending writes, returning Stopped on sticky failure.
func (s *Stream) Flush(ctx context.Context) error {
	if !s.take(ctx) {
		return ErrPendingReceipt
	}
	defer s.give()
	return s.clear(ctx)
}

// Adopt transfers execution ownership to epoch, resolves any pending publication target, and resends the pending write.
func (s *Stream) Adopt(ctx context.Context, epoch authority.Epoch) (Record, error) {
	if !s.take(ctx) {
		return Record{}, ErrPendingReceipt
	}
	defer s.give()
	at := s.At()
	if epoch < at.Epoch {
		return Record{}, &fault.Stale{Kind: fault.StaleEpoch, Entity: "epoch", ID: epoch.String(), Field: "epoch",
			Detail: "epoch is older than the stream epoch"}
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

// adopted validates that the returned Record matches the expected execution, session, generation, epoch, and sequence.
func (s *Stream) adopted(record Record, epoch authority.Epoch, session string, at Ident) error {
	if err := record.Check(); err != nil {
		return streamAnswer(fmt.Errorf("adoption returned an invalid record: %v", err))
	}
	landed := record.Sequence == at.Sequence-1 || s.pending != nil && record.Sequence == at.Sequence
	if record.Execution != at.Execution || record.Generation != at.Generation || record.Epoch != epoch || record.Status != StatusRunning ||
		record.Session != session || !landed {
		return streamAnswer(fmt.Errorf("adoption of execution %q on session %q at generation %s under epoch %s (sequence %d) "+
			"returned %+v", at.Execution, session, at.Generation, epoch, at.Sequence, record))
	}
	return nil
}

// write acquires the stream turn, clears prior caller cancellations, validates payload, and sends the write.
func (s *Stream) write(ctx context.Context, operation string, payload json.RawMessage, claim ChildClaim) (json.RawMessage, error) {
	if !s.take(ctx) {
		return nil, ErrPendingReceipt
	}
	defer s.give()
	if err := s.clear(ctx); err != nil {
		return nil, err
	}
	if !json.Valid(payload) {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "payload", "payload is not valid JSON")
	}
	if len(payload) > MaxPayload {
		s.failure, s.left = fault.Refuse(fault.ReasonInvalidParams, "payload", "payload exceeds 4 MiB limit"), false
		return nil, s.failure
	}
	s.pending = &pendingWrite{operation: operation, payload: bytes.Clone(payload), claim: claim}
	return s.send(ctx)
}

// clear resolves prior errors before a new write: returning Stopped for sticky failures or resending caller-canceled entries.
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

// send delivers the pending write and clears failure state on success.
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

// attempts retries the pending write within ResendWindow on uncertain transient errors.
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
			// Pace immediate failures by ResendPause to avoid tight retry loops.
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
			Msg("Worker write outcome unknown; resending to session store")
	}
}

// deliver routes w to ReserveChild, Ledger, or Persist depending on its operation.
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

// land advances the sequence number, updates the stream session on compression.publish, and clears pending.
func (s *Stream) land(result json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending.operation == OpCompressionPublish {
		var published PublishResult
		if err := published.UnmarshalJSON(result); err != nil {
			return err
		}
		if published.Parent != s.at.Session {
			return streamAnswer(fmt.Errorf("publication moved execution from session %q, expected %q",
				published.Parent, s.at.Session))
		}
		s.at.Session = published.Session
	}
	s.at.Sequence++
	s.pending = nil
	return nil
}

// take acquires the stream turn token, returning false if ctx cancels while waiting behind another write.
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

// give releases the stream turn token.
func (s *Stream) give() {
	<-s.turn
}

// streamWait sleeps for d or returns false immediately if ctx cancels first.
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
