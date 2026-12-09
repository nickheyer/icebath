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

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
)

// streamProof is the proof every stream of these tests opens with
const streamProof = "proof-of-exec-1"

// errStreamUnused answers the calls of a streamStore that a stream never makes
var errStreamUnused = errors.New("the stream makes no such call")

// streamCall is one call a streamStore took: its entry point, the coordinates, the operation and the payload as sent, and the process
// and the claim that came apart from the payload. The claim check and the adoption keep the secret they were given in payload
type streamCall struct {
	entry     string
	at        workers.Ident
	operation string
	payload   string
	process   workers.Process
	claim     workers.ChildClaim
}

// streamStep is how a streamStore answers one attempt of a write: it takes cost on the clock of the test and calls during, then answers
// err without committing anything, or with lost commits the write first and then answers err, and with no err answers the stored result
type streamStep struct {
	cost   time.Duration
	during func()
	err    error
	lost   bool
}

// streamStore is an Executions over the one execution exec-1 that keeps its receipts in memory the way the receipt transaction does: a
// write under another epoch than the one that owns the execution is stale_epoch, a write at a place that holds a receipt replays the
// stored result when its operation and payload are the same and is admission_conflict otherwise, and a new write must take the place
// after the last one. Each attempt takes the next step of steps, and the last step repeats
type streamStore struct {
	mu      sync.Mutex
	calls   []streamCall
	steps   []streamStep
	keys    map[int64]string
	results map[int64]string
	last    int64
	// epoch owns the execution, and session is the session it is assigned to, which a publication moves
	epoch   authority.Epoch
	session string
	// record is what the claim check answers, verified the error it answers in its place, and origin what ClaimOrigin answers
	record   workers.Record
	verified error
	origin   string
	// parent replaces the parent a publication records, adoption the record an adoption answers, refused the error an adoption answers
	// in its place, and reserved the answer of a child reservation, each when set
	parent   string
	adoption *workers.Record
	refused  error
	reserved string
	// entered is told when an attempt begins, and the attempt then waits until release is closed, when they are set
	entered chan struct{}
	release chan struct{}
}

// newStreamStore returns a streamStore whose execution exec-1 runs on session sess-1 at generation 2 under epoch 3, with no receipt yet
func newStreamStore(steps ...streamStep) *streamStore {
	return &streamStore{steps: steps, keys: map[int64]string{}, results: map[int64]string{}, epoch: 3, session: "sess-1",
		origin: "sess-1", record: workers.Record{Execution: "exec-1", Session: "sess-1", Kind: workers.KindCompute, Epoch: 3, Generation: 2,
			Status: workers.StatusRunning}}
}

// streamOpening returns the opening of exec-1 on sess-1 at generation 2
func streamOpening() workers.Opening {
	return workers.Opening{Execution: "exec-1", Session: "sess-1", Generation: 2, Proof: streamProof, Process: "proc-key"}
}

// openStream opens the stream of exec-1 on a new streamStore that answers with steps
func openStream(t *testing.T, steps ...streamStep) (*workers.Stream, *streamStore) {
	t.Helper()
	store := newStreamStore(steps...)
	stream, err := workers.NewStream(t.Context(), store, streamOpening())
	if err != nil {
		t.Fatalf("NewStream = %v, want a stream", err)
	}
	return stream, store
}

// streamAt returns the coordinates of a write of exec-1 at generation 2
func streamAt(epoch authority.Epoch, session string, sequence int64) workers.Ident {
	return workers.Ident{Epoch: epoch, Execution: "exec-1", Session: session, Generation: 2, Sequence: sequence}
}

