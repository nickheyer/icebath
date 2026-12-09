package turns

import (
	"context"
	"database/sql"
	"net/url"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/running"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// homesLockWait is how long a write of the rooms waits for a writer that another connection holds before it gives up, the lock wait of
// the rooms store. A write tried while another connection holds the writer never ends sooner
const homesLockWait = 10 * time.Second

// homesProcess joins a process record in a folder of its own, the way an icebath process joins the process list, and gives the record.
// The process counts as running until its record closes
func homesProcess(t *testing.T) *running.Self {
	t.Helper()
	self, err := running.Join(t.TempDir(), running.Process{Purpose: running.AsServer})
	fine(t, "joining a process record", err)
	t.Cleanup(func() { self.Close() })
	return self
}

// homesRuntime makes a rooms runtime over the house with the short test waits, keyed with the key given the way rooms.go keys the
// runtime of icebath. A nil key leaves the runtime as nobody keyed it
func homesRuntime(h *house, key func() string) *Runtime {
	r := New(h.config, h.store, h.host, h.shells, h.gate, h.points, nil, Helpers{})
	r.idle, r.grace, r.holdFor = lookEvery, lostFor, heldFor
	if key != nil {
		r.Keyed(key)
	}
	return r
}

// homesReply queues a reply of the member in the room to a new message of the user and starts it under the lease of the process given.
// It gives the reply as it runs and its try
func homesReply(t *testing.T, h *house, id, member, task, process string) (room.Task, room.Attempt) {
	t.Helper()
	ctx := t.Context()
	found := h.found(t, id)
	said, _, err := h.store.Append(ctx, room.Draft{Binding: found.Binding(), ID: "user:" + task, Payload: room.Message{Thread: "main",
		Text: "Hello."}})
	fine(t, "posting the message the reply "+task+" answers", err)
	identity := room.Identity{Room: id, Task: task, Thread: "main", Turn: "turn-" + task}
	queued, err := h.store.Admit(ctx, identity, room.Work{Member: member, Discussion: said.ID, Source: said.Seq, Prompt: "Hello.",
		Input: room.Input{Seqs: []int64{said.Seq}}, Seen: said.Seq}, said.Seq)
	fine(t, "queueing the reply "+task, err)
	lease := h.takes(t, found.Binding(), process, room.LeaseTTL)
	try, err := h.store.Start(ctx, identity, lease, queued.Cancels)
	fine(t, "starting the reply "+task, err)
	return homesTask(t, h, identity), try
}

// homesTask reads the reply as it stands
func homesTask(t *testing.T, h *house, identity room.Identity) room.Task {
	t.Helper()
	task, err := h.store.Task(t.Context(), identity)
	fine(t, "reading the reply "+identity.Task, err)
	return task
}

// homesAdmits has a runtime keyed with the key given admit the try of the member's reply, the way it does right before the try runs there
func homesAdmits(t *testing.T, h *house, key func() string, task room.Task, try room.Attempt) {
	t.Helper()
	found := h.found(t, task.Room)
	member, seated := found.Member(task.Work.Member)
	if !seated {
		t.Fatalf("the member %s of the room %s: expected a seat, got none", task.Work.Member, task.Room)
	}
	r := homesRuntime(h, key)
	r.admitting(t.Context(), &attempt{runtime: r, found: found, member: member, task: task, try: try})
}

// homesLost leaves the running reply lost the way an icebath that went away leaves it: its lease expires in the rooms file, the process
// given takes the room and finds the reply left running. It gives the reply as it stands then, and a worker of the runtime under the
// lease taken
func homesLost(t *testing.T, h *house, r *Runtime, try room.Attempt, process string) (room.Task, *worker) {
	t.Helper()
	ctx := t.Context()
	uri, err := sqlitex.URI(filepath.Join(h.store.Folder(), "rooms.db"), "_pragma=busy_timeout(10000)")
	fine(t, "naming the rooms file", err)
	db, err := sql.Open("sqlite", uri)
	fine(t, "opening another connection to the rooms file", err)
	defer db.Close()
	_, err = db.ExecContext(ctx, `UPDATE leases SET expires_at = 0 WHERE room_id = ? AND generation = ?`, try.Room, try.Lease.Generation)
	fine(t, "expiring the lease of the reply "+try.Task, err)
	lease := h.takes(t, try.Lease.Binding, process, room.LeaseTTL)
	_, lost, err := h.store.Recover(ctx, lease)
	fine(t, "looking over the replies left running", err)
	if len(lost) != 1 || lost[0] != try.Identity {
		t.Fatalf("the replies left running in the room %s: expected the reply %s lost, got %v", try.Room, try.Task, lost)
	}
	return homesTask(t, h, try.Identity), &worker{runtime: r, binding: lease.Binding, lease: lease}
}

// homesStands checks how the reply stands, and the word it waits for once it was put off
func homesStands(t *testing.T, h *house, what string, identity room.Identity, status, why string) {
	t.Helper()
	task := homesTask(t, h, identity)
	reason := ""
	if task.Result != nil {
		reason = task.Result.Reason
	}
	if task.Status != status || reason != why {
		t.Errorf("the reply %s %s: expected it %s with the word %q, got it %s with the word %q", identity.Task, what, status, why,
			task.Status, reason)
	}
}

// homesFinds has the worker look for the lost replies of the room once, and checks whether a reply was moved and whether the room waits
func homesFinds(t *testing.T, what string, w *worker, found room.Room, did, waits bool) {
	t.Helper()
	w.blocked = false
	if got := w.finds(t.Context(), found); got != did {
		t.Errorf("looking for the lost reply %s: expected a reply moved %t, got %t", what, did, got)
	}
	if w.blocked != waits {
		t.Errorf("looking for the lost reply %s: expected the room to wait %t, got %t", what, waits, w.blocked)
	}
}

// homesStops has the worker finish the stops asked in the room once, and checks whether a reply was moved and whether the room waits
func homesStops(t *testing.T, what string, w *worker, found room.Room, did, waits bool) {
	t.Helper()
	w.blocked = false
	if got := w.stops(t.Context(), found); got != did {
		t.Errorf("finishing the stop of a reply %s: expected a reply moved %t, got %t", what, did, got)
	}
	if w.blocked != waits {
		t.Errorf("finishing the stop of a reply %s: expected the room to wait %t, got %t", what, waits, w.blocked)
	}
}

// homesOf returns the homes the rooms keep for the member in the room, in the order they were recorded
func homesOf(t *testing.T, h *house, id, member string) []string {
	t.Helper()
	homes, err := h.store.Homes(t.Context(), id, member)
	fine(t, "reading the homes of "+member+" in the room "+id, err)
	return homes
}

// homesList records a test failure when the list differs from the one expected
func homesList(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s: expected %v, got %v", what, want, got)
	}
}

