package workers_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
)

// streamProof is the shared proof used across stream tests.
const streamProof = "proof-of-exec-1"

// errStreamUnused is returned by stub Executions methods that Stream never calls.
var errStreamUnused = errors.New("unexpected stream call")

// streamCall records a call received by streamStore.
type streamCall struct {
	entry     string
	at        workers.Ident
	operation string
	payload   string
	process   workers.Process
	claim     workers.ChildClaim
}

// streamStep scripts the delay, side effect, and outcome of one write attempt in streamStore.
type streamStep struct {
	cost   time.Duration
	during func()
	err    error
	lost   bool
}

// streamStore is an in-memory Executions test double for execution exec-1.
type streamStore struct {
	mu      sync.Mutex
	calls   []streamCall
	steps   []streamStep
	keys    map[int64]string
	results map[int64]string
	last    int64
	// epoch and session track current ownership and assigned session across publications.
	epoch   authority.Epoch
	session string
	// record, verified, and origin configure VerifyClaim and ClaimOrigin responses.
	record   workers.Record
	verified error
	origin   string
	// parent, adoption, refused, and reserved override responses for publish, Adopt, and ReserveChild.
	parent   string
	adoption *workers.Record
	refused  error
	reserved string
	// entered and release synchronize concurrent in-flight write tests.
	entered chan struct{}
	release chan struct{}
}

// newStreamStore creates a streamStore for exec-1 on sess-1 at generation 2, epoch 3.
func newStreamStore(steps ...streamStep) *streamStore {
	return &streamStore{steps: steps, keys: map[int64]string{}, results: map[int64]string{}, epoch: 3, session: "sess-1",
		origin: "sess-1", record: workers.Record{Execution: "exec-1", Session: "sess-1", Kind: workers.KindCompute, Epoch: 3, Generation: 2,
			Status: workers.StatusRunning}}
}

// streamOpening returns default Opening parameters for exec-1.
func streamOpening() workers.Opening {
	return workers.Opening{Execution: "exec-1", Session: "sess-1", Generation: 2, Proof: streamProof, Process: "proc-key"}
}

// openStream opens a Stream against a new streamStore configured with steps.
func openStream(t *testing.T, steps ...streamStep) (*workers.Stream, *streamStore) {
	t.Helper()
	store := newStreamStore(steps...)
	stream, err := workers.NewStream(t.Context(), store, streamOpening())
	if err != nil {
		t.Fatalf("NewStream = %v, want non-nil stream", err)
	}
	return stream, store
}

// streamAt builds an Ident for exec-1 at generation 2.
func streamAt(epoch authority.Epoch, session string, sequence int64) workers.Ident {
	return workers.Ident{Epoch: epoch, Execution: "exec-1", Session: session, Generation: 2, Sequence: sequence}
}

// attempt simulates one receipt transaction attempt using the next scripted streamStep.
func (s *streamStore) attempt(call streamCall) (string, error) {
	s.mu.Lock()
	s.calls = append(s.calls, call)
	step := streamStep{}
	if len(s.steps) > 0 {
		step = s.steps[0]
		if len(s.steps) > 1 {
			s.steps = s.steps[1:]
		}
	}
	entered, release := s.entered, s.release
	s.mu.Unlock()
	if entered != nil {
		entered <- struct{}{}
	}
	if release != nil {
		<-release
	}
	time.Sleep(step.cost)
	if step.during != nil {
		step.during()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if step.err != nil && !step.lost {
		return "", step.err
	}
	if call.at.Epoch != s.epoch {
		return "", fault.Refuse(fault.ReasonStaleEpoch, "epoch", "execution owned by another epoch")
	}
	key := call.operation + " " + call.payload
	if stored, ok := s.keys[call.at.Sequence]; ok {
		if stored != key {
			return "", fault.Refuse(fault.ReasonAdmissionConflict, "sequence", "sequence already used by different payload")
		}
	} else {
		if call.at.Sequence != s.last+1 {
			return "", fault.Refuse(fault.ReasonInvalidParams, "sequence", "sequence must advance by 1")
		}
		answer, err := s.answer(call)
		if err != nil {
			return "", err
		}
		s.keys[call.at.Sequence], s.results[call.at.Sequence], s.last = key, answer, call.at.Sequence
	}
	if step.err != nil {
		return "", step.err
	}
	return s.results[call.at.Sequence], nil
}

// answer synthesizes stored JSON results for publish, child.reserve, and generic writes.
func (s *streamStore) answer(call streamCall) (string, error) {
	switch call.operation {
	case workers.OpCompressionPublish:
		var payload struct {
			Child string `json:"child_session_id"`
		}
		if err := json.Unmarshal([]byte(call.payload), &payload); err != nil || payload.Child == "" {
			return "", fault.Refuse(fault.ReasonInvalidParams, "child_session_id", "missing child_session_id")
		}
		parent := call.at.Session
		if s.parent != "" {
			parent = s.parent
		}
		s.session = payload.Child
		data, err := json.Marshal(workers.PublishResult{Parent: parent, Session: payload.Child})
		return string(data), err
	case workers.OpChildReserve:
		reservation := workers.ChildReservation{Refused: call.claim.Refuses(call.at.Execution, 0)}
		if reservation.Refused == "" {
			reservation.Child = &workers.Child{Session: "sess-child", Execution: call.at.Execution + workers.ChildSeparator + "00000000000000aa"}
		}
		data, err := json.Marshal(reservation)
		return string(data), err
	}
	return fmt.Sprintf(`{"operation":%q,"sequence":%d,"value":null}`, call.operation, call.at.Sequence), nil
}

// writes returns all write attempts recorded by streamStore in order.
func (s *streamStore) writes() []streamCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []streamCall
	for _, call := range s.calls {
		switch call.entry {
		case "persist", "ledger", "reserve":
			out = append(out, call)
		}
	}
	return out
}

