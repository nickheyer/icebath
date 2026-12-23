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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// testHold keeps test leases active long enough that slow test hosts do not expire them unexpectedly.
const testHold = time.Hour

// testHome initializes an isolated config directory, sessions store, hooks, terminal, tools, and runner for a test.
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
		t.Fatalf("loading test config failed: %v", err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatalf("creating test profile dir failed: %v", err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatalf("selecting default profile failed: %v", err)
	}
	t.Cleanup(func() {
		host.Close()
		shells.Close()
		stores.Close()
		cfg.Close()
	})
	return cfg, host, stores
}

// testStore opens a temporary room Store configured identically to production.
func testStore(t *testing.T) *Store {
	t.Helper()
	cfg, host, _ := testHome(t)
	s := New(cfg, host)
	t.Cleanup(func() { s.Close() })
	return s
}

// testOddStore opens a Store in a directory containing URI-reserved characters (?, #, and %) and returns the store and parent dir.
func testOddStore(t *testing.T) (*Store, string) {
	t.Helper()
	name := "a#b%20c"
	if runtime.GOOS != "windows" {
		name += "?d"
	}
	parent := t.TempDir()
	dir := filepath.Join(parent, name)
	testOK(t, "creating directory with URI-reserved characters", os.Mkdir(dir, 0o700))
	cfg := config.New(dir)
	s := New(cfg, nil)
	t.Cleanup(func() {
		s.Close()
		cfg.Close()
	})
	return s, parent
}

// testOK fails the test immediately if err is non-nil.
func testOK(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s failed: %v", what, err)
	}
}

// testRefused reports an error if err does not match want via errors.Is.
func testRefused(t *testing.T, what string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Errorf("%s: expected error %q, got %v", what, want, err)
	}
}

// testSame reports an error when two comparable values differ.
func testSame[T comparable](t *testing.T, what string, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("%s: expected %v, got %v", what, want, got)
	}
}

// testDeep reports an error when two values differ under reflect.DeepEqual.
func testDeep(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: expected %+v, got %+v", what, want, got)
	}
}

// testTrue reports an error when cond is false.
func testTrue(t *testing.T, what string, cond bool) {
	t.Helper()
	if !cond {
		t.Errorf("%s: expected true, got false", what)
	}
}

// testExec runs raw SQL statements inside a store write transaction for test setup.
func testExec(t *testing.T, s *Store, query string, args ...any) {
	t.Helper()
	testOK(t, "executing test SQL", s.write(t.Context(), func(x *tx) error {
		_, err := x.ExecContext(t.Context(), query, args...)
		return err
	}))
}

// testValue queries a single typed scalar value from the store.
func testValue[T any](t *testing.T, s *Store, query string, args ...any) T {
	t.Helper()
	var value T
	testOK(t, "querying test SQL value", s.read(t.Context(), func(q sqlitex.Querier) error {
		return q.QueryRowContext(t.Context(), query, args...).Scan(&value)
	}))
	return value
}

// testMembers returns the standard two-member roster used across store tests.
func testMembers() []Member {
	return []Member{{ID: "ann", Profile: "default", Handle: "ann", Name: "Ann"}, {ID: "bob", Profile: "work", Handle: "bob"}}
}

// testRoom creates and returns a new local room with testMembers.
func testRoom(t *testing.T, s *Store, id string) Room {
	t.Helper()
	made, fresh, err := s.Create(t.Context(), Spec{ID: id, Name: "Room " + id, Members: testMembers()})
	testOK(t, "creating room "+id, err)
	if !fresh {
		t.Fatalf("creating room %s: expected fresh=true, got existing room", id)
	}
	return made
}

// testSay appends a user message on thread "main" under an idempotent client message ID.
func testSay(t *testing.T, s *Store, found Room, client, text string) Event {
	t.Helper()
	id, err := UserEventID(client)
	testOK(t, "deriving event ID for "+client, err)
	said, replayed, err := s.Append(t.Context(), Draft{Binding: found.Binding(), ID: id, Actor: Actor{Name: "Nick", Profile: "default"},
		Payload: Message{Thread: "main", Text: text}})
	testOK(t, "sending message "+client, err)
	if replayed {
		t.Fatalf("sending message %s: expected new event, got replay", client)
	}
	return said
}

// testTell appends a reserved host/member event to found.
func testTell(t *testing.T, s *Store, found Room, id string, payload Payload) Event {
	t.Helper()
	written, replayed, err := s.Append(t.Context(), Draft{Binding: found.Binding(), ID: id, Payload: payload, Reserve: true})
	testOK(t, "appending event "+id, err)
	if replayed {
		t.Fatalf("appending event %s: expected new event, got replay", id)
	}
	return written
}

// testIdentity constructs a deterministic task Identity for the nth test task in room.
func testIdentity(room string, n int) Identity {
	return Identity{Room: room, Task: fmt.Sprintf("dtask:%048d", n), Thread: "main", Turn: fmt.Sprintf("turn-%03d", n)}
}

// testWork constructs a reply Work payload targeting message for member in round.
func testWork(member string, message Event, round int) Work {
	return Work{Member: member, Discussion: message.ID, Source: message.Seq, Round: round, Prompt: "Answer the room.",
		Input: Input{Seqs: []int64{message.Seq}}, Seen: message.Seq}
}

// testLatest returns the current highest event seq for room.
func testLatest(t *testing.T, s *Store, room string) int64 {
	t.Helper()
	found, err := s.Room(t.Context(), room, false)
	testOK(t, "reading room "+room, err)
	return found.Latest
}

// testAdmit enqueues the nth test task for member targeting message.
func testAdmit(t *testing.T, s *Store, n int, member string, message Event) Task {
	t.Helper()
	task, err := s.Admit(t.Context(), testIdentity(message.Room, n), testWork(member, message, n), testLatest(t, s, message.Room))
	testOK(t, fmt.Sprintf("admitting task %d", n), err)
	return task
}

// testTakeOver expires the active room lease, reclaims it as process, and runs recovery.
func testTakeOver(t *testing.T, s *Store, found Room, process string) (Lease, []Identity, []Identity) {
	t.Helper()
	testExec(t, s, `UPDATE leases SET expires_at = ? WHERE room_id = ?`, time.Now().Add(-time.Second).UnixMilli(), found.ID)
	lease, err := s.Acquire(t.Context(), found.Binding(), process, testHold)
	testOK(t, "reclaiming expired room lease", err)
	if !lease.Reclaimed {
		t.Fatalf("reclaiming expired room lease: expected Reclaimed=true, got %+v", lease)
	}
	queued, lost, err := s.Recover(t.Context(), lease)
	testOK(t, "recovering tasks under reclaimed lease", err)
	return lease, queued, lost
}

// testIDs extracts event IDs in slice order.
func testIDs(events []Event) []string {
	out := make([]string, len(events))
	for i, event := range events {
		out[i] = event.ID
	}
	return out
}

// TestTheStoreOpensItsFile verifies database initialization, multi-store schema reuse, invalid/incompatible file quarantine, and closing behavior.
func TestTheStoreOpensItsFile(t *testing.T) {
	t.Run("creates initializes reopens and closes database", func(t *testing.T) {
		cfg, host, _ := testHome(t)
		ctx := t.Context()
		s := New(cfg, host)
		testSame(t, "store directory", s.Folder(), filepath.Join(cfg.Dir(), "rooms"))
		authority, err := s.Authority(ctx)
		testOK(t, "initializing store", err)
		if !regexp.MustCompile(`^install:[0-9a-f]{32}$`).MatchString(authority) {
			t.Errorf("installation authority: expected install: plus 32 hex digits, got %q", authority)
		}
		info, err := os.Stat(filepath.Join(s.Folder(), "rooms.db"))
		testOK(t, "stat database file", err)
		if runtime.GOOS != "windows" {
			testSame(t, "database file permissions", info.Mode().Perm(), os.FileMode(0o600))
		}
		testSame(t, "sqlite application_id", testValue[int64](t, s, `PRAGMA application_id`), int64(application))
		made := testRoom(t, s, "kept")
		// A concurrent store instance opens and validates the existing schema cleanly.
		second := New(cfg, host)
		again, err := second.Authority(ctx)
		testOK(t, "reading authority from concurrent store", err)
		testSame(t, "authority matches across concurrent stores", again, authority)
		found, err := second.Room(ctx, "kept", false)
		testOK(t, "reading room from concurrent store", err)
		testSame(t, "room name matches across concurrent stores", found.Name, made.Name)
		testOK(t, "closing second store", second.Close())
		testOK(t, "closing first store", s.Close())
		_, err = s.Room(ctx, "kept", false)
		testRefused(t, "reading from closed store", err, ErrClosed)
		testOK(t, "closing store is idempotent", s.Close())
		third := New(cfg, host)
		defer third.Close()
		later, err := third.Authority(ctx)
		testOK(t, "reopening database after close", err)
		testSame(t, "authority persisted across close/reopen", later, authority)
		rooms, err := third.List(ctx, false, 10, 0)
		testOK(t, "listing rooms after reopen", err)
		if len(rooms) != 1 || rooms[0].ID != "kept" {
			t.Errorf("rooms after reopen: expected [kept], got %+v", rooms)
		}
	})
	t.Run("quarantines non-sqlite database file and notifies user", func(t *testing.T) {
		cfg, host, stores := testHome(t)
		s := New(cfg, host)
		defer s.Close()
		testOK(t, "creating store directory", os.MkdirAll(s.Folder(), 0o700))
		path := filepath.Join(s.Folder(), "rooms.db")
		testOK(t, "writing corrupt non-database file", os.WriteFile(path, []byte("not a sqlite database"), 0o600))
		_, err := s.Authority(t.Context())
		testOK(t, "opening store over non-database file", err)
		testRoom(t, s, "fresh")
		aside, err := filepath.Glob(path + ".notadb-*.bak")
		testOK(t, "finding backup file", err)
		testSame(t, "backup file count", len(aside), 1)
		told := stores.Registry.Read("default", "")
		if !slices.ContainsFunc(told, func(text string) bool { return strings.Contains(text, aside[0]) }) {
			t.Errorf("user notice: expected backup move notice, got %q", told)
		}
	})
	t.Run("quarantines incompatible database schema and notifies user", func(t *testing.T) {
		cfg, host, stores := testHome(t)
		s := New(cfg, host)
		defer s.Close()
		testOK(t, "creating store directory", os.MkdirAll(s.Folder(), 0o700))
		path := filepath.Join(s.Folder(), "rooms.db")
		old, err := sql.Open("sqlite", path)
		testOK(t, "creating database with mismatched schema", err)
		_, err = old.Exec(`CREATE TABLE rooms (id TEXT PRIMARY KEY, title TEXT)`)
		testOK(t, "creating incompatible table", err)
		testOK(t, "closing incompatible database", old.Close())
		_, err = s.Authority(t.Context())
		testOK(t, "opening store over incompatible database", err)
		testRoom(t, s, "fresh")
		aside, err := filepath.Glob(path + ".other-version-*.bak")
		testOK(t, "finding incompatible backup file", err)
		testSame(t, "incompatible backup file count", len(aside), 1)
		told := stores.Registry.Read("default", "")
		if !slices.ContainsFunc(told, func(text string) bool { return strings.Contains(text, "another version") }) {
			t.Errorf("user notice: expected incompatible version notice, got %q", told)
		}
	})
	t.Run("handles URI-reserved characters in store directory path", func(t *testing.T) {
		s, parent := testOddStore(t)
		ctx := t.Context()
		_, err := s.Authority(ctx)
		testOK(t, "opening store in URI-reserved directory", err)
		testRoom(t, s, "kept")
		uri, err := sqlitex.URI(s.path(), "mode=ro")
		testOK(t, "building read-only sqlite URI", err)
		db, err := sql.Open("sqlite", uri)
		testOK(t, "opening sqlite database via URI", err)
		defer db.Close()
		var rooms int
		testOK(t, "querying room count via URI connection", db.QueryRowContext(ctx, `SELECT COUNT(*) FROM rooms`).Scan(&rooms))
		testSame(t, "room count via URI connection", rooms, 1)
		_, err = os.Lstat(filepath.Join(parent, "a"))
		testTrue(t, "path was not truncated at #", errors.Is(err, os.ErrNotExist))
	})
}

// TestRoomsAreMadeRenamedAndDisbanded tests the full room lifecycle: creation, listing, renaming, profile reseating, disbanding, and retention pruning.
func TestRoomsAreMadeRenamedAndDisbanded(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	authority, err := s.Authority(ctx)
	testOK(t, "reading store authority", err)
	roster := testMembers()
	var one, two Room
	t.Run("create idempotency and validation", func(t *testing.T) {
		made, fresh, err := s.Create(ctx, Spec{ID: " room-one ", Name: "  Planning  ", Members: roster})
		testOK(t, "creating room", err)
		testTrue(t, "first creation reports fresh=true", fresh)
		testSame(t, "trimmed room ID", made.ID, "room-one")
		testSame(t, "trimmed room name", made.Name, "Planning")
		testDeep(t, "room members", made.Members, roster)
		testSame(t, "room authority", made.Authority, authority)
		testSame(t, "initial epoch", made.Epoch, 1)
		testSame(t, "initial revision", made.Revision, 1)
		testSame(t, "initial latest seq", made.Latest, 1)
		testTrue(t, "new room is live", made.Live())
		testTrue(t, "creation event bytes recorded", made.Bytes > 0)
		testTrue(t, "timestamps set on creation", !made.Created.IsZero() && !made.Updated.IsZero() && made.Disbanded.IsZero())
		testDeep(t, "room binding", made.Binding(), Binding{Room: "room-one", Authority: authority, Epoch: 1})
		seat, ok := made.Member("bob")
		testTrue(t, "room includes member bob", ok)
		testSame(t, "member bob profile", seat.Profile, "work")
		_, ok = made.Member("zed")
		testTrue(t, "room excludes unknown member", !ok)
		page, err := s.Events(ctx, "room-one", 0, 10, false)
		testOK(t, "reading initial room log", err)
		if len(page.Events) != 1 {
			t.Fatalf("initial room log: expected 1 creation event, got %d", len(page.Events))
		}
		first := page.Events[0]
		testSame(t, "creation event id", first.ID, "system:room-created")
		testSame(t, "creation event seq", first.Seq, 1)
		testSame(t, "creation event kind", first.Kind(), KindCreation)
		testDeep(t, "creation event actor", first.Actor, Actor{Kind: ActorSystem, ID: "room-control"})
		testDeep(t, "creation event payload", first.Payload, Creation{Name: "Planning", Members: []string{"ann", "bob"}})
		again, fresh, err := s.Create(ctx, Spec{ID: "room-one", Name: "Planning", Members: roster})
		testOK(t, "idempotent room creation", err)
		testTrue(t, "idempotent creation reports fresh=false", !fresh)
		testDeep(t, "idempotent creation returns matching room", again, made)
		_, _, err = s.Create(ctx, Spec{ID: "room-one", Name: "Other", Members: roster})
		testRefused(t, "rejecting conflicting room name on existing ID", err, ErrRoomTaken)
		_, _, err = s.Create(ctx, Spec{ID: "room-one", Name: "Planning", Members: roster[:1]})
		testRefused(t, "rejecting conflicting roster on existing ID", err, ErrRoomTaken)
		_, _, err = s.Create(ctx, Spec{ID: "bad id", Name: "Planning", Members: roster})
		testRefused(t, "rejecting room ID with space", err, ErrInvalid)
		_, _, err = s.Create(ctx, Spec{ID: "nameless", Name: "   ", Members: roster})
		testRefused(t, "rejecting blank room name", err, ErrInvalid)
		_, _, err = s.Create(ctx, Spec{ID: "twice", Name: "Twice", Members: []Member{roster[0], roster[0]}})
		testRefused(t, "rejecting duplicate member", err, ErrInvalid)
		crowd := make([]Member, MaxMembers+1)
		for i := range crowd {
			crowd[i] = Member{ID: fmt.Sprintf("m%d", i), Profile: "default", Handle: fmt.Sprintf("m%d", i)}
		}
		_, _, err = s.Create(ctx, Spec{ID: "crowd", Name: "Crowd", Members: crowd})
		testRefused(t, "rejecting member count over MaxMembers", err, ErrInvalid)
		unnamed, fresh, err := s.Create(ctx, Spec{Name: "No id given", Members: roster})
		testOK(t, "creating room with generated ID", err)
		testTrue(t, "generated-ID creation reports fresh=true", fresh)
		if !regexp.MustCompile(`^room-[0-9a-f]{16}$`).MatchString(unnamed.ID) {
			t.Errorf("generated room ID: expected room- plus 16 hex digits, got %q", unnamed.ID)
		}
		one, two = made, unnamed
	})
	t.Run("listing reading hosted and due queries", func(t *testing.T) {
		rooms, err := s.List(ctx, false, 10, 0)
		testOK(t, "listing rooms", err)
		ids := []string{}
		for _, listed := range rooms {
			ids = append(ids, listed.ID)
		}
		slices.Sort(ids)
		want := []string{one.ID, two.ID}
		slices.Sort(want)
		testDeep(t, "listed room IDs", ids, want)
		first, err := s.List(ctx, false, 1, 0)
		testOK(t, "listing first page", err)
		rest, err := s.List(ctx, false, 1, 1)
		testOK(t, "listing second page", err)
		if len(first) != 1 || len(rest) != 1 || first[0].ID == rest[0].ID {
			t.Errorf("paginated list: expected two distinct rooms, got %+v then %+v", first, rest)
		}
		_, err = s.List(ctx, false, 0, 0)
		testRefused(t, "rejecting zero limit", err, ErrInvalid)
		_, err = s.List(ctx, false, PageLimit+1, 0)
		testRefused(t, "rejecting limit above PageLimit", err, ErrInvalid)
		_, err = s.List(ctx, false, 10, -1)
		testRefused(t, "rejecting negative offset", err, ErrInvalid)
		found, err := s.Room(ctx, " room-one ", false)
		testOK(t, "reading room", err)
		testDeep(t, "fetched room", found, one)
		_, err = s.Room(ctx, "nowhere", false)
		testRefused(t, "rejecting missing room", err, ErrNoRoom)
		testTrue(t, "missing room is not marked expired", !errors.Is(err, ErrExpired))
		hosted, err := s.Hosted(ctx)
		testOK(t, "listing hosted bindings", err)
		bindings := []Binding{one.Binding(), two.Binding()}
		slices.SortFunc(bindings, func(a, b Binding) int { return strings.Compare(a.Room, b.Room) })
		testDeep(t, "hosted room bindings sorted by ID", hosted, bindings)
		due, err := s.Due(ctx)
		testOK(t, "listing due rooms", err)
		testSame(t, "initial due room count", len(due), 2)
	})
	t.Run("rename idempotency and validation", func(t *testing.T) {
		time.Sleep(3 * time.Millisecond)
		renamed, event, replayed, err := s.Rename(ctx, one.Binding(), "rename-1", " Roadmap ")
		testOK(t, "renaming room", err)
		testTrue(t, "first rename reports replayed=false", !replayed)
		testSame(t, "trimmed new name", renamed.Name, "Roadmap")
		testSame(t, "revision after rename", renamed.Revision, 2)
		testSame(t, "latest seq after rename", renamed.Latest, 2)
		testSame(t, "rename event id", event.ID, "rename-1")
		testSame(t, "rename event seq", event.Seq, 2)
		testSame(t, "rename event kind", event.Kind(), KindRenaming)
		testDeep(t, "rename event payload", event.Payload, Renaming{Name: "Roadmap"})
		again, same, replayed, err := s.Rename(ctx, one.Binding(), "rename-1", "Roadmap")
		testOK(t, "idempotent rename", err)
		testTrue(t, "idempotent rename reports replayed=true", replayed)
		testSame(t, "replayed rename seq", same.Seq, 2)
		testSame(t, "revision unchanged on replay", again.Revision, 2)
		_, _, _, err = s.Rename(ctx, one.Binding(), "rename-1", "Elsewhere")
		testRefused(t, "rejecting rename conflict on used event ID", err, ErrEventTaken)
		_, _, _, err = s.Rename(ctx, Binding{Room: "room-one", Authority: "install:other", Epoch: 1}, "rename-2", "Elsewhere")
		testRefused(t, "rejecting rename from wrong authority", err, ErrAuthority)
		_, _, _, err = s.Rename(ctx, Binding{Room: "nowhere", Authority: authority, Epoch: 1}, "rename-3", "Elsewhere")
		testRefused(t, "rejecting rename on missing room", err, ErrNoRoom)
		_, _, _, err = s.Rename(ctx, one.Binding(), "rename-4", "  ")
		testRefused(t, "rejecting blank rename", err, ErrInvalid)
		rooms, err := s.List(ctx, false, 10, 0)
		testOK(t, "listing rooms after rename", err)
		if len(rooms) != 2 || rooms[0].ID != "room-one" {
			t.Errorf("rooms after rename: expected most recently updated room-one first, got %+v", rooms)
		}
	})
	t.Run("reseating renamed profile", func(t *testing.T) {
		seating, err := s.Seating(ctx, "work")
		testOK(t, "listing rooms seating profile work", err)
		want := []string{one.ID, two.ID}
		slices.Sort(want)
		testDeep(t, "rooms seating profile work", seating, want)
		moved, err := s.Reseat(ctx, "work", "job")
		testOK(t, "reseating work to job", err)
		testSame(t, "reseated room count", moved, 2)
		seating, err = s.Seating(ctx, "job")
		testOK(t, "listing rooms seating renamed profile", err)
		testDeep(t, "rooms seating renamed profile", seating, want)
		seating, err = s.Seating(ctx, "work")
		testOK(t, "listing rooms seating old profile", err)
		testSame(t, "no rooms remain on old profile", len(seating), 0)
		found, err := s.Room(ctx, "room-one", false)
		testOK(t, "reading room after reseat", err)
		testSame(t, "member bob profile updated", found.Members[1].Profile, "job")
		testSame(t, "revision after reseat", found.Revision, 3)
		_, err = s.Reseat(ctx, "job", "bad name")
		testRefused(t, "rejecting invalid target profile name", err, ErrInvalid)
	})
	t.Run("disband keeps log temporarily and blocks writes", func(t *testing.T) {
		// Populate dependent tables before disbanding to verify full cleanup on prune.
		lease, err := s.Acquire(ctx, one.Binding(), "p1", testHold)
		testOK(t, "acquiring lease", err)
		asked := testSay(t, s, one, "m1", "Anyone there?")
		task := testAdmit(t, s, 1, "ann", asked)
		attempt, err := s.Start(ctx, task.Identity, lease, 0)
		testOK(t, "starting task", err)
		testOK(t, "recording approval wait", s.Wait(ctx, Ask{Room: "room-one", Member: "ann", Task: task.Task,
			Generation: attempt.Generation, Session: "sess-1", Request: "req-1", Choices: []string{"once", "deny"}}))
		testOK(t, "binding member session", s.Seat(ctx, "room-one", "ann", "sess-1"))
		_, err = s.Failed(ctx, "room-one", "No model answers.", true)
		testOK(t, "recording preparation failure", err)
		_, err = s.Snapshot(ctx, "room-one")
		testOK(t, "reading policy snapshot", err)
		before, err := s.Room(ctx, "room-one", false)
		testOK(t, "reading room before disband", err)
		_, err = s.Disband(ctx, Binding{Room: "room-one", Authority: "install:other", Epoch: 1})
		testRefused(t, "rejecting disband from wrong authority", err, ErrAuthority)
		_, err = s.Disband(ctx, Binding{Room: "nowhere", Authority: authority, Epoch: 1})
		testRefused(t, "rejecting disband on missing room", err, ErrNoRoom)
		left, err := s.Disband(ctx, one.Binding())
		testOK(t, "disbanding room", err)
		testTrue(t, "initial disband reports Replayed=false", !left.Replayed)
		testTrue(t, "freshly disbanded room is not expired", !left.Expired)
		testTrue(t, "disband timestamp set", !left.Disbanded.IsZero())
		if left.Event == nil {
			t.Fatalf("disbanding room: expected disband event, got nil")
		}
		testSame(t, "disband event id", left.Event.ID, "system:room-disbanded")
		testSame(t, "disband event kind", left.Event.Kind(), KindDisbanding)
		testSame(t, "disband event seq", left.Event.Seq, before.Latest+1)
		_, err = s.Room(ctx, "room-one", false)
		testRefused(t, "reading disbanded room as live", err, ErrNoRoom)
		gone, err := s.Room(ctx, "room-one", true)
		testOK(t, "reading disbanded room with disbanded=true", err)
		testTrue(t, "disbanded room reports Live=false", !gone.Live())
		testSame(t, "revision after disband", gone.Revision, before.Revision+1)
		testSame(t, "latest seq after disband", gone.Latest, before.Latest+1)
		living, err := s.List(ctx, false, 10, 0)
		testOK(t, "listing live rooms", err)
		testSame(t, "live room count", len(living), 1)
		all, err := s.List(ctx, true, 10, 0)
		testOK(t, "listing all rooms including disbanded", err)
		testSame(t, "total room count", len(all), 2)
		_, err = s.Events(ctx, "room-one", 0, 10, false)
		testRefused(t, "reading events of disbanded room as live", err, ErrNoRoom)
		page, err := s.Events(ctx, "room-one", 0, 100, true)
		testOK(t, "reading events of disbanded room", err)
		if n := len(page.Events); n == 0 || page.Events[n-1].Kind() != KindDisbanding {
			t.Errorf("disbanded room log: expected trailing disband event, got %v", testIDs(page.Events))
		}
		again, err := s.Disband(ctx, one.Binding())
		testOK(t, "idempotent disband", err)
		testTrue(t, "repeated disband reports Replayed=true", again.Replayed)
		testTrue(t, "repeated disband retains event", again.Event != nil && again.Event.ID == "system:room-disbanded")
		_, _, err = s.Create(ctx, Spec{ID: "room-one", Name: "Roadmap", Members: roster})
		testRefused(t, "rejecting reuse of disbanded room ID", err, ErrRoomTaken)
		_, _, err = s.Append(ctx, Draft{Binding: one.Binding(), ID: "late", Payload: Halt{Cancel: "late"}})
		testRefused(t, "rejecting append to disbanded room", err, ErrNoRoom)
		hosted, err := s.Hosted(ctx)
		testOK(t, "listing hosted rooms after disband", err)
		testDeep(t, "disbanded room excluded from Hosted", hosted, []Binding{two.Binding()})
		seating, err := s.Seating(ctx, "job")
		testOK(t, "listing seated rooms after disband", err)
		testDeep(t, "disbanded room excluded from Seating", seating, []string{two.ID})
	})
	t.Run("prune removes expired room data while keeping retired ID", func(t *testing.T) {
		removed, err := s.Prune(ctx)
		testOK(t, "pruning before retention expiry", err)
		testSame(t, "no rooms pruned before retention expiry", removed, 0)
		testExec(t, s, `UPDATE rooms SET disbanded_at = ? WHERE id = 'room-one'`, time.Now().Add(-Retention-time.Hour).UnixMilli())
		removed, err = s.Prune(ctx)
		testOK(t, "pruning expired room", err)
		testSame(t, "pruned room count", removed, 1)
		for _, table := range dependents {
			rows := testValue[int](t, s, `SELECT COUNT(*) FROM `+table[0]+` WHERE `+table[1]+` = 'room-one'`)
			testSame(t, "dependent rows cleaned up in "+table[0], rows, 0)
		}
		testSame(t, "retired room ID preserved", testValue[int](t, s, `SELECT COUNT(*) FROM retired WHERE room_id = 'room-one'`), 1)
		_, err = s.Room(ctx, "room-one", true)
		testRefused(t, "reading pruned room returns ErrExpired", err, ErrExpired)
		testRefused(t, "pruned room also matches ErrNoRoom", err, ErrNoRoom)
		_, err = s.Events(ctx, "room-one", 0, 10, true)
		testRefused(t, "reading events of pruned room returns ErrExpired", err, ErrExpired)
		left, err := s.Disband(ctx, one.Binding())
		testOK(t, "disbanding pruned room", err)
		testTrue(t, "pruned disband state", left.Replayed && left.Expired && left.Event == nil &&
			!left.Disbanded.IsZero())
		_, _, err = s.Create(ctx, Spec{ID: "room-one", Name: "Roadmap", Members: roster})
		testRefused(t, "rejecting reuse of retired room ID", err, ErrRoomTaken)
		_, _, err = s.Append(ctx, Draft{Binding: one.Binding(), ID: "later", Payload: Halt{Cancel: "later"}})
		testRefused(t, "rejecting append to pruned room", err, ErrExpired)
		all, err := s.List(ctx, true, 10, 0)
		testOK(t, "listing rooms after prune", err)
		testSame(t, "remaining room count", len(all), 1)
	})
}

