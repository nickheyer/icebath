package room

import (
	"cmp"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestRoomLinks verifies remote member link persistence, URL/scope validation, caps, status tracking, and token redaction.
// Subtests preserve upstream Python contract test names.
func TestRoomLinks(t *testing.T) {
	soon := time.Now().Add(time.Hour)
	t.Run("test_room_links_upsert_by_room_and_member_and_list_in_key_order", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testFarRoom(t, s, "room")
		scope := strings.Repeat("ab", 32)
		testOK(t, "saving sam link", s.SaveLink(ctx, Link{Room: "room", Member: "sam", URL: "https://peer.example/p/home",
			Grant: testGrantAt(soon, soon, "s"), Catalog: "{}"}))
		testOK(t, "saving rex link", s.SaveLink(ctx, Link{Room: "room", Member: "rex", URL: testOwedURL, Profile: "work",
			Scope: scope, Grant: testGrantAt(soon, soon, "r1"), Catalog: "[]", Status: LinkUnavailable, Error: "Not reached."}))
		links, err := s.Links(ctx, "room")
		testOK(t, "reading room links", err)
		testSame(t, "room link count", len(links), 2)
		testList(t, "link member order", []string{links[0].Member, links[1].Member}, []string{"rex", "sam"})
		rex := links[0]
		trace := linkTrace(made.Authority, "room", "rex")
		testDeep(t, "rex link fields", Link{Room: rex.Room, Member: rex.Member, URL: rex.URL, Profile: rex.Profile, Scope: rex.Scope,
			Grant: rex.Grant, Catalog: rex.Catalog, Trace: rex.Trace, Security: rex.Security, Status: rex.Status, Error: rex.Error},
			Link{Room: "room", Member: "rex", URL: testOwedURL, Profile: "work", Scope: scope, Grant: testGrantAt(soon, soon, "r1"),
				Catalog: "[]", Trace: trace, Security: LinkTLS, Status: LinkUnavailable, Error: "Not reached."})
		testTrue(t, "trace ID format", strings.HasPrefix(trace, "trace-") && len(trace) == 38)
		// Updating a link replaces all fields while preserving the trace ID.
		testOK(t, "updating rex link", s.SaveLink(ctx, Link{Room: "room", Member: "rex", URL: "http://127.0.0.1:7433/p/work",
			Grant: testGrantAt(soon, soon, "r2"), Catalog: "{}"}))
		kept, ok, err := s.Link(ctx, "room", "rex")
		testOK(t, "reading updated rex link", err)
		testTrue(t, "rex link exists", ok)
		testSame(t, "preserved trace ID", kept.Trace, trace)
		testSame(t, "updated loopback security", kept.Security, LinkLoopback)
		testSame(t, "cleared scope", kept.Scope, "")
		testSame(t, "reset status", kept.Status, LinkReady)
		testSame(t, "cleared error", kept.Error, "")
		_, ok, err = s.Link(ctx, "other", "rex")
		testOK(t, "reading link for missing room", err)
		testTrue(t, "missing room has no link", !ok)
	})
	t.Run("link requires https or loopback http URL and valid fields", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testFarRoom(t, s, "room")
		for _, address := range []string{"", "http://peer.example/p/work", "ftp://peer.example/p/work", "https://user:key@peer.example/p",
			"https://peer.example/p?x=1", "https://peer.example/p#top", "https://peer.example/p w", "peer.example/p/work",
			"https://" + strings.Repeat("a", 2048)} {
			testRefused(t, "saving link with URL "+address, s.SaveLink(ctx, Link{Room: "room", Member: "rex", URL: address,
				Grant: testGrantAt(soon, soon, "r"), Catalog: "{}"}), ErrInvalid)
		}
		for _, link := range []struct {
			what string
			link Link
		}{
			{"invalid scope digest", Link{Scope: "abc"}},
			{"uppercase scope digest", Link{Scope: strings.Repeat("AB", 32)}},
			{"profile with space", Link{Profile: "bad profile"}},
			{"empty grant", Link{Grant: "-"}},
			{"invalid status", Link{Status: "lost"}},
			{"oversized catalog", Link{Catalog: strings.Repeat("c", maxCatalog+1)}},
		} {
			kept := link.link
			kept.Room, kept.Member, kept.URL = "room", "rex", testOwedURL
			kept.Grant = strings.TrimPrefix(cmp.Or(kept.Grant, testGrantAt(soon, soon, "r")), "-")
			testRefused(t, "saving link with "+link.what, s.SaveLink(ctx, kept), ErrInvalid)
		}
		testRefused(t, "saving link for local member", s.SaveLink(ctx, Link{Room: "room", Member: "ann", URL: testOwedURL,
			Grant: testGrantAt(soon, soon, "a"), Catalog: "{}"}), ErrInvalid)
		testRefused(t, "saving link in missing room", s.SaveLink(ctx, Link{Room: "gone", Member: "rex",
			URL: testOwedURL, Grant: testGrantAt(soon, soon, "g"), Catalog: "{}"}), ErrNoRoom)
		_, err := s.Demote(ctx, "room", "install:elsewhere", 2)
		testOK(t, "demoting room", err)
		testRefused(t, "saving link after room demotion", s.SaveLink(ctx, Link{Room: "room", Member: "rex",
			URL: testOwedURL, Grant: testGrantAt(soon, soon, "e"), Catalog: "{}"}), ErrAuthority)
	})
	t.Run("test_the_link_cap_refuses_only_a_new_key", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testFarRoom(t, s, "room")
		testExec(t, s, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?) INSERT INTO links (room_id, member_id, `+
			`url, grant_token, catalog, status, updated_at) SELECT 'room', 'filler-' || i, 'https://peer.example/p', 'g' || i, '{}', 'ready', `+
			`0 FROM n`, maxLinks-1)
		testOK(t, "saving final link at cap", s.SaveLink(ctx, Link{Room: "room", Member: "rex", URL: testOwedURL,
			Grant: testGrantAt(soon, soon, "r1"), Catalog: "{}"}))
		err := s.SaveLink(ctx, Link{Room: "room", Member: "sam", URL: testOwedURL, Grant: testGrantAt(soon, soon, "s"), Catalog: "{}"})
		testRefused(t, "saving new link past cap", err, ErrFull)
		testWords(t, "refusal past link cap", err, "Local rooms can store at most 512 remote member links. Disband an unused room and try again.")
		testOK(t, "updating existing link at cap", s.SaveLink(ctx, Link{Room: "room", Member: "rex", URL: testOwedURL,
			Grant: testGrantAt(soon, soon, "r2"), Catalog: "{}"}))
		testSame(t, "total link count", testValue[int](t, s, `SELECT COUNT(*) FROM links`), maxLinks)
	})
	t.Run("test_link_status_updates_report_whether_the_link_exists", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testFarRoom(t, s, "room")
		testOK(t, "saving rex link", s.SaveLink(ctx, Link{Room: "room", Member: "rex", URL: testOwedURL,
			Grant: testGrantAt(soon, soon, "r"), Catalog: "{}"}))
		linked, err := s.MarkLink(ctx, "room", "rex", LinkUnavailable, "Not reached.")
		testOK(t, "marking rex link unavailable", err)
		testTrue(t, "rex link exists", linked)
		linked, err = s.MarkLink(ctx, "room", "sam", LinkUnavailable, "Not reached.")
		testOK(t, "marking absent sam link", err)
		testTrue(t, "sam link does not exist", !linked)
		linked, err = s.MarkLink(ctx, "other", "rex", LinkUnavailable, "Not reached.")
		testOK(t, "marking link in missing room", err)
		testTrue(t, "missing room link does not exist", !linked)
		kept, _, err := s.Link(ctx, "room", "rex")
		testOK(t, "reading rex link", err)
		testSame(t, "rex link status", kept.Status, LinkUnavailable)
		testSame(t, "rex link error", kept.Error, "Not reached.")
		// No-op status update preserves updated_at timestamp.
		testExec(t, s, `UPDATE links SET updated_at = 5 WHERE member_id = 'rex'`)
		linked, err = s.MarkLink(ctx, "room", "rex", LinkUnavailable, "Not reached.")
		testOK(t, "marking identical status again", err)
		testTrue(t, "rex link still exists", linked)
		testSame(t, "unchanged updated_at on no-op update", testValue[int64](t, s, `SELECT updated_at FROM links WHERE `+
			`member_id = 'rex'`), 5)
		linked, err = s.MarkLink(ctx, "room", "rex", LinkReady, "Ignored.")
		testOK(t, "marking rex link ready", err)
		testTrue(t, "rex link exists once ready", linked)
		testSame(t, "cleared error when ready", testValue[string](t, s, `SELECT error FROM links WHERE member_id = 'rex'`), "")
		_, err = s.MarkLink(ctx, "room", "rex", "lost", "")
		testRefused(t, "marking invalid link status", err, ErrInvalid)
	})
	t.Run("test_delete_room_links_removes_one_room_and_counts_it", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testFarRoom(t, s, "room")
		testFarRoom(t, s, "other")
		for _, kept := range [][2]string{{"room", "rex"}, {"room", "sam"}, {"other", "rex"}} {
			testOK(t, "saving link for "+kept[1]+" in "+kept[0], s.SaveLink(ctx, Link{Room: kept[0], Member: kept[1], URL: testOwedURL,
				Grant: testGrantAt(soon, soon, kept[0]+kept[1]), Catalog: "{}"}))
		}
		gone, err := s.DeleteLinks(ctx, "room")
		testOK(t, "deleting room links", err)
		testSame(t, "deleted link count", gone, 2)
		gone, err = s.DeleteLinks(ctx, "room")
		testOK(t, "deleting room links again", err)
		testSame(t, "second deletion count", gone, 0)
		links, err := s.Links(ctx, "other")
		testOK(t, "reading links of other room", err)
		testSame(t, "remaining links in other room", len(links), 1)
	})
	t.Run("test_a_replaced_grant_that_outlives_its_replacement_is_held", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testFarRoom(t, s, "room")
		long, short, longer := testGrantAt(soon, soon.Add(10*time.Minute), "long"), testGrantAt(soon, soon, "short"),
			testGrantAt(soon, soon.Add(15*time.Minute), "longer")
		save := func(grant string) error {
			return s.SaveLink(ctx, Link{Room: "room", Member: "rex", URL: testOwedURL, Grant: grant, Catalog: "{}"})
		}
		held := func(what string, want ...string) {
			t.Helper()
			revokes, err := s.HeldRevokes(ctx, "room")
			testOK(t, "reading held revocations "+what, err)
			testList(t, "held revocations "+what, testOwed(revokes), want)
		}
		testOK(t, "saving long grant", save(long))
		held("after initial link")
		testOK(t, "replacing long grant with shorter grant", save(short))
		held("after replacement by shorter grant", long)
		testSame(t, "revocation URL for held grant", testValue[string](t, s, `SELECT url FROM owed`), testOwedURL)
		due, err := s.DueRevokes(ctx, 10)
		testOK(t, "reading due revocations", err)
		testList(t, "due revocations while grant is held", testOwed(due), nil)
		testOK(t, "re-saving long grant", save(long))
		held("after restoring held grant as active link")
		testOK(t, "replacing long grant with longer grant", save(longer))
		held("after replacement by longer grant")
		for i := range owedPerMember {
			testOK(t, "queuing pending revocation for rex", s.OweRevoke(ctx, "room", "rex", testOwedURL, fmt.Sprintf("owed-%d", i), soon))
		}
		err = save(short)
		testRefused(t, "replacing longer grant at pending revocation cap", err, ErrFull)
		testTrue(t, "full hold returns ErrFull rather than ErrOwedFull", !errors.Is(err, ErrOwedFull))
		kept, _, err := s.Link(ctx, "room", "rex")
		testOK(t, "reading rex link after failed replacement", err)
		testSame(t, "retained grant after rejected replacement", kept.Grant, longer)
	})
	// Link database and WAL sidecars must remain 0600 on Unix.
	t.Run("test_saving_a_room_link_leaves_its_file_owner_only", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testFarRoom(t, s, "room")
		var opened []string
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if _, err := os.Stat(s.path() + suffix); err == nil {
				testOK(t, "relaxing permissions on rooms.db"+suffix, os.Chmod(s.path()+suffix, 0o644))
				opened = append(opened, suffix)
			}
		}
		testTrue(t, "rooms database file exists", slices.Contains(opened, ""))
		testOK(t, "saving rex link", s.SaveLink(ctx, Link{Room: "room", Member: "rex", URL: testOwedURL,
			Grant: testGrantAt(soon, soon, "r"), Catalog: "[]"}))
		if runtime.GOOS != "windows" {
			for _, suffix := range opened {
				info, err := os.Stat(s.path() + suffix)
				testOK(t, "statting rooms.db"+suffix, err)
				testSame(t, "owner-only permissions on rooms.db"+suffix, info.Mode().Perm(), os.FileMode(0o600))
			}
		}
	})
	t.Run("formatted Link and Owed values redact secret grants", func(t *testing.T) {
		grant := "secret-grant"
		kept := Link{Room: "room", Member: "rex", URL: testOwedURL, Grant: grant, Catalog: "[]", Status: LinkReady}
		owed := Owed{Room: "room", Member: "rex", Digest: GrantDigest(grant), URL: testOwedURL, Grant: grant}
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%d", "%x", "%X", "%40v"} {
			for _, printed := range []string{fmt.Sprintf(verb, kept), fmt.Sprintf(verb, &kept), fmt.Sprintf(verb, []Link{kept}),
				fmt.Sprintf(verb, map[string]Link{"rex": kept}), fmt.Sprintf(verb, owed), fmt.Sprintf(verb, []Owed{owed})} {
				if strings.Contains(printed, grant) || strings.Contains(strings.ToLower(printed), hex.EncodeToString([]byte(grant))) {
					t.Errorf("formatting Link or Owed with %s leaked secret grant: %s", verb, printed)
				}
			}
		}
		testTrue(t, "formatted link includes sha256 digest", strings.Contains(fmt.Sprintf("%v", kept), "sha256:"+GrantDigest(grant)))
		testTrue(t, "formatted link includes URL field", strings.Contains(fmt.Sprintf("%+v", kept), "URL:"+testOwedURL))
		testTrue(t, "%#v link includes room.Link prefix", strings.HasPrefix(fmt.Sprintf("%#v", kept), "room.Link{"))
		testTrue(t, "%#v owed includes room.Owed prefix", strings.HasPrefix(fmt.Sprintf("%#v", owed), "room.Owed{"))
		testSame(t, "original Grant field preserved", kept.Grant, grant)
		testSame(t, "empty grant formats empty", strings.Contains(fmt.Sprintf("%v", Link{Room: "room"}), "sha256:"), false)
	})
}

// TestRemoteRunReceipts verifies single-receipt binding, exact-match deletion, and work evidence capture.
// Subtests preserve upstream Python contract test names.
func TestRemoteRunReceipts(t *testing.T) {
	receipt := Receipt{Room: "room", Task: "task-1", Generation: 1, Member: "rex", Authority: "install:home", Epoch: 1,
		Installation: "install:peer", Profile: "work", Run: "run-1", Session: "sess-1"}
	t.Run("test_a_receipt_binds_one_attempt_and_replays_only_identically", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testFarRoom(t, s, "room")
		_, ok, err := s.Receipt(ctx, "room", "task-1", 1)
		testOK(t, "reading unrecorded receipt", err)
		testTrue(t, "unrecorded attempt has no receipt", !ok)
		kept, err := s.SaveReceipt(ctx, receipt)
		testOK(t, "saving receipt", err)
		testTrue(t, "new receipt sets Created equal to Updated", kept.Created.Equal(kept.Updated) && !kept.Created.IsZero())
		stored, ok, err := s.Receipt(ctx, "room", "task-1", 1)
		testOK(t, "reading saved receipt", err)
		testTrue(t, "attempt has receipt", ok)
		testDeep(t, "stored receipt matches saved", stored, kept)
		testExec(t, s, `UPDATE receipts SET updated_at = 5, created_at = 5`)
		again, err := s.SaveReceipt(ctx, receipt)
		testOK(t, "refreshing identical receipt", err)
		testSame(t, "preserved Created timestamp", again.Created.UnixMilli(), int64(5))
		testTrue(t, "refresh updates Updated timestamp", again.Updated.UnixMilli() > 5)
		testSame(t, "stored updated_at matches returned Updated", testValue[int64](t, s, `SELECT updated_at FROM receipts`), again.Updated.UnixMilli())
		for _, change := range []struct {
			what string
			edit func(*Receipt)
		}{
			{"different run", func(r *Receipt) { r.Run = "run-2" }},
			{"different session", func(r *Receipt) { r.Session = "sess-2" }},
			{"empty session", func(r *Receipt) { r.Session = "" }},
			{"different member", func(r *Receipt) { r.Member = "sam" }},
			{"different epoch", func(r *Receipt) { r.Epoch = 2 }},
			{"different peer installation", func(r *Receipt) { r.Installation = "install:other" }},
		} {
			changed := receipt
			change.edit(&changed)
			_, err := s.SaveReceipt(ctx, changed)
			testRefused(t, "saving conflicting receipt with "+change.what, err, ErrTaskTaken)
		}
		testSame(t, "updated_at unchanged after conflicts", testValue[int64](t, s, `SELECT updated_at FROM receipts`),
			again.Updated.UnixMilli())
		retry := receipt
		retry.Generation, retry.Run = 2, "run-2"
		kept, err = s.SaveReceipt(ctx, retry)
		testOK(t, "saving receipt for next generation", err)
		testSame(t, "next generation run ID", kept.Run, "run-2")
		bad := receipt
		bad.Session = "bad session"
		_, err = s.SaveReceipt(ctx, bad)
		testRefused(t, "saving receipt with malformed session ID", err, ErrInvalid)
	})
	t.Run("test_a_receipt_drops_only_while_it_names_the_run", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testFarRoom(t, s, "room")
		_, err := s.SaveReceipt(ctx, receipt)
		testOK(t, "saving receipt", err)
		other := receipt
		other.Run = "run-2"
		dropped, err := s.DropReceipt(ctx, other)
		testOK(t, "dropping receipt with different run ID", err)
		testTrue(t, "mismatched run ID does not delete receipt", !dropped)
		// Receipt deletion requires an exact match across all identifying fields.
		for _, change := range []struct {
			what string
			edit func(*Receipt)
		}{
			{"different member", func(r *Receipt) { r.Member = "sam" }},
			{"different authority", func(r *Receipt) { r.Authority = "install:other" }},
			{"different epoch", func(r *Receipt) { r.Epoch = 2 }},
			{"different peer installation", func(r *Receipt) { r.Installation = "install:other" }},
			{"different peer profile", func(r *Receipt) { r.Profile = "home" }},
			{"different generation", func(r *Receipt) { r.Generation = 2 }},
			{"different task", func(r *Receipt) { r.Task = "task-2" }},
		} {
			changed := receipt
			change.edit(&changed)
			dropped, err := s.DropReceipt(ctx, changed)
			testOK(t, "dropping receipt with "+change.what, err)
			testTrue(t, "mismatched field keeps receipt for "+change.what, !dropped)
		}
		_, ok, err := s.Receipt(ctx, "room", "task-1", 1)
		testOK(t, "reading retained receipt", err)
		testTrue(t, "receipt still exists", ok)
		dropped, err = s.DropReceipt(ctx, receipt)
		testOK(t, "dropping matching receipt", err)
		testTrue(t, "matching receipt deleted", dropped)
		_, ok, err = s.Receipt(ctx, "room", "task-1", 1)
		testOK(t, "reading deleted receipt", err)
		testTrue(t, "deleted receipt is gone", !ok)
		dropped, err = s.DropReceipt(ctx, receipt)
		testOK(t, "dropping already deleted receipt", err)
		testTrue(t, "duplicate drop returns false", !dropped)
	})
	t.Run("test_remote_receipt_is_captured_without_another_driver_transition", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testFarRoom(t, s, "far")
		said := testSay(t, s, made, "m1", "Hello.")
		task := testAdmit(t, s, 1, "rex", said)
		before, ok, err := s.Evidence(ctx, "far")
		testOK(t, "reading work evidence after task admission", err)
		testTrue(t, "room has work evidence", ok)
		testSame(t, "runs before receipt", len(before.Runs), 0)
		kept := Receipt{Room: "far", Task: task.Task, Generation: 1, Member: "rex", Authority: made.Authority, Epoch: made.Epoch,
			Installation: "install:peer", Profile: "work", Run: "run-1", Session: "sess-1"}
		_, err = s.SaveReceipt(ctx, kept)
		testOK(t, "saving remote run receipt", err)
		after, _, err := s.Evidence(ctx, "far")
		testOK(t, "reading work evidence after saving receipt", err)
		testDeep(t, "runs in work evidence after saving receipt", after.Runs, []EvidenceRun{{Task: task.Task, Generation: 1,
			Member: "rex", Installation: "install:peer", Profile: "work", Run: "run-1", Authority: made.Authority, Epoch: made.Epoch,
			Session: "sess-1"}})
		testSame(t, "evidence revision increment after saving receipt", after.Revision, before.Revision+1)
		testSame(t, "tasks in work evidence after saving receipt", len(after.Tasks), 1)
		_, err = s.SaveReceipt(ctx, kept)
		testOK(t, "refreshing identical receipt", err)
		again, _, err := s.Evidence(ctx, "far")
		testOK(t, "reading work evidence after refreshing receipt", err)
		testSame(t, "evidence revision unchanged on identical refresh", again.Revision, after.Revision)
		dropped, err := s.DropReceipt(ctx, kept)
		testOK(t, "dropping receipt", err)
		testTrue(t, "receipt deleted", dropped)
		gone, _, err := s.Evidence(ctx, "far")
		testOK(t, "reading work evidence after dropping receipt", err)
		testSame(t, "runs cleared from evidence after drop", len(gone.Runs), 0)
		testSame(t, "evidence revision increment after drop", gone.Revision, after.Revision+1)
	})
	t.Run("receipts require a live or disbanded retained room", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		_, err := s.SaveReceipt(ctx, receipt)
		testRefused(t, "saving receipt for missing room", err, ErrNoRoom)
		made := testFarRoom(t, s, "room")
		_, err = s.Disband(ctx, made.Binding())
		testOK(t, "disbanding room", err)
		_, err = s.SaveReceipt(ctx, receipt)
		testOK(t, "saving receipt for disbanded room with retained log", err)
		testExec(t, s, `UPDATE rooms SET disbanded_at = 1 WHERE id = 'room'`)
		_, err = s.Prune(ctx)
		testOK(t, "pruning expired disbanded room", err)
		_, ok, err := s.Receipt(ctx, "room", "task-1", 1)
		testOK(t, "reading receipt after room prune", err)
		testTrue(t, "receipt deleted with pruned room", !ok)
		_, err = s.SaveReceipt(ctx, receipt)
		testRefused(t, "saving receipt for expired room", err, ErrExpired)
	})
}

// TestProbeGuest verifies read-only guest reservation checks without creating or blocking on the database.
// Subtests preserve upstream Python contract test names.
func TestProbeGuest(t *testing.T) {
	t.Run("test_a_reservation_makes_its_grant_current_until_it_expires", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		held, err := s.ProbeGuest(ctx, "room", "p1")
		testOK(t, "probing uncreated database", err)
		testTrue(t, "uncreated database reports no reservation", !held)
		_, err = os.Stat(s.path())
		testTrue(t, "probe does not create missing database file", errors.Is(err, fs.ErrNotExist))
		guest := Guest{Room: "room", Member: "m1", Profile: "p1", Home: "install:home", Authority: "install:home", Epoch: 1,
			Expires: time.Now().Add(time.Hour)}
		testOK(t, "reserving guest seat", s.Reserve(ctx, guest))
		held, err = s.ProbeGuest(ctx, "room", "p1")
		testOK(t, "probing reserved guest seat", err)
		testTrue(t, "reserved guest seat is active", held)
		held, err = s.ProbeGuest(ctx, "room", "p2")
		testOK(t, "probing unreserved profile", err)
		testTrue(t, "unreserved profile reports false", !held)
		testOK(t, "revoking guest seat", s.Revoke(ctx, GrantDigest("scope-1"), guest, time.Now().Add(time.Hour)))
		held, err = s.ProbeGuest(ctx, "room", "p1")
		testOK(t, "probing revoked guest seat", err)
		testTrue(t, "revoked guest seat reports false", !held)
		testOK(t, "re-reserving guest seat", s.Reserve(ctx, guest))
		testExec(t, s, `UPDATE guests SET expires_at = ?`, testPast())
		held, err = s.ProbeGuest(ctx, "room", "p1")
		testOK(t, "probing expired guest seat", err)
		testTrue(t, "expired guest seat reports false", !held)
	})
	t.Run("missing guests table returns false and locked database returns ErrProbe", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testOK(t, "creating store directory", os.MkdirAll(s.Folder(), 0o700))
		holder, err := sql.Open("sqlite", s.path())
		testOK(t, "opening database from second connection", err)
		t.Cleanup(func() { holder.Close() })
		_, err = holder.ExecContext(ctx, `CREATE TABLE unrelated (id INTEGER PRIMARY KEY)`)
		testOK(t, "creating unrelated table", err)
		held, err := s.ProbeGuest(ctx, "room", "p1")
		testOK(t, "probing missing guests table", err)
		testTrue(t, "missing guests table reports false", !held)
		var shaped int
		testOK(t, "counting tables after probe", holder.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table'`).
			Scan(&shaped))
		testSame(t, "table count unchanged", shaped, 1)
		_, err = holder.ExecContext(ctx, `CREATE TABLE guests (room_id TEXT NOT NULL, member_id TEXT NOT NULL, profile TEXT NOT NULL, `+
			`expires_at INTEGER NOT NULL, revoked_at INTEGER)`)
		testOK(t, "creating guests table", err)
		_, err = holder.ExecContext(ctx, `INSERT INTO guests (room_id, member_id, profile, expires_at) VALUES ('room', 'm1', 'p1', ?)`,
			time.Now().Add(time.Hour).UnixMilli())
		testOK(t, "inserting active guest reservation", err)
		conn, err := holder.Conn(ctx)
		testOK(t, "pinning connection for lock", err)
		t.Cleanup(func() { conn.Close() })
		// DELETE journal mode blocks readers during BEGIN EXCLUSIVE.
		_, err = conn.ExecContext(ctx, `BEGIN EXCLUSIVE`)
		testOK(t, "acquiring exclusive write lock", err)
		_, err = s.ProbeGuest(ctx, "room", "p1")
		testRefused(t, "probing guest seat under exclusive lock", err, ErrProbe)
		testWords(t, "guest probe error message", err, "Room seat reservations cannot be checked right now. Try again shortly.")
		_, err = conn.ExecContext(ctx, `ROLLBACK`)
		testOK(t, "releasing exclusive lock", err)
		held, err = s.ProbeGuest(ctx, "room", "p1")
		testOK(t, "probing guest seat after unlock", err)
		testTrue(t, "guest probe succeeds after unlock", held)
	})
}

