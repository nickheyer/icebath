package room

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

// workLog captures zerolog output during a work-evidence test.
type workLog struct {
	mu      sync.Mutex
	written strings.Builder
}

// Write implements io.Writer for workLog.
func (w *workLog) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.written.Write(p)
}

// holds reports whether captured log output contains sub.
func (w *workLog) holds(sub string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Contains(w.written.String(), sub)
}

// testWorkLog redirects zerolog output to a new workLog for the test duration.
func testWorkLog(t *testing.T) *workLog {
	t.Helper()
	logged := &workLog{}
	was := log.Logger
	log.Logger = zerolog.New(logged)
	t.Cleanup(func() { log.Logger = was })
	return logged
}

// testRecord fetches the current work record for room, failing if absent.
func testRecord(t *testing.T, s *Store, room string) Evidence {
	t.Helper()
	evidence, ok, err := s.Evidence(t.Context(), room)
	testOK(t, "reading work record for room "+room, err)
	testTrue(t, "room "+room+" has a work record", ok)
	return evidence
}

// testCopyAt ingests a single-event replica hosted by install:home at epoch.
func testCopyAt(t *testing.T, s *Store, id string, epoch int64) {
	t.Helper()
	pushed := testPushed(t, id)
	pushed.Epoch, pushed.Work = epoch, nil
	_, err := s.Ingest(t.Context(), pushed)
	testOK(t, "ingesting replica for room "+id, err)
}

// testFill inserts a dummy work row for room "other" leaving free bytes below the 4 MiB quota.
func testFill(t *testing.T, s *Store, free int) {
	t.Helper()
	testRoom(t, s, "other")
	total := testValue[int](t, s, `SELECT `+workTotal)
	// Row overhead is 20 bytes plus room ("other"), revision 1, digest ("d"), authority ("install:a"), and epoch 1 (37 bytes total).
	testOK(t, "filling work storage quota", testTry(t, s, testWorkRow, "other", "install:a", 1, strings.Repeat("x", 4<<20-total-free-37)))
}

