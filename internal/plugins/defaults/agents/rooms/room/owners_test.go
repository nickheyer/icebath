package room

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"
)

// testOwner returns the stored room owner and whether one exists.
func testOwner(t *testing.T, s *Store, room string) (string, bool) {
	t.Helper()
	owner, ok, err := s.Owner(t.Context(), room)
	testOK(t, "reading owner for room "+room, err)
	return owner, ok
}

// testClaimed creates a room with default members and an owner claim by actor at epoch 1.
func testClaimed(t *testing.T, s *Store, id, actor string, rule OwnerRule) (Room, bool, error) {
	return s.Create(t.Context(), Spec{ID: id, Name: "Room " + id, Members: testMembers(), Owner: &OwnerClaim{Epoch: 1, Actor: actor,
		Rule: rule}})
}

// testWords asserts that err is a store Refusal with exact message want.
func testWords(t *testing.T, what string, err error, want string) {
	t.Helper()
	var refusal *Refusal
	if !errors.As(err, &refusal) || refusal.Message != want {
		t.Errorf("%s: expected refusal %q, got %v", what, want, err)
	}
}

// testPushed builds a sync payload from install:home for room id with a creation event and epoch-1 evidence.
func testPushed(t *testing.T, id string) Pushed {
	t.Helper()
	_, roster, err := seated(testMembers())
	testOK(t, "encoding roster for work evidence", err)
	anchor, err := digestOf([]any{1, "system:room-created"})
	testOK(t, "computing anchor for work evidence", err)
	lineage, err := digestOf([]Span{{Authority: "install:home", Epoch: 1}})
	testOK(t, "computing lineage for work evidence", err)
	work := Evidence{Room: id, Authority: "install:home", Epoch: 1, Roster: hexSum(roster), Through: 1, Anchor: anchor, Lineage: lineage,
		Tasks: []EvidenceTask{}, Runs: []EvidenceRun{}, Limits: evidenceLimits, Revision: 1, Captured: time.UnixMilli(1000)}
	digest, err := work.digest()
	testOK(t, "computing work evidence digest", err)
	work.Digest = digest
	return Pushed{Room: id, Name: "Shared " + id, Members: testMembers(), Authority: "install:home", Epoch: 1, Latest: 1,
		Events: []Event{{Room: id, Seq: 1, ID: "system:room-created", Actor: system(), Epoch: 1,
			Payload: Creation{Name: "Shared " + id, Members: []string{"ann", "bob"}}, At: time.UnixMilli(1000)}},
		Home: "install:home", Label: "Home", URL: "https://home.example", Profile: "default", Work: &work}
}

// testShared ingests a replica copy for room id from install:home.
func testShared(t *testing.T, s *Store, id string) {
	t.Helper()
	stored, err := s.Ingest(t.Context(), testPushed(t, id))
	testOK(t, "ingesting replica for room "+id, err)
	testSame(t, "ingested event count for room "+id, stored, 1)
}

