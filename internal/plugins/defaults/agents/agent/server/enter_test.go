package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	runs "github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsserver "github.com/nickheyer/icebath/v2/internal/sessions/server"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	"github.com/nickheyer/icebath/v2/internal/tools"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// hedgedWords is the boundary the ledger writes for a turn some of whose actions may have run
const hedgedWords = "This turn did not finish. Some of its actions may already have run, so check what they did before you send it again."

// stored returns the result the ledger keeps of the settled row, as the result of its turn
func stored(t *testing.T, rig *ledgerRig, id string) *jsonx.Object {
	t.Helper()
	settled, err := rig.store.Ledger().SettledResult(t.Context(), id, nil)
	if err != nil || settled == nil {
		t.Fatalf("the row %s keeps no result: %v", id, err)
	}
	inner, _ := settled.Result.Value("result").(*jsonx.Object)
	return inner
}

// lastRead returns the last message the model reads of the session
func lastRead(t *testing.T, rig *ledgerRig) *sessionsv1.Message {
	t.Helper()
	read, err := rig.store.Messages(t.Context(), rig.id, sessions.Model)
	if err != nil || len(read) == 0 {
		t.Fatalf("the session has no message the model reads: %v", err)
	}
	return read[len(read)-1]
}

// failedTurns counts the failed-turn boundaries the session keeps
func failedTurns(t *testing.T, rig *ledgerRig) int {
	t.Helper()
	all, err := rig.store.Messages(t.Context(), rig.id, sessions.All)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, m := range all {
		if m.GetDisplay() == "failed_turn" {
			count++
		}
	}
	return count
}

// The end of a failed turn's transcript decides its boundary, read where the ledger reads it, past the system rows: none for a transcript
// with no message of the conversation or one that ends closed with a reply, the words that nothing was done for a turn that ran no tool
// above the mark of its claim, and the ledger's hedged words for one that did. Every boundary replaces one the turn wrote above its mark
func TestBoundaryOfReadsTheEndOfTheTranscript(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	rig.run(t)
	boundary := func(mark int64) *authority.TurnBoundary { return boundaryOf(ctx, rig.store, rig.id, mark, false) }
	appended := func(m *sessionsv1.Message) int64 {
		t.Helper()
		if err := rig.store.Append(ctx, rig.id, m); err != nil {
			t.Fatal(err)
		}
		return m.GetId()
	}
	if b := boundary(0); b != nil {
		t.Fatalf("an empty transcript gets %+v", b)
	}
	appended(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_SYSTEM, Text: "The rules of the session."})
	if b := boundary(0); b != nil {
		t.Fatalf("a transcript of system rows gets %+v", b)
	}
	ask := appended(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "an ask"})
	if b := boundary(0); b == nil || b.Notice != failedTurnNotice || b.ReplaceAfter == nil || *b.ReplaceAfter != 0 {
		t.Fatalf("an ask left open gets %+v", b)
	}
	// A system row the model reads after the ask leaves the ask the last word of the conversation
	appended(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_SYSTEM, Text: "A note the model reads."})
	if b := boundary(0); b == nil || b.Notice != failedTurnNotice {
		t.Fatalf("an ask followed by a system row gets %+v", b)
	}
	appended(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "lookup",
		Arguments: "{}"}}})
	if b := boundary(ask); b == nil || b.Notice != "" || *b.ReplaceAfter != ask {
		t.Fatalf("a tool call above the mark gets %+v", b)
	}
	result := appended(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "call-1", ToolName: "lookup", Text: "found it"})
	if b := boundary(ask); b == nil || b.Notice != "" {
		t.Fatalf("a tool result above the mark gets %+v", b)
	}
	// The tools of an earlier turn, below the mark, say nothing of this one
	appended(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "a later ask"})
	if b := boundary(result); b == nil || b.Notice != failedTurnNotice || *b.ReplaceAfter != result {
		t.Fatalf("an ask after the tools of an earlier turn gets %+v", b)
	}
	appended(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "the answer"})
	if b := boundary(0); b != nil {
		t.Fatalf("a transcript that ends with a reply gets %+v", b)
	}
}

