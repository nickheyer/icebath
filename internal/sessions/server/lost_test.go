package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// ledgered is a mock store backed by preset unknown admissions, compression chains, and epochs.
type ledgered struct {
	sessions.Store
	chains    map[string][]string
	delegates map[string][]string
	ledger    *lostLedger
}

func (l *ledgered) Stores() map[string]sessions.Store { return map[string]sessions.Store{"sqlite": l} }

func (l *ledgered) Ledger() authority.Admissions { return l.ledger }

func (l *ledgered) Epochs() authority.Epochs { return l.ledger.epochs }

func (l *ledgered) Bindings() authority.Bindings { return nil }

func (l *ledgered) Runtime() authority.Runtime { return nil }

func (l *ledgered) Get(_ context.Context, id string) (*sessionsv1.Session, error) {
	return &sessionsv1.Session{Id: id, Profile: "default"}, nil
}

func (l *ledgered) Tip(_ context.Context, id string) (string, error) { return id, nil }

func (l *ledgered) Delegates(_ context.Context, id string) ([]string, error) {
	return slices.Clone(l.delegates[id]), nil
}

func (l *ledgered) Lineage(_ context.Context, id string) ([]string, error) {
	return slices.Clone(l.chains[id]), nil
}

func (l *ledgered) Resolve(_ context.Context, profile, ref string) (*sessionsv1.Session, error) {
	return &sessionsv1.Session{Id: ref, Profile: profile}, nil
}

// resolution records a committed ResolveUnknown call.
type resolution struct {
	epoch      authority.Epoch
	admission  string
	generation authority.Generation
	notice     string
	captured   *authority.CapturedResult
}

// lostLedger mocks authority.Admissions for testing Lost and Discard flows.
type lostLedger struct {
	authority.Admissions
	epochs   *lostEpochs
	unknown  []authority.Admission
	refusals map[string][]error
	resolved []resolution
}

func (l *lostLedger) ListUnknown(context.Context) ([]authority.Admission, error) {
	return slices.Clone(l.unknown), nil
}

func (l *lostLedger) ResolveUnknown(_ context.Context, epoch authority.Epoch, admission string, generation authority.Generation, notice string,
	captured *authority.CapturedResult) (authority.Admission, error) {
	if epoch != l.epochs.live {
		return authority.Admission{}, &fault.Stale{Kind: fault.StaleEpoch, Entity: "epoch", ID: epoch.String()}
	}
	if queued := l.refusals[admission]; len(queued) > 0 {
		l.refusals[admission] = queued[1:]
		return authority.Admission{}, queued[0]
	}
	l.resolved = append(l.resolved, resolution{epoch: epoch, admission: admission, generation: generation, notice: notice, captured: captured})
	l.unknown = slices.DeleteFunc(l.unknown, func(turn authority.Admission) bool { return turn.ID == admission })
	return authority.Admission{ID: admission, Status: authority.AdmissionTerminal, Outcome: authority.OutcomeInterrupted, Generation: generation},
		nil
}

// lostEpochs mocks authority.Epochs, replaying any stale epochs in held before returning live.
type lostEpochs struct {
	live  authority.Epoch
	held  []authority.Epoch
	begun []string
}

func (e *lostEpochs) CurrentEpoch(context.Context) (authority.Epoch, bool, error) {
	if len(e.held) > 0 {
		epoch := e.held[0]
		e.held = e.held[1:]
		return epoch, true, nil
	}
	return e.live, e.live != 0, nil
}

func (e *lostEpochs) BeginEpoch(_ context.Context, run string) (authority.Epoch, error) {
	e.live++
	e.begun = append(e.begun, run)
	return e.live, nil
}

// lostPayload decodes a JSON object string into *jsonx.Object for test fixtures.
func lostPayload(t *testing.T, text string) *jsonx.Object {
	t.Helper()
	value, err := jsonx.DecodeLoose([]byte(text))
	payload, ok := value.(*jsonx.Object)
	if err != nil || !ok {
		t.Fatalf("payload %s is not a JSON object: %v", text, err)
	}
	return payload
}