// testHolds reports whether store holds an active guest reservation for guest.
func testHolds(t *testing.T, s *Store, guest Guest) bool {
	t.Helper()
	held, err := s.Holds(t.Context(), guest)
	testOK(t, "checking guest reservation for "+guest.Member+" profile "+guest.Profile, err)
	return held
}

// testRevoked reports whether grants for scope issued at issued (Unix ms) are revoked.
func testRevoked(t *testing.T, s *Store, scope string, issued int64) bool {
	t.Helper()
	revoked, err := s.Revoked(t.Context(), scope, time.UnixMilli(issued))
	testOK(t, "checking scope revocation", err)
	return revoked
}

// TestSeatReservations verifies guest seat reservations, authority ranking, and expiration checks.
// Subtests preserve upstream Python contract test names.
func TestSeatReservations(t *testing.T) {
	claims := Guest{Room: "room", Member: "m1", Profile: "p1", Home: "install:home", Authority: "install:gw", Epoch: 1}
	t.Run("test_a_reservation_makes_its_grant_current_until_it_expires", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		ending := claims
		ending.Expires = time.Now()
		testRefused(t, "reserving expired seat", s.Reserve(ctx, ending), ErrInvalid)
		guest := claims
		guest.Expires = time.Now().Add(time.Hour)
		testOK(t, "reserving guest seat", s.Reserve(ctx, guest))
		testTrue(t, "reserved seat is held", testHolds(t, s, guest))
		newer := guest
		newer.Epoch = 2
		testTrue(t, "seat not held for different epoch", !testHolds(t, s, newer))
		// Separate Store instance on the same directory observes the reservation.
		other := New(s.config, s.host)
		t.Cleanup(func() { other.Close() })
		testTrue(t, "second store sees reserved seat", testHolds(t, other, guest))
		held, err := other.ProbeGuest(ctx, "room", "p1")
		testOK(t, "probing seat from second store", err)
		testTrue(t, "second store probe sees reserved seat", held)
		// Renewals do not shorten existing expiration timestamps.
		stored := testValue[int64](t, s, `SELECT expires_at FROM guests`)
		sooner := guest
		sooner.Expires = time.Now().Add(time.Minute)
		testOK(t, "renewing seat with earlier expiry", s.Reserve(ctx, sooner))
		testSame(t, "preserved later expiry", testValue[int64](t, s, `SELECT expires_at FROM guests`), stored)
		testTrue(t, "renewed seat remains held", testHolds(t, s, guest))
		testExec(t, s, `UPDATE guests SET expires_at = ?`, testPast())
		testTrue(t, "expired seat is not held", !testHolds(t, s, guest))
	})
	t.Run("test_a_newer_authority_outranks_and_revokes_older_reservations", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		later := time.Now().Add(time.Hour)
		first := claims
		first.Expires = later
		testOK(t, "reserving seat for m1", s.Reserve(ctx, first))
		rival := first
		rival.Member, rival.Authority = "m2", "install:gw-2"
		err := s.Reserve(ctx, rival)
		testRefused(t, "reserving conflicting authority at same epoch", err, ErrReauthorize)
		testRefused(t, "conflicting authority classifies as ErrGrant", err, ErrGrant)
		testSame(t, "guest row count after rejected conflict", testValue[int](t, s, `SELECT COUNT(*) FROM guests`), 1)
		newer := rival
		newer.Epoch = 2
		testOK(t, "reserving seat at higher epoch", s.Reserve(ctx, newer))
		testTrue(t, "higher-epoch seat is held", testHolds(t, s, newer))
		testTrue(t, "lower-epoch seat is revoked", !testHolds(t, s, first))
		// Newer revoked reservation still blocks stale authority claims for the same seat.
		testOK(t, "revoking higher-epoch seat", s.Revoke(ctx, GrantDigest("newer"), newer, later))
		testTrue(t, "revoked seat is not held", !testHolds(t, s, newer))
		stale := newer
		stale.Epoch, stale.Authority = 1, "install:gw"
		testRefused(t, "reserving revoked seat at stale epoch", s.Reserve(ctx, stale), ErrReauthorize)
		testTrue(t, "stale claim does not hold seat", !testHolds(t, s, stale))
		testSame(t, "preserved authority for m2", testValue[string](t, s, `SELECT authority FROM guests WHERE `+
			`member_id = 'm2'`), "install:gw-2")
		testSame(t, "preserved epoch for m2", testValue[int64](t, s, `SELECT epoch FROM guests WHERE member_id = 'm2'`),
			2)
		testTrue(t, "m2 seat remains marked revoked", testValue[bool](t, s, `SELECT revoked_at IS NOT NULL FROM guests WHERE member_id = `+
			`'m2'`))
		// Revoked seat on another member does not block unrelated seats at the older epoch.
		third := first
		third.Member = "m3"
		testOK(t, "reserving seat for m3 at older epoch", s.Reserve(ctx, third))
		testTrue(t, "m3 seat is held", testHolds(t, s, third))
		elsewhere := first
		elsewhere.Member, elsewhere.Profile = "m4", "p2"
		testOK(t, "reserving seat on another profile", s.Reserve(ctx, elsewhere))
		testTrue(t, "other profile seat is held", testHolds(t, s, elsewhere))
	})
	t.Run("test_revoking_a_scope_revokes_its_reservation_and_a_new_reservation_restores_it", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		guest := claims
		guest.Expires = time.Now().Add(time.Hour)
		testOK(t, "reserving seat", s.Reserve(ctx, guest))
		testOK(t, "revoking guest scope", s.Revoke(ctx, GrantDigest("scope-1"), guest, guest.Expires))
		testTrue(t, "revoked seat is not held", !testHolds(t, s, guest))
		held, err := s.ProbeGuest(ctx, "room", "p1")
		testOK(t, "probing revoked seat", err)
		testTrue(t, "probe reports revoked seat false", !held)
		testOK(t, "re-reserving seat", s.Reserve(ctx, guest))
		testTrue(t, "re-reserved seat is held", testHolds(t, s, guest))
	})
	t.Run("expired reservation fails without waiting for write lock", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		release := testPeerWriter(t, s)
		ending := claims
		ending.Expires = time.Now().Add(-time.Second)
		testRefused(t, "reserving expired seat under writer contention", s.Reserve(ctx, ending), ErrInvalid)
		release()
		testSame(t, "guest count after rejected reservation", testValue[int](t, s, `SELECT COUNT(*) FROM guests`), 0)
	})
}

