package room

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// How long the leases the tests work under last: long enough that none runs out under a test however slow its disk is
const testHold = time.Hour

// Settings and a runner host of a folder of the test's own, as an icebath started in it has them, with what tells the user
func testHome(t *testing.T) (*config.Config, *runner.Runner, *sessions.Sessions) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	stores := sessions.New(cfg, nil)
	stores.Noticing(server.New(cfg).Notices)
	points := hooks.New(cfg)
	shells := terminal.New(cfg, points)
	toolset := tools.New(cfg, points)
	host := runner.New(cfg, &toolset.Registry, &stores.Registry, shells)
	if err := cfg.Load(); err != nil {
		t.Fatalf("loading the test settings failed: %v", err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatalf("creating the test profile failed: %v", err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatalf("using the test profile failed: %v", err)
	}
	t.Cleanup(func() {
		host.Close()
		shells.Close()
		stores.Close()
		cfg.Close()
	})
	return cfg, host, stores
}

// A store of a folder of the test's own, opened the way the plugin opens it
func testStore(t *testing.T) *Store {
	t.Helper()
	cfg, host, _ := testHome(t)
	s := New(cfg, host)
	t.Cleanup(func() { s.Close() })
	return s
}

// A store whose settings folder is named with the characters a URI gives a meaning of its own: ?, # and an escape, with ? left out on
// Windows, which allows no ? in a name. The folder that holds the settings folder comes with it
func testOddStore(t *testing.T) (*Store, string) {
	t.Helper()
	name := "a#b%20c"
	if runtime.GOOS != "windows" {
		name += "?d"
	}
	parent := t.TempDir()
	dir := filepath.Join(parent, name)
	testOK(t, "making a folder of such a name", os.Mkdir(dir, 0o700))
	cfg := config.New(dir)
	s := New(cfg, nil)
	t.Cleanup(func() {
		s.Close()
		cfg.Close()
	})
	return s, parent
}

// Stops the test when the store gave an error where none was expected
func testOK(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s failed: %v", what, err)
	}
}

// Notes a failure unless the error is the refusal expected
func testRefused(t *testing.T, what string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Errorf("%s: expected the refusal %q, got %v", what, want, err)
	}
}

// Notes a failure when two values that should be the same are not
func testSame[T comparable](t *testing.T, what string, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("%s: expected %v, got %v", what, want, got)
	}
}

// Notes a failure when two values that should hold the same are not, whatever they are made of
func testDeep(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: expected %+v, got %+v", what, want, got)
	}
}

// Notes a failure when what should hold does not
func testTrue(t *testing.T, what string, holds bool) {
	t.Helper()
	if !holds {
		t.Errorf("%s: expected it to hold, and it does not", what)
	}
}

// Changes rows of the file directly, for what no test waits for: a time long gone by, or a limit reached
func testExec(t *testing.T, s *Store, query string, args ...any) {
	t.Helper()
	testOK(t, "changing the file for the test", s.write(t.Context(), func(x *tx) error {
		_, err := x.ExecContext(t.Context(), query, args...)
		return err
	}))
}

// One value the file holds, read for the test
func testValue[T any](t *testing.T, s *Store, query string, args ...any) T {
	t.Helper()
	var value T
	testOK(t, "reading the file for the test", s.read(t.Context(), func(q sqlitex.Querier) error {
		return q.QueryRowContext(t.Context(), query, args...).Scan(&value)
	}))
	return value
}

// The members every room of the tests seats
func testMembers() []Member {
	return []Member{{ID: "ann", Profile: "default", Handle: "ann", Name: "Ann"}, {ID: "bob", Profile: "work", Handle: "bob"}}
}

// A room of the id made for the test
func testRoom(t *testing.T, s *Store, id string) Room {
	t.Helper()
	made, fresh, err := s.Create(t.Context(), Spec{ID: id, Name: "Room " + id, Members: testMembers()})
	testOK(t, "making the room "+id, err)
	if !fresh {
		t.Fatalf("making the room %s: expected a new room, got an existing room", id)
	}
	return made
}

// A message of the user written at the end of the log of the room
func testSay(t *testing.T, s *Store, found Room, client, text string) Event {
	t.Helper()
	id, err := UserEventID(client)
	testOK(t, "making the id of the message "+client, err)
	said, replayed, err := s.Append(t.Context(), Draft{Binding: found.Binding(), ID: id, Actor: Actor{Name: "Nick", Profile: "default"},
		Payload: Message{Thread: "main", Text: text}})
	testOK(t, "sending the message "+client, err)
	if replayed {
		t.Fatalf("sending the message %s: expected a new event, got a repeat of one written before", client)
	}
	return said
}

// An event the host or a member writes at the end of the log of the room
func testTell(t *testing.T, s *Store, found Room, id string, payload Payload) Event {
	t.Helper()
	written, replayed, err := s.Append(t.Context(), Draft{Binding: found.Binding(), ID: id, Payload: payload, Reserve: true})
	testOK(t, "writing the event "+id, err)
	if replayed {
		t.Fatalf("writing the event %s: expected a new event, got a repeat of one written before", id)
	}
	return written
}

// What names the nth reply of the tests of a room
func testIdentity(room string, n int) Identity {
	return Identity{Room: room, Task: fmt.Sprintf("dtask:%048d", n), Thread: "main", Turn: fmt.Sprintf("turn-%03d", n)}
}

// The work of a reply of the member to the message, in the round given
func testWork(member string, message Event, round int) Work {
	return Work{Member: member, Discussion: message.ID, Source: message.Seq, Round: round, Prompt: "Answer the room.",
		Input: Input{Seqs: []int64{message.Seq}}, Seen: message.Seq}
}

// Seq of the newest event of the log of the room, which a reply queued now is planned from
func testLatest(t *testing.T, s *Store, room string) int64 {
	t.Helper()
	found, err := s.Room(t.Context(), room, false)
	testOK(t, "reading the room "+room, err)
	return found.Latest
}

// The nth task of the room of the message, queued for the member as planned from the log as it stands
func testAdmit(t *testing.T, s *Store, n int, member string, message Event) Task {
	t.Helper()
	task, err := s.Admit(t.Context(), testIdentity(message.Room, n), testWork(member, message, n), testLatest(t, s, message.Room))
	testOK(t, fmt.Sprintf("queueing the task %d", n), err)
	return task
}

// Has the lease of the room run out, as it does when its holder goes away, and the run of icebath named take the room over and look at
// what was left running: the new lease, the tasks that wait and those that are lost
func testTakeOver(t *testing.T, s *Store, found Room, process string) (Lease, []Identity, []Identity) {
	t.Helper()
	testExec(t, s, `UPDATE leases SET expires_at = ? WHERE room_id = ?`, time.Now().Add(-time.Second).UnixMilli(), found.ID)
	lease, err := s.Acquire(t.Context(), found.Binding(), process, testHold)
	testOK(t, "taking over a room whose lease ran out", err)
	if !lease.Reclaimed {
		t.Fatalf("taking over a room whose lease ran out: expected a lease marked as taken over, got %+v", lease)
	}
	queued, lost, err := s.Recover(t.Context(), lease)
	testOK(t, "looking at what the lease before left running", err)
	return lease, queued, lost
}

// Ids of the events, in their order
func testIDs(events []Event) []string {
	out := make([]string, len(events))
	for i, event := range events {
		out[i] = event.ID
	}
	return out
}

// The file of the rooms is made on its first use, found as it should be by a second store, moved aside with the user told when it is
// no file of the rooms, and closed for good
func TestTheStoreOpensItsFile(t *testing.T) {
	t.Run("a new file is made, shaped, opened a second time and closed", func(t *testing.T) {
		cfg, host, _ := testHome(t)
		ctx := t.Context()
		s := New(cfg, host)
		testSame(t, "the folder of the rooms", s.Folder(), filepath.Join(cfg.Dir(), "rooms"))
		authority, err := s.Authority(ctx)
		testOK(t, "opening a store for the first time", err)
		if !regexp.MustCompile(`^install:[0-9a-f]{32}$`).MatchString(authority) {
			t.Errorf("the id of the installation: expected install: and 32 hex digits, got %q", authority)
		}
		info, err := os.Stat(filepath.Join(s.Folder(), "rooms.db"))
		testOK(t, "finding the file of the rooms", err)
		if runtime.GOOS != "windows" {
			testSame(t, "who may read the file of the rooms", info.Mode().Perm(), os.FileMode(0o600))
		}
		testSame(t, "the id the file carries in its header", testValue[int64](t, s, `PRAGMA application_id`), int64(application))
		made := testRoom(t, s, "kept")
		// A second icebath opens the file while the first holds it: the shape is found as declared and reconciled with nothing to change
		second := New(cfg, host)
		again, err := second.Authority(ctx)
		testOK(t, "opening the file from a second store while the first holds it", err)
		testSame(t, "the id of the installation as the second store reads it", again, authority)
		found, err := second.Room(ctx, "kept", false)
		testOK(t, "reading through the second store a room the first made", err)
		testSame(t, "the name of that room", found.Name, made.Name)
		testOK(t, "closing the second store", second.Close())
		testOK(t, "closing the first store", s.Close())
		_, err = s.Room(ctx, "kept", false)
		testRefused(t, "reading a store that was closed", err, ErrClosed)
		testOK(t, "closing a store that was closed", s.Close())
		third := New(cfg, host)
		defer third.Close()
		later, err := third.Authority(ctx)
		testOK(t, "opening the file again after every store closed", err)
		testSame(t, "the id of the installation after the file was closed and opened", later, authority)
		rooms, err := third.List(ctx, false, 10, 0)
		testOK(t, "listing the rooms after the file was closed and opened", err)
		if len(rooms) != 1 || rooms[0].ID != "kept" {
			t.Errorf("the rooms after the file was closed and opened: expected the one room kept, got %+v", rooms)
		}
	})
	t.Run("a file that is no database is moved aside and the user told", func(t *testing.T) {
		cfg, host, stores := testHome(t)
		s := New(cfg, host)
		defer s.Close()
		testOK(t, "making the folder of the rooms", os.MkdirAll(s.Folder(), 0o700))
		path := filepath.Join(s.Folder(), "rooms.db")
		testOK(t, "writing a file that is no database", os.WriteFile(path, []byte("this is no database, whatever its name says"), 0o600))
		_, err := s.Authority(t.Context())
		testOK(t, "opening a store over a file that is no database", err)
		testRoom(t, s, "fresh")
		aside, err := filepath.Glob(path + ".notadb-*.bak")
		testOK(t, "looking for the file moved aside", err)
		testSame(t, "the files moved aside", len(aside), 1)
		told := stores.Registry.Read("default", "")
		if !slices.ContainsFunc(told, func(text string) bool { return strings.Contains(text, "was moved to") }) {
			t.Errorf("what the user was told: expected a notice that the file was moved aside, got %q", told)
		}
	})
	t.Run("a file of another layout is moved aside and the user told", func(t *testing.T) {
		cfg, host, stores := testHome(t)
		s := New(cfg, host)
		defer s.Close()
		testOK(t, "making the folder of the rooms", os.MkdirAll(s.Folder(), 0o700))
		path := filepath.Join(s.Folder(), "rooms.db")
		old, err := sql.Open("sqlite", path)
		testOK(t, "opening a file of another layout", err)
		_, err = old.Exec(`CREATE TABLE rooms (id TEXT PRIMARY KEY, title TEXT)`)
		testOK(t, "making a table of another layout", err)
		testOK(t, "closing the file of another layout", old.Close())
		_, err = s.Authority(t.Context())
		testOK(t, "opening a store over a file of another layout", err)
		testRoom(t, s, "fresh")
		aside, err := filepath.Glob(path + ".other-version-*.bak")
		testOK(t, "looking for the file moved aside", err)
		testSame(t, "the files moved aside", len(aside), 1)
		told := stores.Registry.Read("default", "")
		if !slices.ContainsFunc(told, func(text string) bool { return strings.Contains(text, "another version") }) {
			t.Errorf("what the user was told: expected a notice that the file was of another version, got %q", told)
		}
	})
	t.Run("a file in a folder whose name holds ?, # and an escape is made and read there", func(t *testing.T) {
		s, parent := testOddStore(t)
		ctx := t.Context()
		_, err := s.Authority(ctx)
		testOK(t, "opening a store in a folder of such a name", err)
		testRoom(t, s, "kept")
		uri, err := sqlitex.URI(s.path(), "mode=ro")
		testOK(t, "making the address of the file of the rooms", err)
		db, err := sql.Open("sqlite", uri)
		testOK(t, "opening the file of the rooms on its own", err)
		defer db.Close()
		var rooms int
		testOK(t, "counting the rooms the file itself holds", db.QueryRowContext(ctx, `SELECT COUNT(*) FROM rooms`).Scan(&rooms))
		testSame(t, "the rooms the file itself holds", rooms, 1)
		_, err = os.Lstat(filepath.Join(parent, "a"))
		testTrue(t, "SQLite made no file named as the folder cut short at #", errors.Is(err, os.ErrNotExist))
	})
}

// A room is made once, listed, read, renamed, given a renamed profile, disbanded for good and at last removed with everything kept of
// it but its id
func TestRoomsAreMadeRenamedAndDisbanded(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	authority, err := s.Authority(ctx)
	testOK(t, "opening the store", err)
	roster := testMembers()
	var one, two Room
	t.Run("a room is made once, and made again it is the room that is there", func(t *testing.T) {
		made, fresh, err := s.Create(ctx, Spec{ID: " room-one ", Name: "  Planning  ", Members: roster})
		testOK(t, "making a room", err)
		testTrue(t, "a room made for the first time is new", fresh)
		testSame(t, "the id of the room, trimmed", made.ID, "room-one")
		testSame(t, "the name of the room, trimmed", made.Name, "Planning")
		testDeep(t, "the members of the room", made.Members, roster)
		testSame(t, "the host of the room", made.Authority, authority)
		testSame(t, "the epoch of a room just made", made.Epoch, 1)
		testSame(t, "the revision of a room just made", made.Revision, 1)
		testSame(t, "the newest event of a room just made", made.Latest, 1)
		testTrue(t, "a room just made lives", made.Live())
		testTrue(t, "the bytes of the first event are counted", made.Bytes > 0)
		testTrue(t, "a room just made says when", !made.Created.IsZero() && !made.Updated.IsZero() && made.Disbanded.IsZero())
		testDeep(t, "the room as a write names it", made.Binding(), Binding{Room: "room-one", Authority: authority, Epoch: 1})
		seat, ok := made.Member("bob")
		testTrue(t, "the room seats bob", ok)
		testSame(t, "the profile bob answers as", seat.Profile, "work")
		_, ok = made.Member("zed")
		testTrue(t, "zed is not seated in the room", !ok)
		page, err := s.Events(ctx, "room-one", 0, 10, false)
		testOK(t, "reading the log of a room just made", err)
		if len(page.Events) != 1 {
			t.Fatalf("the log of a room just made: expected the one event that says it was made, got %d events", len(page.Events))
		}
		first := page.Events[0]
		testSame(t, "the id of the first event", first.ID, "system:room-created")
		testSame(t, "the place of the first event", first.Seq, 1)
		testSame(t, "the kind of the first event", first.Kind(), KindCreation)
		testDeep(t, "who wrote the first event", first.Actor, Actor{Kind: ActorSystem, ID: "room-control"})
		testDeep(t, "what the first event holds", first.Payload, Creation{Name: "Planning", Members: []string{"ann", "bob"}})
		again, fresh, err := s.Create(ctx, Spec{ID: "room-one", Name: "Planning", Members: roster})
		testOK(t, "making the same room again", err)
		testTrue(t, "the same room made again is not new", !fresh)
		testDeep(t, "the same room made again", again, made)
		_, _, err = s.Create(ctx, Spec{ID: "room-one", Name: "Other", Members: roster})
		testRefused(t, "making a room of a taken id under another name", err, ErrRoomTaken)
		_, _, err = s.Create(ctx, Spec{ID: "room-one", Name: "Planning", Members: roster[:1]})
		testRefused(t, "making a room of a taken id with other members", err, ErrRoomTaken)
		_, _, err = s.Create(ctx, Spec{ID: "bad id", Name: "Planning", Members: roster})
		testRefused(t, "making a room of an id with a space in it", err, ErrInvalid)
		_, _, err = s.Create(ctx, Spec{ID: "nameless", Name: "   ", Members: roster})
		testRefused(t, "making a room with no name", err, ErrInvalid)
		_, _, err = s.Create(ctx, Spec{ID: "twice", Name: "Twice", Members: []Member{roster[0], roster[0]}})
		testRefused(t, "making a room that seats a member twice", err, ErrInvalid)
		crowd := make([]Member, MaxMembers+1)
		for i := range crowd {
			crowd[i] = Member{ID: fmt.Sprintf("m%d", i), Profile: "default", Handle: fmt.Sprintf("m%d", i)}
		}
		_, _, err = s.Create(ctx, Spec{ID: "crowd", Name: "Crowd", Members: crowd})
		testRefused(t, "making a room that seats more members than a room may", err, ErrInvalid)
		unnamed, fresh, err := s.Create(ctx, Spec{Name: "No id given", Members: roster})
		testOK(t, "making a room that names no id", err)
		testTrue(t, "a room that names no id is new", fresh)
		if !regexp.MustCompile(`^room-[0-9a-f]{16}$`).MatchString(unnamed.ID) {
			t.Errorf("the id made for a room that names none: expected room- and 16 hex digits, got %q", unnamed.ID)
		}
		one, two = made, unnamed
	})
	t.Run("rooms are listed, read, and told apart by what is left to do", func(t *testing.T) {
		rooms, err := s.List(ctx, false, 10, 0)
		testOK(t, "listing the rooms", err)
		ids := []string{}
		for _, listed := range rooms {
			ids = append(ids, listed.ID)
		}
		slices.Sort(ids)
		want := []string{one.ID, two.ID}
		slices.Sort(want)
		testDeep(t, "the rooms listed", ids, want)
		first, err := s.List(ctx, false, 1, 0)
		testOK(t, "listing the first room", err)
		rest, err := s.List(ctx, false, 1, 1)
		testOK(t, "listing the room after the first", err)
		if len(first) != 1 || len(rest) != 1 || first[0].ID == rest[0].ID {
			t.Errorf("the rooms listed one at a time: expected two different rooms, got %+v then %+v", first, rest)
		}
		_, err = s.List(ctx, false, 0, 0)
		testRefused(t, "listing no rooms at all", err, ErrInvalid)
		_, err = s.List(ctx, false, PageLimit+1, 0)
		testRefused(t, "listing more rooms than one list gives", err, ErrInvalid)
		_, err = s.List(ctx, false, 10, -1)
		testRefused(t, "listing from before the first room", err, ErrInvalid)
		found, err := s.Room(ctx, " room-one ", false)
		testOK(t, "reading a room", err)
		testDeep(t, "the room read", found, one)
		_, err = s.Room(ctx, "nowhere", false)
		testRefused(t, "reading a room that is not there", err, ErrNoRoom)
		testTrue(t, "a room that never was is not one whose log is gone", !errors.Is(err, ErrExpired))
		hosted, err := s.Hosted(ctx)
		testOK(t, "listing the rooms hosted here", err)
		bindings := []Binding{one.Binding(), two.Binding()}
		slices.SortFunc(bindings, func(a, b Binding) int { return strings.Compare(a.Room, b.Room) })
		testDeep(t, "the rooms hosted here, by id", hosted, bindings)
		due, err := s.Due(ctx)
		testOK(t, "listing the rooms with something to do", err)
		testSame(t, "the rooms whose first event nobody read yet", len(due), 2)
	})
	t.Run("a room is renamed once under the id of the renaming", func(t *testing.T) {
		time.Sleep(3 * time.Millisecond)
		renamed, event, replayed, err := s.Rename(ctx, one.Binding(), "rename-1", " Roadmap ")
		testOK(t, "renaming a room", err)
		testTrue(t, "a first renaming is new", !replayed)
		testSame(t, "the new name, trimmed", renamed.Name, "Roadmap")
		testSame(t, "the revision after a renaming", renamed.Revision, 2)
		testSame(t, "the newest event after a renaming", renamed.Latest, 2)
		testSame(t, "the id of the event of the renaming", event.ID, "rename-1")
		testSame(t, "the place of the event of the renaming", event.Seq, 2)
		testSame(t, "the kind of the event of the renaming", event.Kind(), KindRenaming)
		testDeep(t, "what the event of the renaming holds", event.Payload, Renaming{Name: "Roadmap"})
		again, same, replayed, err := s.Rename(ctx, one.Binding(), "rename-1", "Roadmap")
		testOK(t, "renaming a room again under the same id", err)
		testTrue(t, "a renaming under the same id is a repeat", replayed)
		testSame(t, "the event of the repeat", same.Seq, 2)
		testSame(t, "the revision after the repeat", again.Revision, 2)
		_, _, _, err = s.Rename(ctx, one.Binding(), "rename-1", "Elsewhere")
		testRefused(t, "renaming to another name under a used id", err, ErrEventTaken)
		_, _, _, err = s.Rename(ctx, Binding{Room: "room-one", Authority: "install:other", Epoch: 1}, "rename-2", "Elsewhere")
		testRefused(t, "renaming a room as another host", err, ErrAuthority)
		_, _, _, err = s.Rename(ctx, Binding{Room: "nowhere", Authority: authority, Epoch: 1}, "rename-3", "Elsewhere")
		testRefused(t, "renaming a room that is not there", err, ErrNoRoom)
		_, _, _, err = s.Rename(ctx, one.Binding(), "rename-4", "  ")
		testRefused(t, "renaming a room to nothing", err, ErrInvalid)
		rooms, err := s.List(ctx, false, 10, 0)
		testOK(t, "listing the rooms after a renaming", err)
		if len(rooms) != 2 || rooms[0].ID != "room-one" {
			t.Errorf("the rooms after a renaming: expected the room that changed last first, got %+v", rooms)
		}
	})
	t.Run("a renamed profile is renamed in every room that seats it", func(t *testing.T) {
		seating, err := s.Seating(ctx, "work")
		testOK(t, "listing the rooms that seat a profile", err)
		want := []string{one.ID, two.ID}
		slices.Sort(want)
		testDeep(t, "the rooms that seat the profile", seating, want)
		moved, err := s.Reseat(ctx, "work", "job")
		testOK(t, "renaming a profile in the rooms", err)
		testSame(t, "the rooms the renamed profile sits in", moved, 2)
		seating, err = s.Seating(ctx, "job")
		testOK(t, "listing the rooms that seat the renamed profile", err)
		testDeep(t, "the rooms that seat the renamed profile", seating, want)
		seating, err = s.Seating(ctx, "work")
		testOK(t, "listing the rooms that seat the old name", err)
		testSame(t, "the rooms that still seat the old name", len(seating), 0)
		found, err := s.Room(ctx, "room-one", false)
		testOK(t, "reading the room after its profile was renamed", err)
		testSame(t, "the profile bob answers as now", found.Members[1].Profile, "job")
		testSame(t, "the revision after its profile was renamed", found.Revision, 3)
		_, err = s.Reseat(ctx, "job", "bad name")
		testRefused(t, "renaming a profile to a name with a space in it", err, ErrInvalid)
	})
	t.Run("a room is disbanded for good and keeps its log for a time", func(t *testing.T) {
		// Something of the room in every table that keeps rows of a room, so its removal later takes them all
		lease, err := s.Acquire(ctx, one.Binding(), "p1", testHold)
		testOK(t, "taking the lease of the room", err)
		asked := testSay(t, s, one, "m1", "Anyone there?")
		task := testAdmit(t, s, 1, "ann", asked)
		attempt, err := s.Start(ctx, task.Identity, lease, 0)
		testOK(t, "starting a reply in the room", err)
		testOK(t, "noting an approval the reply waits on", s.Wait(ctx, Ask{Room: "room-one", Member: "ann", Task: task.Task,
			Generation: attempt.Generation, Session: "sess-1", Request: "req-1", Choices: []string{"once", "deny"}}))
		testOK(t, "noting the session of a member", s.Seat(ctx, "room-one", "ann", "sess-1"))
		_, err = s.Failed(ctx, "room-one", "No model answers.", true)
		testOK(t, "noting a failure of the preparation", err)
		_, err = s.Snapshot(ctx, "room-one")
		testOK(t, "reading what the policy reads of the room", err)
		before, err := s.Room(ctx, "room-one", false)
		testOK(t, "reading the room before it is disbanded", err)
		_, err = s.Disband(ctx, Binding{Room: "room-one", Authority: "install:other", Epoch: 1})
		testRefused(t, "disbanding a room as another host", err, ErrAuthority)
		_, err = s.Disband(ctx, Binding{Room: "nowhere", Authority: authority, Epoch: 1})
		testRefused(t, "disbanding a room that is not there", err, ErrNoRoom)
		left, err := s.Disband(ctx, one.Binding())
		testOK(t, "disbanding a room", err)
		testTrue(t, "a room disbanded for the first time is no repeat", !left.Replayed)
		testTrue(t, "a room just disbanded keeps its log", !left.Expired)
		testTrue(t, "a room just disbanded says when", !left.Disbanded.IsZero())
		if left.Event == nil {
			t.Fatalf("disbanding a room: expected the event that says so, got none")
		}
		testSame(t, "the id of the event of the disbanding", left.Event.ID, "system:room-disbanded")
		testSame(t, "the kind of the event of the disbanding", left.Event.Kind(), KindDisbanding)
		testSame(t, "the place of the event of the disbanding", left.Event.Seq, before.Latest+1)
		_, err = s.Room(ctx, "room-one", false)
		testRefused(t, "reading a disbanded room as one that lives", err, ErrNoRoom)
		gone, err := s.Room(ctx, "room-one", true)
		testOK(t, "reading a disbanded room whose log is kept", err)
		testTrue(t, "a disbanded room does not live", !gone.Live())
		testSame(t, "the revision of a disbanded room", gone.Revision, before.Revision+1)
		testSame(t, "the newest event of a disbanded room", gone.Latest, before.Latest+1)
		living, err := s.List(ctx, false, 10, 0)
		testOK(t, "listing the rooms that live", err)
		testSame(t, "the rooms that live", len(living), 1)
		all, err := s.List(ctx, true, 10, 0)
		testOK(t, "listing the rooms with the disbanded ones", err)
		testSame(t, "the rooms with the disbanded ones", len(all), 2)
		_, err = s.Events(ctx, "room-one", 0, 10, false)
		testRefused(t, "reading the log of a disbanded room as one that lives", err, ErrNoRoom)
		page, err := s.Events(ctx, "room-one", 0, 100, true)
		testOK(t, "reading the log of a disbanded room", err)
		if n := len(page.Events); n == 0 || page.Events[n-1].Kind() != KindDisbanding {
			t.Errorf("the log of a disbanded room: expected it to end with the event that says so, got %v", testIDs(page.Events))
		}
		again, err := s.Disband(ctx, one.Binding())
		testOK(t, "disbanding a disbanded room", err)
		testTrue(t, "disbanding a disbanded room is a repeat", again.Replayed)
		testTrue(t, "the repeat still has the event", again.Event != nil && again.Event.ID == "system:room-disbanded")
		_, _, err = s.Create(ctx, Spec{ID: "room-one", Name: "Roadmap", Members: roster})
		testRefused(t, "making a room of the id of a disbanded one", err, ErrRoomTaken)
		_, _, err = s.Append(ctx, Draft{Binding: one.Binding(), ID: "late", Payload: Halt{Cancel: "late"}})
		testRefused(t, "writing to a disbanded room", err, ErrNoRoom)
		hosted, err := s.Hosted(ctx)
		testOK(t, "listing the rooms hosted here after a disbanding", err)
		testDeep(t, "the rooms hosted here after a disbanding", hosted, []Binding{two.Binding()})
		seating, err := s.Seating(ctx, "job")
		testOK(t, "listing the rooms that seat a profile after a disbanding", err)
		testDeep(t, "the rooms that seat a profile after a disbanding", seating, []string{two.ID})
	})
	t.Run("the log of a room disbanded long ago is removed, and its id stays taken", func(t *testing.T) {
		removed, err := s.Prune(ctx)
		testOK(t, "removing the logs kept too long", err)
		testSame(t, "the logs removed while none is old", removed, 0)
		testExec(t, s, `UPDATE rooms SET disbanded_at = ? WHERE id = 'room-one'`, time.Now().Add(-Retention-time.Hour).UnixMilli())
		removed, err = s.Prune(ctx)
		testOK(t, "removing the log of a room disbanded long ago", err)
		testSame(t, "the logs removed once one is old", removed, 1)
		for _, table := range dependents {
			rows := testValue[int](t, s, `SELECT COUNT(*) FROM `+table[0]+` WHERE `+table[1]+` = 'room-one'`)
			testSame(t, "the rows left of the room in the table "+table[0], rows, 0)
		}
		testSame(t, "the id kept of the room", testValue[int](t, s, `SELECT COUNT(*) FROM retired WHERE room_id = 'room-one'`), 1)
		_, err = s.Room(ctx, "room-one", true)
		testRefused(t, "reading a room whose log was removed", err, ErrExpired)
		testRefused(t, "a room whose log was removed is a room that is not there", err, ErrNoRoom)
		_, err = s.Events(ctx, "room-one", 0, 10, true)
		testRefused(t, "reading a log that was removed", err, ErrExpired)
		left, err := s.Disband(ctx, one.Binding())
		testOK(t, "disbanding a room whose log was removed", err)
		testTrue(t, "what is left of a room whose log was removed", left.Replayed && left.Expired && left.Event == nil &&
			!left.Disbanded.IsZero())
		_, _, err = s.Create(ctx, Spec{ID: "room-one", Name: "Roadmap", Members: roster})
		testRefused(t, "making a room of an id whose log was removed", err, ErrRoomTaken)
		_, _, err = s.Append(ctx, Draft{Binding: one.Binding(), ID: "later", Payload: Halt{Cancel: "later"}})
		testRefused(t, "writing to a room whose log was removed", err, ErrExpired)
		all, err := s.List(ctx, true, 10, 0)
		testOK(t, "listing the rooms after a log was removed", err)
		testSame(t, "the rooms after a log was removed", len(all), 1)
	})
}

