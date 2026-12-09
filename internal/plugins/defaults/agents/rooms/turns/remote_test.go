package turns

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/peers"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/link"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// remoteHouse is a room that seats bob, who answers from the icebath install:far at the address given, and one reply bob owes, with the
// runtime that runs the room's replies and its worker under a lease of this icebath
type remoteHouse struct {
	runtime  *Runtime
	worker   *worker
	found    room.Room
	member   room.Member
	identity room.Identity
}

// remoteFine stops the test on an unexpected error
func remoteFine(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s failed: %v", what, err)
	}
}

// remoteSame notes a failure when two values that should be the same are not
func remoteSame[T comparable](t *testing.T, what string, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("%s: expected %v, got %v", what, want, got)
	}
}

// remoteSeated makes the room with bob's reply queued, a lease of the process process-1 on it, and bob's link to the address given
// with a grant that serves for hours, in the link status given
func remoteSeated(t *testing.T, address, status string) *remoteHouse {
	t.Helper()
	ctx := t.Context()
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	store := room.New(cfg, nil)
	t.Cleanup(func() { store.Close() })
	bob := room.Member{ID: "bob", Handle: "bob", Peer: &room.Peer{Installation: "install:far", Profile: "bob", URL: address + "/p/bob"}}
	made, _, err := store.Create(ctx, room.Spec{ID: "far", Name: "Far", Members: []room.Member{bob}})
	remoteFine(t, "making the room", err)
	said, _, err := store.Append(ctx, room.Draft{Binding: made.Binding(), ID: "user:1", Payload: room.Message{Thread: "main", Text: "Hello"}})
	remoteFine(t, "posting the message bob answers", err)
	identity := room.Identity{Room: made.ID, Task: "task-1", Thread: "main", Turn: "turn-1"}
	_, err = store.Admit(ctx, identity, room.Work{Member: bob.ID, Discussion: said.ID, Source: said.Seq, Prompt: "Hello",
		Input: room.Input{Seqs: []int64{said.Seq}}, Seen: said.Seq}, said.Seq)
	remoteFine(t, "queueing bob's reply", err)
	now := time.Now()
	grant, err := link.Issue([]byte("far secret"), link.Claims{ID: "grant-1", Room: made.ID, Home: made.Authority, Authority: made.Authority,
		Epoch: made.Epoch, Member: bob.ID, Installation: "install:far", Profile: "bob", Policy: strings.Repeat("a", 64),
		Issued: now.UnixMilli(), Expires: now.Add(time.Hour).UnixMilli(), Horizon: now.Add(2 * time.Hour).UnixMilli()})
	remoteFine(t, "issuing bob's grant", err)
	remoteFine(t, "keeping bob's link", store.SaveLink(ctx, room.Link{Room: made.ID, Member: bob.ID, URL: address, Grant: grant,
		Catalog: "{}", Status: status}))
	found, err := store.Room(ctx, made.ID, false)
	remoteFine(t, "reading the room", err)
	r := New(cfg, store, nil, nil, nil, nil, nil, Helpers{})
	lease, err := store.Acquire(ctx, found.Binding(), "process-1", room.LeaseTTL)
	remoteFine(t, "taking the room's lease", err)
	return &remoteHouse{runtime: r, worker: &worker{runtime: r, binding: found.Binding(), lease: lease}, found: found, member: bob,
		identity: identity}
}

// started starts the next try at bob's reply under the worker's lease and gives it as the worker follows it
func (h *remoteHouse) started(t *testing.T) *attempt {
	t.Helper()
	ctx := t.Context()
	task, err := h.runtime.store.Task(ctx, h.identity)
	remoteFine(t, "reading bob's reply", err)
	try, err := h.runtime.store.Start(ctx, h.identity, h.worker.lease, task.Cancels)
	remoteFine(t, "starting bob's reply", err)
	task.Status, task.Generation = room.Running, try.Generation
	return &attempt{runtime: h.runtime, found: h.found, member: h.member, settings: h.runtime.config, task: task, try: try,
		origin: room.Origin(h.identity, try.Generation), changed: make(chan struct{}, 1), over: make(chan struct{}),
		done: make(chan struct{}), remote: true}
}

// noted keeps a receipt that names the run bob's icebath took for the try of the generation given
func (h *remoteHouse) noted(t *testing.T, generation int64, run string) {
	t.Helper()
	_, err := h.runtime.store.SaveReceipt(t.Context(), room.Receipt{Room: h.found.ID, Task: h.identity.Task, Generation: generation,
		Member: h.member.ID, Authority: h.found.Authority, Epoch: h.found.Epoch, Installation: "install:far", Profile: "bob", Run: run})
	remoteFine(t, "keeping the receipt of bob's run", err)
}

