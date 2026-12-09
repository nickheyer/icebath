package turns

import (
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// guardRefusal is how the agent words a member the member check of the room refused as the message of its reply was admitted or claimed
const guardRefusal = "The room refused this message: " + authority.MemberDetail + "."

// guardAnn is the one member of the rooms of these tests that seat a single member
var guardAnn = room.Member{ID: "ann", Profile: "default", Handle: "ann", Name: "Ann"}

// guardRoom creates a two-member test room with Ann and a quiet Bob so Prepare accepts the room and @ann targets Ann alone
func guardRoom(t *testing.T, h *house, id string) room.Room {
	t.Helper()
	return h.room(t, id, guardAnn, room.Member{ID: "bob", Profile: "work", Handle: "bob", Name: "Bob"})
}

// guardOwner writes the owner of the room through a connection of its own to the rooms file, a change no verb of the store makes: the
// owner row deleted for an empty owner, and the stamp given otherwise
func guardOwner(t *testing.T, h *house, id, owner string) {
	t.Helper()
	uri, err := sqlitex.URI(filepath.Join(h.store.Folder(), "rooms.db"), "_pragma=busy_timeout(10000)")
	fine(t, "naming the rooms file", err)
	db, err := sql.Open("sqlite", uri)
	fine(t, "opening another connection to the rooms file", err)
	defer db.Close()
	if owner == "" {
		_, err = db.ExecContext(t.Context(), `DELETE FROM owners WHERE room_id = ?`, id)
	} else {
		_, err = db.ExecContext(t.Context(), `INSERT INTO owners (room_id, owner) VALUES (?, ?) ON CONFLICT (room_id) DO UPDATE SET `+
			`owner = excluded.owner`, id, owner)
	}
	fine(t, "writing the owner of the room "+id, err)
}

// guardWorker takes the lease on the room for a runtime no look at the rooms runs, so the test moves the replies of the room itself
func guardWorker(t *testing.T, h *house, r *Runtime, id string) *worker {
	t.Helper()
	binding := h.found(t, id).Binding()
	lease, err := h.store.Acquire(t.Context(), binding, r.process, room.LeaseTTL)
	fine(t, "taking the lease on the room "+id, err)
	return &worker{runtime: r, binding: binding, lease: lease}
}

// guardBegin starts the first reply that waits in the room of the worker as next starts it, and returns its try, which nothing has
// answered yet
func guardBegin(t *testing.T, h *house, w *worker) *attempt {
	t.Helper()
	ctx := t.Context()
	r := w.runtime
	found := h.found(t, w.binding.Room)
	queued, err := h.store.Tasks(ctx, found.ID, room.Queued)
	fine(t, "listing the replies that wait in the room "+found.ID, err)
	if len(queued) == 0 {
		t.Fatalf("the replies that wait in the room %s: expected one, got none", found.ID)
	}
	task := queued[0]
	member, seated := found.Member(task.Work.Member)
	if !seated {
		t.Fatalf("the member of the first reply of the room %s: expected a seat for %s, got none", found.ID, task.Work.Member)
	}
	try, err := h.store.Start(ctx, task.Identity, w.lease, task.Cancels)
	fine(t, "starting the reply of "+member.ID, err)
	task.Status, task.Generation = room.Running, try.Generation
	return &attempt{runtime: r, found: found, member: member, settings: r.host.Settings(member.Profile), task: task, try: try,
		origin: room.Origin(task.Identity, try.Generation), changed: make(chan struct{}, 1), over: make(chan struct{}),
		done: make(chan struct{})}
}

// guardHold holds the replies of the profile back for longer than any test runs, or lets them go again, as a move of its folder does
func guardHold(r *Runtime, profile string, held bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if held {
		r.held[profile] = time.Now().Add(time.Hour)
		return
	}
	delete(r.held, profile)
}

// guardOver fails the test unless nothing more is done for the try
func guardOver(t *testing.T, a *attempt, what string) {
	t.Helper()
	select {
	case <-a.done:
	default:
		t.Errorf("%s: expected nothing more done for the try, got a try that still goes on", what)
	}
}

// guardTask reads the reply of the try as the store has it now
func guardTask(t *testing.T, h *house, a *attempt) room.Task {
	t.Helper()
	task, err := h.store.Task(t.Context(), a.task.Identity)
	fine(t, "reading the reply of "+a.member.ID, err)
	return task
}

// The request of a member's reply carries the member check of the room for its try, the room's owner as the principal its message is
// admitted for, and the request id of its try, the text every icebath makes for that try: "hosted:" and the task and the try as compact
// JSON with sorted keys and text past ASCII escaped, as upstream's json.dumps writes it. A run taken up again goes on under the request id
// of its try and its attempt. The check passes while the try runs and refuses the member once the reply settled
func TestTheRequestOfAReplyCarriesTheMemberCheck(t *testing.T) {
	identity := room.Identity{Room: "talk", Task: "task-1", Thread: "th-é", Turn: "turn-1"}
	want := `hosted:[{"room_id":"talk","task_id":"task-1","thread_id":"th-\u00e9","turn_id":"turn-1"},3]`
	equal(t, "the request id of a fixed try", hostedRequest(identity, 3), want)
	equal(t, "the request id of that try taken up again as its second attempt", resumedRequest(identity, 3, 2), want+":2")
	h := build(t)
	ctx := t.Context()
	h.hosted()
	guardRoom(t, h, "guarded")
	hold := park()
	h.agent.will("guarded", "ann", act{text: "On it.", hold: hold})
	h.say(t, "guarded", "m1", "@ann Please look.")
	h.reaches(t, hold, "the reply of ann")
	runs := h.agent.runs("guarded")
	if len(runs) != 1 {
		t.Fatalf("runs of a room whose one member answers: expected 1, got %d", len(runs))
	}
	run := runs[0]
	task := h.reply(t, "guarded", "ann")
	equal(t, "the principal the message of the reply is admitted for", run.Principal, authority.Principal(keeper))
	equal(t, "the request id the message of the reply is admitted under", run.RequestID, hostedRequest(task.Identity, task.Generation))
	if run.Hosted == nil {
		t.Fatal("the member check of the reply: expected one, got none")
	}
	fine(t, "readying the member check of a reply that runs", run.Hosted.Ready(ctx))
	release, err := run.Hosted.Hold(ctx, authority.GuardExecute)
	fine(t, "holding the member check of a reply that runs", err)
	release()
	close(hold.release)
	h.wait(t, "the reply of ann to settle", func() (string, bool) {
		now, err := h.store.Task(ctx, task.Identity)
		fine(t, "reading the reply of ann", err)
		return now.Status, now.Status == room.Settled
	})
	_, err = run.Hosted.Hold(ctx, authority.GuardSubmit)
	declined(t, "the member check of a reply that settled", err, authority.MemberRefused())
}

// A member the member check of the room refuses before its reply runs has the reply put off with words that say so, and no run starts.
// A member whose profile is held back as its folder moves has its reply wait its turn again instead, the room tried again after a wait
func TestAMemberTheCheckRefusesIsPutOff(t *testing.T) {
	t.Run("a member of a room with no owner", func(t *testing.T) {
		h := build(t)
		ctx := t.Context()
		r := h.runtime()
		guardRoom(t, h, "barred")
		h.say(t, "barred", "m1", "@ann Anyone there?")
		w := guardWorker(t, h, r, "barred")
		a := guardBegin(t, h, w)
		guardOwner(t, h, "barred", "")
		w.answer(ctx, a)
		guardOver(t, a, "a reply whose member the check refused")
		task := guardTask(t, h, a)
		if task.Status != room.Deferred || task.Result == nil || task.Result.Reason != refusedWhy {
			t.Errorf("a reply whose member the check refused: expected it put off for %q, got %s with %+v", refusedWhy, task.Status,
				task.Result)
		}
		equal(t, "runs of a reply whose member the check refused", len(h.agent.runs("barred")), 0)
		fine(t, "preparing the room once the reply was put off", r.Prepare(ctx, w.binding, false))
		if lines := h.lines(t, "barred"); !slices.Contains(lines, "deferred ann g1: "+refusedWhy) {
			t.Errorf("the room log once the check refused the member: expected the reply put off for %q, got\n  %s", refusedWhy,
				strings.Join(lines, "\n  "))
		}
	})
	t.Run("a member whose profile is held back", func(t *testing.T) {
		h := build(t)
		ctx := t.Context()
		r := h.runtime()
		guardRoom(t, h, "held")
		h.say(t, "held", "m1", "@ann Anyone there?")
		w := guardWorker(t, h, r, "held")
		a := guardBegin(t, h, w)
		guardHold(r, a.member.Profile, true)
		w.answer(ctx, a)
		guardOver(t, a, "a reply whose profile is held back")
		task := guardTask(t, h, a)
		if task.Status != room.Queued || task.Generation != a.try.Generation {
			t.Errorf("a reply whose profile is held back: expected it queued again after try %d, got %s after try %d", a.try.Generation,
				task.Status, task.Generation)
		}
		equal(t, "runs of a reply whose profile is held back", len(h.agent.runs("held")), 0)
		r.mu.Lock()
		waited := r.backoff["held"]
		r.mu.Unlock()
		if w.until.IsZero() || waited.length != routeBackoff {
			t.Errorf("the room of a reply whose profile is held back: expected it looked at again after %s, got the worker's wait %v and "+
				"a wait of %s", routeBackoff, w.until, waited.length)
		}
	})
}

// A run of a reply that failed as the member check of the room refused its member ends the reply as the check saw it: put off with
// the words that say so, or cancelled when the stop of the room reached the task first, as the check wants the task running. A run cut
// off while its reply is being stopped ends the reply as stopped too
func TestARunTheCheckRefusedEndsItsReply(t *testing.T) {
	t.Run("put off", func(t *testing.T) {
		h := build(t)
		ctx := t.Context()
		r := h.runtime()
		guardRoom(t, h, "refused")
		h.say(t, "refused", "m1", "@ann Anyone there?")
		w := guardWorker(t, h, r, "refused")
		a := guardBegin(t, h, w)
		a.run = &runner.Run{ID: "run-refused", Reply: runner.Reply{Failure: guardRefusal}}
		w.conclude(ctx, a)
		task := guardTask(t, h, a)
		if task.Status != room.Deferred || task.Result == nil || task.Result.Reason != refusedWhy {
			t.Errorf("a reply whose run the check refused: expected it put off for %q, got %s with %+v", refusedWhy, task.Status,
				task.Result)
		}
	})
	for _, c := range []struct {
		name  string
		reply runner.Reply
	}{
		{"refused after the stop", runner.Reply{Failure: guardRefusal}},
		{"cut off while stopping", runner.Reply{Halt: runner.HaltShutdown, Failure: shutWhy}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := build(t)
			ctx := t.Context()
			r := h.runtime()
			found := guardRoom(t, h, "stopped")
			h.say(t, "stopped", "m1", "@ann Anyone there?")
			w := guardWorker(t, h, r, "stopped")
			a := guardBegin(t, h, w)
			_, reached, _, err := r.Halt(ctx, found.Binding(), "stop:one")
			fine(t, "stopping the work of the room", err)
			equal(t, "replies the stop reached", reached, 1)
			a.run = &runner.Run{ID: "run-stopped", Reply: c.reply}
			w.conclude(ctx, a)
			task := guardTask(t, h, a)
			if task.Status != room.Cancelled || task.Cancel != "stop:one" {
				t.Errorf("a reply whose run ended %s: expected it cancelled under stop:one, got %s under %q", c.name, task.Status,
					task.Cancel)
			}
		})
	}
}