// An event is written once under its id, refused when it is not what a log takes, read back as it was written a page at a time, and
// the files of a message are kept with it and let go with its room
func TestTheLogOfARoom(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	authority, err := s.Authority(ctx)
	testOK(t, "opening the store", err)
	found := testRoom(t, s, "log")
	binding := found.Binding()
	first, err := UserEventID(" m1 ")
	testOK(t, "making the id of a message", err)
	hello := Draft{Binding: binding, ID: first, Actor: Actor{Name: " Nick ", Profile: "default"},
		Payload: Message{Thread: "main", Text: "Hello"}}
	coordinates := func(member string, n int) Coordinates {
		return Coordinates{Discussion: first, Thread: "main", Member: member, Round: n, Task: fmt.Sprintf("dtask:%048d", n),
			Turn: fmt.Sprintf("turn-%03d", n)}
	}
	probes := 0
	probe := func(payload Payload) Draft {
		probes++
		return Draft{Binding: binding, ID: fmt.Sprintf("probe-%d", probes), Payload: payload}
	}
	refused := func(t *testing.T, what string, draft Draft, want error) {
		t.Helper()
		_, _, err := s.Append(ctx, draft)
		testRefused(t, what, err, want)
	}
	latest := func(t *testing.T) int64 {
		t.Helper()
		now, err := s.Room(ctx, "log", false)
		testOK(t, "reading the room of the log", err)
		return now.Latest
	}
	files := 0
	keep := func(t *testing.T, listed File, event any, state string, expires any) {
		t.Helper()
		files++
		bytesID, digest, now := fmt.Sprintf("blob_%032d", files), fmt.Sprintf("%064d", files), time.Now().UnixMilli()
		testExec(t, s, `INSERT INTO blobs (id, sha256, size, refs, created_at) VALUES (?, ?, ?, 1, ?)`, bytesID, digest, listed.Size, now)
		testExec(t, s, `INSERT INTO attachments (id, upload_id, room_id, event_id, kind, name, size, mime, sha256, blob_id, recipients, shown, `+
			`state, created_at, updated_at, expires_at) VALUES (?, ?, 'log', ?, ?, ?, ?, ?, ?, ?, '[]', 1, ?, ?, ?, ?)`, listed.ID,
			fmt.Sprintf("kept-%d", files), event, listed.Kind, listed.Name, listed.Size, listed.Mime, digest, bytesID, state, now, now, expires)
	}
	listed := File{ID: "att_" + strings.Repeat("a", 32), Kind: FileOther, Name: "notes.txt", Size: 5, Mime: "text/plain"}
	t.Run("a message is written once under its id", func(t *testing.T) {
		if !regexp.MustCompile(`^user:[0-9a-f]{64}$`).MatchString(first) {
			t.Errorf("the id of the event of a message: expected user: and 64 hex digits, got %q", first)
		}
		said, replayed, err := s.Append(ctx, hello)
		testOK(t, "writing a message", err)
		testTrue(t, "a message written for the first time is new", !replayed)
		testSame(t, "the room of the message", said.Room, "log")
		testSame(t, "the place of the message", said.Seq, 2)
		testSame(t, "the id of the message", said.ID, first)
		testSame(t, "the epoch of the message", said.Epoch, 1)
		testSame(t, "the kind of the message", said.Kind(), KindMessage)
		testTrue(t, "the message says when", !said.At.IsZero())
		testDeep(t, "who wrote the message", said.Actor, Actor{Kind: ActorUser, ID: "local", Name: "Nick", Profile: "default"})
		again, replayed, err := s.Append(ctx, hello)
		testOK(t, "writing the same message again", err)
		testTrue(t, "the same message written again is a repeat", replayed)
		testSame(t, "the place of the repeat", again.Seq, 2)
		renamed := hello
		renamed.Actor = Actor{Name: "Nicholas", Profile: "job"}
		other, replayed, err := s.Append(ctx, renamed)
		testOK(t, "writing the same message again once its author is called otherwise", err)
		testTrue(t, "the same message by an author called otherwise is a repeat", replayed)
		testSame(t, "the author of the event written first", other.Actor.Name, "Nick")
		changed := hello
		changed.Payload = Message{Thread: "main", Text: "Hello again"}
		refused(t, "writing other words under a used id", changed, ErrEventTaken)
		elsewhere := hello
		elsewhere.Actor = Actor{ID: "remote", Name: "Nick", Profile: "default"}
		refused(t, "writing the same words as someone else under a used id", elsewhere, ErrEventTaken)
		testSame(t, "the newest event after the repeats", latest(t), 2)
	})
	t.Run("what a log does not take is refused and leaves no trace", func(t *testing.T) {
		at := coordinates("ann", 1)
		odd := hello
		odd.ID = "bad id"
		refused(t, "an event of an id with a space in it", odd, ErrInvalid)
		refused(t, "an event that holds nothing", Draft{Binding: binding, ID: "nothing"}, ErrInvalid)
		refused(t, "a message on no thread", probe(Message{Text: "Hello"}), ErrInvalid)
		unhosted := probe(Halt{Cancel: "c"})
		unhosted.Authority = ""
		refused(t, "an event that names no host", unhosted, ErrInvalid)
		early := probe(Halt{Cancel: "c"})
		early.Epoch = 0
		refused(t, "an event of no epoch", early, ErrInvalid)
		before := probe(Halt{Cancel: "c"})
		before.Fenced, before.After = true, -1
		refused(t, "an event fenced on a log before its start", before, ErrInvalid)
		refused(t, "an event that says the room was renamed", probe(Renaming{Name: "Elsewhere"}), ErrInvalid)
		refused(t, "an event that says the room was made", probe(Creation{Name: "Elsewhere", Members: []string{"ann"}}), ErrInvalid)
		refused(t, "an event that says the room was disbanded", probe(Disbanding{}), ErrInvalid)
		member := probe(Message{Thread: "main", Text: "Hello"})
		member.Actor = Actor{Kind: ActorMember, ID: "ann"}
		refused(t, "a message of the user written by a member", member, ErrInvalid)
		person := probe(Activity{Discussion: first, Thread: "main", Status: ActivitySettled, Reason: "silent_round"})
		person.Actor = Actor{Kind: ActorUser, ID: "local"}
		refused(t, "an event of the host written by the user", person, ErrInvalid)
		wrong := probe(Reply{Coordinates: at, Text: "Hi"})
		wrong.Actor = Actor{Kind: ActorMember, ID: "bob"}
		refused(t, "a reply written by another member than its own", wrong, ErrInvalid)
		refused(t, "a reply of a member the room does not seat", probe(Reply{Coordinates: coordinates("zed", 1), Text: "Hi"}), ErrInvalid)
		refused(t, "a reply whose files are for a member the room does not seat", probe(Reply{Coordinates: at, Text: "Hi",
			To: []string{"zed"}}), ErrInvalid)
		refused(t, "a reply whose files are for a member named twice", probe(Reply{Coordinates: at, Text: "Hi", To: []string{"bob", "bob"}}),
			ErrInvalid)
		refused(t, "a start of a member the room does not seat", probe(Start{Coordinates: coordinates("zed", 1), Generation: 1}), ErrInvalid)
		refused(t, "a start of no try", probe(Start{Coordinates: at}), ErrInvalid)
		refused(t, "a pass that names a reply", probe(Settlement{Coordinates: at, Seen: 2, Passed: true, Reply: "dmessage:1"}), ErrInvalid)
		refused(t, "a reply that ended with neither a reply nor a pass", probe(Settlement{Coordinates: at, Seen: 2}), ErrInvalid)
		refused(t, "a reply that ended having read nothing", probe(Settlement{Coordinates: at, Passed: true}), ErrInvalid)
		refused(t, "a failure that says nothing", probe(Failure{Coordinates: at, Seen: 2}), ErrInvalid)
		refused(t, "a failure whose kind is no word", probe(Failure{Coordinates: at, Seen: 2, Error: "It broke.", Reason: "two words"}),
			ErrInvalid)
		refused(t, "a stop that says nothing", probe(Cancellation{Coordinates: at, Seen: 2}), ErrInvalid)
		refused(t, "a reply put off at no try", probe(Deferral{Coordinates: at, Seen: 2, Reason: "busy"}), ErrInvalid)
		refused(t, "a discussion at rest in a way there is none", probe(Activity{Discussion: first, Thread: "main", Status: "odd",
			Reason: "silent_round"}), ErrInvalid)
		refused(t, "a discussion let go on for no time", probe(Continuation{Discussion: first, Thread: "main"}), ErrInvalid)
		refused(t, "a discussion let go on once too often", probe(Continuation{Discussion: first, Thread: "main", Grant: MaxContinues + 1}),
			ErrInvalid)
		refused(t, "members that can't be reached for no reason", probe(Outage{}), ErrInvalid)
		refused(t, "a stop of no id", probe(Halt{}), ErrInvalid)
		low := at
		low.Index = -1
		refused(t, "a reply at a place before the first", probe(Start{Coordinates: low, Generation: 1}), ErrInvalid)
		refused(t, "a message larger than an event may be", probe(Message{Thread: "main", Text: strings.Repeat("x", MaxEventBytes)}),
			ErrInvalid)
		foreign := probe(Halt{Cancel: "c"})
		foreign.Authority = "install:other"
		refused(t, "an event of another host", foreign, ErrAuthority)
		later := probe(Halt{Cancel: "c"})
		later.Epoch = 2
		refused(t, "an event of another epoch", later, ErrAuthority)
		nowhere := probe(Halt{Cancel: "c"})
		nowhere.Room = "nowhere"
		refused(t, "an event of a room that is not there", nowhere, ErrNoRoom)
		stale := probe(Halt{Cancel: "c"})
		stale.Fenced, stale.After = true, 1
		refused(t, "an event fenced on a log that moved on", stale, ErrChanged)
		testSame(t, "the newest event after every refusal", latest(t), 2)
	})
	var written []Draft
	t.Run("every kind the host and the members write is read back as it was written", func(t *testing.T) {
		written = []Draft{
			{Binding: binding, ID: "dstarted:1:g1", Payload: Start{Coordinates: coordinates("ann", 1), Generation: 1}},
			{Binding: binding, ID: "dmessage:1", Actor: Actor{Name: "Ann", Profile: "default"},
				Payload: Reply{Coordinates: coordinates("ann", 1), Text: "Hi", To: []string{"bob"}}},
			{Binding: binding, ID: "dterminal:1", Payload: Settlement{Coordinates: coordinates("ann", 1), Seen: 2, Reply: "dmessage:1"}},
			{Binding: binding, ID: "dterminal:2", Payload: Settlement{Coordinates: coordinates("bob", 2), Seen: 2, Passed: true}},
			{Binding: binding, ID: "dterminal:3", Payload: Failure{Coordinates: coordinates("ann", 3), Seen: 2,
				Error: "The model gave no answer.", Reason: "rate_limit"}},
			{Binding: binding, ID: "dterminal:4", Payload: Cancellation{Coordinates: coordinates("bob", 4), Seen: 2, Reason: "stopped"}},
			{Binding: binding, ID: "ddeferred:5:g1", Payload: Deferral{Coordinates: coordinates("ann", 5), Seen: 2, Generation: 1,
				Reason: "member_unavailable"}},
			{Binding: binding, ID: "dactivity:1", Actor: Actor{Kind: ActorHost, ID: authority},
				Payload: Activity{Discussion: first, Thread: "main", Status: ActivityBounded, Reason: "max_rounds"}},
			{Binding: binding, ID: "dcontinue:1", Payload: Continuation{Discussion: first, Thread: "main", Grant: 1}},
			{Binding: binding, ID: "prepare-stalled:1", Payload: Outage{Error: "Members could not be woken: no model answers.",
				Reason: "prepare_failed"}},
		}
		for i, draft := range written {
			// Each is fenced on the one before it, the way the host writes what must follow what it read
			draft.Fenced, draft.After = true, int64(2+i)
			event, replayed, err := s.Append(ctx, draft)
			testOK(t, "writing an event of the kind "+draft.Payload.Kind(), err)
			testTrue(t, "an event of the kind "+draft.Payload.Kind()+" written for the first time is new", !replayed)
			testSame(t, "the place of the event of the kind "+draft.Payload.Kind(), event.Seq, int64(3+i))
			who := Actor{Kind: ActorHost, ID: authority}
			if draft.Payload.Kind() == KindReply {
				who = Actor{Kind: ActorMember, ID: "ann", Name: "Ann", Profile: "default"}
			}
			testDeep(t, "who wrote the event of the kind "+draft.Payload.Kind(), event.Actor, who)
		}
		page, err := s.Events(ctx, "log", 2, 100, false)
		testOK(t, "reading back what was written", err)
		if len(page.Events) != len(written) {
			t.Fatalf("the events read back: expected %d, got %d: %v", len(written), len(page.Events), testIDs(page.Events))
		}
		for i, event := range page.Events {
			testSame(t, "the id of an event read back", event.ID, written[i].ID)
			testSame(t, "the kind of the event "+event.ID+" read back", event.Kind(), written[i].Payload.Kind())
			testDeep(t, "what the event "+event.ID+" holds read back", event.Payload, written[i].Payload)
		}
	})
	t.Run("a log is read a page at a time", func(t *testing.T) {
		newest := latest(t)
		testSame(t, "the newest event after ten more", newest, int64(2+len(written)))
		var seqs []int64
		after := int64(0)
		for {
			page, err := s.Events(ctx, "log", after, 5, false)
			testOK(t, "reading a page of the log", err)
			testSame(t, "the newest event a page tells of", page.Latest, newest)
			testSame(t, "the host a page tells of", page.Authority, authority)
			testSame(t, "the epoch a page tells of", page.Epoch, 1)
			testTrue(t, "a page gives no more events than asked", len(page.Events) <= 5)
			for _, event := range page.Events {
				seqs = append(seqs, event.Seq)
			}
			if n := len(page.Events); n > 0 {
				testSame(t, "where the next page starts", page.Cursor, page.Events[n-1].Seq)
			}
			testSame(t, "whether the log holds more after a page", page.More, page.Cursor < newest)
			if !page.More {
				break
			}
			if page.Cursor <= after {
				t.Fatalf("reading the log a page at a time: expected the next page to start after %d, got %d", after, page.Cursor)
			}
			after = page.Cursor
		}
		want := make([]int64, newest)
		for i := range want {
			want[i] = int64(i + 1)
		}
		testDeep(t, "the places of the events read a page at a time", seqs, want)
		none, err := s.Events(ctx, "log", newest, 5, false)
		testOK(t, "reading after the newest event", err)
		testTrue(t, "a read after the newest event gives nothing", len(none.Events) == 0 && none.Cursor == newest && !none.More)
		_, err = s.Events(ctx, "log", newest+1, 5, false)
		testRefused(t, "reading after an event the log does not have", err, ErrInvalid)
		_, err = s.Events(ctx, "log", 0, 0, false)
		testRefused(t, "reading no events at all", err, ErrInvalid)
		_, err = s.Events(ctx, "log", 0, PageLimit+1, false)
		testRefused(t, "reading more events than one read gives", err, ErrInvalid)
		_, err = s.Events(ctx, "log", -1, 5, false)
		testRefused(t, "reading from before the start of the log", err, ErrInvalid)
		_, err = s.Events(ctx, "nowhere", 0, 5, false)
		testRefused(t, "reading the log of a room that is not there", err, ErrNoRoom)
		event, ok, err := s.Event(ctx, "log", "dmessage:1", false)
		testOK(t, "reading one event by its id", err)
		testTrue(t, "the event of the id is in the log", ok)
		testSame(t, "the kind of the event read by its id", event.Kind(), KindReply)
		_, ok, err = s.Event(ctx, "log", "never-written", false)
		testOK(t, "reading an event the log does not hold", err)
		testTrue(t, "an event never written is not in the log", !ok)
		_, _, err = s.Event(ctx, "nowhere", "dmessage:1", false)
		testRefused(t, "reading an event of a room that is not there", err, ErrNoRoom)
	})
	t.Run("one read gives no more bytes than a read may", func(t *testing.T) {
		big := testRoom(t, s, "big")
		text := strings.Repeat("x", 250_000)
		for i := range 10 {
			testSay(t, s, big, fmt.Sprintf("big-%d", i), text)
		}
		page, err := s.Events(ctx, "big", 0, 100, false)
		testOK(t, "reading a log larger than one read gives", err)
		size := 0
		for _, event := range page.Events {
			if said, ok := event.Payload.(Message); ok {
				size += len(said.Text)
			}
		}
		if len(page.Events) == 0 || len(page.Events) >= 11 || size > pageBytes || !page.More {
			t.Errorf("a read of a log of 2.5 MB: expected some of its 11 events, at most %d bytes and more to come, got %d events of %d "+
				"bytes, more %v", pageBytes, len(page.Events), size, page.More)
		}
		rest, err := s.Events(ctx, "big", page.Cursor, 100, false)
		testOK(t, "reading the rest of a large log", err)
		testSame(t, "the events of a large log read in two", len(page.Events)+len(rest.Events), 11)
		testTrue(t, "the rest of a large log is its end", !rest.More)
	})
	t.Run("a stop is written once under the id it was asked under", func(t *testing.T) {
		stop, replayed, err := s.Stop(ctx, binding, "stop-1")
		testOK(t, "writing a stop", err)
		testTrue(t, "a stop written for the first time is new", !replayed)
		testSame(t, "the kind of the event of a stop", stop.Kind(), KindHalt)
		testDeep(t, "what the event of a stop holds", stop.Payload, Halt{Cancel: "stop-1"})
		testDeep(t, "who wrote the event of a stop", stop.Actor, Actor{Kind: ActorHost, ID: authority})
		if !regexp.MustCompile(`^room-stop:[0-9a-f]{32}$`).MatchString(stop.ID) {
			t.Errorf("the id of the event of a stop: expected room-stop: and 32 hex digits, got %q", stop.ID)
		}
		again, replayed, err := s.Stop(ctx, binding, " stop-1 ")
		testOK(t, "writing the same stop again", err)
		testTrue(t, "the same stop written again is a repeat", replayed)
		testSame(t, "the place of the repeat of a stop", again.Seq, stop.Seq)
		_, _, err = s.Stop(ctx, binding, "bad id")
		testRefused(t, "writing a stop of an id with a space in it", err, ErrInvalid)
	})
	t.Run("the files of a message are kept for good as its event is written", func(t *testing.T) {
		id, err := UserEventID("with-file")
		testOK(t, "making the id of a message with a file", err)
		draft := Draft{Binding: binding, ID: id, Payload: Message{Thread: "main", Text: "See the notes.", Files: []File{listed}}}
		_, _, err = s.Append(ctx, draft)
		testRefused(t, "a message whose file the room does not keep", err, ErrFiles)
		testRefused(t, "files that are not kept are a room that changed", err, ErrChanged)
		soon := time.Now().Add(time.Hour).UnixMilli()
		keep(t, listed, "another-event", "committed", soon)
		refused(t, "a message whose file is held for another event", draft, ErrFiles)
		testExec(t, s, `UPDATE attachments SET event_id = ?, size = 6 WHERE id = ?`, id, listed.ID)
		refused(t, "a message whose file is not as it lists it", draft, ErrFiles)
		testExec(t, s, `UPDATE attachments SET size = 5, state = 'uploaded' WHERE id = ?`, listed.ID)
		refused(t, "a message whose file was not committed to it", draft, ErrFiles)
		// A file still kept as its event is written is kept whatever its time, which the sweep alone decides
		testExec(t, s, `UPDATE attachments SET state = 'committed', expires_at = ? WHERE id = ?`, time.Now().Add(-time.Minute).UnixMilli(),
			listed.ID)
		said, replayed, err := s.Append(ctx, draft)
		testOK(t, "writing a message whose file is committed to it and past its time", err)
		testTrue(t, "a message with a file written for the first time is new", !replayed)
		testDeep(t, "what the message with a file holds", said.Payload, draft.Payload)
		expires := testValue[sql.NullInt64](t, s, `SELECT expires_at FROM attachments WHERE id = ?`, listed.ID)
		testTrue(t, "the file of a written message is kept for good", !expires.Valid)
		_, replayed, err = s.Append(ctx, draft)
		testOK(t, "writing the message with a file again", err)
		testTrue(t, "the message with a file written again is a repeat", replayed)
		listing := func(files ...File) Draft { return probe(Message{Thread: "main", Text: "Files.", Files: files}) }
		unnamed := listed
		unnamed.ID = "notes"
		refused(t, "a file listed by an id the room gave no file", listing(unnamed), ErrFile)
		image := listed
		image.Kind = FileImage
		refused(t, "a file listed as an image whose type is text", listing(image), ErrFile)
		hollow := listed
		hollow.Size = 0
		refused(t, "a file listed with no bytes", listing(hollow), ErrFile)
		nested := listed
		nested.Name = "folder/notes.txt"
		refused(t, "a file listed under a folder", listing(nested), ErrFile)
		refused(t, "a file listed twice", listing(listed, listed), ErrFile)
		many := make([]File, MaxMessageFiles+1)
		for i := range many {
			many[i] = listed
			many[i].ID = fmt.Sprintf("att_%032d", i)
		}
		refused(t, "more files than a message carries", listing(many...), ErrFile)
	})
	t.Run("a disbanded room keeps its log, answers repeats and lets its files go", func(t *testing.T) {
		waiting := File{ID: "att_" + strings.Repeat("b", 32), Kind: FileOther, Name: "draft.txt", Size: 7, Mime: "text/plain"}
		soon := time.Now().Add(time.Hour).UnixMilli()
		keep(t, waiting, nil, "uploaded", soon)
		left, err := s.Disband(ctx, binding)
		testOK(t, "disbanding the room of the log", err)
		testSame(t, "how the file of a message of a disbanded room stands", testValue[string](t, s,
			`SELECT state FROM attachments WHERE id = ?`, listed.ID), "disbanded")
		expires := testValue[sql.NullInt64](t, s, `SELECT expires_at FROM attachments WHERE id = ?`, listed.ID)
		testTrue(t, "the file of a message of a disbanded room goes after a while", expires.Valid)
		testSame(t, "when the file of a message of a disbanded room goes", expires.Int64,
			left.Disbanded.UnixMilli()+DisbandedGrace.Milliseconds())
		testSame(t, "how a file that was part of no message stands", testValue[string](t, s,
			`SELECT state FROM attachments WHERE id = ?`, waiting.ID), "uploaded")
		testSame(t, "when a file that was part of no message goes", testValue[sql.NullInt64](t, s,
			`SELECT expires_at FROM attachments WHERE id = ?`, waiting.ID).Int64, soon)
		again, replayed, err := s.Append(ctx, hello)
		testOK(t, "writing to a disbanded room an event it holds", err)
		testTrue(t, "an event a disbanded room holds is a repeat", replayed)
		testSame(t, "the place of the repeat in a disbanded room", again.Seq, 2)
		refused(t, "a new event for a disbanded room", probe(Halt{Cancel: "late"}), ErrNoRoom)
		page, err := s.Events(ctx, "log", 0, 100, true)
		testOK(t, "reading the log of a disbanded room", err)
		if n := len(page.Events); n == 0 || page.Events[n-1].Kind() != KindDisbanding {
			t.Errorf("the log of a disbanded room: expected it to end with the event that says so, got %v", testIDs(page.Events))
		}
	})
}

