package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/server"
)

// testMessages is the count of max-length messages used to exceed the log read byte budget.
const testMessages = 40

// testVerbs creates a Verbs instance backed by a temporary store.
func testVerbs(t *testing.T) *Verbs {
	t.Helper()
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	store := room.New(cfg, nil)
	t.Cleanup(func() { store.Close() })
	return &Verbs{config: cfg, store: store}
}

// testFine fails the test if err is non-nil.
func testFine(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s failed: %v", what, err)
	}
}

// testSeats returns the initial members (maple, Helen) and the replacement reviewer (Rita).
func testSeats() (room.Member, room.Member, room.Member) {
	return room.Member{ID: "default", Profile: "default", Handle: "maple"},
		room.Member{ID: "helper", Profile: "helper", Handle: "helpy", Name: "Helen"},
		room.Member{ID: "reviewer", Profile: "reviewer", Handle: "reviewer", Name: "Rita"}
}

// testCutRead runs /rooms log with a count exceeding the byte budget and verifies that historical member names use the roster active at the truncation point.
func testCutRead(t *testing.T, v *Verbs, id string) {
	t.Helper()
	said, ok, err := v.Run(t.Context(), From{}, "log "+id+" 100")
	testFine(t, "reading the room log", err)
	if !ok {
		t.Fatalf("reading room log: expected ok=true, got %q", said)
	}
	if !strings.Contains(said, "Events after #") || !strings.Contains(said, "did not fit in one response") {
		t.Fatalf("reading room log: expected truncated output, got %d bytes without notice", len(said))
	}
	if !strings.Contains(said, "  Created room Release with members maple and Helen.\n") {
		t.Errorf("reading room log: expected creation with maple and Helen, got %q", firstLines(said))
	}
	if strings.Contains(said, "with members maple and helper") || strings.Contains(said, "Rita") {
		t.Errorf("reading room log: expected historical names before roster edit, got %q", firstLines(said))
	}
}

// firstLines returns the first two lines of a log response.
func firstLines(said string) string {
	lines := strings.SplitN(said, "\n", 3)
	return strings.Join(lines[:min(len(lines), 2)], "\n")
}

// TestLoggedCutHostedRoom verifies that truncated log reads for hosted rooms resolve member names using the roster active at the truncation point.
func TestLoggedCutHostedRoom(t *testing.T) {
	v := testVerbs(t)
	ctx := t.Context()
	maple, helper, reviewer := testSeats()
	// Create the room owned by the current OS user so /rooms can read it.
	subject, rule, err := v.actor()
	testFine(t, "resolving local owner", err)
	made, _, err := v.store.Create(ctx, room.Spec{ID: "team", Name: "Release", Members: []room.Member{maple, helper},
		Owner: &room.OwnerClaim{Epoch: 1, Actor: subject, Rule: rule}})
	testFine(t, "making the room", err)
	text := strings.Repeat("a", policy.MaxTextBytes)
	for i := range testMessages {
		draft, err := policy.Say(made, fmt.Sprintf("m%d", i), room.Actor{Name: "Nick"}, "", text, nil)
		testFine(t, "drafting a message", err)
		_, _, err = v.store.Append(ctx, draft)
		testFine(t, "posting a message", err)
	}
	found, err := v.store.Room(ctx, "team", false)
	testFine(t, "reading the room before the roster edit", err)
	_, _, err = v.store.ReplaceMembers(ctx, found.Binding(), "roster", []room.Member{maple, reviewer}, found.Revision, found.Latest, true)
	testFine(t, "editing the roster", err)
	testCutRead(t, v, "team")
}

// TestLoggedCutRoomCopy verifies that truncated log reads for room replicas resolve member names using the roster active at the truncation point.
func TestLoggedCutRoomCopy(t *testing.T) {
	v := testVerbs(t)
	maple, helper, reviewer := testSeats()
	text := strings.Repeat("a", policy.MaxTextBytes)
	payloads := []room.Payload{room.Creation{Name: "Release", Members: []string{maple.ID, helper.ID}}}
	for range testMessages {
		payloads = append(payloads, room.Message{Thread: policy.Thread, Text: text})
	}
	payloads = append(payloads, room.Membership{Previous: []room.Member{maple, helper}, Members: []room.Member{maple, reviewer},
		Revision: 1})
	events := make([]room.Event, len(payloads))
	for i, payload := range payloads {
		actor := room.Actor{Kind: room.ActorSystem, ID: "room-control"}
		if _, said := payload.(room.Message); said {
			actor = room.Actor{Kind: room.ActorUser, ID: "local", Name: "Nick"}
		}
		events[i] = room.Event{Room: "copy", Seq: int64(i + 1), ID: fmt.Sprintf("e%d", i+1), Actor: actor, Epoch: 1, Payload: payload,
			At: testAt}
	}
	_, err := v.store.Ingest(t.Context(), room.Pushed{Room: "copy", Name: "Release", Members: []room.Member{maple, reviewer},
		Authority: "install:home", Epoch: 1, Latest: int64(len(events)), Events: events, Home: "home", Label: "Home", Profile: "default"})
	testFine(t, "ingesting room replica", err)
	testCutRead(t, v, "copy")
}