// attempt runs one attempt of a write the way the receipt transaction runs it, after the next step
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
		return "", fault.Refuse(fault.ReasonStaleEpoch, "epoch", "another epoch owns the execution")
	}
	key := call.operation + " " + call.payload
	if stored, ok := s.keys[call.at.Sequence]; ok {
		if stored != key {
			return "", fault.Refuse(fault.ReasonAdmissionConflict, "sequence", "another payload was written at this place")
		}
	} else {
		if call.at.Sequence != s.last+1 {
			return "", fault.Refuse(fault.ReasonInvalidParams, "sequence", "a receipt follows the last one of its stream by 1")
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

// answer returns the result the store records for a new write: the worker assignment of a publication, which moves the execution onto
// the child its payload names, the reservation of a child.reserve under its claim, and the operation and place of any other write
func (s *streamStore) answer(call streamCall) (string, error) {
	switch call.operation {
	case workers.OpCompressionPublish:
		var payload struct {
			Child string `json:"child_session_id"`
		}
		if err := json.Unmarshal([]byte(call.payload), &payload); err != nil || payload.Child == "" {
			return "", fault.Refuse(fault.ReasonInvalidParams, "child_session_id", "the publication names no child")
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

// writes returns every attempt of a write the store took, in order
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

// places returns the place of every attempt of a write the store took, in order
func (s *streamStore) places() []int64 {
	var out []int64
	for _, call := range s.writes() {
		out = append(out, call.at.Sequence)
	}
	return out
}

// callsOf returns the calls the store took at the entry point, in order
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

// TestStreamOpensOnTheVerifiedExecution checks the open: the claim check with the proof at the session and generation of the opening,
// then the claim origin, and a stream that writes under the epoch that owns the execution from the place after its last receipt. A
// refused claim check passes through, a terminal execution is stale_generation, and a record that differs from the opening or fails its
// check is a permanent store failure that carries no refusal. An execution with an unknown outcome opens, for Adopt to move.
func TestStreamOpensOnTheVerifiedExecution(t *testing.T) {
	store := newStreamStore()
	store.record.Epoch, store.record.Sequence, store.origin = 7, 4, "sess-0"
	stream, err := workers.NewStream(t.Context(), store, streamOpening())
	if err != nil {
		t.Fatalf("NewStream = %v, want a stream", err)
	}
	if got, want := stream.At(), (workers.Ident{Epoch: 7, Execution: "exec-1", Session: "sess-1", Generation: 2, Sequence: 5}); got != want {
		t.Errorf("At = %+v, want %+v", got, want)
	}
	if got := stream.Origin(); got != "sess-0" {
		t.Errorf("Origin = %q, want sess-0, the session ClaimOrigin answered", got)
	}
	want := []streamCall{
		{entry: "verify", at: workers.Ident{Execution: "exec-1", Session: "sess-1", Generation: 2}, payload: streamProof},
		{entry: "origin", at: workers.Ident{Execution: "exec-1", Session: "sess-1"}},
	}
	if got := store.calls; !slices.Equal(got, want) {
		t.Errorf("the open made %+v, want %+v", got, want)
	}
	for _, c := range []struct {
		name   string
		change func(*streamStore)
		kind   error
	}{
		{"a refused claim check", func(s *streamStore) { s.verified = &fault.ProofRejected{Entity: "execution", ID: "exec-1"} },
			fault.ErrProofRejected},
		{"a terminal execution", func(s *streamStore) { s.record.Status = workers.StatusTerminal }, fault.ErrStaleGeneration},
		{"a record of another session", func(s *streamStore) { s.record.Session = "sess-9" }, fault.ErrPermanent},
		{"a record of another generation", func(s *streamStore) { s.record.Generation = 5 }, fault.ErrPermanent},
		{"a record that fails its check", func(s *streamStore) { s.record.Sequence = -1 }, fault.ErrPermanent},
	} {
		store := newStreamStore()
		c.change(store)
		_, err := workers.NewStream(t.Context(), store, streamOpening())
		if !errors.Is(err, c.kind) {
			t.Errorf("%s: NewStream = %v, want %v", c.name, err, c.kind)
		}
		if c.kind == fault.ErrPermanent && !fault.StoreFailure(err) {
			t.Errorf("%s: NewStream = %v, which a settlement does not take for a store failure", c.name, err)
		}
	}
	store = newStreamStore()
	store.record.Status = workers.StatusUnknown
	if _, err := workers.NewStream(t.Context(), store, streamOpening()); err != nil {
		t.Errorf("an execution with an unknown outcome: NewStream = %v, want a stream that Adopt can move", err)
	}
}

// TestStreamSendsWritesInOrder checks that writes go one after another at the places 1, 2 and 3 under the epoch, on the session and at
// the generation of the stream, each payload as sent, and that the typed verbs write through the stream.
func TestStreamSendsWritesInOrder(t *testing.T) {
	stream, store := openStream(t)
	ctx := t.Context()
	first, err := stream.Persist(ctx, workers.OpTitleSource, json.RawMessage(`{ "source" : "user" }`))
	if err != nil || string(first) != `{"operation":"session.title_source","sequence":1,"value":null}` {
		t.Fatalf("Persist = %s, %v, want the stored result of place 1", first, err)
	}
	if err := workers.TouchActivity(ctx, stream, workers.Activity{}); err != nil {
		t.Fatalf("TouchActivity on the stream = %v", err)
	}
	if err := workers.ClearActivity(ctx, stream); err != nil {
		t.Fatalf("ClearActivity on the stream = %v", err)
	}
	want := []streamCall{
		{entry: "persist", at: streamAt(3, "sess-1", 1), operation: workers.OpTitleSource, payload: `{ "source" : "user" }`},
		{entry: "persist", at: streamAt(3, "sess-1", 2), operation: workers.OpActivity,
			payload: `{"description":null,"provenance":null,"ts":null}`},
		{entry: "persist", at: streamAt(3, "sess-1", 3), operation: workers.OpActivityClear, payload: `{}`},
	}
	if got := store.writes(); !slices.Equal(got, want) {
		t.Errorf("the writes went as %+v, want %+v", got, want)
	}
	if got := stream.At(); got != streamAt(3, "sess-1", 4) {
		t.Errorf("At after three writes = %+v, want place 4", got)
	}
	if err := stream.Flush(ctx); err != nil {
		t.Errorf("Flush after three landed writes = %v, want nil", err)
	}
	if result, err := stream.Retry(ctx); result != nil || err != nil {
		t.Errorf("Retry with nothing pending = %s, %v, want nil and nil", result, err)
	}
}

// TestStreamRoutesLedgerAndChildWrites checks the three entry points: a ledger operation goes to the ledger with the process of the
// stream, a child.reserve sent through Persist reserves under the claim of the opening, which allows no child when it is zero, and
// ReserveChild reserves under the claim it is given and reads the reservation back. An unreadable reservation is a permanent failure.
func TestStreamRoutesLedgerAndChildWrites(t *testing.T) {
	stream, store := openStream(t)
	ctx := t.Context()
	if err := workers.WithdrawDelegation(ctx, stream, "deleg-1"); err != nil {
		t.Fatalf("WithdrawDelegation on the stream = %v", err)
	}
	refused, err := stream.Persist(ctx, workers.OpChildReserve, json.RawMessage(`{"secret":"0123456789abcdef0123"}`))
	if err != nil || string(refused) != `{"refused":"delegation_depth_exceeded"}` {
		t.Fatalf("child.reserve through Persist = %s, %v, want the depth refusal of a zero claim", refused, err)
	}
	claim := workers.ChildClaim{Profile: "pr", PID: 42, Birth: 1.5, Principal: "local:proc-key", Subagent: "sub-1", Children: 2, Depth: 1}
	reservation, err := stream.ReserveChild(ctx, "fedcba9876543210fedc", claim)
	if child := (workers.Child{Session: "sess-child", Execution: "exec-1/child:00000000000000aa"}); err != nil || reservation.Refused != "" ||
		reservation.Child == nil || *reservation.Child != child {
		t.Fatalf("ReserveChild = %+v, %v, want the child %+v", reservation, err, child)
	}
	want := []streamCall{
		{entry: "ledger", at: streamAt(3, "sess-1", 1), operation: workers.OpDelegationUnscheduled, payload: `{"delegation_id":"deleg-1"}`,
			process: workers.Process{Key: "proc-key"}},
		{entry: "reserve", at: streamAt(3, "sess-1", 2), operation: workers.OpChildReserve, payload: `{"secret":"0123456789abcdef0123"}`},
		{entry: "reserve", at: streamAt(3, "sess-1", 3), operation: workers.OpChildReserve, payload: `{"secret":"fedcba9876543210fedc"}`,
			claim: claim},
	}
	if got := store.writes(); !slices.Equal(got, want) {
		t.Errorf("the writes went as %+v, want %+v", got, want)
	}
	store.reserved = `{}`
	if _, err := stream.ReserveChild(ctx, "fedcba9876543210fedd", claim); !errors.Is(err, fault.ErrPermanent) {
		t.Errorf("a reservation with neither a child nor a code: ReserveChild = %v, want a permanent store failure", err)
	}
	if err := stream.Flush(ctx); err != nil {
		t.Errorf("Flush after a reservation that landed and could not be read = %v, want nil, since the write landed", err)
	}
}

// TestStreamFailureIsSticky checks that a refused write answers its refusal, keeps its entry pending at its place, and stops the stream:
// later writes and Flush answer Stopped with that refusal and send nothing, until Retry sends the same entry again and it lands.
func TestStreamFailureIsSticky(t *testing.T) {
	refusal := &fault.Stale{Kind: fault.StaleGeneration, Entity: "worker_execution", ID: "exec-1"}
	stream, store := openStream(t, streamStep{err: refusal}, streamStep{})
	ctx := t.Context()
	_, err := stream.Persist(ctx, workers.OpTitleSource, json.RawMessage(`{"source":"llm"}`))
	if _, stopped := errors.AsType[*workers.Stopped](err); stopped || !errors.Is(err, fault.ErrStaleGeneration) {
		t.Fatalf("the refused write = %v, want its stale_generation refusal itself", err)
	}
	_, err = stream.Persist(ctx, workers.OpTitleSource, json.RawMessage(`{"source":"user"}`))
	if stopped, ok := errors.AsType[*workers.Stopped](err); !ok || stopped.Err != error(refusal) || !errors.Is(err, fault.ErrStaleGeneration) {
		t.Errorf("a write after the refusal = %v, want Stopped with the refusal", err)
	}
	if err := workers.ClearActivity(ctx, stream); !errors.Is(err, fault.ErrStaleGeneration) {
		t.Errorf("a typed verb after the refusal = %v, want Stopped with the refusal", err)
	}
	if _, stopped := errors.AsType[*workers.Stopped](stream.Flush(ctx)); !stopped {
		t.Errorf("Flush after the refusal = %v, want Stopped", stream.Flush(ctx))
	}
	if got := store.places(); !slices.Equal(got, []int64{1}) || stream.At().Sequence != 1 {
		t.Errorf("after the refusal the store took places %v and the stream is at %d, want only place 1, still pending", got,
			stream.At().Sequence)
	}
	result, err := stream.Retry(ctx)
	if err != nil || string(result) != `{"operation":"session.title_source","sequence":1,"value":null}` {
		t.Fatalf("Retry = %s, %v, want the stored result of the refused write", result, err)
	}
	if _, err := stream.Persist(ctx, workers.OpTitleSource, json.RawMessage(`{"source":"user"}`)); err != nil {
		t.Fatalf("a write after the retry = %v, want it sent", err)
	}
	writes := store.writes()
	if len(writes) != 3 || writes[1] != writes[0] || writes[2].at.Sequence != 2 || writes[2].payload != `{"source":"user"}` {
		t.Errorf("the writes went as %+v, want the refused write twice at place 1, then the next at place 2", writes)
	}
}

// TestStreamKeepsThePendingEntry checks the entry a failed write keeps: the bytes the caller sent go again, though the caller changed
// them afterwards, and a write that committed before its answer failed replays its receipt at its place, so it lands once and the next
// write follows it.
func TestStreamKeepsThePendingEntry(t *testing.T) {
	ctx := t.Context()
	stream, store := openStream(t, streamStep{err: fault.Refuse(fault.ReasonStaleGeneration, "", "")}, streamStep{})
	payload := []byte(`{"content":"frozen"}`)
	if _, err := stream.Persist(ctx, workers.OpUserContent, payload); err == nil {
		t.Fatal("the refused write = nil, want its refusal")
	}
	copy(payload, `{"content":"change"}`)
	if _, err := stream.Retry(ctx); err != nil {
		t.Fatalf("Retry = %v", err)
	}
	if writes := store.writes(); len(writes) != 2 || writes[1].payload != `{"content":"frozen"}` || writes[1].at.Sequence != 1 {
		t.Errorf("the writes went as %+v, want the payload as first sent again at place 1", writes)
	}

	stream, store = openStream(t, streamStep{err: &fault.StoreError{Kind: fault.ErrPermanent}, lost: true}, streamStep{})
	if _, err := stream.Persist(ctx, workers.OpMainUsage, json.RawMessage(`{"input_tokens":10}`)); !errors.Is(err, fault.ErrPermanent) {
		t.Fatalf("a write whose answer failed = %v, want the permanent failure", err)
	}
	if _, err := stream.Retry(ctx); err != nil {
		t.Fatalf("Retry = %v", err)
	}
	if _, err := stream.Persist(ctx, workers.OpMainUsage, json.RawMessage(`{"input_tokens":20}`)); err != nil {
		t.Fatalf("the next write = %v", err)
	}
	writes := store.writes()
	if got := store.places(); !slices.Equal(got, []int64{1, 1, 2}) || writes[1].payload != `{"input_tokens":10}` ||
		writes[2].payload != `{"input_tokens":20}` || len(store.keys) != 2 {
		t.Errorf("the writes went as %+v with %d receipts, want the first one twice at place 1 and two receipts", writes, len(store.keys))
	}
}

// TestStreamResendsOnlyOnAnUnknownOutcome checks which failures send the same entry again: a write lock wait that gave up, a failing disk
// that may have committed the write and a full disk do, after ResendPause when the attempt failed at once, and a store that can't be
// reached does once an earlier attempt ended without a known outcome. A refusal, a permanent failure, a store that can't be reached on
// the first attempt, a replaced database and a lost summary lease end the sends at once.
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
		{"a write lock wait that gave up", []streamStep{{cost: time.Minute, err: contention}, {}}, nil, 2, time.Minute},
		{"a failing disk after the commit", []streamStep{{err: &fault.StoreError{Kind: fault.ErrTransient}, lost: true}, {}}, nil, 2,
			time.Second},
		{"a full disk", []streamStep{{err: &fault.StoreError{Kind: fault.ErrDiskFull}}, {}}, nil, 2, time.Second},
		{"a store that can't be reached after a wait that gave up",
			[]streamStep{{cost: time.Minute, err: contention}, {err: unreachable}, {}}, nil, 3, time.Minute + time.Second},
		{"a refusal", []streamStep{{err: fault.Refuse(fault.ReasonStaleEpoch, "epoch", "")}, {}}, fault.ErrStaleEpoch, 1, 0},
		{"a permanent failure", []streamStep{{err: &fault.StoreError{Kind: fault.ErrPermanent}}, {}}, fault.ErrPermanent, 1, 0},
		{"a store that can't be reached", []streamStep{{err: unreachable}, {}}, fault.ErrUnavailable, 1, 0},
		{"a replaced database", []streamStep{{err: &fault.StoreError{Kind: fault.ErrReplaced}}, {}}, fault.ErrReplaced, 1, 0},
		{"a lost summary lease", []streamStep{{err: fault.CompressionBusy("sess-1", "")}, {}}, fault.ErrCompressionBusy, 1, 0},
	}
	for _, c := range cases {
		synctest.Test(t, func(t *testing.T) {
			stream, store := openStream(t, c.steps...)
			start := time.Now()
			result, err := stream.Persist(t.Context(), workers.OpTitleSource, json.RawMessage(`{"source":"llm"}`))
			elapsed := time.Since(start)
			switch {
			case c.kind == nil && (err != nil || string(result) != `{"operation":"session.title_source","sequence":1,"value":null}`):
				t.Errorf("%s: Persist = %s, %v, want the stored result", c.name, result, err)
			case c.kind == nil && (len(store.keys) != 1 || stream.At().Sequence != 2):
				t.Errorf("%s: %d receipts with the stream at %d, want one receipt and place 2 next", c.name, len(store.keys), stream.At().Sequence)
			case c.kind != nil && !errors.Is(err, c.kind):
				t.Errorf("%s: Persist = %v, want %v", c.name, err, c.kind)
			}
			if places := store.places(); !slices.Equal(places, slices.Repeat([]int64{1}, c.attempts)) || elapsed != c.elapsed {
				t.Errorf("%s: %d attempts over %v, want %d at place 1 over %v", c.name, len(places), elapsed, c.attempts, c.elapsed)
			}
		})
	}
}

// TestStreamResendWindow pins the resend forecast with the cases of upstream's table: the same entry goes again while ResendWindow,
// counted from the first attempt, has room for another attempt as slow as the slowest so far, a store that can't be reached pauses
// ResendPause before each attempt, and an answer ends the sends at once. Waits that fail at once are paced by ResendPause, so the store
// is never asked in a loop. Once the sends end, the failure stands: Flush and later writes answer Stopped, nothing more is sent, and the
// entry keeps place 1.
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
		{"waits of 20 s", contention(20 * time.Second), contention(20 * time.Second), fault.ErrContention, 9, 180 * time.Second},
		{"waits of 75 s", contention(75 * time.Second), contention(75 * time.Second), fault.ErrContention, 2, 150 * time.Second},
		{"an unreachable store after a wait of 20 s", contention(20 * time.Second), unreachable, fault.ErrUnavailable, 142, 161 * time.Second},
		{"an unreachable store after a wait of 75 s", contention(75 * time.Second), unreachable, fault.ErrUnavailable, 32, 106 * time.Second},
		{"a refusal after a wait", contention(20 * time.Second), streamStep{err: fault.Refuse(fault.ReasonStaleGeneration, "", "")},
			fault.ErrStaleGeneration, 2, 20 * time.Second},
		{"a permanent failure after a wait", contention(20 * time.Second), streamStep{err: &fault.StoreError{Kind: fault.ErrPermanent}},
			fault.ErrPermanent, 2, 20 * time.Second},
		{"waits that fail at once", contention(0), contention(0), fault.ErrContention, 180, 180 * time.Second},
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
				t.Errorf("%s: %d attempts over %v, want %d at place 1 over %v", c.name, len(places), elapsed, c.attempts, c.elapsed)
			}
			if err := stream.Flush(t.Context()); !errors.Is(err, c.kind) {
				t.Errorf("%s: Flush = %v, want Stopped with %v", c.name, err, c.kind)
			} else if _, stopped := errors.AsType[*workers.Stopped](err); !stopped {
				t.Errorf("%s: Flush = %v, want Stopped", c.name, err)
			}
			if _, err := stream.Persist(t.Context(), workers.OpActivityClear, json.RawMessage(`{}`)); !errors.Is(err, c.kind) {
				t.Errorf("%s: a later write = %v, want Stopped with %v", c.name, err, c.kind)
			}
			if got := len(store.places()); got != c.attempts || stream.At().Sequence != 1 {
				t.Errorf("%s: %d attempts after the later write with the stream at %d, want %d and place 1", c.name, got, stream.At().Sequence,
					c.attempts)
			}
		})
	}
}