// TestTheLogOfARoom tests idempotent event appending, payload validation, pagination, and attachment/blob retention.
func TestTheLogOfARoom(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	authority, err := s.Authority(ctx)
	testOK(t, "reading store authority", err)
	found := testRoom(t, s, "log")
	binding := found.Binding()
	first, err := UserEventID(" m1 ")
	testOK(t, "deriving user event ID", err)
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
		testOK(t, "reading room state", err)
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
	t.Run("message idempotency and conflict detection", func(t *testing.T) {
		if !regexp.MustCompile(`^user:[0-9a-f]{64}$`).MatchString(first) {
			t.Errorf("user event ID: expected user: plus 64 hex digits, got %q", first)
		}
		said, replayed, err := s.Append(ctx, hello)
		testOK(t, "appending message", err)
		testTrue(t, "first append reports replayed=false", !replayed)
		testSame(t, "message room ID", said.Room, "log")
		testSame(t, "message seq", said.Seq, 2)
		testSame(t, "message event ID", said.ID, first)
		testSame(t, "message epoch", said.Epoch, 1)
		testSame(t, "message kind", said.Kind(), KindMessage)
		testTrue(t, "message timestamp set", !said.At.IsZero())
		testDeep(t, "message actor", said.Actor, Actor{Kind: ActorUser, ID: "local", Name: "Nick", Profile: "default"})
		again, replayed, err := s.Append(ctx, hello)
		testOK(t, "replaying message append", err)
		testTrue(t, "duplicate append reports replayed=true", replayed)
		testSame(t, "replayed message seq", again.Seq, 2)
		renamed := hello
		renamed.Actor = Actor{Name: "Nicholas", Profile: "job"}
		other, replayed, err := s.Append(ctx, renamed)
		testOK(t, "replaying message with changed actor display fields", err)
		testTrue(t, "replay with changed display fields still replays", replayed)
		testSame(t, "original actor name preserved", other.Actor.Name, "Nick")
		changed := hello
		changed.Payload = Message{Thread: "main", Text: "Hello again"}
		refused(t, "rejecting different payload under used ID", changed, ErrEventTaken)
		elsewhere := hello
		elsewhere.Actor = Actor{ID: "remote", Name: "Nick", Profile: "default"}
		refused(t, "rejecting different actor ID under used ID", elsewhere, ErrEventTaken)
		testSame(t, "latest seq unchanged after replays and conflicts", latest(t), 2)
	})
	t.Run("invalid appends leave no side effects", func(t *testing.T) {
		at := coordinates("ann", 1)
		odd := hello
		odd.ID = "bad id"
		refused(t, "rejecting event ID with space", odd, ErrInvalid)
		refused(t, "rejecting nil payload", Draft{Binding: binding, ID: "nothing"}, ErrInvalid)
		refused(t, "rejecting message without thread", probe(Message{Text: "Hello"}), ErrInvalid)
		unhosted := probe(Halt{Cancel: "c"})
		unhosted.Authority = ""
		refused(t, "rejecting missing authority", unhosted, ErrInvalid)
		early := probe(Halt{Cancel: "c"})
		early.Epoch = 0
		refused(t, "rejecting zero epoch", early, ErrInvalid)
		before := probe(Halt{Cancel: "c"})
		before.Fenced, before.After = true, -1
		refused(t, "rejecting negative fence cursor", before, ErrInvalid)
		refused(t, "rejecting direct renaming event", probe(Renaming{Name: "Elsewhere"}), ErrInvalid)
		refused(t, "rejecting direct creation event", probe(Creation{Name: "Elsewhere", Members: []string{"ann"}}), ErrInvalid)
		refused(t, "rejecting direct disbanding event", probe(Disbanding{}), ErrInvalid)
		member := probe(Message{Thread: "main", Text: "Hello"})
		member.Actor = Actor{Kind: ActorMember, ID: "ann"}
		refused(t, "rejecting member-authored user message", member, ErrInvalid)
		person := probe(Activity{Discussion: first, Thread: "main", Status: ActivitySettled, Reason: "silent_round"})
		person.Actor = Actor{Kind: ActorUser, ID: "local"}
		refused(t, "rejecting user-authored host event", person, ErrInvalid)
		wrong := probe(Reply{Coordinates: at, Text: "Hi"})
		wrong.Actor = Actor{Kind: ActorMember, ID: "bob"}
		refused(t, "rejecting reply from wrong member", wrong, ErrInvalid)
		refused(t, "rejecting reply for unseated member", probe(Reply{Coordinates: coordinates("zed", 1), Text: "Hi"}), ErrInvalid)
		refused(t, "rejecting reply targeting unseated member", probe(Reply{Coordinates: at, Text: "Hi",
			To: []string{"zed"}}), ErrInvalid)
		refused(t, "rejecting reply with duplicate recipient", probe(Reply{Coordinates: at, Text: "Hi", To: []string{"bob", "bob"}}),
			ErrInvalid)
		refused(t, "rejecting start for unseated member", probe(Start{Coordinates: coordinates("zed", 1), Generation: 1}), ErrInvalid)
		refused(t, "rejecting start without generation", probe(Start{Coordinates: at}), ErrInvalid)
		refused(t, "rejecting passed settlement with reply ID", probe(Settlement{Coordinates: at, Seen: 2, Passed: true, Reply: "dmessage:1"}), ErrInvalid)
		refused(t, "rejecting settlement with neither reply nor pass", probe(Settlement{Coordinates: at, Seen: 2}), ErrInvalid)
		refused(t, "rejecting settlement without seen seq", probe(Settlement{Coordinates: at, Passed: true}), ErrInvalid)
		refused(t, "rejecting failure without error", probe(Failure{Coordinates: at, Seen: 2}), ErrInvalid)
		refused(t, "rejecting failure with multi-word reason", probe(Failure{Coordinates: at, Seen: 2, Error: "It broke.", Reason: "two words"}),
			ErrInvalid)
		refused(t, "rejecting cancellation without reason", probe(Cancellation{Coordinates: at, Seen: 2}), ErrInvalid)
		refused(t, "rejecting deferral without generation", probe(Deferral{Coordinates: at, Seen: 2, Reason: "busy"}), ErrInvalid)
		refused(t, "rejecting unknown activity status", probe(Activity{Discussion: first, Thread: "main", Status: "odd",
			Reason: "silent_round"}), ErrInvalid)
		refused(t, "rejecting continuation with zero grant", probe(Continuation{Discussion: first, Thread: "main"}), ErrInvalid)
		refused(t, "rejecting continuation above MaxContinues", probe(Continuation{Discussion: first, Thread: "main", Grant: MaxContinues + 1}),
			ErrInvalid)
		refused(t, "rejecting outage without error", probe(Outage{}), ErrInvalid)
		refused(t, "rejecting halt without cancel ID", probe(Halt{}), ErrInvalid)
		low := at
		low.Index = -1
		refused(t, "rejecting negative coordinate index", probe(Start{Coordinates: low, Generation: 1}), ErrInvalid)
		refused(t, "rejecting oversized message payload", probe(Message{Thread: "main", Text: strings.Repeat("x", MaxEventBytes)}),
			ErrInvalid)
		foreign := probe(Halt{Cancel: "c"})
		foreign.Authority = "install:other"
		refused(t, "rejecting wrong authority", foreign, ErrAuthority)
		later := probe(Halt{Cancel: "c"})
		later.Epoch = 2
		refused(t, "rejecting mismatched epoch", later, ErrAuthority)
		nowhere := probe(Halt{Cancel: "c"})
		nowhere.Room = "nowhere"
		refused(t, "rejecting missing room", nowhere, ErrNoRoom)
		stale := probe(Halt{Cancel: "c"})
		stale.Fenced, stale.After = true, 1
		refused(t, "rejecting stale fence cursor", stale, ErrChanged)
		testSame(t, "latest seq unchanged after rejections", latest(t), 2)
	})
	var written []Draft
	t.Run("round-trips host and member event kinds", func(t *testing.T) {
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
			// Fence each append on the previous seq to match runner sequencing.
			draft.Fenced, draft.After = true, int64(2+i)
			event, replayed, err := s.Append(ctx, draft)
			testOK(t, "appending "+draft.Payload.Kind(), err)
			testTrue(t, draft.Payload.Kind()+" append is not a replay", !replayed)
			testSame(t, draft.Payload.Kind()+" seq", event.Seq, int64(3+i))
			who := Actor{Kind: ActorHost, ID: authority}
			if draft.Payload.Kind() == KindReply {
				who = Actor{Kind: ActorMember, ID: "ann", Name: "Ann", Profile: "default"}
			}
			testDeep(t, draft.Payload.Kind()+" actor", event.Actor, who)
		}
		page, err := s.Events(ctx, "log", 2, 100, false)
		testOK(t, "reading appended events", err)
		if len(page.Events) != len(written) {
			t.Fatalf("event count: expected %d, got %d: %v", len(written), len(page.Events), testIDs(page.Events))
		}
		for i, event := range page.Events {
			testSame(t, "event id", event.ID, written[i].ID)
			testSame(t, "event kind for "+event.ID, event.Kind(), written[i].Payload.Kind())
			testDeep(t, "event payload for "+event.ID, event.Payload, written[i].Payload)
		}
	})
	t.Run("paginated log reads", func(t *testing.T) {
		newest := latest(t)
		testSame(t, "latest seq after batch appends", newest, int64(2+len(written)))
		var seqs []int64
		after := int64(0)
		for {
			page, err := s.Events(ctx, "log", after, 5, false)
			testOK(t, "reading log page", err)
			testSame(t, "page latest matches room latest", page.Latest, newest)
			testSame(t, "page host authority", page.Authority, authority)
			testSame(t, "page epoch", page.Epoch, 1)
			testTrue(t, "a page gives no more events than asked", len(page.Events) <= 5)
			for _, event := range page.Events {
				seqs = append(seqs, event.Seq)
			}
			if n := len(page.Events); n > 0 {
				testSame(t, "cursor matches last event seq", page.Cursor, page.Events[n-1].Seq)
			}
			testSame(t, "more flag matches remaining log events", page.More, page.Cursor < newest)
			if !page.More {
				break
			}
			if page.Cursor <= after {
				t.Fatalf("paginated log read: expected cursor > %d, got %d", after, page.Cursor)
			}
			after = page.Cursor
		}
		want := make([]int64, newest)
		for i := range want {
			want[i] = int64(i + 1)
		}
		testDeep(t, "all paginated event seqs", seqs, want)
		none, err := s.Events(ctx, "log", newest, 5, false)
		testOK(t, "reading past latest seq", err)
		testTrue(t, "empty page at end of log", len(none.Events) == 0 && none.Cursor == newest && !none.More)
		_, err = s.Events(ctx, "log", newest+1, 5, false)
		testRefused(t, "rejecting cursor beyond latest seq", err, ErrInvalid)
		_, err = s.Events(ctx, "log", 0, 0, false)
		testRefused(t, "rejecting zero page limit", err, ErrInvalid)
		_, err = s.Events(ctx, "log", 0, PageLimit+1, false)
		testRefused(t, "rejecting limit above PageLimit", err, ErrInvalid)
		_, err = s.Events(ctx, "log", -1, 5, false)
		testRefused(t, "rejecting negative cursor", err, ErrInvalid)
		_, err = s.Events(ctx, "nowhere", 0, 5, false)
		testRefused(t, "rejecting missing room", err, ErrNoRoom)
		event, ok, err := s.Event(ctx, "log", "dmessage:1", false)
		testOK(t, "fetching single event by ID", err)
		testTrue(t, "event found by ID", ok)
		testSame(t, "fetched event kind", event.Kind(), KindReply)
		_, ok, err = s.Event(ctx, "log", "never-written", false)
		testOK(t, "querying absent event ID", err)
		testTrue(t, "absent event reports ok=false", !ok)
		_, _, err = s.Event(ctx, "nowhere", "dmessage:1", false)
		testRefused(t, "fetching event from missing room", err, ErrNoRoom)
	})
	t.Run("page byte budget caps returned events", func(t *testing.T) {
		big := testRoom(t, s, "big")
		text := strings.Repeat("x", 250_000)
		for i := range 10 {
			testSay(t, s, big, fmt.Sprintf("big-%d", i), text)
		}
		page, err := s.Events(ctx, "big", 0, 100, false)
		testOK(t, "reading byte-limited page", err)
		size := 0
		for _, event := range page.Events {
			if said, ok := event.Payload.(Message); ok {
				size += len(said.Text)
			}
		}
		if len(page.Events) == 0 || len(page.Events) >= 11 || size > pageBytes || !page.More {
			t.Errorf("byte-limited page of 2.5 MB log: expected 1..10 events <= %d bytes with more=true, got %d events (%d bytes, more=%v)",
				pageBytes, len(page.Events), size, page.More)
		}
		rest, err := s.Events(ctx, "big", page.Cursor, 100, false)
		testOK(t, "reading remainder of log", err)
		testSame(t, "total events across two pages", len(page.Events)+len(rest.Events), 11)
		testTrue(t, "second page reaches end of log", !rest.More)
	})
	t.Run("stop event idempotency and validation", func(t *testing.T) {
		stop, replayed, err := s.Stop(ctx, binding, "stop-1")
		testOK(t, "appending stop event", err)
		testTrue(t, "first stop reports replayed=false", !replayed)
		testSame(t, "stop event kind", stop.Kind(), KindHalt)
		testDeep(t, "stop event payload", stop.Payload, Halt{Cancel: "stop-1"})
		testDeep(t, "stop event actor", stop.Actor, Actor{Kind: ActorHost, ID: authority})
		if !regexp.MustCompile(`^room-stop:[0-9a-f]{32}$`).MatchString(stop.ID) {
			t.Errorf("stop event ID: expected room-stop: plus 32 hex digits, got %q", stop.ID)
		}
		again, replayed, err := s.Stop(ctx, binding, " stop-1 ")
		testOK(t, "replaying stop event", err)
		testTrue(t, "repeated stop reports replayed=true", replayed)
		testSame(t, "replayed stop seq", again.Seq, stop.Seq)
		_, _, err = s.Stop(ctx, binding, "bad id")
		testRefused(t, "rejecting invalid stop ID", err, ErrInvalid)
	})
	t.Run("message attachments are retained permanently on commit", func(t *testing.T) {
		id, err := UserEventID("with-file")
		testOK(t, "deriving event ID for message with file", err)
		draft := Draft{Binding: binding, ID: id, Payload: Message{Thread: "main", Text: "See the notes.", Files: []File{listed}}}
		_, _, err = s.Append(ctx, draft)
		testRefused(t, "rejecting missing file attachment", err, ErrFiles)
		testRefused(t, "missing file triggers ErrChanged", err, ErrChanged)
		soon := time.Now().Add(time.Hour).UnixMilli()
		keep(t, listed, "another-event", "committed", soon)
		refused(t, "rejecting file bound to different event", draft, ErrFiles)
		testExec(t, s, `UPDATE attachments SET event_id = ?, size = 6 WHERE id = ?`, id, listed.ID)
		refused(t, "rejecting file metadata mismatch", draft, ErrFiles)
		testExec(t, s, `UPDATE attachments SET size = 5, state = 'uploaded' WHERE id = ?`, listed.ID)
		refused(t, "rejecting uncommitted file", draft, ErrFiles)
		// Files already committed to the event succeed regardless of expires_at (only background pruning checks expiry).
		testExec(t, s, `UPDATE attachments SET state = 'committed', expires_at = ? WHERE id = ?`, time.Now().Add(-time.Minute).UnixMilli(),
			listed.ID)
		said, replayed, err := s.Append(ctx, draft)
		testOK(t, "appending message with committed file", err)
		testTrue(t, "first file-message append reports replayed=false", !replayed)
		testDeep(t, "file-message payload", said.Payload, draft.Payload)
		expires := testValue[sql.NullInt64](t, s, `SELECT expires_at FROM attachments WHERE id = ?`, listed.ID)
		testTrue(t, "committed attachment clears expires_at", !expires.Valid)
		_, replayed, err = s.Append(ctx, draft)
		testOK(t, "replaying message with file", err)
		testTrue(t, "repeated file-message append reports replayed=true", replayed)
		listing := func(files ...File) Draft { return probe(Message{Thread: "main", Text: "Files.", Files: files}) }
		unnamed := listed
		unnamed.ID = "notes"
		refused(t, "rejecting invalid attachment ID", listing(unnamed), ErrFile)
		image := listed
		image.Kind = FileImage
		refused(t, "rejecting mismatched image kind", listing(image), ErrFile)
		hollow := listed
		hollow.Size = 0
		refused(t, "rejecting zero-byte file", listing(hollow), ErrFile)
		nested := listed
		nested.Name = "folder/notes.txt"
		refused(t, "rejecting file name with path separator", listing(nested), ErrFile)
		refused(t, "rejecting duplicate file reference", listing(listed, listed), ErrFile)
		many := make([]File, MaxMessageFiles+1)
		for i := range many {
			many[i] = listed
			many[i].ID = fmt.Sprintf("att_%032d", i)
		}
		refused(t, "rejecting file count over MaxMessageFiles", listing(many...), ErrFile)
	})
	t.Run("disband retains log and marks committed attachments for expiry", func(t *testing.T) {
		waiting := File{ID: "att_" + strings.Repeat("b", 32), Kind: FileOther, Name: "draft.txt", Size: 7, Mime: "text/plain"}
		soon := time.Now().Add(time.Hour).UnixMilli()
		keep(t, waiting, nil, "uploaded", soon)
		left, err := s.Disband(ctx, binding)
		testOK(t, "disbanding room", err)
		testSame(t, "committed attachment marked disbanded", testValue[string](t, s,
			`SELECT state FROM attachments WHERE id = ?`, listed.ID), "disbanded")
		expires := testValue[sql.NullInt64](t, s, `SELECT expires_at FROM attachments WHERE id = ?`, listed.ID)
		testTrue(t, "disbanded attachment sets expires_at", expires.Valid)
		testSame(t, "disbanded attachment expires_at value", expires.Int64,
			left.Disbanded.UnixMilli()+DisbandedGrace.Milliseconds())
		testSame(t, "uncommitted attachment stays uploaded", testValue[string](t, s,
			`SELECT state FROM attachments WHERE id = ?`, waiting.ID), "uploaded")
		testSame(t, "uncommitted attachment keeps original expires_at", testValue[sql.NullInt64](t, s,
			`SELECT expires_at FROM attachments WHERE id = ?`, waiting.ID).Int64, soon)
		again, replayed, err := s.Append(ctx, hello)
		testOK(t, "replaying message append after disband", err)
		testTrue(t, "replay after disband reports replayed=true", replayed)
		testSame(t, "replayed message seq after disband", again.Seq, 2)
		refused(t, "rejecting new append after disband", probe(Halt{Cancel: "late"}), ErrNoRoom)
		page, err := s.Events(ctx, "log", 0, 100, true)
		testOK(t, "reading disbanded room log", err)
		if n := len(page.Events); n == 0 || page.Events[n-1].Kind() != KindDisbanding {
			t.Errorf("disbanded room log: expected trailing disband event, got %v", testIDs(page.Events))
		}
	})
}

