package server

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
)

// unitRow writes a running unit of the rig's session with a task for each goal to the ledger through its owner verbs, owned by owner, and
// returns it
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
		t.Fatalf("the dispatch of %s answered %v and the stream %v, want the owner verbs to write it", id, err, stream)
	}
	return r
}

// unitOf returns the unit with the id as the ledger has it, nil when it has none
func unitOf(t *testing.T, rig *ledgerRig, id string) *record {
	t.Helper()
	for _, r := range rig.a.async.read() {
		if r.ID == id {
			return r
		}
	}
	return nil
}

// endUnit writes the end of the unit at the time given, with the message its session receives, the delivery given and the results
func endUnit(rig *ledgerRig, r *record, message string, at time.Time, delivery authority.DeliveryState, results ...*entry) {
	ended := *r
	ended.State, ended.Completed, ended.Message, ended.Title = string(authority.DelegationCompleted), at, message, "The unit "+r.ID+" ended."
	rig.a.async.complete(&ended, results, 1.5, delivery)
}

// finishedEntry returns the result of the task with the index in the status given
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
		t.Fatalf("the ledger has %+v, want the dispatched unit with its task and facts", read)
	}
	if read.origin != rig.id || read.delivery != authority.DeliveryPending || read.Read || read.Delivered {
		t.Fatalf("the row of the unit has origin %q and delivery %q, read %t, delivered %t", read.origin, read.delivery, read.Read, read.Delivered)
	}
	// A finished subagent replaces the earlier result of its task in the partial result, and the other task keeps its own
	b := &batch{unit: "deleg_row", cfg: rig.cfg.In("default")}
	g.recordChild(b, finishedEntry(0, "error"), false)
	g.recordChild(b, finishedEntry(1, "completed"), false)
	g.recordChild(b, finishedEntry(0, "completed"), false)
	// A subagent of a call that honours its parent's stop runs in the turn, and its row is the turn's result, not the ledger's
	g.recordChild(b, finishedEntry(1, "interrupted"), true)
	read = unitOf(t, rig, "deleg_row")
	if len(read.Results) != 2 {
		t.Fatalf("the partial result has %d entries, want 2", len(read.Results))
	}
	for _, e := range read.Results {
		if e.Status != "completed" {
			t.Fatalf("task %d of the partial result is %q, want the last result of each task", e.TaskIndex, e.Status)
		}
	}
	// The facts move through a revision of the row: the cost and the settling that the unit's goroutine writes
	if !g.update("deleg_row", func(kept *record) { kept.Cost, kept.Settled = 2.5, true }) {
		t.Fatal("the facts of the unit were not written")
	}
	if read = unitOf(t, rig, "deleg_row"); read.Cost != 2.5 || !read.Settled || read.By != "starter" {
		t.Fatalf("the facts read back are %+v, want the cost and the settling beside the earlier facts", read.facts)
	}
	// A revision against a row that moved since its read writes nothing, so a writer reads the row again
	c, _ := g.ledger()
	stale := read.updated
	if !g.update("deleg_row", func(kept *record) { kept.Announced = true }) {
		t.Fatal("the second revision was not written")
	}
	object, err := jsonObject(read.facts)
	if err != nil {
		t.Fatal(err)
	}
	if written, err := c.ReviseDelegation(t.Context(), "default", "deleg_row", object, stale); err != nil || written {
		t.Fatalf("a revision against a moved row answered %t, %v, want false with nothing written", written, err)
	}
	if !unitOf(t, rig, "deleg_row").Announced {
		t.Fatal("the stale revision undid the later write")
	}
	if g.update("deleg_none", func(kept *record) { kept.Cost = 1 }) {
		t.Fatal("a revision of a unit the ledger does not have answered written")
	}
	// The end writes the state, the message and title, and the results in one write
	endUnit(rig, read, "the message", time.Now(), authority.DeliveryPending, finishedEntry(0, "completed"), finishedEntry(1, "completed"))
	read = unitOf(t, rig, "deleg_row")
	if read.State != string(authority.DelegationCompleted) || read.Message != "the message" || read.Title != "The unit deleg_row ended." ||
		len(read.Results) != 2 || read.Completed.IsZero() || read.Read || read.Cost != 2.5 {
		t.Fatalf("the ended unit reads %+v", read)
	}
	// A quiet unit's result is for its starter alone, so its delivery is recorded as done and the session is never offered it
	quiet := unitRow(t, rig, "deleg_quiet", g.a.processKey(), "quiet goal")
	endUnit(rig, quiet, "for the starter", time.Now(), authority.DeliveryDelivered, finishedEntry(0, "completed"))
	if read = unitOf(t, rig, "deleg_quiet"); !read.Read || !read.Delivered || g.unread(read) {
		t.Fatalf("the quiet unit reads delivered %t, read %t, want its result delivered", read.Delivered, read.Read)
	}
	if out, ok := read.spawned("starter", "deleg_quiet-0"); !ok || !out.Done || out.State != "completed" || out.Summary != "summary of task 0" {
		t.Fatalf("the starter reads %+v, %t from the row, want the finished subagent", out, ok)
	}
}