// settleTurn settles a claim by how its turn ended: completed with its reply, interrupted when a person stopped it, and failed when it
// failed, with the failed-turn boundary on what the failure left open, in the words its tools call for, and none on a transcript that
// ends closed or for a refusal of the provider's safety filter. A turn icebath stopped as it closes is cut short for the next icebath
func TestSettleTurnClosesWhatTheTurnLeftOpen(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	r := rig.run(t)
	appended := func(messages ...*sessionsv1.Message) {
		t.Helper()
		if err := rig.store.Append(ctx, rig.id, messages...); err != nil {
			t.Fatal(err)
		}
	}
	settle := func(c *turnClaim, outcome string) authority.Admission {
		t.Helper()
		rig.a.settleTurn(r, c, outcome)
		if err := r.ledger.settled(ctx); err != nil {
			t.Fatal(err)
		}
		return rig.row(t, c.admission)
	}
	user := func(text string) *sessionsv1.Message {
		return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: text}
	}
	c := rig.claim(t, "a failed ask")
	appended(user("a failed ask"))
	row := settle(c, turnFailed)
	if row.Status != authority.AdmissionTerminal || row.Outcome != authority.OutcomeFailed {
		t.Fatalf("a failed turn settled %s %s", row.Status, row.Outcome)
	}
	if last := lastRead(t, rig); last.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || last.GetDisplay() != "failed_turn" ||
		last.GetText() != failedTurnNotice {
		t.Fatalf("a failed turn that ran no tool ends with %v", last)
	}
	if result := stored(t, rig, row.ID); result.Value("failed") != true || result.Value("completed") != false {
		t.Errorf("a failed turn keeps %v", result)
	}
	c = rig.claim(t, "a tool ask")
	call := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "lookup", Arguments: "{}"}}}
	appended(user("a tool ask"), call, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "call-1", ToolName: "lookup", Text: "found"})
	settle(c, turnFailed)
	if last := lastRead(t, rig); last.GetDisplay() != "failed_turn" || last.GetText() != hedgedWords {
		t.Fatalf("a failed turn that ran a tool ends with %v", last)
	}
	c = rig.claim(t, "an answered ask")
	appended(user("an answered ask"), &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "the answer"})
	if row := settle(c, turnFailed); row.Outcome != authority.OutcomeFailed {
		t.Fatalf("a failed turn with its answer settled %s", row.Outcome)
	}
	if last := lastRead(t, rig); last.GetText() != "the answer" {
		t.Fatalf("a failed turn that ends closed got a boundary: %v", last)
	}
	c = rig.claim(t, "a refused ask")
	appended(user("a refused ask"))
	if row := settle(c, turnRefused); row.Outcome != authority.OutcomeFailed {
		t.Fatalf("a refused turn settled %s", row.Outcome)
	}
	if last := lastRead(t, rig); last.GetText() != "a refused ask" || failedTurns(t, rig) != 2 {
		t.Fatalf("a refused turn got a boundary: %v", last)
	}
	c = rig.claim(t, "a stopped ask")
	row = settle(c, turnStopped)
	if row.Outcome != authority.OutcomeInterrupted || stored(t, rig, row.ID).Value("interrupted") != true || failedTurns(t, rig) != 2 {
		t.Fatalf("a turn a person stopped settled %s", row.Outcome)
	}
	c = rig.claim(t, "a good ask")
	r.mu.Lock()
	r.final = "the final answer"
	r.mu.Unlock()
	row = settle(c, turnComplete)
	if result := stored(t, rig, row.ID); row.Outcome != authority.OutcomeCompleted || result.Value("final_response") != "the final answer" ||
		result.Value("failed") != false {
		t.Fatalf("a turn that ended well settled %s keeping %v", row.Outcome, result)
	}
	// A turn without a claim settles nothing
	rig.a.settleTurn(r, nil, turnFailed)
	c = rig.claim(t, "a closing ask")
	rig.a.cancel()
	rig.a.settleTurn(r, c, turnStopped)
	if row := rig.row(t, c.admission); row.Status != authority.AdmissionUnknown {
		t.Fatalf("a turn icebath stopped as it closes is %s", row.Status)
	}
	if lost, err := sessionsserver.LostTurns(ctx, rig.store, rig.id); err != nil || len(lost) != 1 || lost[0].ID != c.admission {
		t.Errorf("the turns cut short are %v, %v", lost, err)
	}
}

