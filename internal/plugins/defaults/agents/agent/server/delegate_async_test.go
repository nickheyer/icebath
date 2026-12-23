package server

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
)

// unitRow dispatches a running ledger unit for the rig's session under owner and returns it.
func unitRow(t *testing.T, rig *ledgerRig, id, owner string, goals ...string) *record {
	t.Helper()
	r := &record{ID: id, Session: rig.id, Profile: "default", Role: "leaf", State: string(authority.DelegationRunning), Dispatched: time.Now(),
		Owner: owner, facts: facts{Conversation: "chat-" + id, By: "starter", Transcripts: map[string]string{}}}
	r.origin = rig.id
	for i, goal := range goals {
		r.Goals, r.Indexes, r.Subagents = append(r.Goals, goal), append(r.Indexes, i), append(r.Subagents, fmt.Sprintf("%s-%d", id, i))
	}
	stream, err := rig.a.async.dispatchRow(nil, r)
	if err != nil || stream != nil {
		t.Fatalf("dispatchRow(%s) = (%v, %v), want (nil, nil)", id, stream, err)
	}
	return r
}

// unitOf returns the ledger record for unit id, or nil if missing.
func unitOf(t *testing.T, rig *ledgerRig, id string) *record {
	t.Helper()
	for _, r := range rig.a.async.read() {
		if r.ID == id {
			return r
		}
	}
	return nil
}

// endUnit marks unit r completed at timestamp at with the given message, delivery state, and results.
func endUnit(rig *ledgerRig, r *record, message string, at time.Time, delivery authority.DeliveryState, results ...*entry) {
	ended := *r
	ended.State, ended.Completed, ended.Message, ended.Title = string(authority.DelegationCompleted), at, message, "The unit "+r.ID+" ended."
	rig.a.async.complete(&ended, results, 1.5, delivery)
}

// finishedEntry constructs a completed entry for task index with status.
func finishedEntry(index int, status string) *entry {
	summary := "summary of task " + fmt.Sprint(index)
	return &entry{TaskIndex: index, Status: status, Summary: &summary, Duration: 1}
}

