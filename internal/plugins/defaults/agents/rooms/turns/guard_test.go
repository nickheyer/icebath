package turns

import (
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// guardRefusal is the error returned when the room's member check rejects a message during admission or claim.
const guardRefusal = "The room refused this message: " + authority.MemberDetail + "."

// guardAnn is the active member in single-responder room tests.
var guardAnn = room.Member{ID: "ann", Profile: "default", Handle: "ann", Name: "Ann"}

// guardRoom creates a two-member test room with Ann and inactive Bob so Prepare accepts the room and @ann targets Ann alone.
func guardRoom(t *testing.T, h *house, id string) room.Room {
	t.Helper()
	return h.room(t, id, guardAnn, room.Member{ID: "bob", Profile: "work", Handle: "bob", Name: "Bob"})
}

// guardOwner updates the room owner directly in SQLite, bypassing store methods: an empty owner deletes the row, and a non-empty owner sets it.
func guardOwner(t *testing.T, h *house, id, owner string) {
	t.Helper()
	uri, err := sqlitex.URI(filepath.Join(h.store.Folder(), "rooms.db"), "_pragma=busy_timeout(10000)")
	fine(t, "build rooms database URI", err)
	db, err := sql.Open("sqlite", uri)
	fine(t, "open rooms database connection", err)
	defer db.Close()
	if owner == "" {
		_, err = db.ExecContext(t.Context(), `DELETE FROM owners WHERE room_id = ?`, id)
	} else {
		_, err = db.ExecContext(t.Context(), `INSERT INTO owners (room_id, owner) VALUES (?, ?) ON CONFLICT (room_id) DO UPDATE SET `+
			`owner = excluded.owner`, id, owner)
	}
	fine(t, "write owner for room "+id, err)
}

// guardWorker acquires a room lease for an idle runtime so the test drives replies directly.
func guardWorker(t *testing.T, h *house, r *Runtime, id string) *worker {
	t.Helper()
	binding := h.found(t, id).Binding()
	lease, err := h.store.Acquire(t.Context(), binding, r.process(), room.LeaseTTL)
	fine(t, "acquire lease for room "+id, err)
	return &worker{runtime: r, binding: binding, lease: lease}
}

// guardBegin starts the first queued reply in the worker's room and returns its attempt without executing it.
func guardBegin(t *testing.T, h *house, w *worker) *attempt {
	t.Helper()
	ctx := t.Context()
	r := w.runtime
	found := h.found(t, w.binding.Room)
	queued, err := h.store.Tasks(ctx, found.ID, room.Queued)
	fine(t, "list queued replies in room "+found.ID, err)
	if len(queued) == 0 {
		t.Fatalf("queued replies in room %s: expected 1, got 0", found.ID)
	}
	task := queued[0]
	member, seated := found.Member(task.Work.Member)
	if !seated {
		t.Fatalf("member for first reply in room %s: expected %s to be present, missing", found.ID, task.Work.Member)
	}
	try, err := h.store.Start(ctx, task.Identity, w.lease, task.Cancels)
	fine(t, "start reply for "+member.ID, err)
	task.Status, task.Generation = room.Running, try.Generation
	return &attempt{runtime: r, found: found, member: member, settings: r.host.Settings(member.Profile), task: task, try: try,
		origin: room.Origin(task.Identity, try.Generation), changed: make(chan struct{}, 1), over: make(chan struct{}),
		done: make(chan struct{})}
}

// guardHold blocks or unblocks replies for profile by acquiring or releasing its migration lock.
func guardHold(r *Runtime, profile string, held bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if held {
		r.held[profile] = time.Now().Add(time.Hour)
		return
	}
	delete(r.held, profile)
}

// guardOver verifies that the attempt's done channel is closed.
func guardOver(t *testing.T, a *attempt, what string) {
	t.Helper()
	select {
	case <-a.done:
	default:
		t.Errorf("%s: expected completed attempt, but done channel is still open", what)
	}
}

// guardTask fetches the current store state for the attempt's task.
func guardTask(t *testing.T, h *house, a *attempt) room.Task {
	t.Helper()
	task, err := h.store.Task(t.Context(), a.task.Identity)
	fine(t, "read task for "+a.member.ID, err)
	return task
}

// Reply requests include the room member guard, the room owner as Principal, and a deterministic RequestID formatted as
// "hosted:<compact JSON task+generation>" with sorted keys and escaped non-ASCII characters. Resumed runs append the attempt number.
// The guard allows operations while the task runs and rejects them once settled.
func TestTheRequestOfAReplyCarriesTheMemberCheck(t *testing.T) {
	identity := room.Identity{Room: "talk", Task: "task-1", Thread: "th-é", Turn: "turn-1"}
	want := `hosted:[{"room_id":"talk","task_id":"task-1","thread_id":"th-\u00e9","turn_id":"turn-1"},3]`
	equal(t, "request ID for fixed attempt", hostedRequest(identity, 3), want)
	equal(t, "request ID for resumed second attempt", resumedRequest(identity, 3, 2), want+":2")
	h := build(t)
	ctx := t.Context()
	h.hosted()
	guardRoom(t, h, "guarded")
	hold := park()
	h.agent.will("guarded", "ann", act{text: "On it.", hold: hold})
	h.say(t, "guarded", "m1", "@ann Please look.")
	h.reaches(t, hold, "ann reply")
	runs := h.agent.runs("guarded")
	if len(runs) != 1 {
		t.Fatalf("runs for single-responder room: expected 1, got %d", len(runs))
	}
	run := runs[0]
	task := h.reply(t, "guarded", "ann")
	equal(t, "request Principal", run.Principal, authority.Principal(keeper))
	equal(t, "request RequestID", run.RequestID, hostedRequest(task.Identity, task.Generation))
	if run.Hosted == nil {
		t.Fatal("member guard on reply: expected non-nil")
	}
	fine(t, "wait for guard readiness", run.Hosted.Ready(ctx))
	release, err := run.Hosted.Hold(ctx, authority.GuardExecute)
	fine(t, "acquire execute guard", err)
	release()
	close(hold.release)
	h.wait(t, "ann reply to settle", func() (string, bool) {
		now, err := h.store.Task(ctx, task.Identity)
		fine(t, "read ann task", err)
		return now.Status, now.Status == room.Settled
	})
	_, err = run.Hosted.Hold(ctx, authority.GuardSubmit)
	declined(t, "guard check on settled reply", err, authority.MemberRefused())
}

// Replies rejected by the member guard before running are deferred without starting a run.
// Replies for a profile temporarily locked for migration are re-queued with room backoff.
func TestAMemberTheCheckRefusesIsPutOff(t *testing.T) {
	t.Run("room missing owner", func(t *testing.T) {
		h := build(t)
		ctx := t.Context()
		r := h.runtime()
		guardRoom(t, h, "barred")
		h.say(t, "barred", "m1", "@ann Anyone there?")
		w := guardWorker(t, h, r, "barred")
		a := guardBegin(t, h, w)
		guardOwner(t, h, "barred", "")
		w.answer(ctx, a)
		guardOver(t, a, "guard-rejected reply")
		task := guardTask(t, h, a)
		if task.Status != room.Deferred || task.Result == nil || task.Result.Reason != refusedWhy {
			t.Errorf("guard-rejected reply: expected deferred with %q, got %s with %+v", refusedWhy, task.Status,
				task.Result)
		}
		equal(t, "runs for guard-rejected reply", len(h.agent.runs("barred")), 0)
		fine(t, "prepare room after deferral", r.Prepare(ctx, w.binding, false))
		if lines := h.lines(t, "barred"); !slices.Contains(lines, "deferred ann g1: "+refusedWhy) {
			t.Errorf("room log after guard rejection: expected deferral reason %q, got\n  %s", refusedWhy,
				strings.Join(lines, "\n  "))
		}
	})
	t.Run("locked profile", func(t *testing.T) {
		h := build(t)
		ctx := t.Context()
		r := h.runtime()
		guardRoom(t, h, "held")
		h.say(t, "held", "m1", "@ann Anyone there?")
		w := guardWorker(t, h, r, "held")
		a := guardBegin(t, h, w)
		guardHold(r, a.member.Profile, true)
		w.answer(ctx, a)
		guardOver(t, a, "reply with locked profile")
		task := guardTask(t, h, a)
		if task.Status != room.Queued || task.Generation != a.try.Generation {
			t.Errorf("reply with locked profile: expected re-queued after generation %d, got %s at generation %d", a.try.Generation,
				task.Status, task.Generation)
		}
		equal(t, "runs for locked profile", len(h.agent.runs("held")), 0)
		r.mu.Lock()
		waited := r.backoff["held"]
		r.mu.Unlock()
		if w.until.IsZero() || waited.length != routeBackoff {
			t.Errorf("backoff for locked profile: expected retry after %s, got worker wait %v and backoff %s",
				routeBackoff, w.until, waited.length)
		}
	})
}

// Runs rejected by the member guard end the task as deferred, unless the room cancelled the task first (in which case it stays cancelled).
// Runs interrupted during shutdown while the task is cancelled also finish as cancelled.
func TestARunTheCheckRefusedEndsItsReply(t *testing.T) {
	t.Run("deferred", func(t *testing.T) {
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
			t.Errorf("guard-rejected run: expected deferred with %q, got %s with %+v", refusedWhy, task.Status,
				task.Result)
		}
	})
	for _, c := range []struct {
		name  string
		reply runner.Reply
	}{
		{"rejected after cancellation", runner.Reply{Failure: guardRefusal}},
		{"interrupted during cancellation", runner.Reply{Halt: runner.HaltShutdown, Failure: shutWhy}},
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
			fine(t, "stop room work", err)
			equal(t, "cancelled replies count", reached, 1)
			a.run = &runner.Run{ID: "run-stopped", Reply: c.reply}
			w.conclude(ctx, a)
			task := guardTask(t, h, a)
			if task.Status != room.Cancelled || task.Cancel != "stop:one" {
				t.Errorf("run %s: expected cancelled with stop:one, got %s with %q", c.name, task.Status,
					task.Cancel)
			}
		})
	}
}