// lostTurn builds an unknown-status Admission fixture.
func lostTurn(t *testing.T, id string, seq int64, session string, generation authority.Generation) authority.Admission {
	return authority.Admission{Seq: seq, ID: id, Request: "req-" + id, Principal: authority.PrincipalLocal.With("proc"), Session: session,
		Payload: lostPayload(t, `{"text":"message `+id+`"}`), Intent: authority.IntentQueue, Status: authority.AdmissionUnknown, OwnerEpoch: 3,
		Generation: generation, Created: time.Unix(1_700_000_000+seq, 0), Started: time.Unix(1_700_000_100+seq, 0), Attempts: 1}
}

// lostStore builds a ledgered mock store with compression chain [s0, s1, s2] and live epoch 5.
func lostStore(turns ...authority.Admission) *ledgered {
	chain := []string{"s0", "s1", "s2"}
	return &ledgered{chains: map[string][]string{"s0": chain, "s1": chain, "s2": chain},
		ledger: &lostLedger{epochs: &lostEpochs{live: 5}, unknown: turns, refusals: map[string][]error{}}}
}

// turnIDs extracts admission IDs in slice order.
func turnIDs(turns []authority.Admission) []string {
	out := make([]string, len(turns))
	for i, turn := range turns {
		out[i] = turn.ID
	}
	return out
}

// lostService creates a session service backed by store for the default profile.
func lostService(t *testing.T, store *ledgered) *service {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	host := sessions.New(cfg, nil)
	host.Register(store)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return &service{config: cfg, sessions: host}
}

// Verify that LostTurns returns unknown admissions across the session's compression chain in sequence order
// and excludes unrelated conversations.
func TestLostListsTheTurnsCutShortInTheConversation(t *testing.T) {
	store := lostStore(lostTurn(t, "other", 1, "elsewhere", 9), lostTurn(t, "mid", 2, "s1", 4), lostTurn(t, "root", 3, "s0", 2),
		lostTurn(t, "tip", 4, "s2", 6), lostTurn(t, "lone", 5, "single", 1))
	for _, tc := range []struct {
		session string
		want    []string
	}{
		{"s1", []string{"mid", "root", "tip"}},
		{"s0", []string{"mid", "root", "tip"}},
		{"s2", []string{"mid", "root", "tip"}},
		{"single", []string{"lone"}},
		{"elsewhere", []string{"other"}},
		{"quiet", []string{}},
	} {
		lost, err := LostTurns(t.Context(), store, tc.session)
		if err != nil {
			t.Fatal(err)
		}
		if got := turnIDs(lost); !slices.Equal(got, tc.want) {
			t.Errorf("LostTurns(%s) listed %v, want %v", tc.session, got, tc.want)
		}
	}
}