// A room keeps so many events and bytes, every room together so many bytes, and so many rooms live or stay disbanded. What stops or
// ends a room is still written past those
func TestRoomsKeepNoMoreThanTheyMay(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	authority, err := s.Authority(ctx)
	testOK(t, "opening the store", err)
	counted := testRoom(t, s, "full-count")
	heavy := testRoom(t, s, "full-bytes")
	evicted := testRoom(t, s, "evicted")
	writer := testRoom(t, s, "writer")
	drafts := 0
	message := func(found Room) Draft {
		drafts++
		id, _ := UserEventID(fmt.Sprintf("m%d", drafts))
		return Draft{Binding: found.Binding(), ID: id, Payload: Message{Thread: "main", Text: "One more."}}
	}
	outage := func(found Room, reserve bool) Draft {
		drafts++
		return Draft{Binding: found.Binding(), ID: fmt.Sprintf("outage-%d", drafts), Payload: Outage{Error: "No model answers."},
			Reserve: reserve}
	}
	t.Run("a room keeps so many events, a stop and a disbanding still fit", func(t *testing.T) {
		testExec(t, s, `UPDATE rooms SET next_seq = ? WHERE id = 'full-count'`, MaxEvents+1)
		_, _, err := s.Append(ctx, message(counted))
		testRefused(t, "a message for a room that keeps no more events", err, ErrFull)
		_, _, err = s.Append(ctx, outage(counted, false))
		testRefused(t, "an event of the host, not from the reserve, for a room that keeps no more events", err, ErrFull)
		told, _, err := s.Append(ctx, outage(counted, true))
		testOK(t, "writing an event of the host from the reserve", err)
		testSame(t, "the place of an event written from the reserve", told.Seq, MaxEvents+1)
		stop, _, err := s.Stop(ctx, counted.Binding(), "stop-1")
		testOK(t, "writing a stop to a room that keeps no more events", err)
		testSame(t, "the place of a stop written from the reserve", stop.Seq, MaxEvents+2)
		testExec(t, s, `UPDATE rooms SET next_seq = ? WHERE id = 'full-count'`, MaxEvents+reserveEvents+1)
		_, _, err = s.Stop(ctx, counted.Binding(), "stop-2")
		testRefused(t, "a stop for a room whose reserve is used up", err, ErrFull)
		left, err := s.Disband(ctx, counted.Binding())
		testOK(t, "disbanding a room whose reserve is used up", err)
		testTrue(t, "a room whose reserve is used up is disbanded all the same", left.Event != nil && left.Event.Seq == MaxEvents+reserveEvents+1)
		// Disbanded long before the rooms the last section makes, so it is the oldest of them whatever the clock did meanwhile
		testExec(t, s, `UPDATE rooms SET disbanded_at = ? WHERE id = 'full-count'`, time.Now().Add(-time.Hour).UnixMilli())
	})
	t.Run("the events of one room take so many bytes", func(t *testing.T) {
		testExec(t, s, `UPDATE rooms SET event_bytes = ? WHERE id = 'full-bytes'`, maxRoomBytes)
		_, _, err := s.Append(ctx, message(heavy))
		testRefused(t, "a message for a room whose log is as large as it gets", err, ErrFull)
		_, _, err = s.Stop(ctx, heavy.Binding(), "stop-1")
		testOK(t, "writing a stop to a room whose log is as large as it gets", err)
		testExec(t, s, `UPDATE rooms SET event_bytes = 100 WHERE id = 'full-bytes'`)
		_, _, err = s.Append(ctx, message(heavy))
		testOK(t, "writing a message to a room whose log has room again", err)
	})
	t.Run("the events of every room take so many bytes, and disbanded rooms make room", func(t *testing.T) {
		_, err := s.Disband(ctx, evicted.Binding())
		testOK(t, "disbanding a room", err)
		// Disbanded before the room the first section disbanded, so it is the first to go and alone makes room enough
		testExec(t, s, `UPDATE rooms SET event_bytes = ?, disbanded_at = ? WHERE id = 'evicted'`, maxStoreBytes,
			time.Now().Add(-2*time.Hour).UnixMilli())
		_, _, err = s.Append(ctx, message(writer))
		testOK(t, "writing a message while a disbanded room takes all the room there is", err)
		_, err = s.Room(ctx, "evicted", true)
		testRefused(t, "reading the disbanded room that made room", err, ErrExpired)
		_, err = s.Room(ctx, "full-count", true)
		testOK(t, "reading a disbanded room that did not have to go", err)
		testExec(t, s, `UPDATE rooms SET event_bytes = ? WHERE id = 'full-bytes'`, maxStoreBytes)
		_, _, err = s.Append(ctx, message(writer))
		testRefused(t, "a message while a room that lives takes all the room there is", err, ErrFull)
		_, _, err = s.Stop(ctx, writer.Binding(), "stop-1")
		testOK(t, "writing a stop while a room that lives takes all the room there is", err)
		_, err = s.Room(ctx, "full-count", true)
		testOK(t, "reading a disbanded room after a write that found no room and was undone", err)
		testExec(t, s, `UPDATE rooms SET event_bytes = 100 WHERE id = 'full-bytes'`)
	})
	t.Run("so many rooms live at once", func(t *testing.T) {
		living := testValue[int](t, s, `SELECT COUNT(*) FROM rooms WHERE disbanded_at IS NULL`)
		testOK(t, "filling the store with rooms", s.write(ctx, func(x *tx) error {
			for i := living; i < maxLive; i++ {
				if _, err := x.ExecContext(ctx, `INSERT INTO rooms (id, name, members, authority, created_at, updated_at) VALUES (?, 'Filler', `+
					`'[]', ?, ?, ?)`, fmt.Sprintf("filler-%03d", i), authority, x.stamp(), x.stamp()); err != nil {
					return err
				}
			}
			return nil
		}))
		_, _, err := s.Create(ctx, Spec{ID: "one-too-many", Name: "One too many", Members: testMembers()})
		testRefused(t, "making one room more than may live", err, ErrFull)
		hosted, err := s.Hosted(ctx)
		testOK(t, "listing every room hosted here", err)
		testSame(t, "the rooms hosted here when the store is full", len(hosted), maxLive)
	})
	t.Run("so many disbanded rooms are kept, the newest", func(t *testing.T) {
		testOK(t, "filling the store with disbanded rooms", s.write(ctx, func(x *tx) error {
			for i := range maxDisbanded + 1 {
				if _, err := x.ExecContext(ctx, `INSERT INTO rooms (id, name, members, authority, created_at, updated_at, disbanded_at) VALUES `+
					`(?, 'Gone', '[]', ?, ?, ?, ?)`, fmt.Sprintf("gone-%04d", i), authority, x.stamp(), x.stamp(),
					x.stamp()-int64(maxDisbanded+1-i)); err != nil {
					return err
				}
			}
			return nil
		}))
		removed, err := s.Prune(ctx)
		testOK(t, "removing the disbanded rooms past the most kept", err)
		testSame(t, "the disbanded rooms removed", removed, 2)
		_, err = s.Room(ctx, "full-count", true)
		testRefused(t, "reading the room disbanded first", err, ErrExpired)
		_, err = s.Room(ctx, "gone-0000", true)
		testRefused(t, "reading the room disbanded second", err, ErrExpired)
		_, err = s.Room(ctx, "gone-0001", true)
		testOK(t, "reading the oldest disbanded room that is kept", err)
		testSame(t, "the disbanded rooms kept", testValue[int](t, s, `SELECT COUNT(*) FROM rooms WHERE disbanded_at IS NOT NULL`), maxDisbanded)
	})
}