// stands checks how bob's reply stands, and the word it waits for when it was put off
func (h *remoteHouse) stands(t *testing.T, what, status, why string) room.Task {
	t.Helper()
	task, err := h.runtime.store.Task(t.Context(), h.identity)
	remoteFine(t, "reading bob's reply "+what, err)
	remoteSame(t, "how bob's reply stands "+what, task.Status, status)
	reason := ""
	if task.Result != nil {
		reason = task.Result.Reason
	}
	remoteSame(t, "the word bob's reply waits for "+what, reason, why)
	return task
}

// linked gives bob's link as the room keeps it
func (h *remoteHouse) linked(t *testing.T) room.Link {
	t.Helper()
	kept, ok, err := h.runtime.store.Link(t.Context(), h.found.ID, h.member.ID)
	remoteFine(t, "reading bob's link", err)
	if !ok {
		t.Fatal("reading bob's link: expected the link, got none")
	}
	return kept
}

// closedAddress is the address of a server that is gone, which nothing answers at
func closedAddress(t *testing.T) string {
	t.Helper()
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	return gone.URL
}

// A member that could not be seated again puts the reply off for member_unseated, and its link keeps what went wrong. A member whose
// icebath could not be reached to seat it again keeps the reply in the queue instead, to be tried again once that icebath answers
func TestUnseatedMemberPutsTheReplyOff(t *testing.T) {
	t.Run("seating refused", func(t *testing.T) {
		h := remoteSeated(t, closedAddress(t), room.LinkReauthorize)
		h.worker.remote(t.Context(), h.started(t))
		h.stands(t, "after seating bob again failed", room.Deferred, unseatedWhy)
		kept := h.linked(t)
		remoteSame(t, "the status of bob's link", kept.Status, room.LinkReauthorize)
		if !strings.Contains(kept.Error, "None of this icebath's peers can reach the member") {
			t.Errorf("the error on bob's link: expected what went wrong in seating bob again, got %q", kept.Error)
		}
	})
	t.Run("icebath out of reach", func(t *testing.T) {
		h := remoteSeated(t, closedAddress(t), room.LinkReady)
		away := &unseated{failures: []error{&peers.Failure{Name: "The peer far", Err: errors.New("connection refused")}}}
		h.worker.unsent(t.Context(), h.started(t), away)
		h.stands(t, "after bob's icebath could not be reached to seat bob again", room.Queued, "")
	})
}