// A turn that failed settles failed, and the failed-turn boundary closes what it left open, in the words that say nothing of it was done.
// A turn the provider's safety filter refused settles failed with no boundary, because the refusal took the turn out of what the model
// reads
func TestFailedTurnsAreClosedInTheLedger(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	rig.run(t)
	rig.wire.answer("", errors.New("The endpoint broke."), false)
	broke := newTicket()
	if err := rig.a.wrote(ctx, rig.id, writing{text: "break, please", surface: "tui", turn: broke}); err != nil {
		t.Fatal(err)
	}
	if end := turnOver(t, broke); end.err == nil {
		t.Fatal("the failed turn ended well")
	}
	rows := rig.rows(t)
	if row := saying(rows, "break, please"); row == nil || row.Status != authority.AdmissionTerminal || row.Outcome != authority.OutcomeFailed ||
		row.Attempts != 1 {
		t.Fatalf("the failed turn left %s", described(rows))
	}
	if last := lastRead(t, rig); last.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || last.GetDisplay() != "failed_turn" ||
		last.GetText() != failedTurnNotice {
		t.Fatalf("the failed turn ends with %v", last)
	}
	rig.wire.answer("", nil, true)
	refused := newTicket()
	if err := rig.a.wrote(ctx, rig.id, writing{text: "the blocked ask", surface: "tui", turn: refused}); err != nil {
		t.Fatal(err)
	}
	if end := turnOver(t, refused); end.err == nil {
		t.Fatal("the refused turn ended well")
	}
	rows = rig.rows(t)
	if row := saying(rows, "the blocked ask"); row == nil || row.Status != authority.AdmissionTerminal || row.Outcome != authority.OutcomeFailed {
		t.Fatalf("the refused turn left %s", described(rows))
	}
	if count := failedTurns(t, rig); count != 1 {
		t.Errorf("the session keeps %d failed-turn boundaries after a refused turn", count)
	}
	shown, err := rig.store.Messages(ctx, rig.id, sessions.Display)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(shown, func(m *sessionsv1.Message) bool {
		return m.GetText() == "the blocked ask" && m.GetDisplay() == sessions.RefusedKind
	}) {
		t.Error("the refused message is not shown as refused")
	}
}

// icebath stopping in the middle of a turn leaves its row cut short, started once, so the next icebath lists it and picks it up
func TestStoppingIcebathLeavesTheTurnCutShort(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	rig.run(t)
	release := rig.wire.hold()
	defer release()
	tk := newTicket()
	if err := rig.a.wrote(ctx, rig.id, writing{text: "a long job", surface: "tui", turn: tk}); err != nil {
		t.Fatal(err)
	}
	rig.wire.next(t)
	rig.shut()
	if end := turnOver(t, tk); !end.stopped {
		t.Errorf("the turn icebath stopped ended as %+v", end)
	}
	rows := rig.rows(t)
	row := saying(rows, "a long job")
	if row == nil || row.Status != authority.AdmissionUnknown || row.Attempts != 1 || row.Outcome != "" {
		t.Fatalf("the turn icebath stopped left %s", described(rows))
	}
	if lost, err := sessionsserver.LostTurns(ctx, rig.store, rig.id); err != nil || len(lost) != 1 || lost[0].ID != row.ID {
		t.Errorf("the turns cut short are %v, %v", lost, err)
	}
}