// grantCapture hands the request context that server ticket authentication produced to whatever check the test set for the request.
type grantCapture struct {
	mu  sync.Mutex
	run func(ctx context.Context)
}

func (*grantCapture) Mount(*connect.Server) {}

func (g *grantCapture) Routes(mux *http.ServeMux, keyed func(http.Handler) http.Handler) {
	for _, prefix := range []string{"", "/p/{profile}"} {
		mux.Handle("GET "+prefix+"/v1/probe", keyed(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			g.mu.Lock()
			run := g.run
			g.mu.Unlock()
			run(r.Context())
			w.WriteHeader(http.StatusNoContent)
		})))
	}
}

// scoping hosts one test server over cfg and returns a function that runs check inside a real ticket-authenticated request context
// bound solely to the profile it is given.
func scoping(t *testing.T, cfg *config.Config) func(profile string, check func(ctx context.Context)) {
	t.Helper()
	testFine(t, "loading settings", cfg.Load())
	capture := &grantCapture{}
	srv := server.New(cfg)
	srv.Register(capture)
	hosted, err := srv.Host(t.Context())
	testFine(t, "hosting test server", err)
	t.Cleanup(hosted.Close)
	return func(profile string, check func(ctx context.Context)) {
		t.Helper()
		testFine(t, "creating profile "+profile, os.MkdirAll(cfg.ProfileDir(profile), 0o700))
		ran := false
		capture.mu.Lock()
		capture.run = func(ctx context.Context) {
			ran = true
			check(ctx)
		}
		capture.mu.Unlock()
		var issued server.TicketAnswer
		testFine(t, "minting profile-scoped ticket", server.Query(t.Context(), cfg.Dir(), server.VerbTicket, server.TicketAsk{
			Profile:  profile,
			Instance: srv.Instance(),
			Purpose:  server.PurposeNativeHTTP,
			Scope:    server.ScopeProfile,
		}, &issued))
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+hosted.Address()+"/p/"+profile+"/v1/probe", nil)
		testFine(t, "building probe request", err)
		req.Header.Set(server.TicketHeader, issued.Ticket)
		req.Header.Set(server.ProfileHeader, profile)
		// A ticket authenticates its connection, so each scope dials a connection of its own.
		dialing := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		resp, err := dialing.Do(req)
		testFine(t, "calling probe route", err)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent || !ran {
			t.Fatalf("scoped probe status = %d (ran=%t), want 204", resp.StatusCode, ran)
		}
	}
}

// TestReplicaPickHonorsProfileReach verifies that /rooms commands resolving a replica by ID refuse connections scoped to another profile.
func TestReplicaPickHonorsProfileReach(t *testing.T) {
	v := ownerVerbs(t)
	ownerCopy(t, v, "copy", "Shared copy")

	scoped := scoping(t, v.config)
	scoped("helper", func(ctx context.Context) {
		if server.Reaches(ctx, "default") || !server.Reaches(ctx, "helper") {
			t.Fatalf("expected grant scoped to helper only")
		}
		from := From{Profile: "helper"}
		for _, command := range []string{
			"show copy",
			"log copy",
			"replica copy",
			"send copy Hello.",
			"approve copy",
			"deny copy",
			"stop copy",
			"continue copy",
			"retry copy",
			"discard copy maple",
			"rename copy Stolen",
			"disband copy",
		} {
			said, _, err := v.Run(ctx, from, command)
			if !errors.Is(err, room.ErrOwner) {
				t.Errorf("/rooms %s from helper ticket: got (%q, %v), want room.ErrOwner", command, said, err)
			}
		}
	})

	scoped("default", func(ctx context.Context) {
		said, ok, err := v.Run(ctx, From{Profile: "default"}, "show copy")
		testFine(t, "/rooms show copy from default ticket", err)
		if !ok || !strings.Contains(said, "Shared copy") {
			t.Errorf("/rooms show copy from default ticket: got %q", said)
		}
	})
}

