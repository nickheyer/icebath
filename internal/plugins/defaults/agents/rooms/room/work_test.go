package room

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

// workLog holds what the logger wrote while a test of the work records ran, written and read under its lock
type workLog struct {
	mu      sync.Mutex
	written strings.Builder
}

// Keeps what the logger wrote
func (w *workLog) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.written.Write(p)
}

// holds reports whether the log holds the words
func (w *workLog) holds(words string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Contains(w.written.String(), words)
}

// testWorkLog has the logger write to a log of the test from now to the end of the test, and gives that log
func testWorkLog(t *testing.T) *workLog {
	t.Helper()
	logged := &workLog{}
	was := log.Logger
	log.Logger = zerolog.New(logged)
	t.Cleanup(func() { log.Logger = was })
	return logged
}

// testRecord reads the current work record of the room, which must be kept
func testRecord(t *testing.T, s *Store, room string) Evidence {
	t.Helper()
	evidence, ok, err := s.Evidence(t.Context(), room)
	testOK(t, "reading the work record of the room "+room, err)
	testTrue(t, "the room "+room+" keeps a work record", ok)
	return evidence
}

// testCopyAt keeps a copy of the room that install:home shares here, hosted there at the epoch, whose log holds the creation alone
func testCopyAt(t *testing.T, s *Store, id string, epoch int64) {
	t.Helper()
	pushed := testPushed(t, id)
	pushed.Epoch, pushed.Work = epoch, nil
	_, err := s.Ingest(t.Context(), pushed)
	testOK(t, "keeping a copy of the room "+id, err)
}

// testFill writes a record for the room other that leaves free bytes in the work tables, the room made first
func testFill(t *testing.T, s *Store, free int) {
	t.Helper()
	testRoom(t, s, "other")
	total := testValue[int](t, s, `SELECT `+workTotal)
	// A row takes 20 bytes, then the bytes of the room, the revision 1, the digest d, the host install:a and the epoch 1
	testOK(t, "filling the work tables", testTry(t, s, testWorkRow, "other", "install:a", 1, strings.Repeat("x", 4<<20-total-free-37)))
}

