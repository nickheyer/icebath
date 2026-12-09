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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// ledgered is a store with the unknown admissions, the compression chains and the epochs a test gives it. A session the chains leave out
// reads as a session the store has no chain for
type ledgered struct {
	sessions.Store
	chains map[string][]string
	ledger *lostLedger
}

func (l *ledgered) Stores() map[string]sessions.Store { return map[string]sessions.Store{"sqlite": l} }

func (l *ledgered) Ledger() authority.Admissions { return l.ledger }

func (l *ledgered) Epochs() authority.Epochs { return l.ledger.epochs }

func (l *ledgered) Lineage(_ context.Context, id string) ([]string, error) {
	return slices.Clone(l.chains[id]), nil
}

func (l *ledgered) Resolve(_ context.Context, profile, ref string) (*sessionsv1.Session, error) {
	return &sessionsv1.Session{Id: ref, Profile: profile}, nil
}

// resolution is one ResolveUnknown the ledger committed
type resolution struct {
	epoch      authority.Epoch
	admission  string
	generation authority.Generation
	notice     string
	captured   *authority.CapturedResult
}

// lostLedger answers the unknown admissions it holds, refuses an epoch that is not the live one as the store fence does, answers the
// refusals a test queued for an admission in turn, and otherwise ends the admission and records the resolution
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

// lostEpochs is the epoch table of the process. Live is the epoch the ledger accepts, zero while the process began none. CurrentEpoch
// answers each epoch in held once before it answers live, the way it answers an epoch that another begin of the process retired since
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

// lostPayload decodes the stored text of a payload the way the store reads it back
func lostPayload(t *testing.T, text string) *jsonx.Object {
	t.Helper()
	value, err := jsonx.DecodeLoose([]byte(text))
	payload, ok := value.(*jsonx.Object)
	if err != nil || !ok {
		t.Fatalf("the payload %s is not a JSON object: %v", text, err)
	}
	return payload
}

// lostTurn returns an unknown admission of the session with the id, the sequence number and the generation of its cut-short turn
func lostTurn(t *testing.T, id string, seq int64, session string, generation authority.Generation) authority.Admission {
	return authority.Admission{Seq: seq, ID: id, Request: "req-" + id, Principal: authority.PrincipalLocal.With("proc"), Session: session,
		Payload: lostPayload(t, `{"text":"message `+id+`"}`), Intent: authority.IntentQueue, Status: authority.AdmissionUnknown, OwnerEpoch: 3,
		Generation: generation, Created: time.Unix(1_700_000_000+seq, 0), Started: time.Unix(1_700_000_100+seq, 0), Attempts: 1}
}

// lostStore returns a store whose ledger holds the turns, with the compression chain s0, s1, s2 and a live epoch of 5
func lostStore(turns ...authority.Admission) *ledgered {
	chain := []string{"s0", "s1", "s2"}
	return &ledgered{chains: map[string][]string{"s0": chain, "s1": chain, "s2": chain},
		ledger: &lostLedger{epochs: &lostEpochs{live: 5}, unknown: turns, refusals: map[string][]error{}}}
}

// turnIDs returns the ids of the admissions in their order
func turnIDs(turns []authority.Admission) []string {
	out := make([]string, len(turns))
	for i, turn := range turns {
		out[i] = turn.ID
	}
	return out
}

// lostService returns the sessions service over the store as the storage that the settings select, on the profile default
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

// The turns cut short in a conversation are the unknown admissions of every session in its compression chain, in sequence order, and
// a session without a chain lists its own. The unknown turns of other conversations are left out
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