func TestBackgroundUnitRowKeepsItsTaskFactsPartialResultsAndEnd(t *testing.T) {
	rig := ledgered(t, false)
	g := rig.a.async
	unitRow(t, rig, "deleg_row", g.a.processKey(), "first goal", "second goal")
	read := unitOf(t, rig, "deleg_row")
	if read == nil || read.State != string(authority.DelegationRunning) || read.Session != rig.id || read.Owner != g.a.processKey() ||
		!slices.Equal(read.Goals, []string{"first goal", "second goal"}) || !slices.Equal(read.Indexes, []int{0, 1}) || read.Role != "leaf" ||
		read.By != "starter" || read.Conversation != "chat-deleg_row" || !slices.Equal(read.Subagents, []string{"deleg_row-0", "deleg_row-1"}) {
		t.Fatalf("ledger record = %+v, want dispatched unit with task and facts", read)
	}
	if read.origin != rig.id || read.delivery != authority.DeliveryPending || read.Read || read.Delivered {
		t.Fatalf("row origin=%q delivery=%q read=%t delivered=%t", read.origin, read.delivery, read.Read, read.Delivered)
	}
	// Recording a new child result replaces prior results for that task index without affecting other tasks.
	b := &batch{unit: "deleg_row", cfg: rig.cfg.In("default")}
	g.recordChild(b, finishedEntry(0, "error"), false)
	g.recordChild(b, finishedEntry(1, "completed"), false)
	g.recordChild(b, finishedEntry(0, "completed"), false)
	// Synchronous calls honoring parent cancellation do not write to the delegation ledger.
	g.recordChild(b, finishedEntry(1, "interrupted"), true)
	read = unitOf(t, rig, "deleg_row")
	if len(read.Results) != 2 {
		t.Fatalf("partial result count = %d, want 2", len(read.Results))
	}
	for _, e := range read.Results {
		if e.Status != "completed" {
			t.Fatalf("task %d status = %q, want completed", e.TaskIndex, e.Status)
		}
	}
	// Facts update via optimistic-locking revision on the ledger row.
	if !g.update("deleg_row", func(kept *record) { kept.Cost, kept.Settled = 2.5, true }) {
		t.Fatal("failed to write unit facts")
	}
	if read = unitOf(t, rig, "deleg_row"); read.Cost != 2.5 || !read.Settled || read.By != "starter" {
		t.Fatalf("facts = %+v, want Cost=2.5, Settled=true, By=starter", read.facts)
	}
	// Revising with a stale timestamp fails without overwriting newer updates.
	c, _ := g.ledger()
	stale := read.updated
	if !g.update("deleg_row", func(kept *record) { kept.Announced = true }) {
		t.Fatal("second revision failed")
	}
	object, err := jsonObject(read.facts)
	if err != nil {
		t.Fatal(err)
	}
	if written, err := c.ReviseDelegation(t.Context(), "default", "deleg_row", object, stale); err != nil || written {
		t.Fatalf("stale ReviseDelegation = (%t, %v), want (false, nil)", written, err)
	}
	if !unitOf(t, rig, "deleg_row").Announced {
		t.Fatal("stale revision overwrote later write")
	}
	if g.update("deleg_none", func(kept *record) { kept.Cost = 1 }) {
		t.Fatal("updating missing unit unexpectedly succeeded")
	}
	// Completion writes state, message, title, and results atomically.
	endUnit(rig, read, "the message", time.Now(), authority.DeliveryPending, finishedEntry(0, "completed"), finishedEntry(1, "completed"))
	read = unitOf(t, rig, "deleg_row")
	if read.State != string(authority.DelegationCompleted) || read.Message != "the message" || read.Title != "The unit deleg_row ended." ||
		len(read.Results) != 2 || read.Completed.IsZero() || read.Read || read.Cost != 2.5 {
		t.Fatalf("completed unit = %+v", read)
	}
	// Quiet units mark delivery complete for the initiator and are not queued for the session.
	quiet := unitRow(t, rig, "deleg_quiet", g.a.processKey(), "quiet goal")
	endUnit(rig, quiet, "for the starter", time.Now(), authority.DeliveryDelivered, finishedEntry(0, "completed"))
	if read = unitOf(t, rig, "deleg_quiet"); !read.Read || !read.Delivered || g.unread(read) {
		t.Fatalf("quiet unit delivered=%t read=%t, want both true", read.Delivered, read.Read)
	}
	if out, ok := read.spawned("starter", "deleg_quiet-0"); !ok || !out.Done || out.State != "completed" || out.Summary != "summary of task 0" {
		t.Fatalf("spawned returned (%+v, %t), want completed child", out, ok)
	}
}

func TestStartedUnitThatNeverRanLeavesTheLedger(t *testing.T) {
	rig := ledgered(t, false)
	g := rig.a.async
	r := unitRow(t, rig, "deleg_gone", g.a.processKey(), "a goal")
	g.withdraw(r, nil)
	if unitOf(t, rig, "deleg_gone") != nil {
		t.Fatal("withdrawn unstarted unit remained in ledger")
	}
}

