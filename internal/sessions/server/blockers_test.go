package server

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// blocking is an in-memory store whose deletes answer with the refusals of script in turn, then succeed. Its ledger holds the lost turns
// of lost, which a discard resolves.
type blocking struct {
	sessions.Store
	script   []error
	mutated  int
	lost     []authority.Admission
	resolved []string
}

func (b *blocking) Stores() map[string]sessions.Store { return map[string]sessions.Store{"sqlite": b} }

func (b *blocking) Get(_ context.Context, id string) (*sessionsv1.Session, error) {
	return &sessionsv1.Session{Id: id, Profile: "default", RuntimeRevision: int64(b.mutated)}, nil
}

func (b *blocking) Lineage(_ context.Context, id string) ([]string, error) { return []string{id}, nil }

func (b *blocking) Epochs() authority.Epochs { return blockingEpochs{} }

func (b *blocking) Runtime() authority.Runtime { return blockingRuntime{b: b} }

func (b *blocking) Ledger() authority.Admissions { return blockingLedger{b: b} }

type blockingEpochs struct{}

func (blockingEpochs) BeginEpoch(context.Context, string) (authority.Epoch, error) { return 1, nil }

func (blockingEpochs) CurrentEpoch(context.Context) (authority.Epoch, bool, error) {
	return 1, true, nil
}

type blockingRuntime struct {
	authority.Runtime
	b *blocking
}

func (r blockingRuntime) Mutate(_ context.Context, _ authority.Epoch, m authority.Mutation) (authority.Mutated, error) {
	r.b.mutated++
	if len(r.b.script) > 0 {
		refused := r.b.script[0]
		r.b.script = r.b.script[1:]
		return authority.Mutated{}, refused
	}
	return authority.Mutated{Result: map[string]any{"deleted_ids": []any{m.Session, "child"}}}, nil
}

type blockingLedger struct {
	authority.Admissions
	b *blocking
}

func (l blockingLedger) ListUnknown(context.Context) ([]authority.Admission, error) {
	return slices.Clone(l.b.lost), nil
}

func (l blockingLedger) ResolveUnknown(_ context.Context, _ authority.Epoch, admission string, generation authority.Generation, _ string,
	_ *authority.CapturedResult) (authority.Admission, error) {
	l.b.resolved = append(l.b.resolved, admission)
	l.b.lost = slices.DeleteFunc(l.b.lost, func(a authority.Admission) bool { return a.ID == admission })
	return authority.Admission{ID: admission, Status: authority.AdmissionTerminal, Outcome: authority.OutcomeInterrupted,
		Generation: generation}, nil
}

// unqueuing is a registrant that runs sessions and takes the queued messages out of the ones it is asked about.
type unqueuing struct {
	asked    []string
	released int
	took     bool
}

func (u *unqueuing) Stores() map[string]sessions.Store { return nil }

func (u *unqueuing) Unblock(_ context.Context, session string) (bool, func(), error) {
	u.asked = append(u.asked, session)
	return u.took, func() { u.released++ }, nil
}

// TestDeleteClearsWhatBlocksIt verifies that a delete with clear_blockers discards the lost turn of the session the refusal names, takes
// out the queued messages of the session the next refusal names, deletes, and lets go of what it opened for that.
func TestDeleteClearsWhatBlocksIt(t *testing.T) {
	store := &blocking{
		script: []error{
			fault.RefuseSession(fault.ReasonUnknownExecution, "session_id", "work on session child stopped without a known outcome", "child"),
			fault.RefuseSession(fault.ReasonSessionBusy, "session_id", "session child has work running", "child"),
		},
		lost: []authority.Admission{{Seq: 1, ID: "adm-1", Session: "child", Status: authority.AdmissionUnknown, Generation: 2,
			Created: time.Unix(1_700_000_000, 0)}},
	}
	queues := &unqueuing{took: true}
	srv := servedBy(t, store)
	srv.sessions.Register(queues)
	deleted, err := srv.Delete(t.Context(), &sessionsv1.DeleteRequest{Id: "root", ClearBlockers: true})
	if err != nil {
		t.Fatalf("Delete with clear_blockers = %v", err)
	}
	if !slices.Equal(deleted.GetIds(), []string{"root", "child"}) || store.mutated != 3 {
		t.Errorf("deleted %v after %d tries, want [root child] after 3", deleted.GetIds(), store.mutated)
	}
	if !slices.Equal(store.resolved, []string{"adm-1"}) || !slices.Equal(queues.asked, []string{"child"}) || queues.released != 1 {
		t.Errorf("resolved %v, unqueued %v, released %d times, want [adm-1], [child], once", store.resolved, queues.asked, queues.released)
	}
}

// TestDeleteNamesTheBlockAndItsSlashCommand verifies that a blocked delete without clear_blockers changes nothing, names the blocking
// session in the refusal detail and says which slash command clears the block, and that a block nobody clears ends the delete.
func TestDeleteNamesTheBlockAndItsSlashCommand(t *testing.T) {
	store := &blocking{script: []error{fault.RefuseSession(fault.ReasonSessionBusy, "session_id", "session child has work running", "child")}}
	srv := servedBy(t, store)
	_, err := srv.Delete(t.Context(), &sessionsv1.DeleteRequest{Id: "root"})
	refusal, ok := fault.Refused(err)
	if !ok || refusal.Reason != fault.ReasonSessionBusy || refusal.Session != "child" || connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("blocked Delete = %v, want a session_busy refusal naming child", err)
	}
	if text := err.Error(); !strings.Contains(text, "Session child") || !strings.Contains(text, "/queue clear") {
		t.Errorf("blocked Delete says %q, want the session and /queue clear", text)
	}
	lost := &blocking{script: []error{fault.RefuseSession(fault.ReasonUnknownExecution, "session_id", "work stopped", "root")}}
	if _, err := servedBy(t, lost).Delete(t.Context(), &sessionsv1.DeleteRequest{Id: "root"}); !strings.Contains(err.Error(), "/discard") {
		t.Errorf("Delete blocked by a lost turn says %v, want /discard", err)
	}
	stuck := &blocking{script: []error{fault.RefuseSession(fault.ReasonSessionBusy, "session_id", "busy", "child"),
		fault.RefuseSession(fault.ReasonSessionBusy, "session_id", "busy", "child")}}
	idle := &unqueuing{took: false}
	stuckService := servedBy(t, stuck)
	stuckService.sessions.Register(idle)
	if _, err := stuckService.Delete(t.Context(), &sessionsv1.DeleteRequest{Id: "root", ClearBlockers: true}); !strings.Contains(err.Error(),
		"/queue clear") || stuck.mutated != 1 || idle.released != 1 {
		t.Errorf("Delete of a session whose turn runs = %v after %d tries and %d releases, want the refusal after 1 try and 1 release",
			err, stuck.mutated, idle.released)
	}
}