// A reply left running under the lease of its worker that no worker follows any more, whose run ended as the member check of the room
// refused its member, is put off with the words that say so, as the worker that follows a run puts such a reply off
func TestAStrayRunTheCheckRefusedIsPutOff(t *testing.T) {
	h := build(t)
	ctx := t.Context()
	r := h.runtime()
	guardRoom(t, h, "strayed")
	h.say(t, "strayed", "m1", "@ann Anyone there?")
	w := guardWorker(t, h, r, "strayed")
	a := guardBegin(t, h, w)
	h.agent.will("strayed", "ann", act{failure: guardRefusal})
	_, err := h.host.Run(ctx, runner.Request{Profile: a.member.Profile, Source: room.Source, Origin: a.origin, Title: "Room strayed",
		Text: "Anyone there?", Hidden: true})
	fine(t, "running the message of the reply to its end", err)
	if ended := h.record(t, a.member.Profile, a.origin); ended.Reply.Failure != guardRefusal {
		t.Fatalf("the run of the stray reply: expected it failed for %q, got %+v", guardRefusal, ended.Reply)
	}
	equal(t, "whether the stray reply was moved", w.strays(ctx, h.found(t, "strayed")), true)
	task := guardTask(t, h, a)
	if task.Status != room.Deferred || task.Result == nil || task.Result.Reason != refusedWhy {
		t.Errorf("a stray reply whose run the check refused: expected it put off for %q, got %s with %+v", refusedWhy, task.Status,
			task.Result)
	}
}