// One run of icebath holds a room at a time. A reply is queued once, started in its order, and ends by exactly one of the moves a task
// makes, each told again without harm and refused once the task or the lease moved on; approvals, stalls and sessions are kept with it
func TestTheRepliesMembersOwe(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	authority, err := s.Authority(ctx)
	testOK(t, "opening the store", err)
	found := testRoom(t, s, "work")
	binding := found.Binding()
	foreign := Binding{Room: "work", Authority: "install:other", Epoch: 1}
	asked := testSay(t, s, found, "m1", "What do you think?")
	var lease Lease
	attempts := map[int]Attempt{}
	ident := func(n int) Identity { return testIdentity("work", n) }
	start := func(t *testing.T, n int) Attempt {
		t.Helper()
		attempt, err := s.Start(ctx, ident(n), lease, 0)
		testOK(t, fmt.Sprintf("starting the task %d", n), err)
		attempts[n] = attempt
		return attempt
	}
	waiting := func(t *testing.T) []Ask {
		t.Helper()
		asks, err := s.Waiting(ctx, "work")
		testOK(t, "listing the approvals that wait", err)
		return asks
	}
	stalled := func(t *testing.T) Stall {
		t.Helper()
		stall, err := s.Stalled(ctx, "work")
		testOK(t, "reading how the preparation of the room stands", err)
		return stall
	}
	t.Run("one run of icebath holds a room at a time", func(t *testing.T) {
		taken, err := s.Acquire(ctx, binding, "p1", LeaseTTL)
		testOK(t, "taking the lease of a room nobody holds", err)
		testDeep(t, "the room the lease is of", taken.Binding, binding)
		testSame(t, "who holds the lease", taken.Process, "p1")
		testSame(t, "the generation of a first lease", taken.Generation, 1)
		testTrue(t, "a first lease is not taken over", !taken.Reclaimed)
		testTrue(t, "a lease just taken holds for a while", taken.Expires.After(time.Now()))
		again, err := s.Acquire(ctx, binding, "p1", LeaseTTL)
		testOK(t, "taking the lease again as its holder", err)
		testSame(t, "the generation of a lease taken again by its holder", again.Generation, 1)
		testTrue(t, "a lease taken again by its holder is not taken over", !again.Reclaimed)
		testTrue(t, "a lease taken again by its holder lasts no less", !again.Expires.Before(taken.Expires))
		_, err = s.Acquire(ctx, binding, "p2", LeaseTTL)
		testRefused(t, "taking a lease another run holds", err, ErrLeaseHeld)
		row, held, err := s.Lease(ctx, "work")
		testOK(t, "reading the lease of a room", err)
		testTrue(t, "the lease of the room is held", held)
		testSame(t, "who holds the lease as it is read", row.Process, "p1")
		renewed, err := s.Renew(ctx, taken, 2*LeaseTTL)
		testOK(t, "renewing a lease", err)
		testTrue(t, "a renewed lease lasts longer", renewed.Expires.After(again.Expires))
		shorter, err := s.Renew(ctx, taken, time.Second)
		testOK(t, "renewing a lease for less than it has left", err)
		testTrue(t, "a lease is never made shorter", !shorter.Expires.Before(renewed.Expires))
		_, err = s.Acquire(ctx, foreign, "p1", LeaseTTL)
		testRefused(t, "taking the lease of a room as another host", err, ErrAuthority)
		_, err = s.Acquire(ctx, Binding{Room: "nowhere", Authority: authority, Epoch: 1}, "p1", LeaseTTL)
		testRefused(t, "taking the lease of a room that is not there", err, ErrNoRoom)
		_, err = s.Acquire(ctx, binding, "p1", 0)
		testRefused(t, "taking a lease for no time", err, ErrInvalid)
		_, err = s.Acquire(ctx, binding, "bad id", LeaseTTL)
		testRefused(t, "taking a lease as a run of an id with a space in it", err, ErrInvalid)
		_, err = s.Renew(ctx, taken, 0)
		testRefused(t, "renewing a lease for no time", err, ErrInvalid)
		other := taken
		other.Generation = 7
		_, err = s.Renew(ctx, other, LeaseTTL)
		testRefused(t, "renewing a lease that is not the room's", err, ErrStaleLease)
		testOK(t, "letting a lease go", s.Release(ctx, taken))
		_, held, err = s.Lease(ctx, "work")
		testOK(t, "reading a lease that was let go", err)
		testTrue(t, "a lease that was let go is not held", !held)
		testOK(t, "letting a lease go again", s.Release(ctx, taken))
		_, err = s.Renew(ctx, taken, LeaseTTL)
		testRefused(t, "renewing a lease that was let go", err, ErrStaleLease)
		next, err := s.Acquire(ctx, binding, "p2", testHold)
		testOK(t, "taking a lease that was let go", err)
		testSame(t, "who holds the lease after it was let go", next.Process, "p2")
		testSame(t, "the generation of a lease taken after it was let go", next.Generation, 2)
		testTrue(t, "a lease taken after it was let go is taken over", next.Reclaimed)
		testRefused(t, "letting go of a lease another run took", s.Release(ctx, taken), ErrStaleLease)
		lease = next
	})
	t.Run("a lease that ran out is taken over", func(t *testing.T) {
		short := testRoom(t, s, "short")
		first, err := s.Acquire(ctx, short.Binding(), "p1", 30*time.Millisecond)
		testOK(t, "taking a lease for a moment", err)
		time.Sleep(80 * time.Millisecond)
		_, held, err := s.Lease(ctx, "short")
		testOK(t, "reading a lease that ran out", err)
		testTrue(t, "a lease that ran out is not held", !held)
		_, err = s.Renew(ctx, first, LeaseTTL)
		testRefused(t, "renewing a lease that ran out", err, ErrStaleLease)
		testRefused(t, "letting go of a lease that ran out", s.Release(ctx, first), ErrStaleLease)
		second, err := s.Acquire(ctx, short.Binding(), "p2", LeaseTTL)
		testOK(t, "taking a lease that ran out", err)
		testSame(t, "the generation of a lease taken after it ran out", second.Generation, 2)
		testTrue(t, "a lease taken after it ran out is taken over", second.Reclaimed)
	})
	t.Run("a reply is queued once", func(t *testing.T) {
		identity, work, at := ident(1), testWork("ann", asked, 1), testLatest(t, s, "work")
		task, err := s.Admit(ctx, identity, work, at)
		testOK(t, "queueing a reply", err)
		testDeep(t, "what names the task", task.Identity, identity)
		testDeep(t, "the work of the task", task.Work, work)
		testSame(t, "how a task just queued stands", task.Status, Queued)
		testSame(t, "the tries of a task just queued", task.Generation, 0)
		testSame(t, "the stops asked of a task just queued", task.Cancels, 0)
		testSame(t, "the length of the digest of the work", len(task.Digest), 64)
		testTrue(t, "a task just queued has no result", task.Result == nil)
		testTrue(t, "a task just queued says when it was made and nothing more", !task.Created.IsZero() && task.Started.IsZero() &&
			task.Finished.IsZero() && task.Lost.IsZero())
		testDeep(t, "where the reply of the task stands", task.Coordinates(), Coordinates{Discussion: asked.ID, Thread: "main", Member: "ann",
			Round: 1, Task: identity.Task, Turn: identity.Turn})
		again, err := s.Admit(ctx, identity, work, at)
		testOK(t, "queueing the same reply again", err)
		testDeep(t, "the same reply queued again", again, task)
		other := work
		other.Prompt = "Answer differently."
		_, err = s.Admit(ctx, identity, other, at)
		testRefused(t, "queueing other work under the id of a task", err, ErrTaskTaken)
		twin := identity
		twin.Task = "dtask:twin"
		_, err = s.Admit(ctx, twin, work, at)
		testRefused(t, "queueing another task for a turn that has one", err, ErrTaskTaken)
		fresh := ident(99)
		stranger := work
		stranger.Member = "zed"
		_, err = s.Admit(ctx, fresh, stranger, at)
		testRefused(t, "queueing a reply of a member the room does not seat", err, ErrInvalid)
		created := work
		created.Discussion, created.Source, created.Input = "system:room-created", 1, Input{Seqs: []int64{1}}
		_, err = s.Admit(ctx, fresh, created, at)
		testRefused(t, "queueing a reply to an event that is no message of the user", err, ErrInvalid)
		misnamed := work
		misnamed.Discussion = "user:elsewhere"
		_, err = s.Admit(ctx, fresh, misnamed, at)
		testRefused(t, "queueing a reply that names another event than the one at its place", err, ErrInvalid)
		sideways := fresh
		sideways.Thread = "side"
		_, err = s.Admit(ctx, sideways, work, at)
		testRefused(t, "queueing a reply on another thread than its message", err, ErrInvalid)
		ahead := work
		ahead.Seen = asked.Seq + 1000
		_, err = s.Admit(ctx, fresh, ahead, at)
		testRefused(t, "queueing a reply that read past the end of the log", err, ErrInvalid)
		unordered := work
		unordered.Input = Input{Watermark: asked.Seq, Seqs: []int64{asked.Seq}}
		_, err = s.Admit(ctx, fresh, unordered, at)
		testRefused(t, "queueing a reply handed a message it read before", err, ErrInvalid)
		silent := work
		silent.Prompt = "  "
		_, err = s.Admit(ctx, fresh, silent, at)
		testRefused(t, "queueing a reply that is sent nothing", err, ErrInvalid)
		nowhere := fresh
		nowhere.Room = "nowhere"
		_, err = s.Admit(ctx, nowhere, work, at)
		testRefused(t, "queueing a reply in a room that is not there", err, ErrNoRoom)
		_, err = s.Admit(ctx, fresh, work, at-1)
		testRefused(t, "queueing a reply planned from a log that moved on since", err, ErrChanged)
		_, err = s.Admit(ctx, fresh, work, -1)
		testRefused(t, "queueing a reply planned from before the start of a log", err, ErrInvalid)
		replay, err := s.Admit(ctx, identity, work, at-1)
		testOK(t, "queueing a reply that is queued again, planned from a log that moved on since", err)
		testDeep(t, "the reply queued before, whatever the log holds by now", replay, task)
	})
	t.Run("replies start one at a time, in their order, under the lease", func(t *testing.T) {
		second := testAdmit(t, s, 2, "bob", asked)
		_, err := s.Start(ctx, second.Identity, lease, 0)
		testRefused(t, "starting a reply before the one queued first", err, ErrTransition)
		_, err = s.Start(ctx, ident(1), lease, 5)
		testRefused(t, "starting a reply with stops it was never asked", err, ErrStaleTask)
		elsewhere := lease
		elsewhere.Room = "short"
		_, err = s.Start(ctx, ident(1), elsewhere, 0)
		testRefused(t, "starting a reply under the lease of another room", err, ErrInvalid)
		old := lease
		old.Generation = 1
		_, err = s.Start(ctx, ident(1), old, 0)
		testRefused(t, "starting a reply under a lease that was taken over", err, ErrStaleLease)
		attempt := start(t, 1)
		testSame(t, "the try of a reply started for the first time", attempt.Generation, 1)
		testSame(t, "the stops of a reply started for the first time", attempt.Cancels, 0)
		running, err := s.Task(ctx, ident(1))
		testOK(t, "reading a task that runs", err)
		testSame(t, "how a started task stands", running.Status, Running)
		testSame(t, "the host a started task runs under", running.RunAuthority, authority)
		testSame(t, "the run of icebath a started task runs under", running.RunProcess, "p2")
		testSame(t, "the lease a started task runs under", running.RunLease, lease.Generation)
		testTrue(t, "a started task says when it started", !running.Started.IsZero())
		_, err = s.Start(ctx, ident(1), lease, 0)
		testRefused(t, "starting a reply that runs", err, ErrTransition)
		_, err = s.Start(ctx, second.Identity, lease, 0)
		testRefused(t, "starting a reply while another of the room runs", err, ErrTransition)
		testRefused(t, "letting go of a room while a reply of it runs", s.Release(ctx, lease), ErrTransition)
	})
	t.Run("a reply that ran ends once", func(t *testing.T) {
		attempt, result := attempts[1], Result{Message: "msg-1", Text: "I think so."}
		settled, err := s.Settle(ctx, attempt, "settle:1", Settled, result)
		testOK(t, "ending a reply that ran", err)
		testSame(t, "how a reply that ended stands", settled.Status, Settled)
		testSame(t, "the id a reply ended under", settled.Settlement, "settle:1")
		testSame(t, "how a reply ended", settled.Outcome, Settled)
		testTrue(t, "a reply that ended says when", !settled.Finished.IsZero())
		if settled.Result == nil {
			t.Fatalf("ending a reply that ran: expected its result kept, got none")
		}
		testDeep(t, "the result kept of a reply", *settled.Result, result)
		again, err := s.Settle(ctx, attempt, "settle:1", Settled, result)
		testOK(t, "ending a reply again the same way", err)
		testDeep(t, "a reply ended again the same way", again, settled)
		_, err = s.Settle(ctx, attempt, "settle:1", Settled, Result{Text: "Something else."})
		testRefused(t, "ending a reply again with another result", err, ErrTaskTaken)
		_, err = s.Settle(ctx, attempt, "settle:other", Settled, result)
		testRefused(t, "ending a reply again under another id", err, ErrTaskTaken)
		_, err = s.Settle(ctx, attempt, "settle:1", "done", result)
		testRefused(t, "ending a reply in a way there is none", err, ErrInvalid)
		_, err = s.Settle(ctx, attempt, "bad id", Settled, result)
		testRefused(t, "ending a reply under an id with a space in it", err, ErrInvalid)
	})
	t.Run("a try goes back to the queue, is put off, tried again and cancelled", func(t *testing.T) {
		first := start(t, 2)
		wrong := first
		wrong.Generation = 9
		_, err := s.Settle(ctx, wrong, "settle:2", Settled, Result{})
		testRefused(t, "ending a try the task is not at", err, ErrStaleTask)
		back, err := s.RequeueRunning(ctx, first)
		testOK(t, "putting a running try back in the queue", err)
		testSame(t, "how a try put back stands", back.Status, Queued)
		testSame(t, "the tries of a task put back", back.Generation, 1)
		testTrue(t, "a task put back runs under no lease", back.RunAuthority == "" && back.RunProcess == "" && back.RunLease == 0 &&
			back.Started.IsZero())
		again, err := s.RequeueRunning(ctx, first)
		testOK(t, "putting the same try back again", err)
		testDeep(t, "the same try put back again", again, back)
		second := start(t, 2)
		testSame(t, "the try of a reply started again", second.Generation, 2)
		_, err = s.RequeueRunning(ctx, first)
		testRefused(t, "putting back a try the task moved on from", err, ErrStaleTask)
		_, err = s.DeferRunning(ctx, second, "   ")
		testRefused(t, "putting a try off for no reason", err, ErrInvalid)
		off, err := s.DeferRunning(ctx, second, " The member is busy. ")
		testOK(t, "putting a running try off", err)
		testSame(t, "how a try put off stands", off.Status, Deferred)
		if off.Result == nil {
			t.Fatalf("putting a running try off: expected why kept as its result, got none")
		}
		testDeep(t, "why a try was put off", *off.Result, Result{Reason: "The member is busy.", Retryable: true})
		testTrue(t, "a try put off says when", !off.Finished.IsZero())
		same, err := s.DeferRunning(ctx, second, "The member is busy.")
		testOK(t, "putting the same try off again", err)
		testDeep(t, "the same try put off again", same, off)
		_, err = s.RequeueDeferred(ctx, ident(2), foreign, 2, 0)
		testRefused(t, "trying a task again as another host", err, ErrAuthority)
		_, err = s.RequeueDeferred(ctx, ident(2), binding, 0, 0)
		testRefused(t, "trying again a task that names no try", err, ErrInvalid)
		_, err = s.RequeueDeferred(ctx, ident(2), binding, 1, 0)
		testRefused(t, "trying again a try the task moved on from", err, ErrStaleTask)
		queued, err := s.RequeueDeferred(ctx, ident(2), binding, 2, 0)
		testOK(t, "trying a task that was put off again", err)
		testSame(t, "how a task tried again stands", queued.Status, Queued)
		testTrue(t, "a task tried again keeps nothing of why it waited", queued.Result == nil && queued.Finished.IsZero())
		_, err = s.RequeueDeferred(ctx, ident(2), binding, 2, 0)
		testRefused(t, "trying again a task that is queued already", err, ErrStaleTask)
		_, err = s.Cancel(ctx, ident(2), "stop-a", 3)
		testRefused(t, "cancelling a task with stops it was never asked", err, ErrStaleTask)
		cancelled, err := s.Cancel(ctx, ident(2), "stop-a", 0)
		testOK(t, "cancelling a queued task", err)
		testSame(t, "how a cancelled task stands", cancelled.Status, Cancelled)
		testSame(t, "the stops asked of a cancelled task", cancelled.Cancels, 1)
		testSame(t, "the stop that cancelled the task", cancelled.Cancel, "stop-a")
		testTrue(t, "a cancelled task says when", !cancelled.Finished.IsZero())
		repeat, err := s.Cancel(ctx, ident(2), "stop-a", 0)
		testOK(t, "cancelling a task again under the same stop", err)
		testDeep(t, "a task cancelled again under the same stop", repeat, cancelled)
		_, err = s.Cancel(ctx, ident(2), "stop-b", 1)
		testRefused(t, "cancelling a task that ended", err, ErrTransition)
		_, err = s.Cancel(ctx, ident(2), "bad id", 1)
		testRefused(t, "cancelling a task under a stop of an id with a space in it", err, ErrInvalid)
	})
	t.Run("a stop of a running reply takes two steps, and a result may come first", func(t *testing.T) {
		testAdmit(t, s, 3, "ann", asked)
		testAdmit(t, s, 4, "bob", asked)
		attempt := start(t, 3)
		_, err := s.Cancel(ctx, ident(3), "stop-c", 0)
		testRefused(t, "cancelling a task that runs", err, ErrTransition)
		stopping, err := s.BeginStop(ctx, ident(3), "stop-c", 0)
		testOK(t, "asking a running task to stop", err)
		testSame(t, "how a task asked to stop stands", stopping.Status, Stopping)
		testSame(t, "the stops asked of a task asked to stop", stopping.Cancels, 1)
		testSame(t, "the stop a task was asked", stopping.Cancel, "stop-c")
		again, err := s.BeginStop(ctx, ident(3), "stop-c", 0)
		testOK(t, "asking a task to stop again under the same stop", err)
		testDeep(t, "a task asked to stop again under the same stop", again, stopping)
		_, err = s.BeginStop(ctx, ident(3), "stop-d", 0)
		testRefused(t, "asking a stopping task to stop under another stop", err, ErrStaleTask)
		_, err = s.BeginStop(ctx, ident(4), "stop-d", 0)
		testRefused(t, "asking a queued task to stop where it runs", err, ErrTransition)
		_, err = s.BeginStop(ctx, ident(1), "stop-d", 0)
		testRefused(t, "asking a task that ended to stop", err, ErrTransition)
		_, err = s.Settle(ctx, attempt, "settle:3", Settled, Result{Text: "Too late."})
		testRefused(t, "ending as running a try that was asked to stop", err, ErrStaleTask)
		_, err = s.Start(ctx, ident(4), lease, 0)
		testRefused(t, "starting a reply while another is being stopped", err, ErrTransition)
		_, err = s.CompleteStop(ctx, ident(3), "stop-x", 1)
		testRefused(t, "acknowledging another stop than the one asked", err, ErrStaleTask)
		_, err = s.CompleteStop(ctx, ident(3), "stop-c", 0)
		testRefused(t, "acknowledging a stop with stops the task is not at", err, ErrStaleTask)
		done, err := s.CompleteStop(ctx, ident(3), "stop-c", 1)
		testOK(t, "acknowledging a stop", err)
		testSame(t, "how a stopped task stands", done.Status, Cancelled)
		testSame(t, "the stop that ended the task", done.Cancel, "stop-c")
		repeat, err := s.CompleteStop(ctx, ident(3), "stop-c", 1)
		testOK(t, "acknowledging a stop again", err)
		testDeep(t, "a stop acknowledged again", repeat, done)
		start(t, 4)
		_, err = s.BeginStop(ctx, ident(4), "stop-e", 0)
		testOK(t, "asking another running task to stop", err)
		failure := Result{Error: "The model gave no answer.", Reason: "rate_limit"}
		_, err = s.SettleStopping(ctx, ident(4), lease, 0, 1, "settle:4", Failed, failure)
		testRefused(t, "ending a stopping try that names no try", err, ErrInvalid)
		_, err = s.SettleStopping(ctx, ident(4), lease, 2, 1, "settle:4", Failed, failure)
		testRefused(t, "ending a stopping try the task is not at", err, ErrStaleTask)
		failed, err := s.SettleStopping(ctx, ident(4), lease, 1, 1, "settle:4", Failed, failure)
		testOK(t, "ending a try whose result came before its stop", err)
		testSame(t, "how a try that failed while stopping stands", failed.Status, Failed)
		testSame(t, "how a try that failed while stopping ended", failed.Outcome, Failed)
		if failed.Result == nil {
			t.Fatalf("ending a try whose result came before its stop: expected its result kept, got none")
		}
		testDeep(t, "the result of a try that failed while stopping", *failed.Result, failure)
		twice, err := s.SettleStopping(ctx, ident(4), lease, 1, 1, "settle:4", Failed, failure)
		testOK(t, "ending a stopping try again the same way", err)
		testDeep(t, "a stopping try ended again the same way", twice, failed)
	})
	t.Run("what the lease before left running is lost until someone says what became of it", func(t *testing.T) {
		testAdmit(t, s, 5, "ann", asked)
		attempt := start(t, 5)
		testOK(t, "noting an approval a reply waits on", s.Wait(ctx, Ask{Room: "work", Member: "ann", Task: ident(5).Task, Generation: 1,
			Session: "sess-5", Request: "req-5", Choices: []string{"once", "deny"}}))
		before := lease
		var queued, lost []Identity
		lease, queued, lost = testTakeOver(t, s, found, "p3")
		testSame(t, "the generation of a lease taken over", lease.Generation, before.Generation+1)
		testSame(t, "the tasks that wait as a room is taken over", len(queued), 0)
		testDeep(t, "the tasks lost as a room is taken over", lost, []Identity{ident(5)})
		_, err := s.Settle(ctx, attempt, "settle:5", Settled, Result{Text: "Too late."})
		testRefused(t, "ending a try under a lease that was taken over", err, ErrStaleLease)
		_, err = s.Renew(ctx, before, LeaseTTL)
		testRefused(t, "renewing a lease that was taken over", err, ErrStaleLease)
		_, _, err = s.Recover(ctx, before)
		testRefused(t, "looking at a room under a lease that was taken over", err, ErrStaleLease)
		unknown, err := s.Task(ctx, ident(5))
		testOK(t, "reading a lost task", err)
		testSame(t, "how a lost task stands", unknown.Status, Indeterminate)
		testTrue(t, "a lost task says when it was found lost", !unknown.Lost.IsZero())
		testSame(t, "the approvals of a lost reply", len(waiting(t)), 0)
		queued, lost, err = s.Recover(ctx, lease)
		testOK(t, "looking again at what was left running", err)
		testSame(t, "the tasks that wait, looked at again", len(queued), 0)
		testDeep(t, "the tasks lost, looked at again", lost, []Identity{ident(5)})
		testAdmit(t, s, 6, "bob", asked)
		_, err = s.Start(ctx, ident(6), lease, 0)
		testRefused(t, "starting a reply while one before it is lost", err, ErrTransition)
		_, err = s.Resolve(ctx, ident(5), binding, 9, 0, "resolve:5", Settled, Result{Text: "Found."})
		testRefused(t, "saying what became of a try the task is not at", err, ErrStaleTask)
		_, err = s.Resolve(ctx, ident(5), foreign, 1, 0, "resolve:5", Settled, Result{Text: "Found."})
		testRefused(t, "saying what became of a lost try as another host", err, ErrAuthority)
		_, err = s.Resolve(ctx, ident(5), binding, 0, 0, "resolve:5", Settled, Result{Text: "Found."})
		testRefused(t, "saying what became of a lost task that names no try", err, ErrInvalid)
		resolved, err := s.Resolve(ctx, ident(5), binding, 1, 0, "resolve:5", Settled, Result{Text: "Found."})
		testOK(t, "saying a lost try ended with a result", err)
		testSame(t, "how a lost try whose result was found stands", resolved.Status, Settled)
		repeat, err := s.Resolve(ctx, ident(5), binding, 1, 0, "resolve:5", Settled, Result{Text: "Found."})
		testOK(t, "saying the same of a lost try again", err)
		testDeep(t, "a lost try resolved again the same way", repeat, resolved)
		_, err = s.Resolve(ctx, ident(5), binding, 1, 0, "resolve:5", Settled, Result{Text: "Something else."})
		testRefused(t, "saying something else of a lost try that ended", err, ErrTaskTaken)

		start(t, 6)
		lease, _, lost = testTakeOver(t, s, found, "p3")
		testDeep(t, "the tasks lost as the same run takes its room again", lost, []Identity{ident(6)})
		_, err = s.ResolveCancel(ctx, ident(6), binding, 2, 0, "stop-f")
		testRefused(t, "letting go of a try the task is not at", err, ErrStaleTask)
		dropped, err := s.ResolveCancel(ctx, ident(6), binding, 1, 0, "stop-f")
		testOK(t, "letting go of a lost try", err)
		testSame(t, "how a lost try that was let go stands", dropped.Status, Cancelled)
		testSame(t, "the stops asked of a lost try that was let go", dropped.Cancels, 1)
		testSame(t, "the stop a lost try was let go under", dropped.Cancel, "stop-f")
		repeat, err = s.ResolveCancel(ctx, ident(6), binding, 1, 0, "stop-f")
		testOK(t, "letting go of a lost try again", err)
		testDeep(t, "a lost try let go again", repeat, dropped)

		testAdmit(t, s, 7, "ann", asked)
		start(t, 7)
		lease, _, lost = testTakeOver(t, s, found, "p4")
		testDeep(t, "the tasks lost a third time", lost, []Identity{ident(7)})
		_, err = s.Requeue(ctx, ident(7), binding, 1, 1)
		testRefused(t, "starting again a try with stops it was never asked", err, ErrStaleTask)
		back, err := s.Requeue(ctx, ident(7), binding, 1, 0)
		testOK(t, "putting a lost try back in the queue", err)
		testSame(t, "how a lost try put back stands", back.Status, Queued)
		testTrue(t, "a lost try put back is lost no more and runs under no lease", back.Lost.IsZero() && back.RunProcess == "" &&
			back.RunLease == 0)
		_, err = s.Requeue(ctx, ident(7), binding, 1, 0)
		testRefused(t, "putting back a try that is queued already", err, ErrStaleTask)
		retry := start(t, 7)
		testSame(t, "the try of a lost reply started again", retry.Generation, 2)
		_, err = s.Settle(ctx, retry, "settle:7", Settled, Result{Text: "The second try."})
		testOK(t, "ending the second try of a reply", err)

		testAdmit(t, s, 8, "bob", asked)
		start(t, 8)
		before = lease
		lease, _, lost = testTakeOver(t, s, found, "p5")
		testDeep(t, "the tasks lost a fourth time", lost, []Identity{ident(8)})
		_, err = s.Defer(ctx, ident(8), before, 1, 0, "outcome_unknown")
		testRefused(t, "putting a lost try off under a lease that was taken over", err, ErrStaleLease)
		_, err = s.Defer(ctx, ident(8), lease, 1, 0, "two words")
		testRefused(t, "putting a lost try off for a reason that is no word", err, ErrInvalid)
		_, err = s.Defer(ctx, ident(8), lease, 3, 0, "outcome_unknown")
		testRefused(t, "putting off a try the task is not at", err, ErrStaleTask)
		off, err := s.Defer(ctx, ident(8), lease, 1, 0, "outcome_unknown")
		testOK(t, "putting a lost try off", err)
		testSame(t, "how a lost try put off stands", off.Status, Deferred)
		if off.Result == nil {
			t.Fatalf("putting a lost try off: expected why kept as its result, got none")
		}
		testDeep(t, "why a lost try was put off", *off.Result, Result{Reason: "outcome_unknown", Retryable: true})
		repeat, err = s.Defer(ctx, ident(8), lease, 1, 0, "outcome_unknown")
		testOK(t, "putting a lost try off again", err)
		testDeep(t, "a lost try put off again", repeat, off)
		dropped, err = s.Cancel(ctx, ident(8), "stop-g", 0)
		testOK(t, "cancelling a task that was put off", err)
		testSame(t, "how a task put off and cancelled stands", dropped.Status, Cancelled)

		testAdmit(t, s, 9, "ann", asked)
		start(t, 9)
		testAdmit(t, s, 10, "ann", asked)
		lease, queued, lost = testTakeOver(t, s, found, "p6")
		testDeep(t, "the tasks that wait as a room with a queue is taken over", queued, []Identity{ident(10)})
		testDeep(t, "the tasks lost a fifth time", lost, []Identity{ident(9)})
		stopping, err := s.BeginStop(ctx, ident(9), "stop-h", 0)
		testOK(t, "asking a lost task to stop", err)
		testSame(t, "how a lost task asked to stop stands", stopping.Status, Stopping)
		done, err := s.CompleteStop(ctx, ident(9), "stop-h", 1)
		testOK(t, "acknowledging the stop of a lost task", err)
		testSame(t, "how a lost task that was stopped stands", done.Status, Cancelled)
	})
	t.Run("tasks are read in the order they go and counted by how they stand", func(t *testing.T) {
		all, err := s.Tasks(ctx, "work")
		testOK(t, "listing the tasks of a room", err)
		var ids, standings []string
		for _, task := range all {
			ids, standings = append(ids, task.Task), append(standings, task.Status)
		}
		var want []string
		for n := 1; n <= 10; n++ {
			want = append(want, ident(n).Task)
		}
		testDeep(t, "the tasks of the room in their order", ids, want)
		testDeep(t, "how the tasks of the room stand", standings, []string{Settled, Cancelled, Cancelled, Failed, Settled, Cancelled, Settled,
			Cancelled, Cancelled, Queued})
		some, err := s.Tasks(ctx, "work", Queued, Running)
		testOK(t, "listing the tasks that wait or run", err)
		if len(some) != 1 || some[0].Task != ident(10).Task {
			t.Errorf("the tasks that wait or run: expected the tenth task alone, got %d tasks", len(some))
		}
		_, err = s.Tasks(ctx, "work", "odd")
		testRefused(t, "listing the tasks that stand in a way there is none", err, ErrInvalid)
		counts, err := s.Counts(ctx, "work")
		testOK(t, "counting the tasks of a room", err)
		testDeep(t, "the tasks of the room by how they stand", counts, map[string]int{Settled: 3, Cancelled: 5, Failed: 1, Queued: 1})
		_, err = s.Task(ctx, ident(404))
		testRefused(t, "reading a task that is not there", err, ErrNoTask)
		wrong := ident(1)
		wrong.Turn = "turn-other"
		_, err = s.Task(ctx, wrong)
		testRefused(t, "reading a task as another turn's", err, ErrTaskTaken)
		byTurn, ok, err := s.TaskOfTurn(ctx, Identity{Room: "work", Thread: "main", Turn: ident(1).Turn})
		testOK(t, "reading the task of a turn", err)
		testTrue(t, "the turn has a task", ok)
		testSame(t, "the task of the turn", byTurn.Task, ident(1).Task)
		_, ok, err = s.TaskOfTurn(ctx, Identity{Room: "work", Thread: "main", Turn: "turn-none"})
		testOK(t, "reading the task of a turn that has none", err)
		testTrue(t, "a turn nobody queued has no task", !ok)
		testTrue(t, "which standings are an end", Ended(Settled) && Ended(Failed) && Ended(Cancelled) && !Ended(Queued) && !Ended(Running) &&
			!Ended(Stopping) && !Ended(Indeterminate) && !Ended(Deferred))
		testSame(t, "what the run of a try is started as", Origin(ident(1), 2), "work/"+ident(1).Task+"/2")
	})
	t.Run("an approval waits with the try that asked and goes with it", func(t *testing.T) {
		attempt := start(t, 10)
		ask := Ask{Room: "work", Member: "ann", Task: ident(10).Task, Generation: 1, Session: "sess-10", Request: "req-1",
			Command: "rm -rf build", Reason: "It deletes files.", Choices: []string{"once", "deny"}, Deadline: time.Now().Add(time.Hour)}
		testOK(t, "noting an approval a reply waits on", s.Wait(ctx, ask))
		asks := waiting(t)
		if len(asks) != 1 {
			t.Fatalf("the approvals that wait: expected one, got %d", len(asks))
		}
		noted := asks[0]
		testTrue(t, "the approval is kept as it was noted", noted.Room == "work" && noted.Member == "ann" && noted.Task == ask.Task &&
			noted.Generation == 1 && noted.Session == "sess-10" && noted.Request == "req-1" && noted.Command == "rm -rf build" &&
			noted.Reason == "It deletes files." && noted.Title == "")
		testDeep(t, "the answers the approval takes", noted.Choices, []string{"once", "deny"})
		testSame(t, "when the approval stops waiting", noted.Deadline.UnixMilli(), ask.Deadline.UnixMilli())
		testTrue(t, "an approval just noted has no answer", noted.Choice == "" && noted.Answered.IsZero() && !noted.Asked.IsZero())
		other := ask
		other.Generation = 2
		testRefused(t, "noting an approval of a try the task is not at", s.Wait(ctx, other), ErrStaleTask)
		over := ask
		over.Task = ident(1).Task
		testRefused(t, "noting an approval of a reply that ended", s.Wait(ctx, over), ErrStaleTask)
		mute := ask
		mute.Choices = nil
		testRefused(t, "noting an approval that takes no answer", s.Wait(ctx, mute), ErrInvalid)
		nowhere := ask
		nowhere.Room = "nowhere"
		testRefused(t, "noting an approval in a room that is not there", s.Wait(ctx, nowhere), ErrNoRoom)
		_, err := s.Answer(ctx, "work", "ann", ask.Task, 1, "req-1", "maybe")
		testRefused(t, "answering an approval with an answer it does not take", err, ErrInvalid)
		_, err = s.Answer(ctx, "work", "ann", ask.Task, 1, "req-0", "once")
		testRefused(t, "answering another prompt than the one that waits", err, ErrNoAsk)
		_, err = s.Answer(ctx, "work", "bob", ask.Task, 1, "req-1", "once")
		testRefused(t, "answering an approval of a member that waits on none", err, ErrNoAsk)
		_, err = s.Answer(ctx, "work", "ann", ask.Task, 2, "req-1", "once")
		testRefused(t, "answering an approval of a try that did not ask", err, ErrNoAsk)
		answered, err := s.Answer(ctx, "work", "ann", ask.Task, 1, "req-1", "once")
		testOK(t, "answering an approval", err)
		testTrue(t, "an answered approval says how and when", answered.Choice == "once" && !answered.Answered.IsZero())
		again, err := s.Answer(ctx, "work", "ann", ask.Task, 1, "req-1", "once")
		testOK(t, "answering an approval again the same way", err)
		testSame(t, "the answer given again", again.Choice, "once")
		_, err = s.Answer(ctx, "work", "ann", ask.Task, 1, "req-1", "deny")
		testRefused(t, "answering an answered approval another way", err, ErrNoAsk)
		testOK(t, "noting the same prompt again", s.Wait(ctx, ask))
		asks = waiting(t)
		if len(asks) != 1 || asks[0].Choice != "once" {
			t.Errorf("the same prompt noted again: expected it to keep its answer once, got %+v", asks)
		}
		standings, err := s.Standings(ctx)
		testOK(t, "reading how every room stands", err)
		glance := standings["work"]
		testDeep(t, "the tasks not over of the room at a glance", glance.Counts, map[string]int{Running: 1})
		testSame(t, "the approvals with no answer at a glance", glance.Asks, 0)
		testTrue(t, "the room is held and not stalled at a glance", glance.Held && !glance.Stalled)
		next := ask
		next.Request = "req-2"
		testOK(t, "noting a new prompt of the same reply", s.Wait(ctx, next))
		asks = waiting(t)
		if len(asks) != 1 || asks[0].Request != "req-2" || asks[0].Choice != "" || !asks[0].Answered.IsZero() {
			t.Errorf("a new prompt of the same reply: expected it in place of the one before, with no answer, got %+v", asks)
		}
		standings, err = s.Standings(ctx)
		testOK(t, "reading how every room stands with an approval waiting", err)
		testSame(t, "the approvals with no answer once one waits", standings["work"].Asks, 1)
		testOK(t, "letting go of a prompt the reply no longer waits on", s.Unwait(ctx, ask))
		testSame(t, "the approvals after a prompt that no longer waits was let go", len(waiting(t)), 1)
		later := next
		later.Generation = 2
		testOK(t, "letting go of the prompt of another try than the one that asked", s.Unwait(ctx, later))
		testSame(t, "the approvals after the prompt of another try was let go", len(waiting(t)), 1)
		testOK(t, "letting go of the prompt the reply waits on", s.Unwait(ctx, next))
		testSame(t, "the approvals after the prompt that waits was let go", len(waiting(t)), 0)
		testOK(t, "noting an approval before its reply ends", s.Wait(ctx, next))
		_, err = s.Settle(ctx, attempt, "settle:10", Settled, Result{Text: "Done."})
		testOK(t, "ending the reply that asked", err)
		testSame(t, "the approvals of a reply that ended", len(waiting(t)), 0)
	})
	t.Run("a room whose preparation keeps failing is left alone, whoever takes its lease", func(t *testing.T) {
		testDeep(t, "how the preparation of a room that never failed stands", stalled(t), Stall{})
		stalls, err := s.Failed(ctx, "work", "The file is busy.", false)
		testOK(t, "noting a failure that mends by itself", err)
		testTrue(t, "a failure that mends by itself stalls nothing", !stalls)
		stall := stalled(t)
		testTrue(t, "a failure that mends by itself is told and not counted", stall.Failures == 0 && !stall.Stalled &&
			stall.Error == "The file is busy." && !stall.At.IsZero())
		for i := 1; i <= StallAfter; i++ {
			stalls, err = s.Failed(ctx, "work", fmt.Sprintf("No model answers, try %d.", i), true)
			testOK(t, "noting a failure that counts", err)
			testSame(t, fmt.Sprintf("whether the failure %d stalls the room", i), stalls, i == StallAfter)
		}
		stall = stalled(t)
		testTrue(t, "the room is stalled after as many failures as stall one", stall.Failures == StallAfter && stall.Stalled &&
			stall.Error == fmt.Sprintf("No model answers, try %d.", StallAfter))
		stalls, err = s.Failed(ctx, "work", "Still none.", true)
		testOK(t, "noting a failure of a stalled room", err)
		testTrue(t, "a stalled room is told to stall once", !stalls)
		stall = stalled(t)
		testTrue(t, "a stalled room stays so and counts no further", stall.Failures == StallAfter && stall.Stalled &&
			stall.Error == "Still none.")
		standings, err := s.Standings(ctx)
		testOK(t, "reading how every room stands with one stalled", err)
		testTrue(t, "the room is stalled at a glance", standings["work"].Stalled)
		_, err = s.Acquire(ctx, binding, lease.Process, LeaseTTL)
		testOK(t, "taking the lease again as its holder", err)
		testTrue(t, "a lease taken again by its holder leaves the room stalled", stalled(t).Stalled)
		testOK(t, "letting the lease go", s.Release(ctx, lease))
		lease, err = s.Acquire(ctx, binding, "p7", LeaseTTL)
		testOK(t, "taking the lease again", err)
		testTrue(t, "a lease taken again by another run of icebath leaves the room stalled", stalled(t).Stalled)
		testOK(t, "forgetting the failures of a stalled room", s.Unstall(ctx, "work"))
		testDeep(t, "how the preparation of a stalled room stands once its failures are forgotten", stalled(t), Stall{})
		testOK(t, "stalling a room at once", s.Stall(ctx, "work", "The user asked, and it failed again."))
		stall = stalled(t)
		testTrue(t, "a room stalled at once is stalled", stall.Failures == StallAfter && stall.Stalled)
		testOK(t, "forgetting the failures of a room", s.Unstall(ctx, "work"))
		testDeep(t, "how the preparation stands once its failures are forgotten", stalled(t), Stall{})
		_, err = s.Failed(ctx, "work", strings.Repeat("y", 1000), false)
		testOK(t, "noting a failure told at length", err)
		if told := stalled(t).Error; told != strings.Repeat("y", 1000) {
			t.Errorf("a failure told at length: expected all 1000 characters, got %d characters", len(told))
		}
		testOK(t, "forgetting the failure told at length", s.Unstall(ctx, "work"))
		_, err = s.Failed(ctx, "nowhere", "No model answers.", true)
		testRefused(t, "noting a failure of a room that is not there", err, ErrNoRoom)
		testRefused(t, "stalling a room that is not there", s.Stall(ctx, "nowhere", "No model answers."), ErrNoRoom)
	})
	t.Run("a member keeps the session it answers in", func(t *testing.T) {
		session, err := s.Session(ctx, "work", "ann")
		testOK(t, "reading the session of a member that never answered", err)
		testSame(t, "the session of a member that never answered", session, "")
		testOK(t, "noting the session of a member", s.Seat(ctx, "work", "ann", "sess-a1"))
		session, err = s.Session(ctx, "work", "ann")
		testOK(t, "reading the session of a member", err)
		testSame(t, "the session of a member", session, "sess-a1")
		room, member, ok, err := s.Seated(ctx, "sess-a1")
		testOK(t, "reading whom a session answers for", err)
		testTrue(t, "the session answers for ann in the room", ok && room == "work" && member == "ann")
		testOK(t, "noting the session a member's session was continued in", s.Seat(ctx, "work", "ann", "sess-a2"))
		session, err = s.Session(ctx, "work", "ann")
		testOK(t, "reading the session of a member that moved on", err)
		testSame(t, "the session of a member that moved on", session, "sess-a2")
		time.Sleep(3 * time.Millisecond)
		testOK(t, "noting that a member answers in an earlier session again", s.Seat(ctx, "work", "ann", "sess-a1"))
		session, err = s.Session(ctx, "work", "ann")
		testOK(t, "reading the session of a member that went back", err)
		testSame(t, "the session of a member that went back", session, "sess-a1")
		testRefused(t, "noting for one member the session of another", s.Seat(ctx, "work", "bob", "sess-a1"), ErrInvalid)
		testRefused(t, "noting the session of a member the room does not seat", s.Seat(ctx, "work", "zed", "sess-z"), ErrInvalid)
		testRefused(t, "noting no session at all", s.Seat(ctx, "work", "ann", ""), ErrInvalid)
		testRefused(t, "noting a session in a room that is not there", s.Seat(ctx, "nowhere", "ann", "sess-n"), ErrNoRoom)
		_, _, ok, err = s.Seated(ctx, "sess-none")
		testOK(t, "reading whom a session of no room answers for", err)
		testTrue(t, "a session of no room answers for nobody", !ok)
		testOK(t, "noting the session of another member", s.Seat(ctx, "work", "bob", "sess-b1"))
		seats, err := s.Sessions(ctx, "work")
		testOK(t, "listing the sessions of a room", err)
		var names []string
		for _, seat := range seats {
			names = append(names, seat.Member+" "+seat.Session)
			testTrue(t, "a session of the room says when it was taken up", !seat.Seated.IsZero())
		}
		slices.Sort(names)
		testDeep(t, "the sessions of the room", names, []string{"ann sess-a1", "ann sess-a2", "bob sess-b1"})
	})
	t.Run("tasks that ended long ago, or too many of them, are let go once the log tells of them", func(t *testing.T) {
		old := testRoom(t, s, "old")
		said := testSay(t, s, old, "m1", "Anyone?")
		held, err := s.Acquire(ctx, old.Binding(), "p1", testHold)
		testOK(t, "taking the lease of the room of old tasks", err)
		for n := 1; n <= 2; n++ {
			task := testAdmit(t, s, n, "ann", said)
			attempt, err := s.Start(ctx, task.Identity, held, 0)
			testOK(t, "starting an old task", err)
			_, err = s.Settle(ctx, attempt, fmt.Sprintf("settle:%d", n), Settled, Result{})
			testOK(t, "ending an old task", err)
		}
		removed, err := s.PruneTasks(ctx, "old")
		testOK(t, "letting go of tasks the log does not tell of yet", err)
		testSame(t, "the tasks let go before the log tells of them", removed, 0)
		for n := 1; n <= 2; n++ {
			task, err := s.Task(ctx, testIdentity("old", n))
			testOK(t, "reading an old task", err)
			testTell(t, s, old, fmt.Sprintf("dterminal:%d", n), Settlement{Coordinates: task.Coordinates(), Seen: said.Seq, Passed: true})
		}
		_, err = s.Snapshot(ctx, "old")
		testOK(t, "reading what the policy reads of the room of old tasks", err)
		removed, err = s.PruneTasks(ctx, "old")
		testOK(t, "letting go of tasks that ended a moment ago", err)
		testSame(t, "the tasks let go a moment after they ended", removed, 0)
		testExec(t, s, `UPDATE tasks SET ended_at = ? WHERE room_id = 'old' AND id = ?`, time.Now().Add(-TaskRetention-time.Hour).UnixMilli(),
			testIdentity("old", 1).Task)
		removed, err = s.PruneTasks(ctx, "old")
		testOK(t, "letting go of a task that ended long ago", err)
		testSame(t, "the tasks let go once one ended long ago", removed, 1)
		left, err := s.Tasks(ctx, "old")
		testOK(t, "listing the tasks left", err)
		if len(left) != 1 || left[0].Task != testIdentity("old", 2).Task {
			t.Errorf("the tasks left once one ended long ago: expected the second task alone, got %d tasks", len(left))
		}
		encoded, digest, err := testWork("ann", said, 0).encoded()
		testOK(t, "writing the work of many tasks", err)
		testOK(t, "filling the room with tasks that ended", s.write(ctx, func(x *tx) error {
			for i := range TasksKept + 1 {
				id := fmt.Sprintf("dtask:many-%05d", i)
				if _, err := x.ExecContext(ctx, `INSERT INTO tasks (room_id, id, thread_id, turn_id, source_seq, work, digest, status, generation, `+
					`cancels, created_at, updated_at, ended_at) VALUES ('old', ?, 'main', ?, ?, ?, ?, 'settled', 1, 0, ?, ?, ?)`, id,
					fmt.Sprintf("many-%05d", i), said.Seq, encoded, digest, x.stamp(), x.stamp(), x.stamp()-10_000-int64(i)); err != nil {
					return err
				}
				if _, err := x.ExecContext(ctx, `INSERT INTO publications (room_id, task_id, kind, generation, seq) VALUES ('old', ?, `+
					`'turn.settled', 0, ?)`, id, 1000+i); err != nil {
					return err
				}
			}
			return nil
		}))
		removed, err = s.PruneTasks(ctx, "old")
		testOK(t, "letting go of the tasks past the most a room keeps", err)
		testSame(t, "the tasks let go past the most a room keeps", removed, 2)
		counts, err := s.Counts(ctx, "old")
		testOK(t, "counting the tasks a room keeps", err)
		testDeep(t, "the tasks a room keeps", counts, map[string]int{Settled: TasksKept})
		for _, gone := range []int{TasksKept - 1, TasksKept} {
			rows := testValue[int](t, s, `SELECT COUNT(*) FROM tasks WHERE room_id = 'old' AND id = ?`, fmt.Sprintf("dtask:many-%05d", gone))
			testSame(t, fmt.Sprintf("the rows left of the task that ended %d places back", gone+1), rows, 0)
		}
	})
}

