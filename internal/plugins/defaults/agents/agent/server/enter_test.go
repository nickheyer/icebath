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

// hedgedWords is the boundary notice for turns that may have executed actions before failing.
const hedgedWords = "This turn did not finish. Some of its actions may already have run, so check what they did before you send it again."

// stored returns the settled result object for admission row id.
func stored(t *testing.T, rig *ledgerRig, id string) *jsonx.Object {
	t.Helper()
	settled, err := rig.store.Ledger().SettledResult(t.Context(), id, nil)
	if err != nil || settled == nil {
		t.Fatalf("row %s missing settled result: %v", id, err)
	}
	inner, _ := settled.Result.Value("result").(*jsonx.Object)
	return inner
}

// lastRead returns the last model-visible message in the session.
func lastRead(t *testing.T, rig *ledgerRig) *sessionsv1.Message {
	t.Helper()
	read, err := rig.store.Messages(t.Context(), rig.id, sessions.Model)
	if err != nil || len(read) == 0 {
		t.Fatalf("session missing model-visible messages: %v", err)
	}
	return read[len(read)-1]
}

// failedTurns counts failed_turn boundary messages in the session.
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

// TestBoundaryOfReadsTheEndOfTheTranscript checks boundaryOf across empty, closed, open, tool-calling, and prior-tool transcripts.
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
		t.Fatalf("empty transcript returned %+v, want nil", b)
	}
	appended(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_SYSTEM, Text: "Session system rules."})
	if b := boundary(0); b != nil {
		t.Fatalf("system-only transcript returned %+v, want nil", b)
	}
	ask := appended(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "an ask"})
	if b := boundary(0); b == nil || b.Notice != failedTurnNotice || b.ReplaceAfter == nil || *b.ReplaceAfter != 0 {
		t.Fatalf("open user message returned %+v", b)
	}
	// A trailing system row leaves the user message as the last conversational turn.
	appended(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_SYSTEM, Text: "A note the model reads."})
	if b := boundary(0); b == nil || b.Notice != failedTurnNotice {
		t.Fatalf("user message followed by system row returned %+v", b)
	}
	appended(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "lookup",
		Arguments: "{}"}}})
	if b := boundary(ask); b == nil || b.Notice != "" || *b.ReplaceAfter != ask {
		t.Fatalf("tool call after mark returned %+v", b)
	}
	result := appended(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "call-1", ToolName: "lookup", Text: "found it"})
	if b := boundary(ask); b == nil || b.Notice != "" {
		t.Fatalf("tool result after mark returned %+v", b)
	}
	// Tools from an earlier turn below mark do not affect the current turn.
	appended(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "a later ask"})
	if b := boundary(result); b == nil || b.Notice != failedTurnNotice || *b.ReplaceAfter != result {
		t.Fatalf("user message after earlier tools returned %+v", b)
	}
	appended(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "the answer"})
	if b := boundary(0); b != nil {
		t.Fatalf("closed transcript returned %+v, want nil", b)
	}
}