// A followed run whose seat bob's icebath no longer takes, when seating bob again is refused, puts the reply off for member_unseated at
// once, and a followed run that can't be read for as long as a lost reply waits puts it off for member_unreachable
func TestFollowedRunOutOfReachPutsTheReplyOff(t *testing.T) {
	t.Run("seat refused", func(t *testing.T) {
		refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"` + link.CodeGrant + `","message":"The seat was revoked."}}`))
		}))
		t.Cleanup(refusing.Close)
		h := remoteSeated(t, refusing.URL, room.LinkReady)
		a := h.started(t)
		h.noted(t, a.try.Generation, "run-1")
		kept := h.linked(t)
		h.worker.trace(t.Context(), a, link.Seat{URL: kept.URL, Grant: kept.Grant}, "run-1")
		h.stands(t, "after its seat was refused", room.Deferred, unseatedWhy)
	})
	t.Run("icebath out of reach", func(t *testing.T) {
		h := remoteSeated(t, closedAddress(t), room.LinkReady)
		h.runtime.grace = 0
		a := h.started(t)
		h.noted(t, a.try.Generation, "run-1")
		kept := h.linked(t)
		h.worker.trace(t.Context(), a, link.Seat{URL: kept.URL, Grant: kept.Grant}, "run-1")
		h.stands(t, "after its run could not be read", room.Deferred, unreachableWhy)
		remoteSame(t, "the status of bob's link", h.linked(t).Status, room.LinkUnavailable)
	})
}

// A reply that stands as running under the room's lease while no worker follows it, whose run bob's icebath can't be asked about, keeps
// the room waiting for as long as a lost reply waits for a record of its run, then is put off for member_unreachable so the replies after
// it go on. A lost reply whose icebath can't be reached is put off by the same rule
func TestUnfollowedReplyOutOfReachIsPutOff(t *testing.T) {
	h := remoteSeated(t, closedAddress(t), room.LinkReady)
	ctx := t.Context()
	a := h.started(t)
	h.noted(t, a.try.Generation, "run-1")
	task := h.stands(t, "once started", room.Running, "")
	h.runtime.grace = time.Hour
	if h.worker.strayRemote(ctx, h.found, h.member, task) {
		t.Error("looking at the unfollowed reply within the grace: expected nothing moved, got the reply moved")
	}
	if !h.worker.blocked {
		t.Error("looking at the unfollowed reply within the grace: expected the room to wait, got it going on")
	}
	h.stands(t, "within the grace", room.Running, "")
	remoteSame(t, "the status of bob's link", h.linked(t).Status, room.LinkUnavailable)
	h.runtime.grace = 0
	h.worker.blocked = false
	if !h.worker.strayRemote(ctx, h.found, h.member, task) {
		t.Error("looking at the unfollowed reply past the grace: expected the reply put off, got nothing moved")
	}
	h.stands(t, "past the grace", room.Deferred, unreachableWhy)
}

// A reply put off while bob's icebath could not be reached, then tried again, takes up the run of its earlier try where that run ended
// by itself, so bob does not answer twice: no new reply is asked for, and the reply ends with what the earlier run answered
func TestRetriedReplyTakesUpTheEarlierRun(t *testing.T) {
	var mu sync.Mutex
	var asked []string
	far := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet || r.URL.Path != "/v1/room-members/runs/run-1" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"No such run."}}`))
			return
		}
		_, _ = w.Write([]byte(`{"run":"run-1","status":"completed","output":"Done at last."}`))
	}))
	t.Cleanup(far.Close)
	h := remoteSeated(t, far.URL, room.LinkReady)
	ctx := t.Context()
	first := h.started(t)
	h.noted(t, first.try.Generation, "run-1")
	_, err := h.runtime.store.DeferRunning(ctx, first.try, unreachableWhy)
	remoteFine(t, "putting the first try off", err)
	_, err = h.runtime.store.RequeueDeferred(ctx, h.identity, h.found.Binding(), first.try.Generation, first.try.Cancels)
	remoteFine(t, "trying bob's reply again", err)
	second := h.started(t)
	remoteSame(t, "the try retried", second.try.Generation, 2)
	h.worker.remote(ctx, second)
	task := h.stands(t, "after the retry", room.Settled, "")
	if task.Result == nil || task.Result.Text != "Done at last." {
		t.Errorf("the text of bob's reply: expected the earlier run's answer, got %+v", task.Result)
	}
	receipt, ok, err := h.runtime.store.Receipt(ctx, h.found.ID, h.identity.Task, 2)
	remoteFine(t, "reading the receipt of the retried try", err)
	if !ok || receipt.Run != "run-1" {
		t.Errorf("the run the retried try stands for: expected run-1, got %+v", receipt)
	}
	mu.Lock()
	defer mu.Unlock()
	remoteSame(t, "what bob's icebath was asked", strings.Join(asked, ", "), "GET /v1/room-members/runs/run-1")
}

// stopping asks bob's running reply to stop under stop-1 and gives the reply as it stands then
func (h *remoteHouse) stopping(t *testing.T, a *attempt) room.Task {
	t.Helper()
	task, err := h.runtime.store.BeginStop(t.Context(), h.identity, "stop-1", a.try.Cancels)
	remoteFine(t, "asking bob's reply to stop", err)
	return task
}