// Each admission Lost answers carries every column of its ledger row: the stored payload text unchanged, the text a person sent, an
// empty outcome and a zero owner epoch and generation where the row has none, and no start time for a row that never started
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
		t.Fatalf("Lost answered %d admissions for %q, want 2 for s1", len(response.GetAdmissions()), response.GetSessionId())
	}
	got := response.GetAdmissions()[0]
	if got.GetId() != "adm-1" || got.GetSessionId() != "s1" || got.GetText() != "héllo" || got.GetStatus() != "unknown" ||
		!got.GetCreated().AsTime().Equal(created) || !got.GetStarted().AsTime().Equal(started) || got.GetAttempts() != 2 ||
		got.GetPrincipalId() != "api:key-1" || got.GetRequestId() != "req-1" || got.GetIntent() != "steer" || got.GetOutcome() != "" ||
		got.GetOwnerEpoch() != 3 || got.GetGeneration() != 4 || got.GetPayload() != stored {
		t.Errorf("Lost answered %v for the full row", got)
	}
	empty := response.GetAdmissions()[1]
	if empty.GetId() != "adm-2" || empty.GetText() != "" || empty.GetPrincipalId() != "cron-owner" || empty.GetIntent() != "queue" ||
		empty.GetOwnerEpoch() != 0 || empty.GetGeneration() != 0 || empty.GetStarted() != nil || empty.GetAttempts() != 0 ||
		empty.GetPayload() != "{}" || !empty.GetCreated().AsTime().Equal(created) {
		t.Errorf("Lost answered %v for the row with no epoch, generation or start", empty)
	}
}

// The text of an input is its own text, or, when it has none or a null one, the text of the chat app event it came as. A text that is
// not a string reads as empty and stops the reading there, as upstream's pending receipt reads it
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
			t.Errorf("the text of %s read %q, want %q", tc.payload, got, tc.want)
		}
	}
}

// A discard with no ids ends every lost turn of the conversation in sequence order, each at the generation it was cut short at, under
// the live epoch, with no notice and no captured result, and leaves the turns of other conversations. A second discard finds nothing
func TestDiscardEndsEveryLostTurnOfTheConversation(t *testing.T) {
	store := lostStore(lostTurn(t, "other", 1, "elsewhere", 9), lostTurn(t, "mid", 2, "s1", 4), lostTurn(t, "root", 3, "s0", 2))
	discarded, err := DiscardTurns(t.Context(), store, "s1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(discarded, []string{"mid", "root"}) {
		t.Fatalf("the discard ended %v, want mid and root", discarded)
	}
	want := []resolution{{epoch: 5, admission: "mid", generation: 4}, {epoch: 5, admission: "root", generation: 2}}
	if !slices.Equal(store.ledger.resolved, want) {
		t.Fatalf("the discard resolved %+v, want %+v", store.ledger.resolved, want)
	}
	if left := turnIDs(store.ledger.unknown); !slices.Equal(left, []string{"other"}) {
		t.Errorf("the discard left %v unknown, want only the turn of the other conversation", left)
	}
	if len(store.ledger.epochs.begun) != 0 {
		t.Errorf("the discard began the epochs %v while the process held one", store.ledger.epochs.begun)
	}
	again, err := DiscardTurns(t.Context(), store, "s1", nil)
	if err != nil || len(again) != 0 || len(store.ledger.resolved) != 2 {
		t.Errorf("a second discard ended %v with %v, want nothing", again, err)
	}
}

// A discard with ids ends only the lost turns they name, each once, in sequence order, whatever order the ids came in
func TestDiscardEndsTheNamedTurnsOnly(t *testing.T) {
	store := lostStore(lostTurn(t, "a", 1, "s1", 1), lostTurn(t, "b", 2, "s1", 2), lostTurn(t, "c", 3, "s2", 3))
	discarded, err := DiscardTurns(t.Context(), store, "s1", []string{"c", "a", "c"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(discarded, []string{"a", "c"}) {
		t.Fatalf("the discard ended %v, want a and c", discarded)
	}
	want := []resolution{{epoch: 5, admission: "a", generation: 1}, {epoch: 5, admission: "c", generation: 3}}
	if !slices.Equal(store.ledger.resolved, want) {
		t.Fatalf("the discard resolved %+v, want %+v", store.ledger.resolved, want)
	}
	if left := turnIDs(store.ledger.unknown); !slices.Equal(left, []string{"b"}) {
		t.Errorf("the discard left %v unknown, want b", left)
	}
}

// An id that names no lost turn of the conversation, a turn of another conversation included, refuses the whole discard as not found,
// and no turn ends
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
			t.Fatalf("the discard of %v answered %v, want %q", tc.ids, err, tc.text)
		}
		if !errors.Is(err, fault.ErrNotFound) || !errors.Is(err, &fault.NotFound{Entity: "admission"}) || connect.CodeOf(err) != connect.CodeNotFound {
			t.Errorf("the discard of %v refused with %v, want an admission not found", tc.ids, err)
		}
		if len(discarded) != 0 || len(store.ledger.resolved) != 0 || len(store.ledger.unknown) != 2 {
			t.Errorf("the refused discard of %v ended %v", tc.ids, store.ledger.resolved)
		}
	}
}