// places returns the sequence numbers of all recorded write attempts.
func (s *streamStore) places() []int64 {
	var out []int64
	for _, call := range s.writes() {
		out = append(out, call.at.Sequence)
	}
	return out
}

// callsOf returns recorded calls matching entry in order.
func (s *streamStore) callsOf(entry string) []streamCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []streamCall
	for _, call := range s.calls {
		if call.entry == entry {
			out = append(out, call)
		}
	}
	return out
}

func (s *streamStore) Persist(_ context.Context, at workers.Ident, operation string, payload json.RawMessage) (json.RawMessage, error) {
	answer, err := s.attempt(streamCall{entry: "persist", at: at, operation: operation, payload: string(payload)})
	if err != nil {
		return nil, err
	}
	return json.RawMessage(answer), nil
}

func (s *streamStore) Ledger(_ context.Context, at workers.Ident, process workers.Process, operation string,
	payload json.RawMessage) (json.RawMessage, error) {
	answer, err := s.attempt(streamCall{entry: "ledger", at: at, operation: operation, payload: string(payload), process: process})
	if err != nil {
		return nil, err
	}
	return json.RawMessage(answer), nil
}

func (s *streamStore) ReserveChild(_ context.Context, at workers.Ident, payload json.RawMessage,
	claim workers.ChildClaim) (workers.ChildReservation, error) {
	answer, err := s.attempt(streamCall{entry: "reserve", at: at, operation: workers.OpChildReserve, payload: string(payload),
		claim: claim})
	if err != nil {
		return workers.ChildReservation{}, err
	}
	s.mu.Lock()
	if s.reserved != "" {
		answer = s.reserved
	}
	s.mu.Unlock()
	var reservation workers.ChildReservation
	err = json.Unmarshal([]byte(answer), &reservation)
	return reservation, err
}

func (s *streamStore) VerifyClaim(_ context.Context, execution, session string, generation authority.Generation,
	secret string) (workers.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, streamCall{entry: "verify", at: workers.Ident{Execution: execution, Session: session, Generation: generation},
		payload: secret})
	return s.record, s.verified
}

func (s *streamStore) ClaimOrigin(_ context.Context, execution, session string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, streamCall{entry: "origin", at: workers.Ident{Execution: execution, Session: session}})
	return s.origin, nil
}

func (s *streamStore) PublicationTarget(_ context.Context, at workers.Ident, operation string, payload json.RawMessage) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, streamCall{entry: "target", at: at, operation: operation, payload: string(payload)})
	return s.session, nil
}

func (s *streamStore) Adopt(_ context.Context, epoch authority.Epoch, execution, session string, generation authority.Generation,
	secret string) (workers.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, streamCall{entry: "adopt", at: workers.Ident{Epoch: epoch, Execution: execution, Session: session,
		Generation: generation}, payload: secret})
	switch {
	case s.refused != nil:
		return workers.Record{}, s.refused
	case s.adoption != nil:
		return *s.adoption, nil
	}
	s.epoch = epoch
	return workers.Record{Execution: execution, Session: session, Kind: workers.KindCompute, Epoch: epoch, Generation: generation,
		Status: workers.StatusRunning, Sequence: s.last}, nil
}

func (s *streamStore) Register(context.Context, authority.Epoch, string, string, authority.Generation, workers.Kind, string,
	bool) (workers.Record, error) {
	return workers.Record{}, errStreamUnused
}

func (s *streamStore) ReserveAdmission(context.Context, workers.Reserve) (workers.Scope, error) {
	return workers.Scope{}, errStreamUnused
}

func (s *streamStore) ClaimTurn(context.Context, workers.Reserve, string, workers.Kind, authority.Gate) (*authority.ClaimedAdmission,
	bool, workers.Scope, error) {
	return nil, false, workers.Scope{}, errStreamUnused
}

func (s *streamStore) StartTurn(context.Context, authority.Epoch, string, string, workers.Kind, string) (workers.Record, error) {
	return workers.Record{}, errStreamUnused
}

func (s *streamStore) LoseReservation(context.Context, authority.Epoch, string, string, authority.Generation) error {
	return errStreamUnused
}

func (s *streamStore) ExecutionSession(context.Context, string) (string, error) {
	return "", errStreamUnused
}

func (s *streamStore) LiveWorker(context.Context) (bool, error) {
	return false, errStreamUnused
}

func (s *streamStore) PendingEvent(context.Context, string, string, string) (json.RawMessage, error) {
	return nil, errStreamUnused
}

