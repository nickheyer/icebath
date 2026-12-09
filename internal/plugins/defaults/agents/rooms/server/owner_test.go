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

	"github.com/nickheyer/icebath/v2/internal/config"
	roomsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/link"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/turns"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// ownerFrom is the caller of the verbs in the owner tests: a command typed in the default profile
var ownerFrom = From{Profile: "default"}

// ownerVerb is one verb run on the room of the id, named as a failure names it
type ownerVerb struct {
	name string
	run  func(id string) error
}

// ownerVerbs returns the rooms verbs over a store and a rooms runtime under a settings folder the test owns, with the profiles default,
// helper and reviewer, set up the way icebath sets itself up. The runtime is not started, so the look at the rooms does not run until
// a test starts it
func ownerVerbs(t *testing.T) *Verbs {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	roomsconfig.Register(cfg)
	testFine(t, "loading the test settings", cfg.Load())
	for _, name := range []string{"default", "helper", "reviewer"} {
		testFine(t, "making the profile "+name, os.MkdirAll(cfg.ProfileDir(name), 0o700))
	}
	store := room.New(cfg, nil)
	t.Cleanup(func() { store.Close() })
	v := &Verbs{config: cfg, store: store, runtime: turns.New(cfg, store, nil, nil, nil, nil, nil, turns.Helpers{})}
	v.pump = &Pump{verbs: v, wake: make(chan struct{}, 1)}
	return v
}

// ownerSubject returns the owner the verbs name for every caller, the user this test runs as
func ownerSubject(t *testing.T, v *Verbs) (string, room.OwnerRule) {
	t.Helper()
	subject, rule, err := v.actor()
	testFine(t, "naming the owner of this computer", err)
	host, err := authority.HostOwner()
	testFine(t, "naming the user this test runs as", err)
	if subject != host {
		t.Fatalf("the caller of the rooms verbs: expected the user this test runs as, %q, got %q", host, subject)
	}
	return subject, rule
}

// ownerMade makes a room through the verbs, as a user makes one, seating the profiles default and helper
func ownerMade(t *testing.T, v *Verbs, id, name string) room.Room {
	t.Helper()
	made, fresh, err := v.Create(t.Context(), ownerFrom, room.Spec{ID: id, Name: name, Members: []room.Member{{Profile: "default"},
		{Profile: "helper"}}})
	testFine(t, "making the room "+id, err)
	if !fresh {
		t.Fatalf("making the room %s: expected a new room, got the one there already", id)
	}
	return made
}

// ownerless makes a room through the store alone, with no owner, seating the profiles default and helper
func ownerless(t *testing.T, v *Verbs, id, name string) room.Room {
	t.Helper()
	seated, err := policy.Seat([]room.Member{{Profile: "default"}, {Profile: "helper"}}, nil)
	testFine(t, "seating the members of the room "+id, err)
	made, fresh, err := v.store.Create(t.Context(), room.Spec{ID: id, Name: name, Members: seated})
	testFine(t, "making the room "+id+" with no owner", err)
	if !fresh {
		t.Fatalf("making the room %s with no owner: expected a new room, got the one there already", id)
	}
	return made
}

// ownerRewrite runs one statement on the rooms file under the store, the way another program changes the file, and stops the test
// unless it changed exactly one row
func ownerRewrite(t *testing.T, v *Verbs, statement string, args ...any) {
	t.Helper()
	uri, err := sqlitex.URI(filepath.Join(v.store.Folder(), "rooms.db"), url.Values{"_pragma": {"busy_timeout(10000)"}}.Encode())
	testFine(t, "naming the rooms file", err)
	db, err := sql.Open("sqlite", uri)
	testFine(t, "opening the rooms file", err)
	defer db.Close()
	result, err := db.ExecContext(t.Context(), statement, args...)
	testFine(t, "changing the rooms file", err)
	changed, err := result.RowsAffected()
	testFine(t, "counting the rows the change of the rooms file changed", err)
	if changed != 1 {
		t.Fatalf("changing the rooms file with %q: expected one row changed, got %d", statement, changed)
	}
}

// ownerElse gives the room to another owner, the stamp of the user this test runs as with more after it
func ownerElse(t *testing.T, v *Verbs, id string) string {
	t.Helper()
	subject, rule := ownerSubject(t, v)
	other := subject + ":someone-else"
	if rule(other, subject) {
		t.Fatalf("the owner rule: expected %q to be another owner than %q", other, subject)
	}
	ownerRewrite(t, v, `UPDATE owners SET owner = ? WHERE room_id = ?`, other, id)
	return other
}

