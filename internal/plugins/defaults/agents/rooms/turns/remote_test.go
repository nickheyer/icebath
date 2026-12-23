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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/peers"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/link"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// remoteHouse provides a test room with remote member bob, a queued task, and a leased worker.
type remoteHouse struct {
	runtime  *Runtime
	worker   *worker
	found    room.Room
	member   room.Member
	identity room.Identity
}

// remoteFine fails the test if err is non-nil.
func remoteFine(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s failed: %v", what, err)
	}
}

// remoteSame fails the test if got differs from want.
func remoteSame[T comparable](t *testing.T, what string, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("%s: expected %v, got %v", what, want, got)
	}
}

// remoteSeated creates a room with remote member bob, a queued reply, an active lease, and a link at address.
func remoteSeated(t *testing.T, address, status string) *remoteHouse {
	t.Helper()
	ctx := t.Context()
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	store := room.New(cfg, nil)
	t.Cleanup(func() { store.Close() })
	bob := room.Member{ID: "bob", Handle: "bob", Peer: &room.Peer{Installation: "install:far", Profile: "bob", URL: address + "/p/bob"}}
	made, _, err := store.Create(ctx, room.Spec{ID: "far", Name: "Far", Members: []room.Member{bob}})
	remoteFine(t, "creating room", err)
	said, _, err := store.Append(ctx, room.Draft{Binding: made.Binding(), ID: "user:1", Payload: room.Message{Thread: "main", Text: "Hello"}})
	remoteFine(t, "appending message", err)
	identity := room.Identity{Room: made.ID, Task: "task-1", Thread: "main", Turn: "turn-1"}
	_, err = store.Admit(ctx, identity, room.Work{Member: bob.ID, Discussion: said.ID, Source: said.Seq, Prompt: "Hello",
		Input: room.Input{Seqs: []int64{said.Seq}}, Seen: said.Seq}, said.Seq)
	remoteFine(t, "queueing bob reply", err)
	now := time.Now()
	grant, err := link.Issue([]byte("far secret"), link.Claims{ID: "grant-1", Room: made.ID, Home: made.Authority, Authority: made.Authority,
		Epoch: made.Epoch, Member: bob.ID, Installation: "install:far", Profile: "bob", Policy: strings.Repeat("a", 64),
		Issued: now.UnixMilli(), Expires: now.Add(time.Hour).UnixMilli(), Horizon: now.Add(2 * time.Hour).UnixMilli()})
	remoteFine(t, "issuing bob grant", err)
	remoteFine(t, "saving bob link", store.SaveLink(ctx, room.Link{Room: made.ID, Member: bob.ID, URL: address, Grant: grant,
		Catalog: "{}", Status: status}))
	found, err := store.Room(ctx, made.ID, false)
	remoteFine(t, "reading room", err)
	stores := sessions.New(cfg, nil)
	host := runner.New(cfg, nil, &stores.Registry, nil)
	t.Cleanup(func() {
		host.Close()
		stores.Close()
	})
	r := New(cfg, store, host, nil, nil, nil, nil, Helpers{})
	lease, err := store.Acquire(ctx, found.Binding(), "process-1", room.LeaseTTL)
	remoteFine(t, "acquiring room lease", err)
	return &remoteHouse{runtime: r, worker: &worker{runtime: r, binding: found.Binding(), lease: lease}, found: found, member: bob,
		identity: identity}
}

// started starts the next attempt for bob's reply under the worker's lease.
func (h *remoteHouse) started(t *testing.T) *attempt {
	t.Helper()
	ctx := t.Context()
	task, err := h.runtime.store.Task(ctx, h.identity)
	remoteFine(t, "reading bob task", err)
	try, err := h.runtime.store.Start(ctx, h.identity, h.worker.lease, task.Cancels)
	remoteFine(t, "starting bob task", err)
	task.Status, task.Generation = room.Running, try.Generation
	return &attempt{runtime: h.runtime, found: h.found, member: h.member, settings: h.runtime.config, task: task, try: try,
		origin: room.Origin(h.identity, try.Generation), changed: make(chan struct{}, 1), over: make(chan struct{}),
		done: make(chan struct{}), remote: true}
}