func TestAbandonSettlesTheUnitsWhoseProcessIsGone(t *testing.T) {
	rig := ledgered(t, false)
	g := rig.a.async
	unitRow(t, rig, "deleg_dead", "", "first goal", "second goal")
	unitRow(t, rig, "deleg_live", g.a.processKey(), "live goal")
	g.recordChild(&batch{unit: "deleg_dead", cfg: rig.cfg.In("default")}, finishedEntry(0, "completed"), false)
	c, _ := g.ledger()
	if settled := g.abandon(c, "default", func(r *record) bool { return r.ID != "deleg_live" }); settled != 1 {
		t.Fatalf("abandon settled %d units, want 1", settled)
	}
	dead := unitOf(t, rig, "deleg_dead")
	if dead.State != string(authority.DelegationUnknown) || dead.Completed.IsZero() || dead.delivery != authority.DeliveryPending {
		t.Fatalf("abandoned unit state=%q completed=%v delivery=%q, want unknown/non-zero/pending", dead.State,
			dead.Completed, dead.delivery)
	}
	if !strings.Contains(dead.Message, "TASK 1/2: first goal  (status=completed") ||
		!strings.Contains(dead.Message, "TASK 2/2: second goal  (status=unknown") ||
		!strings.Contains(dead.Message, "Last persisted unit status: running") || dead.Title == "" {
		t.Fatalf("abandoned unit message=%q title=%q, want recorded results and title", dead.Message, dead.Title)
	}
	statuses := map[int]string{}
	for _, e := range dead.Results {
		statuses[e.TaskIndex] = e.Status
	}
	if statuses[0] != "completed" || statuses[1] != "unknown" {
		t.Fatalf("abandoned unit results = %v, want task 0 completed and task 1 unknown", statuses)
	}
	if !g.unread(dead) || late(dead) || !g.owes(dead) {
		t.Fatal("abandoned unit should be owed to session as an unread non-late result")
	}
	if live := unitOf(t, rig, "deleg_live"); live.State != string(authority.DelegationRunning) || !g.ownerAlive(live) {
		t.Fatalf("live unit state = %q, want running", live.State)
	}
	// Live-owned and already-settled units are skipped on subsequent recovery passes.
	if settled := g.abandon(c, "default", func(*record) bool { return true }); settled != 0 {
		t.Fatalf("second recovery settled %d units, want 0", settled)
	}
}

func TestArchiveMovesAUnitThatOwesNothingToItsSession(t *testing.T) {
	rig := ledgered(t, false)
	g := rig.a.async
	done := unitRow(t, rig, "deleg_done", g.a.processKey(), "done goal")
	owing := unitRow(t, rig, "deleg_owing", g.a.processKey(), "owing goal")
	for _, r := range []*record{done, owing} {
		if !g.update(r.ID, func(kept *record) { kept.Settled = true }) {
			t.Fatal("failed to mark unit settled")
		}
	}
	endUnit(rig, done, "read already", time.Now(), authority.DeliveryDelivered, finishedEntry(0, "error"))
	endUnit(rig, owing, "not read", time.Now(), authority.DeliveryPending, finishedEntry(0, "completed"))
	g.archive()
	if unitOf(t, rig, "deleg_done") != nil {
		t.Fatal("settled unit remained in ledger")
	}
	if unitOf(t, rig, "deleg_owing") == nil {
		t.Fatal("undelivered unit was removed from ledger")
	}
	kept := g.kept(t.Context(), []string{rig.id}, "", false)
	if len(kept) != 1 || kept[0].ID != "deleg_done" || kept[0].Message != "read already" || !kept[0].Read {
		t.Fatalf("kept records = %+v, want archived unit", kept)
	}
	if failed := g.kept(t.Context(), []string{rig.id}, "", true); len(failed) != 1 {
		t.Fatalf("failed kept records = %d, want 1", len(failed))
	}
}