// homesReach records a test failure when the runtime does not answer as expected whether a home that may still run the try is known and
// alive
func homesReach(t *testing.T, what string, r *Runtime, task room.Task, known, alive bool) {
	t.Helper()
	gotKnown, gotAlive := r.reachable(t.Context(), task.Room, task.Work.Member, task)
	if gotKnown != known || gotAlive != alive {
		t.Errorf("the homes of %s: expected known %t and alive %t, got known %t and alive %t", what, known, alive, gotKnown, gotAlive)
	}
}

// homesWriter takes the rooms writer on a connection of its own, the way another icebath holds it while it writes, and gives back what
// lets it go, which the end of the test runs too
func homesWriter(t *testing.T, h *house) func() {
	t.Helper()
	_, err := h.store.Authority(t.Context())
	fine(t, "opening the rooms file", err)
	uri, err := sqlitex.URI(filepath.Join(h.store.Folder(), "rooms.db"), url.Values{"_pragma": {"busy_timeout(0)"}}.Encode())
	fine(t, "naming the rooms file", err)
	db, err := sql.Open("sqlite", uri)
	fine(t, "opening another connection to the rooms file", err)
	t.Cleanup(func() { db.Close() })
	conn, err := db.Conn(t.Context())
	fine(t, "taking the other connection", err)
	t.Cleanup(func() { conn.Close() })
	_, err = conn.ExecContext(t.Context(), "BEGIN IMMEDIATE")
	fine(t, "taking the rooms writer on the other connection", err)
	var once sync.Once
	release := func() {
		once.Do(func() {
			_, err := conn.ExecContext(context.Background(), "ROLLBACK")
			fine(t, "letting the rooms writer go on the other connection", err)
		})
	}
	t.Cleanup(release)
	return release
}