// noted saves a remote run receipt for generation.
func (h *remoteHouse) noted(t *testing.T, generation int64, run string) {
	t.Helper()
	_, err := h.runtime.store.SaveReceipt(t.Context(), room.Receipt{Room: h.found.ID, Task: h.identity.Task, Generation: generation,
		Member: h.member.ID, Authority: h.found.Authority, Epoch: h.found.Epoch, Installation: "install:far", Profile: "bob", Run: run})
	remoteFine(t, "saving bob receipt", err)
}

// Task state assertion helper for bob's task status and deferral reason.
func (h *remoteHouse) stands(t *testing.T, what, status, why string) room.Task {
	t.Helper()
	task, err := h.runtime.store.Task(t.Context(), h.identity)
	remoteFine(t, "reading bob task "+what, err)
	remoteSame(t, "bob task status "+what, task.Status, status)
	reason := ""
	if task.Result != nil {
		reason = task.Result.Reason
	}
	remoteSame(t, "bob task reason "+what, reason, why)
	return task
}

// linked returns bob's stored link.
func (h *remoteHouse) linked(t *testing.T) room.Link {
	t.Helper()
	kept, ok, err := h.runtime.store.Link(t.Context(), h.found.ID, h.member.ID)
	remoteFine(t, "reading bob link", err)
	if !ok {
		t.Fatal("reading bob link: missing link")
	}
	return kept
}

// closedAddress starts and immediately closes a test HTTP server, returning its unreachable URL.
func closedAddress(t *testing.T) string {
	t.Helper()
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	return gone.URL
}

// TestUnseatedMemberPutsTheReplyOff verifies that permanent re-authorization failures defer with member_unseated, while unreachable peers requeue.
func TestUnseatedMemberPutsTheReplyOff(t *testing.T) {
	t.Run("re-seating refused", func(t *testing.T) {
		h := remoteSeated(t, closedAddress(t), room.LinkReauthorize)
		h.worker.remote(t.Context(), h.started(t))
		h.stands(t, "after re-seating failed", room.Deferred, unseatedWhy)
		kept := h.linked(t)
		remoteSame(t, "bob link status", kept.Status, room.LinkReauthorize)
		if !strings.Contains(kept.Error, "No configured peer can reach this member") {
			t.Errorf("bob link error: expected re-seating error, got %q", kept.Error)
		}
	})
	t.Run("peer unreachable", func(t *testing.T) {
		h := remoteSeated(t, closedAddress(t), room.LinkReady)
		away := &unseated{failures: []error{&peers.Failure{Name: "The peer far", Err: errors.New("connection refused")}}}
		h.worker.unsent(t.Context(), h.started(t), away)
		h.stands(t, "after peer unreachable", room.Queued, "")
	})
}

// TestFollowedRunOutOfReachPutsTheReplyOff verifies that traced remote runs defer with member_unseated on re-auth refusal and member_unreachable past grace.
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
		h.stands(t, "after seat rejected", room.Deferred, unseatedWhy)
	})
	t.Run("peer unreachable", func(t *testing.T) {
		h := remoteSeated(t, closedAddress(t), room.LinkReady)
		h.runtime.grace = 0
		a := h.started(t)
		h.noted(t, a.try.Generation, "run-1")
		kept := h.linked(t)
		h.worker.trace(t.Context(), a, link.Seat{URL: kept.URL, Grant: kept.Grant}, "run-1")
		h.stands(t, "after status polling failed", room.Deferred, unreachableWhy)
		remoteSame(t, "bob link status", h.linked(t).Status, room.LinkUnavailable)
	})
}

