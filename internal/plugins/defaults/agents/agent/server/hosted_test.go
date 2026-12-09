package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	runs "github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
)

// hostedOwner is the owner of the room the inputs of these tests come from, which a member's input is admitted for
const hostedOwner = authority.Principal("uid:1000")

// hostedRequest is the request id of the try of a room member's reply these tests admit an input under
const hostedRequest = `hosted:[{"room_id":"room-1","task_id":"task-1","thread_id":"thread-1","turn_id":"turn-1"},1]`

// roomCheck is the member check of a room as the rooms store hands one to a member's reply. It counts what is asked of it: the readies,
// each operation held, and each hold let go. While refusing is set it refuses every operation as the rooms store refuses a member, and
// while broken is set it can't open the rooms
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

// asked returns how often the check was readied, the operations it held, and how many holds were let go
func (c *roomCheck) asked() (int, []string, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.readied, slices.Clone(c.held), c.released
}

// hostedRow returns the row of the ledger the room member's input holds in the rig's session, nil for none
func hostedRow(t *testing.T, rig *ledgerRig) *authority.Admission {
	t.Helper()
	row, err := rig.store.Ledger().Find(t.Context(), hostedOwner, rig.id, hostedRequest)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

// A refusal of the member check is said in words that carry its detail, which the room reads from the failure of its member's run, also
// wrapped. The input of a room member the ledger did not admit for another reason is refused too, said with why, so it never runs
// without its check
func TestMemberRefusalsAreSaidWithTheirDetail(t *testing.T) {
	for _, refused := range []error{authority.MemberRefused(), fmt.Errorf("admitting: %w", authority.MemberRefused())} {
		if got := refusalOf(refused); got != errMemberRefused {
			t.Errorf("%v is said as %q", refused, got)
		}
		if !refusedFor(refused) {
			t.Errorf("%v does not end its input's turn", refused)
		}
	}
	if !strings.Contains(errMemberRefused.Error(), authority.MemberDetail) {
		t.Errorf("a member refusal is said as %q, which does not carry its detail", errMemberRefused)
	}
	broken := errors.New("The rooms file can't be opened.")
	failed := &unchecked{broken}
	if !refusedFor(failed) || !errors.Is(failed, broken) {
		t.Error("an input whose member check could not run reads as one the ledger may run without its row")
	}
	if said := refusalOf(failed).Error(); !strings.Contains(said, "could not check") || !strings.Contains(said, broken.Error()) {
		t.Errorf("an input whose member check could not run is said as %q", said)
	}
}

// The input of a room member is admitted for the room's owner under the request id of the member's try, behind the member check of the
// room, and its turn runs once the check passes: as it queues behind a reply in progress, and as its turn begins when the run that sends
// it asks settings of its turn. Every hold of the check is let go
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
			t.Fatalf("the member's turn ended with %q, %v", end.reply, end.err)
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
			t.Fatalf("the member's run ended as %+v, %v", reply, err)
		}
		hostedAdmitted(t, rig, check, "From the room.")
	})
}

// hostedAdmitted checks that the member's input with the text holds its row for the room's owner under the request id of the try, that
// its turn completed, and that the check was readied, held for the admission and let go every time it was held
func hostedAdmitted(t *testing.T, rig *ledgerRig, check *roomCheck, text string) {
	t.Helper()
	row := hostedRow(t, rig)
	if row == nil || row.Principal != hostedOwner || row.Request != hostedRequest || textIn(row.Payload) != text ||
		row.Status != authority.AdmissionTerminal || row.Outcome != authority.OutcomeCompleted {
		t.Fatalf("the member's input left %s", described(rig.rows(t)))
	}
	if mine := saying(rig.rows(t), text); mine == nil || mine.ID != row.ID {
		t.Errorf("the member's input was admitted more than once: %s", described(rig.rows(t)))
	}
	readied, held, released := check.asked()
	if readied == 0 || !slices.Contains(held, authority.GuardSubmit) || released != len(held) {
		t.Errorf("the member check was readied %d times, held for %v and let go %d times", readied, held, released)
	}
}