// The record of a room's work follows every change of its replies and receipts, in the write that made the change, and never holds a
// change back. Each subtest that ports an upstream case carries the upstream test name from tests/gateway/test_room_work_evidence.py and
// tests/gateway/test_room_work_transition_capture.py
func TestWorkCapture(t *testing.T) {
	t.Run("test_driver_transitions_capture_without_manual_publication", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		said := testSay(t, s, made, "m1", "Hello.")
		task := testAdmit(t, s, 1, "bob", said)
		queued := testRecord(t, s, "room")
		testSame(t, "the revision of the first record", queued.Revision, 1)
		testSame(t, "why the first record lists no work", queued.Partial, "")
		testDeep(t, "the replies the first record lists", queued.Tasks, []EvidenceTask{{Task: task.Task, Thread: task.Thread, Turn: task.Turn,
			Source: said.Seq, Digest: task.Digest, Member: "bob", Answers: "work", Status: Queued}})
		testDeep(t, "the gaps a record of the first host states", queued.Limits, evidenceLimits)
		testSame(t, "the event the record follows", queued.Through, said.Seq)
		testOK(t, "checking the first record", queued.check("room"))
		testTrue(t, "the record keeps no prompt", !strings.Contains(testValue[string](t, s, `SELECT record FROM work`), "Answer the room."))
		_, err := s.Admit(ctx, task.Identity, task.Work, testLatest(t, s, "room"))
		testOK(t, "queueing the same reply again", err)
		testSame(t, "the revision once the same reply was queued again", testRecord(t, s, "room").Revision, queued.Revision)
		lease, err := s.Acquire(ctx, made.Binding(), "p1", testHold)
		testOK(t, "taking the room's lease", err)
		_, err = s.Start(ctx, task.Identity, lease, 0)
		testOK(t, "starting the reply", err)
		running := testRecord(t, s, "room")
		testSame(t, "the revision once the reply started", running.Revision, queued.Revision+1)
		testSame(t, "the reply's status once it started", running.Tasks[0].Status, Running)
		testSame(t, "the reply's try once it started", running.Tasks[0].Generation, 1)
		// The lease runs out and the next run of icebath finds the reply lost, which a start under the next lease does not take up
		successor, _, lost := testTakeOver(t, s, made, "p2")
		testDeep(t, "the replies found lost", lost, []Identity{task.Identity})
		unknown := testRecord(t, s, "room")
		testSame(t, "the revision once the reply was found lost", unknown.Revision, running.Revision+1)
		testSame(t, "the reply's status once it was found lost", unknown.Tasks[0].Status, Indeterminate)
		_, err = s.Start(ctx, task.Identity, successor, 0)
		testRefused(t, "starting the lost reply under the next lease", err, ErrTransition)
		testDeep(t, "the record once that start was refused", testRecord(t, s, "room"), unknown)
		_, err = s.BeginStop(ctx, task.Identity, "stop-1", 0)
		testOK(t, "asking the lost reply to stop", err)
		testSame(t, "the reply's status once its stop was asked", testRecord(t, s, "room").Tasks[0].Status, Stopping)
		_, err = s.CompleteStop(ctx, task.Identity, "stop-1", 1)
		testOK(t, "noting that the lost reply stopped", err)
		testSame(t, "the reply's status once it stopped", testRecord(t, s, "room").Tasks[0].Status, Cancelled)
		second := testAdmit(t, s, 2, "ann", said)
		halt, _, err := s.Stop(ctx, made.Binding(), "halt-1")
		testOK(t, "stopping the room's work", err)
		_, err = s.Cancel(ctx, second.Identity, "halt-1", 0)
		testOK(t, "cancelling the queued reply", err)
		stopped := testRecord(t, s, "room")
		testTrue(t, "the record moved on once the room's work stopped", stopped.Revision > running.Revision)
		testSame(t, "the stop the record names", stopped.Stop.Cancel, "halt-1")
		testSame(t, "the event of the stop the record names", stopped.Stop.Seq, halt.Seq)
		testSame(t, "the cancelled reply's status", stopped.Tasks[1].Status, Cancelled)
		testSame(t, "the cancelled reply's stop", stopped.Tasks[1].Cancel, "halt-1")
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
		testOK(t, "cancelling the reply with a damaged work record", err)
		testSame(t, "the reply once cancelled", cancelled.Status, Cancelled)
		testTrue(t, "the capture that set the record aside says so in the log", logged.holds("was damaged, so it was set aside"))
		testSame(t, "the damaged record's disposition", testValue[string](t, s, `SELECT disposition FROM work`), "invalid")
		testSame(t, "the damaged record's bytes", testValue[string](t, s, `SELECT record FROM work`), "broken")
		_, ok, err := s.Evidence(ctx, "room")
		testOK(t, "reading the work record once it was set aside", err)
		testTrue(t, "a room whose record was set aside shows none", !ok)
		testTrue(t, "no capture met a record set aside before yet", !logged.holds("set aside as damaged before"))
		testAdmit(t, s, 2, "ann", said)
		testTrue(t, "a later capture that meets the record set aside says so in the log", logged.holds("set aside as damaged before"))
		testSame(t, "the rows once a later change was captured", testValue[int](t, s, `SELECT COUNT(*) FROM work`), 1)
		testSame(t, "the set aside record once a later change was captured", testValue[string](t, s, `SELECT record FROM work`), "broken")
		records, err := s.Records(ctx, "room")
		testOK(t, "listing the records of the room", err)
		testSame(t, "the records listed once the only one was set aside", len(records), 0)
	})
	t.Run("test_migration_preserves_bytes_invalid_rows_and_caller_transaction", func(t *testing.T) {
		// The upstream migration is void here, as there are no older files. What stays is that a capture never touches the damaged
		// record of another room, and that the capture of its own room sets it aside with its bytes kept
		s := testStore(t)
		damaged, healthy := testRoom(t, s, "room"), testRoom(t, s, "healthy")
		testAdmit(t, s, 1, "bob", testSay(t, s, damaged, "m1", "Hello."))
		testExec(t, s, `UPDATE work SET record = 'bad' WHERE room_id = 'room'`)
		testAdmit(t, s, 1, "bob", testSay(t, s, healthy, "m1", "Hello."))
		testSame(t, "the damaged record once another room was captured", testValue[string](t, s, `SELECT disposition FROM work WHERE `+
			`room_id = 'room'`), "current")
		testAdmit(t, s, 2, "ann", testSay(t, s, damaged, "m2", "Again."))
		testSame(t, "the damaged record once its room was captured", testValue[string](t, s, `SELECT disposition || ' ' || record FROM `+
			`work WHERE room_id = 'room'`), "invalid bad")
		testRaised(t, "changing the record set aside", testTry(t, s, `UPDATE work SET record = 'r' WHERE room_id = 'room'`), testEarlier)
	})
	t.Run("a record past its entry bound lists no work", func(t *testing.T) {
		s := testStore(t)
		made := testRoom(t, s, "room")
		said := testSay(t, s, made, "m1", "Hello.")
		for n := 1; n <= evidenceTasks+1; n++ {
			testAdmit(t, s, n, "bob", said)
		}
		record := testRecord(t, s, "room")
		testSame(t, "why the record lists no work", record.Partial, PartialBounds)
		testSame(t, "the replies the record lists", len(record.Tasks), 0)
	})
	t.Run("a reply that does not read back leaves the record listing no work", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		said := testSay(t, s, made, "m1", "Hello.")
		first := testAdmit(t, s, 1, "bob", said)
		second := testAdmit(t, s, 2, "ann", said)
		before := testRecord(t, s, "room")
		testExec(t, s, `UPDATE tasks SET digest = 'damaged' WHERE id = ?`, second.Task)
		_, err := s.Cancel(ctx, first.Identity, "halt-1", 0)
		testOK(t, "cancelling the reply beside the damaged one", err)
		record := testRecord(t, s, "room")
		testSame(t, "why the record lists no work", record.Partial, PartialUnsupported)
		testSame(t, "the replies the record lists", len(record.Tasks), 0)
		testSame(t, "the revision once the record listed no work", record.Revision, before.Revision+1)
	})
	t.Run("a file without the table of the replies keeps a record that says so", func(t *testing.T) {
		s := testStore(t)
		made := testFarRoom(t, s, "room")
		testExec(t, s, `DROP TABLE tasks`)
		_, err := s.SaveReceipt(t.Context(), Receipt{Room: "room", Task: "task-1", Generation: 1, Member: "rex", Authority: made.Authority,
			Epoch: 1, Installation: "install:peer", Profile: "work", Run: "run-1"})
		testOK(t, "keeping a receipt in a file without the table of the replies", err)
		testSame(t, "why the record lists no work", testRecord(t, s, "room").Partial, PartialMissing)
	})
	t.Run("a run stays in the record until the log tells the outcome of its reply", func(t *testing.T) {
		// Upstream lists every receipt whose reply has no published outcome, whether or not the file keeps the reply
		s := testStore(t)
		ctx := t.Context()
		made := testFarRoom(t, s, "far")
		said := testSay(t, s, made, "m1", "Hello.")
		task := testAdmit(t, s, 1, "rex", said)
		gone := Receipt{Room: "far", Task: "dtask:gone", Generation: 1, Member: "sam", Authority: made.Authority, Epoch: 1,
			Installation: "install:peer", Profile: "home", Run: "run-gone"}
		_, err := s.SaveReceipt(ctx, gone)
		testOK(t, "keeping the receipt of a try whose reply the file does not keep", err)
		record := testRecord(t, s, "far")
		testSame(t, "why the record lists no work", record.Partial, "")
		testDeep(t, "the runs the record lists once that receipt was kept", record.Runs, []EvidenceRun{{Task: "dtask:gone", Generation: 1,
			Member: "sam", Installation: "install:peer", Profile: "home", Run: "run-gone", Authority: made.Authority, Epoch: 1}})
		testExec(t, s, `INSERT INTO publications (room_id, task_id, kind, generation, seq) VALUES ('far', 'dtask:gone', ?, 0, ?)`,
			KindCancellation, said.Seq)
		_, err = s.SaveReceipt(ctx, Receipt{Room: "far", Task: task.Task, Generation: 1, Member: "rex", Authority: made.Authority, Epoch: 1,
			Installation: "install:peer", Profile: "work", Run: "run-1"})
		testOK(t, "keeping the receipt of rex's run", err)
		record = testRecord(t, s, "far")
		testDeep(t, "the runs the record lists once the log told the outcome of the reply gone", record.Runs, []EvidenceRun{{
			Task: task.Task, Generation: 1, Member: "rex", Installation: "install:peer", Profile: "work", Run: "run-1",
			Authority: made.Authority, Epoch: 1}})
	})
	t.Run("a room another icebath hosts gets no record here", func(t *testing.T) {
		// Upstream's transition capture takes the room's own host as the local one, so a receipt kept once the room was given up would
		// write a record in the name of the next host. Here a record is kept only in the name of this installation
		s := testStore(t)
		ctx := t.Context()
		made := testFarRoom(t, s, "far")
		task := testAdmit(t, s, 1, "rex", testSay(t, s, made, "m1", "Hello."))
		_, err := s.Demote(ctx, "far", "install:next", 2)
		testOK(t, "giving the room up to the next host", err)
		_, err = s.SaveReceipt(ctx, Receipt{Room: "far", Task: task.Task, Generation: 1, Member: "rex", Authority: made.Authority, Epoch: 1,
			Installation: "install:peer", Profile: "work", Run: "run-1"})
		testOK(t, "keeping a receipt once the room was given up", err)
		testSame(t, "the work records once the room was given up", testValue[string](t, s, `SELECT group_concat(authority || ' ' || `+
			`disposition) FROM work`), made.Authority+" historical")
	})
	t.Run("full work tables keep the change without its record", func(t *testing.T) {
		s := testStore(t)
		made := testRoom(t, s, "room")
		said := testSay(t, s, made, "m1", "Hello.")
		testAdmit(t, s, 1, "bob", said)
		before := testRecord(t, s, "room")
		testFill(t, s, 50)
		task := testAdmit(t, s, 2, "ann", said)
		testSame(t, "the reply queued with the work tables full", task.Status, Queued)
		testSame(t, "the record once the work tables were full", testRecord(t, s, "room").Revision, before.Revision)
	})
}

