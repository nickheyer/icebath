package server

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	roomsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/link"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/turns"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// ownerFrom is the default caller used in ownership tests.
var ownerFrom = From{Profile: "default"}

// ownerVerb pairs a descriptive label with a verb call for bulk ownership checks.
type ownerVerb struct {
	name string
	run  func(id string) error
}

// ownerVerbs constructs a Verbs instance backed by a temporary store and unstarted runtime.
func ownerVerbs(t *testing.T) *Verbs {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	roomsconfig.Register(cfg)
	host := runner.New(cfg, nil, &sessions.Registry{}, nil)
	testFine(t, "loading test settings", cfg.Load())
	for _, name := range []string{"default", "helper", "reviewer"} {
		testFine(t, "creating profile "+name, os.MkdirAll(cfg.ProfileDir(name), 0o700))
	}
	store := room.New(cfg, nil)
	t.Cleanup(func() { store.Close() })
	v := &Verbs{config: cfg, store: store, runtime: turns.New(cfg, store, host, nil, nil, nil, nil, turns.Helpers{})}
	v.pump = &Pump{verbs: v, wake: make(chan struct{}, 1)}
	return v
}

// ownerSubject resolves the local OS user owner subject and rule.
func ownerSubject(t *testing.T, v *Verbs) (string, room.OwnerRule) {
	t.Helper()
	subject, rule, err := v.actor()
	testFine(t, "resolving local owner", err)
	host, err := authority.HostOwner()
	testFine(t, "resolving current host user", err)
	if subject != host {
		t.Fatalf("caller actor: expected %q, got %q", host, subject)
	}
	return subject, rule
}

// ownerMade creates a room through Verbs with default and helper members.
func ownerMade(t *testing.T, v *Verbs, id, name string) room.Room {
	t.Helper()
	made, fresh, err := v.Create(t.Context(), ownerFrom, room.Spec{ID: id, Name: name, Members: []room.Member{{Profile: "default"},
		{Profile: "helper"}}})
	testFine(t, "creating room "+id, err)
	if !fresh {
		t.Fatalf("creating room %s: expected fresh=true, got existing room", id)
	}
	return made
}

// ownerless creates an unowned room directly in the store.
func ownerless(t *testing.T, v *Verbs, id, name string) room.Room {
	t.Helper()
	seated, err := policy.Seat([]room.Member{{Profile: "default"}, {Profile: "helper"}}, nil)
	testFine(t, "seating members for room "+id, err)
	made, fresh, err := v.store.Create(t.Context(), room.Spec{ID: id, Name: name, Members: seated})
	testFine(t, "creating unowned room "+id, err)
	if !fresh {
		t.Fatalf("creating unowned room %s: expected fresh=true, got existing room", id)
	}
	return made
}

// ownerRewrite executes a SQL update directly against rooms.db and asserts exactly one row changed.
func ownerRewrite(t *testing.T, v *Verbs, statement string, args ...any) {
	t.Helper()
	uri, err := sqlitex.URI(filepath.Join(v.store.Folder(), "rooms.db"), url.Values{"_pragma": {"busy_timeout(10000)"}}.Encode())
	testFine(t, "building rooms.db URI", err)
	db, err := sql.Open("sqlite", uri)
	testFine(t, "opening rooms.db", err)
	defer db.Close()
	result, err := db.ExecContext(t.Context(), statement, args...)
	testFine(t, "updating rooms.db", err)
	changed, err := result.RowsAffected()
	testFine(t, "reading affected rows", err)
	if changed != 1 {
		t.Fatalf("executing %q: expected 1 affected row, got %d", statement, changed)
	}
}

// ownerElse reassigns the room to a different owner in rooms.db.
func ownerElse(t *testing.T, v *Verbs, id string) string {
	t.Helper()
	subject, rule := ownerSubject(t, v)
	other := subject + ":someone-else"
	if rule(other, subject) {
		t.Fatalf("owner rule: expected %q to differ from %q", other, subject)
	}
	ownerRewrite(t, v, `UPDATE owners SET owner = ? WHERE room_id = ?`, other, id)
	return other
}