// TestSettleTurnClosesWhatTheTurnLeftOpen checks settleTurn outcomes, failed-turn boundaries, and unknown marking on shutdown.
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
		t.Fatalf("failed turn settled as %s %s", row.Status, row.Outcome)
	}
	if last := lastRead(t, rig); last.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || last.GetDisplay() != "failed_turn" ||
		last.GetText() != failedTurnNotice {
		t.Fatalf("failed turn without tools ended with %v", last)
	}
	if result := stored(t, rig, row.ID); result.Value("failed") != true || result.Value("completed") != false {
		t.Errorf("failed turn result = %v", result)
	}
	c = rig.claim(t, "a tool ask")
	call := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "lookup", Arguments: "{}"}}}
	appended(user("a tool ask"), call, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "call-1", ToolName: "lookup", Text: "found"})
	settle(c, turnFailed)
	if last := lastRead(t, rig); last.GetDisplay() != "failed_turn" || last.GetText() != hedgedWords {
		t.Fatalf("failed turn with tools ended with %v", last)
	}
	c = rig.claim(t, "an answered ask")
	appended(user("an answered ask"), &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "the answer"})
	if row := settle(c, turnFailed); row.Outcome != authority.OutcomeFailed {
		t.Fatalf("failed turn with reply settled as %s", row.Outcome)
	}
	if last := lastRead(t, rig); last.GetText() != "the answer" {
		t.Fatalf("closed failed turn unexpectedly received boundary: %v", last)
	}
	c = rig.claim(t, "a refused ask")
	appended(user("a refused ask"))
	if row := settle(c, turnRefused); row.Outcome != authority.OutcomeFailed {
		t.Fatalf("refused turn settled as %s", row.Outcome)
	}
	if last := lastRead(t, rig); last.GetText() != "a refused ask" || failedTurns(t, rig) != 2 {
		t.Fatalf("refused turn unexpectedly received boundary: %v", last)
	}
	c = rig.claim(t, "a stopped ask")
	row = settle(c, turnStopped)
	if row.Outcome != authority.OutcomeInterrupted || stored(t, rig, row.ID).Value("interrupted") != true || failedTurns(t, rig) != 2 {
		t.Fatalf("stopped turn settled as %s", row.Outcome)
	}
	c = rig.claim(t, "a good ask")
	r.mu.Lock()
	r.final = "the final answer"
	r.mu.Unlock()
	row = settle(c, turnComplete)
	if result := stored(t, rig, row.ID); row.Outcome != authority.OutcomeCompleted || result.Value("final_response") != "the final answer" ||
		result.Value("failed") != false {
		t.Fatalf("completed turn settled as %s with %v", row.Outcome, result)
	}
	// A turn without a claim does not settle anything.
	rig.a.settleTurn(r, nil, turnFailed)
	c = rig.claim(t, "a closing ask")
	rig.a.cancel()
	rig.a.settleTurn(r, c, turnStopped)
	if row := rig.row(t, c.admission); row.Status != authority.AdmissionUnknown {
		t.Fatalf("shutdown-interrupted turn status = %s, want unknown", row.Status)
	}
	if lost, err := sessionsserver.LostTurns(ctx, rig.store, rig.id); err != nil || len(lost) != 1 || lost[0].ID != c.admission {
		t.Errorf("lost turns = %v, %v", lost, err)
	}
}

// TestFailedTurnsAreClosedInTheLedger checks that failed turns close with failed_turn boundaries while safety-refused turns settle failed
// without boundaries.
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
		t.Fatal("failed turn unexpectedly succeeded")
	}
	rows := rig.rows(t)
	if row := saying(rows, "break, please"); row == nil || row.Status != authority.AdmissionTerminal || row.Outcome != authority.OutcomeFailed ||
		row.Attempts != 1 {
		t.Fatalf("failed turn left %s", described(rows))
	}
	if last := lastRead(t, rig); last.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || last.GetDisplay() != "failed_turn" ||
		last.GetText() != failedTurnNotice {
		t.Fatalf("failed turn ended with %v", last)
	}
	rig.wire.answer("", nil, true)
	refused := newTicket()
	if err := rig.a.wrote(ctx, rig.id, writing{text: "the blocked ask", surface: "tui", turn: refused}); err != nil {
		t.Fatal(err)
	}
	if end := turnOver(t, refused); end.err == nil {
		t.Fatal("refused turn unexpectedly succeeded")
	}
	rows = rig.rows(t)
	if row := saying(rows, "the blocked ask"); row == nil || row.Status != authority.AdmissionTerminal || row.Outcome != authority.OutcomeFailed {
		t.Fatalf("refused turn left %s", described(rows))
	}
	if count := failedTurns(t, rig); count != 1 {
		t.Errorf("failed-turn boundary count = %d, want 1", count)
	}
	shown, err := rig.store.Messages(ctx, rig.id, sessions.Display)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(shown, func(m *sessionsv1.Message) bool {
		return m.GetText() == "the blocked ask" && m.GetDisplay() == sessions.RefusedKind
	}) {
		t.Error("refused message is not marked as refused")
	}
}

// TestStoppingIcebathLeavesTheTurnCutShort checks that stopping mid-turn leaves the admission row unknown for recovery.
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
		t.Errorf("shutdown-stopped turn ended as %+v, want stopped=true", end)
	}
	rows := rig.rows(t)
	row := saying(rows, "a long job")
	if row == nil || row.Status != authority.AdmissionUnknown || row.Attempts != 1 || row.Outcome != "" {
		t.Fatalf("shutdown-stopped turn left %s", described(rows))
	}
	if lost, err := sessionsserver.LostTurns(ctx, rig.store, rig.id); err != nil || len(lost) != 1 || lost[0].ID != row.ID {
		t.Errorf("lost turns = %v, %v", lost, err)
	}
}

