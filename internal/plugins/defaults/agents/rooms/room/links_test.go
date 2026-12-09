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

// The links to members of other icebaths are kept by room and member, within a cap, with a replaced grant held while it outlives its
// replacement. Each subtest that ports an upstream case carries the upstream test name from
// tests/contracts/gateway/test_hosted_room_peers_contract.py
func TestRoomLinks(t *testing.T) {
	soon := time.Now().Add(time.Hour)
	t.Run("test_room_links_upsert_by_room_and_member_and_list_in_key_order", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testFarRoom(t, s, "room")
		scope := strings.Repeat("ab", 32)
		testOK(t, "keeping the link of sam", s.SaveLink(ctx, Link{Room: "room", Member: "sam", URL: "https://peer.example/p/home",
			Grant: testGrantAt(soon, soon, "s"), Catalog: "{}"}))
		testOK(t, "keeping the link of rex", s.SaveLink(ctx, Link{Room: "room", Member: "rex", URL: testOwedURL, Profile: "work",
			Scope: scope, Grant: testGrantAt(soon, soon, "r1"), Catalog: "[]", Status: LinkUnavailable, Error: "Not reached."}))
		links, err := s.Links(ctx, "room")
		testOK(t, "reading the links of the room", err)
		testSame(t, "the links of the room", len(links), 2)
		testList(t, "the members the links are for, by member", []string{links[0].Member, links[1].Member}, []string{"rex", "sam"})
		rex := links[0]
		trace := linkTrace(made.Authority, "room", "rex")
		testDeep(t, "the link of rex", Link{Room: rex.Room, Member: rex.Member, URL: rex.URL, Profile: rex.Profile, Scope: rex.Scope,
			Grant: rex.Grant, Catalog: rex.Catalog, Trace: rex.Trace, Security: rex.Security, Status: rex.Status, Error: rex.Error},
			Link{Room: "room", Member: "rex", URL: testOwedURL, Profile: "work", Scope: scope, Grant: testGrantAt(soon, soon, "r1"),
				Catalog: "[]", Trace: trace, Security: LinkTLS, Status: LinkUnavailable, Error: "Not reached."})
		testTrue(t, "the route id is trace- and 32 hex digits", strings.HasPrefix(trace, "trace-") && len(trace) == 38)
		// A new grant replaces the whole link and keeps its route id
		testOK(t, "keeping a new link of rex", s.SaveLink(ctx, Link{Room: "room", Member: "rex", URL: "http://127.0.0.1:7433/p/work",
			Grant: testGrantAt(soon, soon, "r2"), Catalog: "{}"}))
		kept, ok, err := s.Link(ctx, "room", "rex")
		testOK(t, "reading the new link of rex", err)
		testTrue(t, "rex has a link", ok)
		testSame(t, "the route id of the new link", kept.Trace, trace)
		testSame(t, "how the new link reaches rex", kept.Security, LinkLoopback)
		testSame(t, "the scope of the new link", kept.Scope, "")
		testSame(t, "the status of the new link", kept.Status, LinkReady)
		testSame(t, "the error of the new link", kept.Error, "")
		_, ok, err = s.Link(ctx, "other", "rex")
		testOK(t, "reading a link of a room the store does not have", err)
		testTrue(t, "a room the store does not have has no link", !ok)
	})
	t.Run("a link reaches its member over https or over http on this computer", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testFarRoom(t, s, "room")
		for _, address := range []string{"", "http://peer.example/p/work", "ftp://peer.example/p/work", "https://user:key@peer.example/p",
			"https://peer.example/p?x=1", "https://peer.example/p#top", "https://peer.example/p w", "peer.example/p/work",
			"https://" + strings.Repeat("a", 2048)} {
			testRefused(t, "keeping a link at "+address, s.SaveLink(ctx, Link{Room: "room", Member: "rex", URL: address,
				Grant: testGrantAt(soon, soon, "r"), Catalog: "{}"}), ErrInvalid)
		}
		for _, link := range []struct {
			what string
			link Link
		}{
			{"a scope that is no digest", Link{Scope: "abc"}},
			{"a scope in upper case", Link{Scope: strings.Repeat("AB", 32)}},
			{"a profile with a space", Link{Profile: "bad profile"}},
			{"no grant", Link{Grant: "-"}},
			{"a status no link has", Link{Status: "lost"}},
			{"a catalog over the limit", Link{Catalog: strings.Repeat("c", maxCatalog+1)}},
		} {
			kept := link.link
			kept.Room, kept.Member, kept.URL = "room", "rex", testOwedURL
			kept.Grant = strings.TrimPrefix(cmp.Or(kept.Grant, testGrantAt(soon, soon, "r")), "-")
			testRefused(t, "keeping a link with "+link.what, s.SaveLink(ctx, kept), ErrInvalid)
		}
		testRefused(t, "keeping a link for a local member", s.SaveLink(ctx, Link{Room: "room", Member: "ann", URL: testOwedURL,
			Grant: testGrantAt(soon, soon, "a"), Catalog: "{}"}), ErrInvalid)
		testRefused(t, "keeping a link in a room the store does not have", s.SaveLink(ctx, Link{Room: "gone", Member: "rex",
			URL: testOwedURL, Grant: testGrantAt(soon, soon, "g"), Catalog: "{}"}), ErrNoRoom)
		_, err := s.Demote(ctx, "room", "install:elsewhere", 2)
		testOK(t, "giving the room up to another icebath", err)
		testRefused(t, "keeping a link in a room given up to another icebath", s.SaveLink(ctx, Link{Room: "room", Member: "rex",
			URL: testOwedURL, Grant: testGrantAt(soon, soon, "e"), Catalog: "{}"}), ErrAuthority)
	})
	t.Run("test_the_link_cap_refuses_only_a_new_key", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testFarRoom(t, s, "room")
		testExec(t, s, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?) INSERT INTO links (room_id, member_id, `+
			`url, grant_token, catalog, status, updated_at) SELECT 'room', 'filler-' || i, 'https://peer.example/p', 'g' || i, '{}', 'ready', `+
			`0 FROM n`, maxLinks-1)
		testOK(t, "keeping the last link within the cap", s.SaveLink(ctx, Link{Room: "room", Member: "rex", URL: testOwedURL,
			Grant: testGrantAt(soon, soon, "r1"), Catalog: "{}"}))
		err := s.SaveLink(ctx, Link{Room: "room", Member: "sam", URL: testOwedURL, Grant: testGrantAt(soon, soon, "s"), Catalog: "{}"})
		testRefused(t, "keeping a new link past the cap", err, ErrFull)
		testWords(t, "the refusal past the cap", err, "This computer keeps 512 links to room members on other icebaths at most. Disband a "+
			"room you no longer need, then try again.")
		testOK(t, "replacing a link at the cap", s.SaveLink(ctx, Link{Room: "room", Member: "rex", URL: testOwedURL,
			Grant: testGrantAt(soon, soon, "r2"), Catalog: "{}"}))
		testSame(t, "the links kept", testValue[int](t, s, `SELECT COUNT(*) FROM links`), maxLinks)
	})
	t.Run("test_link_status_updates_report_whether_the_link_exists", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testFarRoom(t, s, "room")
		testOK(t, "keeping the link of rex", s.SaveLink(ctx, Link{Room: "room", Member: "rex", URL: testOwedURL,
			Grant: testGrantAt(soon, soon, "r"), Catalog: "{}"}))
		linked, err := s.MarkLink(ctx, "room", "rex", LinkUnavailable, "Not reached.")
		testOK(t, "marking the link of rex", err)
		testTrue(t, "rex has a link", linked)
		linked, err = s.MarkLink(ctx, "room", "sam", LinkUnavailable, "Not reached.")
		testOK(t, "marking the link of sam, who has none", err)
		testTrue(t, "sam has no link", !linked)
		linked, err = s.MarkLink(ctx, "other", "rex", LinkUnavailable, "Not reached.")
		testOK(t, "marking a link in a room the store does not have", err)
		testTrue(t, "a room the store does not have has no link", !linked)
		kept, _, err := s.Link(ctx, "room", "rex")
		testOK(t, "reading the link of rex", err)
		testSame(t, "the status of rex's link", kept.Status, LinkUnavailable)
		testSame(t, "the error of rex's link", kept.Error, "Not reached.")
		// A link that stands so already keeps its update time
		testExec(t, s, `UPDATE links SET updated_at = 5 WHERE member_id = 'rex'`)
		linked, err = s.MarkLink(ctx, "room", "rex", LinkUnavailable, "Not reached.")
		testOK(t, "marking the link of rex the same way again", err)
		testTrue(t, "rex still has a link", linked)
		testSame(t, "the update time of a link that stands so already", testValue[int64](t, s, `SELECT updated_at FROM links WHERE `+
			`member_id = 'rex'`), 5)
		linked, err = s.MarkLink(ctx, "room", "rex", LinkReady, "Ignored.")
		testOK(t, "marking the link of rex ready", err)
		testTrue(t, "rex has a link once ready", linked)
		testSame(t, "the error of a ready link", testValue[string](t, s, `SELECT error FROM links WHERE member_id = 'rex'`), "")
		_, err = s.MarkLink(ctx, "room", "rex", "lost", "")
		testRefused(t, "marking a link with a status no link has", err, ErrInvalid)
	})
	t.Run("test_delete_room_links_removes_one_room_and_counts_it", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testFarRoom(t, s, "room")
		testFarRoom(t, s, "other")
		for _, kept := range [][2]string{{"room", "rex"}, {"room", "sam"}, {"other", "rex"}} {
			testOK(t, "keeping the link of "+kept[1]+" in "+kept[0], s.SaveLink(ctx, Link{Room: kept[0], Member: kept[1], URL: testOwedURL,
				Grant: testGrantAt(soon, soon, kept[0]+kept[1]), Catalog: "{}"}))
		}
		gone, err := s.DeleteLinks(ctx, "room")
		testOK(t, "deleting the links of the room", err)
		testSame(t, "the links deleted", gone, 2)
		gone, err = s.DeleteLinks(ctx, "room")
		testOK(t, "deleting the links of the room again", err)
		testSame(t, "the links deleted the second time", gone, 0)
		links, err := s.Links(ctx, "other")
		testOK(t, "reading the links of the other room", err)
		testSame(t, "the links the other room keeps", len(links), 1)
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
			testOK(t, "reading the held revokes "+what, err)
			testList(t, "the held revokes "+what, testOwed(revokes), want)
		}
		testOK(t, "keeping the long grant", save(long))
		held("after the first link")
		testOK(t, "replacing the long grant with the short one", save(short))
		held("once the long grant was replaced by one that ends sooner", long)
		testSame(t, "the address the held grant is revoked at", testValue[string](t, s, `SELECT url FROM owed`), testOwedURL)
		due, err := s.DueRevokes(ctx, 10)
		testOK(t, "reading the due revokes", err)
		testList(t, "the due revokes while the grant is held", testOwed(due), nil)
		testOK(t, "keeping the long grant again", save(long))
		held("once the held grant is the link again, as the stored grant is never held")
		testOK(t, "replacing the long grant with a longer one", save(longer))
		held("once the long grant was replaced by one that outlives it")
		for i := range owedPerMember {
			testOK(t, "owing a revoke to rex", s.OweRevoke(ctx, "room", "rex", testOwedURL, fmt.Sprintf("owed-%d", i), soon))
		}
		err = save(short)
		testRefused(t, "replacing the longer grant once rex is owed all it may be", err, ErrFull)
		testTrue(t, "a full hold is never an owed revoke refusal", !errors.Is(err, ErrOwedFull))
		kept, _, err := s.Link(ctx, "room", "rex")
		testOK(t, "reading the link of rex", err)
		testSame(t, "the grant rex keeps after the refused replacement", kept.Grant, longer)
	})
	// tests/persistence_sqlite/hosted/test_link_file_mode.py: the file that holds the grant of a link is owner only after the link is
	// kept, whatever mode it had before. Both placements are the one rooms file here (ruling 3.23)
	t.Run("test_saving_a_room_link_leaves_its_file_owner_only", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testFarRoom(t, s, "room")
		var opened []string
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if _, err := os.Stat(s.path() + suffix); err == nil {
				testOK(t, "letting every user read rooms.db"+suffix, os.Chmod(s.path()+suffix, 0o644))
				opened = append(opened, suffix)
			}
		}
		testTrue(t, "the rooms file was there to be opened to every user", slices.Contains(opened, ""))
		testOK(t, "keeping the link of rex", s.SaveLink(ctx, Link{Room: "room", Member: "rex", URL: testOwedURL,
			Grant: testGrantAt(soon, soon, "r"), Catalog: "[]"}))
		if runtime.GOOS != "windows" {
			for _, suffix := range opened {
				info, err := os.Stat(s.path() + suffix)
				testOK(t, "reading the mode of rooms.db"+suffix, err)
				testSame(t, "who may read rooms.db"+suffix+" once a link was kept", info.Mode().Perm(), os.FileMode(0o600))
			}
		}
	})
	// test_room_links_upsert_by_room_and_member_and_list_in_key_order: the grant is not in what a link prints, as it is not in its repr
	t.Run("a printed link or owed revoke never shows its grant", func(t *testing.T) {
		grant := "secret-grant"
		kept := Link{Room: "room", Member: "rex", URL: testOwedURL, Grant: grant, Catalog: "[]", Status: LinkReady}
		owed := Owed{Room: "room", Member: "rex", Digest: GrantDigest(grant), URL: testOwedURL, Grant: grant}
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%d", "%x", "%X", "%40v"} {
			for _, printed := range []string{fmt.Sprintf(verb, kept), fmt.Sprintf(verb, &kept), fmt.Sprintf(verb, []Link{kept}),
				fmt.Sprintf(verb, map[string]Link{"rex": kept}), fmt.Sprintf(verb, owed), fmt.Sprintf(verb, []Owed{owed})} {
				if strings.Contains(printed, grant) || strings.Contains(strings.ToLower(printed), hex.EncodeToString([]byte(grant))) {
					t.Errorf("printing a link or an owed revoke with %s: expected no grant in it, got %s", verb, printed)
				}
			}
		}
		testTrue(t, "a printed link names the digest of its grant", strings.Contains(fmt.Sprintf("%v", kept), "sha256:"+GrantDigest(grant)))
		testTrue(t, "a printed link names where it reaches", strings.Contains(fmt.Sprintf("%+v", kept), "URL:"+testOwedURL))
		testTrue(t, "a link printed with its type names the type", strings.HasPrefix(fmt.Sprintf("%#v", kept), "room.Link{"))
		testTrue(t, "an owed revoke printed with its type names the type", strings.HasPrefix(fmt.Sprintf("%#v", owed), "room.Owed{"))
		testSame(t, "the grant the printed link still holds", kept.Grant, grant)
		testSame(t, "a link without a grant prints none", strings.Contains(fmt.Sprintf("%v", Link{Room: "room"}), "sha256:"), false)
	})
}

// A try at a reply has one receipt, which names one run in one session, and goes only while it names the run its member's icebath does
// not hold. Each subtest that ports an upstream case carries the upstream test name from
// tests/contracts/gateway/test_hosted_room_peers_contract.py
func TestRemoteRunReceipts(t *testing.T) {
	receipt := Receipt{Room: "room", Task: "task-1", Generation: 1, Member: "rex", Authority: "install:home", Epoch: 1,
		Installation: "install:peer", Profile: "work", Run: "run-1", Session: "sess-1"}
	t.Run("test_a_receipt_binds_one_attempt_and_replays_only_identically", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testFarRoom(t, s, "room")
		_, ok, err := s.Receipt(ctx, "room", "task-1", 1)
		testOK(t, "reading a receipt never kept", err)
		testTrue(t, "a try never noted has no receipt", !ok)
		kept, err := s.SaveReceipt(ctx, receipt)
		testOK(t, "keeping the receipt", err)
		testTrue(t, "a new receipt was first kept when it was last reported", kept.Created.Equal(kept.Updated) && !kept.Created.IsZero())
		stored, ok, err := s.Receipt(ctx, "room", "task-1", 1)
		testOK(t, "reading the receipt", err)
		testTrue(t, "the try has its receipt", ok)
		testDeep(t, "the receipt as it is kept", stored, kept)
		testExec(t, s, `UPDATE receipts SET updated_at = 5, created_at = 5`)
		again, err := s.SaveReceipt(ctx, receipt)
		testOK(t, "keeping the same receipt again", err)
		testSame(t, "when the repeated receipt was first kept", again.Created.UnixMilli(), int64(5))
		testTrue(t, "a repeat moves the time the run was last reported", again.Updated.UnixMilli() > 5)
		testSame(t, "the update time kept", testValue[int64](t, s, `SELECT updated_at FROM receipts`), again.Updated.UnixMilli())
		for _, change := range []struct {
			what string
			edit func(*Receipt)
		}{
			{"another run", func(r *Receipt) { r.Run = "run-2" }},
			{"another session", func(r *Receipt) { r.Session = "sess-2" }},
			{"no session", func(r *Receipt) { r.Session = "" }},
			{"another member", func(r *Receipt) { r.Member = "sam" }},
			{"another epoch", func(r *Receipt) { r.Epoch = 2 }},
			{"another member icebath", func(r *Receipt) { r.Installation = "install:other" }},
		} {
			changed := receipt
			change.edit(&changed)
			_, err := s.SaveReceipt(ctx, changed)
			testRefused(t, "keeping a receipt for the try with "+change.what, err, ErrTaskTaken)
		}
		testSame(t, "the update time after the refused receipts", testValue[int64](t, s, `SELECT updated_at FROM receipts`),
			again.Updated.UnixMilli())
		retry := receipt
		retry.Generation, retry.Run = 2, "run-2"
		kept, err = s.SaveReceipt(ctx, retry)
		testOK(t, "keeping the receipt of the next try", err)
		testSame(t, "the run of the next try", kept.Run, "run-2")
		bad := receipt
		bad.Session = "bad session"
		_, err = s.SaveReceipt(ctx, bad)
		testRefused(t, "keeping a receipt with a session id that is not well formed", err, ErrInvalid)
	})
	t.Run("test_a_receipt_drops_only_while_it_names_the_run", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testFarRoom(t, s, "room")
		_, err := s.SaveReceipt(ctx, receipt)
		testOK(t, "keeping the receipt", err)
		other := receipt
		other.Run = "run-2"
		dropped, err := s.DropReceipt(ctx, other)
		testOK(t, "dropping the receipt for another run", err)
		testTrue(t, "a receipt that names another run stays", !dropped)
		// The receipt goes only for its whole identity, as upstream deletes by the remote run identity and the run
		for _, change := range []struct {
			what string
			edit func(*Receipt)
		}{
			{"another member", func(r *Receipt) { r.Member = "sam" }},
			{"another host", func(r *Receipt) { r.Authority = "install:other" }},
			{"another epoch", func(r *Receipt) { r.Epoch = 2 }},
			{"another member icebath", func(r *Receipt) { r.Installation = "install:other" }},
			{"another member profile", func(r *Receipt) { r.Profile = "home" }},
			{"another try", func(r *Receipt) { r.Generation = 2 }},
			{"another reply", func(r *Receipt) { r.Task = "task-2" }},
		} {
			changed := receipt
			change.edit(&changed)
			dropped, err := s.DropReceipt(ctx, changed)
			testOK(t, "dropping the receipt with "+change.what, err)
			testTrue(t, "a receipt asked to drop with "+change.what+" stays", !dropped)
		}
		_, ok, err := s.Receipt(ctx, "room", "task-1", 1)
		testOK(t, "reading the receipt", err)
		testTrue(t, "the receipt is still kept", ok)
		dropped, err = s.DropReceipt(ctx, receipt)
		testOK(t, "dropping the receipt for its run", err)
		testTrue(t, "the receipt that names the run goes", dropped)
		_, ok, err = s.Receipt(ctx, "room", "task-1", 1)
		testOK(t, "reading the dropped receipt", err)
		testTrue(t, "the dropped receipt is gone", !ok)
		dropped, err = s.DropReceipt(ctx, receipt)
		testOK(t, "dropping the receipt again", err)
		testTrue(t, "a receipt dropped before is not dropped again", !dropped)
	})
	// tests/gateway/test_room_work_receipt_capture.py
	t.Run("test_remote_receipt_is_captured_without_another_driver_transition", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testFarRoom(t, s, "far")
		said := testSay(t, s, made, "m1", "Hello.")
		task := testAdmit(t, s, 1, "rex", said)
		before, ok, err := s.Evidence(ctx, "far")
		testOK(t, "reading the work record once rex's reply was queued", err)
		testTrue(t, "the room keeps a work record", ok)
		testSame(t, "the remote runs the record lists before a receipt", len(before.Runs), 0)
		kept := Receipt{Room: "far", Task: task.Task, Generation: 1, Member: "rex", Authority: made.Authority, Epoch: made.Epoch,
			Installation: "install:peer", Profile: "work", Run: "run-1", Session: "sess-1"}
		_, err = s.SaveReceipt(ctx, kept)
		testOK(t, "keeping the receipt of rex's run", err)
		after, _, err := s.Evidence(ctx, "far")
		testOK(t, "reading the work record once the receipt was kept", err)
		testDeep(t, "the remote runs the record lists once the receipt was kept", after.Runs, []EvidenceRun{{Task: task.Task, Generation: 1,
			Member: "rex", Installation: "install:peer", Profile: "work", Run: "run-1", Authority: made.Authority, Epoch: made.Epoch,
			Session: "sess-1"}})
		testSame(t, "the revision of the record once the receipt was kept", after.Revision, before.Revision+1)
		testSame(t, "the replies the record lists once the receipt was kept", len(after.Tasks), 1)
		_, err = s.SaveReceipt(ctx, kept)
		testOK(t, "keeping the same receipt again", err)
		again, _, err := s.Evidence(ctx, "far")
		testOK(t, "reading the work record once the receipt was kept again", err)
		testSame(t, "the revision of the record once the same receipt was kept again", again.Revision, after.Revision)
		dropped, err := s.DropReceipt(ctx, kept)
		testOK(t, "dropping the receipt", err)
		testTrue(t, "the receipt went", dropped)
		gone, _, err := s.Evidence(ctx, "far")
		testOK(t, "reading the work record once the receipt went", err)
		testSame(t, "the remote runs the record lists once the receipt went", len(gone.Runs), 0)
		testSame(t, "the revision of the record once the receipt went", gone.Revision, after.Revision+1)
	})
	t.Run("a receipt belongs to a room the store keeps", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		_, err := s.SaveReceipt(ctx, receipt)
		testRefused(t, "keeping a receipt for a room the store has no row for", err, ErrNoRoom)
		made := testFarRoom(t, s, "room")
		_, err = s.Disband(ctx, made.Binding())
		testOK(t, "disbanding the room", err)
		_, err = s.SaveReceipt(ctx, receipt)
		testOK(t, "keeping a receipt for the disbanded room", err)
		testExec(t, s, `UPDATE rooms SET disbanded_at = 1 WHERE id = 'room'`)
		_, err = s.Prune(ctx)
		testOK(t, "removing the room past its time", err)
		_, ok, err := s.Receipt(ctx, "room", "task-1", 1)
		testOK(t, "reading the receipt of the removed room", err)
		testTrue(t, "the receipt went with the room", !ok)
		_, err = s.SaveReceipt(ctx, receipt)
		testRefused(t, "keeping a receipt for a room whose log was removed", err, ErrExpired)
	})
}

// The probe of a seat reservation answers without making, reshaping or waiting on the rooms file. Each subtest that ports an upstream case
// carries the upstream test name from tests/contracts/gateway/test_hosted_room_peers_contract.py
func TestProbeGuest(t *testing.T) {
	t.Run("test_a_reservation_makes_its_grant_current_until_it_expires", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		held, err := s.ProbeGuest(ctx, "room", "p1")
		testOK(t, "probing a rooms file never opened", err)
		testTrue(t, "a rooms file never opened holds no reservation", !held)
		_, err = os.Stat(s.path())
		testTrue(t, "the probe makes no rooms file", errors.Is(err, fs.ErrNotExist))
		guest := Guest{Room: "room", Member: "m1", Profile: "p1", Home: "install:home", Authority: "install:home", Epoch: 1,
			Expires: time.Now().Add(time.Hour)}
		testOK(t, "reserving the seat", s.Reserve(ctx, guest))
		held, err = s.ProbeGuest(ctx, "room", "p1")
		testOK(t, "probing the reserved seat", err)
		testTrue(t, "the reserved seat is held", held)
		held, err = s.ProbeGuest(ctx, "room", "p2")
		testOK(t, "probing a profile with no seat", err)
		testTrue(t, "a profile with no seat holds none", !held)
		testOK(t, "revoking the seat", s.Revoke(ctx, GrantDigest("scope-1"), guest, time.Now().Add(time.Hour)))
		held, err = s.ProbeGuest(ctx, "room", "p1")
		testOK(t, "probing the revoked seat", err)
		testTrue(t, "a revoked seat is not held", !held)
		testOK(t, "reserving the seat again", s.Reserve(ctx, guest))
		testExec(t, s, `UPDATE guests SET expires_at = ?`, testPast())
		held, err = s.ProbeGuest(ctx, "room", "p1")
		testOK(t, "probing the seat once it ran out", err)
		testTrue(t, "a seat that ran out is not held", !held)
	})
	t.Run("a rooms file without the reservations holds none, and one a writer locks refuses the probe", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testOK(t, "making the rooms folder", os.MkdirAll(s.Folder(), 0o700))
		holder, err := sql.Open("sqlite", s.path())
		testOK(t, "opening the rooms file from another connection", err)
		t.Cleanup(func() { holder.Close() })
		_, err = holder.ExecContext(ctx, `CREATE TABLE unrelated (id INTEGER PRIMARY KEY)`)
		testOK(t, "making a rooms file without the reservations table", err)
		held, err := s.ProbeGuest(ctx, "room", "p1")
		testOK(t, "probing a file without the reservations table", err)
		testTrue(t, "a file without the reservations table holds no seat", !held)
		var shaped int
		testOK(t, "counting the tables of the file", holder.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table'`).
			Scan(&shaped))
		testSame(t, "the tables of a file the probe read", shaped, 1)
		_, err = holder.ExecContext(ctx, `CREATE TABLE guests (room_id TEXT NOT NULL, member_id TEXT NOT NULL, profile TEXT NOT NULL, `+
			`expires_at INTEGER NOT NULL, revoked_at INTEGER)`)
		testOK(t, "adding the reservations table", err)
		_, err = holder.ExecContext(ctx, `INSERT INTO guests (room_id, member_id, profile, expires_at) VALUES ('room', 'm1', 'p1', ?)`,
			time.Now().Add(time.Hour).UnixMilli())
		testOK(t, "adding a live reservation", err)
		conn, err := holder.Conn(ctx)
		testOK(t, "pinning a connection for the lock", err)
		t.Cleanup(func() { conn.Close() })
		// The file keeps a delete journal, so an exclusive write lock keeps every reader out until it is released
		_, err = conn.ExecContext(ctx, `BEGIN EXCLUSIVE`)
		testOK(t, "taking the exclusive write lock", err)
		_, err = s.ProbeGuest(ctx, "room", "p1")
		testRefused(t, "probing a seat while a writer locks the file", err, ErrProbe)
		testWords(t, "the seat probe refusal", err, "Room seat reservations can't be checked right now. Try again in a moment.")
		_, err = conn.ExecContext(ctx, `ROLLBACK`)
		testOK(t, "releasing the write lock", err)
		held, err = s.ProbeGuest(ctx, "room", "p1")
		testOK(t, "probing the seat after the lock was released", err)
		testTrue(t, "the seat probe answers once the lock is released", held)
	})
}