// ownerShown returns the ids of the rooms in a list, in its order
func ownerShown(states []State) []string {
	ids := make([]string, len(states))
	for i, state := range states {
		ids[i] = state.Room.ID
	}
	return ids
}

// ownerCopy keeps the copy of a room the icebath install:home shares with this one
func ownerCopy(t *testing.T, v *Verbs, id, name string) {
	t.Helper()
	hermes, helper, _ := testSeats()
	_, err := v.store.Ingest(t.Context(), room.Pushed{Room: id, Name: name, Members: []room.Member{hermes, helper}, Authority: "install:home",
		Epoch: 1, Latest: 1, Events: []room.Event{{Room: id, Seq: 1, ID: "system:room-created", Actor: room.Actor{Kind: room.ActorSystem,
			ID: "room-control"}, Epoch: 1, Payload: room.Creation{Name: name, Members: []string{hermes.ID, helper.ID}}, At: testAt}},
		Home: "home", Label: "Home", Profile: "default"})
	testFine(t, "keeping the copy of the room "+id, err)
}

// A room made through the verbs is its maker's: the owner is the user icebath runs as, claimed in the write that makes the room, and
// the owner reads it, uploads a file to it, sends the file in a message and downloads the file again. A room that is refused leaves no
// owner behind, so its id stays free to be made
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
			t.Errorf("making the room %+v: expected a refusal, got the room", refused)
		}
		if _, owned, err := v.store.Owner(ctx, "lonely"); err != nil || owned {
			t.Errorf("the owner of a room that was refused: expected none, got an owner %t and the error %v", owned, err)
		}
	}
	ownerMade(t, v, "lonely", "Lonely")
	for _, id := range []string{"team", ""} {
		made := ownerMade(t, v, id, "Release")
		owner, ok, err := v.store.Owner(ctx, made.ID)
		testFine(t, "reading the owner of the room "+made.ID, err)
		if !ok || owner != subject {
			t.Errorf("the owner of the room %s: expected %q, got %q with an owner %t", made.ID, subject, owner, ok)
		}
		if _, err := v.State(ctx, ownerFrom, made.ID, false); err != nil {
			t.Errorf("the state of the room %s for its owner: expected it, got %v", made.ID, err)
		}
	}
	kept, err := v.Upload(ctx, ownerFrom, room.Upload{Room: "team", Name: "notes.txt", Mime: "text/plain", Data: []byte("the notes")})
	testFine(t, "uploading a file to the room as its owner", err)
	_, _, err = v.Send(ctx, ownerFrom, "team", "m1", "", "", "Read the notes.", []room.File{kept})
	testFine(t, "sending the file in a message as the room's owner", err)
	file, data, err := v.Download(ctx, ownerFrom, "team", kept.ID)
	testFine(t, "downloading the file as the room's owner", err)
	if file.ID != kept.ID || string(data) != "the notes" {
		t.Errorf("the file downloaded by the room's owner: expected %s with the notes, got %s with %q", kept.ID, file.ID, data)
	}
}