// A stop of bob's reply that his icebath does not confirm keeps the room waiting for as long as a lost reply waits for a record of its
// run, then puts the reply off, never cancelled, so the replies after it go on: for member_unreachable when his icebath can't be reached,
// and for member_unavailable when it answers and the run does not stop. Letting the reply go then asks its run to stop
func TestUnconfirmedStopIsPutOff(t *testing.T) {
	t.Run("icebath out of reach", func(t *testing.T) {
		h := remoteSeated(t, closedAddress(t), room.LinkReady)
		ctx := t.Context()
		a := h.started(t)
		h.noted(t, a.try.Generation, "run-1")
		task := h.stopping(t, a)
		h.runtime.grace = time.Hour
		if h.worker.stopRemote(ctx, h.found, h.member, task) {
			t.Error("finishing the stop within the grace: expected nothing moved, got the reply moved")
		}
		if !h.worker.blocked {
			t.Error("finishing the stop within the grace: expected the room to wait, got it going on")
		}
		h.stands(t, "within the grace", room.Stopping, "")
		h.runtime.grace = 0
		h.worker.blocked = false
		if !h.worker.stopRemote(ctx, h.found, h.member, task) {
			t.Error("finishing the stop past the grace: expected the reply put off, got nothing moved")
		}
		put := h.stands(t, "past the grace", room.Deferred, unreachableWhy)
		remoteSame(t, "the stop the reply put off keeps", put.Cancel, "stop-1")
		remoteSame(t, "the status of bob's link", h.linked(t).Status, room.LinkUnavailable)
	})
	t.Run("a run that answers and does not stop", func(t *testing.T) {
		var mu sync.Mutex
		var asked []string
		stops := make(chan struct{}, 8)
		far := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			asked = append(asked, r.Method+" "+r.URL.Path)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch r.Method + " " + r.URL.Path {
			case "GET /v1/room-members/runs/run-1":
				_, _ = w.Write([]byte(`{"run":"run-1","status":"running"}`))
			case "POST /v1/room-members/runs/run-1/stop":
				stops <- struct{}{}
				_, _ = w.Write([]byte(`{"run":"run-1","status":"stopping"}`))
			default:
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"No such run."}}`))
			}
		}))
		t.Cleanup(far.Close)
		h := remoteSeated(t, far.URL, room.LinkReady)
		ctx := t.Context()
		a := h.started(t)
		h.noted(t, a.try.Generation, "run-1")
		task := h.stopping(t, a)
		h.runtime.grace = time.Hour
		if h.worker.stopRemote(ctx, h.found, h.member, task) {
			t.Error("finishing the stop of a run that goes on, within the grace: expected nothing moved, got the reply moved")
		}
		h.stands(t, "while its run goes on within the grace", room.Stopping, "")
		h.runtime.grace = 0
		h.worker.blocked = false
		if !h.worker.stopRemote(ctx, h.found, h.member, task) {
			t.Error("finishing the stop of a run that goes on, past the grace: expected the reply put off, got nothing moved")
		}
		h.stands(t, "while its run goes on past the grace", room.Deferred, unconfirmedWhy)
		for range 2 {
			select {
			case <-stops:
			default:
				t.Error("finishing the stop: expected bob's icebath asked to stop the run each time, got fewer asks")
			}
		}
		discarded, err := h.runtime.Discard(ctx, h.found.Binding(), h.identity.Task, 0, 0)
		remoteFine(t, "letting the put off reply go", err)
		remoteSame(t, "how the reply stands once let go", discarded.Status, room.Cancelled)
		select {
		case <-stops:
		case <-time.After(10 * time.Second):
			t.Error("letting the put off reply go: expected bob's icebath asked to stop the run, got no ask")
		}
	})
}

// remoteRevokes is bob's icebath as it answers the revokes of grants sent to it: the grant gone is refused as one it can't verify, the
// grant policy for a change of what the profile may do, the grant down with a failure to try again later, and every other grant is
// taken. It gives how often a grant was sent
func remoteRevokes(t *testing.T) (*httptest.Server, func(grant string) int) {
	t.Helper()
	var mu sync.Mutex
	revoked := map[string]int{}
	far := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		grant := strings.TrimPrefix(r.Header.Get("Authorization"), link.Scheme+" ")
		mu.Lock()
		revoked[grant]++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path != "/v1/room-members/grants/revoke":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"No such route."}}`))
		case grant == "gone":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"` + link.CodeGrant + `","message":"The grant is past its time."}}`))
		case grant == "policy":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":"` + link.CodePolicy + `","message":"The profile's permissions changed."}}`))
		case grant == "down":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":"busy","message":"Try again."}}`))
		default:
			_, _ = w.Write([]byte(`{"revoked":true}`))
		}
	}))
	t.Cleanup(far.Close)
	return far, func(grant string) int {
		mu.Lock()
		defer mu.Unlock()
		return revoked[grant]
	}
}