// TestStreamOpensOnTheVerifiedExecution checks VerifyClaim, ClaimOrigin, terminal rejection, and unknown execution opening.
func TestStreamOpensOnTheVerifiedExecution(t *testing.T) {
	store := newStreamStore()
	store.record.Epoch, store.record.Sequence, store.origin = 7, 4, "sess-0"
	stream, err := workers.NewStream(t.Context(), store, streamOpening())
	if err != nil {
		t.Fatalf("NewStream = %v, want non-nil stream", err)
	}
	if got, want := stream.At(), (workers.Ident{Epoch: 7, Execution: "exec-1", Session: "sess-1", Generation: 2, Sequence: 5}); got != want {
		t.Errorf("At = %+v, want %+v", got, want)
	}
	if got := stream.Origin(); got != "sess-0" {
		t.Errorf("Origin = %q, want sess-0", got)
	}
	want := []streamCall{
		{entry: "verify", at: workers.Ident{Execution: "exec-1", Session: "sess-1", Generation: 2}, payload: streamProof},
		{entry: "origin", at: workers.Ident{Execution: "exec-1", Session: "sess-1"}},
	}
	if got := store.calls; !slices.Equal(got, want) {
		t.Errorf("open calls = %+v, want %+v", got, want)
	}
	for _, c := range []struct {
		name   string
		change func(*streamStore)
		kind   error
	}{
		{"refused claim check", func(s *streamStore) { s.verified = &fault.ProofRejected{Entity: "execution", ID: "exec-1"} },
			fault.ErrProofRejected},
		{"terminal execution", func(s *streamStore) { s.record.Status = workers.StatusTerminal }, fault.ErrStaleGeneration},
		{"mismatched session", func(s *streamStore) { s.record.Session = "sess-9" }, fault.ErrPermanent},
		{"mismatched generation", func(s *streamStore) { s.record.Generation = 5 }, fault.ErrPermanent},
		{"invalid record", func(s *streamStore) { s.record.Sequence = -1 }, fault.ErrPermanent},
	} {
		store := newStreamStore()
		c.change(store)
		_, err := workers.NewStream(t.Context(), store, streamOpening())
		if !errors.Is(err, c.kind) {
			t.Errorf("%s: NewStream = %v, want %v", c.name, err, c.kind)
		}
		if c.kind == fault.ErrPermanent && !fault.StoreFailure(err) {
			t.Errorf("%s: NewStream = %v, want fault.StoreFailure", c.name, err)
		}
	}
	store = newStreamStore()
	store.record.Status = workers.StatusUnknown
	if _, err := workers.NewStream(t.Context(), store, streamOpening()); err != nil {
		t.Errorf("unknown-status NewStream = %v, want non-nil stream", err)
	}
}

// TestStreamSendsWritesInOrder verifies sequential numbering across raw Persist and typed verb writes.
func TestStreamSendsWritesInOrder(t *testing.T) {
	stream, store := openStream(t)
	ctx := t.Context()
	first, err := stream.Persist(ctx, workers.OpTitleSource, json.RawMessage(`{ "source" : "user" }`))
	if err != nil || string(first) != `{"operation":"session.title_source","sequence":1,"value":null}` {
		t.Fatalf("Persist = %s, %v, want sequence 1 result", first, err)
	}
	if err := workers.TouchActivity(ctx, stream, workers.Activity{}); err != nil {
		t.Fatalf("TouchActivity = %v", err)
	}
	if err := workers.ClearActivity(ctx, stream); err != nil {
		t.Fatalf("ClearActivity = %v", err)
	}
	want := []streamCall{
		{entry: "persist", at: streamAt(3, "sess-1", 1), operation: workers.OpTitleSource, payload: `{ "source" : "user" }`},
		{entry: "persist", at: streamAt(3, "sess-1", 2), operation: workers.OpActivity,
			payload: `{"description":null,"provenance":null,"ts":null}`},
		{entry: "persist", at: streamAt(3, "sess-1", 3), operation: workers.OpActivityClear, payload: `{}`},
	}
	if got := store.writes(); !slices.Equal(got, want) {
		t.Errorf("writes = %+v, want %+v", got, want)
	}
	if got := stream.At(); got != streamAt(3, "sess-1", 4) {
		t.Errorf("At = %+v, want sequence 4", got)
	}
	if err := stream.Flush(ctx); err != nil {
		t.Errorf("Flush = %v, want nil", err)
	}
	if result, err := stream.Retry(ctx); result != nil || err != nil {
		t.Errorf("Retry when idle = %s, %v, want nil, nil", result, err)
	}
}

// TestStreamRoutesLedgerAndChildWrites verifies routing to Ledger and ReserveChild and permanent error handling.
func TestStreamRoutesLedgerAndChildWrites(t *testing.T) {
	stream, store := openStream(t)
	ctx := t.Context()
	if err := workers.WithdrawDelegation(ctx, stream, "deleg-1"); err != nil {
		t.Fatalf("WithdrawDelegation = %v", err)
	}
	refused, err := stream.Persist(ctx, workers.OpChildReserve, json.RawMessage(`{"secret":"0123456789abcdef0123"}`))
	if err != nil || string(refused) != `{"refused":"delegation_depth_exceeded"}` {
		t.Fatalf("Persist(child.reserve) = %s, %v, want depth refusal", refused, err)
	}
	claim := workers.ChildClaim{Profile: "pr", PID: 42, Birth: 1.5, Principal: "local:proc-key", Subagent: "sub-1", Children: 2, Depth: 1}
	reservation, err := stream.ReserveChild(ctx, "fedcba9876543210fedc", claim)
	if child := (workers.Child{Session: "sess-child", Execution: "exec-1/child:00000000000000aa"}); err != nil || reservation.Refused != "" ||
		reservation.Child == nil || *reservation.Child != child {
		t.Fatalf("ReserveChild = %+v, %v, want %+v", reservation, err, child)
	}
	want := []streamCall{
		{entry: "ledger", at: streamAt(3, "sess-1", 1), operation: workers.OpDelegationUnscheduled, payload: `{"delegation_id":"deleg-1"}`,
			process: workers.Process{Key: "proc-key"}},
		{entry: "reserve", at: streamAt(3, "sess-1", 2), operation: workers.OpChildReserve, payload: `{"secret":"0123456789abcdef0123"}`},
		{entry: "reserve", at: streamAt(3, "sess-1", 3), operation: workers.OpChildReserve, payload: `{"secret":"fedcba9876543210fedc"}`,
			claim: claim},
	}
	if got := store.writes(); !slices.Equal(got, want) {
		t.Errorf("writes = %+v, want %+v", got, want)
	}
	store.reserved = `{}`
	if _, err := stream.ReserveChild(ctx, "fedcba9876543210fedd", claim); !errors.Is(err, fault.ErrPermanent) {
		t.Errorf("ReserveChild({}) = %v, want ErrPermanent", err)
	}
	if err := stream.Flush(ctx); err != nil {
		t.Errorf("Flush after landed unreadable reservation = %v, want nil", err)
	}
}