// ownerShown extracts room IDs from a list of states in order.
func ownerShown(states []State) []string {
	ids := make([]string, len(states))
	for i, state := range states {
		ids[i] = state.Room.ID
	}
	return ids
}

// ownerCopy ingests a replica shared by install:home.
func ownerCopy(t *testing.T, v *Verbs, id, name string) {
	t.Helper()
	maple, helper, _ := testSeats()
	_, err := v.store.Ingest(t.Context(), room.Pushed{Room: id, Name: name, Members: []room.Member{maple, helper}, Authority: "install:home",
		Epoch: 1, Latest: 1, Events: []room.Event{{Room: id, Seq: 1, ID: "system:room-created", Actor: room.Actor{Kind: room.ActorSystem,
			ID: "room-control"}, Epoch: 1, Payload: room.Creation{Name: name, Members: []string{maple.ID, helper.ID}}, At: testAt}},
		Home: "home", Label: "Home", Profile: "default"})
	testFine(t, "ingesting replica "+id, err)
}

// TestARoomMadeIsItsMakers verifies that room creation claims ownership for the current user, leaves no owner on failure, and grants file access to the owner.
func TestARoomMadeIsItsMakers(t *testing.T) {
	v := ownerVerbs(t)
	ctx := t.Context()
	subject, _ := ownerSubject(t, v)
	for _, refused := range []room.Spec{
		{ID: "lonely", Name: "Lonely", Members: []room.Member{{Profile: "default"}}},
		{ID: "lonely", Name: "", Members: []room.Member{{Profile: "default"}, {Profile: "helper"}}},
		{ID: "lonely", Name: "Lonely", Members: []room.Member{{Profile: "default"}, {Profile: "nobody"}}},
	} {
		if _, _, err := v.Create(ctx, ownerFrom, refused); err == nil {
			t.Errorf("creating invalid room %+v: expected error, got nil", refused)
		}
		if _, owned, err := v.store.Owner(ctx, "lonely"); err != nil || owned {
			t.Errorf("owner after rejected Create: expected none, got owned=%t, err=%v", owned, err)
		}
	}
	ownerMade(t, v, "lonely", "Lonely")
	for _, id := range []string{"team", ""} {
		made := ownerMade(t, v, id, "Release")
		owner, ok, err := v.store.Owner(ctx, made.ID)
		testFine(t, "reading owner for room "+made.ID, err)
		if !ok || owner != subject {
			t.Errorf("owner for room %s: expected %q, got %q (ok=%t)", made.ID, subject, owner, ok)
		}
		if _, err := v.State(ctx, ownerFrom, made.ID, false); err != nil {
			t.Errorf("reading state for owned room %s: unexpected error: %v", made.ID, err)
		}
	}
	kept, err := v.Upload(ctx, ownerFrom, room.Upload{Room: "team", Name: "notes.txt", Mime: "text/plain", Data: []byte("the notes")})
	testFine(t, "uploading file as room owner", err)
	_, _, err = v.Send(ctx, ownerFrom, "team", "m1", "", "", "Read the notes.", []room.File{kept})
	testFine(t, "sending file as room owner", err)
	file, data, err := v.Download(ctx, ownerFrom, "team", kept.ID)
	testFine(t, "downloading file as room owner", err)
	if file.ID != kept.ID || string(data) != "the notes" {
		t.Errorf("downloaded file: expected %s with notes, got %s with %q", kept.ID, file.ID, data)
	}
}