// The index of a log hands the policy the one discussion that is not at rest, with what was said before it and what each member read,
// after every kind of event. And tells what of a task is in the log, what is left to write of it, and whether a discussion paused
func TestWhatThePolicyReadsOfALog(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	t.Run("a discussion longer than the index holds is refused whole, and read once the index is widened", func(t *testing.T) {
		wide := testRoom(t, s, "wide")
		said := testSay(t, s, wide, "m1", "Go on.")
		for i := range minActive {
			testTell(t, s, wide, fmt.Sprintf("dmessage:%d", i), Reply{Coordinates: Coordinates{Discussion: said.ID, Thread: "main",
				Member: "ann", Round: i, Task: fmt.Sprintf("dtask:%d", i), Turn: fmt.Sprintf("turn-%d", i)}, Text: "More."})
		}
		if shot, err := s.Snapshot(ctx, "wide"); err == nil {
			t.Errorf("reading a discussion of %d events with an index that holds %d: expected an error, got %d events", minActive+1, minActive,
				len(shot.Events))
		}
		kept, err := s.Widen(ctx, 10)
		testOK(t, "widening the index to less than it always holds", err)
		testSame(t, "what the index holds at least", kept, minActive)
		kept, err = s.Widen(ctx, 200)
		testOK(t, "widening the index", err)
		testSame(t, "what the index holds once widened", kept, 200)
		kept, err = s.Widen(ctx, 100)
		testOK(t, "widening the index to less than it holds", err)
		testSame(t, "what the index holds is never less", kept, 200)
		shot, err := s.Snapshot(ctx, "wide")
		testOK(t, "reading a long discussion with a wide index", err)
		testSame(t, "the thread of the long discussion", shot.Thread, "main")
		testSame(t, "the events of the long discussion", len(shot.Events), minActive+1)
		testSame(t, "how far the index read the long log", shot.Through, said.Seq+minActive)
	})
	found := testRoom(t, s, "talk")
	binding := found.Binding()
	lease, err := s.Acquire(ctx, binding, "p1", testHold)
	testOK(t, "taking the lease of the room", err)
	ident := func(n int) Identity { return testIdentity("talk", n) }
	snapshot := func(t *testing.T) Snapshot {
		t.Helper()
		shot, err := s.Snapshot(ctx, "talk")
		testOK(t, "reading what the policy reads of the room", err)
		return shot
	}
	due := func(t *testing.T) bool {
		t.Helper()
		rooms, err := s.Due(ctx)
		testOK(t, "listing the rooms with something to do", err)
		return slices.ContainsFunc(rooms, func(b Binding) bool { return b.Room == "talk" })
	}
	owed := func(t *testing.T) []string {
		t.Helper()
		tasks, err := s.Unpublished(ctx, "talk")
		testOK(t, "listing the tasks whose outcome the log does not tell", err)
		out := make([]string, len(tasks))
		for i, task := range tasks {
			out[i] = task.Task
		}
		return out
	}
	published := func(t *testing.T, task Task) bool {
		t.Helper()
		told, err := s.Published(ctx, task)
		testOK(t, "reading whether the log tells of a task", err)
		return told
	}
	run := func(t *testing.T, n int) Attempt {
		t.Helper()
		attempt, err := s.Start(ctx, ident(n), lease, 0)
		testOK(t, fmt.Sprintf("starting the task %d", n), err)
		return attempt
	}
	var first, second Event
	var replied int64
	said := []string{}
	t.Run("a room just made has nothing for the policy once its first event is read", func(t *testing.T) {
		testTrue(t, "a room nobody read yet has something to do", due(t))
		shot := snapshot(t)
		testSame(t, "how far the index read a room just made", shot.Through, 1)
		testSame(t, "the newest stop of a room just made", shot.Stopped, 0)
		testSame(t, "the thread of a room where nobody spoke", shot.Thread, "")
		testSame(t, "the events of a room where nobody spoke", len(shot.Events), 0)
		testTrue(t, "what the members read of a room where nobody spoke", shot.Watermarks != nil && len(shot.Watermarks) == 0)
		testTrue(t, "a room read to its end with no task has nothing to do", !due(t))
	})
	t.Run("a message of the user starts a discussion", func(t *testing.T) {
		first = testSay(t, s, found, "m1", "What do you think?")
		testTrue(t, "a room with a message nobody read has something to do", due(t))
		shot := snapshot(t)
		testSame(t, "the thread of the discussion", shot.Thread, "main")
		testSame(t, "how far the index read", shot.Through, first.Seq)
		said = []string{first.ID}
		testDeep(t, "the events of a discussion just started", testIDs(shot.Events), said)
		testTrue(t, "a room read to its end with no task has nothing to do", !due(t))
	})
	t.Run("a reply posted and settled is part of the discussion and of what its member read", func(t *testing.T) {
		task := testAdmit(t, s, 1, "ann", first)
		testTrue(t, "a room with a queued task has something to do", due(t))
		attempt := run(t, 1)
		started := testTell(t, s, found, "dstarted:1:g1", Start{Coordinates: task.Coordinates(), Generation: 1})
		shot := snapshot(t)
		testSame(t, "how far the index read past a start", shot.Through, started.Seq)
		testDeep(t, "the events of the discussion after a start, which the policy does not read", testIDs(shot.Events), said)
		settled, err := s.Settle(ctx, attempt, "settle:1", Settled, Result{Text: "I think so."})
		testOK(t, "ending the first reply", err)
		testTrue(t, "the log does not tell of a task that just ended", !published(t, settled))
		testDeep(t, "the tasks whose outcome the log does not tell", owed(t), []string{ident(1).Task})
		testTrue(t, "a room with an outcome to write has something to do", due(t))
		made, err := s.TaskEvents(ctx, settled)
		testOK(t, "reading what a task was made from", err)
		testDeep(t, "what a task was made from before anything is written of it", testIDs(made), []string{first.ID})
		reply := testTell(t, s, found, "dmessage:1", Reply{Coordinates: task.Coordinates(), Text: "I think so."})
		replied = reply.Seq
		said = append(said, "dmessage:1")
		testDeep(t, "the events of the discussion with a reply", testIDs(snapshot(t).Events), said)
		testTell(t, s, found, "dterminal:1", Settlement{Coordinates: task.Coordinates(), Seen: first.Seq, Reply: "dmessage:1"})
		said = append(said, "dterminal:1")
		shot = snapshot(t)
		testDeep(t, "the events of the discussion with a reply that settled", testIDs(shot.Events), said)
		testSame(t, "the newest event the member that replied read", shot.Watermarks["ann"], replied)
		testTrue(t, "the log tells of a task whose outcome was written", published(t, settled))
		testDeep(t, "the tasks whose outcome the log does not tell, once it does", owed(t), []string{})
		made, err = s.TaskEvents(ctx, settled)
		testOK(t, "reading what a task was made from and what was written of it", err)
		testDeep(t, "what a task was made from and what was written of it", testIDs(made), []string{first.ID, "dmessage:1", "dterminal:1"})
		testTrue(t, "a room whose outcomes are written and read has nothing to do", !due(t))
	})
	t.Run("a pass, a failure, a stop and a reply put off each end a reply in the log", func(t *testing.T) {
		pass := testAdmit(t, s, 2, "bob", first)
		_, err := s.Settle(ctx, run(t, 2), "settle:2", Settled, Result{})
		testOK(t, "ending a reply that passed", err)
		testTell(t, s, found, "dterminal:2", Settlement{Coordinates: pass.Coordinates(), Seen: first.Seq, Passed: true})
		fail := testAdmit(t, s, 3, "ann", first)
		_, err = s.Settle(ctx, run(t, 3), "settle:3", Failed, Result{Error: "The model gave no answer.", Reason: "rate_limit"})
		testOK(t, "ending a reply that failed", err)
		testTell(t, s, found, "dterminal:3", Failure{Coordinates: fail.Coordinates(), Seen: first.Seq, Error: "The model gave no answer.",
			Reason: "rate_limit"})
		stop := testAdmit(t, s, 4, "bob", first)
		cancelled, err := s.Cancel(ctx, ident(4), "stop-4", 0)
		testOK(t, "cancelling a reply before it starts", err)
		snapshot(t)
		testTrue(t, "the log does not tell of a task that was just cancelled", !published(t, cancelled))
		testDeep(t, "the tasks whose outcome the log does not tell, with one cancelled", owed(t), []string{ident(4).Task})
		testTell(t, s, found, "dterminal:4", Cancellation{Coordinates: stop.Coordinates(), Seen: first.Seq, Reason: "stopped"})
		wait := testAdmit(t, s, 5, "ann", first)
		off, err := s.DeferRunning(ctx, run(t, 5), "The member is busy.")
		testOK(t, "putting a reply off", err)
		snapshot(t)
		testDeep(t, "the tasks whose outcome the log does not tell, with one put off", owed(t), []string{ident(5).Task})
		testTell(t, s, found, "ddeferred:5:g1", Deferral{Coordinates: wait.Coordinates(), Seen: first.Seq, Generation: 1,
			Reason: "The member is busy."})
		snapshot(t)
		testTrue(t, "the log tells of a task put off at the try it was put off at", published(t, off))
		testDeep(t, "the tasks whose outcome the log does not tell, once it tells of the one put off", owed(t), []string{})
		testTrue(t, "a room whose task waits on the user has nothing to do", !due(t))
		_, err = s.RequeueDeferred(ctx, ident(5), binding, 1, 0)
		testOK(t, "trying the reply that was put off again", err)
		again, err := s.DeferRunning(ctx, run(t, 5), "The member is still busy.")
		testOK(t, "putting the reply off a second time", err)
		testTrue(t, "the log does not tell of a task put off at a later try", !published(t, again))
		testDeep(t, "the tasks whose outcome the log does not tell, with one put off again", owed(t), []string{ident(5).Task})
		testTrue(t, "a room with a task put off that the log does not tell of has something to do", due(t))
		dropped, err := s.Cancel(ctx, ident(5), "stop-5", 0)
		testOK(t, "cancelling the reply that was put off", err)
		testTell(t, s, found, "dterminal:5", Cancellation{Coordinates: wait.Coordinates(), Seen: first.Seq, Reason: "stopped"})
		said = append(said, "dterminal:2", "dterminal:3", "dterminal:4", "ddeferred:5:g1", "dterminal:5")
		shot := snapshot(t)
		testDeep(t, "the events of the discussion with every way a reply ends", testIDs(shot.Events), said)
		testSame(t, "the newest event the member that passed read", shot.Watermarks["bob"], first.Seq)
		testSame(t, "the newest event the member that replied read, after it failed later", shot.Watermarks["ann"], replied)
		testTrue(t, "the log tells of the task that was cancelled", published(t, dropped))
		testDeep(t, "the tasks whose outcome the log does not tell, at the end", owed(t), []string{})
		testTrue(t, "a room with every outcome written and read has nothing to do", !due(t))
	})
	t.Run("a discussion at rest is read no more", func(t *testing.T) {
		rest := testTell(t, s, found, "dactivity:1", Activity{Discussion: first.ID, Thread: "main", Status: ActivitySettled,
			Reason: "silent_round"})
		shot := snapshot(t)
		testSame(t, "how far the index read", shot.Through, rest.Seq)
		testSame(t, "the thread once the discussion rests", shot.Thread, "")
		testSame(t, "the events once the discussion rests", len(shot.Events), 0)
		pause, err := s.Pause(ctx, "talk", "")
		testOK(t, "reading how the discussion that came to rest last stands", err)
		testDeep(t, "how a discussion that settled stands", pause, Pause{Discussion: first.ID, Thread: "main", Latest: rest.Seq})
	})
	t.Run("the next message brings what was said before it", func(t *testing.T) {
		second = testSay(t, s, found, "m2", "And now?")
		said = append(said, second.ID)
		shot := snapshot(t)
		testSame(t, "the thread of the next discussion", shot.Thread, "main")
		testDeep(t, "the events of the next discussion, with what was said before", testIDs(shot.Events), said)
		testSame(t, "what a member read before, kept for the next discussion", shot.Watermarks["ann"], replied)
	})
	t.Run("a discussion that paused goes on when the user lets it", func(t *testing.T) {
		bounded := testTell(t, s, found, "dactivity:2", Activity{Discussion: second.ID, Thread: "main", Status: ActivityBounded,
			Reason: "max_rounds"})
		testSame(t, "the thread once the discussion paused", snapshot(t).Thread, "")
		pause, err := s.Pause(ctx, "talk", "")
		testOK(t, "reading how a discussion that paused stands", err)
		testDeep(t, "how a discussion that paused stands", pause, Pause{Discussion: second.ID, Thread: "main", Paused: true, Latest: bounded.Seq})
		older, err := s.Pause(ctx, "talk", first.ID)
		testOK(t, "reading how an earlier discussion stands", err)
		testTrue(t, "an earlier discussion that settled is not paused", older.Discussion == first.ID && !older.Paused)
		_, err = s.Pause(ctx, "talk", "never-said")
		testRefused(t, "reading how a discussion that never was stands", err, ErrInvalid)
		_, err = s.Pause(ctx, "talk", "dmessage:1")
		testRefused(t, "reading how an event that started no discussion stands", err, ErrInvalid)
		_, err = s.Pause(ctx, "nowhere", "")
		testRefused(t, "reading a discussion of a room that is not there", err, ErrNoRoom)
		goOn := Draft{Binding: binding, ID: "dcontinue:2:1", Payload: Continuation{Discussion: second.ID, Thread: "main", Grant: 1},
			After: pause.Latest - 1, Fenced: true}
		_, _, err = s.Append(ctx, goOn)
		testRefused(t, "letting a discussion go on from a log that moved on", err, ErrChanged)
		goOn.After = pause.Latest
		_, _, err = s.Append(ctx, goOn)
		testOK(t, "letting a discussion that paused go on", err)
		shot := snapshot(t)
		testSame(t, "the thread of a discussion that goes on", shot.Thread, "main")
		testDeep(t, "the events of a discussion that goes on", testIDs(shot.Events), append(slices.Clone(said), "dcontinue:2:1"))
		pause, err = s.Pause(ctx, "talk", second.ID)
		testOK(t, "reading how a discussion that goes on stands", err)
		testTrue(t, "a discussion that goes on is not paused and was let go on once", !pause.Paused && pause.Grants == 1)
		testTell(t, s, found, "dactivity:2:c1", Activity{Discussion: second.ID, Thread: "main", Status: ActivityBounded,
			Reason: "max_messages"})
		pause, err = s.Pause(ctx, "talk", "")
		testOK(t, "reading how a discussion that paused again stands", err)
		testTrue(t, "a discussion that paused again is paused and was let go on once", pause.Discussion == second.ID && pause.Paused &&
			pause.Grants == 1)
	})
	t.Run("a newer message takes the thread, and a stop ends what came before it", func(t *testing.T) {
		third := testSay(t, s, found, "m3", "Never mind.")
		pause, err := s.Pause(ctx, "talk", second.ID)
		testOK(t, "reading how a discussion a newer message replaced stands", err)
		testTrue(t, "a discussion a newer message replaced is not paused", !pause.Paused)
		testTell(t, s, found, "dcontinue:2:2", Continuation{Discussion: second.ID, Thread: "main", Grant: 2})
		ids := testIDs(snapshot(t).Events)
		if len(ids) == 0 || ids[len(ids)-1] != third.ID || slices.Contains(ids, "dcontinue:2:2") {
			t.Errorf("the events once a replaced discussion is let go on: expected the newer message last and nothing of the older, got %v", ids)
		}
		stop, _, err := s.Stop(ctx, binding, "stop-all")
		testOK(t, "stopping the work of the room", err)
		shot := snapshot(t)
		testSame(t, "the newest stop of the room", shot.Stopped, stop.Seq)
		testSame(t, "the thread once the work of the room was stopped", shot.Thread, "")
		testSame(t, "the events once the work of the room was stopped", len(shot.Events), 0)
		fourth := testSay(t, s, found, "m4", "Start over.")
		testTell(t, s, found, "prepare-stalled:1", Outage{Error: "Members could not be woken: no model answers.", Reason: "prepare_failed"})
		shot = snapshot(t)
		ids = testIDs(shot.Events)
		testSame(t, "the thread of a message after a stop", shot.Thread, "main")
		testSame(t, "the newest stop of the room, kept", shot.Stopped, stop.Seq)
		if len(ids) == 0 || ids[len(ids)-1] != fourth.ID {
			t.Errorf("the events of a message after a stop: expected the message last, got %v", ids)
		}
	})
	t.Run("a thread keeps its last messages, and a task is read back from the ones it was made from", func(t *testing.T) {
		var more []Event
		for i := range 30 {
			more = append(more, testSay(t, s, found, fmt.Sprintf("more-%d", i), "More."))
		}
		testDeep(t, "the events of a thread of many messages", testIDs(snapshot(t).Events), testIDs(more[len(more)-transcriptKept:]))
		work := Work{Member: "bob", Discussion: more[27].ID, Source: more[27].Seq, Round: 7, Prompt: "Answer the room.",
			Input: Input{Watermark: more[26].Seq, Seqs: []int64{more[27].Seq, more[28].Seq}}, Seen: more[28].Seq}
		task, err := s.Admit(ctx, ident(7), work, testLatest(t, s, found.ID))
		testOK(t, "queueing a reply handed two messages", err)
		made, err := s.TaskEvents(ctx, task)
		testOK(t, "reading what a task handed two messages was made from", err)
		testDeep(t, "the message answered, the messages handed and the newest of the thread", testIDs(made), testIDs(more[27:]))
	})
}

