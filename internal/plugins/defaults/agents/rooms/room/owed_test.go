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

// Peer endpoint URL used across grant revocation tests.
const testOwedURL = "https://peer.example/p/work"

// testGrantAt returns a synthetic signed grant token carrying expires and horizon timestamps.
func testGrantAt(expires, horizon time.Time, nonce string) string {
	claims := fmt.Sprintf(`{"expires":%d,"horizon":%d,"nonce":%q}`, expires.UnixMilli(), horizon.UnixMilli(), nonce)
	return base64.RawURLEncoding.EncodeToString([]byte(claims)) + "." + base64.RawURLEncoding.EncodeToString([]byte("sign"))
}

// testFarRoom creates a room with local member ann and remote members rex and sam.
func testFarRoom(t *testing.T, s *Store, id string) Room {
	t.Helper()
	members := []Member{{ID: "ann", Profile: "default", Handle: "ann"},
		{ID: "rex", Handle: "rex", Peer: &Peer{Installation: "install:peer", Profile: "work", URL: testOwedURL}},
		{ID: "sam", Handle: "sam", Peer: &Peer{Installation: "install:peer", Profile: "home", URL: "https://peer.example/p/home"}}}
	made, fresh, err := s.Create(t.Context(), Spec{ID: id, Name: "Far " + id, Members: members})
	testOK(t, "creating room "+id, err)
	testTrue(t, "room "+id+" should be newly created", fresh)
	return made
}

// testOwed extracts Grant tokens from a slice of Owed entries.
func testOwed(revokes []Owed) []string {
	out := make([]string, len(revokes))
	for i, owed := range revokes {
		out[i] = owed.Grant
	}
	return out
}

// testPeerWriter acquires an immediate SQLite write lock on a separate connection and returns its release callback.
func testPeerWriter(t *testing.T, s *Store) func() {
	t.Helper()
	_, err := s.Authority(t.Context())
	testOK(t, "opening database", err)
	db, err := sql.Open("sqlite", "file:"+s.path()+"?_pragma=busy_timeout(0)")
	testOK(t, "opening second database connection", err)
	t.Cleanup(func() { db.Close() })
	conn, err := db.Conn(t.Context())
	testOK(t, "acquiring second connection", err)
	t.Cleanup(func() { conn.Close() })
	_, err = conn.ExecContext(t.Context(), "BEGIN IMMEDIATE")
	testOK(t, "acquiring immediate write lock", err)
	var once sync.Once
	release := func() {
		once.Do(func() {
			_, err := conn.ExecContext(context.Background(), "ROLLBACK")
			testOK(t, "releasing immediate write lock", err)
		})
	}
	t.Cleanup(release)
	return release
}

// testOwedKeys returns sorted "room/member:count" summaries from the owed table.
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