// TestEveryVerbRefusesARoomTheCallerDoesNotOwn verifies that all room verbs return room.ErrOwner for unowned or foreign-owned rooms without mutating them.
func TestEveryVerbRefusesARoomTheCallerDoesNotOwn(t *testing.T) {
	v := ownerVerbs(t)
	ctx := t.Context()
	live := []ownerVerb{
		{"State", func(id string) error { _, err := v.State(ctx, ownerFrom, id, false); return err }},
		{"Log", func(id string) error { _, err := v.Log(ctx, ownerFrom, id, 0, 0, false, false); return err }},
		{"Log of the newest events", func(id string) error { _, err := v.Log(ctx, ownerFrom, id, 0, 5, true, false); return err }},
		{"Settings", func(id string) error { _, err := v.Settings(ctx, ownerFrom, id); return err }},
		{"Rename", func(id string) error { _, _, _, err := v.Rename(ctx, ownerFrom, id, "Renamed", ""); return err }},
		{"Configure", func(id string) error {
			_, _, _, err := v.Configure(ctx, ownerFrom, id, "", "A purpose.", "", nil, nil)
			return err
		}},
		{"EditMembers", func(id string) error {
			_, _, err := v.EditMembers(ctx, ownerFrom, id, "", 1, []room.Member{{Profile: "default"}, {Profile: "reviewer"}})
			return err
		}},
		{"Send", func(id string) error { _, _, err := v.Send(ctx, ownerFrom, id, "", "", "", "Hello.", nil); return err }},
		{"Upload", func(id string) error {
			_, err := v.Upload(ctx, ownerFrom, room.Upload{Room: id, Name: "notes.txt", Mime: "text/plain", Data: []byte("notes")})
			return err
		}},
		{"Download", func(id string) error { _, _, err := v.Download(ctx, ownerFrom, id, "file-1"); return err }},
		{"Uploads", func(id string) error { _, err := v.Uploads(ctx, ownerFrom, id, false); return err }},
		{"Withdraw", func(id string) error { _, _, err := v.Withdraw(ctx, ownerFrom, id, "upload-1"); return err }},
		{"Files", func(id string) error { _, _, _, err := v.Files(ctx, ownerFrom, id, 0, 0, false); return err }},
		{"Stop", func(id string) error { _, _, _, err := v.Stop(ctx, ownerFrom, id, ""); return err }},
		{"Continue", func(id string) error { _, err := v.Continue(ctx, ownerFrom, id, ""); return err }},
		{"Retry", func(id string) error { _, err := v.Retry(ctx, ownerFrom, id, "task-1", 1, 0); return err }},
		{"Discard", func(id string) error { _, err := v.Discard(ctx, ownerFrom, id, "task-1", 1, 0); return err }},
		{"Approve", func(id string) error {
			_, err := v.Approve(ctx, ownerFrom, id, "default", "task-1", 1, "request-1", "once")
			return err
		}},
		{"Disband", func(id string) error { _, _, err := v.Disband(ctx, ownerFrom, id); return err }},
		{"Peers", func(id string) error { _, _, _, err := v.Peers(ctx, ownerFrom, id); return err }},
		{"Share", func(id string) error { _, err := v.Share(ctx, ownerFrom, id, "peer"); return err }},
		{"Unshare", func(id string) error { _, err := v.Unshare(ctx, ownerFrom, id, "peer"); return err }},
		{"Work", func(id string) error { _, _, err := v.Work(ctx, ownerFrom, id); return err }},
		{"/rooms show", func(id string) error { _, _, err := v.Run(ctx, ownerFrom, "show "+id); return err }},
		{"/rooms log", func(id string) error { _, _, err := v.Run(ctx, ownerFrom, "log "+id); return err }},
		{"/rooms send", func(id string) error { _, _, err := v.Run(ctx, ownerFrom, "send "+id+" Hello."); return err }},
		{"/rooms rename", func(id string) error { _, _, err := v.Run(ctx, ownerFrom, "rename "+id+" Renamed"); return err }},
		{"/rooms disband", func(id string) error { _, _, err := v.Run(ctx, ownerFrom, "disband "+id); return err }},
	}
	disbanded := []ownerVerb{
		{"State", func(id string) error { _, err := v.State(ctx, ownerFrom, id, true); return err }},
		{"Log", func(id string) error { _, err := v.Log(ctx, ownerFrom, id, 0, 0, false, true); return err }},
		{"Log of the newest events", func(id string) error { _, err := v.Log(ctx, ownerFrom, id, 0, 5, true, true); return err }},
		{"Settings", func(id string) error { _, err := v.Settings(ctx, ownerFrom, id); return err }},
		{"Disband", func(id string) error { _, _, err := v.Disband(ctx, ownerFrom, id); return err }},
		{"Download", func(id string) error { _, _, err := v.Download(ctx, ownerFrom, id, "file-1"); return err }},
		{"Uploads", func(id string) error { _, err := v.Uploads(ctx, ownerFrom, id, true); return err }},
		{"Files", func(id string) error { _, _, _, err := v.Files(ctx, ownerFrom, id, 0, 0, true); return err }},
		{"Peers", func(id string) error { _, _, _, err := v.Peers(ctx, ownerFrom, id); return err }},
		{"Unshare", func(id string) error { _, err := v.Unshare(ctx, ownerFrom, id, "peer"); return err }},
		{"Work", func(id string) error { _, _, err := v.Work(ctx, ownerFrom, id); return err }},
		{"/rooms show", func(id string) error { _, _, err := v.Run(ctx, ownerFrom, "show "+id); return err }},
		{"/rooms log", func(id string) error { _, _, err := v.Run(ctx, ownerFrom, "log "+id); return err }},
		{"/rooms files", func(id string) error { _, _, err := v.Run(ctx, ownerFrom, "files "+id); return err }},
		{"/rooms disband", func(id string) error { _, _, err := v.Run(ctx, ownerFrom, "disband "+id); return err }},
	}
	elsewhere := ownerMade(t, v, "theirs", "Theirs")
	other := ownerElse(t, v, elsewhere.ID)
	ownerless(t, v, "nobodys", "Nobodys")
	gone := ownerMade(t, v, "theirs-gone", "Theirs gone")
	ownerElse(t, v, gone.ID)
	_, err := v.store.Disband(ctx, gone.Binding())
	testFine(t, "disbanding foreign-owned room", err)
	bare := ownerless(t, v, "nobodys-gone", "Nobodys gone")
	_, err = v.store.Disband(ctx, bare.Binding())
	testFine(t, "disbanding unowned room", err)
	for _, set := range []struct {
		id, what, owner string
		verbs           []ownerVerb
	}{
		{"theirs", "foreign-owned room", other, live},
		{"nobodys", "unowned room", "", live},
		{"theirs-gone", "disbanded foreign-owned room", other, disbanded},
		{"nobodys-gone", "disbanded unowned room", "", disbanded},
	} {
		before, err := v.store.Room(ctx, set.id, true)
		testFine(t, "reading "+set.what, err)
		for _, verb := range set.verbs {
			if err := verb.run(set.id); !errors.Is(err, room.ErrOwner) {
				t.Errorf("%s on %s: expected room.ErrOwner, got %v", verb.name, set.what, err)
			}
		}
		after, err := v.store.Room(ctx, set.id, true)
		testFine(t, "re-reading "+set.what, err)
		if after.Latest != before.Latest || after.Revision != before.Revision || after.Name != before.Name ||
			after.Live() != before.Live() {
			t.Errorf("%s modified after ErrOwner: expected %+v, got %+v", set.what, before, after)
		}
		owner, ok, err := v.store.Owner(ctx, set.id)
		testFine(t, "reading owner of "+set.what, err)
		if owner != set.owner || ok != (set.owner != "") {
			t.Errorf("owner of %s after ErrOwner: expected %q, got %q (ok=%t)", set.what, set.owner, owner,
				ok)
		}
	}
	// Distinguish foreign-owned and unowned error messages.
	_, err = v.State(ctx, ownerFrom, "theirs", false)
	if worded(err) != "Theirs belongs to another owner, so it cannot be opened or modified." {
		t.Errorf("foreign-owned refusal: got %q", worded(err))
	}
	_, err = v.State(ctx, ownerFrom, "nobodys", false)
	if worded(err) != "Nobodys has no local owner, so it cannot be opened or modified." {
		t.Errorf("unowned refusal: got %q", worded(err))
	}
}