// How the bytes of a png begin, with a few bytes after them
var testPNG = append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 16)...)

// A moment a minute ago as the file keeps times, which a row set to it is past
func testPast() int64 {
	return time.Now().Add(-time.Minute).UnixMilli()
}

// The bytes kept as a file of the room under the upload id
func testPut(t *testing.T, s *Store, room, id, name string, data []byte) File {
	t.Helper()
	kept, err := s.Put(t.Context(), Upload{Room: room, ID: id, Name: name, Data: data})
	testOK(t, "keeping the file "+name+" under the upload "+id, err)
	return kept
}

// What the file of the rooms holds of a file: how it stands, the event it is bound to, the blob of its bytes, and when it goes
func testRow(t *testing.T, s *Store, id string) (state, event, blob string, expires sql.NullInt64) {
	t.Helper()
	var bound sql.NullString
	testOK(t, "reading the row of the file "+id, s.read(t.Context(), func(q sqlitex.Querier) error {
		return q.QueryRowContext(t.Context(), `SELECT state, event_id, blob_id, expires_at FROM attachments WHERE id = ?`, id).Scan(&state,
			&bound, &blob, &expires)
	}))
	return state, bound.String, blob, expires
}

// Whether a row goes the length given from now, a minute either way
func testGoes(expires sql.NullInt64, length time.Duration) bool {
	off := time.UnixMilli(expires.Int64).Sub(time.Now().Add(length))
	return expires.Valid && off > -time.Minute && off < time.Minute
}

// Whether the bytes of the blob are on the disk
func testOnDisk(s *Store, blob string) bool {
	_, err := os.Stat(s.blobPath(blob))
	return err == nil
}

// testSend sends a user message that lists the files the way the service does: it binds the files to the message event, then writes the
// event
func testSend(t *testing.T, s *Store, in Room, client string, files ...File) Event {
	t.Helper()
	id, err := UserEventID(client)
	testOK(t, "making the id of the message "+client, err)
	ids := make([]string, len(files))
	for i, file := range files {
		ids[i] = file.ID
	}
	_, err = s.Commit(t.Context(), Commit{Room: in.ID, Event: id, Files: ids, Shown: true})
	testOK(t, "binding the files of the message "+client, err)
	said, _, err := s.Append(t.Context(), Draft{Binding: in.Binding(), ID: id, Payload: Message{Thread: "main", Text: "See the files.",
		Files: files}})
	testOK(t, "sending the message "+client, err)
	return said
}