// Every verb that names a room of this computer refuses room.ErrOwner for a room of another owner and for a room with no owner, live
// or disbanded, and leaves the room as it was: nothing of it is read for the caller, written, or claimed for the caller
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
		{"Peers", func(id string) error { _, _, _, err := v.Peers(ctx, ownerFrom, id); return err }},
		{"Unshare", func(id string) error { _, err := v.Unshare(ctx, ownerFrom, id, "peer"); return err }},
		{"Work", func(id string) error { _, _, err := v.Work(ctx, ownerFrom, id); return err }},
		{"/rooms show", func(id string) error { _, _, err := v.Run(ctx, ownerFrom, "show "+id); return err }},
		{"/rooms log", func(id string) error { _, _, err := v.Run(ctx, ownerFrom, "log "+id); return err }},
		{"/rooms disband", func(id string) error { _, _, err := v.Run(ctx, ownerFrom, "disband "+id); return err }},
	}
	elsewhere := ownerMade(t, v, "theirs", "Theirs")
	other := ownerElse(t, v, elsewhere.ID)
	ownerless(t, v, "nobodys", "Nobodys")
	gone := ownerMade(t, v, "theirs-gone", "Theirs gone")
	ownerElse(t, v, gone.ID)
	_, err := v.store.Disband(ctx, gone.Binding())
	testFine(t, "disbanding the room of another owner", err)
	bare := ownerless(t, v, "nobodys-gone", "Nobodys gone")
	_, err = v.store.Disband(ctx, bare.Binding())
	testFine(t, "disbanding the room with no owner", err)
	for _, set := range []struct {
		id, what, owner string
		verbs           []ownerVerb
	}{
		{"theirs", "a room of another owner", other, live},
		{"nobodys", "a room with no owner", "", live},
		{"theirs-gone", "a disbanded room of another owner", other, disbanded},
		{"nobodys-gone", "a disbanded room with no owner", "", disbanded},
	} {
		before, err := v.store.Room(ctx, set.id, true)
		testFine(t, "reading "+set.what, err)
		for _, verb := range set.verbs {
			if err := verb.run(set.id); !errors.Is(err, room.ErrOwner) {
				t.Errorf("%s on %s: expected room.ErrOwner, got %v", verb.name, set.what, err)
			}
		}
		after, err := v.store.Room(ctx, set.id, true)
		testFine(t, "reading "+set.what+" again", err)
		if after.Latest != before.Latest || after.Revision != before.Revision || after.Name != before.Name ||
			after.Live() != before.Live() {
			t.Errorf("%s after every verb was refused: expected it as it was, %+v, got %+v", set.what, before, after)
		}
		owner, ok, err := v.store.Owner(ctx, set.id)
		testFine(t, "reading the owner of "+set.what, err)
		if owner != set.owner || ok != (set.owner != "") {
			t.Errorf("the owner of %s after every verb was refused: expected %q, got %q with an owner %t", set.what, set.owner, owner,
				ok)
		}
	}
	// A refusal says which one it is in words of its own
	_, err = v.State(ctx, ownerFrom, "theirs", false)
	if worded(err) != "Theirs belongs to another owner, so it can't be opened or changed here." {
		t.Errorf("the refusal of a room of another owner: expected words that name the room, got %q", worded(err))
	}
	_, err = v.State(ctx, ownerFrom, "nobodys", false)
	if worded(err) != "Nobodys has no owner on this computer, so it can't be opened or changed here." {
		t.Errorf("the refusal of a room with no owner: expected words that name the room, got %q", worded(err))
	}
}

// The list of rooms leaves out the rooms of another owner and those with no owner, and counts only the rooms it shows: a page stays
// full while hidden rooms lie between the rooms it shows, more is true exactly while a room the caller sees follows the page, and the
// copies kept here come after the rooms hosted here within the same pages. A name names a room the list shows alone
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
	// The order the store lists the rooms in, the one that changed last first: a hidden room before the first room shown, and one
	// between the first and the second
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
		testFine(t, "listing the rooms", err)
		if got := ownerShown(states); !slices.Equal(got, page.want) || more != page.more {
			t.Errorf("the rooms listed %d after %d: expected %v and more %t, got %v and more %t", page.limit, page.offset, page.want, page.more,
				got, more)
		}
	}
	if _, _, err := v.List(ctx, ownerFrom, false, 1, -1); !errors.Is(err, room.ErrInvalid) {
		t.Errorf("a list before the first room: expected room.ErrInvalid, got %v", err)
	}
	// A disbanded room of another owner stays out of the list of disbanded rooms too
	gone, err := v.store.Room(ctx, "hidden", false)
	testFine(t, "reading the room of another owner", err)
	_, err = v.store.Disband(ctx, gone.Binding())
	testFine(t, "disbanding the room of another owner", err)
	states, more, err := v.List(ctx, ownerFrom, true, 0, 0)
	testFine(t, "listing the rooms with the disbanded ones", err)
	if got := ownerShown(states); !slices.Equal(got, []string{"alpha", "bravo", "charlie", "copy"}) || more {
		t.Errorf("the rooms listed with the disbanded ones: expected the rooms the caller owns and the copy, got %v and more %t", got, more)
	}
	said, ok, err := v.Run(ctx, ownerFrom, "list")
	testFine(t, "running /rooms list", err)
	if !ok || !strings.Contains(said, "Alpha") || !strings.Contains(said, "Shared copy") || strings.Contains(said, "Secret") ||
		strings.Contains(said, "Bare") {
		t.Errorf("/rooms list: expected the rooms the caller owns and the copy alone, got %q", said)
	}
	if _, _, err := v.Run(ctx, ownerFrom, "show Bravo"); err != nil {
		t.Errorf("/rooms show by the name of a room the caller owns: expected the room, got %v", err)
	}
	for _, name := range []string{"Secret", "Bare"} {
		if _, _, err := v.Run(ctx, ownerFrom, "show "+name); !errors.Is(err, room.ErrNoRoom) {
			t.Errorf("/rooms show by the name of a room the caller does not own, %s: expected room.ErrNoRoom, got %v", name, err)
		}
	}
}