// TestStreamFailureIsSticky checks that store refusals stick as Stopped until Retry succeeds.
func TestStreamFailureIsSticky(t *testing.T) {
	refusal := &fault.Stale{Kind: fault.StaleGeneration, Entity: "worker_execution", ID: "exec-1"}
	stream, store := openStream(t, streamStep{err: refusal}, streamStep{})
	ctx := t.Context()
	_, err := stream.Persist(ctx, workers.OpTitleSource, json.RawMessage(`{"source":"llm"}`))
	if _, stopped := errors.AsType[*workers.Stopped](err); stopped || !errors.Is(err, fault.ErrStaleGeneration) {
		t.Fatalf("refused write = %v, want unwrapped stale_generation", err)
	}
	_, err = stream.Persist(ctx, workers.OpTitleSource, json.RawMessage(`{"source":"user"}`))
	if stopped, ok := errors.AsType[*workers.Stopped](err); !ok || stopped.Err != error(refusal) || !errors.Is(err, fault.ErrStaleGeneration) {
		t.Errorf("write after refusal = %v, want Stopped wrapping refusal", err)
	}
	if err := workers.ClearActivity(ctx, stream); !errors.Is(err, fault.ErrStaleGeneration) {
		t.Errorf("ClearActivity after refusal = %v, want Stopped wrapping refusal", err)
	}
	if _, stopped := errors.AsType[*workers.Stopped](stream.Flush(ctx)); !stopped {
		t.Errorf("Flush after refusal = %v, want Stopped", stream.Flush(ctx))
	}
	if got := store.places(); !slices.Equal(got, []int64{1}) || stream.At().Sequence != 1 {
		t.Errorf("places=%v, sequence=%d, want [1] and 1", got, stream.At().Sequence)
	}
	result, err := stream.Retry(ctx)
	if err != nil || string(result) != `{"operation":"session.title_source","sequence":1,"value":null}` {
		t.Fatalf("Retry = %s, %v, want stored result", result, err)
	}
	if _, err := stream.Persist(ctx, workers.OpTitleSource, json.RawMessage(`{"source":"user"}`)); err != nil {
		t.Fatalf("write after Retry = %v", err)
	}
	writes := store.writes()
	if len(writes) != 3 || writes[1] != writes[0] || writes[2].at.Sequence != 2 || writes[2].payload != `{"source":"user"}` {
		t.Errorf("writes = %+v, want retry at sequence 1 then sequence 2", writes)
	}
}

// TestStreamKeepsThePendingEntry checks that pending payloads are defensively cloned and lost commits replay cleanly.
func TestStreamKeepsThePendingEntry(t *testing.T) {
	ctx := t.Context()
	stream, store := openStream(t, streamStep{err: fault.Refuse(fault.ReasonStaleGeneration, "", "")}, streamStep{})
	payload := []byte(`{"content":"frozen"}`)
	if _, err := stream.Persist(ctx, workers.OpUserContent, payload); err == nil {
		t.Fatal("Persist = nil, want refusal")
	}
	copy(payload, `{"content":"change"}`)
	if _, err := stream.Retry(ctx); err != nil {
		t.Fatalf("Retry = %v", err)
	}
	if writes := store.writes(); len(writes) != 2 || writes[1].payload != `{"content":"frozen"}` || writes[1].at.Sequence != 1 {
		t.Errorf("writes = %+v, want original payload retried at sequence 1", writes)
	}

	stream, store = openStream(t, streamStep{err: &fault.StoreError{Kind: fault.ErrPermanent}, lost: true}, streamStep{})
	if _, err := stream.Persist(ctx, workers.OpMainUsage, json.RawMessage(`{"input_tokens":10}`)); !errors.Is(err, fault.ErrPermanent) {
		t.Fatalf("Persist = %v, want ErrPermanent", err)
	}
	if _, err := stream.Retry(ctx); err != nil {
		t.Fatalf("Retry = %v", err)
	}
	if _, err := stream.Persist(ctx, workers.OpMainUsage, json.RawMessage(`{"input_tokens":20}`)); err != nil {
		t.Fatalf("next Persist = %v", err)
	}
	writes := store.writes()
	if got := store.places(); !slices.Equal(got, []int64{1, 1, 2}) || writes[1].payload != `{"input_tokens":10}` ||
		writes[2].payload != `{"input_tokens":20}` || len(store.keys) != 2 {
		t.Errorf("writes = %+v (receipts=%d), want replay at sequence 1 then sequence 2", writes, len(store.keys))
	}
}