// TestOwedRevokes verifies revocation ordering, retries, settlements, horizon caps, and table bounds.
// Subtests preserve upstream Python contract test names.
func TestOwedRevokes(t *testing.T) {
	t.Run("test_an_owed_revoke_is_due_oldest_first_until_settled_or_expired", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		owes, err := s.OwesRevokes(ctx)
		testOK(t, "checking empty store revocations", err)
		testTrue(t, "new store owes no revocations", !owes)
		later := time.Now().Add(time.Hour)
		for _, owed := range []struct{ member, grant string }{{"m1", "g-late"}, {"m2", "g-early"}, {"m3", "g-expiring"}} {
			testOK(t, "queuing revocation "+owed.grant, s.OweRevoke(ctx, "room", owed.member, testOwedURL, owed.grant, later))
		}
		base := time.Now().Add(-time.Minute).UnixMilli()
		for grant, at := range map[string]int64{"g-late": 20, "g-early": 10, "g-expiring": 30} {
			testExec(t, s, `UPDATE owed SET next_at = ?, created_at = ? WHERE grant_token = ?`, base+at, base+at, grant)
		}
		// Duplicate revocation insert keeps existing fields intact.
		stored := testValue[int64](t, s, `SELECT expires_at FROM owed WHERE grant_token = 'g-late'`)
		testOK(t, "re-queuing g-late", s.OweRevoke(ctx, "room", "m1", "https://elsewhere.example/p/x", "g-late", later.Add(time.Hour)))
		testSame(t, "preserved expires_at on duplicate queue", testValue[int64](t, s, `SELECT expires_at FROM owed WHERE grant_token = `+
			`'g-late'`), stored)
		testSame(t, "preserved URL on duplicate queue", testValue[string](t, s, `SELECT url FROM owed WHERE grant_token = `+
			`'g-late'`), testOwedURL)
		owes, err = s.OwesRevokes(ctx)
		testOK(t, "checking store revocations", err)
		testTrue(t, "store owes revocations", owes)
		due, err := s.DueRevokes(ctx, 10)
		testOK(t, "reading due revocations", err)
		testList(t, "due revocations ordered oldest next_at first", testOwed(due), []string{"g-early", "g-late", "g-expiring"})
		first := due[0]
		testDeep(t, "first due revocation fields", Owed{Room: first.Room, Member: first.Member, Digest: first.Digest, URL: first.URL,
			Grant: first.Grant, Attempts: first.Attempts, Held: first.Held}, Owed{Room: "room", Member: "m2", Digest: GrantDigest("g-early"),
			URL: testOwedURL, Grant: "g-early"})
		testSame(t, "first due revocation timestamp", first.Next.UnixMilli(), base+10)
		due, err = s.DueRevokes(ctx, 1)
		testOK(t, "reading single due revocation", err)
		testList(t, "limited due revocation", testOwed(due), []string{"g-early"})
		retry := time.Now().Add(time.Hour)
		testOK(t, "scheduling retry for g-early", s.SettleRevoke(ctx, "room", "m2", GrantDigest("g-early"), retry))
		due, err = s.DueRevokes(ctx, 10)
		testOK(t, "reading due revocations after retry scheduled", err)
		testList(t, "remaining due revocations", testOwed(due), []string{"g-late", "g-expiring"})
		testSame(t, "incremented retry count for g-early", testValue[int](t, s, `SELECT attempts FROM owed WHERE grant_token = 'g-early'`), 1)
		testSame(t, "updated next_at for g-early", testValue[int64](t, s, `SELECT next_at FROM owed WHERE grant_token = 'g-early'`),
			retry.UnixMilli())
		testExec(t, s, `UPDATE owed SET next_at = ? WHERE grant_token = 'g-early'`, base+25)
		due, err = s.DueRevokes(ctx, 10)
		testOK(t, "reading due revocations when g-early becomes due again", err)
		testList(t, "due revocations with g-early", testOwed(due), []string{"g-late", "g-early", "g-expiring"})
		testSame(t, "carried attempts count on g-early", due[1].Attempts, 1)
		// Expired entries are pruned on read.
		testExec(t, s, `UPDATE owed SET expires_at = ? WHERE grant_token = 'g-expiring'`, testPast())
		due, err = s.DueRevokes(ctx, 10)
		testOK(t, "reading due revocations after expiry", err)
		testList(t, "non-expired due revocations", testOwed(due), []string{"g-late", "g-early"})
		testSame(t, "remaining revocation count after expiry prune", testValue[int](t, s, `SELECT COUNT(*) FROM owed`), 2)
		testOK(t, "settling g-late", s.SettleRevoke(ctx, "room", "m1", GrantDigest("g-late"), time.Time{}))
		testOK(t, "settling g-early", s.SettleRevoke(ctx, "room", "m2", GrantDigest("g-early"), time.Time{}))
		owes, err = s.OwesRevokes(ctx)
		testOK(t, "checking revocations after settling all", err)
		testTrue(t, "store owes no revocations after settling all", !owes)
	})
	t.Run("test_an_owed_revoke_expiry_is_capped_at_the_longest_status_horizon", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		before := time.Now()
		testOK(t, "queuing long-horizon revocation", s.OweRevoke(ctx, "room", "m1", testOwedURL, "g",
			before.Add(10*owedHorizon)))
		after := time.Now()
		expires := testValue[int64](t, s, `SELECT expires_at FROM owed`)
		testTrue(t, "revocation expiry capped at owedHorizon", expires >= before.Add(owedHorizon).UnixMilli() &&
			expires <= after.Add(owedHorizon).UnixMilli())
		bound, err := s.Obligations(ctx, "room")
		testOK(t, "checking room obligations", err)
		testTrue(t, "room with active owed revocation has obligations", bound)
		testExec(t, s, `UPDATE owed SET expires_at = ?`, testPast())
		bound, err = s.Obligations(ctx, "room")
		testOK(t, "checking obligations after revocation expiry", err)
		testTrue(t, "room with expired revocations has no obligations", !bound)
	})
	t.Run("test_owed_revokes_are_bounded_per_member_and_in_total", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		later := time.Now().Add(time.Hour)
		for i := range owedPerMember {
			testOK(t, fmt.Sprintf("queuing revocation %d for m0", i), s.OweRevoke(ctx, "room", "m0", testOwedURL, fmt.Sprintf("g%d", i), later))
		}
		err := s.OweRevoke(ctx, "room", "m0", testOwedURL, "one-more", later)
		testRefused(t, "exceeding per-member revocation limit", err, ErrOwedFull)
		testRefused(t, "per-member limit classifies as ErrFull", err, ErrFull)
		testWords(t, "per-member limit refusal", err, "Member m0 in room room has reached the limit of pending grant revocations. Try again after pending revocations complete.")
		testOK(t, "re-queuing existing revocation at per-member cap", s.OweRevoke(ctx, "room", "m0", testOwedURL, "g0", later))
		testExec(t, s, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?) INSERT INTO owed (room_id, member_id, `+
			`digest, url, grant_token, expires_at, next_at, created_at) SELECT 'room', 'f' || i, 'd' || i, ?, 'g' || i, ?, 0, 0 FROM n`,
			owedTotal-owedPerMember, testOwedURL, later.UnixMilli())
		err = s.OweRevoke(ctx, "room", "fresh", testOwedURL, "g", later)
		testRefused(t, "exceeding global revocation limit", err, ErrOwedFull)
		testWords(t, "global limit refusal", err, "Pending grant revocations have reached the system limit. Try again after pending revocations complete.")
		// Expired entries are purged to free space under global cap.
		testExec(t, s, `UPDATE owed SET expires_at = ? WHERE member_id IN ('f1', 'f2', 'f3', 'f4')`, testPast())
		for i := range owedPerMember {
			testOK(t, fmt.Sprintf("queuing revocation %d for fresh", i), s.OweRevoke(ctx, "room", "fresh", testOwedURL, fmt.Sprintf("g%d", i),
				later))
		}
		testSame(t, "total revocation count after purge", testValue[int](t, s, `SELECT COUNT(*) FROM owed`), owedTotal)
		testRefused(t, "exceeding global limit again", s.OweRevoke(ctx, "room", "fresh-2", testOwedURL, "g", later),
			ErrOwedFull)
	})
	t.Run("due read with no expired rows avoids write lock", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testOK(t, "queuing revocation", s.OweRevoke(ctx, "room", "m1", testOwedURL, "g", time.Now().Add(time.Hour)))
		release := testPeerWriter(t, s)
		due, err := s.DueRevokes(ctx, 10)
		testOK(t, "reading due revocations under write lock", err)
		testList(t, "due revocations read under write lock", testOwed(due), []string{"g"})
		release()
		// Expired rows trigger a follow-up cleanup write.
		testExec(t, s, `UPDATE owed SET expires_at = ?`, testPast())
		due, err = s.DueRevokes(ctx, 10)
		testOK(t, "reading due revocations after expiry", err)
		testList(t, "due revocations empty after expiry prune", testOwed(due), nil)
		testSame(t, "owed rows remaining after prune", testValue[int](t, s, `SELECT COUNT(*) FROM owed`), 0)
	})
	t.Run("revocations validate room, member, URL, grant, and limit", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		later := time.Now().Add(time.Hour)
		for _, owed := range []struct{ what, room, member, url, grant string }{
			{"room ID with space", "bad id", "m1", testOwedURL, "g"},
			{"member ID with space", "room", "bad id", testOwedURL, "g"},
			{"empty URL", "room", "m1", "", "g"},
			{"URL with space", "room", "m1", "https://peer.example/p/a b", "g"},
			{"empty grant", "room", "m1", testOwedURL, ""},
			{"oversized grant", "room", "m1", testOwedURL, strings.Repeat("g", maxGrant+1)},
		} {
			testRefused(t, "OweRevoke with "+owed.what, s.OweRevoke(ctx, owed.room, owed.member, owed.url, owed.grant, later), ErrInvalid)
			testRefused(t, "HoldRevoke with "+owed.what, s.HoldRevoke(ctx, owed.room, owed.member, owed.url, owed.grant, later),
				ErrInvalid)
		}
		for _, limit := range []int{0, owedTotal + 1} {
			_, err := s.DueRevokes(ctx, limit)
			testRefused(t, fmt.Sprintf("DueRevokes limit %d", limit), err, ErrInvalid)
		}
	})
}

// TestHeldRevokes verifies held revocation lifecycle across live, disbanded, demoted, and retired rooms.
// Subtests preserve upstream Python contract test names.
func TestHeldRevokes(t *testing.T) {
	t.Run("test_a_grant_held_on_a_live_room_waits_and_on_a_disbanded_room_is_owed", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		later := time.Now().Add(time.Hour)
		testRefused(t, "HoldRevoke on missing room", s.HoldRevoke(ctx, "room", "m1", testOwedURL, "g", later),
			ErrNoRoom)
		made := testRoom(t, s, "room")
		testOK(t, "holding revocation on live room", s.HoldRevoke(ctx, "room", "m1", testOwedURL, "held", later))
		due, err := s.DueRevokes(ctx, 10)
		testOK(t, "reading due revocations while held", err)
		testList(t, "no due revocations while held", testOwed(due), nil)
		for i := 1; i < owedPerMember; i++ {
			testOK(t, fmt.Sprintf("holding revocation %d", i), s.HoldRevoke(ctx, "room", "m1", testOwedURL, fmt.Sprintf("held-%d", i), later))
		}
		err = s.HoldRevoke(ctx, "room", "m1", testOwedURL, "full", later)
		testRefused(t, "holding beyond per-member cap in live room", err, ErrFull)
		testTrue(t, "full hold returns ErrFull rather than ErrOwedFull", !errors.Is(err, ErrOwedFull))
		testWords(t, "full hold refusal", err, "Member m1 in room room has reached the limit of pending replaced grant revocations. Disband the room or wait for an older grant to expire.")
		gone, err := s.RetireLinks(ctx, "room", false, nil)
		testOK(t, "clearing held revocations for room", err)
		testSame(t, "dropped link count", gone, 0)
		_, err = s.Disband(ctx, made.Binding())
		testOK(t, "disbanding room", err)
		testOK(t, "HoldRevoke on disbanded room", s.HoldRevoke(ctx, "room", "m1", testOwedURL, "after", later))
		due, err = s.DueRevokes(ctx, 10)
		testOK(t, "reading due revocations after disband", err)
		testList(t, "revocation queued immediately after disband", testOwed(due), []string{"after"})
		for i := 1; i < owedPerMember; i++ {
			testOK(t, fmt.Sprintf("holding revocation %d after disband", i), s.HoldRevoke(ctx, "room", "m1", testOwedURL,
				fmt.Sprintf("after-%d", i), later))
		}
		testRefused(t, "exceeding cap on disbanded room", s.HoldRevoke(ctx, "room", "m1", testOwedURL, "full", later),
			ErrOwedFull)
		// Pruned room with deleted log returns ErrExpired.
		testExec(t, s, `UPDATE rooms SET disbanded_at = 1 WHERE id = 'room'`)
		_, err = s.Prune(ctx)
		testOK(t, "pruning disbanded room", err)
		testRefused(t, "HoldRevoke on expired room", s.HoldRevoke(ctx, "room", "m1", testOwedURL, "g", later),
			ErrExpired)
		testSame(t, "revocations preserved after room prune", testValue[int](t, s, `SELECT COUNT(*) FROM owed WHERE room_id = 'room'`),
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
		testOK(t, "reading held revocations", err)
		testList(t, "held revocations after g1 expiry", testOwed(held), []string{"g2"})
		testSame(t, "held revocation URL", held[0].URL, "https://two.example/p/b")
		testTrue(t, "g2 remains held", held[0].Held)
		testSame(t, "expired held revocation pruned", testValue[int](t, s, `SELECT COUNT(*) FROM owed WHERE grant_token = 'g1'`), 0)
		bound, err := s.Obligations(ctx, "room")
		testOK(t, "checking room obligations with held grant", err)
		testTrue(t, "room with held revocation has obligations", bound)
		testExec(t, s, `UPDATE owed SET expires_at = ? WHERE grant_token = 'g2'`, testPast())
		held, err = s.HeldRevokes(ctx, "room")
		testOK(t, "reading held revocations after all expired", err)
		testList(t, "held revocations empty", testOwed(held), nil)
		owes, err := s.OwesRevokes(ctx)
		testOK(t, "checking remaining revocations", err)
		testTrue(t, "no revocations remain after all held expired", !owes)
	})
	t.Run("held revocation on demoted room becomes due immediately", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		later := time.Now().Add(time.Hour)
		testRoom(t, s, "room")
		_, err := s.Demote(ctx, "room", "install:elsewhere", 2)
		testOK(t, "demoting room", err)
		testOK(t, "HoldRevoke on demoted room", s.HoldRevoke(ctx, "room", "m1", testOwedURL, "given", later))
		due, err := s.DueRevokes(ctx, 10)
		testOK(t, "reading due revocations for demoted room", err)
		testList(t, "demoted room revocation queued immediately", testOwed(due), []string{"given"})
		held, err := s.HeldRevokes(ctx, "room")
		testOK(t, "reading held revocations for demoted room", err)
		testList(t, "no held revocations for demoted room", testOwed(held), nil)
	})
	t.Run("test_retiring_a_room_owes_its_routes_or_forgets_its_revoked_held_grants", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testFarRoom(t, s, "room")
		testFarRoom(t, s, "other")
		soon := time.Now().Add(time.Hour)
		for _, kept := range []struct{ room, member, nonce string }{{"room", "rex", "1"}, {"room", "sam", "2"}, {"other", "rex", "o"}} {
			testOK(t, "saving link for "+kept.member+" in "+kept.room, s.SaveLink(ctx, Link{Room: kept.room, Member: kept.member,
				URL: testOwedURL, Grant: testGrantAt(soon, soon, kept.nonce), Catalog: "{}"}))
		}
		for _, grant := range []string{"held-a", "held-b"} {
			testOK(t, "holding "+grant, s.HoldRevoke(ctx, "room", "m3", "u://held", grant, soon))
		}
		bound, err := s.Obligations(ctx, "room")
		testOK(t, "checking obligations for room with links", err)
		testTrue(t, "room with links has obligations", bound)
		gone, err := s.RetireLinks(ctx, "room", false, []string{GrantDigest("held-a")})
		testOK(t, "retiring room links after revoking held-a", err)
		testSame(t, "dropped link count", gone, 2)
		held, err := s.HeldRevokes(ctx, "room")
		testOK(t, "reading remaining held revocations", err)
		testList(t, "unrevoked held revocation retained", testOwed(held), []string{"held-b"})
		due, err := s.DueRevokes(ctx, 10)
		testOK(t, "reading due revocations", err)
		testList(t, "no due revocations after owe=false retire", testOwed(due), nil)
		gone, err = s.RetireLinks(ctx, "room", false, nil)
		testOK(t, "clearing remaining held revocations", err)
		testSame(t, "second retire link count", gone, 0)
		bound, err = s.Obligations(ctx, "room")
		testOK(t, "checking obligations after retirement", err)
		testTrue(t, "retired room has no obligations", !bound)
		testOK(t, "holding held-o in other room", s.HoldRevoke(ctx, "other", "m3", "u://held", "held-o", soon))
		gone, err = s.RetireLinks(ctx, "other", true, nil)
		testOK(t, "retiring other room links with owe=true", err)
		testSame(t, "dropped links in other room", gone, 1)
		links, err := s.Links(ctx, "other")
		testOK(t, "reading links in other room", err)
		testSame(t, "remaining links in other room", len(links), 0)
		due, err = s.DueRevokes(ctx, 10)
		testOK(t, "reading due revocations after owe=true retire", err)
		grants := testOwed(due)
		slices.Sort(grants)
		want := []string{testGrantAt(soon, soon, "o"), "held-o"}
		slices.Sort(want)
		testList(t, "promoted due revocations", grants, want)
		held, err = s.HeldRevokes(ctx, "other")
		testOK(t, "reading held revocations in other room", err)
		testList(t, "no held revocations left in other room", testOwed(held), nil)
		testList(t, "revocation counts by room and member", testOwedKeys(t, s), []string{"other/m3:1", "other/rex:1"})
	})
	t.Run("retire exceeding member revocation limit leaves links intact", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testFarRoom(t, s, "far")
		soon := time.Now().Add(time.Hour)
		testOK(t, "saving rex link", s.SaveLink(ctx, Link{Room: "far", Member: "rex", URL: testOwedURL,
			Grant: testGrantAt(soon, soon, "r"), Catalog: "{}"}))
		for i := range owedPerMember {
			testOK(t, fmt.Sprintf("queuing revocation %d for rex", i), s.OweRevoke(ctx, "far", "rex", testOwedURL, fmt.Sprintf("g%d", i), soon))
		}
		_, err := s.RetireLinks(ctx, "far", true, nil)
		testRefused(t, "retiring links at per-member cap", err, ErrOwedFull)
		links, err := s.Links(ctx, "far")
		testOK(t, "reading links after rejected retire", err)
		testSame(t, "links preserved after rejected retire", len(links), 1)
	})
	t.Run("disband queues revocations for links added after RetireLinks", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testFarRoom(t, s, "far")
		soon := time.Now().Add(time.Hour)
		first := testGrantAt(soon, soon, "r")
		testOK(t, "saving rex link", s.SaveLink(ctx, Link{Room: "far", Member: "rex", URL: testOwedURL, Grant: first,
			Catalog: "{}"}))
		gone, err := s.RetireLinks(ctx, "far", true, nil)
		testOK(t, "retiring rex link", err)
		testSame(t, "retired link count", gone, 1)
		// Concurrent peer re-seating adds a new link between RetireLinks and Disband.
		late := testGrantAt(soon, soon.Add(time.Hour), "s")
		testOK(t, "saving sam link after RetireLinks", s.SaveLink(ctx, Link{Room: "far", Member: "sam",
			URL: "https://peer.example/p/home", Grant: late, Catalog: "{}"}))
		left, err := s.Disband(ctx, made.Binding())
		testOK(t, "disbanding room", err)
		testTrue(t, "disband should not be a replay", !left.Replayed)
		links, err := s.Links(ctx, "far")
		testOK(t, "reading links of disbanded room", err)
		testSame(t, "no links remain after disband", len(links), 0)
		due, err := s.DueRevokes(ctx, 10)
		testOK(t, "reading due revocations after disband", err)
		grants := testOwed(due)
		slices.Sort(grants)
		want := []string{first, late}
		slices.Sort(want)
		testList(t, "due revocations include retired and late links", grants, want)
		testList(t, "revocation counts by room and member", testOwedKeys(t, s), []string{"far/rex:1", "far/sam:1"})
		testSame(t, "late link revocation expiry", testValue[int64](t, s, `SELECT expires_at FROM owed WHERE `+
			`member_id = 'sam'`), soon.Add(time.Hour).UnixMilli())
		// Prune preserves pending grant revocations.
		testExec(t, s, `UPDATE rooms SET disbanded_at = 1 WHERE id = 'far'`)
		pruned, err := s.Prune(ctx)
		testOK(t, "pruning disbanded room", err)
		testSame(t, "pruned room count", pruned, 1)
		testList(t, "revocations preserved after prune", testOwedKeys(t, s), []string{"far/rex:1", "far/sam:1"})
	})
	t.Run("disband leaves room intact if queuing link revocation fails", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testFarRoom(t, s, "far")
		soon := time.Now().Add(time.Hour)
		testOK(t, "saving rex link", s.SaveLink(ctx, Link{Room: "far", Member: "rex", URL: testOwedURL,
			Grant: testGrantAt(soon, soon, "r"), Catalog: "{}"}))
		for i := range owedPerMember {
			testOK(t, fmt.Sprintf("queuing revocation %d for rex", i), s.OweRevoke(ctx, "far", "rex", testOwedURL, fmt.Sprintf("g%d", i), soon))
		}
		testOK(t, "recording member home", s.RecordHome(ctx, "far", "ann", "/homes/a"))
		_, err := s.Disband(ctx, made.Binding())
		testRefused(t, "disbanding at revocation cap", err, ErrOwedFull)
		found, err := s.Room(ctx, "far", false)
		testOK(t, "loading room after rejected disband", err)
		testTrue(t, "room remains live after rejected disband", found.Live())
		testSame(t, "latest sequence unchanged after rejected disband", found.Latest, made.Latest)
		testSame(t, "retired table empty after rejected disband", testValue[int](t, s, `SELECT COUNT(*) FROM retired`), 0)
		testList(t, "homes preserved after rejected disband", testHomes(t, s, "far", "ann"), []string{"/homes/a"})
		links, err := s.Links(ctx, "far")
		testOK(t, "reading links after rejected disband", err)
		testSame(t, "links preserved after rejected disband", len(links), 1)
		testList(t, "revocations unchanged after rejected disband", testOwedKeys(t, s), []string{"far/rex:4"})
		// Disband succeeds once one pending revocation clears.
		testOK(t, "settling revocation g0", s.SettleRevoke(ctx, "far", "rex", GrantDigest("g0"), time.Time{}))
		_, err = s.Disband(ctx, made.Binding())
		testOK(t, "disbanding after clearing slot", err)
		links, err = s.Links(ctx, "far")
		testOK(t, "reading links of disbanded room", err)
		testSame(t, "links deleted on disband", len(links), 0)
		testList(t, "revocations after disband", testOwedKeys(t, s), []string{"far/rex:4"})
		testSame(t, "link grant queued for revocation", testValue[int](t, s, `SELECT COUNT(*) FROM owed WHERE digest = ?`,
			GrantDigest(testGrantAt(soon, soon, "r"))), 1)
	})
}