// The same room made again answers as it did, the claim fenced on the epoch the room is hosted at by now, whatever that epoch is. A room
// id of another owner or with no owner is not made again, and no owner is claimed for it
func TestTheSameRoomMadeAgainAnswersAsBefore(t *testing.T) {
	v := ownerVerbs(t)
	ctx := t.Context()
	subject, _ := ownerSubject(t, v)
	made := ownerMade(t, v, "again", "Again")
	ownerRewrite(t, v, `UPDATE rooms SET epoch = 3 WHERE id = ?`, made.ID)
	spec := room.Spec{ID: "again", Name: "Again", Members: []room.Member{{Profile: "default"}, {Profile: "helper"}}}
	again, fresh, err := v.Create(ctx, ownerFrom, spec)
	testFine(t, "making the room again at a later epoch", err)
	if fresh || again.ID != made.ID || again.Epoch != 3 || again.Latest != made.Latest {
		t.Errorf("the room made again at a later epoch: expected the room there at epoch 3, got %+v, new %t", again, fresh)
	}
	owner, _, err := v.store.Owner(ctx, made.ID)
	testFine(t, "reading the owner of the room made again", err)
	if owner != subject {
		t.Errorf("the owner of the room made again: expected %q, got %q", subject, owner)
	}
	other := ownerElse(t, v, made.ID)
	if _, _, err := v.Create(ctx, ownerFrom, spec); !errors.Is(err, room.ErrOwner) {
		t.Errorf("making the room of another owner again: expected room.ErrOwner, got %v", err)
	}
	ownerless(t, v, "bare", "Bare")
	if _, _, err := v.Create(ctx, ownerFrom, room.Spec{ID: "bare", Name: "Bare", Members: spec.Members}); !errors.Is(err, room.ErrOwner) {
		t.Errorf("making the room with no owner again: expected room.ErrOwner, got %v", err)
	}
	for id, want := range map[string]string{"again": other, "bare": ""} {
		owner, ok, err := v.store.Owner(ctx, id)
		testFine(t, "reading the owner of "+id, err)
		if owner != want || ok != (want != "") {
			t.Errorf("the owner of %s after it was refused: expected %q, got %q with an owner %t", id, want, owner, ok)
		}
	}
}

// Promote continues the copy of a room as a room this icebath hosts, at the epoch after its home's, and the caller owns it. Until then
// the id of the copy is taken, so no room is made under it
func TestPromoteMakesTheCallerTheOwner(t *testing.T) {
	v := ownerVerbs(t)
	ctx := t.Context()
	subject, _ := ownerSubject(t, v)
	ownerCopy(t, v, "shared", "Shared")
	// A room is not made under the id of the copy, which would hide the copy, and no owner is claimed for the id
	_, _, err := v.Create(ctx, ownerFrom, room.Spec{ID: "shared", Name: "Shared", Members: []room.Member{{Profile: "default"},
		{Profile: "helper"}}})
	if !errors.Is(err, room.ErrRoomTaken) {
		t.Errorf("making a room under the id of the copy: expected room.ErrRoomTaken, got %v", err)
	}
	if _, owned, err := v.store.Owner(ctx, "shared"); err != nil || owned {
		t.Errorf("the owner of the copy's id once a room was refused under it: expected none, got an owner %t and the error %v", owned,
			err)
	}
	promoted, err := v.Promote(ctx, ownerFrom, "shared", "")
	testFine(t, "continuing the shared room here", err)
	if promoted.Room.Epoch != 2 || promoted.Previous != "install:home" {
		t.Errorf("the promoted room: expected it at epoch 2 after install:home, got epoch %d after %q", promoted.Room.Epoch,
			promoted.Previous)
	}
	owner, ok, err := v.store.Owner(ctx, "shared")
	testFine(t, "reading the owner of the promoted room", err)
	if !ok || owner != subject {
		t.Errorf("the owner of the promoted room: expected %q, got %q with an owner %t", subject, owner, ok)
	}
	state, err := v.State(ctx, ownerFrom, "shared", false)
	testFine(t, "reading the promoted room as its owner", err)
	if !state.Here || state.Replica != nil {
		t.Errorf("the promoted room as its owner reads it: expected a room hosted here, got here %t and a copy %t", state.Here,
			state.Replica != nil)
	}
}