// TestStreamResendsOnlyOnAnUnknownOutcome verifies retry behavior across transient, unavailable, and terminal errors.
func TestStreamResendsOnlyOnAnUnknownOutcome(t *testing.T) {
	contention := fault.Contention("The session database was busy.", nil)
	unreachable := &fault.StoreError{Kind: fault.ErrUnavailable}
	cases := []struct {
		name     string
		steps    []streamStep
		kind     error
		attempts int
		elapsed  time.Duration
	}{
		{"contention timeout", []streamStep{{cost: time.Minute, err: contention}, {}}, nil, 2, time.Minute},
		{"transient disk error after commit", []streamStep{{err: &fault.StoreError{Kind: fault.ErrTransient}, lost: true}, {}}, nil, 2,
			time.Second},
		{"disk full", []streamStep{{err: &fault.StoreError{Kind: fault.ErrDiskFull}}, {}}, nil, 2, time.Second},
		{"unavailable after contention",
			[]streamStep{{cost: time.Minute, err: contention}, {err: unreachable}, {}}, nil, 3, time.Minute + time.Second},
		{"refusal", []streamStep{{err: fault.Refuse(fault.ReasonStaleEpoch, "epoch", "")}, {}}, fault.ErrStaleEpoch, 1, 0},
		{"permanent error", []streamStep{{err: &fault.StoreError{Kind: fault.ErrPermanent}}, {}}, fault.ErrPermanent, 1, 0},
		{"unavailable on first attempt", []streamStep{{err: unreachable}, {}}, fault.ErrUnavailable, 1, 0},
		{"replaced database", []streamStep{{err: &fault.StoreError{Kind: fault.ErrReplaced}}, {}}, fault.ErrReplaced, 1, 0},
		{"compression busy", []streamStep{{err: fault.CompressionBusy("sess-1", "")}, {}}, fault.ErrCompressionBusy, 1, 0},
	}
	for _, c := range cases {
		synctest.Test(t, func(t *testing.T) {
			stream, store := openStream(t, c.steps...)
			start := time.Now()
			result, err := stream.Persist(t.Context(), workers.OpTitleSource, json.RawMessage(`{"source":"llm"}`))
			elapsed := time.Since(start)
			switch {
			case c.kind == nil && (err != nil || string(result) != `{"operation":"session.title_source","sequence":1,"value":null}`):
				t.Errorf("%s: Persist = %s, %v, want stored result", c.name, result, err)
			case c.kind == nil && (len(store.keys) != 1 || stream.At().Sequence != 2):
				t.Errorf("%s: receipts=%d, sequence=%d, want 1 receipt and sequence 2", c.name, len(store.keys), stream.At().Sequence)
			case c.kind != nil && !errors.Is(err, c.kind):
				t.Errorf("%s: Persist = %v, want %v", c.name, err, c.kind)
			}
			if places := store.places(); !slices.Equal(places, slices.Repeat([]int64{1}, c.attempts)) || elapsed != c.elapsed {
				t.Errorf("%s: %d attempts in %v, want %d in %v", c.name, len(places), elapsed, c.attempts, c.elapsed)
			}
		})
	}
}

// TestStreamResendWindow verifies retry window pacing, attempt counts, and sticky failure after exhaustion.
func TestStreamResendWindow(t *testing.T) {
	contention := func(cost time.Duration) streamStep {
		return streamStep{cost: cost, err: fault.Contention("The session database was busy.", nil)}
	}
	unreachable := streamStep{err: &fault.StoreError{Kind: fault.ErrUnavailable}}
	cases := []struct {
		name        string
		first, then streamStep
		kind        error
		attempts    int
		elapsed     time.Duration
	}{
		{"20s waits", contention(20 * time.Second), contention(20 * time.Second), fault.ErrContention, 9, 180 * time.Second},
		{"75s waits", contention(75 * time.Second), contention(75 * time.Second), fault.ErrContention, 2, 150 * time.Second},
		{"unavailable after 20s wait", contention(20 * time.Second), unreachable, fault.ErrUnavailable, 142, 161 * time.Second},
		{"unavailable after 75s wait", contention(75 * time.Second), unreachable, fault.ErrUnavailable, 32, 106 * time.Second},
		{"refusal after wait", contention(20 * time.Second), streamStep{err: fault.Refuse(fault.ReasonStaleGeneration, "", "")},
			fault.ErrStaleGeneration, 2, 20 * time.Second},
		{"permanent error after wait", contention(20 * time.Second), streamStep{err: &fault.StoreError{Kind: fault.ErrPermanent}},
			fault.ErrPermanent, 2, 20 * time.Second},
		{"immediate waits", contention(0), contention(0), fault.ErrContention, 180, 180 * time.Second},
	}
	for _, c := range cases {
		synctest.Test(t, func(t *testing.T) {
			stream, store := openStream(t, c.first, c.then)
			start := time.Now()
			_, err := stream.Persist(t.Context(), workers.OpTitleSource, json.RawMessage(`{"source":"llm"}`))
			elapsed := time.Since(start)
			if !errors.Is(err, c.kind) {
				t.Errorf("%s: Persist = %v, want %v", c.name, err, c.kind)
			}
			if places := store.places(); !slices.Equal(places, slices.Repeat([]int64{1}, c.attempts)) || elapsed != c.elapsed {
				t.Errorf("%s: %d attempts in %v, want %d in %v", c.name, len(places), elapsed, c.attempts, c.elapsed)
			}
			if err := stream.Flush(t.Context()); !errors.Is(err, c.kind) {
				t.Errorf("%s: Flush = %v, want Stopped wrapping %v", c.name, err, c.kind)
			} else if _, stopped := errors.AsType[*workers.Stopped](err); !stopped {
				t.Errorf("%s: Flush = %v, want Stopped", c.name, err)
			}
			if _, err := stream.Persist(t.Context(), workers.OpActivityClear, json.RawMessage(`{}`)); !errors.Is(err, c.kind) {
				t.Errorf("%s: subsequent write = %v, want Stopped wrapping %v", c.name, err, c.kind)
			}
			if got := len(store.places()); got != c.attempts || stream.At().Sequence != 1 {
				t.Errorf("%s: attempts=%d, sequence=%d, want %d and 1", c.name, got, stream.At().Sequence, c.attempts)
			}
		})
	}
}