// TestUnfollowedReplyOutOfReachIsPutOff verifies that unfollowed running remote tasks block during grace and defer with member_unreachable afterward.
func TestUnfollowedReplyOutOfReachIsPutOff(t *testing.T) {
	h := remoteSeated(t, closedAddress(t), room.LinkReady)
	ctx := t.Context()
	a := h.started(t)
	h.noted(t, a.try.Generation, "run-1")
	task := h.stands(t, "after start", room.Running, "")
	h.runtime.grace = time.Hour
	if h.worker.strayRemote(ctx, h.found, h.member, task) {
		t.Error("strayRemote within grace: expected false, got true")
	}
	if !h.worker.blocked {
		t.Error("strayRemote within grace: expected blocked=true")
	}
	h.stands(t, "within grace", room.Running, "")
	remoteSame(t, "bob link status", h.linked(t).Status, room.LinkUnavailable)
	h.runtime.grace = 0
	h.worker.blocked = false
	if !h.worker.strayRemote(ctx, h.found, h.member, task) {
		t.Error("strayRemote past grace: expected true, got false")
	}
	h.stands(t, "past grace", room.Deferred, unreachableWhy)
}

// TestRetriedReplyTakesUpTheEarlierRun verifies that retrying a deferred remote reply adopts the completed earlier run instead of dispatching again.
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
	remoteFine(t, "deferring first attempt", err)
	_, err = h.runtime.store.RequeueDeferred(ctx, h.identity, h.found.Binding(), first.try.Generation, first.try.Cancels)
	remoteFine(t, "requeuing bob reply", err)
	second := h.started(t)
	remoteSame(t, "retried generation", second.try.Generation, 2)
	h.worker.remote(ctx, second)
	task := h.stands(t, "after retry", room.Settled, "")
	if task.Result == nil || task.Result.Text != "Done at last." {
		t.Errorf("retried reply text: expected earlier run output, got %+v", task.Result)
	}
	receipt, ok, err := h.runtime.store.Receipt(ctx, h.found.ID, h.identity.Task, 2)
	remoteFine(t, "reading retried attempt receipt", err)
	if !ok || receipt.Run != "run-1" {
		t.Errorf("retried receipt run: expected run-1, got %+v", receipt)
	}
	mu.Lock()
	defer mu.Unlock()
	remoteSame(t, "requests sent to remote host", strings.Join(asked, ", "), "GET /v1/room-members/runs/run-1")
}

// stopping transitions bob's running attempt to Stopping under stop-1.
func (h *remoteHouse) stopping(t *testing.T, a *attempt) room.Task {
	t.Helper()
	task, err := h.runtime.store.BeginStop(t.Context(), h.identity, "stop-1", a.try.Cancels)
	remoteFine(t, "starting stop for bob", err)
	return task
}

// TestUnconfirmedStopIsPutOff verifies that unconfirmed remote stops block during grace, defer past grace without cancelling, and interrupt the run when discarded.
func TestUnconfirmedStopIsPutOff(t *testing.T) {
	t.Run("peer unreachable", func(t *testing.T) {
		h := remoteSeated(t, closedAddress(t), room.LinkReady)
		ctx := t.Context()
		a := h.started(t)
		h.noted(t, a.try.Generation, "run-1")
		task := h.stopping(t, a)
		h.runtime.grace = time.Hour
		if h.worker.stopRemote(ctx, h.found, h.member, task) {
			t.Error("stopRemote within grace: expected false, got true")
		}
		if !h.worker.blocked {
			t.Error("stopRemote within grace: expected blocked=true")
		}
		h.stands(t, "within grace", room.Stopping, "")
		h.runtime.grace = 0
		h.worker.blocked = false
		if !h.worker.stopRemote(ctx, h.found, h.member, task) {
			t.Error("stopRemote past grace: expected true, got false")
		}
		put := h.stands(t, "past grace", room.Deferred, unreachableWhy)
		remoteSame(t, "deferred task cancel ID", put.Cancel, "stop-1")
		remoteSame(t, "bob link status", h.linked(t).Status, room.LinkUnavailable)
	})
	t.Run("remote run fails to stop", func(t *testing.T) {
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
			t.Error("stopRemote within grace: expected false, got true")
		}
		h.stands(t, "within grace", room.Stopping, "")
		h.runtime.grace = 0
		h.worker.blocked = false
		if !h.worker.stopRemote(ctx, h.found, h.member, task) {
			t.Error("stopRemote past grace: expected true, got false")
		}
		h.stands(t, "past grace", room.Deferred, unconfirmedWhy)
		for range 2 {
			select {
			case <-stops:
			default:
				t.Error("stop requests: expected stop sent on each poll")
			}
		}
		discarded, err := h.runtime.Discard(ctx, h.found.Binding(), h.identity.Task, 0, 0)
		remoteFine(t, "discarding deferred reply", err)
		remoteSame(t, "discarded task status", discarded.Status, room.Cancelled)
		select {
		case <-stops:
		case <-time.After(10 * time.Second):
			t.Error("discarding deferred reply: expected remote stop request")
		}
	})
}