// TestRoomsKeepNoMoreThanTheyMay verifies per-room event/byte caps, host reserve exceptions, store-wide byte eviction, live room limits, and disbanded retention limits.
func TestRoomsKeepNoMoreThanTheyMay(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	authority, err := s.Authority(ctx)
	testOK(t, "reading store authority", err)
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
	t.Run("event count limit and host reserve", func(t *testing.T) {
		testExec(t, s, `UPDATE rooms SET next_seq = ? WHERE id = 'full-count'`, MaxEvents+1)
		_, _, err := s.Append(ctx, message(counted))
		testRefused(t, "rejecting user message at MaxEvents", err, ErrFull)
		_, _, err = s.Append(ctx, outage(counted, false))
		testRefused(t, "rejecting non-reserved host event at MaxEvents", err, ErrFull)
		told, _, err := s.Append(ctx, outage(counted, true))
		testOK(t, "appending reserved host event past MaxEvents", err)
		testSame(t, "reserved host event seq", told.Seq, MaxEvents+1)
		stop, _, err := s.Stop(ctx, counted.Binding(), "stop-1")
		testOK(t, "appending stop event in host reserve", err)
		testSame(t, "reserved stop event seq", stop.Seq, MaxEvents+2)
		testExec(t, s, `UPDATE rooms SET next_seq = ? WHERE id = 'full-count'`, MaxEvents+reserveEvents+1)
		_, _, err = s.Stop(ctx, counted.Binding(), "stop-2")
		testRefused(t, "rejecting stop past reserveEvents", err, ErrFull)
		left, err := s.Disband(ctx, counted.Binding())
		testOK(t, "disbanding room past reserveEvents", err)
		testTrue(t, "disband bypasses reserve limit", left.Event != nil && left.Event.Seq == MaxEvents+reserveEvents+1)
		// Backdate disbanded_at so this room sorts as oldest in later eviction tests.
		testExec(t, s, `UPDATE rooms SET disbanded_at = ? WHERE id = 'full-count'`, time.Now().Add(-time.Hour).UnixMilli())
	})
	t.Run("per-room event byte limit", func(t *testing.T) {
		testExec(t, s, `UPDATE rooms SET event_bytes = ? WHERE id = 'full-bytes'`, maxRoomBytes)
		_, _, err := s.Append(ctx, message(heavy))
		testRefused(t, "rejecting message at maxRoomBytes", err, ErrFull)
		_, _, err = s.Stop(ctx, heavy.Binding(), "stop-1")
		testOK(t, "appending stop at maxRoomBytes", err)
		testExec(t, s, `UPDATE rooms SET event_bytes = 100 WHERE id = 'full-bytes'`)
		_, _, err = s.Append(ctx, message(heavy))
		testOK(t, "appending message once bytes drop below limit", err)
	})
	t.Run("store-wide byte limit evicts oldest disbanded room", func(t *testing.T) {
		_, err := s.Disband(ctx, evicted.Binding())
		testOK(t, "disbanding room for eviction test", err)
		// Backdate before full-count so evicted is purged first to reclaim storage.
		testExec(t, s, `UPDATE rooms SET event_bytes = ?, disbanded_at = ? WHERE id = 'evicted'`, maxStoreBytes,
			time.Now().Add(-2*time.Hour).UnixMilli())
		_, _, err = s.Append(ctx, message(writer))
		testOK(t, "appending succeeds by evicting expired disbanded room", err)
		_, err = s.Room(ctx, "evicted", true)
		testRefused(t, "evicted room reports ErrExpired", err, ErrExpired)
		_, err = s.Room(ctx, "full-count", true)
		testOK(t, "newer disbanded room stays intact", err)
		testExec(t, s, `UPDATE rooms SET event_bytes = ? WHERE id = 'full-bytes'`, maxStoreBytes)
		_, _, err = s.Append(ctx, message(writer))
		testRefused(t, "rejecting message when live rooms fill store budget", err, ErrFull)
		_, _, err = s.Stop(ctx, writer.Binding(), "stop-1")
		testOK(t, "appending stop succeeds despite full store budget", err)
		_, err = s.Room(ctx, "full-count", true)
		testOK(t, "disbanded room preserved after rolled-back full error", err)
		testExec(t, s, `UPDATE rooms SET event_bytes = 100 WHERE id = 'full-bytes'`)
	})
	t.Run("live room cap", func(t *testing.T) {
		living := testValue[int](t, s, `SELECT COUNT(*) FROM rooms WHERE disbanded_at IS NULL`)
		testOK(t, "filling live room quota", s.write(ctx, func(x *tx) error {
			for i := living; i < maxLive; i++ {
				if _, err := x.ExecContext(ctx, `INSERT INTO rooms (id, name, members, authority, created_at, updated_at) VALUES (?, 'Filler', `+
					`'[]', ?, ?, ?)`, fmt.Sprintf("filler-%03d", i), authority, x.stamp(), x.stamp()); err != nil {
					return err
				}
			}
			return nil
		}))
		_, _, err := s.Create(ctx, Spec{ID: "one-too-many", Name: "One too many", Members: testMembers()})
		testRefused(t, "rejecting creation past maxLive", err, ErrFull)
		hosted, err := s.Hosted(ctx)
		testOK(t, "listing hosted rooms at cap", err)
		testSame(t, "hosted room count at cap", len(hosted), maxLive)
	})
	t.Run("disbanded room count cap", func(t *testing.T) {
		testOK(t, "filling disbanded room quota", s.write(ctx, func(x *tx) error {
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
		testOK(t, "pruning excess disbanded rooms", err)
		testSame(t, "pruned excess room count", removed, 2)
		_, err = s.Room(ctx, "full-count", true)
		testRefused(t, "oldest disbanded room pruned", err, ErrExpired)
		_, err = s.Room(ctx, "gone-0000", true)
		testRefused(t, "second oldest disbanded room pruned", err, ErrExpired)
		_, err = s.Room(ctx, "gone-0001", true)
		testOK(t, "newest maxDisbanded room retained", err)
		testSame(t, "retained disbanded room count", testValue[int](t, s, `SELECT COUNT(*) FROM rooms WHERE disbanded_at IS NOT NULL`), maxDisbanded)
	})
}

// TestTheRepliesMembersOwe exercises leases, task queues, state transitions, cancellation, approval waits, stalls, and sessions.
func TestTheRepliesMembersOwe(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	authority, err := s.Authority(ctx)
	testOK(t, "reading store authority", err)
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
		testOK(t, fmt.Sprintf("starting task %d", n), err)
		attempts[n] = attempt
		return attempt
	}
	waiting := func(t *testing.T) []Ask {
		t.Helper()
		asks, err := s.Waiting(ctx, "work")
		testOK(t, "listing pending approvals", err)
		return asks
	}
	stalled := func(t *testing.T) Stall {
		t.Helper()
		stall, err := s.Stalled(ctx, "work")
		testOK(t, "reading room preparation stall", err)
		return stall
	}
	t.Run("single active lease holder per room", func(t *testing.T) {
		taken, err := s.Acquire(ctx, binding, "p1", LeaseTTL)
		testOK(t, "acquiring free lease", err)
		testDeep(t, "lease binding", taken.Binding, binding)
		testSame(t, "lease owner process", taken.Process, "p1")
		testSame(t, "initial lease generation", taken.Generation, 1)
		testTrue(t, "initial lease reports Reclaimed=false", !taken.Reclaimed)
		testTrue(t, "lease expiry set in future", taken.Expires.After(time.Now()))
		again, err := s.Acquire(ctx, binding, "p1", LeaseTTL)
		testOK(t, "re-acquiring own lease", err)
		testSame(t, "generation unchanged on re-acquire", again.Generation, 1)
		testTrue(t, "re-acquire reports Reclaimed=false", !again.Reclaimed)
		testTrue(t, "re-acquire extends expiry", !again.Expires.Before(taken.Expires))
		_, err = s.Acquire(ctx, binding, "p2", LeaseTTL)
		testRefused(t, "rejecting competing lease holder", err, ErrLeaseHeld)
		row, held, err := s.Lease(ctx, "work")
		testOK(t, "reading active lease", err)
		testTrue(t, "lease reports held=true", held)
		testSame(t, "stored lease process", row.Process, "p1")
		renewed, err := s.Renew(ctx, taken, 2*LeaseTTL)
		testOK(t, "renewing lease", err)
		testTrue(t, "renewed lease extends expiry", renewed.Expires.After(again.Expires))
		shorter, err := s.Renew(ctx, taken, time.Second)
		testOK(t, "renewing with shorter TTL", err)
		testTrue(t, "renew never shortens expiry", !shorter.Expires.Before(renewed.Expires))
		_, err = s.Acquire(ctx, foreign, "p1", LeaseTTL)
		testRefused(t, "rejecting lease for wrong authority", err, ErrAuthority)
		_, err = s.Acquire(ctx, Binding{Room: "nowhere", Authority: authority, Epoch: 1}, "p1", LeaseTTL)
		testRefused(t, "rejecting lease for missing room", err, ErrNoRoom)
		_, err = s.Acquire(ctx, binding, "p1", 0)
		testRefused(t, "rejecting non-positive lease TTL", err, ErrInvalid)
		_, err = s.Acquire(ctx, binding, "bad id", LeaseTTL)
		testRefused(t, "rejecting invalid process ID", err, ErrInvalid)
		_, err = s.Renew(ctx, taken, 0)
		testRefused(t, "rejecting non-positive renewal TTL", err, ErrInvalid)
		other := taken
		other.Generation = 7
		_, err = s.Renew(ctx, other, LeaseTTL)
		testRefused(t, "rejecting stale lease generation on renew", err, ErrStaleLease)
		testOK(t, "releasing lease", s.Release(ctx, taken))
		_, held, err = s.Lease(ctx, "work")
		testOK(t, "reading released lease", err)
		testTrue(t, "released lease reports held=false", !held)
		testOK(t, "releasing already-free lease is idempotent", s.Release(ctx, taken))
		_, err = s.Renew(ctx, taken, LeaseTTL)
		testRefused(t, "rejecting renew after release", err, ErrStaleLease)
		next, err := s.Acquire(ctx, binding, "p2", testHold)
		testOK(t, "acquiring lease after release", err)
		testSame(t, "new lease owner process", next.Process, "p2")
		testSame(t, "incremented lease generation", next.Generation, 2)
		testTrue(t, "acquiring released lease reports Reclaimed=true", next.Reclaimed)
		testRefused(t, "rejecting release by prior holder", s.Release(ctx, taken), ErrStaleLease)
		lease = next
	})
	t.Run("expired lease takeover", func(t *testing.T) {
		short := testRoom(t, s, "short")
		first, err := s.Acquire(ctx, short.Binding(), "p1", 30*time.Millisecond)
		testOK(t, "acquiring short lease", err)
		time.Sleep(80 * time.Millisecond)
		_, held, err := s.Lease(ctx, "short")
		testOK(t, "checking expired lease", err)
		testTrue(t, "expired lease reports held=false", !held)
		_, err = s.Renew(ctx, first, LeaseTTL)
		testRefused(t, "rejecting renew on expired lease", err, ErrStaleLease)
		testRefused(t, "rejecting release on expired lease", s.Release(ctx, first), ErrStaleLease)
		second, err := s.Acquire(ctx, short.Binding(), "p2", LeaseTTL)
		testOK(t, "reclaiming expired lease", err)
		testSame(t, "reclaimed lease generation", second.Generation, 2)
		testTrue(t, "reclaimed lease reports Reclaimed=true", second.Reclaimed)
	})
	t.Run("task admission idempotency and validation", func(t *testing.T) {
		identity, work, at := ident(1), testWork("ann", asked, 1), testLatest(t, s, "work")
		task, err := s.Admit(ctx, identity, work, at)
		testOK(t, "admitting task", err)
		testDeep(t, "admitted task identity", task.Identity, identity)
		testDeep(t, "admitted task work", task.Work, work)
		testSame(t, "initial task status", task.Status, Queued)
		testSame(t, "initial task generation", task.Generation, 0)
		testSame(t, "initial task cancel count", task.Cancels, 0)
		testSame(t, "work digest hex length", len(task.Digest), 64)
		testTrue(t, "initial task result is nil", task.Result == nil)
		testTrue(t, "initial timestamps set only for Created", !task.Created.IsZero() && task.Started.IsZero() &&
			task.Finished.IsZero() && task.Lost.IsZero())
		testDeep(t, "task coordinates", task.Coordinates(), Coordinates{Discussion: asked.ID, Thread: "main", Member: "ann",
			Round: 1, Task: identity.Task, Turn: identity.Turn})
		again, err := s.Admit(ctx, identity, work, at)
		testOK(t, "re-admitting identical task", err)
		testDeep(t, "re-admitted task matches original", again, task)
		other := work
		other.Prompt = "Answer differently."
		_, err = s.Admit(ctx, identity, other, at)
		testRefused(t, "rejecting conflicting work for existing task ID", err, ErrTaskTaken)
		twin := identity
		twin.Task = "dtask:twin"
		_, err = s.Admit(ctx, twin, work, at)
		testRefused(t, "rejecting second task for same turn", err, ErrTaskTaken)
		fresh := ident(99)
		stranger := work
		stranger.Member = "zed"
		_, err = s.Admit(ctx, fresh, stranger, at)
		testRefused(t, "rejecting task for unseated member", err, ErrInvalid)
		created := work
		created.Discussion, created.Source, created.Input = "system:room-created", 1, Input{Seqs: []int64{1}}
		_, err = s.Admit(ctx, fresh, created, at)
		testRefused(t, "rejecting task targeting non-message event", err, ErrInvalid)
		misnamed := work
		misnamed.Discussion = "user:elsewhere"
		_, err = s.Admit(ctx, fresh, misnamed, at)
		testRefused(t, "rejecting task with mismatched discussion ID", err, ErrInvalid)
		sideways := fresh
		sideways.Thread = "side"
		_, err = s.Admit(ctx, sideways, work, at)
		testRefused(t, "rejecting task on wrong thread", err, ErrInvalid)
		ahead := work
		ahead.Seen = asked.Seq + 1000
		_, err = s.Admit(ctx, fresh, ahead, at)
		testRefused(t, "rejecting task with seen past log tail", err, ErrInvalid)
		unordered := work
		unordered.Input = Input{Watermark: asked.Seq, Seqs: []int64{asked.Seq}}
		_, err = s.Admit(ctx, fresh, unordered, at)
		testRefused(t, "rejecting task inputting already-seen seq", err, ErrInvalid)
		silent := work
		silent.Prompt = "  "
		_, err = s.Admit(ctx, fresh, silent, at)
		testRefused(t, "rejecting task with blank prompt", err, ErrInvalid)
		nowhere := fresh
		nowhere.Room = "nowhere"
		_, err = s.Admit(ctx, nowhere, work, at)
		testRefused(t, "rejecting task for missing room", err, ErrNoRoom)
		_, err = s.Admit(ctx, fresh, work, at-1)
		testRefused(t, "rejecting stale plannedLatest", err, ErrChanged)
		_, err = s.Admit(ctx, fresh, work, -1)
		testRefused(t, "rejecting negative plannedLatest", err, ErrInvalid)
		replay, err := s.Admit(ctx, identity, work, at-1)
		testOK(t, "replaying admit succeeds despite newer log events", err)
		testDeep(t, "replayed admit returns original task", replay, task)
	})
	t.Run("ordered single-task execution under active lease", func(t *testing.T) {
		second := testAdmit(t, s, 2, "bob", asked)
		_, err := s.Start(ctx, second.Identity, lease, 0)
		testRefused(t, "rejecting out-of-order task start", err, ErrTransition)
		_, err = s.Start(ctx, ident(1), lease, 5)
		testRefused(t, "rejecting start with stale cancel count", err, ErrStaleTask)
		elsewhere := lease
		elsewhere.Room = "short"
		_, err = s.Start(ctx, ident(1), elsewhere, 0)
		testRefused(t, "rejecting lease for wrong room", err, ErrInvalid)
		old := lease
		old.Generation = 1
		_, err = s.Start(ctx, ident(1), old, 0)
		testRefused(t, "rejecting superseded lease generation", err, ErrStaleLease)
		attempt := start(t, 1)
		testSame(t, "initial attempt generation", attempt.Generation, 1)
		testSame(t, "initial attempt cancel count", attempt.Cancels, 0)
		running, err := s.Task(ctx, ident(1))
		testOK(t, "reading running task", err)
		testSame(t, "running task status", running.Status, Running)
		testSame(t, "running task authority", running.RunAuthority, authority)
		testSame(t, "running task process", running.RunProcess, "p2")
		testSame(t, "running task lease generation", running.RunLease, lease.Generation)
		testTrue(t, "running task sets Started timestamp", !running.Started.IsZero())
		_, err = s.Start(ctx, ident(1), lease, 0)
		testRefused(t, "rejecting duplicate start on running task", err, ErrTransition)
		_, err = s.Start(ctx, second.Identity, lease, 0)
		testRefused(t, "rejecting concurrent second task in room", err, ErrTransition)
		testRefused(t, "rejecting lease release while task runs", s.Release(ctx, lease), ErrTransition)
	})
	t.Run("task settlement idempotency and conflict detection", func(t *testing.T) {
		attempt, result := attempts[1], Result{Message: "msg-1", Text: "I think so."}
		settled, err := s.Settle(ctx, attempt, "settle:1", Settled, result)
		testOK(t, "settling running task", err)
		testSame(t, "settled task status", settled.Status, Settled)
		testSame(t, "settled task settlement ID", settled.Settlement, "settle:1")
		testSame(t, "settled task outcome", settled.Outcome, Settled)
		testTrue(t, "settled task sets Finished timestamp", !settled.Finished.IsZero())
		if settled.Result == nil {
			t.Fatalf("settling task: expected stored Result, got nil")
		}
		testDeep(t, "settled task result", *settled.Result, result)
		again, err := s.Settle(ctx, attempt, "settle:1", Settled, result)
		testOK(t, "idempotent task settlement", err)
		testDeep(t, "idempotent settlement matches original", again, settled)
		_, err = s.Settle(ctx, attempt, "settle:1", Settled, Result{Text: "Something else."})
		testRefused(t, "rejecting conflicting result on settlement replay", err, ErrTaskTaken)
		_, err = s.Settle(ctx, attempt, "settle:other", Settled, result)
		testRefused(t, "rejecting conflicting settlement ID on replay", err, ErrTaskTaken)
		_, err = s.Settle(ctx, attempt, "settle:1", "done", result)
		testRefused(t, "rejecting invalid settlement outcome", err, ErrInvalid)
		_, err = s.Settle(ctx, attempt, "bad id", Settled, result)
		testRefused(t, "rejecting invalid settlement ID", err, ErrInvalid)
	})
	t.Run("requeue deferral retry and queued cancellation", func(t *testing.T) {
		first := start(t, 2)
		wrong := first
		wrong.Generation = 9
		_, err := s.Settle(ctx, wrong, "settle:2", Settled, Result{})
		testRefused(t, "rejecting settle on stale generation", err, ErrStaleTask)
		back, err := s.RequeueRunning(ctx, first)
		testOK(t, "requeuing running task", err)
		testSame(t, "requeued task status", back.Status, Queued)
		testSame(t, "requeued task retains generation", back.Generation, 1)
		testTrue(t, "requeued task clears run binding and Started", back.RunAuthority == "" && back.RunProcess == "" && back.RunLease == 0 &&
			back.Started.IsZero())
		again, err := s.RequeueRunning(ctx, first)
		testOK(t, "idempotent running requeue", err)
		testDeep(t, "idempotent requeue matches", again, back)
		second := start(t, 2)
		testSame(t, "restarted task increments generation", second.Generation, 2)
		_, err = s.RequeueRunning(ctx, first)
		testRefused(t, "rejecting requeue of stale generation", err, ErrStaleTask)
		_, err = s.DeferRunning(ctx, second, "   ")
		testRefused(t, "rejecting deferral without reason", err, ErrInvalid)
		off, err := s.DeferRunning(ctx, second, " The member is busy. ")
		testOK(t, "deferring running task", err)
		testSame(t, "deferred task status", off.Status, Deferred)
		if off.Result == nil {
			t.Fatalf("deferring task: expected reason stored in Result, got nil")
		}
		testDeep(t, "deferred task result", *off.Result, Result{Reason: "The member is busy.", Retryable: true})
		testTrue(t, "deferred task sets Finished timestamp", !off.Finished.IsZero())
		same, err := s.DeferRunning(ctx, second, "The member is busy.")
		testOK(t, "idempotent deferral", err)
		testDeep(t, "idempotent deferral matches", same, off)
		_, err = s.RequeueDeferred(ctx, ident(2), foreign, 2, 0)
		testRefused(t, "rejecting deferred requeue from wrong authority", err, ErrAuthority)
		_, err = s.RequeueDeferred(ctx, ident(2), binding, 0, 0)
		testRefused(t, "rejecting deferred requeue with generation 0", err, ErrInvalid)
		_, err = s.RequeueDeferred(ctx, ident(2), binding, 1, 0)
		testRefused(t, "rejecting deferred requeue with stale generation", err, ErrStaleTask)
		queued, err := s.RequeueDeferred(ctx, ident(2), binding, 2, 0)
		testOK(t, "requeuing deferred task", err)
		testSame(t, "requeued deferred task status", queued.Status, Queued)
		testTrue(t, "requeued deferred task clears Result and Finished", queued.Result == nil && queued.Finished.IsZero())
		_, err = s.RequeueDeferred(ctx, ident(2), binding, 2, 0)
		testRefused(t, "rejecting duplicate deferred requeue", err, ErrStaleTask)
		_, err = s.Cancel(ctx, ident(2), "stop-a", 3)
		testRefused(t, "rejecting cancel with stale cancel count", err, ErrStaleTask)
		cancelled, err := s.Cancel(ctx, ident(2), "stop-a", 0)
		testOK(t, "cancelling queued task", err)
		testSame(t, "cancelled task status", cancelled.Status, Cancelled)
		testSame(t, "cancelled task cancel count", cancelled.Cancels, 1)
		testSame(t, "cancelled task cancel ID", cancelled.Cancel, "stop-a")
		testTrue(t, "cancelled task sets Finished timestamp", !cancelled.Finished.IsZero())
		repeat, err := s.Cancel(ctx, ident(2), "stop-a", 0)
		testOK(t, "idempotent cancel", err)
		testDeep(t, "idempotent cancel matches", repeat, cancelled)
		_, err = s.Cancel(ctx, ident(2), "stop-b", 1)
		testRefused(t, "rejecting conflicting cancel after completion", err, ErrTransition)
		_, err = s.Cancel(ctx, ident(2), "bad id", 1)
		testRefused(t, "rejecting cancel with invalid ID", err, ErrInvalid)
	})
	t.Run("two-phase stop for running task and late settlement race", func(t *testing.T) {
		testAdmit(t, s, 3, "ann", asked)
		testAdmit(t, s, 4, "bob", asked)
		attempt := start(t, 3)
		_, err := s.Cancel(ctx, ident(3), "stop-c", 0)
		testRefused(t, "rejecting direct cancel of running task", err, ErrTransition)
		stopping, err := s.BeginStop(ctx, ident(3), "stop-c", 0)
		testOK(t, "beginning stop for running task", err)
		testSame(t, "stopping task status", stopping.Status, Stopping)
		testSame(t, "stopping task cancel count", stopping.Cancels, 1)
		testSame(t, "stopping task cancel ID", stopping.Cancel, "stop-c")
		again, err := s.BeginStop(ctx, ident(3), "stop-c", 0)
		testOK(t, "idempotent BeginStop", err)
		testDeep(t, "idempotent BeginStop matches", again, stopping)
		_, err = s.BeginStop(ctx, ident(3), "stop-d", 0)
		testRefused(t, "rejecting competing stop ID", err, ErrStaleTask)
		_, err = s.BeginStop(ctx, ident(4), "stop-d", 0)
		testRefused(t, "rejecting BeginStop on queued task", err, ErrTransition)
		_, err = s.BeginStop(ctx, ident(1), "stop-d", 0)
		testRefused(t, "rejecting BeginStop on completed task", err, ErrTransition)
		_, err = s.Settle(ctx, attempt, "settle:3", Settled, Result{Text: "Too late."})
		testRefused(t, "rejecting normal settle on stopping task", err, ErrStaleTask)
		_, err = s.Start(ctx, ident(4), lease, 0)
		testRefused(t, "rejecting new start while another task stops", err, ErrTransition)
		_, err = s.CompleteStop(ctx, ident(3), "stop-x", 1)
		testRefused(t, "rejecting CompleteStop with wrong cancel ID", err, ErrStaleTask)
		_, err = s.CompleteStop(ctx, ident(3), "stop-c", 0)
		testRefused(t, "rejecting CompleteStop with stale cancel count", err, ErrStaleTask)
		done, err := s.CompleteStop(ctx, ident(3), "stop-c", 1)
		testOK(t, "completing stop", err)
		testSame(t, "stopped task status", done.Status, Cancelled)
		testSame(t, "stopped task cancel ID", done.Cancel, "stop-c")
		repeat, err := s.CompleteStop(ctx, ident(3), "stop-c", 1)
		testOK(t, "idempotent CompleteStop", err)
		testDeep(t, "idempotent CompleteStop matches", repeat, done)
		start(t, 4)
		_, err = s.BeginStop(ctx, ident(4), "stop-e", 0)
		testOK(t, "beginning stop for task 4", err)
		failure := Result{Error: "The model gave no answer.", Reason: "rate_limit"}
		_, err = s.SettleStopping(ctx, ident(4), lease, 0, 1, "settle:4", Failed, failure)
		testRefused(t, "rejecting SettleStopping with generation 0", err, ErrInvalid)
		_, err = s.SettleStopping(ctx, ident(4), lease, 2, 1, "settle:4", Failed, failure)
		testRefused(t, "rejecting SettleStopping with wrong generation", err, ErrStaleTask)
		failed, err := s.SettleStopping(ctx, ident(4), lease, 1, 1, "settle:4", Failed, failure)
		testOK(t, "settling stopping task when result arrives before stop ack", err)
		testSame(t, "task status after failure while stopping", failed.Status, Failed)
		testSame(t, "outcome on failure while stopping", failed.Outcome, Failed)
		if failed.Result == nil {
			t.Fatalf("settling stopping task: expected failure Result, got nil")
		}
		testDeep(t, "failure Result while stopping", *failed.Result, failure)
		twice, err := s.SettleStopping(ctx, ident(4), lease, 1, 1, "settle:4", Failed, failure)
		testOK(t, "idempotent SettleStopping", err)
		testDeep(t, "idempotent SettleStopping matches", twice, failed)
	})
	t.Run("lease takeover recovery and indeterminate resolution", func(t *testing.T) {
		testAdmit(t, s, 5, "ann", asked)
		attempt := start(t, 5)
		testOK(t, "recording approval wait", s.Wait(ctx, Ask{Room: "work", Member: "ann", Task: ident(5).Task, Generation: 1,
			Session: "sess-5", Request: "req-5", Choices: []string{"once", "deny"}}))
		before := lease
		var queued, lost []Identity
		lease, queued, lost = testTakeOver(t, s, found, "p3")
		testSame(t, "incremented lease generation after takeover", lease.Generation, before.Generation+1)
		testSame(t, "no queued tasks recovered", len(queued), 0)
		testDeep(t, "indeterminate tasks after takeover", lost, []Identity{ident(5)})
		_, err := s.Settle(ctx, attempt, "settle:5", Settled, Result{Text: "Too late."})
		testRefused(t, "rejecting settle under reclaimed lease", err, ErrStaleLease)
		_, err = s.Renew(ctx, before, LeaseTTL)
		testRefused(t, "rejecting renew under reclaimed lease", err, ErrStaleLease)
		_, _, err = s.Recover(ctx, before)
		testRefused(t, "rejecting recover under reclaimed lease", err, ErrStaleLease)
		unknown, err := s.Task(ctx, ident(5))
		testOK(t, "reading indeterminate task", err)
		testSame(t, "task status after lease takeover", unknown.Status, Indeterminate)
		testTrue(t, "indeterminate task sets Lost timestamp", !unknown.Lost.IsZero())
		testSame(t, "approvals cleared on indeterminate transition", len(waiting(t)), 0)
		queued, lost, err = s.Recover(ctx, lease)
		testOK(t, "idempotent Recover", err)
		testSame(t, "no queued tasks on second recover", len(queued), 0)
		testDeep(t, "indeterminate tasks remain listed on second recover", lost, []Identity{ident(5)})
		testAdmit(t, s, 6, "bob", asked)
		_, err = s.Start(ctx, ident(6), lease, 0)
		testRefused(t, "rejecting new task start while indeterminate task exists", err, ErrTransition)
		_, err = s.Resolve(ctx, ident(5), binding, 9, 0, "resolve:5", Settled, Result{Text: "Found."})
		testRefused(t, "rejecting resolve with wrong generation", err, ErrStaleTask)
		_, err = s.Resolve(ctx, ident(5), foreign, 1, 0, "resolve:5", Settled, Result{Text: "Found."})
		testRefused(t, "rejecting resolve from wrong authority", err, ErrAuthority)
		_, err = s.Resolve(ctx, ident(5), binding, 0, 0, "resolve:5", Settled, Result{Text: "Found."})
		testRefused(t, "rejecting resolve with generation 0", err, ErrInvalid)
		resolved, err := s.Resolve(ctx, ident(5), binding, 1, 0, "resolve:5", Settled, Result{Text: "Found."})
		testOK(t, "resolving indeterminate task", err)
		testSame(t, "resolved task status", resolved.Status, Settled)
		repeat, err := s.Resolve(ctx, ident(5), binding, 1, 0, "resolve:5", Settled, Result{Text: "Found."})
		testOK(t, "idempotent Resolve", err)
		testDeep(t, "idempotent Resolve matches", repeat, resolved)
		_, err = s.Resolve(ctx, ident(5), binding, 1, 0, "resolve:5", Settled, Result{Text: "Something else."})
		testRefused(t, "rejecting conflicting Resolve replay", err, ErrTaskTaken)

		start(t, 6)
		lease, _, lost = testTakeOver(t, s, found, "p3")
		testDeep(t, "indeterminate task after same-process reclaim", lost, []Identity{ident(6)})
		_, err = s.ResolveCancel(ctx, ident(6), binding, 2, 0, "stop-f")
		testRefused(t, "rejecting ResolveCancel with wrong generation", err, ErrStaleTask)
		dropped, err := s.ResolveCancel(ctx, ident(6), binding, 1, 0, "stop-f")
		testOK(t, "cancelling indeterminate task via ResolveCancel", err)
		testSame(t, "ResolveCancel task status", dropped.Status, Cancelled)
		testSame(t, "ResolveCancel cancel count", dropped.Cancels, 1)
		testSame(t, "ResolveCancel cancel ID", dropped.Cancel, "stop-f")
		repeat, err = s.ResolveCancel(ctx, ident(6), binding, 1, 0, "stop-f")
		testOK(t, "idempotent ResolveCancel", err)
		testDeep(t, "idempotent ResolveCancel matches", repeat, dropped)

		testAdmit(t, s, 7, "ann", asked)
		start(t, 7)
		lease, _, lost = testTakeOver(t, s, found, "p4")
		testDeep(t, "indeterminate task 7 after reclaim", lost, []Identity{ident(7)})
		_, err = s.Requeue(ctx, ident(7), binding, 1, 1)
		testRefused(t, "rejecting Requeue with stale cancel count", err, ErrStaleTask)
		back, err := s.Requeue(ctx, ident(7), binding, 1, 0)
		testOK(t, "requeuing indeterminate task", err)
		testSame(t, "requeued indeterminate task status", back.Status, Queued)
		testTrue(t, "requeued task clears Lost and lease fields", back.Lost.IsZero() && back.RunProcess == "" &&
			back.RunLease == 0)
		_, err = s.Requeue(ctx, ident(7), binding, 1, 0)
		testRefused(t, "rejecting duplicate Requeue", err, ErrStaleTask)
		retry := start(t, 7)
		testSame(t, "restarted task generation", retry.Generation, 2)
		_, err = s.Settle(ctx, retry, "settle:7", Settled, Result{Text: "The second try."})
		testOK(t, "settling retried task", err)

		testAdmit(t, s, 8, "bob", asked)
		start(t, 8)
		before = lease
		lease, _, lost = testTakeOver(t, s, found, "p5")
		testDeep(t, "indeterminate task 8 after reclaim", lost, []Identity{ident(8)})
		_, err = s.Defer(ctx, ident(8), before, 1, 0, "outcome_unknown")
		testRefused(t, "rejecting Defer under reclaimed lease", err, ErrStaleLease)
		_, err = s.Defer(ctx, ident(8), lease, 1, 0, "two words")
		testRefused(t, "rejecting Defer with multi-word reason", err, ErrInvalid)
		_, err = s.Defer(ctx, ident(8), lease, 3, 0, "outcome_unknown")
		testRefused(t, "rejecting Defer with wrong generation", err, ErrStaleTask)
		off, err := s.Defer(ctx, ident(8), lease, 1, 0, "outcome_unknown")
		testOK(t, "deferring indeterminate task", err)
		testSame(t, "deferred task status", off.Status, Deferred)
		if off.Result == nil {
			t.Fatalf("deferring indeterminate task: expected Result, got nil")
		}
		testDeep(t, "deferred indeterminate task result", *off.Result, Result{Reason: "outcome_unknown", Retryable: true})
		repeat, err = s.Defer(ctx, ident(8), lease, 1, 0, "outcome_unknown")
		testOK(t, "idempotent Defer", err)
		testDeep(t, "idempotent Defer matches", repeat, off)
		dropped, err = s.Cancel(ctx, ident(8), "stop-g", 0)
		testOK(t, "cancelling deferred task", err)
		testSame(t, "cancelled deferred task status", dropped.Status, Cancelled)

		testAdmit(t, s, 9, "ann", asked)
		start(t, 9)
		testAdmit(t, s, 10, "ann", asked)
		lease, queued, lost = testTakeOver(t, s, found, "p6")
		testDeep(t, "recovered queued task", queued, []Identity{ident(10)})
		testDeep(t, "indeterminate task 9 after reclaim", lost, []Identity{ident(9)})
		stopping, err := s.BeginStop(ctx, ident(9), "stop-h", 0)
		testOK(t, "beginning stop on indeterminate task", err)
		testSame(t, "stopping indeterminate task status", stopping.Status, Stopping)
		done, err := s.CompleteStop(ctx, ident(9), "stop-h", 1)
		testOK(t, "completing stop on indeterminate task", err)
		testSame(t, "completed stop status on indeterminate task", done.Status, Cancelled)
	})
	t.Run("task ordering status filtering and turn lookup", func(t *testing.T) {
		all, err := s.Tasks(ctx, "work")
		testOK(t, "listing room tasks", err)
		var ids, standings []string
		for _, task := range all {
			ids, standings = append(ids, task.Task), append(standings, task.Status)
		}
		var want []string
		for n := 1; n <= 10; n++ {
			want = append(want, ident(n).Task)
		}
		testDeep(t, "task IDs in queue order", ids, want)
		testDeep(t, "task statuses", standings, []string{Settled, Cancelled, Cancelled, Failed, Settled, Cancelled, Settled,
			Cancelled, Cancelled, Queued})
		some, err := s.Tasks(ctx, "work", Queued, Running)
		testOK(t, "filtering tasks by status", err)
		if len(some) != 1 || some[0].Task != ident(10).Task {
			t.Errorf("filtered tasks: expected [task 10], got %d tasks", len(some))
		}
		_, err = s.Tasks(ctx, "work", "odd")
		testRefused(t, "rejecting unknown status filter", err, ErrInvalid)
		counts, err := s.Counts(ctx, "work")
		testOK(t, "counting room tasks", err)
		testDeep(t, "task status counts", counts, map[string]int{Settled: 3, Cancelled: 5, Failed: 1, Queued: 1})
		_, err = s.Task(ctx, ident(404))
		testRefused(t, "rejecting missing task", err, ErrNoTask)
		wrong := ident(1)
		wrong.Turn = "turn-other"
		_, err = s.Task(ctx, wrong)
		testRefused(t, "rejecting task lookup with wrong turn", err, ErrTaskTaken)
		byTurn, ok, err := s.TaskOfTurn(ctx, Identity{Room: "work", Thread: "main", Turn: ident(1).Turn})
		testOK(t, "looking up task by turn", err)
		testTrue(t, "task found by turn", ok)
		testSame(t, "task ID from turn lookup", byTurn.Task, ident(1).Task)
		_, ok, err = s.TaskOfTurn(ctx, Identity{Room: "work", Thread: "main", Turn: "turn-none"})
		testOK(t, "looking up absent turn", err)
		testTrue(t, "absent turn reports ok=false", !ok)
		testTrue(t, "Ended helper classification", Ended(Settled) && Ended(Failed) && Ended(Cancelled) && !Ended(Queued) && !Ended(Running) &&
			!Ended(Stopping) && !Ended(Indeterminate) && !Ended(Deferred))
		testSame(t, "Origin formatting", Origin(ident(1), 2), "work/"+ident(1).Task+"/2")
	})
	t.Run("approval wait prompt lifecycle", func(t *testing.T) {
		attempt := start(t, 10)
		ask := Ask{Room: "work", Member: "ann", Task: ident(10).Task, Generation: 1, Session: "sess-10", Request: "req-1",
			Command: "rm -rf build", Reason: "It deletes files.", Choices: []string{"once", "deny"}, Deadline: time.Now().Add(time.Hour)}
		testOK(t, "recording approval wait", s.Wait(ctx, ask))
		asks := waiting(t)
		if len(asks) != 1 {
			t.Fatalf("pending approvals: expected 1, got %d", len(asks))
		}
		noted := asks[0]
		testTrue(t, "stored approval fields match", noted.Room == "work" && noted.Member == "ann" && noted.Task == ask.Task &&
			noted.Generation == 1 && noted.Session == "sess-10" && noted.Request == "req-1" && noted.Command == "rm -rf build" &&
			noted.Reason == "It deletes files." && noted.Title == "")
		testDeep(t, "stored approval choices", noted.Choices, []string{"once", "deny"})
		testSame(t, "stored approval deadline", noted.Deadline.UnixMilli(), ask.Deadline.UnixMilli())
		testTrue(t, "new approval starts unanswered", noted.Choice == "" && noted.Answered.IsZero() && !noted.Asked.IsZero())
		other := ask
		other.Generation = 2
		testRefused(t, "rejecting wait for wrong generation", s.Wait(ctx, other), ErrStaleTask)
		over := ask
		over.Task = ident(1).Task
		testRefused(t, "rejecting wait for settled task", s.Wait(ctx, over), ErrStaleTask)
		mute := ask
		mute.Choices = nil
		testRefused(t, "rejecting wait with empty choices", s.Wait(ctx, mute), ErrInvalid)
		nowhere := ask
		nowhere.Room = "nowhere"
		testRefused(t, "rejecting wait for missing room", s.Wait(ctx, nowhere), ErrNoRoom)
		_, err := s.Answer(ctx, "work", "ann", ask.Task, 1, "req-1", "maybe")
		testRefused(t, "rejecting invalid approval choice", err, ErrInvalid)
		_, err = s.Answer(ctx, "work", "ann", ask.Task, 1, "req-0", "once")
		testRefused(t, "rejecting wrong request ID", err, ErrNoAsk)
		_, err = s.Answer(ctx, "work", "bob", ask.Task, 1, "req-1", "once")
		testRefused(t, "rejecting wrong member", err, ErrNoAsk)
		_, err = s.Answer(ctx, "work", "ann", ask.Task, 2, "req-1", "once")
		testRefused(t, "rejecting wrong generation on answer", err, ErrNoAsk)
		answered, err := s.Answer(ctx, "work", "ann", ask.Task, 1, "req-1", "once")
		testOK(t, "answering approval", err)
		testTrue(t, "answered approval records choice and timestamp", answered.Choice == "once" && !answered.Answered.IsZero())
		again, err := s.Answer(ctx, "work", "ann", ask.Task, 1, "req-1", "once")
		testOK(t, "idempotent Answer", err)
		testSame(t, "idempotent choice preserved", again.Choice, "once")
		_, err = s.Answer(ctx, "work", "ann", ask.Task, 1, "req-1", "deny")
		testRefused(t, "rejecting conflicting answer", err, ErrNoAsk)
		testOK(t, "idempotent Wait preserves existing answer", s.Wait(ctx, ask))
		asks = waiting(t)
		if len(asks) != 1 || asks[0].Choice != "once" {
			t.Errorf("Wait replay: expected choice preserved as once, got %+v", asks)
		}
		standings, err := s.Standings(ctx)
		testOK(t, "reading room standings", err)
		glance := standings["work"]
		testDeep(t, "active task counts in standings", glance.Counts, map[string]int{Running: 1})
		testSame(t, "unanswered approval count after answer", glance.Asks, 0)
		testTrue(t, "room standings show held and not stalled", glance.Held && !glance.Stalled)
		next := ask
		next.Request = "req-2"
		testOK(t, "recording replacement approval request", s.Wait(ctx, next))
		asks = waiting(t)
		if len(asks) != 1 || asks[0].Request != "req-2" || asks[0].Choice != "" || !asks[0].Answered.IsZero() {
			t.Errorf("replacement approval: expected unanswered req-2, got %+v", asks)
		}
		standings, err = s.Standings(ctx)
		testOK(t, "reading room standings with pending approval", err)
		testSame(t, "unanswered approval count", standings["work"].Asks, 1)
		testOK(t, "unwait ignores stale request ID", s.Unwait(ctx, ask))
		testSame(t, "pending approval unaffected by stale unwait", len(waiting(t)), 1)
		later := next
		later.Generation = 2
		testOK(t, "unwait ignores stale generation", s.Unwait(ctx, later))
		testSame(t, "pending approval unaffected by generation mismatch", len(waiting(t)), 1)
		testOK(t, "clearing active approval wait", s.Unwait(ctx, next))
		testSame(t, "approval count after unwait", len(waiting(t)), 0)
		testOK(t, "recording approval wait before settlement", s.Wait(ctx, next))
		_, err = s.Settle(ctx, attempt, "settle:10", Settled, Result{Text: "Done."})
		testOK(t, "settling task clears pending approval", err)
		testSame(t, "approval count after task settlement", len(waiting(t)), 0)
	})
	t.Run("room stall tracking across lease transfers", func(t *testing.T) {
		testDeep(t, "initial stall state", stalled(t), Stall{})
		stalls, err := s.Failed(ctx, "work", "The file is busy.", false)
		testOK(t, "recording non-counting transient failure", err)
		testTrue(t, "non-counting failure does not stall", !stalls)
		stall := stalled(t)
		testTrue(t, "transient failure records error without incrementing count", stall.Failures == 0 && !stall.Stalled &&
			stall.Error == "The file is busy." && !stall.At.IsZero())
		for i := 1; i <= StallAfter; i++ {
			stalls, err = s.Failed(ctx, "work", fmt.Sprintf("No model answers, try %d.", i), true)
			testOK(t, "recording counting failure", err)
			testSame(t, fmt.Sprintf("stall trigger on failure %d", i), stalls, i == StallAfter)
		}
		stall = stalled(t)
		testTrue(t, "room marked stalled at StallAfter failures", stall.Failures == StallAfter && stall.Stalled &&
			stall.Error == fmt.Sprintf("No model answers, try %d.", StallAfter))
		stalls, err = s.Failed(ctx, "work", "Still none.", true)
		testOK(t, "recording failure while already stalled", err)
		testTrue(t, "already-stalled room does not re-trigger stall", !stalls)
		stall = stalled(t)
		testTrue(t, "failure count capped at StallAfter", stall.Failures == StallAfter && stall.Stalled &&
			stall.Error == "Still none.")
		standings, err := s.Standings(ctx)
		testOK(t, "reading standings for stalled room", err)
		testTrue(t, "standings report Stalled=true", standings["work"].Stalled)
		_, err = s.Acquire(ctx, binding, lease.Process, LeaseTTL)
		testOK(t, "re-acquiring lease preserves stall", err)
		testTrue(t, "room stays stalled after lease renewal", stalled(t).Stalled)
		testOK(t, "releasing lease", s.Release(ctx, lease))
		lease, err = s.Acquire(ctx, binding, "p7", LeaseTTL)
		testOK(t, "new process acquiring lease", err)
		testTrue(t, "room stays stalled for new leaseholder", stalled(t).Stalled)
		testOK(t, "unstalling room", s.Unstall(ctx, "work"))
		testDeep(t, "stall cleared after Unstall", stalled(t), Stall{})
		testOK(t, "immediately stalling room", s.Stall(ctx, "work", "Repeated failure."))
		stall = stalled(t)
		testTrue(t, "immediate stall reaches StallAfter", stall.Failures == StallAfter && stall.Stalled)
		testOK(t, "clearing immediate stall", s.Unstall(ctx, "work"))
		testDeep(t, "stall state cleared", stalled(t), Stall{})
		_, err = s.Failed(ctx, "work", strings.Repeat("y", 1000), false)
		testOK(t, "recording long failure message", err)
		if told := stalled(t).Error; told != strings.Repeat("y", 1000) {
			t.Errorf("long failure message: expected 1000 chars, got %d", len(told))
		}
		testOK(t, "clearing long failure", s.Unstall(ctx, "work"))
		_, err = s.Failed(ctx, "nowhere", "No model answers.", true)
		testRefused(t, "rejecting Failed on missing room", err, ErrNoRoom)
		testRefused(t, "rejecting Stall on missing room", s.Stall(ctx, "nowhere", "No model answers."), ErrNoRoom)
	})
	t.Run("member session history and binding", func(t *testing.T) {
		session, err := s.Session(ctx, "work", "ann")
		testOK(t, "reading unbound member session", err)
		testSame(t, "unbound session is empty", session, "")
		testOK(t, "binding member session", s.Seat(ctx, "work", "ann", "sess-a1"))
		session, err = s.Session(ctx, "work", "ann")
		testOK(t, "reading bound member session", err)
		testSame(t, "bound session ID", session, "sess-a1")
		room, member, ok, err := s.Seated(ctx, "sess-a1")
		testOK(t, "reverse lookup by session ID", err)
		testTrue(t, "reverse lookup matches room and member", ok && room == "work" && member == "ann")
		testOK(t, "advancing member to new session", s.Seat(ctx, "work", "ann", "sess-a2"))
		session, err = s.Session(ctx, "work", "ann")
		testOK(t, "reading updated member session", err)
		testSame(t, "updated session ID", session, "sess-a2")
		time.Sleep(3 * time.Millisecond)
		testOK(t, "re-selecting earlier member session", s.Seat(ctx, "work", "ann", "sess-a1"))
		session, err = s.Session(ctx, "work", "ann")
		testOK(t, "reading restored member session", err)
		testSame(t, "restored session ID", session, "sess-a1")
		testRefused(t, "rejecting cross-member session collision", s.Seat(ctx, "work", "bob", "sess-a1"), ErrInvalid)
		testRefused(t, "rejecting session bind for unseated member", s.Seat(ctx, "work", "zed", "sess-z"), ErrInvalid)
		testRefused(t, "rejecting empty session ID", s.Seat(ctx, "work", "ann", ""), ErrInvalid)
		testRefused(t, "rejecting session bind for missing room", s.Seat(ctx, "nowhere", "ann", "sess-n"), ErrNoRoom)
		_, _, ok, err = s.Seated(ctx, "sess-none")
		testOK(t, "reverse lookup for unknown session", err)
		testTrue(t, "unknown session reports ok=false", !ok)
		testOK(t, "binding second member session", s.Seat(ctx, "work", "bob", "sess-b1"))
		seats, err := s.Sessions(ctx, "work")
		testOK(t, "listing room sessions", err)
		var names []string
		for _, seat := range seats {
			names = append(names, seat.Member+" "+seat.Session)
			testTrue(t, "session records timestamp", !seat.Seated.IsZero())
		}
		slices.Sort(names)
		testDeep(t, "all bound room sessions", names, []string{"ann sess-a1", "ann sess-a2", "bob sess-b1"})
	})
	t.Run("pruning published expired and excess completed tasks", func(t *testing.T) {
		old := testRoom(t, s, "old")
		said := testSay(t, s, old, "m1", "Anyone?")
		held, err := s.Acquire(ctx, old.Binding(), "p1", testHold)
		testOK(t, "acquiring lease on old room", err)
		for n := 1; n <= 2; n++ {
			task := testAdmit(t, s, n, "ann", said)
			attempt, err := s.Start(ctx, task.Identity, held, 0)
			testOK(t, "starting task in old room", err)
			_, err = s.Settle(ctx, attempt, fmt.Sprintf("settle:%d", n), Settled, Result{})
			testOK(t, "settling task in old room", err)
		}
		removed, err := s.PruneTasks(ctx, "old")
		testOK(t, "pruning unpublished completed tasks", err)
		testSame(t, "unpublished tasks not pruned", removed, 0)
		for n := 1; n <= 2; n++ {
			task, err := s.Task(ctx, testIdentity("old", n))
			testOK(t, "reading task in old room", err)
			testTell(t, s, old, fmt.Sprintf("dterminal:%d", n), Settlement{Coordinates: task.Coordinates(), Seen: said.Seq, Passed: true})
		}
		_, err = s.Snapshot(ctx, "old")
		testOK(t, "indexing publications", err)
		removed, err = s.PruneTasks(ctx, "old")
		testOK(t, "pruning recently completed tasks", err)
		testSame(t, "recent published tasks retained", removed, 0)
		testExec(t, s, `UPDATE tasks SET ended_at = ? WHERE room_id = 'old' AND id = ?`, time.Now().Add(-TaskRetention-time.Hour).UnixMilli(),
			testIdentity("old", 1).Task)
		removed, err = s.PruneTasks(ctx, "old")
		testOK(t, "pruning expired published task", err)
		testSame(t, "expired task count pruned", removed, 1)
		left, err := s.Tasks(ctx, "old")
		testOK(t, "listing remaining tasks", err)
		if len(left) != 1 || left[0].Task != testIdentity("old", 2).Task {
			t.Errorf("remaining tasks after expiry prune: expected [task 2], got %d tasks", len(left))
		}
		encoded, digest, err := testWork("ann", said, 0).encoded()
		testOK(t, "encoding bulk task work", err)
		testOK(t, "inserting TasksKept+1 published tasks", s.write(ctx, func(x *tx) error {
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
		testOK(t, "pruning excess completed tasks", err)
		testSame(t, "excess task count pruned", removed, 2)
		counts, err := s.Counts(ctx, "old")
		testOK(t, "counting remaining tasks", err)
		testDeep(t, "retained task count equals TasksKept", counts, map[string]int{Settled: TasksKept})
		for _, gone := range []int{TasksKept - 1, TasksKept} {
			rows := testValue[int](t, s, `SELECT COUNT(*) FROM tasks WHERE room_id = 'old' AND id = ?`, fmt.Sprintf("dtask:many-%05d", gone))
			testSame(t, fmt.Sprintf("oldest excess task %d deleted", gone+1), rows, 0)
		}
	})
}

// TestWhatThePolicyReadsOfALog verifies incremental policy snapshot indexing, watermarks, publication status, and discussion pause state.
func TestWhatThePolicyReadsOfALog(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	t.Run("oversized active discussion requires Widen", func(t *testing.T) {
		wide := testRoom(t, s, "wide")
		said := testSay(t, s, wide, "m1", "Continue.")
		for i := range minActive {
			testTell(t, s, wide, fmt.Sprintf("dmessage:%d", i), Reply{Coordinates: Coordinates{Discussion: said.ID, Thread: "main",
				Member: "ann", Round: i, Task: fmt.Sprintf("dtask:%d", i), Turn: fmt.Sprintf("turn-%d", i)}, Text: "More."})
		}
		if shot, err := s.Snapshot(ctx, "wide"); err == nil {
			t.Errorf("reading %d-event discussion with %d-event cap: expected error, got %d events", minActive+1, minActive,
				len(shot.Events))
		}
		kept, err := s.Widen(ctx, 10)
		testOK(t, "clamping Widen below minActive", err)
		testSame(t, "minimum index depth equals minActive", kept, minActive)
		kept, err = s.Widen(ctx, 200)
		testOK(t, "widening snapshot index", err)
		testSame(t, "widened index depth", kept, 200)
		kept, err = s.Widen(ctx, 100)
		testOK(t, "ignoring Widen below current cap", err)
		testSame(t, "index depth never shrinks", kept, 200)
		shot, err := s.Snapshot(ctx, "wide")
		testOK(t, "reading long discussion after widening", err)
		testSame(t, "long discussion thread", shot.Thread, "main")
		testSame(t, "long discussion event count", len(shot.Events), minActive+1)
		testSame(t, "long discussion index through seq", shot.Through, said.Seq+minActive)
	})
	found := testRoom(t, s, "talk")
	binding := found.Binding()
	lease, err := s.Acquire(ctx, binding, "p1", testHold)
	testOK(t, "acquiring room lease", err)
	ident := func(n int) Identity { return testIdentity("talk", n) }
	snapshot := func(t *testing.T) Snapshot {
		t.Helper()
		shot, err := s.Snapshot(ctx, "talk")
		testOK(t, "reading room snapshot", err)
		return shot
	}
	due := func(t *testing.T) bool {
		t.Helper()
		rooms, err := s.Due(ctx)
		testOK(t, "listing due rooms", err)
		return slices.ContainsFunc(rooms, func(b Binding) bool { return b.Room == "talk" })
	}
	owed := func(t *testing.T) []string {
		t.Helper()
		tasks, err := s.Unpublished(ctx, "talk")
		testOK(t, "listing unpublished tasks", err)
		out := make([]string, len(tasks))
		for i, task := range tasks {
			out[i] = task.Task
		}
		return out
	}
	published := func(t *testing.T, task Task) bool {
		t.Helper()
		told, err := s.Published(ctx, task)
		testOK(t, "checking task publication status", err)
		return told
	}
	run := func(t *testing.T, n int) Attempt {
		t.Helper()
		attempt, err := s.Start(ctx, ident(n), lease, 0)
		testOK(t, fmt.Sprintf("starting task %d", n), err)
		return attempt
	}
	var first, second Event
	var replied int64
	said := []string{}
	t.Run("fresh room clears Due after initial index", func(t *testing.T) {
		testTrue(t, "unindexed new room appears in Due", due(t))
		shot := snapshot(t)
		testSame(t, "initial snapshot through seq", shot.Through, 1)
		testSame(t, "initial snapshot stopped seq", shot.Stopped, 0)
		testSame(t, "initial snapshot thread", shot.Thread, "")
		testSame(t, "initial snapshot event count", len(shot.Events), 0)
		testTrue(t, "initial watermarks map empty", shot.Watermarks != nil && len(shot.Watermarks) == 0)
		testTrue(t, "indexed empty room cleared from Due", !due(t))
	})
	t.Run("user message initiates discussion", func(t *testing.T) {
		first = testSay(t, s, found, "m1", "What do you think?")
		testTrue(t, "unindexed user message triggers Due", due(t))
		shot := snapshot(t)
		testSame(t, "discussion thread", shot.Thread, "main")
		testSame(t, "snapshot through user message", shot.Through, first.Seq)
		said = []string{first.ID}
		testDeep(t, "initial discussion events", testIDs(shot.Events), said)
		testTrue(t, "room without tasks clears from Due", !due(t))
	})
	t.Run("settled reply advances watermark and publication index", func(t *testing.T) {
		task := testAdmit(t, s, 1, "ann", first)
		testTrue(t, "queued task triggers Due", due(t))
		attempt := run(t, 1)
		started := testTell(t, s, found, "dstarted:1:g1", Start{Coordinates: task.Coordinates(), Generation: 1})
		shot := snapshot(t)
		testSame(t, "snapshot through start event", shot.Through, started.Seq)
		testDeep(t, "start event omitted from discussion Events", testIDs(shot.Events), said)
		settled, err := s.Settle(ctx, attempt, "settle:1", Settled, Result{Text: "I think so."})
		testOK(t, "settling first reply", err)
		testTrue(t, "newly settled task not yet published", !published(t, settled))
		testDeep(t, "unpublished task list", owed(t), []string{ident(1).Task})
		testTrue(t, "unpublished task triggers Due", due(t))
		made, err := s.TaskEvents(ctx, settled)
		testOK(t, "reading task provenance before publication", err)
		testDeep(t, "task events before publication", testIDs(made), []string{first.ID})
		reply := testTell(t, s, found, "dmessage:1", Reply{Coordinates: task.Coordinates(), Text: "I think so."})
		replied = reply.Seq
		said = append(said, "dmessage:1")
		testDeep(t, "discussion events include reply", testIDs(snapshot(t).Events), said)
		testTell(t, s, found, "dterminal:1", Settlement{Coordinates: task.Coordinates(), Seen: first.Seq, Reply: "dmessage:1"})
		said = append(said, "dterminal:1")
		shot = snapshot(t)
		testDeep(t, "discussion events include settlement", testIDs(shot.Events), said)
		testSame(t, "reply member watermark updated", shot.Watermarks["ann"], replied)
		testTrue(t, "task marked published after settlement event", published(t, settled))
		testDeep(t, "unpublished task list cleared", owed(t), []string{})
		made, err = s.TaskEvents(ctx, settled)
		testOK(t, "reading task events after publication", err)
		testDeep(t, "task events include reply and settlement", testIDs(made), []string{first.ID, "dmessage:1", "dterminal:1"})
		testTrue(t, "settled room clears from Due", !due(t))
	})
	t.Run("pass failure cancellation and deferral publications", func(t *testing.T) {
		pass := testAdmit(t, s, 2, "bob", first)
		_, err := s.Settle(ctx, run(t, 2), "settle:2", Settled, Result{})
		testOK(t, "settling passed reply", err)
		testTell(t, s, found, "dterminal:2", Settlement{Coordinates: pass.Coordinates(), Seen: first.Seq, Passed: true})
		fail := testAdmit(t, s, 3, "ann", first)
		_, err = s.Settle(ctx, run(t, 3), "settle:3", Failed, Result{Error: "The model gave no answer.", Reason: "rate_limit"})
		testOK(t, "settling failed reply", err)
		testTell(t, s, found, "dterminal:3", Failure{Coordinates: fail.Coordinates(), Seen: first.Seq, Error: "The model gave no answer.",
			Reason: "rate_limit"})
		stop := testAdmit(t, s, 4, "bob", first)
		cancelled, err := s.Cancel(ctx, ident(4), "stop-4", 0)
		testOK(t, "cancelling queued reply", err)
		snapshot(t)
		testTrue(t, "cancelled task not yet published", !published(t, cancelled))
		testDeep(t, "unpublished includes cancelled task", owed(t), []string{ident(4).Task})
		testTell(t, s, found, "dterminal:4", Cancellation{Coordinates: stop.Coordinates(), Seen: first.Seq, Reason: "stopped"})
		wait := testAdmit(t, s, 5, "ann", first)
		off, err := s.DeferRunning(ctx, run(t, 5), "The member is busy.")
		testOK(t, "deferring reply", err)
		snapshot(t)
		testDeep(t, "unpublished includes deferred task", owed(t), []string{ident(5).Task})
		testTell(t, s, found, "ddeferred:5:g1", Deferral{Coordinates: wait.Coordinates(), Seen: first.Seq, Generation: 1,
			Reason: "The member is busy."})
		snapshot(t)
		testTrue(t, "deferred generation marked published", published(t, off))
		testDeep(t, "unpublished cleared after deferral event", owed(t), []string{})
		testTrue(t, "waiting room cleared from Due", !due(t))
		_, err = s.RequeueDeferred(ctx, ident(5), binding, 1, 0)
		testOK(t, "requeuing deferred reply", err)
		again, err := s.DeferRunning(ctx, run(t, 5), "The member is still busy.")
		testOK(t, "deferring second generation", err)
		testTrue(t, "new deferred generation not yet published", !published(t, again))
		testDeep(t, "unpublished includes re-deferred task", owed(t), []string{ident(5).Task})
		testTrue(t, "re-deferred unpublished task triggers Due", due(t))
		dropped, err := s.Cancel(ctx, ident(5), "stop-5", 0)
		testOK(t, "cancelling re-deferred task", err)
		testTell(t, s, found, "dterminal:5", Cancellation{Coordinates: wait.Coordinates(), Seen: first.Seq, Reason: "stopped"})
		said = append(said, "dterminal:2", "dterminal:3", "dterminal:4", "ddeferred:5:g1", "dterminal:5")
		shot := snapshot(t)
		testDeep(t, "discussion includes all terminal outcome events", testIDs(shot.Events), said)
		testSame(t, "passed member watermark", shot.Watermarks["bob"], first.Seq)
		testSame(t, "replied member watermark retained across later failure", shot.Watermarks["ann"], replied)
		testTrue(t, "cancelled task marked published", published(t, dropped))
		testDeep(t, "all tasks published", owed(t), []string{})
		testTrue(t, "room cleared from Due after all outcomes published", !due(t))
	})
	t.Run("settled activity clears active thread", func(t *testing.T) {
		rest := testTell(t, s, found, "dactivity:1", Activity{Discussion: first.ID, Thread: "main", Status: ActivitySettled,
			Reason: "silent_round"})
		shot := snapshot(t)
		testSame(t, "snapshot through settled activity", shot.Through, rest.Seq)
		testSame(t, "thread cleared when settled", shot.Thread, "")
		testSame(t, "events empty when settled", len(shot.Events), 0)
		pause, err := s.Pause(ctx, "talk", "")
		testOK(t, "reading pause state of settled discussion", err)
		testDeep(t, "settled pause state", pause, Pause{Discussion: first.ID, Thread: "main", Latest: rest.Seq})
	})
	t.Run("subsequent user message carries prior context and watermarks", func(t *testing.T) {
		second = testSay(t, s, found, "m2", "And now?")
		said = append(said, second.ID)
		shot := snapshot(t)
		testSame(t, "new discussion thread", shot.Thread, "main")
		testDeep(t, "discussion carries prior history", testIDs(shot.Events), said)
		testSame(t, "member watermark retained across discussions", shot.Watermarks["ann"], replied)
	})
	t.Run("paused discussion resumption and pause inspection", func(t *testing.T) {
		bounded := testTell(t, s, found, "dactivity:2", Activity{Discussion: second.ID, Thread: "main", Status: ActivityBounded,
			Reason: "max_rounds"})
		testSame(t, "thread cleared on bounded activity", snapshot(t).Thread, "")
		pause, err := s.Pause(ctx, "talk", "")
		testOK(t, "reading paused discussion state", err)
		testDeep(t, "paused discussion state", pause, Pause{Discussion: second.ID, Thread: "main", Paused: true, Latest: bounded.Seq})
		older, err := s.Pause(ctx, "talk", first.ID)
		testOK(t, "reading earlier settled discussion state", err)
		testTrue(t, "earlier settled discussion reports Paused=false", older.Discussion == first.ID && !older.Paused)
		_, err = s.Pause(ctx, "talk", "never-said")
		testRefused(t, "rejecting pause check for unknown discussion", err, ErrInvalid)
		_, err = s.Pause(ctx, "talk", "dmessage:1")
		testRefused(t, "rejecting pause check for non-user event", err, ErrInvalid)
		_, err = s.Pause(ctx, "nowhere", "")
		testRefused(t, "rejecting pause check for missing room", err, ErrNoRoom)
		goOn := Draft{Binding: binding, ID: "dcontinue:2:1", Payload: Continuation{Discussion: second.ID, Thread: "main", Grant: 1},
			After: pause.Latest - 1, Fenced: true}
		_, _, err = s.Append(ctx, goOn)
		testRefused(t, "rejecting continuation with stale fence cursor", err, ErrChanged)
		goOn.After = pause.Latest
		_, _, err = s.Append(ctx, goOn)
		testOK(t, "appending continuation for paused discussion", err)
		shot := snapshot(t)
		testSame(t, "continued discussion thread", shot.Thread, "main")
		testDeep(t, "continued discussion events", testIDs(shot.Events), append(slices.Clone(said), "dcontinue:2:1"))
		pause, err = s.Pause(ctx, "talk", second.ID)
		testOK(t, "reading continued discussion state", err)
		testTrue(t, "continued discussion is unpaused with 1 grant", !pause.Paused && pause.Grants == 1)
		testTell(t, s, found, "dactivity:2:c1", Activity{Discussion: second.ID, Thread: "main", Status: ActivityBounded,
			Reason: "max_messages"})
		pause, err = s.Pause(ctx, "talk", "")
		testOK(t, "reading re-paused discussion state", err)
		testTrue(t, "re-paused discussion preserves grant count", pause.Discussion == second.ID && pause.Paused &&
			pause.Grants == 1)
	})
	t.Run("new user message replaces prior pause and halt resets history", func(t *testing.T) {
		third := testSay(t, s, found, "m3", "Never mind.")
		pause, err := s.Pause(ctx, "talk", second.ID)
		testOK(t, "reading replaced discussion pause state", err)
		testTrue(t, "replaced discussion is no longer paused", !pause.Paused)
		testTell(t, s, found, "dcontinue:2:2", Continuation{Discussion: second.ID, Thread: "main", Grant: 2})
		ids := testIDs(snapshot(t).Events)
		if len(ids) == 0 || ids[len(ids)-1] != third.ID || slices.Contains(ids, "dcontinue:2:2") {
			t.Errorf("events after obsolete continuation: expected latest message %s without %q, got %v", third.ID, "dcontinue:2:2", ids)
		}
		stop, _, err := s.Stop(ctx, binding, "stop-all")
		testOK(t, "halting room discussions", err)
		shot := snapshot(t)
		testSame(t, "snapshot stopped seq after halt", shot.Stopped, stop.Seq)
		testSame(t, "thread cleared on halt", shot.Thread, "")
		testSame(t, "events cleared on halt", len(shot.Events), 0)
		fourth := testSay(t, s, found, "m4", "Start over.")
		testTell(t, s, found, "prepare-stalled:1", Outage{Error: "Members could not be woken: no model answers.", Reason: "prepare_failed"})
		shot = snapshot(t)
		ids = testIDs(shot.Events)
		testSame(t, "thread active after post-halt message", shot.Thread, "main")
		testSame(t, "snapshot retains halt seq", shot.Stopped, stop.Seq)
		if len(ids) == 0 || ids[len(ids)-1] != fourth.ID {
			t.Errorf("events after halt: expected trailing message %s, got %v", fourth.ID, ids)
		}
	})
	t.Run("thread transcript cap and TaskEvents reconstruction", func(t *testing.T) {
		var more []Event
		for i := range 30 {
			more = append(more, testSay(t, s, found, fmt.Sprintf("more-%d", i), "More."))
		}
		testDeep(t, "snapshot retains trailing transcriptKept messages", testIDs(snapshot(t).Events), testIDs(more[len(more)-transcriptKept:]))
		work := Work{Member: "bob", Discussion: more[27].ID, Source: more[27].Seq, Round: 7, Prompt: "Answer the room.",
			Input: Input{Watermark: more[26].Seq, Seqs: []int64{more[27].Seq, more[28].Seq}}, Seen: more[28].Seq}
		task, err := s.Admit(ctx, ident(7), work, testLatest(t, s, found.ID))
		testOK(t, "admitting task with multiple input messages", err)
		made, err := s.TaskEvents(ctx, task)
		testOK(t, "reading TaskEvents", err)
		testDeep(t, "TaskEvents covers source, inputs, and newest thread messages", testIDs(made), testIDs(more[27:]))
	})
}

// testPNG is a minimal valid PNG header followed by padding bytes.
var testPNG = append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 16)...)

// testPast returns a millisecond timestamp one minute in the past.
func testPast() int64 {
	return time.Now().Add(-time.Minute).UnixMilli()
}

// testPut uploads a test attachment to room under upload id and fails if Put errors.
func testPut(t *testing.T, s *Store, room, id, name string, data []byte) File {
	t.Helper()
	kept, err := s.Put(t.Context(), Upload{Room: room, ID: id, Name: name, Data: data})
	testOK(t, "uploading "+name+" under "+id, err)
	return kept
}

// testRow returns the state, bound event ID, blob ID, and expires_at for attachment id.
func testRow(t *testing.T, s *Store, id string) (state, event, blob string, expires sql.NullInt64) {
	t.Helper()
	var bound sql.NullString
	testOK(t, "reading attachment row "+id, s.read(t.Context(), func(q sqlitex.Querier) error {
		return q.QueryRowContext(t.Context(), `SELECT state, event_id, blob_id, expires_at FROM attachments WHERE id = ?`, id).Scan(&state,
			&bound, &blob, &expires)
	}))
	return state, bound.String, blob, expires
}

// testGoes reports whether expires is set within one minute of now + length.
func testGoes(expires sql.NullInt64, length time.Duration) bool {
	off := time.UnixMilli(expires.Int64).Sub(time.Now().Add(length))
	return expires.Valid && off > -time.Minute && off < time.Minute
}

// testOnDisk reports whether the blob file exists on disk.
func testOnDisk(s *Store, blob string) bool {
	_, err := os.Stat(s.blobPath(blob))
	return err == nil
}

// testSend commits files to a derived user message event and appends that message to room.
func testSend(t *testing.T, s *Store, in Room, client string, files ...File) Event {
	t.Helper()
	id, err := UserEventID(client)
	testOK(t, "deriving event ID for "+client, err)
	ids := make([]string, len(files))
	for i, file := range files {
		ids[i] = file.ID
	}
	_, err = s.Commit(t.Context(), Commit{Room: in.ID, Event: id, Files: ids, Shown: true})
	testOK(t, "committing attachments for "+client, err)
	said, _, err := s.Append(t.Context(), Draft{Binding: in.Binding(), ID: id, Payload: Message{Thread: "main", Text: "See the files.",
		Files: files}})
	testOK(t, "appending message "+client, err)
	return said
}

// testBulk inserts n committed 1-byte attachment rows in room referencing blob, disambiguated by tag.
func testBulk(t *testing.T, s *Store, room, tag, blob string, n int) {
	t.Helper()
	testExec(t, s, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?) INSERT INTO attachments (id, upload_id, `+
		`room_id, event_id, kind, name, size, mime, sha256, blob_id, recipients, shown, state, created_at, updated_at, expires_at) SELECT `+
		`'att_' || ? || printf('%024x', i), 'bulk-' || ? || '-' || i, ?, 'bulk', 'file', 'bulk.txt', 1, 'text/plain', 'none', ?, '[]', 0, `+
		`'committed', 0, 0, NULL FROM n`, n, tag, tag, room, blob)
}

// TestTheFilesOfRooms verifies content sniffing, file naming, deduplicated uploads, commits, range reads, integrity checks, and upload/room/store quotas.
func TestTheFilesOfRooms(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	found := testRoom(t, s, "files")
	testRoom(t, s, "other")
	notes := []byte("Notes of the room.\n")
	size := int64(len(notes))
	t.Run("content sniffing classification mediaType and bareName", func(t *testing.T) {
		bitmap := append([]byte("BM\x1a\x00\x00\x00\x00\x00\x00\x00"), make([]byte, 16)...)
		for _, begun := range []struct{ data, want string }{
			{string(testPNG), "image/png"}, {"\xff\xd8\xff\xe0", "image/jpeg"}, {"GIF87a..", "image/gif"}, {"GIF89a..", "image/gif"},
			{"RIFF\x10\x00\x00\x00WEBPVP8 ", "image/webp"}, {string(bitmap), "image/bmp"},
			{"BMW drives on the left, as everyone here knows.", "text/plain"}, {"%PDF-1.7\n", "application/pdf"},
			{"PK\x03\x04..", "application/zip"}, {"PK\x05\x06..", "application/zip"}, {"\x1f\x8b\x08", "application/gzip"},
			{"plain words", "text/plain"}, {"\x00\x01\x02", "application/octet-stream"}, {"\xff\xfe", "application/octet-stream"},
		} {
			testSame(t, fmt.Sprintf("sniff(%q)", begun.data), sniff([]byte(begun.data)), begun.want)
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
			testSame(t, fmt.Sprintf("classify(%s, %q) kind", file.name, file.claimed), kind, file.kind)
			testSame(t, fmt.Sprintf("classify(%s, %q) mime", file.name, file.claimed), media, file.media)
		}
		for said, want := range map[string]string{"  Text/HTML; charset=utf-8 ": "text/html", "text/plain; charset": "text/plain", "": "",
			"nonsense": "", "a/" + strings.Repeat("b", 200): ""} {
			testSame(t, fmt.Sprintf("mediaType(%q)", said), mediaType(said), want)
		}
		long := strings.Repeat("n", 300)
		for given, want := range map[string]string{"dir/sub\\notes.txt": "notes.txt", "  spaced.txt  ": "spaced.txt", "a\tb\nc.txt": "a_b_c.txt",
			"": "file", "dir/": "file", "..": "file", ".": "file", "\xffname.txt": "_name.txt", long + ".txt": long[:251] + ".txt",
			long + "." + strings.Repeat("e", 30): long[:255], "../../etc/passwd": "passwd", `..\..\Windows\evil.dll`: "evil.dll",
			`C:\Users\me\notes.txt`: "notes.txt", "/../..": "file", "report\u202etxt.exe": "report_txt.exe",
			"tag\U000E0041ged.txt": "tag_ged.txt", "zero\u200bwidth.txt": "zero_width.txt"} {
			testSame(t, fmt.Sprintf("bareName(%q)", given), bareName(given), want)
		}
	})
	t.Run("idempotent upload deduplication and validation", func(t *testing.T) {
		kept, err := s.Put(ctx, Upload{Room: "files", ID: "up-1", Name: "dir/notes.txt", Data: notes})
		testOK(t, "uploading file", err)
		testTrue(t, "generated attachment ID format", fileID().MatchString(kept.ID))
		testDeep(t, "uploaded file metadata", kept, File{ID: kept.ID, Kind: FileOther, Name: "notes.txt", Size: size, Mime: "text/plain"})
		state, event, blob, expires := testRow(t, s, kept.ID)
		testTrue(t, "new upload state and TTL", state == "uploaded" && event == "" &&
			testGoes(expires, UploadTTL))
		data, err := os.ReadFile(s.blobPath(blob))
		testOK(t, "reading stored blob from disk", err)
		testSame(t, "stored blob contents", string(data), string(notes))
		again, err := s.Put(ctx, Upload{Room: "files", ID: "up-1", Name: "dir/notes.txt", Data: notes})
		testOK(t, "replaying identical upload", err)
		testDeep(t, "replayed upload returns identical File", again, kept)
		testSame(t, "attachment row count after replay", testValue[int64](t, s,
			`SELECT COUNT(*) FROM attachments WHERE room_id = 'files'`), 1)
		_, err = s.Put(ctx, Upload{Room: "files", ID: "up-1", Name: "dir/notes.txt", Data: []byte("Other notes.\n")})
		testRefused(t, "rejecting conflicting data for upload ID", err, ErrFileTaken)
		testRefused(t, "ErrFileTaken matches ErrFile", err, ErrFile)
		twin := testPut(t, s, "files", "up-2", "notes.txt", notes)
		_, _, shared, _ := testRow(t, s, twin.ID)
		testTrue(t, "identical bytes under new upload ID share blob", twin.ID != kept.ID && shared == blob)
		testSame(t, "blob refcount incremented", testValue[int64](t, s, `SELECT refs FROM blobs WHERE id = ?`, blob), 2)
		testSame(t, "deduplicated blob row count", testValue[int64](t, s, `SELECT COUNT(*) FROM blobs`), 1)
		picture, err := s.Put(ctx, Upload{Room: "files", Name: "pic.txt", Mime: "text/plain", Data: testPNG})
		testOK(t, "uploading PNG with mismatched MIME and no upload ID", err)
		testTrue(t, "sniffed MIME overrides claimed type", picture.Kind == FileImage && picture.Mime == "image/png")
		upload := testValue[string](t, s, `SELECT upload_id FROM attachments WHERE id = ?`, picture.ID)
		if !regexp.MustCompile(`^upload-[0-9a-f]{32}$`).MatchString(upload) {
			t.Errorf("generated upload ID: expected upload- plus 32 hex digits, got %q", upload)
		}
		testExec(t, s, `UPDATE attachments SET expires_at = ? WHERE id = ?`, testPast(), twin.ID)
		freed := testPut(t, s, "files", "up-2", "notes.txt", []byte("Notes of another day.\n"))
		testTrue(t, "expired upload ID accepts replacement file", freed.ID != twin.ID)
		testSame(t, "expired attachment replaced", testValue[int64](t, s,
			`SELECT COUNT(*) FROM attachments WHERE id = ?`, twin.ID), 0)
		testSame(t, "shared blob refcount decremented", testValue[int64](t, s, `SELECT refs FROM blobs WHERE id = ?`, blob), 1)
		_, err = s.Put(ctx, Upload{Room: "files", ID: "up-e", Name: "empty.txt"})
		testRefused(t, "rejecting empty upload", err, ErrFile)
		_, err = s.Put(ctx, Upload{Room: "files", ID: "up-big", Name: "big.bin", Data: make([]byte, MaxFileBytes+1)})
		testRefused(t, "rejecting oversized upload", err, ErrFile)
		_, err = s.Put(ctx, Upload{Room: "files", ID: "bad id", Name: "notes.txt", Data: notes})
		testRefused(t, "rejecting upload ID with space", err, ErrInvalid)
		_, err = s.Put(ctx, Upload{Room: "bad room", ID: "up-3", Name: "notes.txt", Data: notes})
		testRefused(t, "rejecting invalid room ID", err, ErrInvalid)
		_, err = s.Put(ctx, Upload{Room: "nowhere", ID: "up-3", Name: "notes.txt", Data: notes})
		testRefused(t, "rejecting missing room", err, ErrNoRoom)
	})
	t.Run("commit validation and abort release", func(t *testing.T) {
		a := testPut(t, s, "files", "c-1", "a.txt", []byte("file a"))
		b := testPut(t, s, "files", "c-2", "b.txt", []byte("file b"))
		first := Commit{Room: "files", Event: "user:e1", Files: []string{a.ID, b.ID}, Shown: true}
		bound, err := s.Commit(ctx, first)
		testOK(t, "committing files to event", err)
		testDeep(t, "committed files returned in request order", bound, []File{a, b})
		state, event, _, expires := testRow(t, s, a.ID)
		testTrue(t, "committed attachment state and TTL", state == "committed" && event == "user:e1" &&
			testGoes(expires, UploadTTL))
		testSame(t, "broadcast commit populates all seated recipients", testValue[string](t, s,
			`SELECT recipients FROM attachments WHERE id = ?`, a.ID), `["ann","bob"]`)
		testSame(t, "committed shown flag", testValue[int64](t, s,
			`SELECT shown FROM attachments WHERE id = ?`, a.ID), 1)
		again, err := s.Commit(ctx, first)
		testOK(t, "idempotent Commit", err)
		testDeep(t, "idempotent Commit matches", again, bound)
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e2", Files: []string{a.ID}, Shown: true})
		testRefused(t, "rejecting file committed to another event", err, ErrFileTaken)
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e1", Files: []string{a.ID}, To: []string{"bob"}, Shown: true})
		testRefused(t, "rejecting commit replay with changed recipients", err, ErrFileTaken)
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e1", Files: []string{a.ID}})
		testRefused(t, "rejecting commit replay with changed shown flag", err, ErrFileTaken)
		theirs := testPut(t, s, "other", "c-3", "theirs.txt", []byte("theirs"))
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e3", Files: []string{theirs.ID}, Shown: true})
		testRefused(t, "rejecting file from another room", err, ErrNoFile)
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e3", Files: []string{"att_" + strings.Repeat("0", 32)}, Shown: true})
		testRefused(t, "rejecting unknown file ID", err, ErrNoFile)
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e3", Files: []string{"notes"}, Shown: true})
		testRefused(t, "rejecting malformed file ID", err, ErrFile)
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e3", Files: []string{b.ID, b.ID}, Shown: true})
		testRefused(t, "rejecting duplicate file ID in commit", err, ErrFile)
		var nine []string
		for i := range MaxMessageFiles + 1 {
			nine = append(nine, fmt.Sprintf("att_%032x", i))
		}
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e3", Files: nine, Shown: true})
		testRefused(t, "rejecting commit exceeding MaxMessageFiles", err, ErrFile)
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e3", Files: []string{b.ID}, To: []string{"ann", "ann"}})
		testRefused(t, "rejecting duplicate commit recipient", err, ErrInvalid)
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e3", Files: []string{theirs.ID}, To: []string{"zed"}})
		testRefused(t, "rejecting unseated commit recipient", err, ErrInvalid)
		_, err = s.Commit(ctx, Commit{Room: "bad room", Event: "user:e3", Files: []string{b.ID}})
		testRefused(t, "rejecting invalid room ID on commit", err, ErrInvalid)
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "bad event", Files: []string{b.ID}})
		testRefused(t, "rejecting invalid event ID on commit", err, ErrInvalid)
		_, err = s.Commit(ctx, Commit{Room: "nowhere", Event: "user:e3", Files: []string{b.ID}})
		testRefused(t, "rejecting missing room on commit", err, ErrNoRoom)
		none, err := s.Commit(ctx, Commit{Room: "files", Event: "user:e4"})
		testOK(t, "committing empty file slice", err)
		testSame(t, "empty commit returns 0 files", len(none), 0)
		late := testPut(t, s, "files", "c-4", "late.txt", []byte("late"))
		testExec(t, s, `UPDATE attachments SET expires_at = ? WHERE id IN (?, ?)`, testPast(), late.ID, a.ID)
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e3", Files: []string{late.ID}, Shown: true})
		testRefused(t, "rejecting expired uncommitted upload", err, ErrNoFile)
		_, err = s.Commit(ctx, first)
		testOK(t, "retrying commit refreshes TTL on bound files", err)
		_, _, _, expires = testRow(t, s, a.ID)
		testTrue(t, "retried commit resets TTL", testGoes(expires, UploadTTL))
		one := testPut(t, s, "files", "c-5", "one.txt", []byte(strings.Repeat("a", 13_000_000)))
		two := testPut(t, s, "files", "c-6", "two.txt", []byte(strings.Repeat("b", 13_000_000)))
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e5", Files: []string{one.ID, two.ID}, Shown: true})
		testRefused(t, "rejecting combined message attachment size overflow", err, ErrFile)
		hurt := testPut(t, s, "files", "c-7", "hurt.txt", []byte("hurt"))
		_, _, blob, _ := testRow(t, s, hurt.ID)
		testOK(t, "corrupting blob bytes on disk", os.WriteFile(s.blobPath(blob), []byte("harm"), 0o600))
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "user:e6", Files: []string{hurt.ID}, Shown: true})
		testRefused(t, "rejecting commit of corrupted blob", err, ErrDamaged)
		released, err := s.Abort(ctx, "files", "user:e1", []string{a.ID, b.ID})
		testOK(t, "aborting uncommitted message attachments", err)
		testSame(t, "aborted attachment count", released, 2)
		state, event, _, expires = testRow(t, s, a.ID)
		testTrue(t, "aborted attachment returns to uploaded state", state == "uploaded" && event == "" &&
			testGoes(expires, UploadTTL))
		testSame(t, "aborted attachment clears recipients", testValue[string](t, s, `SELECT recipients FROM attachments WHERE id = ?`, a.ID), "[]")
		released, err = s.Abort(ctx, "files", "user:e1", []string{a.ID, b.ID})
		testOK(t, "idempotent Abort", err)
		testSame(t, "idempotent Abort count is 0", released, 0)
		said := testSend(t, s, found, "with-a", a)
		released, err = s.Abort(ctx, "files", said.ID, []string{a.ID})
		testOK(t, "aborting attachment already appended to log is a no-op", err)
		testSame(t, "Abort skips appended attachment", released, 0)
		state, event, _, expires = testRow(t, s, a.ID)
		testTrue(t, "appended attachment remains permanently committed", state == "committed" && event == said.ID && !expires.Valid)
		released, err = s.Abort(ctx, "files", "user:e1", nil)
		testOK(t, "aborting empty file list", err)
		testSame(t, "empty Abort count", released, 0)
		_, err = s.Abort(ctx, "files", "user:e1", []string{"notes"})
		testRefused(t, "rejecting malformed ID on Abort", err, ErrFile)
		_, err = s.Abort(ctx, "bad room", "user:e1", []string{a.ID})
		testRefused(t, "rejecting invalid room ID on Abort", err, ErrInvalid)
		_, err = s.Abort(ctx, "files", "bad event", []string{a.ID})
		testRefused(t, "rejecting invalid event ID on Abort", err, ErrInvalid)
	})
	t.Run("attachment reads authorization range checks and integrity", func(t *testing.T) {
		digits := []byte("0123456789")
		shown := testPut(t, s, "files", "f-1", "digits.txt", digits)
		_, _, err := s.File(ctx, "files", shown.ID, "")
		testRefused(t, "rejecting read of unattached file", err, ErrNoFile)
		said := testSend(t, s, found, "with-digits", shown)
		state, _, blob, expires := testRow(t, s, shown.ID)
		testTrue(t, "attached file clears expires_at", state == "committed" && !expires.Valid)
		file, event, err := s.File(ctx, "files", shown.ID, "")
		testOK(t, "reading shown attachment metadata", err)
		testDeep(t, "returned attachment metadata", file, shown)
		testSame(t, "returned attachment event ID", event, said.ID)
		file, data, err := s.Fetch(ctx, "files", shown.ID, "")
		testOK(t, "fetching shown attachment as room reader", err)
		testTrue(t, "fetched metadata and bytes match", file == shown && string(data) == string(digits))
		_, data, err = s.Fetch(ctx, "files", shown.ID, "bob")
		testOK(t, "fetching shown attachment as member", err)
		testSame(t, "fetched bytes for member", string(data), string(digits))
		for _, part := range []struct {
			offset, length int64
			want           string
		}{{0, 4, "0123"}, {8, 100, "89"}, {9, 1, "9"}, {0, 10, "0123456789"}, {3, 3, "345"}} {
			_, data, err = s.FetchRange(ctx, "files", shown.ID, "", part.offset, part.length)
			testOK(t, fmt.Sprintf("FetchRange(%d, %d)", part.offset, part.length), err)
			testSame(t, fmt.Sprintf("FetchRange(%d, %d) data", part.offset, part.length), string(data), part.want)
		}
		_, _, err = s.FetchRange(ctx, "files", shown.ID, "", 10, 1)
		testRefused(t, "rejecting FetchRange at EOF", err, ErrInvalid)
		_, _, err = s.FetchRange(ctx, "files", shown.ID, "", -1, 1)
		testRefused(t, "rejecting negative FetchRange offset", err, ErrInvalid)
		_, _, err = s.FetchRange(ctx, "files", shown.ID, "", 0, 0)
		testRefused(t, "rejecting zero-length FetchRange", err, ErrInvalid)
		private := testPut(t, s, "files", "f-2", "private.txt", []byte("for ann"))
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "dmessage:private", Files: []string{private.ID}, To: []string{"ann"}, Shown: true})
		testOK(t, "committing recipient-scoped reply attachment", err)
		_, _, err = s.File(ctx, "files", private.ID, "ann")
		testRefused(t, "rejecting read before reply event is appended", err, ErrNoFile)
		testTell(t, s, found, "dmessage:private", Reply{Coordinates: Coordinates{Discussion: said.ID, Thread: "main", Member: "bob",
			Task: "dtask:private", Turn: "turn-private"}, Text: "For you.", Files: []File{private}, To: []string{"ann"}})
		_, _, _, expires = testRow(t, s, private.ID)
		testTrue(t, "appended reply clears attachment expires_at", !expires.Valid)
		_, data, err = s.Fetch(ctx, "files", private.ID, "ann")
		testOK(t, "fetching recipient-scoped attachment as named recipient", err)
		testSame(t, "recipient-scoped attachment bytes", string(data), "for ann")
		_, _, err = s.Fetch(ctx, "files", private.ID, "bob")
		testRefused(t, "rejecting read by non-recipient member", err, ErrNoFile)
		_, _, err = s.Fetch(ctx, "files", private.ID, "")
		testOK(t, "fetching shown reply attachment as room reader", err)
		quiet := testPut(t, s, "files", "f-3", "quiet.txt", []byte("quiet"))
		_, err = s.Commit(ctx, Commit{Room: "files", Event: "dmessage:quiet", Files: []string{quiet.ID}, To: []string{"bob"}})
		testOK(t, "committing hidden recipient-scoped attachment", err)
		_, _, err = s.File(ctx, "files", quiet.ID, "")
		testRefused(t, "rejecting room-reader access to unshown attachment", err, ErrNoFile)
		_, data, err = s.Fetch(ctx, "files", quiet.ID, "bob")
		testOK(t, "fetching unshown attachment as target member", err)
		testSame(t, "unshown attachment bytes", string(data), "quiet")
		_, _, err = s.Fetch(ctx, "files", quiet.ID, "ann")
		testRefused(t, "rejecting unshown attachment read by other member", err, ErrNoFile)
		testOK(t, "tampering with blob on disk", os.WriteFile(s.blobPath(blob), []byte("9876543210"), 0o600))
		_, _, err = s.Fetch(ctx, "files", shown.ID, "")
		testRefused(t, "detecting digest mismatch on Fetch", err, ErrDamaged)
		testRefused(t, "ErrDamaged matches ErrFile", err, ErrFile)
		_, _, err = s.FetchRange(ctx, "files", shown.ID, "", 0, 4)
		testRefused(t, "detecting digest mismatch on FetchRange", err, ErrDamaged)
		testOK(t, "truncating blob on disk", os.WriteFile(s.blobPath(blob), []byte("012"), 0o600))
		_, _, err = s.Fetch(ctx, "files", shown.ID, "bob")
		testRefused(t, "detecting truncated blob on Fetch", err, ErrDamaged)
		testOK(t, "deleting blob on disk", os.Remove(s.blobPath(blob)))
		_, _, err = s.Fetch(ctx, "files", shown.ID, "")
		testRefused(t, "detecting missing blob on Fetch", err, ErrDamaged)
		mended := testPut(t, s, "files", "f-1", "digits.txt", digits)
		testDeep(t, "re-uploading under existing ID restores blob", mended, shown)
		_, data, err = s.Fetch(ctx, "files", shown.ID, "")
		testOK(t, "fetching restored attachment", err)
		testSame(t, "restored attachment bytes", string(data), string(digits))
		_, _, err = s.Fetch(ctx, "files", "notes", "")
		testRefused(t, "rejecting malformed attachment ID on Fetch", err, ErrFile)
		_, _, err = s.Fetch(ctx, "files", "att_"+strings.Repeat("0", 32), "")
		testRefused(t, "rejecting unknown attachment ID on Fetch", err, ErrNoFile)
		_, _, err = s.Fetch(ctx, "files", shown.ID, "bad member")
		testRefused(t, "rejecting invalid member ID on Fetch", err, ErrInvalid)
		_, _, err = s.Fetch(ctx, "bad room", shown.ID, "")
		testRefused(t, "rejecting invalid room ID on Fetch", err, ErrInvalid)
		_, _, err = s.Fetch(ctx, "other", shown.ID, "")
		testRefused(t, "rejecting cross-room attachment Fetch", err, ErrNoFile)
		_, _, err = s.Fetch(ctx, "nowhere", shown.ID, "")
		testRefused(t, "rejecting missing room on Fetch", err, ErrNoFile)
	})
	t.Run("pending upload room and store quotas", func(t *testing.T) {
		testRoom(t, s, "full")
		for i := range MaxUploads {
			testPut(t, s, "full", fmt.Sprintf("w-%d", i), "waiting.txt", notes)
		}
		_, err := s.Put(ctx, Upload{Room: "full", ID: "w-over", Name: "waiting.txt", Data: notes})
		testRefused(t, "rejecting upload exceeding MaxUploads", err, ErrQuota)
		testRefused(t, "ErrQuota matches ErrFile", err, ErrFile)
		w0 := testValue[string](t, s, `SELECT id FROM attachments WHERE room_id = 'full' AND upload_id = 'w-0'`)
		w1 := testValue[string](t, s, `SELECT id FROM attachments WHERE room_id = 'full' AND upload_id = 'w-1'`)
		_, _, blob, _ := testRow(t, s, w0)
		testExec(t, s, `DELETE FROM attachments WHERE room_id = 'full' AND upload_id NOT IN ('w-0', 'w-1')`)
		testExec(t, s, `UPDATE attachments SET size = ? WHERE id = ?`, int64(MaxUploadBytes)-2*size, w0)
		testPut(t, s, "full", "w-fits", "waiting.txt", notes)
		_, err = s.Put(ctx, Upload{Room: "full", ID: "w-heavy", Name: "waiting.txt", Data: notes})
		testRefused(t, "rejecting upload exceeding MaxUploadBytes", err, ErrQuota)
		testExec(t, s, `UPDATE attachments SET size = ?, state = 'committed', event_id = 'user:kept', expires_at = NULL WHERE id = ?`,
			int64(MaxRoomFileBytes), w0)
		_, err = s.Commit(ctx, Commit{Room: "full", Event: "user:q1", Files: []string{w1}, Shown: true})
		testRefused(t, "rejecting commit exceeding MaxRoomFileBytes", err, ErrQuota)
		_, err = s.Put(ctx, Upload{Room: "full", ID: "w-heavy", Name: "waiting.txt", Data: notes})
		testRefused(t, "rejecting upload exceeding MaxRoomFileBytes", err, ErrQuota)
		testExec(t, s, `UPDATE attachments SET size = ? WHERE id = ?`, int64(MaxRoomFileBytes)-3*size, w0)
		testPut(t, s, "full", "w-edge", "waiting.txt", notes)
		_, err = s.Put(ctx, Upload{Room: "full", ID: "w-heavy", Name: "waiting.txt", Data: notes})
		testRefused(t, "rejecting upload 1 byte past MaxRoomFileBytes", err, ErrQuota)
		testExec(t, s, `DELETE FROM attachments WHERE room_id = 'full' AND upload_id NOT IN ('w-0', 'w-1')`)
		testExec(t, s, `UPDATE attachments SET size = 1 WHERE id = ?`, w0)
		testBulk(t, s, "full", "aaaaaaaa", blob, MaxRoomFiles-3)
		last := testPut(t, s, "full", "w-last", "waiting.txt", notes)
		_, err = s.Put(ctx, Upload{Room: "full", ID: "w-more", Name: "waiting.txt", Data: notes})
		testRefused(t, "rejecting upload past MaxRoomFiles", err, ErrQuota)
		testExec(t, s, `UPDATE attachments SET state = 'committed', event_id = 'user:kept', expires_at = NULL WHERE id = ?`, last.ID)
		testBulk(t, s, "full", "bbbbbbbb", blob, 1)
		_, err = s.Commit(ctx, Commit{Room: "full", Event: "user:q1", Files: []string{w1}, Shown: true})
		testRefused(t, "rejecting commit past MaxRoomFiles", err, ErrQuota)
		live := testValue[int64](t, s, `SELECT COUNT(*) FROM attachments WHERE expires_at IS NULL OR expires_at > ?`, time.Now().UnixMilli())
		testBulk(t, s, "other", "cccccccc", blob, int(maxStoreFiles-live-1))
		testPut(t, s, "files", "q-last", "last.txt", notes)
		_, err = s.Put(ctx, Upload{Room: "files", ID: "q-more", Name: "more.txt", Data: notes})
		testRefused(t, "rejecting upload past maxStoreFiles", err, ErrQuota)
		testExec(t, s, `DELETE FROM attachments WHERE upload_id LIKE 'bulk-%'`)
		_, _, kept, _ := testRow(t, s, w1)
		testExec(t, s, `UPDATE blobs SET size = ? WHERE id = ?`, int64(maxStoreFileBytes), kept)
		_, err = s.Put(ctx, Upload{Room: "files", ID: "q-new", Name: "new.txt", Data: []byte("New unstored bytes.\n")})
		testRefused(t, "rejecting upload past maxStoreFileBytes", err, ErrQuota)
		testPut(t, s, "files", "q-same", "same.txt", notes)
		testExec(t, s, `UPDATE blobs SET size = ? WHERE id = ?`, size, kept)
		going := testPut(t, s, "other", "q-going", "going.txt", []byte("Expiring file bytes.\n"))
		_, _, gone, _ := testRow(t, s, going.ID)
		testExec(t, s, `UPDATE blobs SET size = ? WHERE id = ?`, int64(maxStoreFileBytes), gone)
		testExec(t, s, `UPDATE attachments SET expires_at = ? WHERE id = ?`, testPast(), going.ID)
		testPut(t, s, "files", "q-new", "new.txt", []byte("New unstored bytes.\n"))
		testSame(t, "expired attachment evicted to free store quota", testValue[int64](t, s,
			`SELECT COUNT(*) FROM attachments WHERE id = ?`, going.ID), 0)
		testTrue(t, "evicted blob deleted from disk", !testOnDisk(s, gone))
	})
}

// TestFilesAreKeptHeldAndRemoved verifies attachment reconciliation against log events and open tasks, disk blob sweeping, and disband/prune cleanup.
func TestFilesAreKeptHeldAndRemoved(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	bind := func(t *testing.T, room, event string, file File) {
		t.Helper()
		_, err := s.Commit(ctx, Commit{Room: room, Event: event, Files: []string{file.ID}, Shown: true})
		testOK(t, "committing file "+file.Name+" to event "+event, err)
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
	t.Run("reconcile updates attachments based on log events and active tasks", func(t *testing.T) {
		owes := testRoom(t, s, "owes")
		asked := testSay(t, s, owes, "m1", "Share your notes.")
		listed := testPut(t, s, "owes", "r-1", "listed.txt", []byte("listed"))
		testSend(t, s, owes, "with-listed", listed)
		testExec(t, s, `UPDATE attachments SET expires_at = ? WHERE id = ?`, time.Now().Add(time.Minute).UnixMilli(), listed.ID)
		dropped := testPut(t, s, "owes", "r-2", "dropped.txt", []byte("dropped"))
		bare, err := UserEventID("without-dropped")
		testOK(t, "deriving event ID without dropped file", err)
		bind(t, "owes", bare, dropped)
		_, _, err = s.Append(ctx, Draft{Binding: owes.Binding(), ID: bare, Payload: Message{Thread: "main", Text: "No file after all."}})
		testOK(t, "appending message without bound file", err)
		late := testPut(t, s, "owes", "r-3", "late.txt", []byte("late"))
		bind(t, "owes", "dmessage:late", late)
		expire(t, late)
		waiting := testPut(t, s, "owes", "r-4", "waiting.txt", []byte("waiting"))
		bind(t, "owes", "dmessage:waiting", waiting)
		changed, err := s.Reconcile(ctx)
		testOK(t, "reconciling attachments", err)
		testSame(t, "reconciled attachment count", changed, 3)
		state, _, _, expires := testRow(t, s, listed.ID)
		testTrue(t, "logged attachment clears expires_at", state == "committed" && !expires.Valid)
		state, event, _, expires := testRow(t, s, dropped.ID)
		testTrue(t, "omitted attachment reverts to expired uploaded state", state == "uploaded" && event == "" && expires.Valid &&
			expires.Int64 <= time.Now().UnixMilli())
		state, _, _, _ = testRow(t, s, late.ID)
		testSame(t, "timed-out committed upload reverts to uploaded", state, "uploaded")
		state, _, _, expires = testRow(t, s, waiting.ID)
		testTrue(t, "unexpired pending commit remains committed", state == "committed" &&
			testGoes(expires, UploadTTL))
		task := testAdmit(t, s, 1, "ann", asked)
		lease, err := s.Acquire(ctx, owes.Binding(), "p1", testHold)
		testOK(t, "acquiring lease", err)
		attempt, err := s.Start(ctx, task.Identity, lease, 0)
		testOK(t, "starting task", err)
		owed := testPut(t, s, "owes", "r-5", "owed.txt", []byte("owed"))
		bind(t, "owes", "dmessage:owed", owed)
		expire(t, owed)
		changed, err = s.Reconcile(ctx)
		testOK(t, "reconciling during running task", err)
		testSame(t, "attachments extended while task runs", changed, 2)
		for _, file := range []File{owed, waiting} {
			state, _, _, expires = testRow(t, s, file.ID)
			testTrue(t, "committed attachment extended 2h while task runs: "+file.Name, state == "committed" &&
				testGoes(expires, 2*UploadTTL))
		}
		_, err = s.Settle(ctx, attempt, "settle:1", Settled, Result{Text: "Here.", Files: []File{owed}})
		testOK(t, "settling task referencing attachment", err)
		expire(t, owed, waiting)
		changed, err = s.Reconcile(ctx)
		testOK(t, "reconciling with unpublished task result", err)
		testSame(t, "attachments updated after task settlement", changed, 2)
		state, _, _, expires = testRow(t, s, owed.ID)
		testTrue(t, "result attachment held 2h until outcome publication", state == "committed" &&
			testGoes(expires, 2*UploadTTL))
		state, _, _, _ = testRow(t, s, waiting.ID)
		testSame(t, "unreferenced expired commit reverts to uploaded", state, "uploaded")
		expire(t, owed)
		testTell(t, s, owes, "dmessage:owed", Reply{Coordinates: task.Coordinates(), Text: "Here.", Files: []File{owed}})
		_, _, _, expires = testRow(t, s, owed.ID)
		testTrue(t, "published reply attachment retains permanent commit", !expires.Valid)
		changed, err = s.Reconcile(ctx)
		testOK(t, "reconciling once all attachments settled", err)
		testSame(t, "no changes on final reconcile", changed, 0)
	})
	t.Run("sweep cleans expired attachments orphan blobs and staging files", func(t *testing.T) {
		swept := testRoom(t, s, "swept")
		first, err := s.Sweep(ctx)
		testOK(t, "sweeping prior expired files", err)
		testSame(t, "swept expired file count from earlier test", first, 3)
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
			testOK(t, "writing stray file in blob dir", os.WriteFile(path, []byte("left"), 0o600))
		}
		long := time.Now().Add(-2 * UploadTTL)
		testOK(t, "backdating stale staged temp file", os.Chtimes(old, long, long))
		unlisted := "blob_" + strings.Repeat("f", 32)
		testExec(t, s, `INSERT INTO blobs (id, sha256, size, refs, created_at) VALUES (?, 'unlisted', 4, 1, 0)`, unlisted)
		testOK(t, "writing orphan blob file", os.WriteFile(s.blobPath(unlisted), []byte("left"), 0o600))
		testExec(t, s, `UPDATE blobs SET refs = 7 WHERE id = ?`, held)
		removed, err := s.Sweep(ctx)
		testOK(t, "running Sweep", err)
		testSame(t, "swept expired attachments and orphan blobs", removed, 3)
		testTrue(t, "expired single-ref attachment and blob deleted", rows(t, lone) == 0 && !testOnDisk(s, alone) &&
			testValue[int64](t, s, `SELECT COUNT(*) FROM blobs WHERE id = ?`, alone) == 0)
		testTrue(t, "shared blob retained with decremented refcount", rows(t, one) == 0 && rows(t, two) == 1 &&
			testOnDisk(s, pair) && testValue[int64](t, s, `SELECT refs FROM blobs WHERE id = ?`, pair) == 1)
		for _, path := range []string{stray, aside, old} {
			if _, err := os.Stat(path); err == nil {
				t.Errorf("sweep cleanup: expected %s to be deleted", filepath.Base(path))
			}
		}
		if _, err := os.Stat(fresh); err != nil {
			t.Errorf("fresh staged temp file: expected retained, got %v", err)
		}
		testTrue(t, "orphan blob row and file deleted", !testOnDisk(s, unlisted) &&
			testValue[int64](t, s, `SELECT COUNT(*) FROM blobs WHERE id = ?`, unlisted) == 0)
		testSame(t, "recomputed blob refcount for kept file", testValue[int64](t, s, `SELECT refs FROM blobs WHERE id = ?`,
			held), 1)
		expire(t, two, kept)
		removed, err = s.Sweep(ctx)
		testOK(t, "sweeping second shared attachment", err)
		testSame(t, "one attachment removed when kept copy remains committed", removed, 1)
		testTrue(t, "last shared ref deletion removes blob", !testOnDisk(s, pair))
		_, _, _, expires := testRow(t, s, kept.ID)
		testTrue(t, "committed attachment ignores expires_at and keeps blob", rows(t, kept) == 1 && !expires.Valid &&
			testOnDisk(s, held))
		asked := testSay(t, s, swept, "m1", "Share your notes.")
		task := testAdmit(t, s, 1, "ann", asked)
		lease, err := s.Acquire(ctx, swept.Binding(), "p1", testHold)
		testOK(t, "acquiring lease", err)
		_, err = s.Start(ctx, task.Identity, lease, 0)
		testOK(t, "starting task", err)
		owed := testPut(t, s, "swept", "s-5", "owed.txt", []byte("owed"))
		bind(t, "swept", "dmessage:owed", owed)
		testRoom(t, s, "plain")
		unsent := testPut(t, s, "plain", "s-6", "unsent.txt", []byte("unsent"))
		bind(t, "plain", "dmessage:unsent", unsent)
		expire(t, owed, unsent)
		removed, err = s.Sweep(ctx)
		testOK(t, "sweeping during active task in swept room", err)
		testSame(t, "only plain room expired attachment removed", removed, 1)
		_, _, _, expires = testRow(t, s, owed.ID)
		testTrue(t, "active task room attachment extended instead of swept", testGoes(expires, 2*UploadTTL))
		testSame(t, "idle room expired commit deleted", rows(t, unsent), 0)
		testBulk(t, s, "plain", "dddddddd", held, sweepBatch+1)
		testExec(t, s, `UPDATE attachments SET state = 'uploaded', event_id = NULL, expires_at = ? WHERE upload_id LIKE 'bulk-%'`, testPast())
		removed, err = s.Sweep(ctx)
		testOK(t, "sweeping across multiple batches", err)
		testSame(t, "multi-batch sweep count", removed, sweepBatch+1)
		testTrue(t, "kept blob preserved across batch sweep", testOnDisk(s, held))
	})
	t.Run("room disband and prune clean up attachments", func(t *testing.T) {
		gone := testRoom(t, s, "gone")
		shared := testPut(t, s, "gone", "g-1", "shared.txt", []byte("shared"))
		testSend(t, s, gone, "with-shared", shared)
		waiting := testPut(t, s, "gone", "g-2", "waiting.txt", []byte("waiting"))
		_, _, kept, _ := testRow(t, s, shared.ID)
		left, err := s.Disband(ctx, gone.Binding())
		testOK(t, "disbanding room with attachments", err)
		state, _, _, expires := testRow(t, s, shared.ID)
		testTrue(t, "committed file transitions to disbanded with grace expiry", state == "disbanded" && expires.Valid &&
			expires.Int64 == left.Disbanded.UnixMilli()+DisbandedGrace.Milliseconds())
		state, _, _, expires = testRow(t, s, waiting.ID)
		testTrue(t, "uncommitted file retains upload TTL after disband", state == "uploaded" &&
			testGoes(expires, UploadTTL))
		_, _, err = s.Fetch(ctx, "gone", shared.ID, "")
		testRefused(t, "rejecting room-reader Fetch on disbanded room", err, ErrNoFile)
		_, _, err = s.Fetch(ctx, "gone", shared.ID, "ann")
		testRefused(t, "rejecting member Fetch on disbanded room", err, ErrNoFile)
		_, err = s.Put(ctx, Upload{Room: "gone", ID: "g-3", Name: "more.txt", Data: []byte("more")})
		testRefused(t, "rejecting Put on disbanded room", err, ErrNoRoom)
		_, err = s.Commit(ctx, Commit{Room: "gone", Event: "user:e1", Files: []string{waiting.ID}, Shown: true})
		testRefused(t, "rejecting Commit on disbanded room", err, ErrNoRoom)
		removed, err := s.Sweep(ctx)
		testOK(t, "sweeping during disbanded grace period", err)
		testSame(t, "disbanded attachments retained within grace period", removed, 0)
		expire(t, shared)
		removed, err = s.Sweep(ctx)
		testOK(t, "sweeping expired disbanded attachment", err)
		testSame(t, "disbanded attachment swept after expiry", removed, 1)
		testTrue(t, "expired disbanded attachment and blob deleted", rows(t, shared) == 0 && !testOnDisk(s, kept))
		old := testRoom(t, s, "old")
		stayed := testPut(t, s, "old", "o-1", "stayed.txt", []byte("stayed"))
		testSend(t, s, old, "with-stayed", stayed)
		_, err = s.Disband(ctx, old.Binding())
		testOK(t, "disbanding room to prune later", err)
		testExec(t, s, `UPDATE attachments SET state = 'committed', expires_at = NULL WHERE id = ?`, stayed.ID)
		testExec(t, s, `UPDATE rooms SET disbanded_at = ? WHERE id = 'old'`, time.Now().Add(-Retention-time.Hour).UnixMilli())
		pruned, err := s.Prune(ctx)
		testOK(t, "pruning expired disbanded room", err)
		testSame(t, "pruned room count", pruned, 1)
		state, _, _, expires = testRow(t, s, stayed.ID)
		testTrue(t, "pruned room expires remaining attachments for sweep", state == "disbanded" &&
			expires.Valid && expires.Int64 <= testPast())
		removed, err = s.Sweep(ctx)
		testOK(t, "sweeping pruned room attachments", err)
		testSame(t, "swept pruned room attachment count", removed, 1)
		testSame(t, "pruned room attachment deleted", rows(t, stayed), 0)
	})
}

// TestAStopNobodyConfirmsIsPutOff verifies DeferStopping preconditions, idempotency, conflict checks, and post-release replay.
func TestAStopNobodyConfirmsIsPutOff(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	made := testRoom(t, s, "room")
	said := testSay(t, s, made, "m1", "Hello.")
	lease, err := s.Acquire(ctx, made.Binding(), "proc", testHold)
	testOK(t, "acquiring lease", err)
	task := testAdmit(t, s, 1, "ann", said)
	attempt, err := s.Start(ctx, task.Identity, lease, 0)
	testOK(t, "starting task", err)
	_, err = s.DeferStopping(ctx, task.Identity, lease, attempt.Generation, 0, "member_unreachable")
	testRefused(t, "rejecting DeferStopping on non-stopping task", err, ErrStaleTask)
	halted, err := s.BeginStop(ctx, task.Identity, "stop-1", 0)
	testOK(t, "beginning task stop", err)
	for _, bad := range []struct {
		what                string
		generation, cancels int64
		reason              string
		lease               Lease
	}{
		{"multi-word reason", attempt.Generation, halted.Cancels, "not a word", lease},
		{"zero generation", 0, halted.Cancels, "member_unreachable", lease},
		{"mismatched room lease", attempt.Generation, halted.Cancels, "member_unreachable", Lease{Room: "other"}},
	} {
		_, err := s.DeferStopping(ctx, task.Identity, bad.lease, bad.generation, bad.cancels, bad.reason)
		testRefused(t, "rejecting DeferStopping with "+bad.what, err, ErrInvalid)
	}
	_, err = s.DeferStopping(ctx, task.Identity, lease, attempt.Generation, 0, "member_unreachable")
	testRefused(t, "rejecting DeferStopping with stale cancel count", err, ErrStaleTask)
	deferred, err := s.DeferStopping(ctx, task.Identity, lease, attempt.Generation, halted.Cancels, "member_unreachable")
	testOK(t, "deferring stopping task", err)
	testSame(t, "deferred task status", deferred.Status, Deferred)
	testSame(t, "deferred task preserves cancel ID", deferred.Cancel, "stop-1")
	testSame(t, "deferred task preserves cancel count", deferred.Cancels, halted.Cancels)
	testTrue(t, "deferred task records retryable reason", deferred.Result != nil &&
		deferred.Result.Reason == "member_unreachable" && deferred.Result.Retryable)
	again, err := s.DeferStopping(ctx, task.Identity, lease, attempt.Generation, halted.Cancels, "member_unreachable")
	testOK(t, "idempotent DeferStopping", err)
	testSame(t, "idempotent DeferStopping status", again.Status, Deferred)
	testSame(t, "idempotent DeferStopping preserves Updated", again.Updated, deferred.Updated)
	_, err = s.DeferStopping(ctx, task.Identity, lease, attempt.Generation, halted.Cancels, "member_unseated")
	testRefused(t, "rejecting DeferStopping with conflicting reason", err, ErrStaleTask)
	testOK(t, "releasing lease", s.Release(ctx, lease))
	_, err = s.DeferStopping(ctx, task.Identity, lease, attempt.Generation, halted.Cancels, "member_unreachable")
	testOK(t, "idempotent DeferStopping succeeds after lease release", err)
	// User discards or retries the deferred task.
	discarded, err := s.Cancel(ctx, task.Identity, "discard:1", halted.Cancels)
	testOK(t, "cancelling deferred task", err)
	testSame(t, "cancelled task status", discarded.Status, Cancelled)
}

// TestAppendCheckOrder verifies validation precedence (authority/epoch -> fence cursor -> files) and host-only reserve enforcement on full rooms.
func TestAppendCheckOrder(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	found := testRoom(t, s, "order")
	id, err := UserEventID("ordered")
	testOK(t, "deriving message ID", err)
	listed := File{ID: "att_" + strings.Repeat("c", 32), Kind: FileOther, Name: "notes.txt", Size: 5, Mime: "text/plain"}
	draft := Draft{Binding: found.Binding(), ID: id, Payload: Message{Thread: "main", Text: "Hello", Files: []File{listed}}, Fenced: true,
		After: found.Latest + 6}
	later := draft
	later.Epoch = 2
	_, _, err = s.Append(ctx, later)
	testRefused(t, "epoch check runs before fence check", err, ErrAuthority)
	foreign := draft
	foreign.Authority = "install:other"
	_, _, err = s.Append(ctx, foreign)
	testRefused(t, "authority check runs before fence check", err, ErrAuthority)
	_, _, err = s.Append(ctx, draft)
	testRefused(t, "fence check fails before file lookup", err, ErrChanged)
	testTrue(t, "fence failure does not report ErrFiles", !errors.Is(err, ErrFiles))
	draft.After = found.Latest
	_, _, err = s.Append(ctx, draft)
	testRefused(t, "missing file reported once fence matches", err, ErrFiles)
	testSame(t, "latest seq unchanged after failed appends", testLatest(t, s, "order"), found.Latest)
	full := testRoom(t, s, "reserve")
	testExec(t, s, `UPDATE rooms SET next_seq = ? WHERE id = 'reserve'`, MaxEvents+1)
	asked, err := UserEventID("reserved")
	testOK(t, "deriving user message ID", err)
	_, _, err = s.Append(ctx, Draft{Binding: full.Binding(), ID: asked, Payload: Message{Thread: "main", Text: "One more."}, Reserve: true})
	testRefused(t, "user message cannot use host reserve", err, ErrFull)
	told, _, err := s.Append(ctx, Draft{Binding: full.Binding(), ID: "notice", Payload: Outage{Error: "No model answers."}, Reserve: true})
	testOK(t, "host event uses reserve on full room", err)
	testSame(t, "reserved host event seq", told.Seq, MaxEvents+1)
}

// TestRenameAndDisbandAfterTheRoomEnds verifies Rename/Disband error codes and idempotency after disbanding and retention pruning.
func TestRenameAndDisbandAfterTheRoomEnds(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	found := testRoom(t, s, "ended")
	left, err := s.Disband(ctx, found.Binding())
	testOK(t, "disbanding room", err)
	_, _, _, err = s.Rename(ctx, found.Binding(), "rename-1", "Elsewhere")
	testRefused(t, "rejecting rename on disbanded room", err, ErrNoRoom)
	testTrue(t, "disbanded room with log is not ErrExpired", !errors.Is(err, ErrExpired))
	foreign := Binding{Room: "ended", Authority: "install:other", Epoch: 9}
	again, err := s.Disband(ctx, foreign)
	testOK(t, "idempotent disband matches across differing bindings", err)
	testTrue(t, "idempotent disband preserves event and timestamp", again.Replayed && !again.Expired &&
		again.Event != nil && again.Event.ID == "system:room-disbanded" && again.Disbanded.Equal(left.Disbanded))
	testExec(t, s, `UPDATE rooms SET disbanded_at = ? WHERE id = 'ended'`, time.Now().Add(-Retention-time.Hour).UnixMilli())
	removed, err := s.Prune(ctx)
	testOK(t, "pruning expired disbanded room", err)
	testSame(t, "pruned room count", removed, 1)
	_, _, _, err = s.Rename(ctx, found.Binding(), "rename-2", "Elsewhere")
	testRefused(t, "rejecting rename on pruned room returns ErrExpired", err, ErrExpired)
	gone, err := s.Disband(ctx, foreign)
	testOK(t, "idempotent disband after prune", err)
	testTrue(t, "post-prune disband reports Expired=true and nil Event", gone.Replayed && gone.Expired && gone.Event == nil)
}