// TestListShowsOnlyTheRoomsTheCallerOwns verifies that List and /rooms exclude unowned or foreign-owned rooms and paginate owned rooms and replicas cleanly.
func TestListShowsOnlyTheRoomsTheCallerOwns(t *testing.T) {
	v := ownerVerbs(t)
	ctx := t.Context()
	ownerMade(t, v, "alpha", "Alpha")
	ownerMade(t, v, "bravo", "Bravo")
	ownerMade(t, v, "charlie", "Charlie")
	ownerMade(t, v, "hidden", "Secret")
	ownerElse(t, v, "hidden")
	ownerless(t, v, "bare", "Bare")
	ownerCopy(t, v, "copy", "Shared copy")
	// Order rooms by updated_at descending with hidden rooms interspersed.
	for i, id := range []string{"hidden", "alpha", "bare", "bravo", "charlie"} {
		ownerRewrite(t, v, `UPDATE rooms SET updated_at = ? WHERE id = ?`, int64(5000-i*1000), id)
	}
	for _, page := range []struct {
		limit, offset int
		want          []string
		more          bool
	}{
		{0, 0, []string{"alpha", "bravo", "charlie", "copy"}, false},
		{2, 0, []string{"alpha", "bravo"}, true},
		{2, 2, []string{"charlie", "copy"}, false},
		{1, 1, []string{"bravo"}, true},
		{3, 0, []string{"alpha", "bravo", "charlie"}, true},
		{1, 3, []string{"copy"}, false},
		{2, 4, []string{}, false},
	} {
		states, more, err := v.List(ctx, ownerFrom, false, page.limit, page.offset)
		testFine(t, "listing rooms", err)
		if got := ownerShown(states); !slices.Equal(got, page.want) || more != page.more {
			t.Errorf("List(%d, %d): expected %v (more=%t), got %v (more=%t)", page.limit, page.offset, page.want, page.more,
				got, more)
		}
	}
	if _, _, err := v.List(ctx, ownerFrom, false, 1, -1); !errors.Is(err, room.ErrInvalid) {
		t.Errorf("List with negative offset: expected room.ErrInvalid, got %v", err)
	}
	// Disbanded rooms owned by other users remain excluded from disbanded listings.
	gone, err := v.store.Room(ctx, "hidden", false)
	testFine(t, "reading foreign-owned room", err)
	_, err = v.store.Disband(ctx, gone.Binding())
	testFine(t, "disbanding foreign-owned room", err)
	states, more, err := v.List(ctx, ownerFrom, true, 0, 0)
	testFine(t, "listing rooms including disbanded", err)
	if got := ownerShown(states); !slices.Equal(got, []string{"alpha", "bravo", "charlie", "copy"}) || more {
		t.Errorf("List(disbanded=true): expected owned rooms and replica, got %v (more=%t)", got, more)
	}
	said, ok, err := v.Run(ctx, ownerFrom, "list")
	testFine(t, "running /rooms list", err)
	if !ok || !strings.Contains(said, "Alpha") || !strings.Contains(said, "Shared copy") || strings.Contains(said, "Secret") ||
		strings.Contains(said, "Bare") {
		t.Errorf("/rooms list: expected owned rooms and replica only, got %q", said)
	}
	if _, _, err := v.Run(ctx, ownerFrom, "show Bravo"); err != nil {
		t.Errorf("/rooms show for owned room name: unexpected error: %v", err)
	}
	for _, name := range []string{"Secret", "Bare"} {
		if _, _, err := v.Run(ctx, ownerFrom, "show "+name); !errors.Is(err, room.ErrNoRoom) {
			t.Errorf("/rooms show for unowned room %s: expected room.ErrNoRoom, got %v", name, err)
		}
	}
}