// TestAFailedSettlementLeavesTheTurnCutShort checks that a failed settlement leaves the turn unknown and /continue recovers it.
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
		t.Fatalf("turn ended with %q, %v", end.reply, end.err)
	}
	rows := rig.rows(t)
	row := saying(rows, "settle me")
	if row == nil || row.Status != authority.AdmissionUnknown || row.Attempts != 1 {
		t.Fatalf("turn with failed settlement left %s", described(rows))
	}
	cutWords := errCutOff().Error()
	if err := rig.a.wrote(ctx, rig.id, writing{text: "meanwhile", surface: "tui"}); err != nil {
		t.Fatal(err)
	}
	heard(t, events, echo("meanwhile")+"\n\n"+refusedMark+cutWords)
	for _, refused := range []struct {
		refusal *fault.Refusal
		words   string
	}{
		{fault.Refuse(fault.ReasonSessionBusy, "session_id", "another conversation turn is running"), errSessionBusy().Error()},
		{fault.Refuse(fault.ReasonUnknownExecution, "session_id", "another session turn is cut short"), cutWords},
	} {
		rig.faults.failing(nil, refused.refusal)
		if note, err := rig.a.Continue(ctx, rig.id); err == nil || !strings.Contains(err.Error(), refused.words) {
			t.Errorf("/continue with %s returned %q, %v", refused.refusal.Reason, note, err)
		}
		if row := rig.row(t, row.ID); row.Status != authority.AdmissionUnknown || row.Attempts != 1 {
			t.Errorf("refused /continue moved turn to %s (%d attempts)", row.Status, row.Attempts)
		}
	}
	rig.faults.failing(nil, nil)
	if note, err := rig.a.Continue(ctx, rig.id); err != nil || note != "Resuming the interrupted reply." {
		t.Fatalf("/continue returned %q, %v", note, err)
	}
	rows = rig.until(t, "reclaimed turn settled", settled("settle me", authority.OutcomeCompleted))
	if row := saying(rows, "settle me"); row.Attempts != 2 || saying(rows, "meanwhile") != nil {
		t.Errorf("reclaimed turn left %s", described(rows))
	}
}

// TestATurnOutOfQueueOrderLeavesTheQueue checks that reordered queued messages run without a claim and cancel their queue row.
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
		t.Errorf("next turn prompt = %q, want moved ahead", asked)
	}
	if asked := rig.wire.next(t); !strings.Contains(asked, "first in line") {
		t.Errorf("last turn prompt = %q, want first in line", asked)
	}
	rows := rig.until(t, "first in line settled", settled("first in line", authority.OutcomeCompleted))
	if row := saying(rows, "first in line"); row.Attempts != 1 {
		t.Errorf("first in line left %s", described(rows))
	}
	if row := saying(rows, "moved ahead"); row.Status != authority.AdmissionTerminal || row.Outcome != authority.OutcomeCancelled ||
		row.Attempts != 0 {
		t.Errorf("moved ahead left %s", described(rows))
	}
}

// TestAnInputNothingHoldsLeavesTheFrontOfTheQueue checks that dropFront preserves tracked admissions and cancels orphaned queue rows.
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
		t.Fatalf("run ledger tracking = %q, %v for admitted input", row, failure)
	}
	if !rig.a.waitsFor(r, key) || rig.a.dropFront(ctx, rig.store, r, rig.id) {
		t.Fatal("tracked input was dropped from front of queue")
	}
	if got := rig.row(t, row); got.Status != authority.AdmissionQueued {
		t.Fatalf("tracked input status = %s, want queued", got.Status)
	}
	r.ledger.forget(key)
	if rig.a.waitsFor(r, key) || !rig.a.dropFront(ctx, rig.store, r, rig.id) {
		t.Fatal("untracked input remained at front of queue")
	}
	if got := rig.row(t, row); got.Status != authority.AdmissionTerminal || got.Outcome != authority.OutcomeCancelled {
		t.Fatalf("untracked input = %s %s, want terminal cancelled", got.Status, got.Outcome)
	}
	orphan := rig.admit(t, authority.PrincipalLocal.With("gone"), map[string]any{"text": "left behind"})
	tk := newTicket()
	if err := rig.a.wrote(ctx, rig.id, writing{text: "mine", surface: "tui", turn: tk}); err != nil {
		t.Fatal(err)
	}
	turnOver(t, tk)
	rows := rig.rows(t)
	if left := saying(rows, "left behind"); left == nil || left.ID != orphan.ID || left.Outcome != authority.OutcomeCancelled {
		t.Errorf("orphaned input = %s", described(rows))
	}
	if mine := saying(rows, "mine"); mine == nil || mine.Outcome != authority.OutcomeCompleted || mine.Attempts != 1 {
		t.Errorf("new message left %s", described(rows))
	}
}

