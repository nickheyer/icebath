package room

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// The address of the member profile that the revokes of the tests go to
const testOwedURL = "https://peer.example/p/work"

// testGrantAt returns a grant in the form seats sign, whose unsigned claims stop starting replies at expires and stop serving at the
// horizon, made unique by the nonce
func testGrantAt(expires, horizon time.Time, nonce string) string {
	claims := fmt.Sprintf(`{"expires":%d,"horizon":%d,"nonce":%q}`, expires.UnixMilli(), horizon.UnixMilli(), nonce)
	return base64.RawURLEncoding.EncodeToString([]byte(claims)) + "." + base64.RawURLEncoding.EncodeToString([]byte("sign"))
}

// testFarRoom makes the room with the id that seats the local member ann and the members rex and sam of another icebath
func testFarRoom(t *testing.T, s *Store, id string) Room {
	t.Helper()
	members := []Member{{ID: "ann", Profile: "default", Handle: "ann"},
		{ID: "rex", Handle: "rex", Peer: &Peer{Installation: "install:peer", Profile: "work", URL: testOwedURL}},
		{ID: "sam", Handle: "sam", Peer: &Peer{Installation: "install:peer", Profile: "home", URL: "https://peer.example/p/home"}}}
	made, fresh, err := s.Create(t.Context(), Spec{ID: id, Name: "Far " + id, Members: members})
	testOK(t, "making the room "+id, err)
	testTrue(t, "the room "+id+" is new", fresh)
	return made
}

// testOwed returns the grants of the revokes, in their order
func testOwed(revokes []Owed) []string {
	out := make([]string, len(revokes))
	for i, owed := range revokes {
		out[i] = owed.Grant
	}
	return out
}

// testPeerWriter takes the rooms writer on a connection of its own, the way another icebath holds it while it writes, and gives back what
// lets it go, which the end of the test runs too. A store call that needs the writer meanwhile waits for it the whole lock wait and then
// refuses ErrBusy
func testPeerWriter(t *testing.T, s *Store) func() {
	t.Helper()
	_, err := s.Authority(t.Context())
	testOK(t, "opening the rooms file", err)
	db, err := sql.Open("sqlite", "file:"+s.path()+"?_pragma=busy_timeout(0)")
	testOK(t, "opening another connection to the rooms file", err)
	t.Cleanup(func() { db.Close() })
	conn, err := db.Conn(t.Context())
	testOK(t, "taking the other connection", err)
	t.Cleanup(func() { conn.Close() })
	_, err = conn.ExecContext(t.Context(), "BEGIN IMMEDIATE")
	testOK(t, "taking the rooms writer on the other connection", err)
	var once sync.Once
	release := func() {
		once.Do(func() {
			_, err := conn.ExecContext(context.Background(), "ROLLBACK")
			testOK(t, "letting the rooms writer go on the other connection", err)
		})
	}
	t.Cleanup(release)
	return release
}

// testOwedKeys returns the revokes that the store keeps, as room, member and grant, sorted
func testOwedKeys(t *testing.T, s *Store) []string {
	t.Helper()
	var out []string
	for _, room := range []string{"room", "other", "far"} {
		for _, member := range []string{"m0", "m1", "m2", "m3", "rex", "sam"} {
			count := testValue[int](t, s, `SELECT COUNT(*) FROM owed WHERE room_id = ? AND member_id = ?`, room, member)
			if count > 0 {
				out = append(out, fmt.Sprintf("%s/%s:%d", room, member, count))
			}
		}
	}
	slices.Sort(out)
	return out
}