// A settlement the store fails leaves the turn cut short, which holds the session: a message is refused in the words of a turn cut short,
// and /continue refused by the ledger says why in the words of its refusal. Once the store answers, /continue picks the turn up, and it
// settles
func TestAFailedSettlementLeavesTheTurnCutShort(t *testing.T) {
	rig := ledgered(t, true)
	ctx := t.Context()
	r := rig.run(t)
	events := watching(t, r)
	rig.faults.failing(errors.New("The session database is busy."), nil)
	tk := newTicket()
	if err := rig.a.wrote(ctx, rig.id, writing{text: "settle me", surface: "tui", turn: tk}); err != nil {
		t.Fatal(err)
	}
	if end := turnOver(t, tk); end.err != nil || end.reply != "ok" {
		t.Fatalf("the turn ended with %q, %v", end.reply, end.err)
	}
	rows := rig.rows(t)
	row := saying(rows, "settle me")
	if row == nil || row.Status != authority.AdmissionUnknown || row.Attempts != 1 {
		t.Fatalf("the turn whose settlement failed left %s", described(rows))
	}
	cutWords := errCutOff.Error()
	if err := rig.a.wrote(ctx, rig.id, writing{text: "meanwhile", surface: "tui"}); err != nil {
		t.Fatal(err)
	}
	heard(t, events, echo("meanwhile")+"\n\n"+refusedMark+cutWords)
	for _, refused := range []struct {
		refusal *fault.Refusal
		words   string
	}{
		{fault.Refuse(fault.ReasonSessionBusy, "session_id", "another turn of the conversation is running"), errSessionBusy.Error()},
		{fault.Refuse(fault.ReasonUnknownExecution, "session_id", "another turn of the session is cut short"), cutWords},
	} {
		rig.faults.failing(nil, refused.refusal)
		if note, err := rig.a.Continue(ctx, rig.id); err == nil || !strings.Contains(err.Error(), refused.words) {
			t.Errorf("/continue refused %s said %q, %v", refused.refusal.Reason, note, err)
		}
		if row := rig.row(t, row.ID); row.Status != authority.AdmissionUnknown || row.Attempts != 1 {
			t.Errorf("a refused /continue moved the turn to %s after %d attempts", row.Status, row.Attempts)
		}
	}
	rig.faults.failing(nil, nil)
	if note, err := rig.a.Continue(ctx, rig.id); err != nil || note != "Resuming the interrupted reply." {
		t.Fatalf("/continue said %q, %v", note, err)
	}
	rows = rig.until(t, "the turn picked up settled", settled("settle me", authority.OutcomeCompleted))
	if row := saying(rows, "settle me"); row.Attempts != 2 || saying(rows, "meanwhile") != nil {
		t.Errorf("the turn picked up left %s", described(rows))
	}
}