// TestGrantRevocations verifies scope revocation watermarks, expiration pruning, and validation.
// Subtests preserve upstream Python contract test names.
func TestGrantRevocations(t *testing.T) {
	guest := Guest{Room: "room", Member: "m1", Profile: "p1", Home: "install:home", Authority: "install:gw", Epoch: 1}
	scope := GrantDigest("scope-1")
	t.Run("test_a_revoked_scope_refuses_grants_issued_before_the_revocation_until_it_expires", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testOK(t, "revoking scope", s.Revoke(ctx, scope, guest, time.Now().Add(time.Hour)))
		before := testValue[int64](t, s, `SELECT before_at FROM revoked WHERE scope = ?`, scope)
		testTrue(t, "grant issued before watermark is revoked", testRevoked(t, s, scope, before-10))
		testTrue(t, "grant issued at watermark is revoked", testRevoked(t, s, scope, before))
		testTrue(t, "grant issued after watermark is not revoked", !testRevoked(t, s, scope, before+1))
		testTrue(t, "different scope is not revoked", !testRevoked(t, s, GrantDigest("scope-2"), before-10))
		// Separate Store instance on the same directory observes the revocation.
		other := New(s.config, s.host)
		t.Cleanup(func() { other.Close() })
		testTrue(t, "second store sees revocation", testRevoked(t, other, scope, before-10))
		testExec(t, s, `UPDATE revoked SET expires_at = ?`, testPast())
		testTrue(t, "expired revocation has no effect", !testRevoked(t, s, scope, before-10))
	})
	t.Run("test_revocations_only_grow_and_an_expired_one_writes_nothing", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testOK(t, "revoking scope for two hours", s.Revoke(ctx, scope, guest, time.Now().Add(2*time.Hour)))
		expires := testValue[int64](t, s, `SELECT expires_at FROM revoked WHERE scope = ?`, scope)
		// Preserve higher existing watermark (e.g., from another instance with clock skew).
		ahead := time.Now().Add(time.Hour).UnixMilli()
		testExec(t, s, `UPDATE revoked SET before_at = ?`, ahead)
		testExec(t, s, `INSERT INTO revoked (scope, before_at, expires_at) VALUES (?, 1, ?)`, GrantDigest("spent"), testPast())
		testOK(t, "re-revoking scope with shorter duration", s.Revoke(ctx, scope, guest, time.Now().Add(time.Hour)))
		testSame(t, "preserved higher watermark", testValue[int64](t, s, `SELECT before_at FROM revoked WHERE scope = ?`, scope), ahead)
		testSame(t, "preserved longer expiry", testValue[int64](t, s, `SELECT expires_at FROM revoked WHERE scope = ?`, scope), expires)
		testSame(t, "expired revocation rows pruned", testValue[int](t, s, `SELECT COUNT(*) FROM revoked WHERE scope = ?`,
			GrantDigest("spent")), 0)
		testOK(t, "revoking already-expired scope leaves row unchanged", s.Revoke(ctx, scope, guest, time.Now().Add(-time.Second)))
		testSame(t, "watermark unchanged after expired revoke call", testValue[int64](t, s, `SELECT before_at FROM revoked WHERE `+
			`scope = ?`, scope), ahead)
		testOK(t, "revoking new scope with past expiry is no-op", s.Revoke(ctx, GrantDigest("scope-2"), guest,
			time.Now().Add(-time.Second)))
		testSame(t, "revoked table count", testValue[int](t, s, `SELECT COUNT(*) FROM revoked`), 1)
	})
	t.Run("test_an_incomplete_grant_scope_is_refused", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		later := time.Now().Add(time.Hour)
		for _, bad := range []struct{ what, scope string }{
			{"empty scope", ""},
			{"non-digest scope", "scope-1"},
			{"uppercase scope", strings.ToUpper(scope)},
			{"short digest", scope[1:]},
		} {
			testRefused(t, "revoking "+bad.what, s.Revoke(ctx, bad.scope, guest, later), ErrInvalid)
			_, err := s.Revoked(ctx, bad.scope, time.Now())
			testRefused(t, "checking revocation for "+bad.what, err, ErrInvalid)
		}
		homeless := guest
		homeless.Home = ""
		testRefused(t, "revoking scope without guest home", s.Revoke(ctx, scope, homeless, later), ErrInvalid)
		testSame(t, "revoked count after validation errors", testValue[int](t, s, `SELECT COUNT(*) FROM revoked`), 0)
	})
	t.Run("expired revocation returns without waiting for write lock", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		release := testPeerWriter(t, s)
		testOK(t, "revoking expired scope under writer contention", s.Revoke(ctx, scope, guest,
			time.Now().Add(-time.Second)))
		release()
		testSame(t, "revoked count after no-op revoke", testValue[int](t, s, `SELECT COUNT(*) FROM revoked`), 0)
	})
}