// TestAClaimRefusalNoLostTurnExplainsIsNotWaitedOn checks that unexplained unknown-execution refusals retry up to claimTries before
// cancelling.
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
		t.Fatalf("retried turn failed: %v", end.err)
	}
	if row := saying(rig.rows(t), "claimed on the second try"); row == nil || row.Outcome != authority.OutcomeCompleted || row.Attempts != 1 ||
		rig.faults.claimed() != 2 {
		t.Fatalf("retried turn left %s after %d claims", described(rig.rows(t)), rig.faults.claimed())
	}
	rig.faults.refuse(claimTries)
	if err := rig.a.wrote(ctx, rig.id, writing{text: "never claimed", surface: "tui"}); err != nil {
		t.Fatal(err)
	}
	heard(t, events, refusedMark+errCutOff().Error())
	if err := r.ledger.settled(ctx); err != nil {
		t.Fatal(err)
	}
	rows := rig.rows(t)
	if row := saying(rows, "never claimed"); row == nil || row.Status != authority.AdmissionTerminal || row.Outcome != authority.OutcomeCancelled {
		t.Errorf("unclaimed message left %s", described(rows))
	}
	r.mu.Lock()
	awaiting := r.awaiting
	r.mu.Unlock()
	if awaiting || rig.faults.claimed() != 2+claimTries || rig.wire.count() != 1 || len(queuedTexts(r)) != 0 {
		t.Errorf("unclaimed message awaiting=%v claims=%d requests=%d", awaiting, rig.faults.claimed(), rig.wire.count())
	}
}

// TestARunsMessageWaitsUnderItsRow checks that a run's message blocked behind a cut-short turn keeps its row and settings until resolved.
func TestARunsMessageWaitsUnderItsRow(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	r := rig.run(t)
	events := watching(t, r)
	rig.cut(t, map[string]any{"text": "cut short"})
	// A message from a run's skill command applies the run's per-turn settings.
	r.mu.Lock()
	r.push(queued{text: "from a skill", auto: true, wants: &wants{settings: map[string]any{agentconfig.ChatInstructions: "Answer briefly."}}})
	err := rig.a.kick(r)
	r.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	heard(t, events, refusedMark+errCutOff().Error())
	r.mu.Lock()
	waiting := slices.Clone(r.queue)
	r.mu.Unlock()
	rows := rig.rows(t)
	row := saying(rows, "from a skill")
	if len(waiting) != 1 || row == nil || waiting[0].admission != keyOf(*row) || row.Status != authority.AdmissionQueued {
		t.Fatalf("waiting run message = %+v with %s", waiting, described(rows))
	}
	if _, err := sessionsserver.DiscardTurns(ctx, rig.store, rig.id, nil); err != nil {
		t.Fatal(err)
	}
	rows = rig.until(t, "run message settled", settled("from a skill", authority.OutcomeCompleted))
	admitted := slices.DeleteFunc(slices.Clone(rows), func(row authority.Admission) bool { return textIn(row.Payload) != "from a skill" })
	if len(admitted) != 1 || admitted[0].ID != row.ID || admitted[0].Attempts != 1 {
		t.Errorf("run message left %s", described(rows))
	}
	if !strings.Contains(rig.wire.lastSystem(), "Answer briefly.") {
		t.Errorf("run message system prompt = %q, want Answer briefly.", rig.wire.lastSystem())
	}
}