// TestRoomOwnerClaims verifies room ownership claims, OwnerRule matching, epoch fencing, and rollback behavior.
// Subtests preserve upstream Python contract test names.
func TestRoomOwnerClaims(t *testing.T) {
	t.Run("test_create_room_with_an_owner_claims_it_and_claim_owner_authorizes_only_that_owner", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made, fresh, err := testClaimed(t, s, "room", "alice", nil)
		testOK(t, "creating room with owner claim", err)
		testTrue(t, "owned room should be newly created", fresh)
		testSame(t, "epoch for owned room", made.Epoch, 1)
		testDeep(t, "members in owned room", made.Members, testMembers())
		owner, ok := testOwner(t, s, "room")
		testTrue(t, "owned room has owner record", ok)
		testSame(t, "stored owner", owner, "alice")
		owned, err := s.Owned(ctx)
		testOK(t, "listing owned rooms", err)
		testDeep(t, "owned rooms list", owned, []string{"room"})
		testOK(t, "owner re-claiming room", s.ClaimOwner(ctx, 1, "room", "alice", nil))
		testRefused(t, "non-owner claiming room", s.ClaimOwner(ctx, 1, "room", "bob", nil), ErrOwner)
		testRefused(t, "claiming unowned room without Create", s.ClaimOwner(ctx, 1, "elsewhere", "alice", nil), ErrOwner)
		_, ok = testOwner(t, s, "elsewhere")
		testTrue(t, "rejected claim leaves room unowned", !ok)
		owner, _ = testOwner(t, s, "room")
		testSame(t, "stored owner after rejected claim", owner, "alice")
	})
	t.Run("test_claims_read_the_stored_owner_through_the_owner_rule", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		var asked []string
		rule := OwnerRule(func(stored, subject string) bool {
			asked = append(asked, stored+" > "+subject)
			return stored == "basic:admin" && subject == "uid:501"
		})
		_, fresh, err := testClaimed(t, s, "room", "basic:admin", rule)
		testOK(t, "creating room with auth token owner", err)
		testTrue(t, "room with auth token owner should be newly created", fresh)
		testDeep(t, "rule skipped when stored matches subject exactly", asked, []string(nil))
		testOK(t, "host owner claiming room via rule", s.ClaimOwner(ctx, 1, "room", "uid:501", rule))
		testDeep(t, "rule invocation order", asked, []string{"basic:admin > uid:501"})
		_, fresh, err = testClaimed(t, s, "room", "uid:501", rule)
		testOK(t, "host owner retrying Create", err)
		testTrue(t, "host owner retry returns existing room", !fresh)
		owner, _ := testOwner(t, s, "room")
		testSame(t, "stored owner remains original stamp", owner, "basic:admin")
		for _, claim := range []struct {
			actor string
			rule  OwnerRule
		}{{"uid:999999", rule}, {"uid:501", nil}} {
			testRefused(t, "claim by "+claim.actor, s.ClaimOwner(ctx, 1, "room", claim.actor,
				claim.rule), ErrOwner)
			_, _, err := testClaimed(t, s, "room", claim.actor, claim.rule)
			testRefused(t, "Create replay by "+claim.actor, err, ErrOwner)
		}
		owner, _ = testOwner(t, s, "room")
		testSame(t, "stored owner after rejected claims", owner, "basic:admin")
	})
	t.Run("test_the_owner_replays_an_identical_create_and_anyone_else_is_refused", func(t *testing.T) {
		s := testStore(t)
		made, _, err := testClaimed(t, s, "room", "alice", nil)
		testOK(t, "creating room with owner claim", err)
		again, fresh, err := testClaimed(t, s, "room", "alice", nil)
		testOK(t, "owner retrying identical Create", err)
		testTrue(t, "owner retry returns existing room", !fresh)
		testSame(t, "latest sequence on Create retry", again.Latest, 1)
		testTrue(t, "Create retry preserves Updated timestamp", again.Updated.Equal(made.Updated))
		_, _, err = testClaimed(t, s, "room", "bob", nil)
		testRefused(t, "other actor creating same room", err, ErrOwner)
		owner, _ := testOwner(t, s, "room")
		testSame(t, "stored owner after other actor's Create", owner, "alice")
	})
	t.Run("test_an_owner_claim_never_adopts_a_room_id_with_history", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testRoom(t, s, "unowned")
		gone := testRoom(t, s, "gone")
		_, err := s.Disband(ctx, gone.Binding())
		testOK(t, "disbanding room", err)
		aged := testRoom(t, s, "aged")
		_, err = s.Disband(ctx, aged.Binding())
		testOK(t, "disbanding room to expire", err)
		testExec(t, s, `UPDATE rooms SET disbanded_at = ? WHERE id = 'aged'`, time.Now().Add(-Retention-time.Hour).UnixMilli())
		removed, err := s.Prune(ctx)
		testOK(t, "pruning expired disbanded room", err)
		testSame(t, "pruned room count", removed, 1)
		// Ownership claim runs first in Create, rejecting live, disbanded, or retired room IDs.
		for _, id := range []string{"unowned", "gone", "aged"} {
			_, _, err := testClaimed(t, s, id, "alice", nil)
			testRefused(t, "owner claim on existing/historical room "+id, err, ErrOwner)
		}
		owned, err := s.Owned(ctx)
		testOK(t, "listing owned rooms", err)
		testSame(t, "owned count after rejected claims", len(owned), 0)
	})
	t.Run("test_the_owner_claim_and_the_room_commit_or_roll_back_together", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		authority, err := s.Authority(ctx)
		testOK(t, "initializing store", err)
		testOK(t, "filling live rooms cap", s.write(ctx, func(x *tx) error {
			for i := 0; i < maxLive; i++ {
				if _, err := x.ExecContext(ctx, `INSERT INTO rooms (id, name, members, authority, created_at, updated_at) VALUES (?, 'Filler', `+
					`'[]', ?, ?, ?)`, fmt.Sprintf("filler-%03d", i), authority, x.stamp(), x.stamp()); err != nil {
					return err
				}
			}
			return nil
		}))
		// Live-room cap rejects creation after ownership check; ownership insert must roll back too.
		_, _, err = testClaimed(t, s, "one-more", "alice", nil)
		testRefused(t, "creating owned room past live cap", err, ErrFull)
		_, ok := testOwner(t, s, "one-more")
		testTrue(t, "rolled-back room has no owner", !ok)
		_, err = s.Room(ctx, "one-more", true)
		testRefused(t, "reading rolled-back room", err, ErrNoRoom)
		// Epoch 0 fails validation before writing anything.
		_, _, err = s.Create(ctx, Spec{ID: "fenced", Name: "Fenced", Members: testMembers(), Owner: &OwnerClaim{Epoch: 0, Actor: "alice"}})
		testRefused(t, "owner claim at epoch 0", err, ErrInvalid)
		_, ok = testOwner(t, s, "fenced")
		testTrue(t, "epoch-0 rejected room has no owner", !ok)
		_, err = s.Room(ctx, "fenced", true)
		testRefused(t, "reading epoch-0 rejected room", err, ErrNoRoom)
		// Stale epoch claim is rejected by fence before writing owner.
		_, _, err = s.Create(ctx, Spec{ID: "filler-000", Name: "Filler", Members: []Member{}, Owner: &OwnerClaim{Epoch: 2, Actor: "alice"}})
		testRefused(t, "owner claim at stale epoch", err, ErrAuthority)
		_, ok = testOwner(t, s, "filler-000")
		testTrue(t, "stale-epoch room remains unowned", !ok)
		hosted, err := s.Hosted(ctx)
		testOK(t, "listing hosted rooms", err)
		testSame(t, "hosted room count after rejected claims", len(hosted), maxLive)
	})
	t.Run("cannot create hosted room under replicated room ID", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testShared(t, s, "shared")
		// Owner claim rolls back when room ID collides with an existing replica.
		_, _, err := s.Create(ctx, Spec{ID: "shared", Name: "Shared", Members: testMembers(), Owner: &OwnerClaim{Epoch: 1, Actor: "alice"}})
		testRefused(t, "creating owned room matching replica ID", err, ErrRoomTaken)
		_, ok := testOwner(t, s, "shared")
		testTrue(t, "replicated room remains unowned after rejected Create", !ok)
		_, _, err = s.Create(ctx, Spec{ID: "shared", Name: "Shared", Members: testMembers()})
		testRefused(t, "creating unowned room matching replica ID", err, ErrRoomTaken)
		_, err = s.Room(ctx, "shared", true)
		testRefused(t, "reading rejected hosted room", err, ErrNoRoom)
		_, err = s.Replica(ctx, "shared", false)
		testOK(t, "verifying replica still accessible", err)
		// Existing replica can still be promoted normally.
		_, err = s.Promote(ctx, "shared", "", "carol")
		testOK(t, "promoting replica after rejected Creates", err)
		owner, _ := testOwner(t, s, "shared")
		testSame(t, "owner of promoted replica", owner, "carol")
	})
	t.Run("test_owner_claims_stay_in_their_profile", func(t *testing.T) {
		s, other := testStore(t), testStore(t)
		ctx := t.Context()
		_, _, err := testClaimed(t, s, "room", "alice", nil)
		testOK(t, "creating owned room in first store", err)
		_, ok := testOwner(t, other, "room")
		testTrue(t, "separate store sees no owner for room", !ok)
		owned, err := other.Owned(ctx)
		testOK(t, "listing owned rooms in separate store", err)
		testSame(t, "owned room count in separate store", len(owned), 0)
		testRefused(t, "claiming room from separate store", other.ClaimOwner(ctx, 1, "room", "alice", nil), ErrOwner)
	})
	t.Run("test_claim_owner_checks_the_epoch_before_the_owner", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		_, _, err := testClaimed(t, s, "room", "alice", nil)
		testOK(t, "creating owned room", err)
		testRefused(t, "owner claiming at stale epoch", s.ClaimOwner(ctx, 2, "room", "alice", nil), ErrAuthority)
		testRefused(t, "non-owner claiming at stale epoch", s.ClaimOwner(ctx, 2, "room", "bob", nil), ErrAuthority)
		testRefused(t, "owner claiming at epoch 0", s.ClaimOwner(ctx, 0, "room", "alice", nil), ErrInvalid)
		_, err = s.Demote(ctx, "room", "install:elsewhere", 2)
		testOK(t, "demoting room to another icebath instance", err)
		for _, epoch := range []int64{1, 2} {
			testRefused(t, fmt.Sprintf("owner claiming at epoch %d after demotion", epoch),
				s.ClaimOwner(ctx, epoch, "room", "alice", nil), ErrAuthority)
		}
	})
	t.Run("claim requires valid room ID and actor", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		_, _, err := testClaimed(t, s, "room", "alice", nil)
		testOK(t, "creating owned room", err)
		for _, claim := range []struct{ what, room, actor string }{
			{"room ID with space", "bad id", "alice"},
			{"empty actor", "room", ""},
			{"actor exceeding byte limit", "room", strings.Repeat("a", maxOwner+1)},
			{"non-UTF-8 actor", "room", "alice\xff"},
		} {
			testRefused(t, "claim with "+claim.what, s.ClaimOwner(ctx, 1, claim.room, claim.actor, nil), ErrInvalid)
		}
		testOK(t, "claim with untrimmed room ID", s.ClaimOwner(ctx, 1, " room ", "alice", nil))
		_, _, err = testClaimed(t, s, "fresh", strings.Repeat("a", maxOwner+1), nil)
		testRefused(t, "creating room with oversized actor", err, ErrInvalid)
		_, err = s.Room(ctx, "fresh", false)
		testRefused(t, "verifying rejected room was not created", err, ErrNoRoom)
		_, _, err = testClaimed(t, s, "long", strings.Repeat("a", maxOwner), nil)
		testOK(t, "creating room with actor at byte limit", err)
	})
}