// TestWorkCapture verifies that work evidence snapshots track task/receipt transitions transactionally without blocking state changes on capture errors.
func TestWorkCapture(t *testing.T) {
	t.Run("test_driver_transitions_capture_without_manual_publication", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		said := testSay(t, s, made, "m1", "Hello.")
		task := testAdmit(t, s, 1, "bob", said)
		queued := testRecord(t, s, "room")
		testSame(t, "initial evidence revision", queued.Revision, 1)
		testSame(t, "initial partial reason", queued.Partial, "")
		testDeep(t, "initial evidence tasks", queued.Tasks, []EvidenceTask{{Task: task.Task, Thread: task.Thread, Turn: task.Turn,
			Source: said.Seq, Digest: task.Digest, Member: "bob", Answers: "work", Status: Queued}})
		testDeep(t, "epoch-1 disclosures", queued.Limits, evidenceLimits)
		testSame(t, "initial through seq", queued.Through, said.Seq)
		testOK(t, "validating initial evidence", queued.check("room"))
		testTrue(t, "evidence omits user prompts", !strings.Contains(testValue[string](t, s, `SELECT record FROM work`), "Answer the room."))
		_, err := s.Admit(ctx, task.Identity, task.Work, testLatest(t, s, "room"))
		testOK(t, "re-admitting identical task", err)
		testSame(t, "revision unchanged after idempotent admit", testRecord(t, s, "room").Revision, queued.Revision)
		lease, err := s.Acquire(ctx, made.Binding(), "p1", testHold)
		testOK(t, "acquiring room lease", err)
		_, err = s.Start(ctx, task.Identity, lease, 0)
		testOK(t, "starting task", err)
		running := testRecord(t, s, "room")
		testSame(t, "revision after start", running.Revision, queued.Revision+1)
		testSame(t, "task status after start", running.Tasks[0].Status, Running)
		testSame(t, "task generation after start", running.Tasks[0].Generation, 1)
		// Lease expires and the next leaseholder marks the task indeterminate, blocking further Start attempts.
		successor, _, lost := testTakeOver(t, s, made, "p2")
		testDeep(t, "lost tasks", lost, []Identity{task.Identity})
		unknown := testRecord(t, s, "room")
		testSame(t, "revision after task became indeterminate", unknown.Revision, running.Revision+1)
		testSame(t, "task status after expiry", unknown.Tasks[0].Status, Indeterminate)
		_, err = s.Start(ctx, task.Identity, successor, 0)
		testRefused(t, "starting indeterminate task under new lease", err, ErrTransition)
		testDeep(t, "evidence unchanged after refused start", testRecord(t, s, "room"), unknown)
		_, err = s.BeginStop(ctx, task.Identity, "stop-1", 0)
		testOK(t, "beginning stop for indeterminate task", err)
		testSame(t, "task status during stop", testRecord(t, s, "room").Tasks[0].Status, Stopping)
		_, err = s.CompleteStop(ctx, task.Identity, "stop-1", 1)
		testOK(t, "completing stop", err)
		testSame(t, "task status after stop", testRecord(t, s, "room").Tasks[0].Status, Cancelled)
		second := testAdmit(t, s, 2, "ann", said)
		halt, _, err := s.Stop(ctx, made.Binding(), "halt-1")
		testOK(t, "stopping room work", err)
		_, err = s.Cancel(ctx, second.Identity, "halt-1", 0)
		testOK(t, "cancelling queued task", err)
		stopped := testRecord(t, s, "room")
		testTrue(t, "evidence revision advanced after room halt", stopped.Revision > running.Revision)
		testSame(t, "recorded halt cancel id", stopped.Stop.Cancel, "halt-1")
		testSame(t, "recorded halt seq", stopped.Stop.Seq, halt.Seq)
		testSame(t, "cancelled task status", stopped.Tasks[1].Status, Cancelled)
		testSame(t, "cancelled task cancel id", stopped.Tasks[1].Cancel, "halt-1")
	})
	t.Run("test_broken_passive_evidence_does_not_authorize_or_block_stop", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		said := testSay(t, s, made, "m1", "Hello.")
		task := testAdmit(t, s, 1, "bob", said)
		testRecord(t, s, "room")
		testExec(t, s, `UPDATE work SET record = 'broken'`)
		logged := testWorkLog(t)
		cancelled, err := s.Cancel(ctx, task.Identity, "halt-1", 0)
		testOK(t, "cancelling task with corrupted work record", err)
		testSame(t, "cancelled task status", cancelled.Status, Cancelled)
		testTrue(t, "log records quarantining damaged work record", logged.holds("is damaged, marking it invalid"))
		testSame(t, "quarantined record disposition", testValue[string](t, s, `SELECT disposition FROM work`), "invalid")
		testSame(t, "quarantined record bytes", testValue[string](t, s, `SELECT record FROM work`), "broken")
		_, ok, err := s.Evidence(ctx, "room")
		testOK(t, "reading quarantined work record", err)
		testTrue(t, "quarantined work record returns ok=false", !ok)
		testTrue(t, "prior-invalid log message not emitted yet", !logged.holds("previously marked invalid"))
		testAdmit(t, s, 2, "ann", said)
		testTrue(t, "subsequent capture logs previously invalid record", logged.holds("previously marked invalid"))
		testSame(t, "work row count after subsequent capture", testValue[int](t, s, `SELECT COUNT(*) FROM work`), 1)
		testSame(t, "quarantined record preserved after subsequent capture", testValue[string](t, s, `SELECT record FROM work`), "broken")
		records, err := s.Records(ctx, "room")
		testOK(t, "listing room work records", err)
		testSame(t, "invalid records excluded from listing", len(records), 0)
	})
	t.Run("test_migration_preserves_bytes_invalid_rows_and_caller_transaction", func(t *testing.T) {
		// Capturing one room never alters another room's corrupted record, and quarantining preserves original bytes.
		s := testStore(t)
		damaged, healthy := testRoom(t, s, "room"), testRoom(t, s, "healthy")
		testAdmit(t, s, 1, "bob", testSay(t, s, damaged, "m1", "Hello."))
		testExec(t, s, `UPDATE work SET record = 'bad' WHERE room_id = 'room'`)
		testAdmit(t, s, 1, "bob", testSay(t, s, healthy, "m1", "Hello."))
		testSame(t, "corrupted record unaffected by healthy room capture", testValue[string](t, s, `SELECT disposition FROM work WHERE `+
			`room_id = 'room'`), "current")
		testAdmit(t, s, 2, "ann", testSay(t, s, damaged, "m2", "Again."))
		testSame(t, "corrupted record quarantined on own room capture", testValue[string](t, s, `SELECT disposition || ' ' || record FROM `+
			`work WHERE room_id = 'room'`), "invalid bad")
		testRaised(t, "mutating quarantined work record", testTry(t, s, `UPDATE work SET record = 'r' WHERE room_id = 'room'`), testEarlier)
	})
	t.Run("partial bounds when exceeding task limit", func(t *testing.T) {
		s := testStore(t)
		made := testRoom(t, s, "room")
		said := testSay(t, s, made, "m1", "Hello.")
		for n := 1; n <= evidenceTasks+1; n++ {
			testAdmit(t, s, n, "bob", said)
		}
		record := testRecord(t, s, "room")
		testSame(t, "partial reason on overflow", record.Partial, PartialBounds)
		testSame(t, "empty tasks on overflow", len(record.Tasks), 0)
	})
	t.Run("partial unsupported on corrupted task digest", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		said := testSay(t, s, made, "m1", "Hello.")
		first := testAdmit(t, s, 1, "bob", said)
		second := testAdmit(t, s, 2, "ann", said)
		before := testRecord(t, s, "room")
		testExec(t, s, `UPDATE tasks SET digest = 'damaged' WHERE id = ?`, second.Task)
		_, err := s.Cancel(ctx, first.Identity, "halt-1", 0)
		testOK(t, "cancelling sibling task", err)
		record := testRecord(t, s, "room")
		testSame(t, "partial reason for corrupted task", record.Partial, PartialUnsupported)
		testSame(t, "empty tasks on unsupported record", len(record.Tasks), 0)
		testSame(t, "revision incremented on partial record", record.Revision, before.Revision+1)
	})
	t.Run("partial missing when tasks table is absent", func(t *testing.T) {
		s := testStore(t)
		made := testFarRoom(t, s, "room")
		testExec(t, s, `DROP TABLE tasks`)
		_, err := s.SaveReceipt(t.Context(), Receipt{Room: "room", Task: "task-1", Generation: 1, Member: "rex", Authority: made.Authority,
			Epoch: 1, Installation: "install:peer", Profile: "work", Run: "run-1"})
		testOK(t, "saving receipt without tasks table", err)
		testSame(t, "partial reason when tasks table missing", testRecord(t, s, "room").Partial, PartialMissing)
	})
	t.Run("runs remain in evidence until outcome publication", func(t *testing.T) {
		// Unsettled remote receipts stay in evidence even when the local tasks row is absent, until a turn outcome is published.
		s := testStore(t)
		ctx := t.Context()
		made := testFarRoom(t, s, "far")
		said := testSay(t, s, made, "m1", "Hello.")
		task := testAdmit(t, s, 1, "rex", said)
		gone := Receipt{Room: "far", Task: "dtask:gone", Generation: 1, Member: "sam", Authority: made.Authority, Epoch: 1,
			Installation: "install:peer", Profile: "home", Run: "run-gone"}
		_, err := s.SaveReceipt(ctx, gone)
		testOK(t, "saving receipt without local task row", err)
		record := testRecord(t, s, "far")
		testSame(t, "partial reason for orphaned receipt", record.Partial, "")
		testDeep(t, "orphaned run in evidence", record.Runs, []EvidenceRun{{Task: "dtask:gone", Generation: 1,
			Member: "sam", Installation: "install:peer", Profile: "home", Run: "run-gone", Authority: made.Authority, Epoch: 1}})
		testExec(t, s, `INSERT INTO publications (room_id, task_id, kind, generation, seq) VALUES ('far', 'dtask:gone', ?, 0, ?)`,
			KindCancellation, said.Seq)
		_, err = s.SaveReceipt(ctx, Receipt{Room: "far", Task: task.Task, Generation: 1, Member: "rex", Authority: made.Authority, Epoch: 1,
			Installation: "install:peer", Profile: "work", Run: "run-1"})
		testOK(t, "saving receipt for second task", err)
		record = testRecord(t, s, "far")
		testDeep(t, "published run removed from evidence", record.Runs, []EvidenceRun{{
			Task: task.Task, Generation: 1, Member: "rex", Installation: "install:peer", Profile: "work", Run: "run-1",
			Authority: made.Authority, Epoch: 1}})
	})
	t.Run("non-hosted room skips work capture", func(t *testing.T) {
		// Evidence is captured only while this installation is the room authority.
		s := testStore(t)
		ctx := t.Context()
		made := testFarRoom(t, s, "far")
		task := testAdmit(t, s, 1, "rex", testSay(t, s, made, "m1", "Hello."))
		_, err := s.Demote(ctx, "far", "install:next", 2)
		testOK(t, "demoting room", err)
		_, err = s.SaveReceipt(ctx, Receipt{Room: "far", Task: task.Task, Generation: 1, Member: "rex", Authority: made.Authority, Epoch: 1,
			Installation: "install:peer", Profile: "work", Run: "run-1"})
		testOK(t, "saving receipt after demotion", err)
		testSame(t, "work records after demotion", testValue[string](t, s, `SELECT group_concat(authority || ' ' || `+
			`disposition) FROM work`), made.Authority+" historical")
	})
	t.Run("quota-full work storage skips capture without failing write", func(t *testing.T) {
		s := testStore(t)
		made := testRoom(t, s, "room")
		said := testSay(t, s, made, "m1", "Hello.")
		testAdmit(t, s, 1, "bob", said)
		before := testRecord(t, s, "room")
		testFill(t, s, 50)
		task := testAdmit(t, s, 2, "ann", said)
		testSame(t, "admitted task status despite full work quota", task.Status, Queued)
		testSame(t, "evidence revision unchanged when full", testRecord(t, s, "room").Revision, before.Revision)
	})
}