// TestATurnStoppedBeforeItsClaimGivesItsInputBack checks that cancelled turns withdraw their admission unless stopping for shutdown.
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
				t.Fatalf("cancelled pre-claim returned %+v, %v", c, err)
			}
			if err := r.ledger.settled(ctx); err != nil {
				t.Fatal(err)
			}
			got := rig.row(t, row)
			if closing && got.Status != authority.AdmissionQueued || !closing && (got.Status != authority.AdmissionTerminal ||
				got.Outcome != authority.OutcomeCancelled) {
				t.Errorf("pre-claim cancelled input = %s %s", got.Status, got.Outcome)
			}
			if known, _ := r.ledger.known(key); known != "" {
				t.Error("run still tracks released input")
			}
		})
	}
}

// TestATurnThatEndsWellSupersedesTurnsCutShort checks that a completed turn resolves earlier cut-short turns without adding boundaries.
func TestATurnThatEndsWellSupersedesTurnsCutShort(t *testing.T) {
	rig := ledgered(t, false)
	r := rig.run(t)
	lost := rig.cut(t, map[string]any{"text": "an old ask"})
	// A process-initiated turn (e.g., for a background result) supersedes the cut-short turn.
	if err := rig.a.deliver(r, tools.Notice{Text: "The background job finished."}, tools.Author{}); err != nil {
		t.Fatal(err)
	}
	rows := rig.until(t, "cut-short turn superseded", settled("an old ask", authority.OutcomeInterrupted))
	if row := saying(rows, "an old ask"); row.ID != lost.ID || row.Attempts != 1 {
		t.Errorf("cut-short turn left %s", described(rows))
	}
	if count := failedTurns(t, rig); count != 0 {
		t.Errorf("superseded turn left %d failed-turn boundaries", count)
	}
}

// wentQuiet waits until the run publishes Busy=false.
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
			t.Fatal("run did not become idle")
		}
	}
}

// TestEveryRootTurnRunsAsAnExecution checks that root turns create and finish bounded worker executions at each session generation.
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
		t.Fatalf("admitted turn stream=%v rows=%s", admitted, described(rig.rows(t)))
	}
	if at := admitted.At(); at.Execution != workers.AdmissionExecution(row.ID) || at.Session != rig.id || at.Generation != 1 ||
		row.Generation != 1 || at.Sequence < 2 {
		t.Fatalf("admitted turn writes at %+v for row generation %d", at, row.Generation)
	}
	if live, err := rig.store.Workers().LiveWorker(ctx); err != nil || !live {
		t.Fatalf("live worker during turn = %v, %v", live, err)
	}
	release()
	if end := turnOver(t, tk); end.err != nil || end.reply != "ok" {
		t.Fatalf("admitted turn ended with %q, %v", end.reply, end.err)
	}
	if err := workers.Finish(ctx, admitted); err == nil {
		t.Error("late write to finished admitted turn succeeded")
	}
	// A process-initiated turn creates its own turn execution at the next generation.
	again := rig.wire.hold()
	defer again()
	if err := rig.a.deliver(r, tools.Notice{Text: "The background job finished."}, tools.Author{}); err != nil {
		t.Fatal(err)
	}
	rig.wire.next(t)
	// Drain prior events so the next Busy=false marks this turn's end.
	for len(events) > 0 {
		<-events
	}
	r.mu.Lock()
	own := r.stream
	r.mu.Unlock()
	if own == nil {
		t.Fatal("background-result turn ran without an execution stream")
	}
	if at := own.At(); !strings.HasPrefix(at.Execution, workers.TurnPrefix+rig.id+":") || at.Session != rig.id || at.Generation != 2 {
		t.Fatalf("background-result turn writes at %+v", at)
	}
	again()
	wentQuiet(t, events)
	if err := workers.Finish(ctx, own); err == nil {
		t.Error("late write to finished background-result turn succeeded")
	}
	if live, err := rig.store.Workers().LiveWorker(ctx); err != nil || live {
		t.Errorf("execution outlived turn: live=%v err=%v", live, err)
	}
	session, err := rig.store.Get(ctx, rig.id)
	if err != nil || session.GetRuntimeGeneration() != 2 {
		t.Errorf("session generation = %d after two turns, err=%v", session.GetRuntimeGeneration(), err)
	}
	if kinds := rig.faults.startedKinds(); !slices.Equal(kinds, []workers.Kind{workers.KindCron, workers.KindCompute}) {
		t.Errorf("started worker kinds = %v", kinds)
	}
}