// The hosts of a room are read from its log, and a log that does not explain them refuses the change a capture rides on, while one whose
// events do not bear them out keeps the change without a record. Each subtest that ports an upstream case carries the upstream test name
// from tests/contracts/gateway/test_hosted_room_replicas_contract.py
func TestWorkLineage(t *testing.T) {
	t.Run("test_a_receipt_for_a_room_without_a_committed_lineage_rolls_back", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testFarRoom(t, s, "room")
		_, err := s.Demote(ctx, "room", "install:x", 3)
		testOK(t, "giving the room up at epoch 3", err)
		_, err = s.SaveReceipt(ctx, Receipt{Room: "room", Task: "task-1", Generation: 1, Member: "rex", Authority: made.Authority, Epoch: 1,
			Installation: "install:peer", Profile: "work", Run: "run-1"})
		testWords(t, "keeping a receipt for a room whose loss skips an epoch", err, "The change of hands at event 2 in the log for the room "+
			"room does not follow the host before it.")
		testRefused(t, "keeping a receipt for a room whose loss skips an epoch", err, ErrInvalid)
		_, ok, err := s.Receipt(ctx, "room", "task-1", 1)
		testOK(t, "reading the receipt refused", err)
		testTrue(t, "the refused receipt was rolled back", !ok)
	})
	t.Run("test_a_receipt_checks_the_claim_lineage_of_a_promoted_room", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		self, err := s.Authority(ctx)
		testOK(t, "opening the store", err)
		testCopyAt(t, s, "valid", 1)
		testCopyAt(t, s, "skipped", 3)
		_, err = s.Promote(ctx, "valid", "", "")
		testOK(t, "promoting the copy at epoch 1", err)
		receipt := Receipt{Room: "valid", Task: "task-1", Generation: 1, Member: "bob", Authority: self, Epoch: 2,
			Installation: "install:home", Profile: "work", Run: "run-1"}
		_, err = s.SaveReceipt(ctx, receipt)
		testOK(t, "keeping a receipt for the room whose claim extends the first host", err)
		_, ok, err := s.Receipt(ctx, "valid", "task-1", 1)
		testOK(t, "reading the receipt", err)
		testTrue(t, "the receipt was kept", ok)
		// Here the promotion captures the room's work in its own write, so the claim that does not extend the first host refuses it
		_, err = s.Promote(ctx, "skipped", "", "")
		testWords(t, "promoting the copy at epoch 3", err, "The change of hands at event 2 in the log for the room skipped does not follow "+
			"the host before it.")
		testRefused(t, "promoting the copy at epoch 3", err, ErrInvalid)
		_, err = s.Replica(ctx, "skipped", false)
		testOK(t, "reading the copy whose promotion was refused", err)
		_, err = s.Room(ctx, "skipped", true)
		testRefused(t, "reading the room whose promotion was refused", err, ErrNoRoom)
	})
	t.Run("the hosts of a room from its start", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		self, err := s.Authority(ctx)
		testOK(t, "opening the store", err)
		testRoom(t, s, "local")
		spans, err := s.History(ctx, "local")
		testOK(t, "reading the hosts of a room made here", err)
		testDeep(t, "the hosts of a room made here", spans, []Span{{Authority: self, Epoch: 1}})
		testCopyAt(t, s, "copy", 1)
		_, err = s.Promote(ctx, "copy", "", "")
		testOK(t, "promoting the copy", err)
		_, err = s.Demote(ctx, "copy", "install:third", 3)
		testOK(t, "giving the promoted room up", err)
		spans, err = s.History(ctx, "copy")
		testOK(t, "reading the hosts of the room that changed hands", err)
		testDeep(t, "the hosts of the room that changed hands", spans, []Span{{Authority: "install:home", Epoch: 1},
			{Authority: self, Epoch: 2, From: 2}, {Authority: "install:third", Epoch: 3, From: 3}})
	})
	// tests/persistence_sqlite/gateway/test_hosted_history_parity.py
	t.Run("test_a_handed_off_room_reads_one_unbroken_chain", func(t *testing.T) {
		// A room handed to another icebath and back: the loss this icebath wrote as it gave the room up, an event of the next host, and
		// the claim that hands the room back, each in the log as its writer wrote it, read as one chain of hosts
		s := testStore(t)
		ctx := t.Context()
		self, err := s.Authority(ctx)
		testOK(t, "opening the store", err)
		testSay(t, s, testRoom(t, s, "room"), "m1", "Hello.")
		given, err := s.Demote(ctx, "room", "install:b", 2)
		testOK(t, "giving the room up to install:b", err)
		next, err := json.Marshal(Actor{Kind: ActorHost, ID: "install:b"})
		testOK(t, "encoding the next host", err)
		halt, err := json.Marshal(Halt{Cancel: "halt-b"})
		testOK(t, "encoding the stop of the next host", err)
		handing, err := json.Marshal(handover())
		testOK(t, "encoding the author of a change of hands", err)
		claim, err := json.Marshal(Claim{Previous: "install:b", Authority: self, Epoch: 3})
		testOK(t, "encoding the claim that hands the room back", err)
		insert := `INSERT INTO events (room_id, seq, id, kind, actor, epoch, payload, created_at) VALUES ('room', ?, ?, ?, ?, ?, ?, 0)`
		testExec(t, s, insert, given.Latest+1, "host:halt-b", KindHalt, string(next), 2, string(halt))
		testExec(t, s, insert, given.Latest+2, claimID(3), KindClaim, string(handing), 3, string(claim))
		testExec(t, s, `UPDATE rooms SET authority = ?, epoch = 3, next_seq = ? WHERE id = 'room'`, self, given.Latest+3)
		spans, err := s.History(ctx, "room")
		testOK(t, "reading the hosts of the room handed back", err)
		testDeep(t, "the hosts of the room handed back", spans, []Span{{Authority: self, Epoch: 1},
			{Authority: "install:b", Epoch: 2, From: given.Latest}, {Authority: self, Epoch: 3, From: given.Latest + 2}})
		// The log bears those hosts out event by event, so the room's work goes into a record that follows them
		lineage, err := digestOf(spans)
		testOK(t, "making the digest of the hosts", err)
		staged, ready := testStaged(t, s, "room", "copy-1", 100)
		testTrue(t, "the record of the room handed back goes", ready)
		testSame(t, "the hosts the record follows", staged.Lineage, lineage)
		testDeep(t, "the gaps the record states", staged.Limits, limitsOf(3))
		testSame(t, "the stop the record names", staged.Stop, EvidenceStop{Seq: given.Latest + 1, Cancel: "halt-b"})
		testSame(t, "the record kept for the room", testRecord(t, s, "room").Digest, staged.Digest)
	})
	t.Run("a log that does not explain the host fails the change the capture rides on", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "plain")
		said := testSay(t, s, made, "m1", "Hello.")
		testExec(t, s, `UPDATE rooms SET epoch = 2 WHERE id = 'plain'`)
		_, err := s.History(ctx, "plain")
		testWords(t, "reading the hosts of a room past epoch 1 that never changed hands", err, "The log for the room plain does not tell how "+
			"it came to be hosted at epoch 2.")
		_, err = s.Admit(ctx, testIdentity("plain", 1), testWork("bob", said, 1), testLatest(t, s, "plain"))
		testRefused(t, "queueing a reply in the room whose log does not explain its host", err, ErrInvalid)
		testSame(t, "the replies kept once the queueing was refused", testValue[int](t, s, `SELECT COUNT(*) FROM tasks`), 0)
		testCopyAt(t, s, "copy", 1)
		_, err = s.Promote(ctx, "copy", "", "")
		testOK(t, "promoting the copy", err)
		testExec(t, s, `UPDATE events SET actor = ? WHERE room_id = 'copy' AND seq = 2`, `{"kind":"system","id":"room-control"}`)
		_, err = s.History(ctx, "copy")
		testWords(t, "reading the hosts of a room whose claim the room did not write", err, "The change of hands at event 2 in the log for "+
			"the room copy was not written by the room itself.")
	})
	t.Run("a log that does not bear its hosts out keeps the change without a record", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testCopyAt(t, s, "copy", 1)
		promoted, err := s.Promote(ctx, "copy", "", "")
		testOK(t, "promoting the copy", err)
		before := testRecord(t, s, "copy")
		testDeep(t, "the gaps a record of the second host states", before.Limits, append(append([]string{}, evidenceLimits...),
			successorLimit))
		said := testSay(t, s, promoted, "m1", "Hello.")
		testExec(t, s, `UPDATE events SET epoch = 1 WHERE room_id = 'copy' AND seq = ?`, said.Seq)
		_, err = s.Admit(ctx, testIdentity("copy", 1), testWork("bob", said, 1), testLatest(t, s, "copy"))
		testOK(t, "queueing a reply in the room whose log does not bear its hosts out", err)
		after := testRecord(t, s, "copy")
		testSame(t, "the revision once the capture found the log wrong", after.Revision, before.Revision)
		testSame(t, "the replies the record lists once the capture found the log wrong", len(after.Tasks), 0)
	})
}