// TestStreamSendsAgainAWriteItsCallerLeft checks that caller-canceled writes remain non-sticky and resend before later writes or Flush.
func TestStreamSendsAgainAWriteItsCallerLeft(t *testing.T) {
	stream, store := openStream(t)
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := stream.Persist(gone, workers.OpTitleSource, json.RawMessage(`{"source":"llm"}`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Persist = %v, want context.Canceled", err)
	}
	if got := store.writes(); len(got) != 0 {
		t.Fatalf("canceled Persist wrote %+v, want 0 writes", got)
	}
	result, err := stream.Persist(t.Context(), workers.OpTitleSource, json.RawMessage(`{"source":"user"}`))
	if err != nil || string(result) != `{"operation":"session.title_source","sequence":2,"value":null}` {
		t.Fatalf("next Persist = %s, %v, want sequence 2 result", result, err)
	}

	leaving, leave := context.WithCancel(t.Context())
	store.steps = []streamStep{{during: leave, err: context.Canceled, lost: true}, {}}
	if _, err := stream.Persist(leaving, workers.OpEnd, json.RawMessage(`{"end_reason":"user_exit"}`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-call canceled Persist = %v, want context.Canceled", err)
	}
	if err := workers.ClearActivity(t.Context(), stream); err != nil {
		t.Fatalf("ClearActivity after mid-call cancel = %v", err)
	}

	gone, cancel = context.WithCancel(t.Context())
	cancel()
	if _, err := stream.Persist(gone, workers.OpActivityClear, json.RawMessage(`{}`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Persist = %v, want context.Canceled", err)
	}
	if err := stream.Flush(t.Context()); err != nil {
		t.Fatalf("Flush = %v, want nil", err)
	}
	writes := store.writes()
	if got := store.places(); !slices.Equal(got, []int64{1, 2, 3, 3, 4, 5}) || writes[0].payload != `{"source":"llm"}` ||
		writes[1].payload != `{"source":"user"}` || writes[3] != writes[2] || writes[4].operation != workers.OpActivityClear {
		t.Errorf("writes = %+v, want sequential resend before subsequent operations", writes)
	}
	if len(store.keys) != 5 || stream.At().Sequence != 6 {
		t.Errorf("receipts=%d, sequence=%d, want 5 receipts and sequence 6", len(store.keys), stream.At().Sequence)
	}
}

// TestStreamPendingReceipt checks ErrPendingReceipt when a caller context cancels while waiting behind an active write.
func TestStreamPendingReceipt(t *testing.T) {
	stream, store := openStream(t)
	store.entered, store.release = make(chan struct{}, 2), make(chan struct{})
	first := make(chan error, 1)
	go func() {
		_, err := stream.Persist(t.Context(), workers.OpTitleSource, json.RawMessage(`{"source":"llm"}`))
		first <- err
	}()
	<-store.entered
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := stream.Persist(gone, workers.OpTitleSource, json.RawMessage(`{"source":"user"}`))
	if !errors.Is(err, workers.ErrPendingReceipt) || !errors.Is(err, fault.ErrConflict) {
		t.Errorf("concurrent canceled Persist = %v, want ErrPendingReceipt", err)
	}
	if _, err := stream.ReserveChild(gone, "0123456789abcdef0123", workers.ChildClaim{}); !errors.Is(err, workers.ErrPendingReceipt) {
		t.Errorf("concurrent canceled ReserveChild = %v, want ErrPendingReceipt", err)
	}
	if _, err := stream.Retry(gone); !errors.Is(err, workers.ErrPendingReceipt) {
		t.Errorf("concurrent canceled Retry = %v, want ErrPendingReceipt", err)
	}
	if _, err := stream.Adopt(gone, 4); !errors.Is(err, workers.ErrPendingReceipt) {
		t.Errorf("concurrent canceled Adopt = %v, want ErrPendingReceipt", err)
	}
	if err := stream.Flush(gone); !errors.Is(err, workers.ErrPendingReceipt) {
		t.Errorf("concurrent canceled Flush = %v, want ErrPendingReceipt", err)
	}
	if got := stream.At(); got != streamAt(3, "sess-1", 1) {
		t.Errorf("At while write in flight = %+v, want sequence 1", got)
	}
	second := make(chan error, 1)
	go func() {
		_, err := stream.Persist(t.Context(), workers.OpTitleSource, json.RawMessage(`{"source":"user"}`))
		second <- err
	}()
	close(store.release)
	if err := <-first; err != nil {
		t.Errorf("first write = %v, want nil", err)
	}
	if err := <-second; err != nil {
		t.Errorf("queued write = %v, want nil", err)
	}
	writes := store.writes()
	if got := store.places(); !slices.Equal(got, []int64{1, 2}) || writes[0].payload != `{"source":"llm"}` ||
		writes[1].payload != `{"source":"user"}` || len(store.callsOf("adopt")) != 0 {
		t.Errorf("writes = %+v, want [1, 2] without adopt", writes)
	}
	if err := stream.Flush(t.Context()); err != nil {
		t.Errorf("Flush = %v, want nil", err)
	}
}

// TestStreamFollowsAPublication verifies that compression.publish updates the stream session while preserving Origin.
func TestStreamFollowsAPublication(t *testing.T) {
	stream, store := openStream(t)
	ctx := t.Context()
	if _, err := stream.Persist(ctx, workers.OpCompressionPublish, json.RawMessage(`{"child_session_id":"sess-2"}`)); err != nil {
		t.Fatalf("publish = %v", err)
	}
	if got := stream.At(); got != streamAt(3, "sess-2", 2) {
		t.Errorf("At after publish = %+v, want sess-2 at sequence 2", got)
	}
	published, err := workers.PublishCompressionChild(ctx, stream, workers.NewPublication("sess-3", "cli", nil))
	if err != nil || published.Parent != "sess-2" || published.Session != "sess-3" {
		t.Fatalf("PublishCompressionChild = %+v, %v, want move from sess-2 to sess-3", published, err)
	}
	if err := workers.ClearActivity(ctx, stream); err != nil {
		t.Fatalf("ClearActivity after two publications = %v", err)
	}
	var sessions []string
	for _, write := range store.writes() {
		sessions = append(sessions, write.at.Session)
	}
	if !slices.Equal(sessions, []string{"sess-1", "sess-2", "sess-3"}) || stream.Origin() != "sess-1" {
		t.Errorf("sessions=%v, origin=%q, want [sess-1 sess-2 sess-3] and sess-1", sessions, stream.Origin())
	}
	store.parent = "sess-9"
	if _, err := stream.Persist(ctx, workers.OpCompressionPublish, json.RawMessage(`{"child_session_id":"sess-4"}`)); !errors.Is(err,
		fault.ErrPermanent) {
		t.Errorf("mismatched publish parent = %v, want ErrPermanent", err)
	}
	if got := stream.At(); got != streamAt(3, "sess-3", 4) {
		t.Errorf("At after mismatched publish = %+v, want sess-3 at sequence 4", got)
	}
	if _, err := stream.Persist(ctx, workers.OpActivityClear, json.RawMessage(`{}`)); !errors.Is(err, fault.ErrPermanent) {
		t.Errorf("write after mismatched publish = %v, want Stopped wrapping ErrPermanent", err)
	}
}

// TestStreamAdopt checks epoch adoption, pending publication target resolution, and mismatched record validation.
func TestStreamAdopt(t *testing.T) {
	ctx := t.Context()
	lost := streamStep{err: &fault.StoreError{Kind: fault.ErrPermanent}, lost: true}

	stream, store := openStream(t, lost, streamStep{})
	if _, err := stream.Persist(ctx, workers.OpMainUsage, json.RawMessage(`{"input_tokens":10}`)); !errors.Is(err, fault.ErrPermanent) {
		t.Fatalf("lost write = %v, want ErrPermanent", err)
	}
	record, err := stream.Adopt(ctx, 4)
	want := workers.Record{Execution: "exec-1", Session: "sess-1", Kind: workers.KindCompute, Epoch: 4, Generation: 2,
		Status: workers.StatusRunning, Sequence: 1}
	if err != nil || record != want {
		t.Fatalf("Adopt = %+v, %v, want %+v", record, err, want)
	}
	if _, err := stream.Persist(ctx, workers.OpMainUsage, json.RawMessage(`{"input_tokens":5}`)); err != nil {
		t.Fatalf("write after Adopt = %v", err)
	}
	adopted := []streamCall{{entry: "adopt", at: workers.Ident{Epoch: 4, Execution: "exec-1", Session: "sess-1", Generation: 2},
		payload: streamProof}}
	writes := []streamCall{
		{entry: "persist", at: streamAt(3, "sess-1", 1), operation: workers.OpMainUsage, payload: `{"input_tokens":10}`},
		{entry: "persist", at: streamAt(4, "sess-1", 1), operation: workers.OpMainUsage, payload: `{"input_tokens":10}`},
		{entry: "persist", at: streamAt(4, "sess-1", 2), operation: workers.OpMainUsage, payload: `{"input_tokens":5}`},
	}
	if got := store.callsOf("adopt"); !slices.Equal(got, adopted) {
		t.Errorf("adopt calls = %+v, want %+v", got, adopted)
	}
	if got := store.writes(); !slices.Equal(got, writes) || len(store.keys) != 2 || len(store.callsOf("target")) != 0 {
		t.Errorf("writes = %+v (receipts=%d), want %+v with 2 receipts and 0 target calls", got, len(store.keys), writes)
	}

	stream, store = openStream(t, lost, streamStep{})
	publication := `{"child_session_id":"sess-2"}`
	if _, err := stream.Persist(ctx, workers.OpCompressionPublish, json.RawMessage(publication)); !errors.Is(err, fault.ErrPermanent) {
		t.Fatalf("lost publish = %v, want ErrPermanent", err)
	}
	if got := stream.At(); got != streamAt(3, "sess-1", 1) {
		t.Fatalf("At after lost publish = %+v, want sess-1 at sequence 1", got)
	}
	if record, err := stream.Adopt(ctx, 4); err != nil || record.Session != "sess-2" || record.Epoch != 4 {
		t.Fatalf("Adopt with pending publish = %+v, %v, want sess-2 under epoch 4", record, err)
	}
	if got := stream.At(); got != streamAt(4, "sess-2", 2) {
		t.Errorf("At after Adopt = %+v, want sess-2 at sequence 2 under epoch 4", got)
	}
	targets := []streamCall{{entry: "target", at: streamAt(3, "sess-1", 1), operation: workers.OpCompressionPublish, payload: publication}}
	if got := store.callsOf("target"); !slices.Equal(got, targets) {
		t.Errorf("PublicationTarget calls = %+v, want %+v", got, targets)
	}
	if got := store.callsOf("adopt"); len(got) != 1 || got[0].at.Session != "sess-2" {
		t.Errorf("adopt calls = %+v, want session sess-2", got)
	}
	if err := workers.ClearActivity(ctx, stream); err != nil {
		t.Fatalf("ClearActivity after Adopt = %v", err)
	}
	if got := store.writes(); len(got) != 3 || got[1].at != streamAt(4, "sess-1", 1) || got[2].at != streamAt(4, "sess-2", 2) ||
		len(store.keys) != 2 {
		t.Errorf("writes = %+v (receipts=%d), want replay at sess-1 then sess-2", got, len(store.keys))
	}

	stream, store = openStream(t)
	if _, err := stream.Persist(ctx, workers.OpActivityClear, json.RawMessage(`{}`)); err != nil {
		t.Fatalf("Persist = %v", err)
	}
	if _, err := stream.Adopt(ctx, 4); err != nil || stream.At() != streamAt(4, "sess-1", 2) || len(store.writes()) != 1 {
		t.Errorf("Adopt when idle = %v, At=%+v, writes=%d, want nil at epoch 4 sequence 2 with 1 write", err, stream.At(),
			len(store.writes()))
	}
	if _, err := stream.Adopt(ctx, 2); !errors.Is(err, fault.ErrStaleEpoch) || len(store.callsOf("adopt")) != 1 {
		t.Errorf("Adopt(older epoch) = %v (adopt calls=%d), want stale_epoch before store", err, len(store.callsOf("adopt")))
	}

	for _, c := range []struct {
		name   string
		change func(*workers.Record)
	}{
		{"refused adoption", nil},
		{"wrong execution", func(r *workers.Record) { r.Execution = "exec-2" }},
		{"wrong generation", func(r *workers.Record) { r.Generation = 3 }},
		{"wrong epoch", func(r *workers.Record) { r.Epoch = 5 }},
		{"non-running status", func(r *workers.Record) { r.Status = workers.StatusUnknown }},
		{"wrong session", func(r *workers.Record) { r.Session = "sess-9" }},
		{"wrong sequence", func(r *workers.Record) { r.Sequence = 7 }},
		{"invalid record", func(r *workers.Record) { r.Kind = "remote" }},
	} {
		stream, store := openStream(t, streamStep{err: fault.Refuse(fault.ReasonStaleEpoch, "epoch", "")}, streamStep{})
		if _, err := stream.Persist(ctx, workers.OpActivityClear, json.RawMessage(`{}`)); !errors.Is(err, fault.ErrStaleEpoch) {
			t.Fatalf("%s: refused write = %v", c.name, err)
		}
		kind := fault.ErrPermanent
		if c.change == nil {
			store.refused, kind = &fault.ProofRejected{Entity: "execution", ID: "exec-1"}, fault.ErrProofRejected
		} else {
			adoption := workers.Record{Execution: "exec-1", Session: "sess-1", Kind: workers.KindCompute, Epoch: 4, Generation: 2,
				Status: workers.StatusRunning}
			c.change(&adoption)
			store.adoption = &adoption
		}
		if _, err := stream.Adopt(ctx, 4); !errors.Is(err, kind) {
			t.Errorf("%s: Adopt = %v, want %v", c.name, err, kind)
		}
		if _, err := stream.Persist(ctx, workers.OpActivityClear, json.RawMessage(`{}`)); !errors.Is(err, fault.ErrStaleEpoch) ||
			stream.At() != streamAt(3, "sess-1", 1) || len(store.writes()) != 1 {
			t.Errorf("%s: post-failure write = %v (At=%+v, writes=%d), want stale_epoch at epoch 3 sequence 1",
				c.name, err, stream.At(), len(store.writes()))
		}
	}
}

// TestStreamPayloadChecks verifies invalid JSON and MaxPayload checks before sending.
func TestStreamPayloadChecks(t *testing.T) {
	stream, store := openStream(t)
	ctx := t.Context()
	invalid := fault.Refuse(fault.ReasonInvalidParams, "payload", "")
	for _, payload := range []json.RawMessage{json.RawMessage(`{"source":`), nil, json.RawMessage(`{"value":NaN}`)} {
		if _, err := stream.Persist(ctx, workers.OpTitleSource, payload); !errors.Is(err, invalid) {
			t.Errorf("Persist(%q) = %v, want invalid_params for payload", payload, err)
		}
	}
	if err := stream.Flush(ctx); err != nil {
		t.Errorf("Flush after invalid JSON = %v, want nil", err)
	}
	large := json.RawMessage(`{"text":"` + strings.Repeat("x", workers.MaxPayload) + `"}`)
	_, err := stream.Persist(ctx, workers.OpTitleSource, large)
	if _, stopped := errors.AsType[*workers.Stopped](err); stopped || !errors.Is(err, invalid) {
		t.Errorf("Persist(>MaxPayload) = %v, want unwrapped invalid_params", err)
	}
	if err := stream.Flush(ctx); !errors.Is(err, invalid) {
		t.Errorf("Flush after >MaxPayload = %v, want Stopped wrapping invalid_params", err)
	}
	if _, err := stream.Persist(ctx, workers.OpActivityClear, json.RawMessage(`{}`)); !errors.Is(err, invalid) {
		t.Errorf("write after >MaxPayload = %v, want Stopped wrapping invalid_params", err)
	}
	if got := store.writes(); len(got) != 0 || stream.At().Sequence != 1 {
		t.Errorf("writes=%+v, sequence=%d, want empty at sequence 1", got, stream.At().Sequence)
	}
	if result, err := stream.Retry(ctx); result != nil || err != nil {
		t.Errorf("Retry = %s, %v, want nil, nil", result, err)
	}
	if _, err := stream.Persist(ctx, workers.OpActivityClear, json.RawMessage(`{}`)); err != nil {
		t.Errorf("write after Retry = %v", err)
	}
	if got := store.places(); !slices.Equal(got, []int64{1}) {
		t.Errorf("places = %v, want [1]", got)
	}
}