// The input of a room member the member check refuses is not admitted and starts no turn: its turn ends with the refusal in words that
// carry its detail, as the message queues and as its turn begins. One whose check can't run is not admitted either, and its turn ends
// with why
func TestAMemberInputTheCheckRefusesIsNotAdmitted(t *testing.T) {
	for _, c := range []struct {
		name  string
		check *roomCheck
		says  string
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
			if end.err == nil || !strings.Contains(end.err.Error(), c.says) {
				t.Fatalf("the member's turn ended with %v, want words that say %q", end.err, c.says)
			}
			hostedRefused(t, rig, c.check)
		})
		t.Run(c.name+" as its turn begins", func(t *testing.T) {
			rig := ledgered(t, false)
			check := &roomCheck{refusing: c.check.refusing, broken: c.check.broken}
			reply, err := rig.a.Drives(nil).Drive(t.Context(), &runs.Run{Request: runs.Request{Profile: "default", Session: rig.id,
				Text: "From the room.", Instructions: "Answer as a member of the room.", Principal: hostedOwner, RequestID: hostedRequest,
				Hosted: check}})
			if err != nil || !strings.Contains(reply.Failure, c.says) {
				t.Fatalf("the member's run ended as %+v, %v, want a failure that says %q", reply, err, c.says)
			}
			hostedRefused(t, rig, check)
		})
	}
}

// The inputs of a room member that a process which took the session before left in its ledger are left to the room when this process
// takes the session: their member check lived in that process, so a queued one leaves the queue, and the turn of one that was cut short
// is resolved, so it holds the session's queue for no turn. Neither runs here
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
			t.Fatalf("the member's input %q was not admitted: %v", text, err)
		}
		return row
	}
	cut := admitted(hostedRequest, "Cut short.")
	claimed, _, err := rig.store.Ledger().Claim(ctx, epoch, rig.id, nil, authority.HeadAt(cut.ID))
	if err != nil || claimed == nil {
		t.Fatalf("the member's input was not claimed: %v", err)
	}
	if _, err := rig.store.Ledger().MarkUnknown(ctx, claimed.Fence(), cut.ID, nil); err != nil {
		t.Fatalf("the member's turn was not cut short: %v", err)
	}
	waited := admitted(hostedRequest+":2", "Waited.")
	rig.run(t)
	if got := rig.row(t, waited.ID); got.Status != authority.AdmissionTerminal || got.Outcome != authority.OutcomeCancelled {
		t.Errorf("the member's queued input is %s %s once the session was taken", got.Status, got.Outcome)
	}
	if got := rig.row(t, cut.ID); got.Status != authority.AdmissionTerminal {
		t.Errorf("the member's turn cut short is %s once the session was taken", got.Status)
	}
	if lost, err := cutOff(ctx, rig.store, rig.id); err != nil || len(lost) != 0 {
		t.Errorf("the session waits on %s, %v once the member's inputs were left to the room", described(lost), err)
	}
	if rig.wire.count() != 0 {
		t.Errorf("the member's inputs started %d turns", rig.wire.count())
	}
}

// hostedRefused checks that the member's input holds no row of the ledger, that no turn reached the provider, and that the check let go
// every hold it gave
func hostedRefused(t *testing.T, rig *ledgerRig, check *roomCheck) {
	t.Helper()
	if row := hostedRow(t, rig); row != nil {
		t.Errorf("the member's refused input was admitted: %s", described(rig.rows(t)))
	}
	if rig.wire.count() != 0 {
		t.Errorf("the member's refused input started %d turns", rig.wire.count())
	}
	readied, held, released := check.asked()
	if readied == 0 {
		t.Error("the member check was never readied")
	}
	if !check.refusing && released != len(held) || check.refusing && released != 0 {
		t.Errorf("the member check was held for %v and let go %d times", held, released)
	}
}