// A run of a member's reply an icebath left cut off goes on only in a session that serves the member's seat, and only while the member
// check of the room lets the member take it up: it goes on behind the check of the member alone, for the room's owner, under the request
// id of its try and its next attempt. A session bound to another seat, a member the check refuses, a profile held back, a try the room
// no longer waits for and a run cut off time after time are each told as cut off
func TestTakeUpWantsTheSeatAndTheMember(t *testing.T) {
	h := build(t)
	ctx := t.Context()
	r := h.runtime()
	found := h.room(t, "resumes", guardAnn, room.Member{ID: "bob", Profile: "work", Handle: "bob"})
	h.say(t, "resumes", "m1", "@ann go on")
	w := guardWorker(t, h, r, "resumes")
	a := guardBegin(t, h, w)
	equal(t, "the member of the reply taken up", a.member.ID, "ann")
	kept, err := h.host.Store(h.host.Settings(a.member.Profile))
	fine(t, "opening the session store of the profile "+a.member.Profile, err)
	made := func(what, title string) string {
		t.Helper()
		session, err := kept.Create(ctx, &sessionsv1.Session{Profile: a.member.Profile, Source: room.Source, Title: title, Hidden: true})
		fine(t, "making "+what, err)
		return session.GetId()
	}
	own := made("the session the cut run is in", "Room: "+found.Name)
	cut := runner.Cut{Record: runner.Record{Source: room.Source, Origin: a.origin, Profile: a.member.Profile, Session: own, Attempt: 1},
		Request: runner.Request{Profile: a.member.Profile, Source: room.Source, Origin: a.origin, Title: "Room: " + found.Name,
			Text: "go on", Hidden: true}}
	taking := r.TakeUp(ctx, nil, cut)
	equal(t, "what becomes of a cut run in a session no seat holds", taking.Way, runner.TakeResume)
	equal(t, "the session the cut run goes on in", taking.Request.Session, own)
	equal(t, "the principal the cut run's message is admitted for", taking.Request.Principal, authority.Principal(keeper))
	equal(t, "the request id the cut run's message is admitted under", taking.Request.RequestID,
		resumedRequest(a.task.Identity, a.try.Generation, 2))
	if taking.Request.Hosted == nil {
		t.Fatal("the member check the cut run goes on behind: expected one, got none")
	}
	release, err := taking.Request.Hosted.Hold(ctx, authority.GuardExecute)
	fine(t, "holding the member check of the member alone", err)
	release()
	ann, _ := found.Member("ann")
	fine(t, "binding the session of the cut run to the seat of ann", h.store.BindTransport(ctx, found.Epoch, found.ID, own,
		r.binding(found, ann, keeper)))
	equal(t, "what becomes of a cut run in a session of its seat", r.TakeUp(ctx, nil, cut).Way, runner.TakeResume)
	bob, _ := found.Member("bob")
	other := made("a session the seat of bob holds", "Room: "+found.Name+" (bob)")
	fine(t, "binding a session to the seat of bob", h.store.BindTransport(ctx, found.Epoch, found.ID, other, r.binding(found, bob, keeper)))
	elsewhere := cut
	elsewhere.Record.Session = other
	equal(t, "what becomes of a cut run in a session another seat holds", r.TakeUp(ctx, nil, elsewhere).Way, runner.TakeFail)
	guardOwner(t, h, "resumes", "")
	equal(t, "what becomes of a cut run whose member the check refuses", r.TakeUp(ctx, nil, cut).Way, runner.TakeFail)
	guardOwner(t, h, "resumes", keeper)
	equal(t, "what becomes of a cut run once the check lets its member again", r.TakeUp(ctx, nil, cut).Way, runner.TakeResume)
	guardHold(r, a.member.Profile, true)
	equal(t, "what becomes of a cut run whose profile is held back", r.TakeUp(ctx, nil, cut).Way, runner.TakeFail)
	guardHold(r, a.member.Profile, false)
	later := cut
	later.Record.Origin = room.Origin(a.task.Identity, a.try.Generation+1)
	equal(t, "what becomes of a cut run of a try the room does not wait for", r.TakeUp(ctx, nil, later).Way, runner.TakeFail)
	tired := cut
	tired.Record.Attempt = cutTries
	equal(t, "what becomes of a run cut off time after time", r.TakeUp(ctx, nil, tired).Way, runner.TakeFail)
	equal(t, "what becomes of the cut run in the end", r.TakeUp(ctx, nil, cut).Way, runner.TakeResume)
}