// remoteRevokes starts a mock revocation server returning specific statuses by grant name and tracks call counts per grant.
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

// TestOwedRevokesAreSent verifies owed and held grant revocation scheduling, backoff counting, and cleanup.
func TestOwedRevokesAreSent(t *testing.T) {
	far, sent := remoteRevokes(t)
	h := remoteSeated(t, far.URL, room.LinkReady)
	ctx := t.Context()
	later := time.Now().Add(time.Hour)
	for _, grant := range []string{"fine", "gone", "down", "policy"} {
		remoteFine(t, "queuing owed revocation for "+grant, h.runtime.store.OweRevoke(ctx, "old-room", "bob", far.URL, grant, later))
	}
	h.runtime.revokeOwed(ctx)
	for _, grant := range []string{"fine", "gone", "down", "policy"} {
		remoteSame(t, "initial send count for "+grant, sent(grant), 1)
	}
	owes, err := h.runtime.store.OwesRevokes(ctx)
	remoteFine(t, "checking owed revocations", err)
	if !owes {
		t.Error("owed revocations after failures: expected true")
	}
	due, err := h.runtime.store.DueRevokes(ctx, 8)
	remoteFine(t, "reading due revocations", err)
	remoteSame(t, "immediately due revocations after backoff", len(due), 0)
	h.runtime.revokeOwed(ctx)
	for _, grant := range []string{"fine", "gone", "down", "policy"} {
		remoteSame(t, "send count before backoff expires for "+grant, sent(grant), 1)
	}
	// Advance retry deadlines so both failed revocations become due with attempts=2.
	for _, grant := range []string{"down", "policy"} {
		remoteFine(t, "making "+grant+" due again", h.runtime.store.SettleRevoke(ctx, "old-room", "bob", room.GrantDigest(grant),
			time.Now().Add(-time.Second)))
	}
	due, err = h.runtime.store.DueRevokes(ctx, 8)
	remoteFine(t, "reading due revocations again", err)
	counted := map[string]int{}
	for _, owed := range due {
		counted[owed.Grant] = owed.Attempts
	}
	remoteSame(t, "due revocations count", len(counted), 2)
	remoteSame(t, "attempts for down", counted["down"], 2)
	remoteSame(t, "attempts for policy", counted["policy"], 2)
	// Unused grants for a live room stay held, while unused grants for a gone room become owed immediately.
	remoteFine(t, "forgoing grant in live room", h.runtime.Forgo(ctx, h.found.ID, "bob", far.URL, "held-grant"))
	remoteFine(t, "forgoing grant in missing room", h.runtime.Forgo(ctx, "gone-room", "bob", far.URL, "owed-grant"))
	held, err := h.runtime.store.HeldRevokes(ctx, h.found.ID)
	remoteFine(t, "reading held revocations", err)
	if len(held) != 1 || held[0].Grant != "held-grant" {
		t.Errorf("held revocations for live room: expected held-grant, got %+v", held)
	}
	h.runtime.revokeOwed(ctx)
	remoteSame(t, "send count for missing-room grant", sent("owed-grant"), 1)
	remoteSame(t, "send count for held live-room grant", sent("held-grant"), 0)
	remoteSame(t, "send count for down after retry", sent("down"), 2)
	remoteSame(t, "send count for policy after retry", sent("policy"), 2)
	remoteSame(t, "send count for fine", sent("fine"), 1)
	remoteSame(t, "send count for gone", sent("gone"), 1)
}

