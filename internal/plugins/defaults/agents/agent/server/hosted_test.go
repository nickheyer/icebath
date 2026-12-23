package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	runs "github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
)

// hostedOwner is the principal owning the room in these tests.
const hostedOwner = authority.Principal("uid:1000")

// hostedRequest is the admission request ID for a room member reply attempt.
const hostedRequest = `hosted:[{"room_id":"room-1","task_id":"task-1","thread_id":"thread-1","turn_id":"turn-1"},1]`

// roomCheck stubs a room membership guard, tracking Ready, Hold, and release calls.
type roomCheck struct {
	mu       sync.Mutex
	refusing bool
	broken   error
	readied  int
	held     []string
	released int
}

func (c *roomCheck) Ready(context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readied++
	return c.broken
}

func (c *roomCheck) Hold(_ context.Context, operation string) (func(), error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.held = append(c.held, operation)
	if c.refusing {
		return nil, authority.MemberRefused()
	}
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.released++
	}, nil
}

// asked returns the Ready count, held operations, and release count.
func (c *roomCheck) asked() (int, []string, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.readied, slices.Clone(c.held), c.released
}

// hostedRow returns the ledger admission row for hostedRequest in the rig's session, or nil if absent.
func hostedRow(t *testing.T, rig *ledgerRig) *authority.Admission {
	t.Helper()
	row, err := rig.store.Ledger().Find(t.Context(), hostedOwner, rig.id, hostedRequest)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

// TestMemberRefusalsAreSaidWithTheirDetail verifies that member-check refusals and check errors preserve detail and fail the turn.
func TestMemberRefusalsAreSaidWithTheirDetail(t *testing.T) {
	for _, refused := range []error{authority.MemberRefused(), fmt.Errorf("admitting: %w", authority.MemberRefused())} {
		if got := refusalOf(refused); got != errMemberRefused() {
			t.Errorf("refusalOf(%v) = %q, want errMemberRefused", refused, got)
		}
		if !refusedFor(refused) {
			t.Errorf("refusedFor(%v) = false, want true", refused)
		}
	}
	if !strings.Contains(errMemberRefused().Error(), authority.MemberDetail) {
		t.Errorf("errMemberRefused = %q, missing detail %q", errMemberRefused(), authority.MemberDetail)
	}
	broken := errors.New("The rooms file can't be opened.")
	failed := &unchecked{broken}
	if !refusedFor(failed) || !errors.Is(failed, broken) {
		t.Error("unchecked error must fail the turn and wrap its underlying error")
	}
	if msg := refusalOf(failed).Error(); !strings.Contains(msg, "Could not verify") || !strings.Contains(msg, broken.Error()) {
		t.Errorf("refusalOf(unchecked) = %q, missing context or cause", msg)
	}
}

// TestAMemberInputIsAdmittedBehindItsCheck verifies that hosted inputs are admitted behind the room guard for both queued and direct-run
// paths and release all guard locks.
func TestAMemberInputIsAdmittedBehindItsCheck(t *testing.T) {
	t.Run("as it queues", func(t *testing.T) {
		rig := ledgered(t, false)
		ctx := t.Context()
		check := &roomCheck{}
		tk := newTicket()
		if err := rig.a.submit(ctx, rig.id, queued{text: "From the room.", auto: true, ticket: tk, principal: hostedOwner,
			request: hostedRequest, hosted: check}); err != nil {
			t.Fatal(err)
		}
		if end := turnOver(t, tk); end.err != nil || end.reply != "ok" {
			t.Fatalf("member turn ended with %q, %v", end.reply, end.err)
		}
		hostedAdmitted(t, rig, check, "From the room.")
	})
	t.Run("as its turn begins", func(t *testing.T) {
		rig := ledgered(t, false)
		check := &roomCheck{}
		reply, err := rig.a.Drives(nil).Drive(t.Context(), &runs.Run{Request: runs.Request{Profile: "default", Session: rig.id,
			Text: "From the room.", Instructions: "Answer as a member of the room.", Principal: hostedOwner, RequestID: hostedRequest,
			Hosted: check}})
		if err != nil || reply.Text != "ok" || reply.Failure != "" {
			t.Fatalf("member run ended as %+v, %v", reply, err)
		}
		hostedAdmitted(t, rig, check, "From the room.")
	})
}

// hostedAdmitted verifies that the hosted input was admitted once, completed, and released all guard locks.
func hostedAdmitted(t *testing.T, rig *ledgerRig, check *roomCheck, text string) {
	t.Helper()
	row := hostedRow(t, rig)
	if row == nil || row.Principal != hostedOwner || row.Request != hostedRequest || textIn(row.Payload) != text ||
		row.Status != authority.AdmissionTerminal || row.Outcome != authority.OutcomeCompleted {
		t.Fatalf("unexpected member admission state: %s", described(rig.rows(t)))
	}
	if mine := saying(rig.rows(t), text); mine == nil || mine.ID != row.ID {
		t.Errorf("member input admitted more than once: %s", described(rig.rows(t)))
	}
	readied, held, released := check.asked()
	if readied == 0 || !slices.Contains(held, authority.GuardSubmit) || released != len(held) {
		t.Errorf("guard readied=%d ops=%v released=%d", readied, held, released)
	}
}

// TestAMemberInputTheCheckRefusesIsNotAdmitted verifies that rejected or failing room checks block admission and surface their error.
func TestAMemberInputTheCheckRefusesIsNotAdmitted(t *testing.T) {
	for _, c := range []struct {
		name  string
		check *roomCheck
		want  string
	}{
		{"refused", &roomCheck{refusing: true}, authority.MemberDetail},
		{"the rooms can't be opened", &roomCheck{broken: errors.New("The rooms file can't be opened.")}, "The rooms file can't be opened."},
	} {
		t.Run(c.name+" as it queues", func(t *testing.T) {
			rig := ledgered(t, false)
			tk := newTicket()
			if err := rig.a.submit(t.Context(), rig.id, queued{text: "From the room.", auto: true, ticket: tk, principal: hostedOwner,
				request: hostedRequest, hosted: c.check}); err != nil {
				t.Fatal(err)
			}
			end := turnOver(t, tk)
			if end.err == nil || !strings.Contains(end.err.Error(), c.want) {
				t.Fatalf("member turn ended with %v, want substring %q", end.err, c.want)
			}
			hostedRefused(t, rig, c.check)
		})
		t.Run(c.name+" as its turn begins", func(t *testing.T) {
			rig := ledgered(t, false)
			check := &roomCheck{refusing: c.check.refusing, broken: c.check.broken}
			reply, err := rig.a.Drives(nil).Drive(t.Context(), &runs.Run{Request: runs.Request{Profile: "default", Session: rig.id,
				Text: "From the room.", Instructions: "Answer as a member of the room.", Principal: hostedOwner, RequestID: hostedRequest,
				Hosted: check}})
			if err != nil || !strings.Contains(reply.Failure, c.want) {
				t.Fatalf("member run ended as %+v, %v, want failure containing %q", reply, err, c.want)
			}
			hostedRefused(t, rig, check)
		})
	}
}

// TestARoomMembersInputsAreLeftToTheRoom verifies that stale hosted inputs from a previous owner are cancelled or finalized on takeover
// without running.
func TestARoomMembersInputsAreLeftToTheRoom(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	epoch, err := ledgerEpoch(ctx, rig.store)
	if err != nil {
		t.Fatal(err)
	}
	admitted := func(request, text string) authority.Admission {
		t.Helper()
		row, created, err := rig.store.Ledger().Admit(ctx, authority.Input{Epoch: epoch, Principal: hostedOwner, Session: rig.id,
			Request: request, Payload: map[string]any{"text": text}})
		if err != nil || !created {
			t.Fatalf("admit(%q) failed: %v", text, err)
		}
		return row
	}
	cut := admitted(hostedRequest, "Cut short.")
	claimed, _, err := rig.store.Ledger().Claim(ctx, epoch, rig.id, nil, authority.HeadAt(cut.ID))
	if err != nil || claimed == nil {
		t.Fatalf("claim failed: %v", err)
	}
	if _, err := rig.store.Ledger().MarkUnknown(ctx, claimed.Fence(), cut.ID, nil); err != nil {
		t.Fatalf("mark unknown failed: %v", err)
	}
	waited := admitted(hostedRequest+":2", "Waited.")
	rig.run(t)
	if got := rig.row(t, waited.ID); got.Status != authority.AdmissionTerminal || got.Outcome != authority.OutcomeCancelled {
		t.Errorf("queued hosted input status=%s outcome=%s, want terminal cancelled", got.Status, got.Outcome)
	}
	if got := rig.row(t, cut.ID); got.Status != authority.AdmissionTerminal {
		t.Errorf("cut-short hosted turn status=%s, want terminal", got.Status)
	}
	if lost, err := cutOff(ctx, rig.store, rig.id); err != nil || len(lost) != 0 {
		t.Errorf("cutOff() = %s, %v; want empty", described(lost), err)
	}
	if rig.wire.count() != 0 {
		t.Errorf("hosted inputs started %d turns, want 0", rig.wire.count())
	}
}

// hostedRefused verifies that a rejected hosted input did not create a ledger row, start a turn, or leak guard locks.
func hostedRefused(t *testing.T, rig *ledgerRig, check *roomCheck) {
	t.Helper()
	if row := hostedRow(t, rig); row != nil {
		t.Errorf("refused hosted input was admitted: %s", described(rig.rows(t)))
	}
	if rig.wire.count() != 0 {
		t.Errorf("refused hosted input started %d turns, want 0", rig.wire.count())
	}
	readied, held, released := check.asked()
	if readied == 0 {
		t.Error("member check Ready was never called")
	}
	if !check.refusing && released != len(held) || check.refusing && released != 0 {
		t.Errorf("member check ops=%v released=%d", held, released)
	}
}