// The answer the room holds for an approval a member's reply asked is handed to the session of the reply only while the member check of
// the room lets the member take it: refused, the answer waits in the room for the next look, and it goes once the check lets the member
// again
func TestAnApprovalAnswerWaitsForTheMemberCheck(t *testing.T) {
	h := build(t)
	ctx := t.Context()
	r := h.runtime()
	guardRoom(t, h, "approves")
	h.say(t, "approves", "m1", "@ann Wipe the notes.")
	w := guardWorker(t, h, r, "approves")
	a := guardBegin(t, h, w)
	ask := room.Ask{Room: a.found.ID, Member: a.member.ID, Task: a.task.Task, Generation: a.try.Generation, Session: "session-1",
		Request: "approval-1", Command: "wipe", Reason: wipes, Choices: []string{approvals.Once, approvals.Deny}}
	fine(t, "showing the approval in the room", h.store.Wait(ctx, ask))
	a.asked = ask.Request
	_, err := h.store.Answer(ctx, ask.Room, ask.Member, ask.Task, ask.Generation, ask.Request, approvals.Once)
	fine(t, "answering the approval in the room", err)
	guardOwner(t, h, "approves", "")
	w.asks(ctx, a)
	waiting, err := h.store.Waiting(ctx, "approves")
	fine(t, "reading the approvals of the room", err)
	if len(waiting) != 1 || waiting[0].Choice != approvals.Once || a.asked != ask.Request || a.withheld != ask.Request {
		t.Errorf("an answer the check keeps from the member: expected it waiting in the room, got %+v with the try waiting on %q and %q "+
			"withheld", waiting, a.asked, a.withheld)
	}
	guardOwner(t, h, "approves", keeper)
	w.asks(ctx, a)
	waiting, err = h.store.Waiting(ctx, "approves")
	fine(t, "reading the approvals of the room once the check lets the member", err)
	if len(waiting) != 0 || a.asked != "" {
		t.Errorf("an answer the check lets the member take: expected it handed over and let go, got %+v with the try waiting on %q", waiting,
			a.asked)
	}
}