// The grant revokes this icebath owes are sent by the look at the rooms: one the member icebath takes, or refuses as a grant it can't
// verify, is forgotten, and one that fails, a refusal for a change of what the profile may do among them, stays owed with the failure
// counted and a later time to be sent again. A grant handed for a seat and never kept is held while its room lives and owed at once for
// a room that is gone
func TestOwedRevokesAreSent(t *testing.T) {
	far, sent := remoteRevokes(t)
	h := remoteSeated(t, far.URL, room.LinkReady)
	ctx := t.Context()
	later := time.Now().Add(time.Hour)
	for _, grant := range []string{"fine", "gone", "down", "policy"} {
		remoteFine(t, "owing the revoke of "+grant, h.runtime.store.OweRevoke(ctx, "old-room", "bob", far.URL, grant, later))
	}
	h.runtime.revokeOwed(ctx)
	for _, grant := range []string{"fine", "gone", "down", "policy"} {
		remoteSame(t, "the sends of "+grant+" by the first look", sent(grant), 1)
	}
	owes, err := h.runtime.store.OwesRevokes(ctx)
	remoteFine(t, "asking whether a revoke is owed", err)
	if !owes {
		t.Error("the revokes that failed: expected them still owed, got nothing owed")
	}
	due, err := h.runtime.store.DueRevokes(ctx, 8)
	remoteFine(t, "reading the due revokes", err)
	remoteSame(t, "the revokes due at once after a failed send", len(due), 0)
	h.runtime.revokeOwed(ctx)
	for _, grant := range []string{"fine", "gone", "down", "policy"} {
		remoteSame(t, "the sends of "+grant+" before a failed revoke's time came again", sent(grant), 1)
	}
	// Each failed send was counted once: made due again with one more failure counted, each of the two stands at two
	for _, grant := range []string{"down", "policy"} {
		remoteFine(t, "making the revoke of "+grant+" due again", h.runtime.store.SettleRevoke(ctx, "old-room", "bob", room.GrantDigest(grant),
			time.Now().Add(-time.Second)))
	}
	due, err = h.runtime.store.DueRevokes(ctx, 8)
	remoteFine(t, "reading the revokes made due again", err)
	counted := map[string]int{}
	for _, owed := range due {
		counted[owed.Grant] = owed.Attempts
	}
	remoteSame(t, "the revokes due again", len(counted), 2)
	remoteSame(t, "the failed sends the revoke of down carries", counted["down"], 2)
	remoteSame(t, "the failed sends the revoke of policy carries", counted["policy"], 2)
	// A grant handed for a seat of the live room and never kept waits for the room, and one for a room that is gone is owed at once
	remoteFine(t, "forgoing a grant of the live room", h.runtime.Forgo(ctx, h.found.ID, "bob", far.URL, "held-grant"))
	remoteFine(t, "forgoing a grant of a room that is gone", h.runtime.Forgo(ctx, "gone-room", "bob", far.URL, "owed-grant"))
	held, err := h.runtime.store.HeldRevokes(ctx, h.found.ID)
	remoteFine(t, "reading the held revokes", err)
	if len(held) != 1 || held[0].Grant != "held-grant" {
		t.Errorf("the held revokes of the live room: expected held-grant, got %+v", held)
	}
	h.runtime.revokeOwed(ctx)
	remoteSame(t, "the sends of the grant of the room that is gone", sent("owed-grant"), 1)
	remoteSame(t, "the sends of the grant held for the live room", sent("held-grant"), 0)
	remoteSame(t, "the sends of down once it was due again", sent("down"), 2)
	remoteSame(t, "the sends of policy once it was due again", sent("policy"), 2)
	remoteSame(t, "the sends of the revoke taken at once", sent("fine"), 1)
	remoteSame(t, "the sends of the revoke refused as a grant that can't be verified", sent("gone"), 1)
}

// A grant handed for a seat that can't be kept to be revoked later, as its member is owed all the revokes it may be, is revoked at once:
// done with when the member icebath takes the revoke or refuses the grant as one it can't verify, and an error when it fails otherwise,
// a refusal for a change of what the profile may do among them, so the grant is never dropped quietly
func TestForgoRevokesAtOnceWhenNoneCanBeOwed(t *testing.T) {
	far, sent := remoteRevokes(t)
	h := remoteSeated(t, far.URL, room.LinkReady)
	ctx := t.Context()
	later := time.Now().Add(time.Hour)
	for _, grant := range []string{"owed-0", "owed-1", "owed-2", "owed-3"} {
		remoteFine(t, "owing the revoke of "+grant, h.runtime.store.OweRevoke(ctx, "gone-room", "bob", far.URL, grant, later))
	}
	for _, grant := range []string{"fine", "gone"} {
		remoteFine(t, "forgoing "+grant+" with no revoke left to owe", h.runtime.Forgo(ctx, "gone-room", "bob", far.URL, grant))
		remoteSame(t, "the sends of "+grant, sent(grant), 1)
	}
	for _, grant := range []string{"policy", "down"} {
		err := h.runtime.Forgo(ctx, "gone-room", "bob", far.URL, grant)
		if err == nil || !strings.Contains(err.Error(), "revoking it now failed") {
			t.Errorf("forgoing %s with no revoke left to owe: expected the error that revoking it now failed, got %v", grant, err)
		}
		remoteSame(t, "the sends of "+grant, sent(grant), 1)
	}
	due, err := h.runtime.store.DueRevokes(ctx, 8)
	remoteFine(t, "reading the due revokes", err)
	remoteSame(t, "the revokes owed after the grants revoked at once", len(due), 4)
	for _, owed := range due {
		if !strings.HasPrefix(owed.Grant, "owed-") {
			t.Errorf("the revokes owed after the grants revoked at once: expected only the four owed before, got %v", owed)
		}
	}
}