// homesSession makes a hidden room session in the profile, the way the first reply of a member makes one, and gives its id
func homesSession(t *testing.T, h *house, profile, title string) string {
	t.Helper()
	ctx := t.Context()
	store, err := h.host.Store(h.host.Settings(profile))
	fine(t, "opening the sessions of the profile "+profile, err)
	named, err := store.NextTitle(ctx, profile, title)
	fine(t, "naming a session of the profile "+profile, err)
	made, err := store.Create(ctx, &sessionsv1.Session{Profile: profile, Source: room.Source, Title: named, Hidden: true})
	fine(t, "making a session of the profile "+profile, err)
	return made.GetId()
}

// homesBinding returns the transport binding the rooms keep for the session, empty when they keep none
func homesBinding(t *testing.T, h *house, session string) string {
	t.Helper()
	binding, ok, err := h.store.Transport(t.Context(), session)
	fine(t, "reading the transport binding of a session", err)
	if !ok {
		return ""
	}
	return binding
}

// An icebath that serves a member is recorded as one of its homes once: the second time it reads the homes, finds itself and takes no
// write, so it goes through while another icebath holds the rooms writer. Another icebath that serves the member is recorded after it. A
// runtime nobody keyed, and one whose process has no record, record nothing
func TestAHomeIsRecordedOnce(t *testing.T) {
	h := build(t)
	ctx := t.Context()
	self, other := homesProcess(t), homesProcess(t)
	r := homesRuntime(h, self.Key)
	equal(t, "the home of a runtime keyed with its process", r.home(), self.Key())
	h.room(t, "served")
	r.served(ctx, "served", "bob")
	homesList(t, "the homes of bob once this icebath served him", homesOf(t, h, "served", "bob"), self.Key())
	release := homesWriter(t, h)
	start := time.Now()
	r.served(ctx, "served", "bob")
	if waited := time.Since(start); waited >= homesLockWait {
		t.Errorf("serving bob again while another icebath holds the rooms writer: expected no write, got a wait of %s for the writer",
			waited)
	}
	homesList(t, "the homes of bob served again while the writer is held", homesOf(t, h, "served", "bob"), self.Key())
	release()
	homesRuntime(h, other.Key).served(ctx, "served", "bob")
	r.served(ctx, "served", "bob")
	homesList(t, "the homes of bob once another icebath served him too", homesOf(t, h, "served", "bob"), self.Key(), other.Key())
	unkeyed := homesRuntime(h, nil)
	equal(t, "the home of a runtime nobody keyed", unkeyed.home(), "")
	unkeyed.served(ctx, "served", "cy")
	unrecorded := homesRuntime(h, func() string { return "" })
	equal(t, "the home of a runtime whose process has no record", unrecorded.home(), "")
	unrecorded.served(ctx, "served", "cy")
	homesList(t, "the homes of cy served by runtimes with no home", homesOf(t, h, "served", "cy"))
}