func TestStartedUnitThatNeverRanLeavesTheLedger(t *testing.T) {
	rig := ledgered(t, false)
	g := rig.a.async
	r := unitRow(t, rig, "deleg_gone", g.a.processKey(), "a goal")
	g.withdraw(r, nil)
	if unitOf(t, rig, "deleg_gone") != nil {
		t.Fatal("the row of a unit that never started stayed in the ledger")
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
		t.Fatalf("the recovery settled %d units, want the one whose process is gone", settled)
	}
	dead := unitOf(t, rig, "deleg_dead")
	if dead.State != string(authority.DelegationUnknown) || dead.Completed.IsZero() || dead.delivery != authority.DeliveryPending {
		t.Fatalf("the abandoned unit reads %q, completed %v, delivery %q, want an unknown outcome waiting for its session", dead.State,
			dead.Completed, dead.delivery)
	}
	if !strings.Contains(dead.Message, "TASK 1/2: first goal  (status=completed") ||
		!strings.Contains(dead.Message, "TASK 2/2: second goal  (status=unknown") ||
		!strings.Contains(dead.Message, "Last persisted unit status: running") || dead.Title == "" {
		t.Fatalf("the abandoned unit's message is %q and title %q, want the recorded results named", dead.Message, dead.Title)
	}
	statuses := map[int]string{}
	for _, e := range dead.Results {
		statuses[e.TaskIndex] = e.Status
	}
	if statuses[0] != "completed" || statuses[1] != "unknown" {
		t.Fatalf("the abandoned unit's results are %v, want the recorded task kept and the other unknown", statuses)
	}
	if !g.unread(dead) || late(dead) || !g.owes(dead) {
		t.Fatal("the abandoned unit's result is not owed to its session as a result that starts a reply")
	}
	if live := unitOf(t, rig, "deleg_live"); live.State != string(authority.DelegationRunning) || !g.ownerAlive(live) {
		t.Fatalf("the unit of this process reads %q, want it running", live.State)
	}
	// A unit owned by this process, a running process, stays running, and a unit settled already is not settled again
	if settled := g.abandon(c, "default", func(*record) bool { return true }); settled != 0 {
		t.Fatalf("a second recovery settled %d units, want none", settled)
	}
}