// TestApproveAndDenyReplicaRoom verifies that /rooms approve and /rooms deny read replica pending asks from State and queue outbox answers.
func TestApproveAndDenyReplicaRoom(t *testing.T) {
	v := ownerVerbs(t)
	ctx := t.Context()
	maple, helper, _ := testSeats()

	status, err := json.Marshal(Told{
		Standing: room.Standing{Asks: 2},
		Asks: []room.Ask{
			{Room: "copy", Member: maple.ID, Task: "dtask:1", Generation: 2, Request: "req-1", Command: "git push",
				Choices: []string{approvals.Once, approvals.Deny}},
			{Room: "copy", Member: helper.ID, Task: "dtask:2", Generation: 1, Request: "req-2", Title: "deploy tag",
				Choices: []string{approvals.Once, approvals.Deny}},
		},
	})
	testFine(t, "marshaling host status", err)
	_, err = v.store.Ingest(ctx, room.Pushed{
		Room: "copy", Name: "Release", Members: []room.Member{maple, helper}, Authority: "install:home", Epoch: 1, Latest: 1,
		Events: []room.Event{{Room: "copy", Seq: 1, ID: "system:room-created", Actor: room.Actor{Kind: room.ActorSystem, ID: "room-control"},
			Epoch: 1, Payload: room.Creation{Name: "Release", Members: []string{maple.ID, helper.ID}}, At: testAt}},
		Home: "home", Label: "Home", Profile: "default", Status: string(status),
	})
	testFine(t, "ingesting replica with pending asks", err)

	// Without specifying a member, multiple open replica approvals require disambiguation.
	said, ok, err := v.Run(ctx, ownerFrom, "approve copy")
	testFine(t, "running ambiguous /rooms approve", err)
	if ok || !strings.Contains(said, "Multiple approvals pending in Release (@maple and @helpy)") {
		t.Fatalf("ambiguous /rooms approve = (ok=%t, %q), want disambiguation prompt", ok, said)
	}

	// Deny helper explicitly.
	said, ok, err = v.Run(ctx, ownerFrom, "deny copy @helpy")
	testFine(t, "denying helper approval on replica", err)
	if !ok || said != "Queued a denial for Helen not to run deploy tag. Host Home applies it at the next sync." {
		t.Fatalf("/rooms deny copy @helpy = (ok=%t, %q)", ok, said)
	}

	// Only maple's approval remains unanswered in the replica outbox, so bare approve resolves maple automatically.
	said, ok, err = v.Run(ctx, ownerFrom, "approve copy")
	testFine(t, "approving remaining replica ask", err)
	if !ok || said != "Queued a one-time approval for maple to run git push. Host Home applies it at the next sync." {
		t.Fatalf("/rooms approve copy = (ok=%t, %q)", ok, said)
	}

	// Repeating approve before sync does not enqueue a duplicate outbox operation.
	said, ok, err = v.Run(ctx, ownerFrom, "approve copy")
	testFine(t, "re-running approve while queued", err)
	if !ok || !strings.Contains(said, "already has an answer queued for host Home") {
		t.Fatalf("second /rooms approve copy = (ok=%t, %q)", ok, said)
	}

	ops, err := v.store.Outbox(ctx, "copy")
	testFine(t, "reading replica outbox", err)
	if len(ops) != 2 {
		t.Fatalf("replica outbox len = %d, want 2", len(ops))
	}
	var first, second queuedChange
	testFine(t, "unmarshaling first op", json.Unmarshal(ops[0].Params, &first))
	testFine(t, "unmarshaling second op", json.Unmarshal(ops[1].Params, &second))
	if ops[0].Op != room.OpApprove || first.Member != helper.ID || first.Request != "req-2" || first.Choice != approvals.Deny {
		t.Errorf("first outbox op = %s %+v, want deny for helper req-2", ops[0].Op, first)
	}
	if ops[1].Op != room.OpApprove || second.Member != maple.ID || second.Request != "req-1" || second.Choice != approvals.Once {
		t.Errorf("second outbox op = %s %+v, want once for maple req-1", ops[1].Op, second)
	}
}

// TestScheduledPostsKeepOnlyAuthorIDCharacters verifies that a scheduled job posts under an author ID that keeps the characters an author
// ID allows and writes a dash for each other character, and that a job with no name posts as job.
func TestScheduledPostsKeepOnlyAuthorIDCharacters(t *testing.T) {
	v := ownerVerbs(t)
	ownerMade(t, v, "team", "Release")
	for job, want := range map[string]string{"nightly report!": "nightly-report-", "a/b:c.d_e": "a-b:c.d_e", "café": "caf-", "": "job"} {
		event, _, err := v.Post(t.Context(), "default", "team", job, "", "key "+job, "Done.", false)
		testFine(t, "posting for job "+job, err)
		if event.Actor.ID != policy.PostPrefix+want {
			t.Errorf("a post for job %q has the author ID %q, want %q", job, event.Actor.ID, policy.PostPrefix+want)
		}
	}
}