// TestStreamSendsAgainAWriteItsCallerLeft checks the one failure that does not stand: a write whose caller's context ended before the
// store saw it, or while the store ran it, goes again before the next write, and Flush sends it too. A write that committed while its
// caller left replays its receipt, so it lands once.
func TestStreamSendsAgainAWriteItsCallerLeft(t *testing.T) {
	stream, store := openStream(t)
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := stream.Persist(gone, workers.OpTitleSource, json.RawMessage(`{"source":"llm"}`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("a write whose context ended = %v, want context.Canceled", err)
	}
	if got := store.writes(); len(got) != 0 {
		t.Fatalf("the store took %+v from a write whose context ended, want nothing", got)
	}
	result, err := stream.Persist(t.Context(), workers.OpTitleSource, json.RawMessage(`{"source":"user"}`))
	if err != nil || string(result) != `{"operation":"session.title_source","sequence":2,"value":null}` {
		t.Fatalf("the next write = %s, %v, want its stored result at place 2", result, err)
	}

	leaving, leave := context.WithCancel(t.Context())
	store.steps = []streamStep{{during: leave, err: context.Canceled, lost: true}, {}}
	if _, err := stream.Persist(leaving, workers.OpEnd, json.RawMessage(`{"end_reason":"user_exit"}`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("a write whose caller left while the store ran it = %v, want context.Canceled", err)
	}
	if err := workers.ClearActivity(t.Context(), stream); err != nil {
		t.Fatalf("the next write = %v, want it sent after the left write", err)
	}

	gone, cancel = context.WithCancel(t.Context())
	cancel()
	if _, err := stream.Persist(gone, workers.OpActivityClear, json.RawMessage(`{}`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("a write whose context ended = %v, want context.Canceled", err)
	}
	if err := stream.Flush(t.Context()); err != nil {
		t.Fatalf("Flush = %v, want the left write sent and nil", err)
	}
	writes := store.writes()
	if got := store.places(); !slices.Equal(got, []int64{1, 2, 3, 3, 4, 5}) || writes[0].payload != `{"source":"llm"}` ||
		writes[1].payload != `{"source":"user"}` || writes[3] != writes[2] || writes[4].operation != workers.OpActivityClear {
		t.Errorf("the writes went as %+v, want each left write sent before the next one, once at its own place", writes)
	}
	if len(store.keys) != 5 || stream.At().Sequence != 6 {
		t.Errorf("%d receipts with the stream at %d, want 5 receipts and place 6 next", len(store.keys), stream.At().Sequence)
	}
}

// TestStreamPendingReceipt checks a stream with a write in flight: a call whose context ended while that write holds the stream answers
// ErrPendingReceipt and sends nothing, Flush does too, and a write with a live context waits its turn and takes the next place.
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
		t.Errorf("a write while another is in flight = %v, want ErrPendingReceipt", err)
	}
	if _, err := stream.ReserveChild(gone, "0123456789abcdef0123", workers.ChildClaim{}); !errors.Is(err, workers.ErrPendingReceipt) {
		t.Errorf("ReserveChild while a write is in flight = %v, want ErrPendingReceipt", err)
	}
	if _, err := stream.Retry(gone); !errors.Is(err, workers.ErrPendingReceipt) {
		t.Errorf("Retry while a write is in flight = %v, want ErrPendingReceipt", err)
	}
	if _, err := stream.Adopt(gone, 4); !errors.Is(err, workers.ErrPendingReceipt) {
		t.Errorf("Adopt while a write is in flight = %v, want ErrPendingReceipt", err)
	}
	if err := stream.Flush(gone); !errors.Is(err, workers.ErrPendingReceipt) {
		t.Errorf("Flush while a write is in flight = %v, want ErrPendingReceipt", err)
	}
	if got := stream.At(); got != streamAt(3, "sess-1", 1) {
		t.Errorf("At while the first write is in flight = %+v, want place 1", got)
	}
	second := make(chan error, 1)
	go func() {
		_, err := stream.Persist(t.Context(), workers.OpTitleSource, json.RawMessage(`{"source":"user"}`))
		second <- err
	}()
	close(store.release)
	if err := <-first; err != nil {
		t.Errorf("the write in flight = %v, want it landed", err)
	}
	if err := <-second; err != nil {
		t.Errorf("the write that waited = %v, want it landed", err)
	}
	writes := store.writes()
	if got := store.places(); !slices.Equal(got, []int64{1, 2}) || writes[0].payload != `{"source":"llm"}` ||
		writes[1].payload != `{"source":"user"}` || len(store.callsOf("adopt")) != 0 {
		t.Errorf("the writes went as %+v, want the write in flight at place 1 and the one that waited at place 2, and no adoption", writes)
	}
	if err := stream.Flush(t.Context()); err != nil {
		t.Errorf("Flush once both landed = %v, want nil", err)
	}
}

// TestStreamFollowsAPublication checks that a publication moves the stream onto the continuation its result records, so later writes
// address it while the origin stays, and that a publication result that moved the execution away from another session is a permanent
// failure that keeps the stream on its session and its place.
func TestStreamFollowsAPublication(t *testing.T) {
	stream, store := openStream(t)
	ctx := t.Context()
	if _, err := stream.Persist(ctx, workers.OpCompressionPublish, json.RawMessage(`{"child_session_id":"sess-2"}`)); err != nil {
		t.Fatalf("the publication = %v", err)
	}
	if got := stream.At(); got != streamAt(3, "sess-2", 2) {
		t.Errorf("At after the publication = %+v, want sess-2 at place 2", got)
	}
	published, err := workers.PublishCompressionChild(ctx, stream, workers.NewPublication("sess-3", "cli", nil))
	if err != nil || published.Parent != "sess-2" || published.Session != "sess-3" {
		t.Fatalf("PublishCompressionChild on the stream = %+v, %v, want a move from sess-2 to sess-3", published, err)
	}
	if err := workers.ClearActivity(ctx, stream); err != nil {
		t.Fatalf("a write after two publications = %v", err)
	}
	var sessions []string
	for _, write := range store.writes() {
		sessions = append(sessions, write.at.Session)
	}
	if !slices.Equal(sessions, []string{"sess-1", "sess-2", "sess-3"}) || stream.Origin() != "sess-1" {
		t.Errorf("the writes addressed %v with the origin %q, want sess-1, sess-2, sess-3 and the origin sess-1", sessions, stream.Origin())
	}
	store.parent = "sess-9"
	if _, err := stream.Persist(ctx, workers.OpCompressionPublish, json.RawMessage(`{"child_session_id":"sess-4"}`)); !errors.Is(err,
		fault.ErrPermanent) {
		t.Errorf("a publication that moved the execution away from sess-9 = %v, want a permanent store failure", err)
	}
	if got := stream.At(); got != streamAt(3, "sess-3", 4) {
		t.Errorf("At after the mismatched publication = %+v, want sess-3 at place 4, still pending", got)
	}
	if _, err := stream.Persist(ctx, workers.OpActivityClear, json.RawMessage(`{}`)); !errors.Is(err, fault.ErrPermanent) {
		t.Errorf("a write after the mismatched publication = %v, want Stopped with the failure", err)
	}
}

// TestStreamAdopt checks the adoption: a write that committed under the old epoch and lost its answer replays once under the new epoch,
// a pending publication that committed is adopted on the continuation PublicationTarget names and replays onto it, and the stream then
// writes on. An older epoch is refused before the store, and a refused adoption or a record that is not the adoption asked for leaves the
// stream as it was.
func TestStreamAdopt(t *testing.T) {
	ctx := t.Context()
	lost := streamStep{err: &fault.StoreError{Kind: fault.ErrPermanent}, lost: true}

	stream, store := openStream(t, lost, streamStep{})
	if _, err := stream.Persist(ctx, workers.OpMainUsage, json.RawMessage(`{"input_tokens":10}`)); !errors.Is(err, fault.ErrPermanent) {
		t.Fatalf("a write whose answer failed = %v, want the permanent failure", err)
	}
	record, err := stream.Adopt(ctx, 4)
	want := workers.Record{Execution: "exec-1", Session: "sess-1", Kind: workers.KindCompute, Epoch: 4, Generation: 2,
		Status: workers.StatusRunning, Sequence: 1}
	if err != nil || record != want {
		t.Fatalf("Adopt = %+v, %v, want %+v", record, err, want)
	}
	if _, err := stream.Persist(ctx, workers.OpMainUsage, json.RawMessage(`{"input_tokens":5}`)); err != nil {
		t.Fatalf("a write after the adoption = %v", err)
	}
	adopted := []streamCall{{entry: "adopt", at: workers.Ident{Epoch: 4, Execution: "exec-1", Session: "sess-1", Generation: 2},
		payload: streamProof}}
	writes := []streamCall{
		{entry: "persist", at: streamAt(3, "sess-1", 1), operation: workers.OpMainUsage, payload: `{"input_tokens":10}`},
		{entry: "persist", at: streamAt(4, "sess-1", 1), operation: workers.OpMainUsage, payload: `{"input_tokens":10}`},
		{entry: "persist", at: streamAt(4, "sess-1", 2), operation: workers.OpMainUsage, payload: `{"input_tokens":5}`},
	}
	if got := store.callsOf("adopt"); !slices.Equal(got, adopted) {
		t.Errorf("the adoption asked %+v, want %+v", got, adopted)
	}
	if got := store.writes(); !slices.Equal(got, writes) || len(store.keys) != 2 || len(store.callsOf("target")) != 0 {
		t.Errorf("the writes went as %+v with %d receipts, want %+v with 2 receipts and no publication read", got, len(store.keys), writes)
	}

	stream, store = openStream(t, lost, streamStep{})
	publication := `{"child_session_id":"sess-2"}`
	if _, err := stream.Persist(ctx, workers.OpCompressionPublish, json.RawMessage(publication)); !errors.Is(err, fault.ErrPermanent) {
		t.Fatalf("a publication whose answer failed = %v, want the permanent failure", err)
	}
	if got := stream.At(); got != streamAt(3, "sess-1", 1) {
		t.Fatalf("At after the publication whose answer failed = %+v, want sess-1 at place 1", got)
	}
	if record, err := stream.Adopt(ctx, 4); err != nil || record.Session != "sess-2" || record.Epoch != 4 {
		t.Fatalf("Adopt with a pending publication = %+v, %v, want the execution on sess-2 under epoch 4", record, err)
	}
	if got := stream.At(); got != streamAt(4, "sess-2", 2) {
		t.Errorf("At after the adoption = %+v, want sess-2 at place 2 under epoch 4", got)
	}
	targets := []streamCall{{entry: "target", at: streamAt(3, "sess-1", 1), operation: workers.OpCompressionPublish, payload: publication}}
	if got := store.callsOf("target"); !slices.Equal(got, targets) {
		t.Errorf("the publication read was %+v, want %+v", got, targets)
	}
	if got := store.callsOf("adopt"); len(got) != 1 || got[0].at.Session != "sess-2" {
		t.Errorf("the adoption asked %+v, want it on sess-2", got)
	}
	if err := workers.ClearActivity(ctx, stream); err != nil {
		t.Fatalf("a write after the adoption = %v", err)
	}
	if got := store.writes(); len(got) != 3 || got[1].at != streamAt(4, "sess-1", 1) || got[2].at != streamAt(4, "sess-2", 2) ||
		len(store.keys) != 2 {
		t.Errorf("the writes went as %+v, want the publication replayed at its own place and session under epoch 4, then sess-2", got)
	}

	stream, store = openStream(t)
	if _, err := stream.Persist(ctx, workers.OpActivityClear, json.RawMessage(`{}`)); err != nil {
		t.Fatalf("a write = %v", err)
	}
	if _, err := stream.Adopt(ctx, 4); err != nil || stream.At() != streamAt(4, "sess-1", 2) || len(store.writes()) != 1 {
		t.Errorf("Adopt with nothing pending = %v at %+v after %d attempts, want epoch 4 at place 2 and nothing sent", err, stream.At(),
			len(store.writes()))
	}
	if _, err := stream.Adopt(ctx, 2); !errors.Is(err, fault.ErrStaleEpoch) || len(store.callsOf("adopt")) != 1 {
		t.Errorf("Adopt under an older epoch = %v after %d adoptions, want stale_epoch before the store", err, len(store.callsOf("adopt")))
	}

	for _, c := range []struct {
		name   string
		change func(*workers.Record)
	}{
		{"a refused adoption", nil},
		{"another execution", func(r *workers.Record) { r.Execution = "exec-2" }},
		{"another generation", func(r *workers.Record) { r.Generation = 3 }},
		{"another epoch", func(r *workers.Record) { r.Epoch = 5 }},
		{"an execution that is not running", func(r *workers.Record) { r.Status = workers.StatusUnknown }},
		{"another session", func(r *workers.Record) { r.Session = "sess-9" }},
		{"another place", func(r *workers.Record) { r.Sequence = 7 }},
		{"a record that fails its check", func(r *workers.Record) { r.Kind = "remote" }},
	} {
		stream, store := openStream(t, streamStep{err: fault.Refuse(fault.ReasonStaleEpoch, "epoch", "")}, streamStep{})
		if _, err := stream.Persist(ctx, workers.OpActivityClear, json.RawMessage(`{}`)); !errors.Is(err, fault.ErrStaleEpoch) {
			t.Fatalf("%s: the refused write = %v", c.name, err)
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
			t.Errorf("%s: after the adoption a write = %v at %+v after %d attempts, want Stopped with the refusal under epoch 3 at place 1",
				c.name, err, stream.At(), len(store.writes()))
		}
	}
}

// TestStreamPayloadChecks checks the two payload checks before a write takes a place: text that is not JSON is refused and leaves the
// stream as it was, and a payload past MaxPayload is refused as a failure that stands, though it took no place, until Retry clears it.
func TestStreamPayloadChecks(t *testing.T) {
	stream, store := openStream(t)
	ctx := t.Context()
	invalid := fault.Refuse(fault.ReasonInvalidParams, "payload", "")
	for _, payload := range []json.RawMessage{json.RawMessage(`{"source":`), nil, json.RawMessage(`{"value":NaN}`)} {
		if _, err := stream.Persist(ctx, workers.OpTitleSource, payload); !errors.Is(err, invalid) {
			t.Errorf("Persist of %q = %v, want invalid_params for payload", payload, err)
		}
	}
	if err := stream.Flush(ctx); err != nil {
		t.Errorf("Flush after payloads that are not JSON = %v, want nil, since nothing stands", err)
	}
	large := json.RawMessage(`{"text":"` + strings.Repeat("x", workers.MaxPayload) + `"}`)
	_, err := stream.Persist(ctx, workers.OpTitleSource, large)
	if _, stopped := errors.AsType[*workers.Stopped](err); stopped || !errors.Is(err, invalid) {
		t.Errorf("Persist past MaxPayload = %v, want invalid_params for payload", err)
	}
	if err := stream.Flush(ctx); !errors.Is(err, invalid) {
		t.Errorf("Flush after the payload past MaxPayload = %v, want Stopped with the refusal", err)
	}
	if _, err := stream.Persist(ctx, workers.OpActivityClear, json.RawMessage(`{}`)); !errors.Is(err, invalid) {
		t.Errorf("a write after the payload past MaxPayload = %v, want Stopped with the refusal", err)
	}
	if got := store.writes(); len(got) != 0 || stream.At().Sequence != 1 {
		t.Errorf("the store took %+v with the stream at %d, want nothing and place 1", got, stream.At().Sequence)
	}
	if result, err := stream.Retry(ctx); result != nil || err != nil {
		t.Errorf("Retry = %s, %v, want nil and nil, which clears the failure", result, err)
	}
	if _, err := stream.Persist(ctx, workers.OpActivityClear, json.RawMessage(`{}`)); err != nil {
		t.Errorf("a write after Retry = %v, want it sent", err)
	}
	if got := store.places(); !slices.Equal(got, []int64{1}) {
		t.Errorf("the store took places %v, want place 1", got)
	}
}