// TestTheSameRoomMadeAgainAnswersAsBefore verifies idempotent re-creation at later epochs and ErrOwner rejection for unowned or foreign rooms.
func TestTheSameRoomMadeAgainAnswersAsBefore(t *testing.T) {
	v := ownerVerbs(t)
	ctx := t.Context()
	subject, _ := ownerSubject(t, v)
	made := ownerMade(t, v, "again", "Again")
	ownerRewrite(t, v, `UPDATE rooms SET epoch = 3 WHERE id = ?`, made.ID)
	spec := room.Spec{ID: "again", Name: "Again", Members: []room.Member{{Profile: "default"}, {Profile: "helper"}}}
	again, fresh, err := v.Create(ctx, ownerFrom, spec)
	testFine(t, "re-creating room at later epoch", err)
	if fresh || again.ID != made.ID || again.Epoch != 3 || again.Latest != made.Latest {
		t.Errorf("re-created room: expected epoch 3 with fresh=false, got %+v (fresh=%t)", again, fresh)
	}
	owner, _, err := v.store.Owner(ctx, made.ID)
	testFine(t, "reading owner of re-created room", err)
	if owner != subject {
		t.Errorf("owner of re-created room: expected %q, got %q", subject, owner)
	}
	other := ownerElse(t, v, made.ID)
	if _, _, err := v.Create(ctx, ownerFrom, spec); !errors.Is(err, room.ErrOwner) {
		t.Errorf("re-creating foreign-owned room: expected room.ErrOwner, got %v", err)
	}
	ownerless(t, v, "bare", "Bare")
	if _, _, err := v.Create(ctx, ownerFrom, room.Spec{ID: "bare", Name: "Bare", Members: spec.Members}); !errors.Is(err, room.ErrOwner) {
		t.Errorf("re-creating unowned room: expected room.ErrOwner, got %v", err)
	}
	for id, want := range map[string]string{"again": other, "bare": ""} {
		owner, ok, err := v.store.Owner(ctx, id)
		testFine(t, "reading owner of "+id, err)
		if owner != want || ok != (want != "") {
			t.Errorf("owner of %s after rejection: expected %q, got %q (ok=%t)", id, want, owner, ok)
		}
	}
}