// The owed revokes are due the one due first first, are counted and made due again when a send fails, go once settled, and go when
// their grant expired. Each subtest that ports an upstream case carries the upstream test name from
// tests/contracts/gateway/test_hosted_room_peers_contract.py
func TestOwedRevokes(t *testing.T) {
	t.Run("test_an_owed_revoke_is_due_oldest_first_until_settled_or_expired", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		owes, err := s.OwesRevokes(ctx)
		testOK(t, "asking whether a revoke is owed in a new store", err)
		testTrue(t, "a new store owes no revoke", !owes)
		later := time.Now().Add(time.Hour)
		for _, owed := range []struct{ member, grant string }{{"m1", "g-late"}, {"m2", "g-early"}, {"m3", "g-expiring"}} {
			testOK(t, "owing "+owed.grant, s.OweRevoke(ctx, "room", owed.member, testOwedURL, owed.grant, later))
		}
		base := time.Now().Add(-time.Minute).UnixMilli()
		for grant, at := range map[string]int64{"g-late": 20, "g-early": 10, "g-expiring": 30} {
			testExec(t, s, `UPDATE owed SET next_at = ?, created_at = ? WHERE grant_token = ?`, base+at, base+at, grant)
		}
		// A revoke recorded before under its key stays as it is
		stored := testValue[int64](t, s, `SELECT expires_at FROM owed WHERE grant_token = 'g-late'`)
		testOK(t, "owing g-late again", s.OweRevoke(ctx, "room", "m1", "https://elsewhere.example/p/x", "g-late", later.Add(time.Hour)))
		testSame(t, "the expiry of g-late after it was owed again", testValue[int64](t, s, `SELECT expires_at FROM owed WHERE grant_token = `+
			`'g-late'`), stored)
		testSame(t, "the address of g-late after it was owed again", testValue[string](t, s, `SELECT url FROM owed WHERE grant_token = `+
			`'g-late'`), testOwedURL)
		owes, err = s.OwesRevokes(ctx)
		testOK(t, "asking whether a revoke is owed", err)
		testTrue(t, "the store owes revokes", owes)
		due, err := s.DueRevokes(ctx, 10)
		testOK(t, "reading the due revokes", err)
		testList(t, "the due revokes, the one due first first", testOwed(due), []string{"g-early", "g-late", "g-expiring"})
		first := due[0]
		testDeep(t, "the first due revoke", Owed{Room: first.Room, Member: first.Member, Digest: first.Digest, URL: first.URL,
			Grant: first.Grant, Attempts: first.Attempts, Held: first.Held}, Owed{Room: "room", Member: "m2", Digest: GrantDigest("g-early"),
			URL: testOwedURL, Grant: "g-early"})
		testSame(t, "when the first due revoke is due", first.Next.UnixMilli(), base+10)
		due, err = s.DueRevokes(ctx, 1)
		testOK(t, "reading one due revoke", err)
		testList(t, "one due revoke", testOwed(due), []string{"g-early"})
		retry := time.Now().Add(time.Hour)
		testOK(t, "counting a failed send of g-early", s.SettleRevoke(ctx, "room", "m2", GrantDigest("g-early"), retry))
		due, err = s.DueRevokes(ctx, 10)
		testOK(t, "reading the due revokes after a failed send", err)
		testList(t, "the due revokes while g-early waits for its retry", testOwed(due), []string{"g-late", "g-expiring"})
		testSame(t, "the sends of g-early that failed", testValue[int](t, s, `SELECT attempts FROM owed WHERE grant_token = 'g-early'`), 1)
		testSame(t, "when g-early is due again", testValue[int64](t, s, `SELECT next_at FROM owed WHERE grant_token = 'g-early'`),
			retry.UnixMilli())
		testExec(t, s, `UPDATE owed SET next_at = ? WHERE grant_token = 'g-early'`, base+25)
		due, err = s.DueRevokes(ctx, 10)
		testOK(t, "reading the due revokes once g-early is due again", err)
		testList(t, "the due revokes once g-early is due again", testOwed(due), []string{"g-late", "g-early", "g-expiring"})
		testSame(t, "the failed sends the due g-early carries", due[1].Attempts, 1)
		// test_an_expired_owed_revoke_is_dropped_by_the_due_read
		testExec(t, s, `UPDATE owed SET expires_at = ? WHERE grant_token = 'g-expiring'`, testPast())
		due, err = s.DueRevokes(ctx, 10)
		testOK(t, "reading the due revokes once g-expiring expired", err)
		testList(t, "the due revokes once g-expiring expired", testOwed(due), []string{"g-late", "g-early"})
		testSame(t, "the revokes kept once the expired one was read past", testValue[int](t, s, `SELECT COUNT(*) FROM owed`), 2)
		testOK(t, "settling g-late", s.SettleRevoke(ctx, "room", "m1", GrantDigest("g-late"), time.Time{}))
		testOK(t, "settling g-early", s.SettleRevoke(ctx, "room", "m2", GrantDigest("g-early"), time.Time{}))
		owes, err = s.OwesRevokes(ctx)
		testOK(t, "asking whether a revoke is owed once every one settled", err)
		testTrue(t, "the store owes no revoke once every one settled", !owes)
	})
	t.Run("test_an_owed_revoke_expiry_is_capped_at_the_longest_status_horizon", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		before := time.Now()
		testOK(t, "owing a revoke whose grant serves for ten horizons", s.OweRevoke(ctx, "room", "m1", testOwedURL, "g",
			before.Add(10*owedHorizon)))
		after := time.Now()
		expires := testValue[int64](t, s, `SELECT expires_at FROM owed`)
		testTrue(t, "the revoke is owed for the horizon at most", expires >= before.Add(owedHorizon).UnixMilli() &&
			expires <= after.Add(owedHorizon).UnixMilli())
		bound, err := s.Obligations(ctx, "room")
		testOK(t, "asking whether the room reaches a member elsewhere", err)
		testTrue(t, "a room with an owed revoke still reaches its member", bound)
		testExec(t, s, `UPDATE owed SET expires_at = ?`, testPast())
		bound, err = s.Obligations(ctx, "room")
		testOK(t, "asking again once the grant expired", err)
		testTrue(t, "a room whose owed revoke expired reaches no member", !bound)
	})
	t.Run("test_owed_revokes_are_bounded_per_member_and_in_total", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		later := time.Now().Add(time.Hour)
		for i := range owedPerMember {
			testOK(t, fmt.Sprintf("owing the revoke %d to m0", i), s.OweRevoke(ctx, "room", "m0", testOwedURL, fmt.Sprintf("g%d", i), later))
		}
		err := s.OweRevoke(ctx, "room", "m0", testOwedURL, "one-more", later)
		testRefused(t, "owing one more revoke to m0", err, ErrOwedFull)
		testRefused(t, "owing one more revoke to m0, as full storage", err, ErrFull)
		testWords(t, "the refusal for m0", err, "Too many grant revokes are owed to the member m0 of the room room. Try again once they "+
			"are sent.")
		testOK(t, "owing a revoke recorded before, which needs no room", s.OweRevoke(ctx, "room", "m0", testOwedURL, "g0", later))
		testExec(t, s, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?) INSERT INTO owed (room_id, member_id, `+
			`digest, url, grant_token, expires_at, next_at, created_at) SELECT 'room', 'f' || i, 'd' || i, ?, 'g' || i, ?, 0, 0 FROM n`,
			owedTotal-owedPerMember, testOwedURL, later.UnixMilli())
		err = s.OweRevoke(ctx, "room", "fresh", testOwedURL, "g", later)
		testRefused(t, "owing a revoke once the table is full", err, ErrOwedFull)
		testWords(t, "the refusal once the table is full", err, "Too many grant revokes are owed to the icebaths of room members. Try "+
			"again once they are sent.")
		// The revokes of grants that expired make room first
		testExec(t, s, `UPDATE owed SET expires_at = ? WHERE member_id IN ('f1', 'f2', 'f3', 'f4')`, testPast())
		for i := range owedPerMember {
			testOK(t, fmt.Sprintf("owing the revoke %d to fresh", i), s.OweRevoke(ctx, "room", "fresh", testOwedURL, fmt.Sprintf("g%d", i),
				later))
		}
		testSame(t, "the revokes kept", testValue[int](t, s, `SELECT COUNT(*) FROM owed`), owedTotal)
		testRefused(t, "owing a revoke once the table is full again", s.OweRevoke(ctx, "room", "fresh-2", testOwedURL, "g", later),
			ErrOwedFull)
	})
	t.Run("a due read that finds no expired revoke takes no write lock", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testOK(t, "owing a revoke", s.OweRevoke(ctx, "room", "m1", testOwedURL, "g", time.Now().Add(time.Hour)))
		release := testPeerWriter(t, s)
		due, err := s.DueRevokes(ctx, 10)
		testOK(t, "reading the due revokes while another icebath holds the rooms writer", err)
		testList(t, "the due revokes read while the writer is held", testOwed(due), []string{"g"})
		release()
		// An expired revoke has the read delete it, in a write of its own
		testExec(t, s, `UPDATE owed SET expires_at = ?`, testPast())
		due, err = s.DueRevokes(ctx, 10)
		testOK(t, "reading the due revokes once the revoke expired", err)
		testList(t, "the due revokes once the revoke expired", testOwed(due), nil)
		testSame(t, "the revokes kept once the expired one was read past", testValue[int](t, s, `SELECT COUNT(*) FROM owed`), 0)
	})
	t.Run("a revoke needs a room id, a member id, an address and a grant", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		later := time.Now().Add(time.Hour)
		for _, owed := range []struct{ what, room, member, url, grant string }{
			{"a room id with a space", "bad id", "m1", testOwedURL, "g"},
			{"a member id with a space", "room", "bad id", testOwedURL, "g"},
			{"no address", "room", "m1", "", "g"},
			{"an address with a space", "room", "m1", "https://peer.example/p/a b", "g"},
			{"no grant", "room", "m1", testOwedURL, ""},
			{"a grant over the limit", "room", "m1", testOwedURL, strings.Repeat("g", maxGrant+1)},
		} {
			testRefused(t, "owing a revoke with "+owed.what, s.OweRevoke(ctx, owed.room, owed.member, owed.url, owed.grant, later), ErrInvalid)
			testRefused(t, "holding a revoke with "+owed.what, s.HoldRevoke(ctx, owed.room, owed.member, owed.url, owed.grant, later),
				ErrInvalid)
		}
		for _, limit := range []int{0, owedTotal + 1} {
			_, err := s.DueRevokes(ctx, limit)
			testRefused(t, fmt.Sprintf("reading %d due revokes", limit), err, ErrInvalid)
		}
	})
}

// A held revoke waits while its room lives and is owed at once once the room was disbanded, and Disband and RetireLinks release what the
// room holds. A room given up to another icebath owes a revoke at once, as it is never disbanded here. Each subtest that ports an
// upstream case carries the upstream test name from tests/contracts/gateway/test_hosted_room_peers_contract.py
func TestHeldRevokes(t *testing.T) {
	t.Run("test_a_grant_held_on_a_live_room_waits_and_on_a_disbanded_room_is_owed", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		later := time.Now().Add(time.Hour)
		testRefused(t, "holding a revoke for a room the store has no row for", s.HoldRevoke(ctx, "room", "m1", testOwedURL, "g", later),
			ErrNoRoom)
		made := testRoom(t, s, "room")
		testOK(t, "holding a revoke in the live room", s.HoldRevoke(ctx, "room", "m1", testOwedURL, "held", later))
		due, err := s.DueRevokes(ctx, 10)
		testOK(t, "reading the due revokes", err)
		testList(t, "the due revokes while the room lives", testOwed(due), nil)
		for i := 1; i < owedPerMember; i++ {
			testOK(t, fmt.Sprintf("holding the revoke %d", i), s.HoldRevoke(ctx, "room", "m1", testOwedURL, fmt.Sprintf("held-%d", i), later))
		}
		err = s.HoldRevoke(ctx, "room", "m1", testOwedURL, "full", later)
		testRefused(t, "holding one more revoke in the live room", err, ErrFull)
		testTrue(t, "a full hold in a live room is never an owed revoke refusal", !errors.Is(err, ErrOwedFull))
		testWords(t, "the refusal of a full hold", err, "The member m1 of the room room has too many replaced grants waiting to be "+
			"revoked when the room is disbanded, so the new grant was not kept. Disband the room, or try again once an older grant expires.")
		gone, err := s.RetireLinks(ctx, "room", false, nil)
		testOK(t, "forgetting the held revokes of the room", err)
		testSame(t, "the links the room dropped", gone, 0)
		_, err = s.Disband(ctx, made.Binding())
		testOK(t, "disbanding the room", err)
		testOK(t, "holding a revoke in the disbanded room", s.HoldRevoke(ctx, "room", "m1", testOwedURL, "after", later))
		due, err = s.DueRevokes(ctx, 10)
		testOK(t, "reading the due revokes after the room was disbanded", err)
		testList(t, "the revoke held in a disbanded room is owed at once", testOwed(due), []string{"after"})
		for i := 1; i < owedPerMember; i++ {
			testOK(t, fmt.Sprintf("holding the revoke %d after the disband", i), s.HoldRevoke(ctx, "room", "m1", testOwedURL,
				fmt.Sprintf("after-%d", i), later))
		}
		testRefused(t, "holding one more revoke in the disbanded room", s.HoldRevoke(ctx, "room", "m1", testOwedURL, "full", later),
			ErrOwedFull)
		// A room whose log was removed refuses as an expired room
		testExec(t, s, `UPDATE rooms SET disbanded_at = 1 WHERE id = 'room'`)
		_, err = s.Prune(ctx)
		testOK(t, "removing the room past its time", err)
		testRefused(t, "holding a revoke for a room whose log was removed", s.HoldRevoke(ctx, "room", "m1", testOwedURL, "g", later),
			ErrExpired)
		testSame(t, "the revokes that outlive the removed room", testValue[int](t, s, `SELECT COUNT(*) FROM owed WHERE room_id = 'room'`),
			owedPerMember)
	})
	t.Run("test_held_grants_past_their_expiry_are_dropped_by_the_held_read", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testRoom(t, s, "room")
		later := time.Now().Add(time.Hour)
		testOK(t, "holding g1", s.HoldRevoke(ctx, "room", "m1", "https://one.example/p/a", "g1", later))
		testOK(t, "holding g2", s.HoldRevoke(ctx, "room", "m2", "https://two.example/p/b", "g2", later))
		testExec(t, s, `UPDATE owed SET expires_at = ? WHERE grant_token = 'g1'`, testPast())
		held, err := s.HeldRevokes(ctx, "room")
		testOK(t, "reading the held revokes", err)
		testList(t, "the held revokes once g1 expired", testOwed(held), []string{"g2"})
		testSame(t, "the address of the held g2", held[0].URL, "https://two.example/p/b")
		testTrue(t, "g2 is held", held[0].Held)
		testSame(t, "the expired held revokes left", testValue[int](t, s, `SELECT COUNT(*) FROM owed WHERE grant_token = 'g1'`), 0)
		bound, err := s.Obligations(ctx, "room")
		testOK(t, "asking whether the room reaches a member elsewhere", err)
		testTrue(t, "a room with a held revoke still reaches its member", bound)
		testExec(t, s, `UPDATE owed SET expires_at = ? WHERE grant_token = 'g2'`, testPast())
		held, err = s.HeldRevokes(ctx, "room")
		testOK(t, "reading the held revokes once g2 expired", err)
		testList(t, "the held revokes once every grant expired", testOwed(held), nil)
		owes, err := s.OwesRevokes(ctx)
		testOK(t, "asking whether a revoke is owed", err)
		testTrue(t, "no revoke is owed once the held ones expired", !owes)
	})
	t.Run("a revoke held for a room given up to another icebath is owed at once", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		later := time.Now().Add(time.Hour)
		testRoom(t, s, "room")
		_, err := s.Demote(ctx, "room", "install:elsewhere", 2)
		testOK(t, "giving the room up to another icebath", err)
		testOK(t, "holding a revoke in the room given up", s.HoldRevoke(ctx, "room", "m1", testOwedURL, "given", later))
		due, err := s.DueRevokes(ctx, 10)
		testOK(t, "reading the due revokes", err)
		testList(t, "the revoke held in a room given up is owed at once", testOwed(due), []string{"given"})
		held, err := s.HeldRevokes(ctx, "room")
		testOK(t, "reading the held revokes", err)
		testList(t, "the revokes held for a room given up", testOwed(held), nil)
	})
	t.Run("test_retiring_a_room_owes_its_routes_or_forgets_its_revoked_held_grants", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testFarRoom(t, s, "room")
		testFarRoom(t, s, "other")
		soon := time.Now().Add(time.Hour)
		for _, kept := range []struct{ room, member, nonce string }{{"room", "rex", "1"}, {"room", "sam", "2"}, {"other", "rex", "o"}} {
			testOK(t, "keeping the link of "+kept.member+" in "+kept.room, s.SaveLink(ctx, Link{Room: kept.room, Member: kept.member,
				URL: testOwedURL, Grant: testGrantAt(soon, soon, kept.nonce), Catalog: "{}"}))
		}
		for _, grant := range []string{"held-a", "held-b"} {
			testOK(t, "holding "+grant, s.HoldRevoke(ctx, "room", "m3", "u://held", grant, soon))
		}
		bound, err := s.Obligations(ctx, "room")
		testOK(t, "asking whether the room reaches a member elsewhere", err)
		testTrue(t, "the room with links reaches its members", bound)
		gone, err := s.RetireLinks(ctx, "room", false, []string{GrantDigest("held-a")})
		testOK(t, "retiring the links of the room once held-a was revoked", err)
		testSame(t, "the links the room dropped", gone, 2)
		held, err := s.HeldRevokes(ctx, "room")
		testOK(t, "reading the held revokes", err)
		testList(t, "the held revokes left", testOwed(held), []string{"held-b"})
		due, err := s.DueRevokes(ctx, 10)
		testOK(t, "reading the due revokes", err)
		testList(t, "the due revokes after a retire that owes nothing", testOwed(due), nil)
		gone, err = s.RetireLinks(ctx, "room", false, nil)
		testOK(t, "retiring the links of the room again", err)
		testSame(t, "the links dropped the second time", gone, 0)
		bound, err = s.Obligations(ctx, "room")
		testOK(t, "asking again whether the room reaches a member elsewhere", err)
		testTrue(t, "the retired room reaches no member", !bound)
		testOK(t, "holding held-o in the other room", s.HoldRevoke(ctx, "other", "m3", "u://held", "held-o", soon))
		gone, err = s.RetireLinks(ctx, "other", true, nil)
		testOK(t, "retiring the links of the other room with their grants owed", err)
		testSame(t, "the links the other room dropped", gone, 1)
		links, err := s.Links(ctx, "other")
		testOK(t, "reading the links of the other room", err)
		testSame(t, "the links the other room keeps", len(links), 0)
		due, err = s.DueRevokes(ctx, 10)
		testOK(t, "reading the due revokes after a retire that owes the links", err)
		grants := testOwed(due)
		slices.Sort(grants)
		want := []string{testGrantAt(soon, soon, "o"), "held-o"}
		slices.Sort(want)
		testList(t, "the due revokes of the link and the held grant", grants, want)
		held, err = s.HeldRevokes(ctx, "other")
		testOK(t, "reading the held revokes of the other room", err)
		testList(t, "the held revokes of the other room", testOwed(held), nil)
		testList(t, "the revokes kept by room and member", testOwedKeys(t, s), []string{"other/m3:1", "other/rex:1"})
	})
	t.Run("a retire that owes past a bound drops no link", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testFarRoom(t, s, "far")
		soon := time.Now().Add(time.Hour)
		testOK(t, "keeping the link of rex", s.SaveLink(ctx, Link{Room: "far", Member: "rex", URL: testOwedURL,
			Grant: testGrantAt(soon, soon, "r"), Catalog: "{}"}))
		for i := range owedPerMember {
			testOK(t, fmt.Sprintf("owing the revoke %d to rex", i), s.OweRevoke(ctx, "far", "rex", testOwedURL, fmt.Sprintf("g%d", i), soon))
		}
		_, err := s.RetireLinks(ctx, "far", true, nil)
		testRefused(t, "retiring the links while rex is owed all it may be", err, ErrOwedFull)
		links, err := s.Links(ctx, "far")
		testOK(t, "reading the links after the refused retire", err)
		testSame(t, "the links kept after the refused retire", len(links), 1)
	})
	t.Run("a disband owes the grant of a link saved after the links were retired", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testFarRoom(t, s, "far")
		soon := time.Now().Add(time.Hour)
		first := testGrantAt(soon, soon, "r")
		testOK(t, "keeping the link of rex", s.SaveLink(ctx, Link{Room: "far", Member: "rex", URL: testOwedURL, Grant: first,
			Catalog: "{}"}))
		gone, err := s.RetireLinks(ctx, "far", true, nil)
		testOK(t, "retiring the links of the room with their grants owed", err)
		testSame(t, "the links the retire dropped", gone, 1)
		// A worker seats sam again while the room is being disbanded, after its links were retired and before the disband write
		late := testGrantAt(soon, soon.Add(time.Hour), "s")
		testOK(t, "keeping the link of sam saved after the retire", s.SaveLink(ctx, Link{Room: "far", Member: "sam",
			URL: "https://peer.example/p/home", Grant: late, Catalog: "{}"}))
		left, err := s.Disband(ctx, made.Binding())
		testOK(t, "disbanding the room", err)
		testTrue(t, "the disband is new", !left.Replayed)
		links, err := s.Links(ctx, "far")
		testOK(t, "reading the links of the disbanded room", err)
		testSame(t, "the links the disbanded room keeps", len(links), 0)
		due, err := s.DueRevokes(ctx, 10)
		testOK(t, "reading the due revokes after the disband", err)
		grants := testOwed(due)
		slices.Sort(grants)
		want := []string{first, late}
		slices.Sort(want)
		testList(t, "the due revokes of the retired link and of the link saved after", grants, want)
		testList(t, "the revokes kept by room and member", testOwedKeys(t, s), []string{"far/rex:1", "far/sam:1"})
		testSame(t, "how long the revoke of the late link is owed", testValue[int64](t, s, `SELECT expires_at FROM owed WHERE `+
			`member_id = 'sam'`), soon.Add(time.Hour).UnixMilli())
		// The prune of the disbanded room keeps the revokes the room owes
		testExec(t, s, `UPDATE rooms SET disbanded_at = 1 WHERE id = 'far'`)
		pruned, err := s.Prune(ctx)
		testOK(t, "removing the room past its time", err)
		testSame(t, "the rooms removed", pruned, 1)
		testList(t, "the revokes kept once the room was removed", testOwedKeys(t, s), []string{"far/rex:1", "far/sam:1"})
	})
	t.Run("a disband that can't owe the grant of a kept link changes nothing", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testFarRoom(t, s, "far")
		soon := time.Now().Add(time.Hour)
		testOK(t, "keeping the link of rex", s.SaveLink(ctx, Link{Room: "far", Member: "rex", URL: testOwedURL,
			Grant: testGrantAt(soon, soon, "r"), Catalog: "{}"}))
		for i := range owedPerMember {
			testOK(t, fmt.Sprintf("owing the revoke %d to rex", i), s.OweRevoke(ctx, "far", "rex", testOwedURL, fmt.Sprintf("g%d", i), soon))
		}
		testOK(t, "recording a member home", s.RecordHome(ctx, "far", "ann", "/homes/a"))
		_, err := s.Disband(ctx, made.Binding())
		testRefused(t, "disbanding while rex is owed all it may be", err, ErrOwedFull)
		found, err := s.Room(ctx, "far", false)
		testOK(t, "reading the room after the refused disband", err)
		testTrue(t, "the room lives after the refused disband", found.Live())
		testSame(t, "the newest log seq after the refused disband", found.Latest, made.Latest)
		testSame(t, "the retired ids after the refused disband", testValue[int](t, s, `SELECT COUNT(*) FROM retired`), 0)
		testList(t, "the homes after the refused disband", testHomes(t, s, "far", "ann"), []string{"/homes/a"})
		links, err := s.Links(ctx, "far")
		testOK(t, "reading the links after the refused disband", err)
		testSame(t, "the links kept after the refused disband", len(links), 1)
		testList(t, "the revokes kept after the refused disband", testOwedKeys(t, s), []string{"far/rex:4"})
		// Once one revoke landed there is room for the grant of the link, and the disband goes through
		testOK(t, "settling the revoke g0", s.SettleRevoke(ctx, "far", "rex", GrantDigest("g0"), time.Time{}))
		_, err = s.Disband(ctx, made.Binding())
		testOK(t, "disbanding once a revoke landed", err)
		links, err = s.Links(ctx, "far")
		testOK(t, "reading the links of the disbanded room", err)
		testSame(t, "the links the disbanded room keeps", len(links), 0)
		testList(t, "the revokes kept after the disband", testOwedKeys(t, s), []string{"far/rex:4"})
		testSame(t, "the revoke of the link's grant is owed", testValue[int](t, s, `SELECT COUNT(*) FROM owed WHERE digest = ?`,
			GrantDigest(testGrantAt(soon, soon, "r"))), 1)
	})
}