// Disband refuses a live room that still reaches a member of another icebath while the look at the rooms does not run here, as nothing
// would take the member's seat back, and goes through once the look runs, which then sends the revoke of the member's grant. A room that
// reaches no member of another icebath is disbanded whether the look runs or not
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
	hermes, _, _ := testSeats()
	bob := room.Member{ID: "bob", Handle: "bob", Peer: &room.Peer{Installation: "install:far", Profile: "bob", URL: far.URL + "/p/bob"}}
	made, _, err := v.store.Create(ctx, room.Spec{ID: "far", Name: "Far", Members: []room.Member{hermes, bob},
		Owner: &room.OwnerClaim{Epoch: 1, Actor: subject, Rule: rule}})
	testFine(t, "making the room that seats bob", err)
	now := time.Now()
	grant, err := link.Issue([]byte("far secret"), link.Claims{ID: "grant-1", Room: made.ID, Home: made.Authority, Authority: made.Authority,
		Epoch: made.Epoch, Member: bob.ID, Installation: "install:far", Profile: "bob", Policy: strings.Repeat("a", 64),
		Issued: now.UnixMilli(), Expires: now.Add(time.Hour).UnixMilli(), Horizon: now.Add(2 * time.Hour).UnixMilli()})
	testFine(t, "issuing bob's grant", err)
	testFine(t, "keeping bob's link", v.store.SaveLink(ctx, room.Link{Room: made.ID, Member: bob.ID, URL: far.URL, Grant: grant,
		Catalog: "{}", Status: room.LinkReady}))
	ownerMade(t, v, "near", "Near")
	if v.runtime.Looking() {
		t.Fatal("the look at the rooms before the runtime started: expected it not running, got it running")
	}
	_, _, err = v.Disband(ctx, ownerFrom, "far")
	if !errors.Is(err, room.ErrTransition) || !strings.Contains(worded(err), "The rooms service is not running in this icebath") {
		t.Fatalf("disbanding the room that seats bob while the look does not run: expected room.ErrTransition, got %v", err)
	}
	if found, err := v.store.Room(ctx, "far", false); err != nil || !found.Live() {
		t.Errorf("the room that seats bob after Disband was refused: expected it live, got %+v and the error %v", found, err)
	}
	if _, kept, err := v.store.Link(ctx, "far", bob.ID); err != nil || !kept {
		t.Errorf("bob's link after Disband was refused: expected it kept, got kept %t and the error %v", kept, err)
	}
	left, _, err := v.Disband(ctx, ownerFrom, "near")
	testFine(t, "disbanding the room that seats no member of another icebath while the look does not run", err)
	if left.Replayed || left.Room != "near" {
		t.Errorf("the room that seats no member of another icebath: expected it disbanded now, got %+v", left)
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
			t.Fatal("the look at the rooms once the runtime started: expected it running, got it not running")
		}
	}
	left, _, err = v.Disband(ctx, ownerFrom, "far")
	testFine(t, "disbanding the room that seats bob while the look runs", err)
	if left.Replayed || left.Room != "far" {
		t.Errorf("the room that seats bob: expected it disbanded now, got %+v", left)
	}
	if found, err := v.store.Room(ctx, "far", true); err != nil || found.Live() {
		t.Errorf("the room that seats bob after Disband: expected it disbanded, got %+v and the error %v", found, err)
	}
	if _, kept, err := v.store.Link(ctx, "far", bob.ID); err != nil || kept {
		t.Errorf("bob's link after Disband: expected it gone, got kept %t and the error %v", kept, err)
	}
	select {
	case got := <-revoked:
		if got != grant {
			t.Errorf("the grant the look revoked at bob's icebath: expected bob's grant, got %q", got)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the revoke of bob's grant once his room was disbanded: expected the look to send it, got none")
	}
}