// TestTransportBindings verifies write-once transport bindings, epoch fencing, and pruning on disband/shed.
func TestTransportBindings(t *testing.T) {
	first := `{"owner": "alice", "selector": {"room_id": "room"}}`
	t.Run("test_bind_transport_is_insert_if_absent_and_refuses_a_different_binding", func(t *testing.T) {
		s, other := testStore(t), testStore(t)
		ctx := t.Context()
		testRoom(t, s, "room")
		testOK(t, "binding session", s.BindTransport(ctx, 1, "room", "room_session", first))
		testOK(t, "re-binding session with identical payload", s.BindTransport(ctx, 1, "room", "room_session", first))
		for _, binding := range []string{`{"owner": "bob", "selector": {"room_id": "room"}}`, strings.ReplaceAll(first, " ", "")} {
			testRefused(t, "binding session to different payload "+binding, s.BindTransport(ctx, 1, "room", "room_session", binding), ErrOwner)
		}
		bound, ok, err := s.Transport(ctx, "room_session")
		testOK(t, "reading session binding", err)
		testTrue(t, "session has binding", ok)
		testSame(t, "session binding payload", bound, first)
		_, ok, err = s.Transport(ctx, "other")
		testOK(t, "reading unbound session", err)
		testTrue(t, "unbound session returns false", !ok)
		_, ok, err = other.Transport(ctx, "room_session")
		testOK(t, "reading session from separate store", err)
		testTrue(t, "separate store has no binding for session", !ok)
		testOK(t, "binding session for missing room", s.BindTransport(ctx, 1, "missing", "s-missing", "{}"))
	})
	t.Run("test_bind_transport_under_a_stale_epoch_writes_nothing", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testRoom(t, s, "room")
		testRefused(t, "binding at stale epoch", s.BindTransport(ctx, 2, "room", "s-1", "{}"), ErrAuthority)
		testRefused(t, "binding at epoch 0", s.BindTransport(ctx, 0, "room", "s-1", "{}"), ErrInvalid)
		_, err := s.Demote(ctx, "room", "install:elsewhere", 2)
		testOK(t, "demoting room to another icebath instance", err)
		testRefused(t, "binding after demotion", s.BindTransport(ctx, 2, "room", "s-1", "{}"), ErrAuthority)
		_, ok, err := s.Transport(ctx, "s-1")
		testOK(t, "checking rejected binding", err)
		testTrue(t, "rejected bindings wrote nothing", !ok)
	})
	t.Run("test_a_binding_that_dies_at_publication_leaves_nothing", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testRoom(t, s, "room")
		dead, cancel := context.WithCancel(ctx)
		cancel()
		err := s.BindTransport(dead, 1, "room", "s", "{}")
		testTrue(t, "cancelled context returns context.Canceled", errors.Is(err, context.Canceled))
		_, ok, err := s.Transport(ctx, "s")
		testOK(t, "checking binding after cancelled write", err)
		testTrue(t, "cancelled write left session unbound", !ok)
		testOK(t, "binding session after failed write", s.BindTransport(ctx, 1, "room", "s", "{}"))
		bound, _, err := s.Transport(ctx, "s")
		testOK(t, "reading session binding", err)
		testSame(t, "session binding payload", bound, "{}")
	})
	t.Run("binding validates room ID, session ID, and payload", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testRoom(t, s, "room")
		for _, bind := range []struct{ what, room, session, binding string }{
			{"room ID with space", "bad id", "s", "{}"},
			{"empty session", "room", "", "{}"},
			{"session exceeding byte limit", "room", strings.Repeat("s", maxOwner+1), "{}"},
			{"binding exceeding byte limit", "room", "s", strings.Repeat("b", maxBinding+1)},
			{"non-UTF-8 binding", "room", "s", "{\xff}"},
		} {
			testRefused(t, "binding with "+bind.what, s.BindTransport(ctx, 1, bind.room, bind.session, bind.binding), ErrInvalid)
		}
		testOK(t, "binding payload at byte limit", s.BindTransport(ctx, 1, "room", "s", strings.Repeat("b", maxBinding)))
	})
	t.Run("pruning disbanded room deletes its session transport bindings", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		gone := testRoom(t, s, "room")
		testRoom(t, s, "kept")
		for _, seat := range [][3]string{{"room", "ann", "s-1"}, {"room", "bob", "s-2"}, {"kept", "ann", "s-3"}} {
			testOK(t, "binding session "+seat[2], s.BindTransport(ctx, 1, seat[0], seat[2], `{"room":"`+seat[0]+`"}`))
			testOK(t, "seating session "+seat[2], s.Seat(ctx, seat[0], seat[1], seat[2]))
		}
		_, err := s.Disband(ctx, gone.Binding())
		testOK(t, "disbanding room", err)
		testSame(t, "bindings retained until prune", testValue[int](t, s, `SELECT COUNT(*) FROM transports`), 3)
		testExec(t, s, `UPDATE rooms SET disbanded_at = 1 WHERE id = 'room'`)
		_, err = s.Prune(ctx)
		testOK(t, "pruning expired disbanded room", err)
		testSame(t, "remaining bindings after prune", testValue[string](t, s,
			`SELECT group_concat(session) FROM (SELECT session FROM transports ORDER BY session)`), "s-3")
	})
	t.Run("shedding demoted room deletes its session transport bindings", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testRoom(t, s, "room")
		testRoom(t, s, "kept")
		for _, seat := range [][3]string{{"room", "ann", "s-1"}, {"room", "bob", "s-2"}, {"kept", "ann", "s-3"}} {
			testOK(t, "binding session "+seat[2], s.BindTransport(ctx, 1, seat[0], seat[2], `{"room":"`+seat[0]+`"}`))
			testOK(t, "seating session "+seat[2], s.Seat(ctx, seat[0], seat[1], seat[2]))
		}
		_, err := s.Demote(ctx, "room", "install:home", 2)
		testOK(t, "demoting room", err)
		testSame(t, "bindings retained before shed", testValue[int](t, s, `SELECT COUNT(*) FROM transports`), 3)
		_, err = testSync(t, s, "room", 2, testMade("room"))
		testOK(t, "shedding room as Ingest writes its replica", err)
		testSame(t, "remaining bindings after shed", testValue[string](t, s,
			`SELECT group_concat(session) FROM (SELECT session FROM transports ORDER BY session)`), "s-3")
		testSame(t, "remaining sessions for shed room", testValue[int](t, s, `SELECT COUNT(*) FROM sessions WHERE room_id = 'room'`), 0)
	})
}