// TestWorkLineage verifies that invalid authority history fails the outer transaction while per-event mismatches suppress evidence capture.
func TestWorkLineage(t *testing.T) {
	t.Run("test_a_receipt_for_a_room_without_a_committed_lineage_rolls_back", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testFarRoom(t, s, "room")
		_, err := s.Demote(ctx, "room", "install:x", 3)
		testOK(t, "demoting room at epoch 3", err)
		_, err = s.SaveReceipt(ctx, Receipt{Room: "room", Task: "task-1", Generation: 1, Member: "rex", Authority: made.Authority, Epoch: 1,
			Installation: "install:peer", Profile: "work", Run: "run-1"})
		testWords(t, "saving receipt with broken lineage", err, "Authority transfer at event 2 in room room does not follow the previous host.")
		testRefused(t, "saving receipt with broken lineage", err, ErrInvalid)
		_, ok, err := s.Receipt(ctx, "room", "task-1", 1)
		testOK(t, "checking rolled-back receipt", err)
		testTrue(t, "receipt rolled back", !ok)
	})
	t.Run("test_a_receipt_checks_the_claim_lineage_of_a_promoted_room", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		self, err := s.Authority(ctx)
		testOK(t, "reading store authority", err)
		testCopyAt(t, s, "valid", 1)
		testCopyAt(t, s, "skipped", 3)
		_, err = s.Promote(ctx, "valid", "", "")
		testOK(t, "promoting valid replica", err)
		receipt := Receipt{Room: "valid", Task: "task-1", Generation: 1, Member: "bob", Authority: self, Epoch: 2,
			Installation: "install:home", Profile: "work", Run: "run-1"}
		_, err = s.SaveReceipt(ctx, receipt)
		testOK(t, "saving receipt for promoted room", err)
		_, ok, err := s.Receipt(ctx, "valid", "task-1", 1)
		testOK(t, "reading saved receipt", err)
		testTrue(t, "saved receipt exists", ok)
		// Promote validates lineage inside the same write transaction and rolls back skipped-epoch claims.
		_, err = s.Promote(ctx, "skipped", "", "")
		testWords(t, "promoting replica at epoch 3", err, "Authority transfer at event 2 in room skipped does not follow the previous host.")
		testRefused(t, "promoting replica at epoch 3", err, ErrInvalid)
		_, err = s.Replica(ctx, "skipped", false)
		testOK(t, "replica intact after failed promotion", err)
		_, err = s.Room(ctx, "skipped", true)
		testRefused(t, "room absent after failed promotion", err, ErrNoRoom)
	})
	t.Run("authority history spans", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		self, err := s.Authority(ctx)
		testOK(t, "reading store authority", err)
		testRoom(t, s, "local")
		spans, err := s.History(ctx, "local")
		testOK(t, "reading history for local room", err)
		testDeep(t, "history for local room", spans, []Span{{Authority: self, Epoch: 1}})
		testCopyAt(t, s, "copy", 1)
		_, err = s.Promote(ctx, "copy", "", "")
		testOK(t, "promoting replica", err)
		_, err = s.Demote(ctx, "copy", "install:third", 3)
		testOK(t, "demoting promoted room", err)
		spans, err = s.History(ctx, "copy")
		testOK(t, "reading history after transfers", err)
		testDeep(t, "history after transfers", spans, []Span{{Authority: "install:home", Epoch: 1},
			{Authority: self, Epoch: 2, From: 2}, {Authority: "install:third", Epoch: 3, From: 3}})
	})
	// tests/persistence_sqlite/gateway/test_hosted_history_parity.py
	t.Run("test_a_handed_off_room_reads_one_unbroken_chain", func(t *testing.T) {
		// Round-trip transfer sequence (loss, remote host event, claim back) must produce an unbroken lineage chain.
		s := testStore(t)
		ctx := t.Context()
		self, err := s.Authority(ctx)
		testOK(t, "reading store authority", err)
		testSay(t, s, testRoom(t, s, "room"), "m1", "Hello.")
		given, err := s.Demote(ctx, "room", "install:b", 2)
		testOK(t, "demoting room to install:b", err)
		next, err := json.Marshal(Actor{Kind: ActorHost, ID: "install:b"})
		testOK(t, "marshaling remote host actor", err)
		halt, err := json.Marshal(Halt{Cancel: "halt-b"})
		testOK(t, "marshaling remote halt payload", err)
		handing, err := json.Marshal(handover())
		testOK(t, "marshaling handover actor", err)
		claim, err := json.Marshal(Claim{Previous: "install:b", Authority: self, Epoch: 3})
		testOK(t, "marshaling claim payload", err)
		insert := `INSERT INTO events (room_id, seq, id, kind, actor, epoch, payload, created_at) VALUES ('room', ?, ?, ?, ?, ?, ?, 0)`
		testExec(t, s, insert, given.Latest+1, "host:halt-b", KindHalt, string(next), 2, string(halt))
		testExec(t, s, insert, given.Latest+2, claimID(3), KindClaim, string(handing), 3, string(claim))
		testExec(t, s, `UPDATE rooms SET authority = ?, epoch = 3, next_seq = ? WHERE id = 'room'`, self, given.Latest+3)
		spans, err := s.History(ctx, "room")
		testOK(t, "reading history after round-trip transfer", err)
		testDeep(t, "history after round-trip transfer", spans, []Span{{Authority: self, Epoch: 1},
			{Authority: "install:b", Epoch: 2, From: given.Latest}, {Authority: self, Epoch: 3, From: given.Latest + 2}})
		// Validated spans allow evidence staging for the returned room.
		lineage, err := digestOf(spans)
		testOK(t, "computing lineage digest", err)
		staged, ready := testStaged(t, s, "room", "copy-1", 100)
		testTrue(t, "evidence ready for returned room", ready)
		testSame(t, "evidence lineage digest", staged.Lineage, lineage)
		testDeep(t, "evidence epoch-3 disclosures", staged.Limits, limitsOf(3))
		testSame(t, "evidence stop record", staged.Stop, EvidenceStop{Seq: given.Latest + 1, Cancel: "halt-b"})
		testSame(t, "stored evidence matches staged digest", testRecord(t, s, "room").Digest, staged.Digest)
	})
	t.Run("unexplained host epoch fails enclosing write", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "plain")
		said := testSay(t, s, made, "m1", "Hello.")
		testExec(t, s, `UPDATE rooms SET epoch = 2 WHERE id = 'plain'`)
		_, err := s.History(ctx, "plain")
		testWords(t, "reading history with unexplained epoch", err, "Room plain log does not explain how it reached epoch 2.")
		_, err = s.Admit(ctx, testIdentity("plain", 1), testWork("bob", said, 1), testLatest(t, s, "plain"))
		testRefused(t, "admitting task with unexplained epoch", err, ErrInvalid)
		testSame(t, "no tasks persisted on failure", testValue[int](t, s, `SELECT COUNT(*) FROM tasks`), 0)
		testCopyAt(t, s, "copy", 1)
		_, err = s.Promote(ctx, "copy", "", "")
		testOK(t, "promoting replica", err)
		testExec(t, s, `UPDATE events SET actor = ? WHERE room_id = 'copy' AND seq = 2`, `{"kind":"system","id":"room-control"}`)
		_, err = s.History(ctx, "copy")
		testWords(t, "reading history with forged claim actor", err, "Authority transfer at event 2 in room copy has an invalid system actor.")
	})
	t.Run("event epoch mismatch skips evidence capture", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testCopyAt(t, s, "copy", 1)
		promoted, err := s.Promote(ctx, "copy", "", "")
		testOK(t, "promoting replica", err)
		before := testRecord(t, s, "copy")
		testDeep(t, "successor evidence disclosures", before.Limits, append(append([]string{}, evidenceLimits...),
			successorLimit))
		said := testSay(t, s, promoted, "m1", "Hello.")
		testExec(t, s, `UPDATE events SET epoch = 1 WHERE room_id = 'copy' AND seq = ?`, said.Seq)
		_, err = s.Admit(ctx, testIdentity("copy", 1), testWork("bob", said, 1), testLatest(t, s, "copy"))
		testOK(t, "admitting task despite event epoch mismatch", err)
		after := testRecord(t, s, "copy")
		testSame(t, "evidence revision unchanged on event mismatch", after.Revision, before.Revision)
		testSame(t, "prior evidence tasks preserved", len(after.Tasks), 0)
	})
}