// The first icebath that admits a try of a member's reply is the home of the try, and every icebath that admits it is a home of the
// member. A runtime with no home records nothing, and neither does any runtime for a member of another icebath, who runs its tries there
func TestTheFirstHomeOfATryWins(t *testing.T) {
	h := build(t)
	ctx := t.Context()
	first, second := homesProcess(t), homesProcess(t)
	h.room(t, "admits")
	task, try := homesReply(t, h, "admits", "bob", "task-1", "process-1")
	homesAdmits(t, h, first.Key, task, try)
	homesAdmits(t, h, second.Key, task, try)
	home, ok, err := h.store.AttemptHome(ctx, "admits", "bob", "task-1", try.Generation)
	fine(t, "reading the home of bob's try", err)
	if !ok || home != first.Key() {
		t.Errorf("the home of bob's try: expected the first icebath that admitted it, %s, got %q with a home %t", first.Key(), home, ok)
	}
	homesList(t, "the homes of bob once two icebaths admitted his try", homesOf(t, h, "admits", "bob"), first.Key(), second.Key())
	h.room(t, "unhomed")
	plain, plainTry := homesReply(t, h, "unhomed", "bob", "task-1", "process-1")
	homesAdmits(t, h, nil, plain, plainTry)
	if _, ok, err := h.store.AttemptHome(ctx, "unhomed", "bob", "task-1", plainTry.Generation); err != nil || ok {
		t.Errorf("the home of a try a runtime nobody keyed admitted: expected none, got a home %t and the error %v", ok, err)
	}
	homesList(t, "the homes of bob admitted by a runtime nobody keyed", homesOf(t, h, "unhomed", "bob"))
	found := h.found(t, "admits")
	far := room.Member{ID: "rex", Handle: "rex", Peer: &room.Peer{Installation: "install:far", Profile: "rex",
		URL: "https://far.example/p/rex"}}
	r := homesRuntime(h, first.Key)
	r.admitting(ctx, &attempt{runtime: r, found: found, member: far, task: room.Task{Identity: room.Identity{Room: "admits",
		Task: "task-9", Thread: "main", Turn: "turn-task-9"}}, try: room.Attempt{Generation: 1}})
	if _, ok, err := h.store.AttemptHome(ctx, "admits", "rex", "task-9", 1); err != nil || ok {
		t.Errorf("the home of a try of a member of another icebath: expected none, got a home %t and the error %v", ok, err)
	}
	homesList(t, "the homes of a member of another icebath", homesOf(t, h, "admits", "rex"))
}

// A home that may still run a try is known once one is recorded: the home that admitted the try, one that admitted a try of the member
// whose stop is not over while the try itself is stopping, or one that served the member. It is alive while its icebath runs, and this
// icebath's own home while a worker here follows the try. A runtime with no home knows none, and a read that fails proves nothing
func TestReachableHomes(t *testing.T) {
	h := build(t)
	ctx := t.Context()
	self, other := homesProcess(t), homesProcess(t)
	r := homesRuntime(h, self.Key)
	h.room(t, "reach")
	task, _ := homesReply(t, h, "reach", "bob", "task-1", "process-1")
	homesReach(t, "a try with nothing recorded", r, task, false, false)
	homesRuntime(h, other.Key).served(ctx, "reach", "bob")
	homesReach(t, "a try whose member another live icebath served", r, task, true, true)
	homesReach(t, "that try in a runtime nobody keyed", homesRuntime(h, nil), task, false, false)
	homesReach(t, "that try in a runtime whose process has no record", homesRuntime(h, func() string { return "" }), task, false, false)
	fine(t, "closing the record of the other icebath", other.Close())
	homesReach(t, "a try whose only home is gone", r, task, true, false)
	r.served(ctx, "reach", "bob")
	homesReach(t, "a try whose homes are this icebath and one that is gone", r, task, true, false)
	followed := &attempt{runtime: r, origin: room.Origin(task.Identity, task.Generation)}
	r.enter(followed)
	homesReach(t, "a try a worker of this icebath follows", r, task, true, true)
	r.forget(followed)
	homesReach(t, "that try once no worker here follows it", r, task, true, false)

	h.room(t, "halts")
	earlier, earlierTry := homesReply(t, h, "halts", "bob", "task-1", "process-1")
	far := homesProcess(t)
	fine(t, "recording the home that admitted bob's earlier try", h.store.RecordAttemptHome(ctx, "halts", "bob", earlier.Task,
		earlierTry.Generation, far.Key()))
	_, err := h.store.DeferRunning(ctx, earlierTry, "Put off for the test.")
	fine(t, "putting bob's earlier try off", err)
	later, laterTry := homesReply(t, h, "halts", "bob", "task-2", "process-1")
	homesReach(t, "a running try while an earlier try of the member is put off", r, later, false, false)
	stopping, err := h.store.BeginStop(ctx, later.Identity, "stop-1", laterTry.Cancels)
	fine(t, "asking bob's later try to stop", err)
	homesReach(t, "a stopping try while the home of an earlier try put off lives", r, stopping, true, true)
	fine(t, "closing the record of the icebath that admitted the earlier try", far.Close())
	homesReach(t, "a stopping try once the home of the earlier try is gone", r, stopping, true, false)

	fine(t, "closing the rooms", h.store.Close())
	homesReach(t, "a try whose homes can't be read", r, task, false, true)
}