// A record of work checks only when every rule of a record holds. Each case breaks one rule of a record that checks
func TestWorkRecordCheck(t *testing.T) {
	good := *testPushed(t, "room").Work
	testOK(t, "checking the record that holds every rule", good.check("room"))
	task := EvidenceTask{Task: "task-1", Thread: "main", Turn: "turn-1", Source: 1, Digest: good.Digest, Member: "ann", Answers: "default",
		Status: Queued}
	run := EvidenceRun{Task: "task-1", Generation: 1, Member: "rex", Installation: "install:peer", Profile: "work", Run: "run-1",
		Authority: "install:home", Epoch: 1}
	for _, broken := range []struct {
		what string
		edit func(*Evidence)
	}{
		{"an epoch of 0", func(e *Evidence) { e.Epoch = 0 }},
		{"a roster that is not a digest", func(e *Evidence) { e.Roster = "roster" }},
		{"an anchor in upper case", func(e *Evidence) { e.Anchor = strings.ToUpper(e.Anchor) }},
		{"the gaps of a record of the first host at epoch 2", func(e *Evidence) { e.Epoch = 2 }},
		{"a gap left out", func(e *Evidence) { e.Limits = e.Limits[1:] }},
		{"a reason it does not know", func(e *Evidence) { e.Partial = "unknown" }},
		{"a reason beside the work it lists", func(e *Evidence) { e.Partial, e.Tasks = PartialBounds, []EvidenceTask{task} }},
		{"a stop past the events it follows", func(e *Evidence) { e.Stop.Seq = 2 }},
		{"a reply past the events it follows", func(e *Evidence) { bad := task; bad.Source = 2; e.Tasks = []EvidenceTask{bad} }},
		{"a reply of a status it does not know", func(e *Evidence) { bad := task; bad.Status = "lost"; e.Tasks = []EvidenceTask{bad} }},
		{"a reply named twice", func(e *Evidence) { e.Tasks = []EvidenceTask{task, task} }},
		{"a reply nobody answers", func(e *Evidence) { bad := task; bad.Answers = " "; e.Tasks = []EvidenceTask{bad} }},
		{"a run of try 0", func(e *Evidence) { bad := run; bad.Generation = 0; e.Runs = []EvidenceRun{bad} }},
		{"a run of another host in a room never handed on", func(e *Evidence) {
			bad := run
			bad.Authority = "install:other"
			e.Runs = []EvidenceRun{bad}
		}},
		{"a run named twice", func(e *Evidence) { e.Runs = []EvidenceRun{run, run} }},
		{"a session that is not an id", func(e *Evidence) { bad := run; bad.Session = "a session"; e.Runs = []EvidenceRun{bad} }},
	} {
		changed := good
		broken.edit(&changed)
		digest, err := changed.digest()
		testOK(t, "making the digest of the record with "+broken.what, err)
		changed.Digest = digest
		testRefused(t, "checking the record with "+broken.what, changed.check("room"), ErrInvalid)
	}
	listed := good
	listed.Tasks, listed.Runs = []EvidenceTask{task}, []EvidenceRun{run}
	digest, err := listed.digest()
	testOK(t, "making the digest of the record with a reply and a run", err)
	listed.Digest = digest
	testOK(t, "checking the record with a reply and a run", listed.check("room"))
	changed := good
	changed.Revision = 7
	testOK(t, "checking the record at another revision, which its digest leaves out", changed.check("room"))
	changed.Through = 2
	testRefused(t, "checking the record whose digest does not match", changed.check("room"), ErrInvalid)
	testRefused(t, "checking the record for another room", good.check("other"), ErrInvalid)
	encoded, err := json.Marshal(good)
	testOK(t, "encoding the record", err)
	testTrue(t, "the record is within its byte bound", len(encoded) <= evidenceBytes)
}