// TestARootTurnWaitsForTheLeaseOfItsConversation checks that a root turn waits for an active conversation lease, notifies clients, and
// releases it on exit.
func TestARootTurnWaitsForTheLeaseOfItsConversation(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	r := rig.run(t)
	events := watching(t, r)
	coordination := rig.store.Coordination()
	other := authority.LeaseHolder(rig.a.sessions.Key(), "another-turn")
	if took, err := coordination.TryTurnLease(ctx, rig.id, other, authority.TurnLeaseTTL, authority.StorePatience); err != nil || !took {
		t.Fatalf("other holder failed to acquire lease: %v, %v", took, err)
	}
	tk := newTicket()
	if err := rig.a.wrote(ctx, rig.id, writing{text: "after the other turn", surface: "tui", turn: tk}); err != nil {
		t.Fatal(err)
	}
	heard(t, events, leaseWaitNote)
	if count := rig.wire.count(); count != 0 {
		t.Fatalf("%d requests sent while another holder owned the lease", count)
	}
	if err := coordination.ReleaseTurnLease(ctx, rig.id, other); err != nil {
		t.Fatal(err)
	}
	if end := turnOver(t, tk); end.err != nil || end.reply != "ok" {
		t.Fatalf("turn after lease ended with %q, %v", end.reply, end.err)
	}
	if active := coordination.ActiveTurnLeases(ctx, "default"); len(active) != 0 {
		t.Errorf("turn retained lease %v after completion", active)
	}
}

// enteringGuard is a mock authority.MemberGuard that records checked operations and counts granted releases.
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

// TestAHostedInputGoesPastAnInputARoomLeft checks that a hosted room message bypasses an orphaned admission and runs GuardExecute before
// claiming.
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
		t.Fatalf("orphaned room row was not admitted: %v", err)
	}
	guard := &enteringGuard{}
	reply, err := Driver{Agent: rig.a}.Drive(ctx, &runs.Run{Request: runs.Request{Session: rig.id, Text: "the member's answer",
		Principal: owner, RequestID: `hosted:[{"room_id":"room-1","task_id":"task-1","thread_id":"thread-1","turn_id":"turn-1"},2]`,
		Hosted: guard}})
	if err != nil || reply.Text != "ok" || reply.Failure != "" {
		t.Fatalf("member message ended as %+v, %v", reply, err)
	}
	rows := rig.rows(t)
	if row := saying(rows, "a try the room left"); row == nil || row.ID != left.ID || row.Status != authority.AdmissionTerminal ||
		row.Outcome != authority.OutcomeCancelled {
		t.Errorf("orphaned room row = %s", described(rows))
	}
	if row := saying(rows, "the member's answer"); row == nil || row.Outcome != authority.OutcomeCompleted || row.Attempts != 1 {
		t.Errorf("member message left %s", described(rows))
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	if !slices.Contains(guard.checked, authority.GuardExecute) || guard.released != guard.passed {
		t.Errorf("member guard checked %v and released %d of %d", guard.checked, guard.released, guard.passed)
	}
}

// TestARefusedMemberStartsNoTurn checks that a room member refused by GuardExecute cancels the admission without starting a turn.
func TestARefusedMemberStartsNoTurn(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	rig.run(t)
	guard := &enteringGuard{refused: map[string]bool{authority.GuardExecute: true}}
	reply, err := Driver{Agent: rig.a}.Drive(ctx, &runs.Run{Request: runs.Request{Session: rig.id, Text: "an answer the room refuses",
		Principal: authority.PrincipalLocal.With("room-owner"),
		RequestID: `hosted:[{"room_id":"room-1","task_id":"task-2","thread_id":"thread-1","turn_id":"turn-2"},1]`, Hosted: guard}})
	if err != nil || reply.Failure == "" || reply.Text != "" {
		t.Fatalf("refused member message ended as %+v, %v", reply, err)
	}
	if count := rig.wire.count(); count != 0 {
		t.Errorf("%d requests sent for refused member, want 0", count)
	}
	rows := rig.rows(t)
	if row := saying(rows, "an answer the room refuses"); row == nil || row.Status != authority.AdmissionTerminal ||
		row.Outcome != authority.OutcomeCancelled || row.Attempts != 0 {
		t.Errorf("refused member message left %s", described(rows))
	}
	if live, err := rig.store.Workers().LiveWorker(ctx); err != nil || live {
		t.Errorf("unstarted turn left live execution: %v, %v", live, err)
	}
}