func TestUnitOfALiveExecutionWritesThroughItsStream(t *testing.T) {
	rig := ledgered(t, false)
	g := rig.a.async
	ctx := t.Context()
	epoch, err := rig.store.Epochs().BeginEpoch(ctx, "delegations")
	if err != nil {
		t.Fatal(err)
	}
	session, err := rig.store.Get(ctx, rig.id)
	if err != nil {
		t.Fatal(err)
	}
	generation := authority.Generation(session.GetRuntimeGeneration())
	execution, secret := workers.TurnExecution(rig.id), workers.NewSecret()
	if _, err := rig.store.Workers().Register(ctx, epoch, execution, rig.id, generation, workers.KindCompute, secret, false); err != nil {
		t.Fatal(err)
	}
	stream, err := workers.NewStream(ctx, rig.store.Workers(), workers.Opening{Execution: execution, Session: rig.id, Generation: generation,
		Proof: secret, Process: g.a.processKey()})
	if err != nil {
		t.Fatal(err)
	}
	parent := &run{}
	g.executing(parent, stream)
	r := &record{ID: "deleg_stream", Session: rig.id, Profile: "default", Goals: []string{"a goal"}, Indexes: []int{0}, Role: "leaf",
		State: string(authority.DelegationRunning), Dispatched: time.Now(), Owner: g.a.processKey(), facts: facts{By: "starter",
			Subagents: []string{"deleg_stream-0"}}}
	r.origin = r.Session
	through, err := g.dispatchRow(parent, r)
	if err != nil || through != stream {
		t.Fatalf("dispatchRow returned (%v, %v), want turn stream", through, err)
	}
	read := unitOf(t, rig, r.ID)
	if read == nil || read.execution != execution || read.Owner != g.a.processKey() || read.By != "starter" || read.State != r.State {
		t.Fatalf("dispatched row = %+v, want stream-owned row with facts", read)
	}
	g.mu.Lock()
	g.units[r.ID] = &unit{id: r.ID, b: &batch{parent: parent}, r: r, profile: "default", stream: stream}
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		delete(g.units, r.ID)
		g.mu.Unlock()
	}()
	if writer, profile := g.writer(nil, r.ID); writer != stream || profile != "default" {
		t.Fatalf("writer returned (%v, %q), want turn stream and default profile", writer, profile)
	}
	g.recordChild(&batch{unit: r.ID, cfg: rig.cfg.In("default")}, finishedEntry(0, "completed"), false)
	if read = unitOf(t, rig, r.ID); len(read.Results) != 1 || read.Results[0].Status != "completed" {
		t.Fatalf("stream partial results = %+v", read.Results)
	}
	before := stream.At().Sequence
	endUnit(rig, read, "the result", time.Now(), authority.DeliveryPending, finishedEntry(0, "completed"))
	if read = unitOf(t, rig, r.ID); read.State != string(authority.DelegationCompleted) || read.Message != "the result" {
		t.Fatalf("stream completed row = %+v", read)
	}
	if after := stream.At().Sequence; after != before+1 {
		t.Fatalf("stream sequence advanced from %d to %d, want +1", before, after)
	}
	// After the turn execution ends, unit writes fall back to direct ledger methods.
	g.executing(parent, nil)
	if writer, _ := g.writer(nil, r.ID); writer != nil {
		t.Fatal("unit still using ended execution stream")
	}
	// Unstarted units dispatched through the turn stream are withdrawn via the same stream.
	g.executing(parent, stream)
	gone := &record{ID: "deleg_never", Session: rig.id, Profile: "default", Goals: []string{"a goal"}, Indexes: []int{0},
		State: string(authority.DelegationRunning), Dispatched: time.Now(), Owner: g.a.processKey()}
	gone.origin = gone.Session
	if through, err = g.dispatchRow(parent, gone); err != nil || through != stream {
		t.Fatalf("second dispatchRow returned (%v, %v)", through, err)
	}
	g.withdraw(gone, through)
	if unitOf(t, rig, gone.ID) != nil {
		t.Fatal("withdrawn unit remained in ledger")
	}
}

func TestMovedProfileTakesTheUnitsOfThisProcessAlong(t *testing.T) {
	rig := ledgered(t, false)
	g := rig.a.async
	r := unitRow(t, rig, "deleg_moved", g.a.processKey(), "a goal")
	// Simulates an active unit with a goroutine tracking its current ledger profile.
	g.mu.Lock()
	g.units[r.ID] = &unit{id: r.ID, r: r, profile: "default"}
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		delete(g.units, r.ID)
		g.mu.Unlock()
	}()
	if _, err := rig.a.Move("default", "renamed"); err != nil {
		t.Fatal(err)
	}
	if read := unitOf(t, rig, r.ID); read == nil || read.Profile != "renamed" {
		t.Fatalf("moved unit = %+v, want profile=renamed", read)
	}
	c, _ := g.ledger()
	if profile, err := g.profileOf(c, r.ID); err != nil || profile != "renamed" {
		t.Fatalf("profileOf returned (%q, %v), want renamed", profile, err)
	}
	// Moving an already-moved profile succeeds as a no-op.
	if _, err := rig.a.Move("default", "renamed"); err != nil {
		t.Fatal(err)
	}
}