// Verify that Lost populates every admission field including zero/empty defaults for unset columns.
func TestLostCarriesEveryColumnOfTheRow(t *testing.T) {
	const stored = `{"media":[],"n":2,"surface_v1":{"client":"app-1"},"text":"héllo"}`
	created, started := time.Unix(1_700_000_000, 0), time.Unix(1_700_000_060, 0)
	full := authority.Admission{Seq: 7, ID: "adm-1", Request: "req-1", Principal: authority.PrincipalAPI.With("key-1"), Session: "s1",
		Payload: lostPayload(t, stored), Intent: authority.IntentSteer, Status: authority.AdmissionUnknown, OwnerEpoch: 3, Generation: 4,
		Created: created, Started: started, Attempts: 2}
	bare := authority.Admission{Seq: 8, ID: "adm-2", Request: "req-2", Principal: authority.CronPrincipal, Session: "s1",
		Payload: lostPayload(t, `{}`), Intent: authority.IntentQueue, Status: authority.AdmissionUnknown, Created: created}
	response, err := lostService(t, lostStore(full, bare)).Lost(t.Context(), &sessionsv1.LostRequest{Session: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if response.GetSessionId() != "s1" || len(response.GetAdmissions()) != 2 {
		t.Fatalf("Lost = (%q, %d admissions), want (s1, 2)", response.GetSessionId(), len(response.GetAdmissions()))
	}
	got := response.GetAdmissions()[0]
	if got.GetId() != "adm-1" || got.GetSessionId() != "s1" || got.GetText() != "héllo" || got.GetStatus() != "unknown" ||
		!got.GetCreated().AsTime().Equal(created) || !got.GetStarted().AsTime().Equal(started) || got.GetAttempts() != 2 ||
		got.GetPrincipalId() != "api:key-1" || got.GetRequestId() != "req-1" || got.GetIntent() != "steer" || got.GetOutcome() != "" ||
		got.GetOwnerEpoch() != 3 || got.GetGeneration() != 4 || got.GetPayload() != stored {
		t.Errorf("full row = %v", got)
	}
	empty := response.GetAdmissions()[1]
	if empty.GetId() != "adm-2" || empty.GetText() != "" || empty.GetPrincipalId() != "cron-owner" || empty.GetIntent() != "queue" ||
		empty.GetOwnerEpoch() != 0 || empty.GetGeneration() != 0 || empty.GetStarted() != nil || empty.GetAttempts() != 0 ||
		empty.GetPayload() != "{}" || !empty.GetCreated().AsTime().Equal(created) {
		t.Errorf("bare row = %v", empty)
	}
}

// Verify inputText extracts text from payload.text or native_text_v1.event.text, returning "" for non-string values.
func TestLostReadsTheTextAPersonSent(t *testing.T) {
	for _, tc := range []struct {
		payload, want string
	}{
		{`{"text":"plain"}`, "plain"},
		{`{"native_text_v1":{"event":{"text":"summarise the logs"}}}`, "summarise the logs"},
		{`{"native_text_v1":{"event":{"text":"from the chat"}},"text":null}`, "from the chat"},
		{`{"native_text_v1":{"event":{"text":"from the chat"}},"text":"typed"}`, "typed"},
		{`{"native_text_v1":{"event":{"text":"from the chat"}},"text":["part"]}`, ""},
		{`{"text":7}`, ""},
		{`{"native_text_v1":{"text":"flat"}}`, ""},
		{`{"native_text_v1":{"event":{"text":3}}}`, ""},
		{`{"native_text_v1":"not an object"}`, ""},
		{`{"native_text_v1":{"event":"not an object"}}`, ""},
		{`{}`, ""},
	} {
		if got := inputText(lostPayload(t, tc.payload)); got != tc.want {
			t.Errorf("inputText(%s) = %q, want %q", tc.payload, got, tc.want)
		}
	}
}

// Verify that DiscardTurns with no IDs resolves all lost turns in the chain and is idempotent on repeat calls.
func TestDiscardEndsEveryLostTurnOfTheConversation(t *testing.T) {
	store := lostStore(lostTurn(t, "other", 1, "elsewhere", 9), lostTurn(t, "mid", 2, "s1", 4), lostTurn(t, "root", 3, "s0", 2))
	discarded, err := DiscardTurns(t.Context(), store, "s1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(discarded, []string{"mid", "root"}) {
		t.Fatalf("discarded = %v, want [mid root]", discarded)
	}
	want := []resolution{{epoch: 5, admission: "mid", generation: 4}, {epoch: 5, admission: "root", generation: 2}}
	if !slices.Equal(store.ledger.resolved, want) {
		t.Fatalf("resolved = %+v, want %+v", store.ledger.resolved, want)
	}
	if left := turnIDs(store.ledger.unknown); !slices.Equal(left, []string{"other"}) {
		t.Errorf("remaining unknown = %v, want [other]", left)
	}
	if len(store.ledger.epochs.begun) != 0 {
		t.Errorf("unexpectedly began epochs %v while holding live epoch", store.ledger.epochs.begun)
	}
	again, err := DiscardTurns(t.Context(), store, "s1", nil)
	if err != nil || len(again) != 0 || len(store.ledger.resolved) != 2 {
		t.Errorf("second discard = (%v, %v), want empty", again, err)
	}
}

// Verify that DiscardTurns with explicit IDs resolves only those turns (deduplicated, in sequence order).
func TestDiscardEndsTheNamedTurnsOnly(t *testing.T) {
	store := lostStore(lostTurn(t, "a", 1, "s1", 1), lostTurn(t, "b", 2, "s1", 2), lostTurn(t, "c", 3, "s2", 3))
	discarded, err := DiscardTurns(t.Context(), store, "s1", []string{"c", "a", "c"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(discarded, []string{"a", "c"}) {
		t.Fatalf("discarded = %v, want [a c]", discarded)
	}
	want := []resolution{{epoch: 5, admission: "a", generation: 1}, {epoch: 5, admission: "c", generation: 3}}
	if !slices.Equal(store.ledger.resolved, want) {
		t.Fatalf("resolved = %+v, want %+v", store.ledger.resolved, want)
	}
	if left := turnIDs(store.ledger.unknown); !slices.Equal(left, []string{"b"}) {
		t.Errorf("remaining unknown = %v, want [b]", left)
	}
}

// Verify that DiscardTurns rejects unknown or cross-conversation turn IDs with NotFound before resolving anything.
func TestDiscardRefusesAnIDThatIsNotLost(t *testing.T) {
	for _, tc := range []struct {
		ids  []string
		text string
	}{
		{[]string{"a", "gone"}, `"gone" is not a lost message in this session.`},
		{[]string{"gone", "a", "other", "gone"}, `"gone" and "other" are not lost messages in this session.`},
		{[]string{""}, `"" is not a lost message in this session.`},
	} {
		store := lostStore(lostTurn(t, "a", 1, "s1", 1), lostTurn(t, "other", 2, "elsewhere", 1))
		discarded, err := DiscardTurns(t.Context(), store, "s1", tc.ids)
		if err == nil || err.Error() != tc.text {
			t.Fatalf("DiscardTurns(%v): err = %v, want %q", tc.ids, err, tc.text)
		}
		if !errors.Is(err, fault.ErrNotFound) || !errors.Is(err, &fault.NotFound{Entity: "admission"}) || connect.CodeOf(err) != connect.CodeNotFound {
			t.Errorf("DiscardTurns(%v): err = %v, want admission NotFound", tc.ids, err)
		}
		if len(discarded) != 0 || len(store.ledger.resolved) != 0 || len(store.ledger.unknown) != 2 {
			t.Errorf("DiscardTurns(%v) mutated store: resolved=%v", tc.ids, store.ledger.resolved)
		}
	}
}

// Verify epoch lifecycle during discard: begins an epoch when none exists, retries stale epochs up to discardTries.
func TestDiscardFencesWithTheLiveEpoch(t *testing.T) {
	store := lostStore(lostTurn(t, "a", 1, "s1", 1))
	store.ledger.epochs.live = 0
	if _, err := DiscardTurns(t.Context(), store, "s1", nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(store.ledger.epochs.begun, []string{instance}) || len(store.ledger.resolved) != 1 || store.ledger.resolved[0].epoch != 1 {
		t.Errorf("no-epoch discard: begun=%v resolved=%+v, want begun=[%s] epoch=1",
			store.ledger.epochs.begun, store.ledger.resolved, instance)
	}

	store = lostStore(lostTurn(t, "a", 1, "s1", 1))
	store.ledger.epochs.held = []authority.Epoch{4}
	if _, err := DiscardTurns(t.Context(), store, "s1", nil); err != nil {
		t.Fatal(err)
	}
	if len(store.ledger.resolved) != 1 || store.ledger.resolved[0].epoch != 5 || len(store.ledger.epochs.begun) != 0 {
		t.Errorf("stale-epoch retry: resolved=%+v, want epoch 5", store.ledger.resolved)
	}

	store = lostStore(lostTurn(t, "a", 1, "s1", 1))
	store.ledger.epochs.held = slices.Repeat([]authority.Epoch{4}, discardTries)
	discarded, err := DiscardTurns(t.Context(), store, "s1", nil)
	if !errors.Is(err, fault.ErrStaleEpoch) || len(discarded) != 0 || len(store.ledger.resolved) != 0 {
		t.Errorf("exhausted retries: discarded=%v err=%v, want ErrStaleEpoch and nothing resolved", discarded, err)
	}
	if len(store.ledger.epochs.held) != 0 {
		t.Errorf("epoch attempts = %d, want %d", discardTries-len(store.ledger.epochs.held), discardTries)
	}
}

// Verify single-turn vs multi-turn error handling: refusals skip to later turns, store errors abort,
// and partial failures report discarded and remaining IDs while preserving the first error's Connect code and details.
func TestDiscardReportsTheTurnsLeftLost(t *testing.T) {
	busy := fault.Refuse(fault.ReasonSessionBusy, "session_id", "another turn of the conversation is running")

	store := lostStore(lostTurn(t, "a", 1, "s1", 1), lostTurn(t, "b", 2, "s1", 2))
	store.ledger.refusals["a"] = []error{busy}
	discarded, err := DiscardTurns(t.Context(), store, "s1", []string{"a"})
	if _, named := errors.AsType[*unfinished](err); named || err != busy || len(discarded) != 0 || len(store.ledger.resolved) != 0 {
		t.Errorf("single refused turn: discarded=%v err=%v, want direct refusal", discarded, err)
	}

	store = lostStore(lostTurn(t, "a", 1, "s1", 1), lostTurn(t, "b", 2, "s1", 2), lostTurn(t, "c", 3, "s1", 3))
	store.ledger.refusals["a"] = []error{busy}
	store.ledger.refusals["c"] = []error{fault.Refuse(fault.ReasonStaleGeneration, "generation", "the turn is not unknown at this generation")}
	discarded, err = DiscardTurns(t.Context(), store, "s1", nil)
	want := "Discarded b, but a and c were not discarded. " + busy.Error()
	if err == nil || err.Error() != want || !errors.Is(err, busy) {
		t.Fatalf("partial refusal: err = %v, want %q", err, want)
	}
	if !slices.Equal(discarded, []string{"b"}) || !slices.Equal(turnIDs(store.ledger.unknown), []string{"a", "c"}) {
		t.Errorf("partial refusal: discarded=%v unknown=%v, want [b] and [a c]", discarded, turnIDs(store.ledger.unknown))
	}

	store = lostStore(lostTurn(t, "a", 1, "s1", 1), lostTurn(t, "b", 2, "s1", 2))
	store.ledger.refusals["a"] = []error{busy}
	store.ledger.refusals["b"] = []error{busy}
	discarded, err = DiscardTurns(t.Context(), store, "s1", nil)
	if want := "a and b were not discarded. " + busy.Error(); err == nil || err.Error() != want || len(discarded) != 0 {
		t.Errorf("all refused: discarded=%v err=%v, want %q", discarded, err, want)
	}

	store = lostStore(lostTurn(t, "a", 1, "s1", 1), lostTurn(t, "b", 2, "s1", 2), lostTurn(t, "c", 3, "s1", 3))
	store.ledger.refusals["b"] = []error{fault.ErrTransient}
	discarded, err = DiscardTurns(t.Context(), store, "s1", nil)
	want = "Discarded a, but b and c were not discarded. " + strs.Sentence(fault.ErrTransient.Error())
	if err == nil || err.Error() != want || !errors.Is(err, fault.ErrTransient) {
		t.Fatalf("store failure: err = %v, want %q", err, want)
	}
	if !slices.Equal(discarded, []string{"a"}) || len(store.ledger.resolved) != 1 || !slices.Equal(turnIDs(store.ledger.unknown), []string{"b", "c"}) {
		t.Errorf("store failure: discarded=%v unknown=%v, want [a] and [b c]", discarded, turnIDs(store.ledger.unknown))
	}

	store = lostStore(lostTurn(t, "a", 1, "s1", 1), lostTurn(t, "b", 2, "s1", 2))
	store.ledger.refusals["b"] = []error{busy}
	_, err = lostService(t, store).Discard(t.Context(), &sessionsv1.DiscardRequest{Session: "s1"})
	sent, ok := errors.AsType[*connect.Error](err)
	if !ok || sent.Code() != connect.CodeFailedPrecondition || sent.Message() != "Discarded a, but b was not discarded. "+busy.Error() {
		t.Fatalf("service partial refusal = %v", err)
	}
	var reason string
	for _, detail := range sent.Details() {
		if message, err := connectproto.UnmarshalErrorDetail(detail); err == nil {
			if refusal, ok := message.(*sessionsv1.Refusal); ok {
				reason = refusal.GetReason()
			}
		}
	}
	if reason != fault.ReasonSessionBusy {
		t.Errorf("wire refusal reason = %q, want %s", reason, fault.ReasonSessionBusy)
	}
}

// Verify Discard RPC behavior including cross-conversation NotFound and clearing Lost results.
func TestDiscardAnswersThroughTheService(t *testing.T) {
	store := lostStore(lostTurn(t, "a", 1, "s1", 1), lostTurn(t, "b", 2, "s0", 2), lostTurn(t, "c", 3, "elsewhere", 1))
	srv := lostService(t, store)
	if _, err := srv.Discard(t.Context(), &sessionsv1.DiscardRequest{Session: "s1", Admissions: []string{"c"}}); connect.CodeOf(err) !=
		connect.CodeNotFound {
		t.Fatalf("cross-conversation discard = %v, want NotFound", err)
	}
	response, err := srv.Discard(t.Context(), &sessionsv1.DiscardRequest{Session: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if response.GetSessionId() != "s1" || !slices.Equal(response.GetDiscarded(), []string{"a", "b"}) {
		t.Fatalf("Discard response = %v, want s1 and [a b]", response)
	}
	lost, err := srv.Lost(t.Context(), &sessionsv1.LostRequest{Session: "s1"})
	if err != nil || len(lost.GetAdmissions()) != 0 {
		t.Errorf("Lost after Discard = (%v, %v), want empty", lost.GetAdmissions(), err)
	}
}

func TestDiscardUsesConversationGuardNotDeleteGuard(t *testing.T) {
	ctx := t.Context()

	t.Run("beside window and live delegate allow Discard but block Delete", func(t *testing.T) {
		store := lostStore(lostTurn(t, "a", 1, "s1", 1), lostTurn(t, "b", 2, "s0", 2))
		store.delegates = map[string][]string{"s1": {"subagent-live"}}
		srv := lostService(t, store)

		besideRefusal := connect.NewError(connect.CodeFailedPrecondition, "ending refused for window beside holder")
		delegateRefusal := connect.NewError(connect.CodeFailedPrecondition, "live subagent delegate")
		srv.sessions.Guarding(func(ctx context.Context, id string) error {
			if id == "subagent-live" {
				return delegateRefusal
			}
			if sessions.Ending(ctx) {
				return besideRefusal
			}
			return nil
		})

		got, err := srv.Discard(ctx, &sessionsv1.DiscardRequest{Session: "s1"})
		if err != nil || !slices.Equal(got.GetDiscarded(), []string{"a", "b"}) || len(store.ledger.unknown) != 0 {
			t.Fatalf("Discard from beside window with live delegate = (%v, %v) remaining=%d, want [a b] resolved",
				got, err, len(store.ledger.unknown))
		}

		// Delete from the same window is refused because guardDelete sets Ending(ctx).
		if _, err := srv.Delete(ctx, &sessionsv1.DeleteRequest{Id: "s1"}); !errors.Is(err, besideRefusal) {
			t.Fatalf("Delete from beside window = %v, want %v", err, besideRefusal)
		}
	})

	t.Run("live delegate alone refuses Delete while Discard succeeds", func(t *testing.T) {
		store := lostStore(lostTurn(t, "a", 1, "s1", 1))
		store.delegates = map[string][]string{"s1": {"subagent-live"}}
		srv := lostService(t, store)

		delegateRefusal := connect.NewError(connect.CodeFailedPrecondition, "live subagent delegate")
		srv.sessions.Guarding(func(_ context.Context, id string) error {
			if id == "subagent-live" {
				return delegateRefusal
			}
			return nil
		})

		if got, err := srv.Discard(ctx, &sessionsv1.DiscardRequest{Session: "s1"}); err != nil || !slices.Equal(got.GetDiscarded(), []string{"a"}) {
			t.Fatalf("Discard with live delegate = (%v, %v), want [a]", got, err)
		}
		if _, err := srv.Delete(ctx, &sessionsv1.DeleteRequest{Id: "s1"}); !errors.Is(err, delegateRefusal) {
			t.Fatalf("Delete with live delegate = %v, want %v", err, delegateRefusal)
		}
	})

	t.Run("guard refusing plain writes refuses Discard", func(t *testing.T) {
		store := lostStore(lostTurn(t, "a", 1, "s1", 1))
		srv := lostService(t, store)

		plainRefusal := connect.NewError(connect.CodeFailedPrecondition, "session write blocked")
		srv.sessions.Guarding(func(ctx context.Context, id string) error {
			if !sessions.Ending(ctx) && id == "s1" {
				return plainRefusal
			}
			return nil
		})

		if _, err := srv.Discard(ctx, &sessionsv1.DiscardRequest{Session: "s1"}); !errors.Is(err, plainRefusal) {
			t.Fatalf("Discard under plain-write refusal = %v, want %v", err, plainRefusal)
		}
		if len(store.ledger.resolved) != 0 || len(store.ledger.unknown) != 1 {
			t.Fatalf("refused Discard mutated ledger: resolved=%v unknown=%d", store.ledger.resolved, len(store.ledger.unknown))
		}
	})
}