// A revoke that failed waits five seconds to be sent again, twice as long after each failure before it, and an hour at the most
func TestOwedRevokeWaits(t *testing.T) {
	for _, wait := range []struct {
		attempts int
		want     time.Duration
	}{{0, 5 * time.Second}, {1, 10 * time.Second}, {2, 20 * time.Second}, {9, 2560 * time.Second}, {10, time.Hour}, {20, time.Hour},
		{21, time.Hour}, {1 << 20, time.Hour}, {-1, 5 * time.Second}} {
		remoteSame(t, "the wait after a failed revoke counted "+strconv.Itoa(wait.attempts)+" failures before", revokeDelay(wait.attempts),
			wait.want)
	}
}

// The running look at the rooms sends the grant revokes this icebath owes with nothing else asking for them: the revoke of the grant of
// bob's link, which the Disband of his room owes in the write that disbands it, is sent by the first look and forgotten once bob's
// icebath took it, and a revoke owed later is sent by the look that Revoking calls for, long before the next poll would come
func TestTheLookAtTheRoomsSendsTheOwedRevokes(t *testing.T) {
	sent := make(chan string, 8)
	far := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost || r.URL.Path != "/v1/room-members/grants/revoke" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"No such route."}}`))
			return
		}
		sent <- strings.TrimPrefix(r.Header.Get("Authorization"), link.Scheme+" ")
		_, _ = w.Write([]byte(`{"revoked":true}`))
	}))
	t.Cleanup(far.Close)
	h := remoteSeated(t, far.URL, room.LinkReady)
	ctx := t.Context()
	grant := h.linked(t).Grant
	_, err := h.runtime.store.Disband(ctx, h.found.Binding())
	remoteFine(t, "disbanding bob's room while it keeps his link", err)
	if _, kept, err := h.runtime.store.Link(ctx, h.found.ID, h.member.ID); err != nil || kept {
		t.Fatalf("bob's link once his room was disbanded: expected it gone, got kept %v and the error %v", kept, err)
	}
	owes, err := h.runtime.store.OwesRevokes(ctx)
	remoteFine(t, "asking whether a revoke is owed once the room was disbanded", err)
	if !owes {
		t.Fatal("the revoke of bob's grant once his room was disbanded: expected it owed, got nothing owed")
	}
	// No poll comes while the test runs, so a revoke is sent only by the first look or by one the runtime is woken for
	h.runtime.idle = time.Hour
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.runtime.Start(ctx, nil)
	}()
	t.Cleanup(func() {
		h.runtime.Close()
		<-done
	})
	received := func(what, want string) {
		t.Helper()
		select {
		case got := <-sent:
			remoteSame(t, "the grant "+what+" revoked", got, want)
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: expected the revoke of %s sent to bob's icebath, got none", what, want)
		}
	}
	received("the first look", grant)
	later := time.Now().Add(time.Hour)
	remoteFine(t, "owing the revoke of a grant never kept", h.runtime.store.OweRevoke(ctx, h.found.ID, h.member.ID, far.URL, "late-grant",
		later))
	h.runtime.Revoking()
	// The look Revoking called for comes after the first look ended, so the first revoke was settled by then
	received("the look Revoking called for", "late-grant")
	// Close returns once the look in progress ended, its revoke settled with it
	remoteFine(t, "closing the rooms runtime", h.runtime.Close())
	<-done
	owes, err = h.runtime.store.OwesRevokes(ctx)
	remoteFine(t, "asking whether a revoke is owed once both were sent", err)
	if owes {
		t.Error("the revokes once bob's icebath took both: expected them forgotten, got one still owed")
	}
	select {
	case got := <-sent:
		t.Errorf("the revokes sent: expected each sent once, got %q sent again", got)
	default:
	}
}