// TestWorkRecordCheck exercises every invariant checked by Evidence.check.
func TestWorkRecordCheck(t *testing.T) {
	good := *testPushed(t, "room").Work
	testOK(t, "validating baseline evidence", good.check("room"))
	task := EvidenceTask{Task: "task-1", Thread: "main", Turn: "turn-1", Source: 1, Digest: good.Digest, Member: "ann", Answers: "default",
		Status: Queued}
	run := EvidenceRun{Task: "task-1", Generation: 1, Member: "rex", Installation: "install:peer", Profile: "work", Run: "run-1",
		Authority: "install:home", Epoch: 1}
	for _, broken := range []struct {
		what string
		edit func(*Evidence)
	}{
		{"zero epoch", func(e *Evidence) { e.Epoch = 0 }},
		{"non-digest roster", func(e *Evidence) { e.Roster = "roster" }},
		{"uppercase anchor", func(e *Evidence) { e.Anchor = strings.ToUpper(e.Anchor) }},
		{"epoch-1 limits at epoch 2", func(e *Evidence) { e.Epoch = 2 }},
		{"missing limit disclosure", func(e *Evidence) { e.Limits = e.Limits[1:] }},
		{"unknown partial code", func(e *Evidence) { e.Partial = "unknown" }},
		{"partial code with non-empty tasks", func(e *Evidence) { e.Partial, e.Tasks = PartialBounds, []EvidenceTask{task} }},
		{"stop seq past through", func(e *Evidence) { e.Stop.Seq = 2 }},
		{"task source past through", func(e *Evidence) { bad := task; bad.Source = 2; e.Tasks = []EvidenceTask{bad} }},
		{"unknown task status", func(e *Evidence) { bad := task; bad.Status = "lost"; e.Tasks = []EvidenceTask{bad} }},
		{"duplicate task", func(e *Evidence) { e.Tasks = []EvidenceTask{task, task} }},
		{"blank task answers", func(e *Evidence) { bad := task; bad.Answers = " "; e.Tasks = []EvidenceTask{bad} }},
		{"zero run generation", func(e *Evidence) { bad := run; bad.Generation = 0; e.Runs = []EvidenceRun{bad} }},
		{"wrong authority in epoch 1 run", func(e *Evidence) {
			bad := run
			bad.Authority = "install:other"
			e.Runs = []EvidenceRun{bad}
		}},
		{"duplicate run", func(e *Evidence) { e.Runs = []EvidenceRun{run, run} }},
		{"invalid run session id", func(e *Evidence) { bad := run; bad.Session = "a session"; e.Runs = []EvidenceRun{bad} }},
	} {
		changed := good
		broken.edit(&changed)
		digest, err := changed.digest()
		testOK(t, "computing digest for "+broken.what, err)
		changed.Digest = digest
		testRefused(t, "rejecting evidence with "+broken.what, changed.check("room"), ErrInvalid)
	}
	listed := good
	listed.Tasks, listed.Runs = []EvidenceTask{task}, []EvidenceRun{run}
	digest, err := listed.digest()
	testOK(t, "computing digest for populated evidence", err)
	listed.Digest = digest
	testOK(t, "validating populated evidence", listed.check("room"))
	changed := good
	changed.Revision = 7
	testOK(t, "validating evidence with updated revision", changed.check("room"))
	changed.Through = 2
	testRefused(t, "rejecting evidence with mismatched digest", changed.check("room"), ErrInvalid)
	testRefused(t, "rejecting evidence for wrong room", good.check("other"), ErrInvalid)
	encoded, err := json.Marshal(good)
	testOK(t, "marshaling baseline evidence", err)
	testTrue(t, "baseline evidence within byte limit", len(encoded) <= evidenceBytes)
}