func TestArchiveMovesAUnitThatOwesNothingToItsSession(t *testing.T) {
	rig := ledgered(t, false)
	g := rig.a.async
	done := unitRow(t, rig, "deleg_done", g.a.processKey(), "done goal")
	owing := unitRow(t, rig, "deleg_owing", g.a.processKey(), "owing goal")
	for _, r := range []*record{done, owing} {
		if !g.update(r.ID, func(kept *record) { kept.Settled = true }) {
			t.Fatal("the settling was not written")
		}
	}
	endUnit(rig, done, "read already", time.Now(), authority.DeliveryDelivered, finishedEntry(0, "error"))
	endUnit(rig, owing, "not read", time.Now(), authority.DeliveryPending, finishedEntry(0, "completed"))
	g.archive()
	if unitOf(t, rig, "deleg_done") != nil {
		t.Fatal("a unit that owes nothing stayed in the ledger")
	}
	if unitOf(t, rig, "deleg_owing") == nil {
		t.Fatal("a unit whose result its session does not have left the ledger")
	}
	kept := g.kept(t.Context(), []string{rig.id}, "", false)
	if len(kept) != 1 || kept[0].ID != "deleg_done" || kept[0].Message != "read already" || !kept[0].Read {
		t.Fatalf("the session keeps %+v, want the archived unit", kept)
	}
	if failed := g.kept(t.Context(), []string{rig.id}, "", true); len(failed) != 1 {
		t.Fatalf("the session keeps %d failed units, want the archived unit with a failed task", len(failed))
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
		t.Fatalf("the dispatch answered %v through %v, want the stream of the turn", err, through)
	}
	read := unitOf(t, rig, r.ID)
	if read == nil || read.execution != execution || read.Owner != g.a.processKey() || read.By != "starter" || read.State != r.State {
		t.Fatalf("the dispatched row reads %+v, want it owned by the execution with its facts", read)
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
		t.Fatalf("the unit writes through %v under %q, want the stream of its execution", writer, profile)
	}
	g.recordChild(&batch{unit: r.ID, cfg: rig.cfg.In("default")}, finishedEntry(0, "completed"), false)
	if read = unitOf(t, rig, r.ID); len(read.Results) != 1 || read.Results[0].Status != "completed" {
		t.Fatalf("the partial result through the stream reads %+v", read.Results)
	}
	before := stream.At().Sequence
	endUnit(rig, read, "the result", time.Now(), authority.DeliveryPending, finishedEntry(0, "completed"))
	if read = unitOf(t, rig, r.ID); read.State != string(authority.DelegationCompleted) || read.Message != "the result" {
		t.Fatalf("the end through the stream reads %+v", read)
	}
	if after := stream.At().Sequence; after != before+1 {
		t.Fatalf("the end moved the stream from %d to %d, want one receipt", before, after)
	}
	// Once the execution ended, the unit's row is written through the ledger's owner verbs
	g.executing(parent, nil)
	if writer, _ := g.writer(nil, r.ID); writer != nil {
		t.Fatal("the unit still writes through the stream of an execution that ended")
	}
	// A unit the turn dispatched and that never started leaves the ledger through the same stream
	g.executing(parent, stream)
	gone := &record{ID: "deleg_never", Session: rig.id, Profile: "default", Goals: []string{"a goal"}, Indexes: []int{0},
		State: string(authority.DelegationRunning), Dispatched: time.Now(), Owner: g.a.processKey()}
	gone.origin = gone.Session
	if through, err = g.dispatchRow(parent, gone); err != nil || through != stream {
		t.Fatalf("the second dispatch answered %v through %v", err, through)
	}
	g.withdraw(gone, through)
	if unitOf(t, rig, gone.ID) != nil {
		t.Fatal("the withdrawn unit stayed in the ledger")
	}
}

func TestMovedProfileTakesTheUnitsOfThisProcessAlong(t *testing.T) {
	rig := ledgered(t, false)
	g := rig.a.async
	r := unitRow(t, rig, "deleg_moved", g.a.processKey(), "a goal")
	// The unit stands for one this process runs, whose goroutine writes its row under the profile it was listed under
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
		t.Fatalf("the moved unit reads %+v, want it under the new name", read)
	}
	c, _ := g.ledger()
	if profile, err := g.profileOf(c, r.ID); err != nil || profile != "renamed" {
		t.Fatalf("this process writes the unit under %q, %v, want the new name", profile, err)
	}
	// Moving what moved already is no failure
	if _, err := rig.a.Move("default", "renamed"); err != nil {
		t.Fatal(err)
	}
}