// TestOwnerProbes verifies read-only probes do not create files or block behind writers.
func TestOwnerProbes(t *testing.T) {
	t.Run("test_probe_room_owner_answers_from_the_bound_profile_without_creating_its_store", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		found, err := s.ProbeOwner(ctx, "room")
		testOK(t, "probing uncreated database", err)
		testTrue(t, "uncreated database reports no owner", !found)
		_, err = os.Stat(s.path())
		testTrue(t, "probe does not create missing database file", errors.Is(err, fs.ErrNotExist))
		_, _, err = testClaimed(t, s, "room", "alice", nil)
		testOK(t, "creating owned room", err)
		testRoom(t, s, "plain")
		for _, probe := range []struct {
			room  string
			owned bool
		}{{"room", true}, {"other", false}, {"plain", false}} {
			found, err := s.ProbeOwner(ctx, probe.room)
			testOK(t, "probing owner for room "+probe.room, err)
			testSame(t, "owner probe result for "+probe.room, found, probe.owned)
		}
	})
	t.Run("test_probe_hosted_room_sees_live_rooms_of_its_file_only", func(t *testing.T) {
		s, other := testStore(t), testStore(t)
		ctx := t.Context()
		found, err := s.ProbeRoom(ctx, "room")
		testOK(t, "probing uncreated database", err)
		testTrue(t, "uncreated database reports no room", !found)
		_, err = os.Stat(s.path())
		testTrue(t, "room probe does not create missing database file", errors.Is(err, fs.ErrNotExist))
		made := testRoom(t, s, "room")
		testRoom(t, other, "elsewhere")
		for _, probe := range []struct {
			room string
			live bool
		}{{"room", true}, {"elsewhere", false}, {"other", false}} {
			found, err := s.ProbeRoom(ctx, probe.room)
			testOK(t, "probing room "+probe.room, err)
			testSame(t, "room probe result for "+probe.room, found, probe.live)
		}
		_, err = s.Disband(ctx, made.Binding())
		testOK(t, "disbanding room", err)
		found, err = s.ProbeRoom(ctx, "room")
		testOK(t, "probing disbanded room", err)
		testTrue(t, "disbanded room reports false", !found)
	})
	t.Run("locked database returns ErrProbe", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testOK(t, "creating store directory", os.MkdirAll(s.Folder(), 0o700))
		holder, err := sql.Open("sqlite", s.path())
		testOK(t, "opening database from second connection", err)
		t.Cleanup(func() { holder.Close() })
		_, err = holder.ExecContext(ctx, `CREATE TABLE unrelated (id INTEGER PRIMARY KEY)`)
		testOK(t, "creating unrelated table", err)
		found, err := s.ProbeOwner(ctx, "room")
		testOK(t, "probing missing owners table", err)
		testTrue(t, "missing owners table reports false", !found)
		found, err = s.ProbeRoom(ctx, "room")
		testOK(t, "probing missing rooms table", err)
		testTrue(t, "missing rooms table reports false", !found)
		_, err = holder.ExecContext(ctx, `CREATE TABLE owners (room_id TEXT PRIMARY KEY, owner TEXT NOT NULL);
CREATE TABLE rooms (id TEXT PRIMARY KEY, disbanded_at INTEGER);
INSERT INTO owners (room_id, owner) VALUES ('room', 'alice');
INSERT INTO rooms (id, disbanded_at) VALUES ('room', NULL);`)
		testOK(t, "creating owners and rooms tables", err)
		conn, err := holder.Conn(ctx)
		testOK(t, "pinning connection for lock", err)
		t.Cleanup(func() { conn.Close() })
		// DELETE journal mode blocks readers during BEGIN EXCLUSIVE.
		_, err = conn.ExecContext(ctx, `BEGIN EXCLUSIVE`)
		testOK(t, "acquiring exclusive write lock", err)
		_, err = s.ProbeOwner(ctx, "room")
		testRefused(t, "probing owner under exclusive lock", err, ErrProbe)
		testWords(t, "owner probe error message", err, "Room owners cannot be checked right now. Try again shortly.")
		_, err = s.ProbeRoom(ctx, "room")
		testRefused(t, "probing room under exclusive lock", err, ErrProbe)
		testWords(t, "room probe error message", err, "Rooms cannot be checked right now. Try again shortly.")
		_, err = conn.ExecContext(ctx, `ROLLBACK`)
		testOK(t, "releasing exclusive lock", err)
		found, err = s.ProbeOwner(ctx, "room")
		testOK(t, "probing owner after unlock", err)
		testTrue(t, "owner probe succeeds after unlock", found)
		found, err = s.ProbeRoom(ctx, "room")
		testOK(t, "probing room after unlock", err)
		testTrue(t, "room probe succeeds after unlock", found)
	})
	t.Run("database in directory containing query/fragment characters answers probes", func(t *testing.T) {
		s, _ := testOddStore(t)
		ctx := t.Context()
		_, _, err := testClaimed(t, s, "room", "alice", nil)
		testOK(t, "creating owned room", err)
		found, err := s.ProbeOwner(ctx, "room")
		testOK(t, "probing owner", err)
		testTrue(t, "owner probe succeeds for special-char path", found)
		found, err = s.ProbeRoom(ctx, "room")
		testOK(t, "probing room", err)
		testTrue(t, "room probe succeeds for special-char path", found)
	})
}