// A lost reply no record of whose run is found waits the grace while a home that may still run its try lives, and while no home of it is
// known. It is put off at once when homes are known and every one of them is gone, as no record of its run can show any more
func TestALostReplyIsPutOffOnceNoHomeCanRunIt(t *testing.T) {
	h := build(t)
	self := homesProcess(t)
	t.Run("a home that lives keeps the reply waiting, and the reply is put off at once once every home is gone", func(t *testing.T) {
		r := homesRuntime(h, self.Key)
		r.grace = time.Hour
		h.room(t, "lost")
		task, try := homesReply(t, h, "lost", "bob", "task-1", "process-1")
		admitter, server := homesProcess(t), homesProcess(t)
		homesAdmits(t, h, admitter.Key, task, try)
		homesRuntime(h, server.Key).served(t.Context(), "lost", "bob")
		lost, w := homesLost(t, h, r, try, "process-2")
		found := h.found(t, "lost")
		homesFinds(t, "while both homes live", w, found, false, true)
		homesStands(t, h, "while both homes live", lost.Identity, room.Indeterminate, "")
		fine(t, "closing the record of the icebath that admitted the try", admitter.Close())
		homesFinds(t, "while the home that served bob lives", w, found, false, true)
		homesStands(t, h, "while the home that served bob lives", lost.Identity, room.Indeterminate, "")
		fine(t, "closing the record of the icebath that served bob", server.Close())
		homesFinds(t, "once every home is gone", w, found, true, false)
		homesStands(t, h, "once every home is gone", lost.Identity, room.Deferred, unknownWhy)
	})
	t.Run("a reply with no home recorded waits the grace, and is put off after it", func(t *testing.T) {
		r := homesRuntime(h, self.Key)
		r.grace = time.Hour
		h.room(t, "unhomed")
		_, try := homesReply(t, h, "unhomed", "bob", "task-1", "process-1")
		lost, w := homesLost(t, h, r, try, "process-2")
		found := h.found(t, "unhomed")
		homesFinds(t, "with no home recorded within the grace", w, found, false, true)
		homesStands(t, h, "with no home recorded within the grace", lost.Identity, room.Indeterminate, "")
		r.grace = 0
		homesFinds(t, "with no home recorded past the grace", w, found, true, false)
		homesStands(t, h, "with no home recorded past the grace", lost.Identity, room.Deferred, unknownWhy)
	})
	t.Run("a runtime nobody keyed knows no home and keeps the grace", func(t *testing.T) {
		r := homesRuntime(h, nil)
		r.grace = time.Hour
		h.room(t, "unkeyed")
		task, try := homesReply(t, h, "unkeyed", "bob", "task-1", "process-1")
		gone := homesProcess(t)
		homesAdmits(t, h, gone.Key, task, try)
		fine(t, "closing the record of the icebath that admitted the try", gone.Close())
		lost, w := homesLost(t, h, r, try, "process-2")
		homesFinds(t, "in a runtime nobody keyed", w, h.found(t, "unkeyed"), false, true)
		homesStands(t, h, "in a runtime nobody keyed", lost.Identity, room.Indeterminate, "")
	})
	t.Run("this icebath's own home keeps the reply waiting while a worker here follows the try", func(t *testing.T) {
		r := homesRuntime(h, self.Key)
		r.grace = time.Hour
		h.room(t, "own")
		task, try := homesReply(t, h, "own", "bob", "task-1", "process-1")
		homesAdmits(t, h, self.Key, task, try)
		lost, w := homesLost(t, h, r, try, "process-2")
		found := h.found(t, "own")
		followed := &attempt{runtime: r, origin: room.Origin(lost.Identity, lost.Generation)}
		r.enter(followed)
		homesFinds(t, "while a worker here follows the try", w, found, false, true)
		r.forget(followed)
		homesFinds(t, "once no worker here follows the try", w, found, true, false)
		homesStands(t, h, "once no worker here follows the try", lost.Identity, room.Deferred, unknownWhy)
	})
}