// Stray runs owned by a prior worker that failed the member guard defer the task just like active runs.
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
	fine(t, "complete stray reply run", err)
	if ended := h.record(t, a.member.Profile, a.origin); ended.Reply.Failure != guardRefusal {
		t.Fatalf("stray reply run: expected failure %q, got %+v", guardRefusal, ended.Reply)
	}
	equal(t, "stray task advanced", w.strays(ctx, h.found(t, "strayed")), true)
	task := guardTask(t, h, a)
	if task.Status != room.Deferred || task.Result == nil || task.Result.Reason != refusedWhy {
		t.Errorf("guard-rejected stray reply: expected deferred with %q, got %s with %+v", refusedWhy, task.Status,
			task.Result)
	}
}

// Interrupted runs resume only in a session belonging to the member's seat and only while the member guard allows it, using the room owner
// as Principal and the attempt-indexed RequestID. Sessions bound to other seats, guard rejections, locked profiles, obsolete attempts, and
// repeated interruptions all fail.
func TestTakeUpWantsTheSeatAndTheMember(t *testing.T) {
	h := build(t)
	ctx := t.Context()
	r := h.runtime()
	found := h.room(t, "resumes", guardAnn, room.Member{ID: "bob", Profile: "work", Handle: "bob"})
	h.say(t, "resumes", "m1", "@ann continue")
	w := guardWorker(t, h, r, "resumes")
	a := guardBegin(t, h, w)
	equal(t, "resumed reply member ID", a.member.ID, "ann")
	kept, err := h.host.Store(h.host.Settings(a.member.Profile))
	fine(t, "open session store for profile "+a.member.Profile, err)
	made := func(what, title string) string {
		t.Helper()
		session, err := kept.Create(ctx, &sessionsv1.Session{Profile: a.member.Profile, Source: room.Source, Title: title, Hidden: true})
		fine(t, "create "+what, err)
		return session.GetId()
	}
	own := made("interrupted session", "Room: "+found.Name)
	cut := runner.Cut{Record: runner.Record{Source: room.Source, Origin: a.origin, Profile: a.member.Profile, Session: own, Attempt: 1},
		Request: runner.Request{Profile: a.member.Profile, Source: room.Source, Origin: a.origin, Title: "Room: " + found.Name,
			Text: "continue", Hidden: true}}
	taking := r.TakeUp(ctx, nil, cut)
	equal(t, "decision for unbound session", taking.Way, runner.TakeResume)
	equal(t, "resumed session ID", taking.Request.Session, own)
	equal(t, "resumed Principal", taking.Request.Principal, authority.Principal(keeper))
	equal(t, "resumed RequestID", taking.Request.RequestID,
		resumedRequest(a.task.Identity, a.try.Generation, 2))
	if taking.Request.Hosted == nil {
		t.Fatal("resumed guard: expected non-nil")
	}
	release, err := taking.Request.Hosted.Hold(ctx, authority.GuardExecute)
	fine(t, "acquire single-member execute guard", err)
	release()
	ann, _ := found.Member("ann")
	fine(t, "bind session to ann", h.store.BindTransport(ctx, found.Epoch, found.ID, own,
		r.binding(found, ann, keeper)))
	equal(t, "decision for member-bound session", r.TakeUp(ctx, nil, cut).Way, runner.TakeResume)
	bob, _ := found.Member("bob")
	other := made("bob session", "Room: "+found.Name+" (bob)")
	fine(t, "bind session to bob", h.store.BindTransport(ctx, found.Epoch, found.ID, other, r.binding(found, bob, keeper)))
	elsewhere := cut
	elsewhere.Record.Session = other
	equal(t, "decision for wrong-member session", r.TakeUp(ctx, nil, elsewhere).Way, runner.TakeFail)
	guardOwner(t, h, "resumes", "")
	equal(t, "decision when guard rejects member", r.TakeUp(ctx, nil, cut).Way, runner.TakeFail)
	guardOwner(t, h, "resumes", keeper)
	equal(t, "decision once guard accepts member again", r.TakeUp(ctx, nil, cut).Way, runner.TakeResume)
	guardHold(r, a.member.Profile, true)
	equal(t, "decision when profile is locked", r.TakeUp(ctx, nil, cut).Way, runner.TakeFail)
	guardHold(r, a.member.Profile, false)
	later := cut
	later.Record.Origin = room.Origin(a.task.Identity, a.try.Generation+1)
	equal(t, "decision for obsolete attempt", r.TakeUp(ctx, nil, later).Way, runner.TakeFail)
	tired := cut
	tired.Record.Attempt = cutTries
	equal(t, "decision after max resume attempts", r.TakeUp(ctx, nil, tired).Way, runner.TakeFail)
	equal(t, "decision for valid resumed run", r.TakeUp(ctx, nil, cut).Way, runner.TakeResume)
}

// Approval responses are delivered to the running session only while the member guard allows it, and otherwise remain queued until allowed.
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
	fine(t, "record pending approval", h.store.Wait(ctx, ask))
	a.asked = ask.Request
	_, err := h.store.Answer(ctx, ask.Room, ask.Member, ask.Task, ask.Generation, ask.Request, approvals.Once)
	fine(t, "answer approval in room", err)
	guardOwner(t, h, "approves", "")
	w.asks(ctx, a)
	waiting, err := h.store.Waiting(ctx, "approves")
	fine(t, "read waiting approvals", err)
	if len(waiting) != 1 || waiting[0].Choice != approvals.Once || a.asked != ask.Request || a.withheld != ask.Request {
		t.Errorf("withheld approval: expected still waiting in room, got %+v with asked=%q and withheld=%q",
			waiting, a.asked, a.withheld)
	}
	guardOwner(t, h, "approves", keeper)
	w.asks(ctx, a)
	waiting, err = h.store.Waiting(ctx, "approves")
	fine(t, "read waiting approvals after guard accepts member", err)
	if len(waiting) != 0 || a.asked != "" {
		t.Errorf("released approval: expected delivered and cleared, got %+v with asked=%q", waiting,
			a.asked)
	}
}