// A message that runs out of the ledger's order, ahead of a message the run keeps waiting, such as one moved ahead in the queue, runs
// without a claim, and its row leaves the queue as it starts, so a restart never sends it twice. The message it went ahead of then claims
// its row
func TestATurnOutOfQueueOrderLeavesTheQueue(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	rig.run(t)
	release := rig.wire.hold()
	defer release()
	first := newTicket()
	if err := rig.a.wrote(ctx, rig.id, writing{text: "the running ask", surface: "tui", turn: first}); err != nil {
		t.Fatal(err)
	}
	rig.wire.next(t)
	for _, text := range []string{"first in line", "moved ahead"} {
		if err := rig.a.wrote(ctx, rig.id, writing{text: text, surface: "tui"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := rig.a.MoveQueued(ctx, rig.id, 2, 1); err != nil {
		t.Fatal(err)
	}
	release()
	if asked := rig.wire.next(t); !strings.Contains(asked, "moved ahead") {
		t.Errorf("the turn after the running one asked %q", asked)
	}
	if asked := rig.wire.next(t); !strings.Contains(asked, "first in line") {
		t.Errorf("the last turn asked %q", asked)
	}
	rows := rig.until(t, "the message that kept its place settled", settled("first in line", authority.OutcomeCompleted))
	if row := saying(rows, "first in line"); row.Attempts != 1 {
		t.Errorf("the message that kept its place left %s", described(rows))
	}
	if row := saying(rows, "moved ahead"); row.Status != authority.AdmissionTerminal || row.Outcome != authority.OutcomeCancelled ||
		row.Attempts != 0 {
		t.Errorf("the message moved ahead left %s", described(rows))
	}
}

// The front of the session queue gives way only to an input nothing here holds: a row the run admitted is held until the run lets it go,
// also before its sender put its message on the queue, and an input another sender left there leaves the queue for the message sent now,
// which then claims its row
func TestAnInputNothingHoldsLeavesTheFrontOfTheQueue(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	r := rig.run(t)
	key := inputKey(rig.local(), authority.RequestID(""))
	if err := admitIn(ctx, rig.store, &r.ledger, rig.id, key, payloadOf("on its way", nil, byline{}), nil); err != nil {
		t.Fatal(err)
	}
	row, failure := r.ledger.known(key)
	if row == "" || failure != nil {
		t.Fatalf("the run keeps %q, %v for the input it admitted", row, failure)
	}
	if !rig.a.waitsFor(r, key) || rig.a.dropFront(ctx, rig.store, r, rig.id) {
		t.Fatal("an input the run admitted left the front of the queue")
	}
	if got := rig.row(t, row); got.Status != authority.AdmissionQueued {
		t.Fatalf("the input the run holds is %s", got.Status)
	}
	r.ledger.forget(key)
	if rig.a.waitsFor(r, key) || !rig.a.dropFront(ctx, rig.store, r, rig.id) {
		t.Fatal("an input nothing holds stayed at the front of the queue")
	}
	if got := rig.row(t, row); got.Status != authority.AdmissionTerminal || got.Outcome != authority.OutcomeCancelled {
		t.Fatalf("the input nothing holds is %s %s", got.Status, got.Outcome)
	}
	orphan := rig.admit(t, authority.PrincipalLocal.With("gone"), map[string]any{"text": "left behind"})
	tk := newTicket()
	if err := rig.a.wrote(ctx, rig.id, writing{text: "mine", surface: "tui", turn: tk}); err != nil {
		t.Fatal(err)
	}
	turnOver(t, tk)
	rows := rig.rows(t)
	if left := saying(rows, "left behind"); left == nil || left.ID != orphan.ID || left.Outcome != authority.OutcomeCancelled {
		t.Errorf("the input left behind is %s", described(rows))
	}
	if mine := saying(rows, "mine"); mine == nil || mine.Outcome != authority.OutcomeCompleted || mine.Attempts != 1 {
		t.Errorf("the message sent now left %s", described(rows))
	}
}

// A claim refused for work cut short that no turn the listing of /continue and /discard names explains is claimed again: one a resolution
// cleared meanwhile runs, and one that stays ends its message with the refusal and withdraws its input, so nothing waits for a resolution
// nobody can make
func TestAClaimRefusalNoLostTurnExplainsIsNotWaitedOn(t *testing.T) {
	rig := ledgered(t, true)
	ctx := t.Context()
	r := rig.run(t)
	events := watching(t, r)
	rig.faults.refuse(1)
	tk := newTicket()
	if err := rig.a.wrote(ctx, rig.id, writing{text: "claimed on the second try", surface: "tui", turn: tk}); err != nil {
		t.Fatal(err)
	}
	if end := turnOver(t, tk); end.err != nil {
		t.Fatalf("the turn claimed again ended with %v", end.err)
	}
	if row := saying(rig.rows(t), "claimed on the second try"); row == nil || row.Outcome != authority.OutcomeCompleted || row.Attempts != 1 ||
		rig.faults.claimed() != 2 {
		t.Fatalf("the turn claimed again left %s after %d claims", described(rig.rows(t)), rig.faults.claimed())
	}
	rig.faults.refuse(claimTries)
	if err := rig.a.wrote(ctx, rig.id, writing{text: "never claimed", surface: "tui"}); err != nil {
		t.Fatal(err)
	}
	heard(t, events, refusedMark+errCutOff.Error())
	if err := r.ledger.settled(ctx); err != nil {
		t.Fatal(err)
	}
	rows := rig.rows(t)
	if row := saying(rows, "never claimed"); row == nil || row.Status != authority.AdmissionTerminal || row.Outcome != authority.OutcomeCancelled {
		t.Errorf("the message never claimed left %s", described(rows))
	}
	r.mu.Lock()
	awaiting := r.awaiting
	r.mu.Unlock()
	if awaiting || rig.faults.claimed() != 2+claimTries || rig.wire.count() != 1 || len(queuedTexts(r)) != 0 {
		t.Errorf("the message never claimed waits %v after %d claims and %d requests", awaiting, rig.faults.claimed(), rig.wire.count())
	}
}

// A run's message admitted as its turn begins that waits behind a turn cut short keeps the row it was admitted under, so it runs once
// under that row when the turn is resolved, with what its run asked
func TestARunsMessageWaitsUnderItsRow(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	r := rig.run(t)
	events := watching(t, r)
	rig.cut(t, map[string]any{"text": "cut short"})
	// A message a run's skill command sends takes the run's settings for its turn
	r.mu.Lock()
	r.push(queued{text: "from a skill", auto: true, wants: &wants{settings: map[string]any{agentconfig.ChatInstructions: "Answer briefly."}}})
	err := rig.a.kick(r)
	r.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	heard(t, events, refusedMark+errCutOff.Error())
	r.mu.Lock()
	waiting := slices.Clone(r.queue)
	r.mu.Unlock()
	rows := rig.rows(t)
	row := saying(rows, "from a skill")
	if len(waiting) != 1 || row == nil || waiting[0].admission != keyOf(*row) || row.Status != authority.AdmissionQueued {
		t.Fatalf("the run's message waits as %+v with %s", waiting, described(rows))
	}
	if _, err := sessionsserver.DiscardTurns(ctx, rig.store, rig.id, nil); err != nil {
		t.Fatal(err)
	}
	rows = rig.until(t, "the run's message settled", settled("from a skill", authority.OutcomeCompleted))
	admitted := slices.DeleteFunc(slices.Clone(rows), func(row authority.Admission) bool { return textIn(row.Payload) != "from a skill" })
	if len(admitted) != 1 || admitted[0].ID != row.ID || admitted[0].Attempts != 1 {
		t.Errorf("the run's message left %s", described(rows))
	}
	if !strings.Contains(rig.wire.lastSystem(), "Answer briefly.") {
		t.Errorf("the run's message was sent %q", rig.wire.lastSystem())
	}
}

// A turn stopped before its claim gives its input back: withdrawn when a person stopped it, and left queued when icebath closes, so the
// next icebath sends it
func TestATurnStoppedBeforeItsClaimGivesItsInputBack(t *testing.T) {
	for _, closing := range []bool{false, true} {
		t.Run(map[bool]string{false: "stopped", true: "icebath closing"}[closing], func(t *testing.T) {
			rig := ledgered(t, false)
			ctx := t.Context()
			r := rig.run(t)
			key, err := rig.a.admitNow(r, rig.local(), "", "stopped early", nil, nil, byline{})
			if err != nil {
				t.Fatal(err)
			}
			row, _ := r.ledger.known(key)
			if closing {
				rig.a.cancel()
			}
			stopped, stop := context.WithCancel(ctx)
			stop()
			if c, err := rig.a.claimTurn(stopped, r, key, turnEntry{}); c != nil || !errors.Is(err, context.Canceled) {
				t.Fatalf("a turn stopped before its claim claimed %+v, %v", c, err)
			}
			if err := r.ledger.settled(ctx); err != nil {
				t.Fatal(err)
			}
			got := rig.row(t, row)
			if closing && got.Status != authority.AdmissionQueued || !closing && (got.Status != authority.AdmissionTerminal ||
				got.Outcome != authority.OutcomeCancelled) {
				t.Errorf("the input of a turn stopped before its claim is %s %s", got.Status, got.Outcome)
			}
			if known, _ := r.ledger.known(key); known != "" {
				t.Error("the run still holds the input it gave back")
			}
		})
	}
}

// A turn that ends well goes past the turns cut short before it, which nothing picks up any more: they end interrupted, and a transcript
// that ends closed gets no boundary for them
func TestATurnThatEndsWellSupersedesTurnsCutShort(t *testing.T) {
	rig := ledgered(t, false)
	r := rig.run(t)
	lost := rig.cut(t, map[string]any{"text": "an old ask"})
	// A turn the process issues itself, such as one for a background result, runs past it
	if err := rig.a.deliver(r, tools.Notice{Text: "The background job finished."}); err != nil {
		t.Fatal(err)
	}
	rows := rig.until(t, "the turn cut short superseded", settled("an old ask", authority.OutcomeInterrupted))
	if row := saying(rows, "an old ask"); row.ID != lost.ID || row.Attempts != 1 {
		t.Errorf("the turn cut short left %s", described(rows))
	}
	if count := failedTurns(t, rig); count != 0 {
		t.Errorf("the superseded turn left %d failed-turn boundaries", count)
	}
}

// wentQuiet waits until the run publishes that no reply runs any more
func wentQuiet(t *testing.T, events <-chan *agentv1.WatchResponse) {
	t.Helper()
	deadline := time.After(within)
	for {
		select {
		case event := <-events:
			if busy, ok := event.GetEvent().(*agentv1.WatchResponse_Busy); ok && !busy.Busy {
				return
			}
		case <-deadline:
			t.Fatal("the run never went quiet")
		}
	}
}

// Every root turn runs as an execution that its start makes in the write that moves the turn generation of the session: the turn of an
// admitted input as the execution of its row, of the kind the run that sent it asks for, and a turn the process issues itself as a turn
// execution of its own, of the kind compute. Each execution ends with its turn, so no execution outlives it, and a late write of an
// ended turn is refused
func TestEveryRootTurnRunsAsAnExecution(t *testing.T) {
	rig := ledgered(t, true)
	ctx := t.Context()
	r := rig.run(t)
	events := watching(t, r)
	release := rig.wire.hold()
	defer release()
	tk := newTicket()
	tk.worker = workers.KindCron
	if err := rig.a.wrote(ctx, rig.id, writing{text: "a scheduled ask", surface: "tui", turn: tk}); err != nil {
		t.Fatal(err)
	}
	rig.wire.next(t)
	r.mu.Lock()
	admitted := r.stream
	r.mu.Unlock()
	row := saying(rig.rows(t), "a scheduled ask")
	if admitted == nil || row == nil {
		t.Fatalf("the admitted turn runs on %v with %s", admitted, described(rig.rows(t)))
	}
	if at := admitted.At(); at.Execution != workers.AdmissionExecution(row.ID) || at.Session != rig.id || at.Generation != 1 ||
		row.Generation != 1 || at.Sequence < 2 {
		t.Fatalf("the admitted turn writes at %+v for its row at the generation %d", at, row.Generation)
	}
	if live, err := rig.store.Workers().LiveWorker(ctx); err != nil || !live {
		t.Fatalf("the execution of the running turn is live: %v, %v", live, err)
	}
	release()
	if end := turnOver(t, tk); end.err != nil || end.reply != "ok" {
		t.Fatalf("the admitted turn ended with %q, %v", end.reply, end.err)
	}
	if err := workers.Finish(ctx, admitted); err == nil {
		t.Error("a late write of the ended admitted turn landed")
	}
	// A turn the process issues itself, such as one for a background result, runs as a turn execution of its own at the next generation
	again := rig.wire.hold()
	defer again()
	if err := rig.a.deliver(r, tools.Notice{Text: "The background job finished."}); err != nil {
		t.Fatal(err)
	}
	rig.wire.next(t)
	// What the run published before this turn began is behind it, so the next time it goes quiet is when this turn is over
	for len(events) > 0 {
		<-events
	}
	r.mu.Lock()
	own := r.stream
	r.mu.Unlock()
	if own == nil {
		t.Fatal("the turn of a background result runs without its execution")
	}
	if at := own.At(); !strings.HasPrefix(at.Execution, workers.TurnPrefix+rig.id+":") || at.Session != rig.id || at.Generation != 2 {
		t.Fatalf("the turn of a background result writes at %+v", at)
	}
	again()
	wentQuiet(t, events)
	if err := workers.Finish(ctx, own); err == nil {
		t.Error("a late write of the ended turn of a background result landed")
	}
	if live, err := rig.store.Workers().LiveWorker(ctx); err != nil || live {
		t.Errorf("an execution outlived its turn: %v, %v", live, err)
	}
	session, err := rig.store.Get(ctx, rig.id)
	if err != nil || session.GetRuntimeGeneration() != 2 {
		t.Errorf("the session is at the generation %d after two turns, %v", session.GetRuntimeGeneration(), err)
	}
	if kinds := rig.faults.startedKinds(); !slices.Equal(kinds, []workers.Kind{workers.KindCron, workers.KindCompute}) {
		t.Errorf("the turns started as %v", kinds)
	}
}

// A root turn takes the lease on its conversation before it starts: while another holder has it, the turn waits and the windows hear why,
// and once that holder lets go the turn runs and gives the lease back as it ends
func TestARootTurnWaitsForTheLeaseOfItsConversation(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	r := rig.run(t)
	events := watching(t, r)
	coordination := rig.store.Coordination()
	other := authority.LeaseHolder(rig.a.sessions.Key(), "another-turn")
	if took, err := coordination.TryTurnLease(ctx, rig.id, other, authority.TurnLeaseTTL, authority.StorePatience); err != nil || !took {
		t.Fatalf("the other holder did not take the lease: %v, %v", took, err)
	}
	tk := newTicket()
	if err := rig.a.wrote(ctx, rig.id, writing{text: "after the other turn", surface: "tui", turn: tk}); err != nil {
		t.Fatal(err)
	}
	heard(t, events, leaseWaitNote)
	if count := rig.wire.count(); count != 0 {
		t.Fatalf("%d requests went out while another holder had the lease", count)
	}
	if err := coordination.ReleaseTurnLease(ctx, rig.id, other); err != nil {
		t.Fatal(err)
	}
	if end := turnOver(t, tk); end.err != nil || end.reply != "ok" {
		t.Fatalf("the turn after the lease ended with %q, %v", end.reply, end.err)
	}
	if active := coordination.ActiveTurnLeases(ctx, "default"); len(active) != 0 {
		t.Errorf("the turn kept the lease of %v after it ended", active)
	}
}

// enteringGuard stands in for the member check of a room. It opens at once, and refuses the operations in refused as the room refuses a
// member it no longer lets answer. It keeps the operations it checked and counts the checks that passed and were let go
type enteringGuard struct {
	mu       sync.Mutex
	refused  map[string]bool
	checked  []string
	passed   int
	released int
}

func (g *enteringGuard) Ready(context.Context) error { return nil }

func (g *enteringGuard) Hold(_ context.Context, operation string) (func(), error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.checked = append(g.checked, operation)
	if g.refused[operation] {
		return nil, authority.MemberRefused()
	}
	g.passed++
	return func() {
		g.mu.Lock()
		g.released++
		g.mu.Unlock()
	}, nil
}

// A room member's message behind a queued input of a try the room no longer runs, which a process that ended left, goes past it: that
// row leaves the queue and the member's own turn runs under its row. The member check runs before the claim for GuardExecute, and every
// check that passed lets the rooms writer go
func TestAHostedInputGoesPastAnInputARoomLeft(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	rig.run(t)
	owner := authority.PrincipalLocal.With("room-owner")
	epoch, err := ledgerEpoch(ctx, rig.store)
	if err != nil {
		t.Fatal(err)
	}
	left, created, err := rig.store.Ledger().Admit(ctx, authority.Input{Epoch: epoch, Principal: owner, Session: rig.id,
		Request: `hosted:[{"room_id":"room-1","task_id":"task-1","thread_id":"thread-1","turn_id":"turn-1"},1]`,
		Payload: map[string]any{"text": "a try the room left"}})
	if err != nil || !created {
		t.Fatalf("the row the room left was not admitted: %v", err)
	}
	guard := &enteringGuard{}
	reply, err := Driver{Agent: rig.a}.Drive(ctx, &runs.Run{Request: runs.Request{Session: rig.id, Text: "the member's answer",
		Principal: owner, RequestID: `hosted:[{"room_id":"room-1","task_id":"task-1","thread_id":"thread-1","turn_id":"turn-1"},2]`,
		Hosted: guard}})
	if err != nil || reply.Text != "ok" || reply.Failure != "" {
		t.Fatalf("the member's message ended as %+v, %v", reply, err)
	}
	rows := rig.rows(t)
	if row := saying(rows, "a try the room left"); row == nil || row.ID != left.ID || row.Status != authority.AdmissionTerminal ||
		row.Outcome != authority.OutcomeCancelled {
		t.Errorf("the row the room left is %s", described(rows))
	}
	if row := saying(rows, "the member's answer"); row == nil || row.Outcome != authority.OutcomeCompleted || row.Attempts != 1 {
		t.Errorf("the member's message left %s", described(rows))
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	if !slices.Contains(guard.checked, authority.GuardExecute) || guard.released != guard.passed {
		t.Errorf("the member check ran %v and let go %d of %d", guard.checked, guard.released, guard.passed)
	}
}

// A room member's message whose member check refuses to let the member answer starts no turn: nothing reaches the provider, its row
// leaves the queue, and the run ends with the refusal
func TestARefusedMemberStartsNoTurn(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	rig.run(t)
	guard := &enteringGuard{refused: map[string]bool{authority.GuardExecute: true}}
	reply, err := Driver{Agent: rig.a}.Drive(ctx, &runs.Run{Request: runs.Request{Session: rig.id, Text: "an answer the room refuses",
		Principal: authority.PrincipalLocal.With("room-owner"),
		RequestID: `hosted:[{"room_id":"room-1","task_id":"task-2","thread_id":"thread-1","turn_id":"turn-2"},1]`, Hosted: guard}})
	if err != nil || reply.Failure == "" || reply.Text != "" {
		t.Fatalf("the refused member's message ended as %+v, %v", reply, err)
	}
	if count := rig.wire.count(); count != 0 {
		t.Errorf("%d requests went out for a member the room refused", count)
	}
	rows := rig.rows(t)
	if row := saying(rows, "an answer the room refuses"); row == nil || row.Status != authority.AdmissionTerminal ||
		row.Outcome != authority.OutcomeCancelled || row.Attempts != 0 {
		t.Errorf("the refused member's message left %s", described(rows))
	}
	if live, err := rig.store.Workers().LiveWorker(ctx); err != nil || live {
		t.Errorf("a turn that never started left an execution: %v, %v", live, err)
	}
}