// testHolds reports whether the store holds the seat now as the guest names it
func testHolds(t *testing.T, s *Store, guest Guest) bool {
	t.Helper()
	held, err := s.Holds(t.Context(), guest)
	testOK(t, "asking whether the seat of "+guest.Member+" for "+guest.Profile+" is held", err)
	return held
}

// testRevoked reports whether a grant of the scope issued at the time, in milliseconds since 1970, was revoked since
func testRevoked(t *testing.T, s *Store, scope string, issued int64) bool {
	t.Helper()
	revoked, err := s.Revoked(t.Context(), scope, time.UnixMilli(issued))
	testOK(t, "asking whether a grant of the scope was revoked", err)
	return revoked
}

// A seat reservation makes its grant current until it runs out or is revoked, a newer host outranks an older one, and the member's own
// seat outranks a stale claim even once that seat was revoked. Each subtest that ports an upstream case carries the upstream test name
// from tests/contracts/gateway/test_hosted_room_peers_contract.py
func TestSeatReservations(t *testing.T) {
	claims := Guest{Room: "room", Member: "m1", Profile: "p1", Home: "install:home", Authority: "install:gw", Epoch: 1}
	t.Run("test_a_reservation_makes_its_grant_current_until_it_expires", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		ending := claims
		ending.Expires = time.Now()
		testRefused(t, "reserving a seat that runs out now", s.Reserve(ctx, ending), ErrInvalid)
		guest := claims
		guest.Expires = time.Now().Add(time.Hour)
		testOK(t, "reserving the seat", s.Reserve(ctx, guest))
		testTrue(t, "the reserved seat is held", testHolds(t, s, guest))
		newer := guest
		newer.Epoch = 2
		testTrue(t, "the seat is not held for another epoch", !testHolds(t, s, newer))
		// Another store of the same folder, as another run of icebath on this computer opens it, reads the same seat
		other := New(s.config, s.host)
		t.Cleanup(func() { other.Close() })
		testTrue(t, "the seat is held for another store of the folder", testHolds(t, other, guest))
		held, err := other.ProbeGuest(ctx, "room", "p1")
		testOK(t, "probing the seat from another store of the folder", err)
		testTrue(t, "the probe from another store of the folder finds the seat", held)
		// A renewal keeps the later time the seat runs out
		stored := testValue[int64](t, s, `SELECT expires_at FROM guests`)
		sooner := guest
		sooner.Expires = time.Now().Add(time.Minute)
		testOK(t, "reserving the seat again until sooner", s.Reserve(ctx, sooner))
		testSame(t, "when the renewed seat runs out", testValue[int64](t, s, `SELECT expires_at FROM guests`), stored)
		testTrue(t, "the renewed seat is held", testHolds(t, s, guest))
		testExec(t, s, `UPDATE guests SET expires_at = ?`, testPast())
		testTrue(t, "a seat that ran out is not held", !testHolds(t, s, guest))
	})
	t.Run("test_a_newer_authority_outranks_and_revokes_older_reservations", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		later := time.Now().Add(time.Hour)
		first := claims
		first.Expires = later
		testOK(t, "reserving the seat of m1", s.Reserve(ctx, first))
		rival := first
		rival.Member, rival.Authority = "m2", "install:gw-2"
		err := s.Reserve(ctx, rival)
		testRefused(t, "reserving the seat at the same epoch under another host", err, ErrReauthorize)
		testRefused(t, "reserving the seat at the same epoch under another host, as a grant refusal", err, ErrGrant)
		testSame(t, "the seats kept after the refused reservation", testValue[int](t, s, `SELECT COUNT(*) FROM guests`), 1)
		newer := rival
		newer.Epoch = 2
		testOK(t, "reserving the seat at a newer epoch", s.Reserve(ctx, newer))
		testTrue(t, "the seat of the newer epoch is held", testHolds(t, s, newer))
		testTrue(t, "the seat of the older epoch is revoked", !testHolds(t, s, first))
		// The member's own seat outranks a stale claim even after it was revoked
		testOK(t, "revoking the seat of the newer epoch", s.Revoke(ctx, GrantDigest("newer"), newer, later))
		testTrue(t, "the revoked seat is not held", !testHolds(t, s, newer))
		stale := newer
		stale.Epoch, stale.Authority = 1, "install:gw"
		testRefused(t, "reserving the revoked seat again for the older epoch", s.Reserve(ctx, stale), ErrReauthorize)
		testTrue(t, "the stale claim holds no seat", !testHolds(t, s, stale))
		testSame(t, "the host the seat of m2 stays reserved for", testValue[string](t, s, `SELECT authority FROM guests WHERE `+
			`member_id = 'm2'`), "install:gw-2")
		testSame(t, "the epoch the seat of m2 stays reserved at", testValue[int64](t, s, `SELECT epoch FROM guests WHERE member_id = 'm2'`),
			2)
		testTrue(t, "the seat of m2 stays revoked", testValue[bool](t, s, `SELECT revoked_at IS NOT NULL FROM guests WHERE member_id = `+
			`'m2'`))
		// The revoked seat of another member outranks nobody
		third := first
		third.Member = "m3"
		testOK(t, "reserving the seat of m3 at the older epoch", s.Reserve(ctx, third))
		testTrue(t, "the seat of m3 is held", testHolds(t, s, third))
		elsewhere := first
		elsewhere.Member, elsewhere.Profile = "m4", "p2"
		testOK(t, "reserving the seat of another profile", s.Reserve(ctx, elsewhere))
		testTrue(t, "the seat of another profile is held", testHolds(t, s, elsewhere))
	})
	t.Run("test_revoking_a_scope_revokes_its_reservation_and_a_new_reservation_restores_it", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		guest := claims
		guest.Expires = time.Now().Add(time.Hour)
		testOK(t, "reserving the seat", s.Reserve(ctx, guest))
		testOK(t, "revoking the scope of the seat", s.Revoke(ctx, GrantDigest("scope-1"), guest, guest.Expires))
		testTrue(t, "the revoked seat is not held", !testHolds(t, s, guest))
		held, err := s.ProbeGuest(ctx, "room", "p1")
		testOK(t, "probing the revoked seat", err)
		testTrue(t, "the probe finds no revoked seat", !held)
		testOK(t, "reserving the seat again", s.Reserve(ctx, guest))
		testTrue(t, "the seat reserved again is held", testHolds(t, s, guest))
	})
	// reserve_peer_room refuses a reservation that does not run out in the future before its write begins
	t.Run("a reservation that runs out by now is refused without waiting for the rooms writer", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		release := testPeerWriter(t, s)
		ending := claims
		ending.Expires = time.Now().Add(-time.Second)
		testRefused(t, "reserving a seat that ran out while another icebath holds the rooms writer", s.Reserve(ctx, ending), ErrInvalid)
		release()
		testSame(t, "the seats kept", testValue[int](t, s, `SELECT COUNT(*) FROM guests`), 0)
	})
}