// Rows of files written straight into the file, for the counts no test uploads: so many files of one byte in the room, kept for good as
// part of a message, their ids and upload ids told apart by the tag, eight hex digits, and their bytes those of the blob
func testBulk(t *testing.T, s *Store, room, tag, blob string, n int) {
	t.Helper()
	testExec(t, s, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?) INSERT INTO attachments (id, upload_id, `+
		`room_id, event_id, kind, name, size, mime, sha256, blob_id, recipients, shown, state, created_at, updated_at, expires_at) SELECT `+
		`'att_' || ? || printf('%024x', i), 'bulk-' || ? || '-' || i, ?, 'bulk', 'file', 'bulk.txt', 1, 'text/plain', 'none', ?, '[]', 0, `+
		`'committed', 0, 0, NULL FROM n`, n, tag, tag, room, blob)
}

// A file is told by its bytes and kept once under the id it was uploaded with, within what a room and every room together keep. Bound to
// the message that will list it and let go when that is not written. And read by whom it is for, whole and checked against the digest it
// was kept with
func TestTheFilesOfRooms(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	found := testRoom(t, s, "files")
	testRoom(t, s, "other")
	notes := []byte("Notes of the room.\n")
	size := int64(len(notes))
	t.Run("what a file is, is told by its bytes, then by what it was said to be and by its name", func(t *testing.T) {
		bitmap := append([]byte("BM\x1a\x00\x00\x00\x00\x00\x00\x00"), make([]byte, 16)...)
		for _, begun := range []struct{ data, want string }{
			{string(testPNG), "image/png"}, {"\xff\xd8\xff\xe0", "image/jpeg"}, {"GIF87a..", "image/gif"}, {"GIF89a..", "image/gif"},
			{"RIFF\x10\x00\x00\x00WEBPVP8 ", "image/webp"}, {string(bitmap), "image/bmp"},
			{"BMW drives on the left, as everyone here knows.", "text/plain"}, {"%PDF-1.7\n", "application/pdf"},
			{"PK\x03\x04..", "application/zip"}, {"PK\x05\x06..", "application/zip"}, {"\x1f\x8b\x08", "application/gzip"},
			{"plain words", "text/plain"}, {"\x00\x01\x02", "application/octet-stream"}, {"\xff\xfe", "application/octet-stream"},
		} {
			testSame(t, fmt.Sprintf("what the bytes %q are", begun.data), sniff([]byte(begun.data)), begun.want)
		}
		for _, file := range []struct{ name, claimed, data, kind, media string }{
			{"pic.txt", "text/plain", string(testPNG), FileImage, "image/png"},
			{"doc", "", "%PDF-1.7\n", FilePDF, "application/pdf"},
			{"notes.json", "", "{}", FileOther, "application/json"},
			{"notes", "Application/JSON; charset=utf-8", "{}", FileOther, "application/json"},
			{"notes", "image/png", "plain words", FileOther, "text/plain"},
			{"pic.png", "", "plain words", FileOther, "text/plain"},
			{"doc.pdf", "application/pdf", "plain words", FileOther, "text/plain"},
			{"page.html", "text/plain", "\x00\x01\x02", FileOther, "application/octet-stream"},
			{"data", "application/octet-stream", "PK\x03\x04..", FileOther, "application/zip"},
			{"data", "not a type", "plain words", FileOther, "text/plain"},
			{"data", "application/x-tar", "\x00\x01\x02", FileOther, "application/x-tar"},
		} {
			kind, media := classify(file.name, file.claimed, []byte(file.data))
			testSame(t, fmt.Sprintf("the kind of %s said to be %q", file.name, file.claimed), kind, file.kind)
			testSame(t, fmt.Sprintf("the type of %s said to be %q", file.name, file.claimed), media, file.media)
		}
		for said, want := range map[string]string{"  Text/HTML; charset=utf-8 ": "text/html", "text/plain; charset": "text/plain", "": "",
			"nonsense": "", "a/" + strings.Repeat("b", 200): ""} {
			testSame(t, fmt.Sprintf("the media type %q names", said), mediaType(said), want)
		}
		long := strings.Repeat("n", 300)
		for given, want := range map[string]string{"dir/sub\\notes.txt": "notes.txt", "  spaced.txt  ": "spaced.txt", "a\tb\nc.txt": "a_b_c.txt",
			"": "file", "dir/": "file", "..": "file", ".": "file", "\xffname.txt": "_name.txt", long + ".txt": long[:251] + ".txt",
			long + "." + strings.Repeat("e", 30): long[:255]} {
			testSame(t, fmt.Sprintf("the name the file %q is kept under", given), bareName(given), want)
		}
	})
	t.Run("a file is kept once under the id it was uploaded with", func(t *testing.T) {
		kept, err := s.Put(ctx, Upload{Room: "files", ID: "up-1", Name: "dir/notes.txt", Data: notes})
		testOK(t, "keeping a file", err)
		testTrue(t, "a file kept is given an id of the room's own", fileID.MatchString(kept.ID))
		testDeep(t, "the file as the room keeps it", kept, File{ID: kept.ID, Kind: FileOther, Name: "notes.txt", Size: size, Mime: "text/plain"})
		state, event, blob, expires := testRow(t, s, kept.ID)
		testTrue(t, "a file just kept is uploaded, bound to no message, and goes in an hour", state == "uploaded" && event == "" &&
			testGoes(expires, UploadTTL))
		data, err := os.ReadFile(s.blobPath(blob))
		testOK(t, "reading the bytes kept of a file from the disk", err)
		testSame(t, "the bytes kept of a file", string(data), string(notes))
		again, err := s.Put(ctx, Upload{Room: "files", ID: "up-1", Name: "dir/notes.txt", Data: notes})
		testOK(t, "keeping the same bytes again under the same upload", err)
		testDeep(t, "the same bytes kept again under the same upload", again, kept)
		testSame(t, "the files of the room after the same upload twice", testValue[int64](t, s,
			`SELECT COUNT(*) FROM attachments WHERE room_id = 'files'`), 1)
		_, err = s.Put(ctx, Upload{Room: "files", ID: "up-1", Name: "dir/notes.txt", Data: []byte("Other notes.\n")})
		testRefused(t, "keeping other bytes under an upload that holds a file", err, ErrFileTaken)
		testRefused(t, "an upload that is taken is a refusal of a file", err, ErrFile)
		twin := testPut(t, s, "files", "up-2", "notes.txt", notes)
		_, _, shared, _ := testRow(t, s, twin.ID)
		testTrue(t, "the same bytes under another upload are another file of the same bytes", twin.ID != kept.ID && shared == blob)
		testSame(t, "the files that list bytes kept twice", testValue[int64](t, s, `SELECT refs FROM blobs WHERE id = ?`, blob), 2)
		testSame(t, "the bytes kept of two files of the same bytes", testValue[int64](t, s, `SELECT COUNT(*) FROM blobs`), 1)
		picture, err := s.Put(ctx, Upload{Room: "files", Name: "pic.txt", Mime: "text/plain", Data: testPNG})
		testOK(t, "keeping a picture said to be text, under no upload id", err)
		testTrue(t, "a picture said to be text is kept as the picture its bytes are", picture.Kind == FileImage && picture.Mime == "image/png")
		upload := testValue[string](t, s, `SELECT upload_id FROM attachments WHERE id = ?`, picture.ID)
		if !regexp.MustCompile(`^upload-[0-9a-f]{32}$`).MatchString(upload) {
			t.Errorf("the id an upload with none is given: expected upload- and 32 hex digits, got %q", upload)
		}
		testExec(t, s, `UPDATE attachments SET expires_at = ? WHERE id = ?`, testPast(), twin.ID)
		freed := testPut(t, s, "files", "up-2", "notes.txt", []byte("Notes of another day.\n"))
		testTrue(t, "an upload whose file is past its time takes another file", freed.ID != twin.ID)
		testSame(t, "the file past its time once its upload took another", testValue[int64](t, s,
			`SELECT COUNT(*) FROM attachments WHERE id = ?`, twin.ID), 0)
		testSame(t, "the files that list the bytes once one of two went", testValue[int64](t, s, `SELECT refs FROM blobs WHERE id = ?`, blob), 1)
		_, err = s.Put(ctx, Upload{Room: "files", ID: "up-e", Name: "empty.txt"})
		testRefused(t, "keeping a file of no bytes", err, ErrFile)
		_, err = s.Put(ctx, Upload{Room: "files", ID: "up-big", Name: "big.bin", Data: make([]byte, MaxFileBytes+1)})
		testRefused(t, "keeping a file of a byte more than one file takes", err, ErrFile)
		_, err = s.Put(ctx, Upload{Room: "files", ID: "bad id", Name: "notes.txt", Data: notes})
		testRefused(t, "keeping a file under an upload id with a space in it", err, ErrInvalid)
		_, err = s.Put(ctx, Upload{Room: "bad room", ID: "up-3", Name: "notes.txt", Data: notes})
		testRefused(t, "keeping a file in a room whose id has a space in it", err, ErrInvalid)
		_, err = s.Put(ctx, Upload{Room: "nowhere", ID: "up-3", Name: "notes.txt", Data: notes})
		testRefused(t, "keeping a file in a room that is not there", err, ErrNoRoom)
	})
	t.Run("files are bound to the message that will list them, and let go when it is not written", func(t *testing.T) {
		a := testPut(t, s, "files", "c-1", "a.txt", []byte("file a"))
		b := testPut(t, s, "files", "c-2", "b.txt", []byte("file b"))
		first := Commit{Room: "files", Event: "user:e1", Files: []string{a.ID, b.ID}, Shown: true}
		bound, err := s.Commit(ctx, first)
		testOK(t, "binding two files to a message", err)
		testDeep(t, "the files bound to a message, in its order", bound, []File{a, b})
		state, event, _, expires := testRow(t, s, a.ID)
		testTrue(t, "a file bound to a message is committed to it and held an hour", state == "committed" && event == "user:e1" &&
			testGoes(expires, UploadTTL))
		testSame(t, "the members a file bound for every member is for", testValue[string](t, s,
			`SELECT recipients FROM attachments WHERE id = ?`, a.ID), `["ann","bob"]`)
		testSame(t, "whether a file of a message is shown to whoever reads the room", testValue[int64](t, s,
			`SELECT shown FROM attachments WHERE id = ?`, a.ID), 1)
		again, err := s.Commit(ctx, first)
		testOK(t, "binding the same files to the same message again", err)
		testDeep(t, "the files bound to a message again", again, bound)
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e2", Files: []string{a.ID}, Shown: true})
		testRefused(t, "binding to a message a file bound to another", err, ErrFileTaken)
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e1", Files: []string{a.ID}, To: []string{"bob"}, Shown: true})
		testRefused(t, "binding a file again for other members", err, ErrFileTaken)
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e1", Files: []string{a.ID}})
		testRefused(t, "binding a file again as one not shown", err, ErrFileTaken)
		theirs := testPut(t, s, "other", "c-3", "theirs.txt", []byte("theirs"))
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e3", Files: []string{theirs.ID}, Shown: true})
		testRefused(t, "binding the file of another room", err, ErrNoFile)
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e3", Files: []string{"att_" + strings.Repeat("0", 32)}, Shown: true})
		testRefused(t, "binding a file the room never kept", err, ErrNoFile)
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e3", Files: []string{"notes"}, Shown: true})
		testRefused(t, "binding a file by an id the room gave no file", err, ErrFile)
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e3", Files: []string{b.ID, b.ID}, Shown: true})
		testRefused(t, "binding a file twice to one message", err, ErrFile)
		var nine []string
		for i := range MaxMessageFiles + 1 {
			nine = append(nine, fmt.Sprintf("att_%032x", i))
		}
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e3", Files: nine, Shown: true})
		testRefused(t, "binding a file more than one message carries", err, ErrFile)
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e3", Files: []string{b.ID}, To: []string{"ann", "ann"}})
		testRefused(t, "binding a file for a member named twice", err, ErrInvalid)
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e3", Files: []string{theirs.ID}, To: []string{"zed"}})
		testRefused(t, "binding a file for a member the room does not seat", err, ErrInvalid)
		_, err = s.Commit(ctx, Commit{Room: "bad room", Event: "user:e3", Files: []string{b.ID}})
		testRefused(t, "binding a file in a room whose id has a space in it", err, ErrInvalid)
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "bad event", Files: []string{b.ID}})
		testRefused(t, "binding a file to an event whose id has a space in it", err, ErrInvalid)
		_, err = s.Commit(ctx, Commit{Room: "nowhere", Event: "user:e3", Files: []string{b.ID}})
		testRefused(t, "binding a file in a room that is not there", err, ErrNoRoom)
		none, err := s.Commit(ctx, Commit{Room: "files", Event: "user:e4"})
		testOK(t, "binding no file", err)
		testSame(t, "the files bound when none was named", len(none), 0)
		late := testPut(t, s, "files", "c-4", "late.txt", []byte("late"))
		testExec(t, s, `UPDATE attachments SET expires_at = ? WHERE id IN (?, ?)`, testPast(), late.ID, a.ID)
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e3", Files: []string{late.ID}, Shown: true})
		testRefused(t, "binding a file not sent within an hour of its upload", err, ErrNoFile)
		_, err = s.Commit(ctx, first)
		testOK(t, "binding again a file whose hold for its message ran out", err)
		_, _, _, expires = testRow(t, s, a.ID)
		testTrue(t, "a file bound again once its hold ran out is held an hour again", testGoes(expires, UploadTTL))
		one := testPut(t, s, "files", "c-5", "one.txt", []byte(strings.Repeat("a", 13_000_000)))
		two := testPut(t, s, "files", "c-6", "two.txt", []byte(strings.Repeat("b", 13_000_000)))
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e5", Files: []string{one.ID, two.ID}, Shown: true})
		testRefused(t, "binding files that take more together than one message carries", err, ErrFile)
		hurt := testPut(t, s, "files", "c-7", "hurt.txt", []byte("hurt"))
		_, _, blob, _ := testRow(t, s, hurt.ID)
		testOK(t, "changing the bytes kept of a file on the disk", os.WriteFile(s.blobPath(blob), []byte("harm"), 0o600))
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e6", Files: []string{hurt.ID}, Shown: true})
		testRefused(t, "binding a file whose bytes changed on the disk", err, ErrDamaged)
		released, err := s.Abort(ctx, "files", "user:e1", []string{a.ID, b.ID})
		testOK(t, "letting go of the files of a message that was not written", err)
		testSame(t, "the files let go of a message that was not written", released, 2)
		state, event, _, expires = testRow(t, s, a.ID)
		testTrue(t, "a file let go is uploaded again, bound to no message, for an hour more", state == "uploaded" && event == "" &&
			testGoes(expires, UploadTTL))
		testSame(t, "the members a file let go is for", testValue[string](t, s, `SELECT recipients FROM attachments WHERE id = ?`, a.ID), "[]")
		released, err = s.Abort(ctx, "files", "user:e1", []string{a.ID, b.ID})
		testOK(t, "letting go of the same files again", err)
		testSame(t, "the files let go the second time", released, 0)
		said := testSend(t, s, found, "with-a", a)
		released, err = s.Abort(ctx, "files", said.ID, []string{a.ID})
		testOK(t, "letting go of a file its message lists in the log", err)
		testSame(t, "the files let go of a message that was written", released, 0)
		state, event, _, expires = testRow(t, s, a.ID)
		testTrue(t, "a file its written message lists stays kept for good", state == "committed" && event == said.ID && !expires.Valid)
		released, err = s.Abort(ctx, "files", "user:e1", nil)
		testOK(t, "letting go of no file", err)
		testSame(t, "the files let go when none was named", released, 0)
		_, err = s.Abort(ctx, "files", "user:e1", []string{"notes"})
		testRefused(t, "letting go of a file by an id the room gave no file", err, ErrFile)
		_, err = s.Abort(ctx, "bad room", "user:e1", []string{a.ID})
		testRefused(t, "letting go of a file in a room whose id has a space in it", err, ErrInvalid)
		_, err = s.Abort(ctx, "files", "bad event", []string{a.ID})
		testRefused(t, "letting go of a file of an event whose id has a space in it", err, ErrInvalid)
	})
	t.Run("a file is read by whom it is for, whole or in part, and checked each time", func(t *testing.T) {
		digits := []byte("0123456789")
		shown := testPut(t, s, "files", "f-1", "digits.txt", digits)
		_, _, err := s.File(ctx, "files", shown.ID, "")
		testRefused(t, "reading a file that is part of no message", err, ErrNoFile)
		said := testSend(t, s, found, "with-digits", shown)
		state, _, blob, expires := testRow(t, s, shown.ID)
		testTrue(t, "a file is kept for good as the message that lists it is written", state == "committed" && !expires.Valid)
		file, event, err := s.File(ctx, "files", shown.ID, "")
		testOK(t, "reading a file of a message as whoever reads the room", err)
		testDeep(t, "a file of a message as the room keeps it", file, shown)
		testSame(t, "the event a file of a message is part of", event, said.ID)
		file, data, err := s.Fetch(ctx, "files", shown.ID, "")
		testOK(t, "reading the bytes of a file as whoever reads the room", err)
		testTrue(t, "the bytes of a file as whoever reads the room is given them", file == shown && string(data) == string(digits))
		_, data, err = s.Fetch(ctx, "files", shown.ID, "bob")
		testOK(t, "reading the bytes of a file of a message as a member", err)
		testSame(t, "the bytes of a file as a member is given them", string(data), string(digits))
		for _, part := range []struct {
			offset, length int64
			want           string
		}{{0, 4, "0123"}, {8, 100, "89"}, {9, 1, "9"}, {0, 10, "0123456789"}, {3, 3, "345"}} {
			_, data, err = s.FetchRange(ctx, "files", shown.ID, "", part.offset, part.length)
			testOK(t, fmt.Sprintf("reading %d bytes of a file from byte %d", part.length, part.offset), err)
			testSame(t, fmt.Sprintf("the %d bytes of a file from byte %d", part.length, part.offset), string(data), part.want)
		}
		_, _, err = s.FetchRange(ctx, "files", shown.ID, "", 10, 1)
		testRefused(t, "reading a part of a file from its end on", err, ErrInvalid)
		_, _, err = s.FetchRange(ctx, "files", shown.ID, "", -1, 1)
		testRefused(t, "reading a part of a file from before its start", err, ErrInvalid)
		_, _, err = s.FetchRange(ctx, "files", shown.ID, "", 0, 0)
		testRefused(t, "reading a part of a file of no bytes", err, ErrInvalid)
		private := testPut(t, s, "files", "f-2", "private.txt", []byte("for ann"))
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "dmessage:private", Files: []string{private.ID}, To: []string{"ann"}, Shown: true})
		testOK(t, "binding the file of a reply for one member", err)
		_, _, err = s.File(ctx, "files", private.ID, "ann")
		testRefused(t, "reading the file of a reply that is not in the log yet", err, ErrNoFile)
		testTell(t, s, found, "dmessage:private", Reply{Coordinates: Coordinates{Discussion: said.ID, Thread: "main", Member: "bob",
			Task: "dtask:private", Turn: "turn-private"}, Text: "For you.", Files: []File{private}, To: []string{"ann"}})
		_, _, _, expires = testRow(t, s, private.ID)
		testTrue(t, "the file of a reply is kept for good as the reply is written", !expires.Valid)
		_, data, err = s.Fetch(ctx, "files", private.ID, "ann")
		testOK(t, "reading the file of a reply as the member it is for", err)
		testSame(t, "the bytes of the file of a reply", string(data), "for ann")
		_, _, err = s.Fetch(ctx, "files", private.ID, "bob")
		testRefused(t, "reading a file as a member it is not for", err, ErrNoFile)
		_, _, err = s.Fetch(ctx, "files", private.ID, "")
		testOK(t, "reading the file of a reply as whoever reads the room", err)
		quiet := testPut(t, s, "files", "f-3", "quiet.txt", []byte("quiet"))
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "dmessage:quiet", Files: []string{quiet.ID}, To: []string{"bob"}})
		testOK(t, "binding a file that is not shown, for one member", err)
		_, _, err = s.File(ctx, "files", quiet.ID, "")
		testRefused(t, "reading as whoever reads the room a file that is not shown", err, ErrNoFile)
		_, data, err = s.Fetch(ctx, "files", quiet.ID, "bob")
		testOK(t, "reading a file that is not shown as the member it is for", err)
		testSame(t, "the bytes of a file that is not shown", string(data), "quiet")
		_, _, err = s.Fetch(ctx, "files", quiet.ID, "ann")
		testRefused(t, "reading a file that is not shown as another member", err, ErrNoFile)
		testOK(t, "changing the bytes kept of a file on the disk", os.WriteFile(s.blobPath(blob), []byte("9876543210"), 0o600))
		_, _, err = s.Fetch(ctx, "files", shown.ID, "")
		testRefused(t, "reading a file whose bytes changed on the disk", err, ErrDamaged)
		testRefused(t, "a damaged file is a refusal of a file", err, ErrFile)
		_, _, err = s.FetchRange(ctx, "files", shown.ID, "", 0, 4)
		testRefused(t, "reading a part of a file whose bytes changed on the disk", err, ErrDamaged)
		testOK(t, "cutting the bytes kept of a file short on the disk", os.WriteFile(s.blobPath(blob), []byte("012"), 0o600))
		_, _, err = s.Fetch(ctx, "files", shown.ID, "bob")
		testRefused(t, "reading a file whose bytes were cut short on the disk", err, ErrDamaged)
		testOK(t, "removing the bytes kept of a file from the disk", os.Remove(s.blobPath(blob)))
		_, _, err = s.Fetch(ctx, "files", shown.ID, "")
		testRefused(t, "reading a file whose bytes are gone from the disk", err, ErrDamaged)
		mended := testPut(t, s, "files", "f-1", "digits.txt", digits)
		testDeep(t, "the file its upload gives again once its bytes were gone", mended, shown)
		_, data, err = s.Fetch(ctx, "files", shown.ID, "")
		testOK(t, "reading a file whose bytes the same upload wrote again", err)
		testSame(t, "the bytes of a file written again from its upload", string(data), string(digits))
		_, _, err = s.Fetch(ctx, "files", "notes", "")
		testRefused(t, "reading a file by an id the room gave no file", err, ErrFile)
		_, _, err = s.Fetch(ctx, "files", "att_"+strings.Repeat("0", 32), "")
		testRefused(t, "reading a file the room never kept", err, ErrNoFile)
		_, _, err = s.Fetch(ctx, "files", shown.ID, "bad member")
		testRefused(t, "reading a file as a member whose id has a space in it", err, ErrInvalid)
		_, _, err = s.Fetch(ctx, "bad room", shown.ID, "")
		testRefused(t, "reading a file of a room whose id has a space in it", err, ErrInvalid)
		_, _, err = s.Fetch(ctx, "other", shown.ID, "")
		testRefused(t, "reading the file of one room in another", err, ErrNoFile)
		_, _, err = s.Fetch(ctx, "nowhere", shown.ID, "")
		testRefused(t, "reading a file of a room that is not there", err, ErrNoFile)
	})
	t.Run("a room, the files it holds to be sent, and every room together keep so much and no more", func(t *testing.T) {
		testRoom(t, s, "full")
		for i := range maxUploads {
			testPut(t, s, "full", fmt.Sprintf("w-%d", i), "waiting.txt", notes)
		}
		_, err := s.Put(ctx, Upload{Room: "full", ID: "w-over", Name: "waiting.txt", Data: notes})
		testRefused(t, "keeping one file more than a room holds to be sent", err, ErrQuota)
		testRefused(t, "a room that is full is a refusal of a file", err, ErrFile)
		w0 := testValue[string](t, s, `SELECT id FROM attachments WHERE room_id = 'full' AND upload_id = 'w-0'`)
		w1 := testValue[string](t, s, `SELECT id FROM attachments WHERE room_id = 'full' AND upload_id = 'w-1'`)
		_, _, blob, _ := testRow(t, s, w0)
		testExec(t, s, `DELETE FROM attachments WHERE room_id = 'full' AND upload_id NOT IN ('w-0', 'w-1')`)
		testExec(t, s, `UPDATE attachments SET size = ? WHERE id = ?`, int64(maxUploadBytes)-2*size, w0)
		testPut(t, s, "full", "w-fits", "waiting.txt", notes)
		_, err = s.Put(ctx, Upload{Room: "full", ID: "w-heavy", Name: "waiting.txt", Data: notes})
		testRefused(t, "keeping a byte more than a room holds to be sent", err, ErrQuota)
		testExec(t, s, `UPDATE attachments SET size = ?, state = 'committed', event_id = 'user:kept', expires_at = NULL WHERE id = ?`,
			int64(maxRoomFileBytes), w0)
		_, err = s.Commit(ctx, Commit{Room: "full", Event: "user:q1", Files: []string{w1}, Shown: true})
		testRefused(t, "binding a file to a message in a room whose files take all a room keeps", err, ErrQuota)
		_, err = s.Put(ctx, Upload{Room: "full", ID: "w-heavy", Name: "waiting.txt", Data: notes})
		testRefused(t, "keeping a file in a room whose files take all a room keeps", err, ErrQuota)
		testExec(t, s, `UPDATE attachments SET size = ? WHERE id = ?`, int64(maxRoomFileBytes)-3*size, w0)
		testPut(t, s, "full", "w-edge", "waiting.txt", notes)
		_, err = s.Put(ctx, Upload{Room: "full", ID: "w-heavy", Name: "waiting.txt", Data: notes})
		testRefused(t, "keeping a byte more than a room keeps", err, ErrQuota)
		testExec(t, s, `DELETE FROM attachments WHERE room_id = 'full' AND upload_id NOT IN ('w-0', 'w-1')`)
		testExec(t, s, `UPDATE attachments SET size = 1 WHERE id = ?`, w0)
		testBulk(t, s, "full", "aaaaaaaa", blob, maxRoomFiles-3)
		last := testPut(t, s, "full", "w-last", "waiting.txt", notes)
		_, err = s.Put(ctx, Upload{Room: "full", ID: "w-more", Name: "waiting.txt", Data: notes})
		testRefused(t, "keeping one file more than a room keeps", err, ErrQuota)
		testExec(t, s, `UPDATE attachments SET state = 'committed', event_id = 'user:kept', expires_at = NULL WHERE id = ?`, last.ID)
		testBulk(t, s, "full", "bbbbbbbb", blob, 1)
		_, err = s.Commit(ctx, Commit{Room: "full", Event: "user:q1", Files: []string{w1}, Shown: true})
		testRefused(t, "binding a file to a message in a room that keeps as many files as a room may", err, ErrQuota)
		live := testValue[int64](t, s, `SELECT COUNT(*) FROM attachments WHERE expires_at IS NULL OR expires_at > ?`, time.Now().UnixMilli())
		testBulk(t, s, "other", "cccccccc", blob, int(maxStoreFiles-live-1))
		testPut(t, s, "files", "q-last", "last.txt", notes)
		_, err = s.Put(ctx, Upload{Room: "files", ID: "q-more", Name: "more.txt", Data: notes})
		testRefused(t, "keeping one file more than every room together keeps", err, ErrQuota)
		testExec(t, s, `DELETE FROM attachments WHERE upload_id LIKE 'bulk-%'`)
		_, _, kept, _ := testRow(t, s, w1)
		testExec(t, s, `UPDATE blobs SET size = ? WHERE id = ?`, int64(maxStoreFileBytes), kept)
		_, err = s.Put(ctx, Upload{Room: "files", ID: "q-new", Name: "new.txt", Data: []byte("Bytes no room keeps yet.\n")})
		testRefused(t, "keeping new bytes when every room together keeps all the bytes it may", err, ErrQuota)
		testPut(t, s, "files", "q-same", "same.txt", notes)
		testExec(t, s, `UPDATE blobs SET size = ? WHERE id = ?`, size, kept)
		going := testPut(t, s, "other", "q-going", "going.txt", []byte("Bytes of a file past its time.\n"))
		_, _, gone, _ := testRow(t, s, going.ID)
		testExec(t, s, `UPDATE blobs SET size = ? WHERE id = ?`, int64(maxStoreFileBytes), gone)
		testExec(t, s, `UPDATE attachments SET expires_at = ? WHERE id = ?`, testPast(), going.ID)
		testPut(t, s, "files", "q-new", "new.txt", []byte("Bytes no room keeps yet.\n"))
		testSame(t, "a file past its time once its bytes made room for new ones", testValue[int64](t, s,
			`SELECT COUNT(*) FROM attachments WHERE id = ?`, going.ID), 0)
		testTrue(t, "the bytes of a file that made room are gone from the disk", !testOnDisk(s, gone))
	})
}

// A file bound to a message is kept for good once its message is written, let go when its message came without it or never came, and
// held on while a reply still owes it. One past its time goes with its bytes once nothing else lists them, and the files of a room go
// with the room
func TestFilesAreKeptHeldAndRemoved(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	bind := func(t *testing.T, room, event string, file File) {
		t.Helper()
		_, err := s.Commit(ctx, Commit{Room: room, Event: event, Files: []string{file.ID}, Shown: true})
		testOK(t, "binding the file "+file.Name+" to the event "+event, err)
	}
	expire := func(t *testing.T, files ...File) {
		t.Helper()
		for _, file := range files {
			testExec(t, s, `UPDATE attachments SET expires_at = ? WHERE id = ?`, testPast(), file.ID)
		}
	}
	rows := func(t *testing.T, file File) int64 {
		t.Helper()
		return testValue[int64](t, s, `SELECT COUNT(*) FROM attachments WHERE id = ?`, file.ID)
	}
	t.Run("a bound file is kept, let go or held on by what the log and the replies of its room say", func(t *testing.T) {
		owes := testRoom(t, s, "owes")
		asked := testSay(t, s, owes, "m1", "Share your notes.")
		listed := testPut(t, s, "owes", "r-1", "listed.txt", []byte("listed"))
		testSend(t, s, owes, "with-listed", listed)
		testExec(t, s, `UPDATE attachments SET expires_at = ? WHERE id = ?`, time.Now().Add(time.Minute).UnixMilli(), listed.ID)
		dropped := testPut(t, s, "owes", "r-2", "dropped.txt", []byte("dropped"))
		bare, err := UserEventID("without-dropped")
		testOK(t, "making the id of a message that comes without its file", err)
		bind(t, "owes", bare, dropped)
		_, _, err = s.Append(ctx, Draft{Binding: owes.Binding(), ID: bare, Payload: Message{Thread: "main", Text: "No file after all."}})
		testOK(t, "sending a message without the file bound to it", err)
		late := testPut(t, s, "owes", "r-3", "late.txt", []byte("late"))
		bind(t, "owes", "dmessage:late", late)
		expire(t, late)
		waiting := testPut(t, s, "owes", "r-4", "waiting.txt", []byte("waiting"))
		bind(t, "owes", "dmessage:waiting", waiting)
		changed, err := s.Reconcile(ctx)
		testOK(t, "matching the files with the messages that list them", err)
		testSame(t, "the files a match changed", changed, 3)
		state, _, _, expires := testRow(t, s, listed.ID)
		testTrue(t, "a file its written message lists is kept for good", state == "committed" && !expires.Valid)
		state, event, _, expires := testRow(t, s, dropped.ID)
		testTrue(t, "a file whose message came without it is let go", state == "uploaded" && event == "" && expires.Valid &&
			expires.Int64 <= time.Now().UnixMilli())
		state, _, _, _ = testRow(t, s, late.ID)
		testSame(t, "how a file stands whose message never came within its hour", state, "uploaded")
		state, _, _, expires = testRow(t, s, waiting.ID)
		testTrue(t, "a file within its hour whose message is still to come is left as it is", state == "committed" &&
			testGoes(expires, UploadTTL))
		task := testAdmit(t, s, 1, "ann", asked)
		lease, err := s.Acquire(ctx, owes.Binding(), "p1", testHold)
		testOK(t, "taking the lease of the room", err)
		attempt, err := s.Start(ctx, task.Identity, lease, 0)
		testOK(t, "starting a reply", err)
		owed := testPut(t, s, "owes", "r-5", "owed.txt", []byte("owed"))
		bind(t, "owes", "dmessage:owed", owed)
		expire(t, owed)
		changed, err = s.Reconcile(ctx)
		testOK(t, "matching the files while a reply of the room runs", err)
		testSame(t, "the files a match changed while a reply runs", changed, 2)
		for _, file := range []File{owed, waiting} {
			state, _, _, expires = testRow(t, s, file.ID)
			testTrue(t, "a bound file is held two hours on while a reply of its room runs: "+file.Name, state == "committed" &&
				testGoes(expires, 2*UploadTTL))
		}
		_, err = s.Settle(ctx, attempt, "settle:1", Settled, Result{Text: "Here.", Files: []File{owed}})
		testOK(t, "ending a reply that lists a file", err)
		expire(t, owed, waiting)
		changed, err = s.Reconcile(ctx)
		testOK(t, "matching the files while the outcome of a reply is not in the log", err)
		testSame(t, "the files a match changed while an outcome is not in the log", changed, 2)
		state, _, _, expires = testRow(t, s, owed.ID)
		testTrue(t, "the file a reply that ended lists is held two hours on until its outcome is in the log", state == "committed" &&
			testGoes(expires, 2*UploadTTL))
		state, _, _, _ = testRow(t, s, waiting.ID)
		testSame(t, "how a file past its hour stands that no reply owes", state, "uploaded")
		expire(t, owed)
		testTell(t, s, owes, "dmessage:owed", Reply{Coordinates: task.Coordinates(), Text: "Here.", Files: []File{owed}})
		_, _, _, expires = testRow(t, s, owed.ID)
		testTrue(t, "a file still kept as its reply is written is kept for good, whatever its time", !expires.Valid)
		changed, err = s.Reconcile(ctx)
		testOK(t, "matching the files once every one is kept or let go", err)
		testSame(t, "the files a match changed once every one is kept or let go", changed, 0)
	})
	t.Run("a file past its time goes with its bytes once nothing else lists them", func(t *testing.T) {
		swept := testRoom(t, s, "swept")
		first, err := s.Sweep(ctx)
		testOK(t, "removing what the room before left past its time", err)
		testSame(t, "the files past their time the room before left", first, 3)
		lone := testPut(t, s, "swept", "s-1", "lone.txt", []byte("lone"))
		one := testPut(t, s, "swept", "s-2", "pair.txt", []byte("pair"))
		two := testPut(t, s, "swept", "s-3", "pair.txt", []byte("pair"))
		kept := testPut(t, s, "swept", "s-4", "kept.txt", []byte("kept"))
		testSend(t, s, swept, "with-kept", kept)
		_, _, alone, _ := testRow(t, s, lone.ID)
		_, _, pair, _ := testRow(t, s, one.ID)
		_, _, held, _ := testRow(t, s, kept.ID)
		expire(t, lone, one)
		folder := s.blobFolder()
		stray, aside := filepath.Join(folder, "blob_"+strings.Repeat("e", 32)), filepath.Join(folder, asidePrefix+"left")
		old, fresh := filepath.Join(folder, stagedPrefix+"old"), filepath.Join(folder, stagedPrefix+"new")
		for _, path := range []string{stray, aside, old, fresh} {
			testOK(t, "leaving a file in the folder of bytes", os.WriteFile(path, []byte("left"), 0o600))
		}
		long := time.Now().Add(-2 * UploadTTL)
		testOK(t, "making a file of bytes on their way in an old one", os.Chtimes(old, long, long))
		unlisted := "blob_" + strings.Repeat("f", 32)
		testExec(t, s, `INSERT INTO blobs (id, sha256, size, refs, created_at) VALUES (?, 'unlisted', 4, 1, 0)`, unlisted)
		testOK(t, "writing unlisted bytes", os.WriteFile(s.blobPath(unlisted), []byte("left"), 0o600))
		testExec(t, s, `UPDATE blobs SET refs = 7 WHERE id = ?`, held)
		removed, err := s.Sweep(ctx)
		testOK(t, "removing the files past their time", err)
		testSame(t, "the files removed: two past their time and one no row knows", removed, 3)
		testTrue(t, "a file past its time is gone, and its bytes with it", rows(t, lone) == 0 && !testOnDisk(s, alone) &&
			testValue[int64](t, s, `SELECT COUNT(*) FROM blobs WHERE id = ?`, alone) == 0)
		testTrue(t, "bytes another file still lists stay as one of two files goes", rows(t, one) == 0 && rows(t, two) == 1 &&
			testOnDisk(s, pair) && testValue[int64](t, s, `SELECT refs FROM blobs WHERE id = ?`, pair) == 1)
		for _, path := range []string{stray, aside, old} {
			if _, err := os.Stat(path); err == nil {
				t.Errorf("what a sweep leaves of the folder of bytes: expected %s to be gone, and it is there", filepath.Base(path))
			}
		}
		if _, err := os.Stat(fresh); err != nil {
			t.Errorf("bytes on their way in for less than an hour: expected them left alone, got %v", err)
		}
		testTrue(t, "unlisted bytes are removed", !testOnDisk(s, unlisted) &&
			testValue[int64](t, s, `SELECT COUNT(*) FROM blobs WHERE id = ?`, unlisted) == 0)
		testSame(t, "the files that list bytes, counted again from the files", testValue[int64](t, s, `SELECT refs FROM blobs WHERE id = ?`,
			held), 1)
		expire(t, two, kept)
		removed, err = s.Sweep(ctx)
		testOK(t, "removing the second of two files of the same bytes", err)
		testSame(t, "the files removed once the second of two is past its time", removed, 1)
		testTrue(t, "bytes go once the last file that lists them went", !testOnDisk(s, pair))
		_, _, _, expires := testRow(t, s, kept.ID)
		testTrue(t, "a file its written message lists is never removed, and is kept for good again", rows(t, kept) == 1 && !expires.Valid &&
			testOnDisk(s, held))
		asked := testSay(t, s, swept, "m1", "Share your notes.")
		task := testAdmit(t, s, 1, "ann", asked)
		lease, err := s.Acquire(ctx, swept.Binding(), "p1", testHold)
		testOK(t, "taking the lease of the room", err)
		_, err = s.Start(ctx, task.Identity, lease, 0)
		testOK(t, "starting a reply", err)
		owed := testPut(t, s, "swept", "s-5", "owed.txt", []byte("owed"))
		bind(t, "swept", "dmessage:owed", owed)
		testRoom(t, s, "plain")
		unsent := testPut(t, s, "plain", "s-6", "unsent.txt", []byte("unsent"))
		bind(t, "plain", "dmessage:unsent", unsent)
		expire(t, owed, unsent)
		removed, err = s.Sweep(ctx)
		testOK(t, "removing files past their time while a reply runs", err)
		testSame(t, "the files removed while a reply of another room runs", removed, 1)
		_, _, _, expires = testRow(t, s, owed.ID)
		testTrue(t, "a file a running reply may still write is held two hours on rather than removed", testGoes(expires, 2*UploadTTL))
		testSame(t, "a bound file past its time that no reply owes and no message lists", rows(t, unsent), 0)
		testBulk(t, s, "plain", "dddddddd", held, sweepBatch+1)
		testExec(t, s, `UPDATE attachments SET state = 'uploaded', event_id = NULL, expires_at = ? WHERE upload_id LIKE 'bulk-%'`, testPast())
		removed, err = s.Sweep(ctx)
		testOK(t, "removing more files past their time than one write takes", err)
		testSame(t, "the files removed over two writes", removed, sweepBatch+1)
		testTrue(t, "bytes a kept file lists stay once the others went", testOnDisk(s, held))
	})
	t.Run("the files of a room go with the room", func(t *testing.T) {
		gone := testRoom(t, s, "gone")
		shared := testPut(t, s, "gone", "g-1", "shared.txt", []byte("shared"))
		testSend(t, s, gone, "with-shared", shared)
		waiting := testPut(t, s, "gone", "g-2", "waiting.txt", []byte("waiting"))
		_, _, kept, _ := testRow(t, s, shared.ID)
		left, err := s.Disband(ctx, gone.Binding())
		testOK(t, "disbanding a room that keeps files", err)
		state, _, _, expires := testRow(t, s, shared.ID)
		testTrue(t, "the file of a message of a disbanded room goes a while after the room", state == "disbanded" && expires.Valid &&
			expires.Int64 == left.Disbanded.UnixMilli()+DisbandedGrace.Milliseconds())
		state, _, _, expires = testRow(t, s, waiting.ID)
		testTrue(t, "a file of a disbanded room that was part of no message goes by its own time", state == "uploaded" &&
			testGoes(expires, UploadTTL))
		_, _, err = s.Fetch(ctx, "gone", shared.ID, "")
		testRefused(t, "reading a file of a disbanded room as whoever reads the room", err, ErrNoFile)
		_, _, err = s.Fetch(ctx, "gone", shared.ID, "ann")
		testRefused(t, "reading a file of a disbanded room as a member", err, ErrNoFile)
		_, err = s.Put(ctx, Upload{Room: "gone", ID: "g-3", Name: "more.txt", Data: []byte("more")})
		testRefused(t, "keeping a file in a disbanded room", err, ErrNoRoom)
		_, err = s.Commit(ctx, Commit{Room: "gone", Event: "user:e1", Files: []string{waiting.ID}, Shown: true})
		testRefused(t, "binding a file in a disbanded room", err, ErrNoRoom)
		removed, err := s.Sweep(ctx)
		testOK(t, "removing files while those of a disbanded room are within their time", err)
		testSame(t, "the files removed while those of a disbanded room are within their time", removed, 0)
		expire(t, shared)
		removed, err = s.Sweep(ctx)
		testOK(t, "removing the files of a disbanded room past their time", err)
		testSame(t, "the files of a disbanded room removed past their time", removed, 1)
		testTrue(t, "the file of a disbanded room is gone, and its bytes with it", rows(t, shared) == 0 && !testOnDisk(s, kept))
		old := testRoom(t, s, "old")
		stayed := testPut(t, s, "old", "o-1", "stayed.txt", []byte("stayed"))
		testSend(t, s, old, "with-stayed", stayed)
		_, err = s.Disband(ctx, old.Binding())
		testOK(t, "disbanding a room whose log is removed later", err)
		testExec(t, s, `UPDATE attachments SET state = 'committed', expires_at = NULL WHERE id = ?`, stayed.ID)
		testExec(t, s, `UPDATE rooms SET disbanded_at = ? WHERE id = 'old'`, time.Now().Add(-Retention-time.Hour).UnixMilli())
		pruned, err := s.Prune(ctx)
		testOK(t, "removing the logs of rooms disbanded long ago", err)
		testSame(t, "the rooms whose logs were removed", pruned, 1)
		state, _, _, expires = testRow(t, s, stayed.ID)
		testTrue(t, "a file still kept as the log of its room is removed is marked to go, past its time", state == "disbanded" &&
			expires.Valid && expires.Int64 <= testPast())
		removed, err = s.Sweep(ctx)
		testOK(t, "removing the files of a room whose log was removed", err)
		testSame(t, "the files removed of a room whose log was removed", removed, 1)
		testSame(t, "the file of a room whose log was removed", rows(t, stayed), 0)
	})
}

// A try being stopped where its run can't confirm the stop is put off under the lease, never cancelled, with its stop kept, and the
// same put off again tells it as it stands. Only a stopping try at the try and stops given is put off
func TestAStopNobodyConfirmsIsPutOff(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	made := testRoom(t, s, "room")
	said := testSay(t, s, made, "m1", "Hello.")
	lease, err := s.Acquire(ctx, made.Binding(), "proc", testHold)
	testOK(t, "taking the room lease", err)
	task := testAdmit(t, s, 1, "ann", said)
	attempt, err := s.Start(ctx, task.Identity, lease, 0)
	testOK(t, "starting the task", err)
	_, err = s.DeferStopping(ctx, task.Identity, lease, attempt.Generation, 0, "member_unreachable")
	testRefused(t, "putting off a running try as a stopping one", err, ErrStaleTask)
	halted, err := s.BeginStop(ctx, task.Identity, "stop-1", 0)
	testOK(t, "asking the try to stop", err)
	for _, bad := range []struct {
		what                string
		generation, cancels int64
		reason              string
		lease               Lease
	}{
		{"a reason that is not a word", attempt.Generation, halted.Cancels, "not a word", lease},
		{"try 0", 0, halted.Cancels, "member_unreachable", lease},
		{"a lease of another room", attempt.Generation, halted.Cancels, "member_unreachable", Lease{Room: "other"}},
	} {
		_, err := s.DeferStopping(ctx, task.Identity, bad.lease, bad.generation, bad.cancels, bad.reason)
		testRefused(t, "putting off the stopping try with "+bad.what, err, ErrInvalid)
	}
	_, err = s.DeferStopping(ctx, task.Identity, lease, attempt.Generation, 0, "member_unreachable")
	testRefused(t, "putting off the stopping try at a stop count it moved past", err, ErrStaleTask)
	deferred, err := s.DeferStopping(ctx, task.Identity, lease, attempt.Generation, halted.Cancels, "member_unreachable")
	testOK(t, "putting off the stopping try", err)
	testSame(t, "how the try stands once put off", deferred.Status, Deferred)
	testSame(t, "the stop the try keeps", deferred.Cancel, "stop-1")
	testSame(t, "the stops the try keeps", deferred.Cancels, halted.Cancels)
	testTrue(t, "the try is put off for the word given, to be tried again", deferred.Result != nil &&
		deferred.Result.Reason == "member_unreachable" && deferred.Result.Retryable)
	again, err := s.DeferStopping(ctx, task.Identity, lease, attempt.Generation, halted.Cancels, "member_unreachable")
	testOK(t, "putting off the try the same way again", err)
	testSame(t, "how the try stands when put off again", again.Status, Deferred)
	testSame(t, "the update time when put off again", again.Updated, deferred.Updated)
	_, err = s.DeferStopping(ctx, task.Identity, lease, attempt.Generation, halted.Cancels, "member_unseated")
	testRefused(t, "putting off the try again for another word", err, ErrStaleTask)
	testOK(t, "releasing the room lease", s.Release(ctx, lease))
	_, err = s.DeferStopping(ctx, task.Identity, lease, attempt.Generation, halted.Cancels, "member_unreachable")
	testOK(t, "telling a try put off before once the lease went", err)
	// The user lets the try go, or has it tried again
	discarded, err := s.Cancel(ctx, task.Identity, "discard:1", halted.Cancels)
	testOK(t, "letting the put off try go", err)
	testSame(t, "how the try stands once let go", discarded.Status, Cancelled)
}

// An append checks the room host and epoch before the log position it is fenced on, and that position before the files of a message,
// as upstream's append_event does. The reserve a draft asks for lets only an event of the host past a full room, as upstream's
// control_reserve does for a gateway actor alone
func TestAppendCheckOrder(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	found := testRoom(t, s, "order")
	id, err := UserEventID("ordered")
	testOK(t, "making the id of a message", err)
	listed := File{ID: "att_" + strings.Repeat("c", 32), Kind: FileOther, Name: "notes.txt", Size: 5, Mime: "text/plain"}
	draft := Draft{Binding: found.Binding(), ID: id, Payload: Message{Thread: "main", Text: "Hello", Files: []File{listed}}, Fenced: true,
		After: found.Latest + 6}
	later := draft
	later.Epoch = 2
	_, _, err = s.Append(ctx, later)
	testRefused(t, "a message of another epoch fenced on a log position the log is not at", err, ErrAuthority)
	foreign := draft
	foreign.Authority = "install:other"
	_, _, err = s.Append(ctx, foreign)
	testRefused(t, "a message of another host fenced on a log position the log is not at", err, ErrAuthority)
	_, _, err = s.Append(ctx, draft)
	testRefused(t, "a message with files the room does not keep, fenced on a log position the log is not at", err, ErrChanged)
	testTrue(t, "the log position is checked before the files", !errors.Is(err, ErrFiles))
	draft.After = found.Latest
	_, _, err = s.Append(ctx, draft)
	testRefused(t, "a message with files the room does not keep, fenced on the log position the log is at", err, ErrFiles)
	testSame(t, "the newest event after the refusals", testLatest(t, s, "order"), found.Latest)
	full := testRoom(t, s, "reserve")
	testExec(t, s, `UPDATE rooms SET next_seq = ? WHERE id = 'reserve'`, MaxEvents+1)
	asked, err := UserEventID("reserved")
	testOK(t, "making the id of a message that asks for the reserve", err)
	_, _, err = s.Append(ctx, Draft{Binding: full.Binding(), ID: asked, Payload: Message{Thread: "main", Text: "One more."}, Reserve: true})
	testRefused(t, "a message of the user that asks for the reserve of a full room", err, ErrFull)
	told, _, err := s.Append(ctx, Draft{Binding: full.Binding(), ID: "notice", Payload: Outage{Error: "No model answers."}, Reserve: true})
	testOK(t, "writing an event of the host from the reserve of a full room", err)
	testSame(t, "the place of the event of the host written from the reserve", told.Seq, MaxEvents+1)
}

// A rename of a disbanded room refuses as a missing room, and as a room whose log is gone once its log was removed, as upstream's
// rename_room does. A disbanding told again is a repeat whatever host and epoch it names, as upstream's disband_room replays before its
// fence
func TestRenameAndDisbandAfterTheRoomEnds(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	found := testRoom(t, s, "ended")
	left, err := s.Disband(ctx, found.Binding())
	testOK(t, "disbanding the room", err)
	_, _, _, err = s.Rename(ctx, found.Binding(), "rename-1", "Elsewhere")
	testRefused(t, "renaming a disbanded room", err, ErrNoRoom)
	testTrue(t, "a disbanded room that keeps its log is not a room whose log is gone", !errors.Is(err, ErrExpired))
	foreign := Binding{Room: "ended", Authority: "install:other", Epoch: 9}
	again, err := s.Disband(ctx, foreign)
	testOK(t, "disbanding the disbanded room again as another host at another epoch", err)
	testTrue(t, "the disbanding told again is a repeat with the event written first", again.Replayed && !again.Expired &&
		again.Event != nil && again.Event.ID == "system:room-disbanded" && again.Disbanded.Equal(left.Disbanded))
	testExec(t, s, `UPDATE rooms SET disbanded_at = ? WHERE id = 'ended'`, time.Now().Add(-Retention-time.Hour).UnixMilli())
	removed, err := s.Prune(ctx)
	testOK(t, "removing the log of the room disbanded long ago", err)
	testSame(t, "the logs removed", removed, 1)
	_, _, _, err = s.Rename(ctx, found.Binding(), "rename-2", "Elsewhere")
	testRefused(t, "renaming a room whose log is gone", err, ErrExpired)
	gone, err := s.Disband(ctx, foreign)
	testOK(t, "disbanding a room whose log is gone as another host", err)
	testTrue(t, "a disbanding of a room whose log is gone is a repeat with no event", gone.Replayed && gone.Expired && gone.Event == nil)
}