// A discard writes under the live epoch of the process: it begins one under the instance sessions when the process holds none, and
// writes again under the live epoch when another begin of the process retired the epoch it read, up to its cap of writes
func TestDiscardFencesWithTheLiveEpoch(t *testing.T) {
	store := lostStore(lostTurn(t, "a", 1, "s1", 1))
	store.ledger.epochs.live = 0
	if _, err := DiscardTurns(t.Context(), store, "s1", nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(store.ledger.epochs.begun, []string{instance}) || len(store.ledger.resolved) != 1 || store.ledger.resolved[0].epoch != 1 {
		t.Errorf("with no epoch held, the discard began %v and resolved %+v, want one epoch begun as %s and the turn resolved under it",
			store.ledger.epochs.begun, store.ledger.resolved, instance)
	}

	store = lostStore(lostTurn(t, "a", 1, "s1", 1))
	store.ledger.epochs.held = []authority.Epoch{4}
	if _, err := DiscardTurns(t.Context(), store, "s1", nil); err != nil {
		t.Fatal(err)
	}
	if len(store.ledger.resolved) != 1 || store.ledger.resolved[0].epoch != 5 || len(store.ledger.epochs.begun) != 0 {
		t.Errorf("after a retired epoch, the discard resolved %+v, want the turn resolved under the live epoch 5", store.ledger.resolved)
	}

	store = lostStore(lostTurn(t, "a", 1, "s1", 1))
	store.ledger.epochs.held = slices.Repeat([]authority.Epoch{4}, discardTries)
	discarded, err := DiscardTurns(t.Context(), store, "s1", nil)
	if !errors.Is(err, fault.ErrStaleEpoch) || len(discarded) != 0 || len(store.ledger.resolved) != 0 {
		t.Errorf("with every write on a retired epoch, the discard ended %v with %v, want stale_epoch and nothing ended", discarded, err)
	}
	if len(store.ledger.epochs.held) != 0 {
		t.Errorf("the discard read the epoch %d times, want %d", discardTries-len(store.ledger.epochs.held), discardTries)
	}
}

// A discard of one turn answers its failure as it is. A refused turn of several stays lost while the discard ends the others, as the chat
// app /discard of upstream skips a refused turn, and a store failure stops the discard at its turn. The error names the turns that ended
// and those left lost, and carries the first failure, also over the wire
func TestDiscardReportsTheTurnsLeftLost(t *testing.T) {
	busy := fault.Refuse(fault.ReasonSessionBusy, "session_id", "another turn of the conversation is running")

	store := lostStore(lostTurn(t, "a", 1, "s1", 1), lostTurn(t, "b", 2, "s1", 2))
	store.ledger.refusals["a"] = []error{busy}
	discarded, err := DiscardTurns(t.Context(), store, "s1", []string{"a"})
	if _, named := errors.AsType[*unfinished](err); named || err != busy || len(discarded) != 0 || len(store.ledger.resolved) != 0 {
		t.Errorf("the refused discard of one turn answered %v after %v, want the refusal alone and nothing ended", err, discarded)
	}

	store = lostStore(lostTurn(t, "a", 1, "s1", 1), lostTurn(t, "b", 2, "s1", 2), lostTurn(t, "c", 3, "s1", 3))
	store.ledger.refusals["a"] = []error{busy}
	store.ledger.refusals["c"] = []error{fault.Refuse(fault.ReasonStaleGeneration, "generation", "the turn is not unknown at this generation")}
	discarded, err = DiscardTurns(t.Context(), store, "s1", nil)
	want := "Discarded b, but a and c were not discarded. " + busy.Error()
	if err == nil || err.Error() != want || !errors.Is(err, busy) {
		t.Fatalf("a discard with refused turns answered %v, want %q", err, want)
	}
	if !slices.Equal(discarded, []string{"b"}) || !slices.Equal(turnIDs(store.ledger.unknown), []string{"a", "c"}) {
		t.Errorf("the discard ended %v and left %v unknown, want b ended and a and c left", discarded, turnIDs(store.ledger.unknown))
	}

	store = lostStore(lostTurn(t, "a", 1, "s1", 1), lostTurn(t, "b", 2, "s1", 2))
	store.ledger.refusals["a"] = []error{busy}
	store.ledger.refusals["b"] = []error{busy}
	discarded, err = DiscardTurns(t.Context(), store, "s1", nil)
	if want := "a and b were not discarded. " + busy.Error(); err == nil || err.Error() != want || len(discarded) != 0 {
		t.Errorf("a discard with every turn refused answered %v after %v, want %q", err, discarded, want)
	}

	store = lostStore(lostTurn(t, "a", 1, "s1", 1), lostTurn(t, "b", 2, "s1", 2), lostTurn(t, "c", 3, "s1", 3))
	store.ledger.refusals["b"] = []error{fault.ErrTransient}
	discarded, err = DiscardTurns(t.Context(), store, "s1", nil)
	want = "Discarded a, but b and c were not discarded. " + strs.Sentence(fault.ErrTransient.Error())
	if err == nil || err.Error() != want || !errors.Is(err, fault.ErrTransient) {
		t.Fatalf("a store failure answered %v, want %q", err, want)
	}
	if !slices.Equal(discarded, []string{"a"}) || len(store.ledger.resolved) != 1 || !slices.Equal(turnIDs(store.ledger.unknown), []string{"b", "c"}) {
		t.Errorf("the stopped discard ended %v and left %v unknown, want a ended and b and c left untried", discarded,
			turnIDs(store.ledger.unknown))
	}

	store = lostStore(lostTurn(t, "a", 1, "s1", 1), lostTurn(t, "b", 2, "s1", 2))
	store.ledger.refusals["b"] = []error{busy}
	_, err = lostService(t, store).Discard(t.Context(), &sessionsv1.DiscardRequest{Session: "s1"})
	sent, ok := errors.AsType[*connect.Error](err)
	if !ok || sent.Code() != connect.CodeFailedPrecondition || sent.Message() != "Discarded a, but b was not discarded. "+busy.Error() {
		t.Fatalf("the service answered %v for the discard with a refused turn", err)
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
		t.Errorf("the discard with a refused turn sent the refusal reason %q, want %s", reason, fault.ReasonSessionBusy)
	}
}

// The service discards for the session the request names and answers the ids it ended, and answers an id that is not lost as not found
func TestDiscardAnswersThroughTheService(t *testing.T) {
	store := lostStore(lostTurn(t, "a", 1, "s1", 1), lostTurn(t, "b", 2, "s0", 2), lostTurn(t, "c", 3, "elsewhere", 1))
	srv := lostService(t, store)
	if _, err := srv.Discard(t.Context(), &sessionsv1.DiscardRequest{Session: "s1", Admissions: []string{"c"}}); connect.CodeOf(err) !=
		connect.CodeNotFound {
		t.Fatalf("the discard of another conversation's turn answered %v, want not found", err)
	}
	response, err := srv.Discard(t.Context(), &sessionsv1.DiscardRequest{Session: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if response.GetSessionId() != "s1" || !slices.Equal(response.GetDiscarded(), []string{"a", "b"}) {
		t.Fatalf("the service answered %v, want a and b discarded for s1", response)
	}
	lost, err := srv.Lost(t.Context(), &sessionsv1.LostRequest{Session: "s1"})
	if err != nil || len(lost.GetAdmissions()) != 0 {
		t.Errorf("after the discard Lost answered %v with %v, want nothing", lost.GetAdmissions(), err)
	}
}