// TestPromoteMakesTheCallerTheOwner verifies that Promote takes over hosting a replica for the caller and prevents colliding Create calls beforehand.
func TestPromoteMakesTheCallerTheOwner(t *testing.T) {
	v := ownerVerbs(t)
	ctx := t.Context()
	subject, _ := ownerSubject(t, v)
	ownerCopy(t, v, "shared", "Shared")
	// Reject creating a local room under an existing replica ID without claiming ownership.
	_, _, err := v.Create(ctx, ownerFrom, room.Spec{ID: "shared", Name: "Shared", Members: []room.Member{{Profile: "default"},
		{Profile: "helper"}}})
	if !errors.Is(err, room.ErrRoomTaken) {
		t.Errorf("creating room with replica ID: expected room.ErrRoomTaken, got %v", err)
	}
	if _, owned, err := v.store.Owner(ctx, "shared"); err != nil || owned {
		t.Errorf("owner after colliding Create: expected none, got owned=%t, err=%v", owned, err)
	}
	promoted, err := v.Promote(ctx, ownerFrom, "shared", "")
	testFine(t, "promoting shared room", err)
	if promoted.Room.Epoch != 2 || promoted.Previous != "install:home" {
		t.Errorf("promoted room: expected epoch 2 after install:home, got epoch %d after %q", promoted.Room.Epoch,
			promoted.Previous)
	}
	owner, ok, err := v.store.Owner(ctx, "shared")
	testFine(t, "reading promoted room owner", err)
	if !ok || owner != subject {
		t.Errorf("promoted room owner: expected %q, got %q (ok=%t)", subject, owner, ok)
	}
	state, err := v.State(ctx, ownerFrom, "shared", false)
	testFine(t, "reading promoted room state", err)
	if !state.Here || state.Replica != nil {
		t.Errorf("promoted room state: expected local host with no replica, got here=%t, replica=%t", state.Here,
			state.Replica != nil)
	}
}