// TestForgoRevokesAtOnceWhenNoneCanBeOwed verifies that Forgo falls back to immediate synchronous revocation when the owed queue is full.
func TestForgoRevokesAtOnceWhenNoneCanBeOwed(t *testing.T) {
	far, sent := remoteRevokes(t)
	h := remoteSeated(t, far.URL, room.LinkReady)
	ctx := t.Context()
	later := time.Now().Add(time.Hour)
	for _, grant := range []string{"owed-0", "owed-1", "owed-2", "owed-3"} {
		remoteFine(t, "queuing owed revocation for "+grant, h.runtime.store.OweRevoke(ctx, "gone-room", "bob", far.URL, grant, later))
	}
	for _, grant := range []string{"fine", "gone"} {
		remoteFine(t, "forgoing "+grant+" with full queue", h.runtime.Forgo(ctx, "gone-room", "bob", far.URL, grant))
		remoteSame(t, "send count for "+grant, sent(grant), 1)
	}
	for _, grant := range []string{"policy", "down"} {
		err := h.runtime.Forgo(ctx, "gone-room", "bob", far.URL, grant)
		if err == nil || !strings.Contains(err.Error(), "immediate revocation failed") {
			t.Errorf("forgoing %s with full queue: expected immediate revocation error, got %v", grant, err)
		}
		remoteSame(t, "send count for "+grant, sent(grant), 1)
	}
	due, err := h.runtime.store.DueRevokes(ctx, 8)
	remoteFine(t, "reading due revocations", err)
	remoteSame(t, "owed revocations count", len(due), 4)
	for _, owed := range due {
		if !strings.HasPrefix(owed.Grant, "owed-") {
			t.Errorf("owed revocations: expected only initial owed-* grants, got %v", owed)
		}
	}
}

// TestOwedRevokeWaits verifies exponential backoff durations for failed grant revocations.
func TestOwedRevokeWaits(t *testing.T) {
	for _, wait := range []struct {
		attempts int
		want     time.Duration
	}{{0, 5 * time.Second}, {1, 10 * time.Second}, {2, 20 * time.Second}, {9, 2560 * time.Second}, {10, time.Hour}, {20, time.Hour},
		{21, time.Hour}, {1 << 20, time.Hour}, {-1, 5 * time.Second}} {
		remoteSame(t, "backoff after "+strconv.Itoa(wait.attempts)+" failures", revokeDelay(wait.attempts),
			wait.want)
	}
}

// TestTheLookAtTheRoomsSendsTheOwedRevokes verifies that the running runtime loop drains owed revocations on startup and when woken via Revoking.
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
	remoteFine(t, "disbanding bob room", err)
	if _, kept, err := h.runtime.store.Link(ctx, h.found.ID, h.member.ID); err != nil || kept {
		t.Fatalf("bob link after disband: expected deleted, got kept=%v, err=%v", kept, err)
	}
	owes, err := h.runtime.store.OwesRevokes(ctx)
	remoteFine(t, "checking owed revocations after disband", err)
	if !owes {
		t.Fatal("owed revocations after disband: expected true")
	}
	// Keep idle long so only the initial pass and Revoking trigger revocations.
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
			remoteSame(t, "revoked grant on "+what, got, want)
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: timed out waiting for revocation of %s", what, want)
		}
	}
	received("initial pass", grant)
	later := time.Now().Add(time.Hour)
	remoteFine(t, "queuing late revocation", h.runtime.store.OweRevoke(ctx, h.found.ID, h.member.ID, far.URL, "late-grant",
		later))
	h.runtime.Revoking()
	// Revoking triggers after the initial pass settles the first grant.
	received("Revoking wake", "late-grant")
	// Close waits for the active pass to finish settling.
	remoteFine(t, "closing runtime", h.runtime.Close())
	<-done
	owes, err = h.runtime.store.OwesRevokes(ctx)
	remoteFine(t, "checking remaining owed revocations", err)
	if owes {
		t.Error("owed revocations after completion: expected 0")
	}
	select {
	case got := <-sent:
		t.Errorf("revocation requests: expected each grant once, got duplicate %q", got)
	default:
	}
}