// A stopping reply with no run and no record of one waits while a home that admitted its try lives and the grace runs, as that home may
// be about to start the run the stop must reach, and is cancelled once the grace is over. One whose homes are all gone, and one with no
// home recorded, is cancelled at once
func TestAStoppingReplyWaitsForAHomeThatAdmittedIt(t *testing.T) {
	h := build(t)
	ctx := t.Context()
	self := homesProcess(t)
	stopped := func(id string, key func() string) (room.Identity, *worker, room.Room) {
		t.Helper()
		h.room(t, id)
		task, try := homesReply(t, h, id, "bob", "task-1", "process-1")
		if key != nil {
			homesAdmits(t, h, key, task, try)
		}
		_, err := h.store.BeginStop(ctx, task.Identity, "stop-1", try.Cancels)
		fine(t, "asking bob's reply in the room "+id+" to stop", err)
		r := homesRuntime(h, self.Key)
		r.grace = time.Hour
		found := h.found(t, id)
		return task.Identity, &worker{runtime: r, binding: found.Binding(), lease: try.Lease}, found
	}
	admitter := homesProcess(t)
	identity, w, found := stopped("halting", admitter.Key)
	homesStops(t, "while the home that admitted it lives within the grace", w, found, false, true)
	homesStands(t, h, "while the home that admitted it lives within the grace", identity, room.Stopping, "")
	w.runtime.grace = 0
	homesStops(t, "while the home that admitted it lives past the grace", w, found, true, false)
	homesStands(t, h, "while the home that admitted it lives past the grace", identity, room.Cancelled, "")
	gone := homesProcess(t)
	identity, w, found = stopped("abandoned", gone.Key)
	fine(t, "closing the record of the icebath that admitted the try", gone.Close())
	homesStops(t, "once the home that admitted it is gone", w, found, true, false)
	homesStands(t, h, "once the home that admitted it is gone", identity, room.Cancelled, "")
	identity, w, found = stopped("unhomed", nil)
	homesStops(t, "with no home recorded", w, found, true, false)
	homesStands(t, h, "with no home recorded", identity, room.Cancelled, "")
}