// TestDisbandWaitsForTheLookWhileSeatsAreOwed verifies that Disband requires the rooms service to run when remote seats exist, and succeeds without it when none do.
func TestDisbandWaitsForTheLookWhileSeatsAreOwed(t *testing.T) {
	v := ownerVerbs(t)
	ctx := t.Context()
	subject, rule := ownerSubject(t, v)
	revoked := make(chan string, 4)
	far := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost || r.URL.Path != "/v1/room-members/grants/revoke" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"No such route."}}`))
			return
		}
		revoked <- strings.TrimPrefix(r.Header.Get("Authorization"), link.Scheme+" ")
		_, _ = w.Write([]byte(`{"revoked":true}`))
	}))
	t.Cleanup(far.Close)
	maple, _, _ := testSeats()
	bob := room.Member{ID: "bob", Handle: "bob", Peer: &room.Peer{Installation: "install:far", Profile: "bob", URL: far.URL + "/p/bob"}}
	made, _, err := v.store.Create(ctx, room.Spec{ID: "far", Name: "Far", Members: []room.Member{maple, bob},
		Owner: &room.OwnerClaim{Epoch: 1, Actor: subject, Rule: rule}})
	testFine(t, "creating room with remote member bob", err)
	now := time.Now()
	grant, err := link.Issue([]byte("far secret"), link.Claims{ID: "grant-1", Room: made.ID, Home: made.Authority, Authority: made.Authority,
		Epoch: made.Epoch, Member: bob.ID, Installation: "install:far", Profile: "bob", Policy: strings.Repeat("a", 64),
		Issued: now.UnixMilli(), Expires: now.Add(time.Hour).UnixMilli(), Horizon: now.Add(2 * time.Hour).UnixMilli()})
	testFine(t, "issuing bob grant", err)
	testFine(t, "saving bob link", v.store.SaveLink(ctx, room.Link{Room: made.ID, Member: bob.ID, URL: far.URL, Grant: grant,
		Catalog: "{}", Status: room.LinkReady}))
	ownerMade(t, v, "near", "Near")
	if v.runtime.Looking() {
		t.Fatal("runtime Looking before Start: expected false, got true")
	}
	_, _, err = v.Disband(ctx, ownerFrom, "far")
	if !errors.Is(err, room.ErrTransition) || !strings.Contains(worded(err), "The rooms service is not running") {
		t.Fatalf("disbanding remote room while stopped: expected room.ErrTransition, got %v", err)
	}
	if found, err := v.store.Room(ctx, "far", false); err != nil || !found.Live() {
		t.Errorf("room far after rejected Disband: expected live, got %+v, err=%v", found, err)
	}
	if _, kept, err := v.store.Link(ctx, "far", bob.ID); err != nil || !kept {
		t.Errorf("bob link after rejected Disband: expected kept, got kept=%t, err=%v", kept, err)
	}
	left, _, err := v.Disband(ctx, ownerFrom, "near")
	testFine(t, "disbanding local-only room while stopped", err)
	if left.Replayed || left.Room != "near" {
		t.Errorf("disbanding local-only room: expected immediate disband, got %+v", left)
	}
	looking, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		v.runtime.Start(looking, nil)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		v.runtime.Close()
	})
	for deadline := time.Now().Add(30 * time.Second); !v.runtime.Looking(); runtime.Gosched() {
		if time.Now().After(deadline) {
			t.Fatal("runtime Looking after Start: timed out waiting for true")
		}
	}
	left, _, err = v.Disband(ctx, ownerFrom, "far")
	testFine(t, "disbanding remote room while running", err)
	if left.Replayed || left.Room != "far" {
		t.Errorf("disbanding remote room: expected immediate disband, got %+v", left)
	}
	if found, err := v.store.Room(ctx, "far", true); err != nil || found.Live() {
		t.Errorf("room far after Disband: expected disbanded, got %+v, err=%v", found, err)
	}
	if _, kept, err := v.store.Link(ctx, "far", bob.ID); err != nil || kept {
		t.Errorf("bob link after Disband: expected deleted, got kept=%t, err=%v", kept, err)
	}
	select {
	case got := <-revoked:
		if got != grant {
			t.Errorf("revoked grant: expected %q, got %q", grant, got)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("revocation request: timed out waiting for revoke")
	}
}