// A revocation refuses the grants of its scope issued up to when it was written until it expires, keeps the later of its times, writes
// nothing once its time is past, and refuses a scope that is no seat scope. Each subtest that ports an upstream case carries the
// upstream test name from tests/contracts/gateway/test_hosted_room_peers_contract.py
func TestGrantRevocations(t *testing.T) {
	guest := Guest{Room: "room", Member: "m1", Profile: "p1", Home: "install:home", Authority: "install:gw", Epoch: 1}
	scope := GrantDigest("scope-1")
	t.Run("test_a_revoked_scope_refuses_grants_issued_before_the_revocation_until_it_expires", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testOK(t, "revoking the scope", s.Revoke(ctx, scope, guest, time.Now().Add(time.Hour)))
		before := testValue[int64](t, s, `SELECT before_at FROM revoked WHERE scope = ?`, scope)
		testTrue(t, "a grant issued before the revocation is revoked", testRevoked(t, s, scope, before-10))
		testTrue(t, "a grant issued as the revocation was written is revoked", testRevoked(t, s, scope, before))
		testTrue(t, "a grant issued after the revocation is not revoked", !testRevoked(t, s, scope, before+1))
		testTrue(t, "a grant of another scope is not revoked", !testRevoked(t, s, GrantDigest("scope-2"), before-10))
		// Another store of the same folder, as another run of icebath on this computer opens it, reads the same revocation
		other := New(s.config, s.host)
		t.Cleanup(func() { other.Close() })
		testTrue(t, "another store of the folder reads the revocation", testRevoked(t, other, scope, before-10))
		testExec(t, s, `UPDATE revoked SET expires_at = ?`, testPast())
		testTrue(t, "an expired revocation revokes nothing", !testRevoked(t, s, scope, before-10))
	})
	t.Run("test_revocations_only_grow_and_an_expired_one_writes_nothing", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testOK(t, "revoking the scope for two hours", s.Revoke(ctx, scope, guest, time.Now().Add(2*time.Hour)))
		expires := testValue[int64](t, s, `SELECT expires_at FROM revoked WHERE scope = ?`, scope)
		// A revoke time ahead of the next revocation, as one written by a run of icebath whose clock is ahead
		ahead := time.Now().Add(time.Hour).UnixMilli()
		testExec(t, s, `UPDATE revoked SET before_at = ?`, ahead)
		testExec(t, s, `INSERT INTO revoked (scope, before_at, expires_at) VALUES (?, 1, ?)`, GrantDigest("spent"), testPast())
		testOK(t, "revoking the scope again for one hour", s.Revoke(ctx, scope, guest, time.Now().Add(time.Hour)))
		testSame(t, "the revoke time kept", testValue[int64](t, s, `SELECT before_at FROM revoked WHERE scope = ?`, scope), ahead)
		testSame(t, "the expiry kept", testValue[int64](t, s, `SELECT expires_at FROM revoked WHERE scope = ?`, scope), expires)
		testSame(t, "the expired revocations left", testValue[int](t, s, `SELECT COUNT(*) FROM revoked WHERE scope = ?`,
			GrantDigest("spent")), 0)
		testOK(t, "revoking the scope until a time already past", s.Revoke(ctx, scope, guest, time.Now().Add(-time.Second)))
		testSame(t, "the revoke time after a revocation whose time is past", testValue[int64](t, s, `SELECT before_at FROM revoked WHERE `+
			`scope = ?`, scope), ahead)
		testOK(t, "revoking another scope until a time already past", s.Revoke(ctx, GrantDigest("scope-2"), guest,
			time.Now().Add(-time.Second)))
		testSame(t, "the revocations kept", testValue[int](t, s, `SELECT COUNT(*) FROM revoked`), 1)
	})
	t.Run("test_an_incomplete_grant_scope_is_refused", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		later := time.Now().Add(time.Hour)
		for _, bad := range []struct{ what, scope string }{
			{"no scope", ""},
			{"a scope that is no digest", "scope-1"},
			{"a scope in upper case", strings.ToUpper(scope)},
			{"a scope one digit short", scope[1:]},
		} {
			testRefused(t, "revoking "+bad.what, s.Revoke(ctx, bad.scope, guest, later), ErrInvalid)
			_, err := s.Revoked(ctx, bad.scope, time.Now())
			testRefused(t, "asking whether "+bad.what+" was revoked", err, ErrInvalid)
		}
		homeless := guest
		homeless.Home = ""
		testRefused(t, "revoking the scope of a seat with no home", s.Revoke(ctx, scope, homeless, later), ErrInvalid)
		testSame(t, "the revocations written", testValue[int](t, s, `SELECT COUNT(*) FROM revoked`), 0)
	})
	// revoke_room_grant_scope returns before its write begins when the revocation's time is already past
	t.Run("a revocation whose time is past takes no write lock", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		release := testPeerWriter(t, s)
		testOK(t, "revoking until a time already past while another icebath holds the rooms writer", s.Revoke(ctx, scope, guest,
			time.Now().Add(-time.Second)))
		release()
		testSame(t, "the revocations written", testValue[int](t, s, `SELECT COUNT(*) FROM revoked`), 0)
	})
}