// TestPromoteClaimsTheCopy verifies replica promotion sets ownership, resets router claims, retains historical evidence, and guards IDs.
func TestPromoteClaimsTheCopy(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	self, err := s.Authority(ctx)
	testOK(t, "initializing store", err)
	t.Run("promoted room records owner, clears router claims, and archives prior work evidence", func(t *testing.T) {
		testShared(t, s, "copy")
		held, err := s.ClaimRouter(ctx, "copy", "user:one", "router-a", time.Now().Add(time.Hour))
		testOK(t, "claiming router on replica", err)
		testTrue(t, "router claim acquired on replica", held)
		promoted, err := s.Promote(ctx, "copy", "Home unavailable.", "carol")
		testOK(t, "promoting replica", err)
		testSame(t, "authority after promotion", promoted.Authority, self)
		testSame(t, "epoch after promotion", promoted.Epoch, 2)
		testSame(t, "latest sequence after promotion", promoted.Latest, 2)
		owner, ok := testOwner(t, s, "copy")
		testTrue(t, "promoted room has owner", ok)
		testSame(t, "promoted room owner", owner, "carol")
		testSame(t, "router claims after promotion",
			testValue[int](t, s, `SELECT COUNT(*) FROM router_claims WHERE room_id = 'copy'`), 0)
		held, err = s.ClaimRouter(ctx, "copy", "user:one", "router-b", time.Now().Add(time.Hour))
		testOK(t, "claiming router after promotion", err)
		testTrue(t, "new owner acquires router claim after promotion", held)
		testSame(t, "prior epoch work disposition after promotion", testValue[string](t, s, `SELECT disposition FROM work WHERE room_id = `+
			`'copy' AND authority = 'install:home' AND epoch = 1`), "historical")
		testSame(t, "current epoch work disposition after promotion", testValue[string](t, s, `SELECT disposition FROM work WHERE room_id = 'copy' `+
			`AND authority = ? AND epoch = 2`, self), "current")
		_, err = s.Replica(ctx, "copy", true)
		testRefused(t, "reading replica row after promotion", err, ErrNoRoom)
	})
	t.Run("existing owner is preserved and empty owner leaves room unowned", func(t *testing.T) {
		testShared(t, s, "kept")
		testExec(t, s, `INSERT INTO owners (room_id, owner) VALUES ('kept', 'dave')`)
		_, err := s.Promote(ctx, "kept", "", "carol")
		testOK(t, "promoting replica with existing owner", err)
		owner, _ := testOwner(t, s, "kept")
		testSame(t, "existing owner preserved on promote", owner, "dave")
		testShared(t, s, "plain")
		_, err = s.Promote(ctx, "plain", "", "")
		testOK(t, "promoting replica with empty owner", err)
		_, ok := testOwner(t, s, "plain")
		testTrue(t, "promote with empty owner leaves room unowned", !ok)
	})
	t.Run("oversized owner fails before modifying replica", func(t *testing.T) {
		testShared(t, s, "long")
		_, err := s.Promote(ctx, "long", "", strings.Repeat("o", maxOwner+1))
		testRefused(t, "promoting with oversized owner", err, ErrInvalid)
		_, err = s.Replica(ctx, "long", false)
		testOK(t, "verifying replica unchanged after rejected promote", err)
	})
	t.Run("collision with live, disbanded, or retired room ID is rejected", func(t *testing.T) {
		for _, id := range []string{"live-here", "gone-here", "retired-here"} {
			testShared(t, s, id)
		}
		// Seed colliding local rows directly because Create forbids replica ID collisions.
		testExec(t, s, `INSERT INTO rooms (id, name, members, authority, created_at, updated_at) VALUES ('live-here', 'Room live-here', `+
			`'[]', ?, ?, ?)`, self, testPast(), testPast())
		testExec(t, s, `INSERT INTO rooms (id, name, members, authority, created_at, updated_at, disbanded_at) VALUES ('gone-here', `+
			`'Room gone-here', '[]', ?, ?, ?, ?)`, self, testPast(), testPast(), testPast())
		testExec(t, s, `INSERT INTO retired (room_id, retired_at) VALUES ('retired-here', ?)`, testPast())
		for _, id := range []string{"live-here", "gone-here", "retired-here"} {
			_, err := s.Promote(ctx, id, "", "carol")
			testRefused(t, "promoting colliding replica "+id, err, ErrRoomTaken)
			_, err = s.Replica(ctx, id, false)
			testOK(t, "verifying replica "+id+" unchanged", err)
			_, ok := testOwner(t, s, id)
			testTrue(t, "colliding room "+id+" remains unowned", !ok)
		}
	})
}