// A session is bound to the one room seat it serves, in the room's words. A session bound to another seat is not bound again, not taken
// up by the member and not noted for the member, while one bound to no seat yet is bound and noted. No seat of a room with no owner binds
// a session, and a binding that can't be read lets no member take the session up
func TestASessionServesOneSeat(t *testing.T) {
	h := build(t)
	ctx := t.Context()
	r := homesRuntime(h, nil)
	h.room(t, "seats")
	found := h.found(t, "seats")
	ann, _ := found.Member("ann")
	bob, _ := found.Member("bob")
	title := "Room: " + found.Name
	task := room.Task{Identity: room.Identity{Room: "seats", Task: "task-1", Thread: "main", Turn: "turn-task-1"}}
	w := &worker{runtime: r, binding: found.Binding()}
	mine := homesSession(t, h, "work", title)
	equal(t, "whether bob may answer in a session bound to no seat", r.bound(ctx, found, bob, mine), true)
	w.tidy(ctx, found, bob, task, mine)
	noted, err := h.store.Session(ctx, "seats", "bob")
	fine(t, "reading the session noted for bob", err)
	equal(t, "the session noted for bob once his session was tidied", noted, mine)
	words := `{"authority":"` + found.Authority + `","member":"bob","owner":"` + keeper + `","profile":"work","room":"seats"}`
	equal(t, "the binding of bob's session", homesBinding(t, h, mine), words)
	equal(t, "the binding the runtime words for bob's seat", r.binding(found, bob, keeper), words)
	fine(t, "binding bob's session to his seat again", r.bind(ctx, found, bob, mine))
	equal(t, "whether bob may answer in his own session", r.bound(ctx, found, bob, mine), true)
	equal(t, "whether ann may answer in bob's session", r.bound(ctx, found, ann, mine), false)
	equal(t, "the session bob takes up", r.sessionOf(ctx, found, bob, title), mine)

	theirs := homesSession(t, h, "work", title)
	fine(t, "binding a session to ann's seat", r.bind(ctx, found, ann, theirs))
	declined(t, "binding ann's session to bob's seat", r.bind(ctx, found, bob, theirs), room.ErrOwner)
	equal(t, "the binding of ann's session once bob's seat was refused it", homesBinding(t, h, theirs), r.binding(found, ann, keeper))
	equal(t, "whether bob may answer in ann's session", r.bound(ctx, found, bob, theirs), false)
	w.tidy(ctx, found, bob, task, theirs)
	noted, err = h.store.Session(ctx, "seats", "bob")
	fine(t, "reading the session noted for bob", err)
	equal(t, "the session noted for bob once ann's session was tidied for him", noted, mine)
	fine(t, "noting ann's session for bob, as the room noted it before the binding", h.store.Seat(ctx, "seats", "bob", theirs))
	equal(t, "the session bob takes up while the room notes ann's session for him", r.sessionOf(ctx, found, bob, title), "")

	astray := homesSession(t, h, "work", title)
	declined(t, "binding a session in a room with no owner", r.bind(ctx, homesOwnerless(t, h), bob, astray), room.ErrOwner)
	equal(t, "the binding of a session a room with no owner was refused", homesBinding(t, h, astray), "")

	fine(t, "closing the rooms", h.store.Close())
	equal(t, "whether bob may answer in his session once its binding can't be read", r.bound(ctx, found, bob, mine), false)
}

// homesOwnerless makes a room with no owner that seats the trio, the way a room comes to be with nobody claiming it
func homesOwnerless(t *testing.T, h *house) room.Room {
	t.Helper()
	seated, err := policy.Seat(trio(), nil)
	fine(t, "seating the members of the room with no owner", err)
	made, fresh, err := h.store.Create(t.Context(), room.Spec{ID: "astray", Name: "Room astray", Members: seated})
	fine(t, "making the room with no owner", err)
	if !fresh {
		t.Fatal("making the room with no owner: expected a new room, got an existing room")
	}
	return made
}

// A profile is current while it is there and this icebath holds none of its replies back as its folder moves or goes
func TestAProfileIsCurrentWhileThereAndNotHeld(t *testing.T) {
	h := build(t)
	r := homesRuntime(h, nil)
	equal(t, "whether a profile that is there is current", r.current("work"), true)
	equal(t, "whether a profile that is not there is current", r.current("nobody"), false)
	r.holdFor = time.Hour
	r.hold("work")
	equal(t, "whether a profile whose replies are held back is current", r.current("work"), false)
	r.mu.Lock()
	r.held["work"] = time.Now().Add(-time.Second)
	r.mu.Unlock()
	equal(t, "whether a profile whose hold is over is current", r.current("work"), true)
}
