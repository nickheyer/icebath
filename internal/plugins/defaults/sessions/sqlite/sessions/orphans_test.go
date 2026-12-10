package sessions

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// orphanDay is one day in seconds, and orphanAge the age the never active tests prune at
const (
	orphanDay = 86400.0
	orphanAge = 30 * 24 * time.Hour
)

// orphanRow adds a session of the chat app chatapp in the default profile, started at 100, with the columns given by name over those. A
// nil value stores NULL
func orphanRow(t *testing.T, st *store, id string, columns map[string]any) {
	t.Helper()
	names := []string{"id", "profile", "source", "surface", "started_at"}
	values := []any{id, "default", "chatapp", "chatapp", 100.0}
	for _, name := range slices.Sorted(maps.Keys(columns)) {
		if i := slices.Index(names, name); i >= 0 {
			values[i] = columns[name]
			continue
		}
		names, values = append(names, name), append(values, columns[name])
	}
	fencedExec(t, st, `INSERT INTO sessions (`+strings.Join(names, ", ")+`) VALUES (`+marks(len(names))+`)`, values...)
}

// orphanMessage stores a message of the session at the time
func orphanMessage(t *testing.T, st *store, session string, at float64) {
	t.Helper()
	fencedExec(t, st, `INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES (?, 'user', 'hi', ?,
		lower(hex(randomblob(8))))`, session, at)
}

// orphanIncident builds the incident upstream's repair was made for: the keyed session stale of chat 7 fell quiet at 5000 after four
// messages, ended idle, and the unkeyed session live of the same user started a minute later and holds the chat since, with six messages
// up to 9000
func orphanIncident(t *testing.T) (*store, routing) {
	t.Helper()
	st, _ := openTestStore(t, t.TempDir())
	orphanRow(t, st, "stale", map[string]any{"session_key": "agent:main:chatapp:dm:7", "chat_id": "7", "chat_type": "dm", "user_id": "u7",
		"origin_json": `{"platform":"chatapp","chat_id":"7"}`, "display_name": "Donor", "started_at": 1000.0, "last_activity_at": 5000.0,
		"ended_at": 5000.0, "end_reason": sessions.EndIdle})
	for range 4 {
		orphanMessage(t, st, "stale", 5000)
	}
	orphanRow(t, st, "live", map[string]any{"user_id": "u7", "started_at": 5060.0, "last_activity_at": 9000.0})
	for range 6 {
		orphanMessage(t, st, "live", 9000)
	}
	return st, routing{st}
}

// orphansOf reads the orphans of the profile with the gap and fails the test when the read fails
func orphansOf(t *testing.T, r routing, profile string, gap time.Duration) []sessions.Orphan {
	t.Helper()
	found, err := r.Orphans(t.Context(), profile, gap)
	if err != nil {
		t.Fatalf("Orphans(%q, %s): %v", profile, gap, err)
	}
	return found
}

// orphanIs fails the test unless the orphan record is want, its times compared as instants
func orphanIs(t *testing.T, got, want sessions.Orphan) {
	t.Helper()
	times := got.Started.Equal(want.Started) && got.Active.Equal(want.Active)
	got.Started, got.Active, want.Started, want.Active = time.Time{}, time.Time{}, time.Time{}, time.Time{}
	if !times || got != want {
		t.Fatalf("the orphan reads %+v, want %+v", got, want)
	}
}

// orphanColumns returns the session key, chat, chat kind, thread, user, origin, display name, parent and end reason of the session, each
// empty when it is not stored, and whether the session ended
func orphanColumns(t *testing.T, st *store, id string) string {
	t.Helper()
	return fencedText(t, st, `SELECT COALESCE(session_key, '') || '|' || COALESCE(chat_id, '') || '|' || COALESCE(chat_type, '') || '|' ||
		COALESCE(thread_id, '') || '|' || COALESCE(user_id, '') || '|' || COALESCE(origin_json, '') || '|' || COALESCE(display_name, '') || '|' ||
		COALESCE(parent_session_id, '') || '|' || COALESCE(end_reason, '') || '|' || CASE WHEN ended_at IS NULL THEN 'open' ELSE 'ended' END
		FROM sessions WHERE id = ?`, id)
}

// The unkeyed session that continued a chat names the keyed session that fell quiet within the window of its start as its donor, with its
// session key, its count of stored messages and its most recent time. A session without messages is no orphan, and a subagent session
// is none either. The window is the gap as given: a narrower window names no donor and tells why in its seconds, a window of zero admits
// only a donor that fell quiet at the orphan's start, and a negative one admits none (upstream
// test_incident_orphan_is_adoptable_by_contiguity, test_sessions_without_messages_are_not_reported,
// test_delegate_children_are_not_orphans, test_orphan_report_by_contiguity_window)
func TestOrphansNameTheDonorTheyContinued(t *testing.T) {
	t.Parallel()
	st, r := orphanIncident(t)
	orphanRow(t, st, "silent", map[string]any{"started_at": 5070.0})
	orphanRow(t, st, "helper", map[string]any{"relation": sessions.RelationSubagent, "parent_session_id": "stale", "started_at": 5080.0})
	orphanMessage(t, st, "helper", 5080)
	want := sessions.Orphan{ID: "live", Surface: "chatapp", Messages: 6, Started: fromSeconds(5060), Active: fromSeconds(9000),
		Donor: "stale", Key: "agent:main:chatapp:dm:7", Evidence: sessions.EvidenceContiguity, Adoptable: true}
	found := orphansOf(t, r, "", sessions.OrphanGap)
	if len(found) != 1 {
		t.Fatalf("Orphans with the default gap found %+v, want the live session alone", found)
	}
	orphanIs(t, found[0], want)
	for gap, seconds := range map[time.Duration]string{30 * time.Second: "30s", 0: "0s", -time.Second: "-1s"} {
		found := orphansOf(t, r, "", gap)
		if len(found) != 1 {
			t.Fatalf("Orphans with the gap %s found %+v", gap, found)
		}
		orphanIs(t, found[0], sessions.Orphan{ID: "live", Surface: "chatapp", Messages: 6, Started: fromSeconds(5060), Active: fromSeconds(9000),
			Reason: "no keyed session of this chat app fell quiet within " + seconds + " of this session's start"})
	}
	// A window of zero admits the donor that fell quiet at the very start of the orphan
	fencedExec(t, st, `UPDATE sessions SET last_activity_at = 5060 WHERE id = 'stale'`)
	fencedExec(t, st, `UPDATE messages SET timestamp = 5060 WHERE session_id = 'stale'`)
	if found := orphansOf(t, r, "", 0); len(found) != 1 || found[0].Donor != "stale" || !found[0].Adoptable {
		t.Fatalf("Orphans with a window of zero found %+v, want the donor that fell quiet at the start", found)
	}
	// The report writes nothing
	if got := orphanColumns(t, st, "live"); got != "||||u7|||||open" {
		t.Fatalf("the report changed the orphan to %q", got)
	}
}

// A recorded parent names the donor whatever time lies between the two, and a parent that is not keyed on the orphan's chat app names
// none, without a fall back to the window even with a keyed session right before the orphan (upstream
// test_parent_link_is_used_without_a_time_window, test_orphan_with_an_unkeyed_or_missing_parent_is_not_adoptable)
func TestOrphansFollowTheParentLink(t *testing.T) {
	t.Parallel()
	st, r := orphanIncident(t)
	fencedExec(t, st, `UPDATE sessions SET last_activity_at = 200, ended_at = 200 WHERE id = 'stale'`)
	fencedExec(t, st, `UPDATE messages SET timestamp = 200 WHERE session_id = 'stale'`)
	fencedExec(t, st, `UPDATE sessions SET parent_session_id = 'stale' WHERE id = 'live'`)
	found := orphansOf(t, r, "", 0)
	if len(found) != 1 {
		t.Fatalf("Orphans found %+v", found)
	}
	orphanIs(t, found[0], sessions.Orphan{ID: "live", Surface: "chatapp", Messages: 6, Started: fromSeconds(5060), Active: fromSeconds(9000),
		Donor: "stale", Key: "agent:main:chatapp:dm:7", Evidence: sessions.EvidenceLineage, Adoptable: true})
	orphanRow(t, st, "near", map[string]any{"session_key": "agent:main:chatapp:dm:8", "last_activity_at": 5050.0})
	orphanRow(t, st, "unkeyed-parent", map[string]any{"started_at": 50.0})
	fencedExec(t, st, `UPDATE sessions SET parent_session_id = 'unkeyed-parent' WHERE id = 'live'`)
	found = orphansOf(t, r, "", 0)
	if len(found) != 1 {
		t.Fatalf("Orphans found %+v", found)
	}
	orphanIs(t, found[0], sessions.Orphan{ID: "live", Surface: "chatapp", Messages: 6, Started: fromSeconds(5060), Active: fromSeconds(9000),
		Reason: "the parent session carries no chat identity of this chat app"})
}

// Two keyed sessions that fell quiet in the window are ambiguous and name no donor, two unkeyed sessions that name one donor both keep it
// named and are both left unadoptable, and the records come oldest started first. A keyed session of another chat app is no donor
// (upstream test_two_predecessors_in_the_window_fail_closed, test_two_orphans_claiming_one_predecessor_fail_closed,
// test_a_predecessor_of_another_platform_is_not_a_donor, test_orphans_claiming_one_donor_are_all_demoted_and_reports_are_oldest_first)
func TestOrphansFailClosedOnAmbiguity(t *testing.T) {
	t.Parallel()
	st, r := orphanIncident(t)
	orphanRow(t, st, "second", map[string]any{"user_id": "u7", "started_at": 5090.0, "last_activity_at": 8000.0})
	orphanMessage(t, st, "second", 8000)
	found := orphansOf(t, r, "", sessions.OrphanGap)
	if len(found) != 2 {
		t.Fatalf("Orphans found %+v", found)
	}
	for i, id := range []string{"live", "second"} {
		if found[i].ID != id || found[i].Donor != "stale" || found[i].Evidence != sessions.EvidenceContiguity || found[i].Adoptable ||
			found[i].Reason != "ambiguous: more than one unkeyed session claims this donor" {
			t.Fatalf("the orphan %d reads %+v, want %s naming the contested donor", i, found[i], id)
		}
	}
	fencedExec(t, st, `DELETE FROM messages WHERE session_id = 'second'`)
	orphanRow(t, st, "other-chat", map[string]any{"session_key": "agent:main:chatapp:dm:9", "last_activity_at": 5010.0})
	found = orphansOf(t, r, "", sessions.OrphanGap)
	if len(found) != 1 {
		t.Fatalf("Orphans found %+v", found)
	}
	orphanIs(t, found[0], sessions.Orphan{ID: "live", Surface: "chatapp", Messages: 6, Started: fromSeconds(5060), Active: fromSeconds(9000),
		Reason: "ambiguous: more than one keyed session matches this window"})
	fencedExec(t, st, `DELETE FROM sessions WHERE id = 'other-chat'`)
	fencedExec(t, st, `UPDATE sessions SET surface = 'otherapp' WHERE id = 'stale'`)
	found = orphansOf(t, r, "", sessions.OrphanGap)
	if len(found) != 1 || found[0].Donor != "" || found[0].Adoptable || !strings.HasPrefix(found[0].Reason, "no keyed session") {
		t.Fatalf("a keyed session of another chat app was named: %+v", found)
	}
}

// A donor is always of the orphan's own profile, by the window and by the parent link, and the profile of the read limits the orphans
// to its own, an empty one reading every profile (upstream test_donor_must_share_the_orphans_profile)
func TestOrphansKeepToTheirProfile(t *testing.T) {
	t.Parallel()
	st, r := orphanIncident(t)
	fencedExec(t, st, `UPDATE sessions SET profile = 'work' WHERE id = 'stale'`)
	for _, profile := range []string{"", "default"} {
		found := orphansOf(t, r, profile, sessions.OrphanGap)
		if len(found) != 1 || found[0].ID != "live" || found[0].Donor != "" || found[0].Adoptable {
			t.Fatalf("Orphans(%q) found %+v, want the live session without a donor", profile, found)
		}
	}
	if found := orphansOf(t, r, "work", 0); len(found) != 0 {
		t.Fatalf("the orphans of another profile are %+v", found)
	}
	fencedExec(t, st, `UPDATE sessions SET parent_session_id = 'stale' WHERE id = 'live'`)
	if found := orphansOf(t, r, "", 0); len(found) != 1 || found[0].Donor != "" ||
		found[0].Reason != "the parent session carries no chat identity of this chat app" {
		t.Fatalf("a parent of another profile was named: %+v", found)
	}
	fencedExec(t, st, `UPDATE sessions SET profile = 'default' WHERE id = 'stale'`)
	if found := orphansOf(t, r, "", 0); len(found) != 1 || found[0].Donor != "stale" || found[0].Evidence != sessions.EvidenceLineage {
		t.Fatalf("the parent of the same profile is not the donor: %+v", found)
	}
}

// An adoption gives the orphan the donor's session key and fills what the orphan lacks from the donor, the donor itself its parent, so the
// chat finds the orphan from then on. An ended donor keeps its end time and takes the repair reason. A second adoption finds the orphan
// keyed and writes nothing, and the orphan is no orphan any more (upstream test_adoption_moves_recovery_to_the_live_conversation,
// test_predecessor_is_retired_under_a_non_resumable_reason, test_adoption_is_idempotent,
// test_adopt_orphan_stamps_fills_nulls_and_retires_the_donor)
func TestAdoptOrphanGivesTheChatIdentity(t *testing.T) {
	t.Parallel()
	st, r := orphanIncident(t)
	ctx := t.Context()
	peer := &sessionsv1.Peer{ChatId: "7", UserId: "u7", ChatType: "dm"}
	if id, err := st.PeerSession(ctx, "chatapp", peer); err != nil || id != "stale" {
		t.Fatalf("before the repair the chat finds %q, %v", id, err)
	}
	if adopted, err := r.AdoptOrphan(ctx, "", "live", "stale"); err != nil || !adopted {
		t.Fatalf("AdoptOrphan = %v, %v", adopted, err)
	}
	want := `agent:main:chatapp:dm:7|7|dm||u7|{"platform":"chatapp","chat_id":"7"}|Donor|stale||open`
	if got := orphanColumns(t, st, "live"); got != want {
		t.Fatalf("the adopted orphan reads %q, want %q", got, want)
	}
	if got := orphanColumns(t, st, "stale"); !strings.HasSuffix(got, "|"+sessions.EndSupersededByRepair+"|ended") {
		t.Fatalf("the donor reads %q, want it ended for the repair", got)
	}
	if at := fencedText(t, st, `SELECT CASE WHEN ended_at = 5000 THEN 'kept' ELSE CAST(ended_at AS TEXT) END FROM sessions
		WHERE id = 'stale'`); at != "kept" {
		t.Fatalf("the donor's end moved to %s", at)
	}
	if id, err := st.PeerSession(ctx, "chatapp", peer); err != nil || id != "live" {
		t.Fatalf("after the repair the chat finds %q, %v", id, err)
	}
	if adopted, err := r.AdoptOrphan(ctx, "", "live", "stale"); err != nil || adopted {
		t.Fatalf("a second AdoptOrphan = %v, %v", adopted, err)
	}
	if found := orphansOf(t, r, "", 0); len(found) != 0 {
		t.Fatalf("the repaired session is still an orphan: %+v", found)
	}
}

// The orphan's own chat, user and display name stay, an open donor is ended now with the repair reason, and the donor becomes the parent
// of an orphan without one (upstream test_existing_columns_are_never_overwritten,
// test_adopt_orphan_keeps_the_orphans_own_values_and_ends_a_live_donor)
func TestAdoptOrphanKeepsTheOrphansOwnValues(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	r := routing{st}
	orphanRow(t, st, "ld", map[string]any{"session_key": "agent:main:chatapp:dm:1", "chat_id": "1", "chat_type": "dm", "user_id": "u1",
		"display_name": "Donor"})
	orphanRow(t, st, "lo", map[string]any{"chat_id": "own-chat", "user_id": "own-user", "display_name": "Renamed", "thread_id": ""})
	orphanMessage(t, st, "lo", 500)
	before := now()
	if adopted, err := r.AdoptOrphan(t.Context(), "default", "lo", "ld"); err != nil || !adopted {
		t.Fatalf("AdoptOrphan = %v, %v", adopted, err)
	}
	if got, want := orphanColumns(t, st, "lo"), "agent:main:chatapp:dm:1|own-chat|dm||own-user||Renamed|ld||open"; got != want {
		t.Fatalf("the adopted orphan reads %q, want %q", got, want)
	}
	if got, want := orphanColumns(t, st, "ld"), "agent:main:chatapp:dm:1|1|dm||u1||Donor||"+sessions.EndSupersededByRepair+"|ended"; got != want {
		t.Fatalf("the donor reads %q, want %q", got, want)
	}
	if ended := fencedText(t, st, `SELECT CASE WHEN ended_at >= ? THEN 'after' ELSE CAST(ended_at AS TEXT) END FROM sessions WHERE id = 'ld'`,
		before); ended != "after" {
		t.Fatalf("the open donor ended at %s, before the adoption at %v", ended, before)
	}
}

// Every adoption that is not of an unkeyed orphan by a keyed donor of the same chat app and profile answers false and writes nothing:
// empty and equal ids, missing sessions, an unkeyed donor, a keyed orphan, another chat app, a donor of another profile, and a profile
// the two are not in (upstream test_adopt_orphan_refusals_write_nothing, test_cross_source_adoption_is_refused,
// test_unkeyed_donor_is_refused)
func TestAdoptOrphanRefusalsWriteNothing(t *testing.T) {
	t.Parallel()
	st, r := orphanIncident(t)
	ctx := t.Context()
	orphanRow(t, st, "other-app", map[string]any{"surface": "otherapp"})
	orphanMessage(t, st, "other-app", 600)
	orphanRow(t, st, "keyed", map[string]any{"session_key": "agent:main:chatapp:dm:k"})
	orphanRow(t, st, "foreign", map[string]any{"session_key": "agent:main:chatapp:dm:f", "profile": "work"})
	orphanRow(t, st, "plain", nil)
	for _, pair := range []struct{ profile, orphan, donor string }{{"", "live", "live"}, {"", "", "stale"}, {"", "live", ""},
		{"", "live", "ghost"}, {"", "ghost", "stale"}, {"", "live", "other-app"}, {"", "keyed", "stale"}, {"", "other-app", "stale"},
		{"", "live", "foreign"}, {"", "live", "plain"}, {"work", "live", "stale"}} {
		before := st.writes.Load()
		if adopted, err := r.AdoptOrphan(ctx, pair.profile, pair.orphan, pair.donor); err != nil || adopted {
			t.Fatalf("AdoptOrphan(%q, %q, %q) = %v, %v", pair.profile, pair.orphan, pair.donor, adopted, err)
		}
		if pair.orphan == "" || pair.donor == "" || pair.orphan == pair.donor {
			if st.writes.Load() != before {
				t.Fatalf("AdoptOrphan(%q, %q, %q) took a write", pair.profile, pair.orphan, pair.donor)
			}
		}
	}
	if got := orphanColumns(t, st, "live"); got != "||||u7|||||open" {
		t.Fatalf("a refused adoption changed the orphan to %q", got)
	}
	if got := orphanColumns(t, st, "stale"); !strings.HasSuffix(got, "|"+sessions.EndIdle+"|ended") {
		t.Fatalf("a refused adoption changed the donor to %q", got)
	}
	for _, id := range []string{"foreign", "keyed"} {
		if got := orphanColumns(t, st, id); !strings.HasSuffix(got, "||open") {
			t.Fatalf("a refused adoption ended %s: %q", id, got)
		}
	}
	if adopted, err := r.AdoptOrphan(ctx, "default", "live", "stale"); err != nil || !adopted {
		t.Fatalf("the adoption in the profile of both = %v, %v", adopted, err)
	}
}

// A donor that ended by a summary keeps that end, so its compression chain still leads to the adopted continuation, and a donor that
// ended by a reset keeps that end, which the lineage of a local conversation is checked by. The orphan takes the key either way
func TestAdoptOrphanKeepsTheEndsOfChains(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	r := routing{st}
	ctx := t.Context()
	orphanRow(t, st, "summed", map[string]any{"session_key": "agent:main:chatapp:dm:s", "ended_at": 5000.0, "end_reason": sessions.EndCompression})
	orphanMessage(t, st, "summed", 4000)
	orphanRow(t, st, "next", map[string]any{"parent_session_id": "summed", "relation": sessions.RelationContinuation, "started_at": 5000.0})
	orphanMessage(t, st, "next", 5100)
	orphanRow(t, st, "was-reset", map[string]any{"session_key": "agent:main:chatapp:dm:r", "ended_at": 6000.0, "end_reason": sessions.EndReset})
	orphanMessage(t, st, "was-reset", 5900)
	orphanRow(t, st, "after-reset", map[string]any{"parent_session_id": "was-reset", "started_at": 6000.0})
	orphanMessage(t, st, "after-reset", 6100)
	for orphan, donor := range map[string]string{"next": "summed", "after-reset": "was-reset"} {
		if adopted, err := r.AdoptOrphan(ctx, "", orphan, donor); err != nil || !adopted {
			t.Fatalf("AdoptOrphan(%q, %q) = %v, %v", orphan, donor, adopted, err)
		}
	}
	if got, want := orphanColumns(t, st, "summed"), "agent:main:chatapp:dm:s||||||||"+sessions.EndCompression+"|ended"; got != want {
		t.Fatalf("the summarized donor reads %q, want %q", got, want)
	}
	if got, want := orphanColumns(t, st, "was-reset"), "agent:main:chatapp:dm:r||||||||"+sessions.EndReset+"|ended"; got != want {
		t.Fatalf("the reset donor reads %q, want %q", got, want)
	}
	if step, err := compressionStep(ctx, readDB(t, st), "summed"); err != nil || step != "next" {
		t.Fatalf("the chain of the summarized donor leads to %q, %v", step, err)
	}
	for orphan, key := range map[string]string{"next": "agent:main:chatapp:dm:s", "after-reset": "agent:main:chatapp:dm:r"} {
		if got := orphanColumns(t, st, orphan); !strings.HasPrefix(got, key+"|") {
			t.Fatalf("the orphan %s reads %q, want the key %s", orphan, got, key)
		}
	}
}

// Two adoptions of one orphan by two donors that run at once: exactly one wins, the orphan carries the winner's key and chat, and only
// the winner's donor ends (upstream test_two_adopters_for_one_orphan_exactly_one_wins)
func TestTwoAdoptionsOfOneOrphanOneWins(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	r := routing{st}
	orphanRow(t, st, "d1", map[string]any{"session_key": "agent:main:chatapp:dm:1", "chat_id": "1", "chat_type": "dm"})
	orphanRow(t, st, "d2", map[string]any{"session_key": "agent:main:chatapp:dm:2", "chat_id": "2", "chat_type": "dm"})
	orphanRow(t, st, "race", nil)
	orphanMessage(t, st, "race", 300)
	var wg sync.WaitGroup
	donors := []string{"d1", "d2"}
	won := make([]bool, len(donors))
	failed := make([]error, len(donors))
	for i, donor := range donors {
		wg.Go(func() { won[i], failed[i] = r.AdoptOrphan(t.Context(), "", "race", donor) })
	}
	wg.Wait()
	if failed[0] != nil || failed[1] != nil || won[0] == won[1] {
		t.Fatalf("the two adoptions answered %v and %v", won, failed)
	}
	winner, loser := "d1", "d2"
	if won[1] {
		winner, loser = "d2", "d1"
	}
	if got, want := orphanColumns(t, st, "race"), "agent:main:chatapp:dm:"+winner[1:]+"|"+winner[1:]+"|dm|||||"+winner+"||open"; got != want {
		t.Fatalf("the orphan reads %q, want %q", got, want)
	}
	if got := orphanColumns(t, st, winner); !strings.HasSuffix(got, "|"+sessions.EndSupersededByRepair+"|ended") {
		t.Fatalf("the winning donor reads %q", got)
	}
	if got, want := orphanColumns(t, st, loser), "agent:main:chatapp:dm:"+loser[1:]+"|"+loser[1:]+"|dm|||||||open"; got != want {
		t.Fatalf("the losing donor reads %q, want %q", got, want)
	}
}

// neverActiveRow adds a keyed open session of the chat app chatapp that never ran a turn, started 45 days ago, with the columns given by
// name over those, and returns its start
func neverActiveRow(t *testing.T, st *store, id string, columns map[string]any) float64 {
	t.Helper()
	row := map[string]any{"session_key": "agent:main:chatapp:dm:" + id, "chat_id": "chat-1", "chat_type": "dm", "user_id": "user-1",
		"started_at": now() - 45*orphanDay}
	maps.Copy(row, columns)
	orphanRow(t, st, id, row)
	return row["started_at"].(float64)
}

// neverActiveIDs lists the never active sessions of the profile at the age and fails the test when the read fails
func neverActiveIDs(t *testing.T, r routing, profile string, age time.Duration) []string {
	t.Helper()
	found, err := r.NeverActive(t.Context(), profile, age)
	if err != nil {
		t.Fatalf("NeverActive(%q, %s): %v", profile, age, err)
	}
	ids := make([]string, len(found))
	for i, session := range found {
		ids[i] = session.ID
	}
	return ids
}

// prunedIs runs PruneNeverActive for the profile at orphanAge and fails the test unless it answers want
func prunedIs(t *testing.T, r routing, profile string, want sessions.NeverActivePrune) {
	t.Helper()
	got, err := r.PruneNeverActive(t.Context(), profile, orphanAge)
	if err != nil || got.Sessions != want.Sessions || got.Routes != want.Routes || got.Skipped != want.Skipped ||
		got.Deleted == nil || got.Removed == nil || !slices.Equal(got.Deleted, want.Deleted) || !slices.Equal(got.Removed, want.Removed) {
		t.Fatalf("PruneNeverActive(%q) = %+v, %v, want %+v", profile, got, err, want)
	}
}

// sessionsLeft returns the ids of every session the store keeps, sorted
func sessionsLeft(t *testing.T, st *store) []string {
	t.Helper()
	return firstOf(t, readDB(t, st), `SELECT id FROM sessions ORDER BY id`)
}

// The never active sessions are the keyed open ones started before the age that hold no sign of use, oldest started first, with their
// chat peer: a message, tool call, model call or token counted, a title, an activity, a pin, an archive or a stored message, also under
// a counter that says zero, keeps a session out, and so do no key, an end and a younger start. The profile limits them, an empty one
// reading every profile, and a negative age is refused (upstream TestSelector, test_never_active_lists_only_keyed_open_silent_unpinned_rows,
// test_never_active_refuses_a_negative_retention)
func TestNeverActiveListsSilentKeyedSessions(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	r := routing{st}
	first := neverActiveRow(t, st, "junk-a", map[string]any{"started_at": now() - 50*orphanDay})
	neverActiveRow(t, st, "junk-b", nil)
	neverActiveRow(t, st, "junk-work", map[string]any{"profile": "work", "started_at": now() - 40*orphanDay})
	neverActiveRow(t, st, "young", map[string]any{"started_at": now() - 3*orphanDay})
	neverActiveRow(t, st, "unkeyed", map[string]any{"session_key": nil})
	neverActiveRow(t, st, "empty-key", map[string]any{"session_key": ""})
	neverActiveRow(t, st, "ended", map[string]any{"ended_at": now() - 40*orphanDay})
	for column, value := range map[string]any{"message_count": 1, "tool_call_count": 1, "api_call_count": 1, "input_tokens": 12,
		"output_tokens": 12, "title": "kept by the user", "last_activity_at": 1785354069.0, "pinned": 1, "archived": 1} {
		neverActiveRow(t, st, "used-"+column, map[string]any{column: value})
	}
	neverActiveRow(t, st, "stale-counter", nil)
	orphanMessage(t, st, "stale-counter", now()-44*orphanDay)
	if ids := neverActiveIDs(t, r, "", orphanAge); !slices.Equal(ids, []string{"junk-a", "junk-b", "junk-work"}) {
		t.Fatalf("the never active sessions of every profile are %v", ids)
	}
	if ids := neverActiveIDs(t, r, "default", orphanAge); !slices.Equal(ids, []string{"junk-a", "junk-b"}) {
		t.Fatalf("the never active sessions of the default profile are %v", ids)
	}
	if ids := neverActiveIDs(t, r, "work", orphanAge); !slices.Equal(ids, []string{"junk-work"}) {
		t.Fatalf("the never active sessions of the work profile are %v", ids)
	}
	if ids := neverActiveIDs(t, r, "", 60*24*time.Hour); len(ids) != 0 {
		t.Fatalf("an age none of the sessions reached lists %v", ids)
	}
	found, err := r.NeverActive(t.Context(), "", orphanAge)
	if err != nil {
		t.Fatal(err)
	}
	if got := found[0]; got.ID != "junk-a" || got.Key != "agent:main:chatapp:dm:junk-a" || got.Surface != "chatapp" || got.Chat != "chat-1" ||
		got.ChatType != "dm" || got.User != "user-1" || !got.Started.Equal(fromSeconds(first)) {
		t.Fatalf("the oldest never active session reads %+v", got)
	}
	_, err = r.NeverActive(t.Context(), "", -time.Second)
	refusedWith(t, err, fault.ReasonInvalidParams, "NeverActive with a negative age")
	_, err = r.PruneNeverActive(t.Context(), "", -time.Second)
	refusedWith(t, err, fault.ReasonInvalidParams, "PruneNeverActive with a negative age")
	if left := sessionsLeft(t, st); len(left) != 17 {
		t.Fatalf("a refused prune deleted sessions, %d are left: %v", len(left), left)
	}
}

// The prune deletes the never active sessions of the profile with their routes in every scope and their files beside the store, retires
// their ids, and leaves every other session, route and file. The count of routes is of the routes that named a deleted session. A prune
// that finds nothing answers zero counts with empty lists (upstream TestPrune, test_drops_routing_entries_pointing_at_deleted_rows,
// test_prune_never_active_removes_routing_entries_in_every_routing_scope_then_the_rows,
// test_prune_never_active_removes_the_artifacts_of_every_id_it_deleted)
func TestPruneNeverActiveDeletesTheSilentSessions(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	st.registry.Register(beside{})
	r := routing{st}
	ctx := t.Context()
	neverActiveRow(t, st, "junk-a", map[string]any{"started_at": now() - 60*orphanDay})
	neverActiveRow(t, st, "junk-b", nil)
	neverActiveRow(t, st, "junk-work", map[string]any{"profile": "work"})
	neverActiveRow(t, st, "keeper-young", map[string]any{"started_at": now() - orphanDay})
	neverActiveRow(t, st, "keeper-used", map[string]any{"message_count": 3})
	for scope, id := range map[string]string{"ns-a": "junk-a", "ns-b": "junk-b", "ns-c": "keeper-young", "ns-d": "junk-work"} {
		if err := st.SetRoute(ctx, scope, "agent:main:chatapp:dm:"+id, `{"session_id":"`+id+`"}`); err != nil {
			t.Fatal(err)
		}
	}
	seedBeside(t, st, "default", "junk-a")
	seedBeside(t, st, "default", "keeper-young")
	prunedIs(t, r, "default", sessions.NeverActivePrune{Sessions: 2, Routes: 2, Deleted: []string{"junk-a", "junk-b"},
		Removed: []string{"junk-a", "junk-b"}})
	if left := sessionsLeft(t, st); !slices.Equal(left, []string{"junk-work", "keeper-used", "keeper-young"}) {
		t.Fatalf("the sessions left are %v", left)
	}
	routesAre(t, st, "ns-a", map[string]string{})
	routesAre(t, st, "ns-b", map[string]string{})
	routesAre(t, st, "ns-c", map[string]string{"agent:main:chatapp:dm:keeper-young": `{"session_id":"keeper-young"}`})
	retiredAs(t, st, "junk-a", true)
	retiredAs(t, st, "junk-b", true)
	retiredAs(t, st, "keeper-young", false)
	keptBeside(t, st, "junk-a", "", "default")
	keptBeside(t, st, "keeper-young", "default", "default")
	prunedIs(t, r, "default", sessions.NeverActivePrune{Deleted: []string{}, Removed: []string{}})
	prunedIs(t, r, "", sessions.NeverActivePrune{Sessions: 1, Routes: 1, Deleted: []string{"junk-work"}, Removed: []string{"junk-work"}})
	routesAre(t, st, "ns-d", map[string]string{})
	prunedIs(t, r, "", sessions.NeverActivePrune{Deleted: []string{}, Removed: []string{}})
}

// A session that a live turn, live input, work of unknown outcome or another live process holds is kept and counted as skipped with its
// route, and so is a session whose subagent session a live turn holds, because the delete would take that one along. The free session
// goes, and once the turn ends the next prune takes its session (upstream TestPruneSkipsLiveTurns,
// test_prune_never_active_skips_a_row_under_a_live_turn_lease)
func TestPruneNeverActiveSkipsHeldSessions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	other, _ := openTestStore(t, dir)
	r := routing{st}
	ctx := t.Context()
	for _, id := range []string{"busy-junk", "dead-junk", "lead-junk", "live-junk", "lost-junk", "owned-junk"} {
		neverActiveRow(t, st, id, nil)
	}
	orphanRow(t, st, "lead-kid", map[string]any{"relation": sessions.RelationSubagent, "parent_session_id": "lead-junk"})
	ledgerInsert(t, st, "busy-input", "busy-junk", "[]", "queued", "", 1, nil)
	ledgerInsert(t, st, "lost-input", "lost-junk", "[]", "unknown", "", 1, 1)
	fencedExec(t, st, `UPDATE sessions SET owner = ? WHERE id = 'owned-junk'`, other.self())
	holder := st.self() + ":turn"
	for _, session := range []string{"live-junk", "lead-kid"} {
		if took, err := (coordination{st}).TryTurnLease(ctx, session, holder, authority.TurnLeaseTTL, authority.StorePatience); err != nil || !took {
			t.Fatalf("TryTurnLease(%q) = %v, %v", session, took, err)
		}
	}
	if err := st.SetRoute(ctx, "", "agent:main:chatapp:dm:live-junk", `{"session_id":"live-junk"}`); err != nil {
		t.Fatal(err)
	}
	prunedIs(t, r, "", sessions.NeverActivePrune{Sessions: 1, Skipped: 5, Deleted: []string{"dead-junk"}, Removed: []string{"dead-junk"}})
	if left := sessionsLeft(t, st); !slices.Equal(left, []string{"busy-junk", "lead-junk", "lead-kid", "live-junk", "lost-junk", "owned-junk"}) {
		t.Fatalf("the sessions left are %v", left)
	}
	routesAre(t, st, "", map[string]string{"agent:main:chatapp:dm:live-junk": `{"session_id":"live-junk"}`})
	if err := (coordination{st}).ReleaseTurnLease(ctx, "live-junk", holder); err != nil {
		t.Fatal(err)
	}
	prunedIs(t, r, "", sessions.NeverActivePrune{Sessions: 1, Routes: 1, Skipped: 4, Deleted: []string{"live-junk"},
		Removed: []string{"live-junk"}})
	routesAre(t, st, "", map[string]string{})
}

// A session that holds a segment of a longer local conversation, a step of a compression chain or a local conversation whose receipt does
// not validate is listed as never active and left by the prune, which would take the rest of its conversation along. A session whose
// subagent sessions hold messages goes with them, and a never active subagent session that the delete of its never active parent took
// along counts as deleted (upstream test_prune_never_active_reports_the_delegate_children_its_delete_cascades_to)
func TestPruneNeverActiveLeavesLongerConversations(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	r := routing{st}
	ctx := t.Context()
	epoch := begunEpoch(t, st, "prune")
	owner := reservedLocal(t, st, epoch, localBinding("req-never-active")).Session
	segment := "local-never-active-segment"
	if err := (bindings{st}).ResetTarget(ctx, epoch, owner, bindingEntry(segment)); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `DELETE FROM messages WHERE session_id = ?`, segment)
	fencedExec(t, st, `UPDATE sessions SET session_key = 'agent:main:tui:dm:segment', started_at = ?, title = NULL, last_activity_at = NULL,
		message_count = 0, tool_call_count = 0, api_call_count = 0, input_tokens = 0, output_tokens = 0, pinned = 0, archived = 0, ended_at = NULL
		WHERE id = ?`, now()-45*orphanDay, segment)
	neverActiveRow(t, st, "bad", nil)
	endsReceipt(t, st, "bad", "bad", "")
	orphanRow(t, st, "root", map[string]any{"session_key": "agent:main:chatapp:dm:root", "ended_at": 200.0, "end_reason": sessions.EndCompression})
	orphanMessage(t, st, "root", 150)
	neverActiveRow(t, st, "cont", map[string]any{"session_key": "agent:main:chatapp:dm:root", "parent_session_id": "root",
		"relation": sessions.RelationContinuation})
	neverActiveRow(t, st, "a-lead", nil)
	neverActiveRow(t, st, "b-helper", map[string]any{"relation": sessions.RelationSubagent, "parent_session_id": "a-lead"})
	neverActiveRow(t, st, "c-boss", nil)
	orphanRow(t, st, "c-kid", map[string]any{"relation": sessions.RelationSubagent, "parent_session_id": "c-boss"})
	orphanMessage(t, st, "c-kid", 300)
	listed := neverActiveIDs(t, r, "", orphanAge)
	for _, id := range []string{segment, "bad", "cont", "a-lead", "b-helper", "c-boss"} {
		if !slices.Contains(listed, id) {
			t.Fatalf("the never active sessions %v leave out %s", listed, id)
		}
	}
	prunedIs(t, r, "", sessions.NeverActivePrune{Sessions: 3, Deleted: []string{"a-lead", "b-helper", "c-boss"},
		Removed: []string{"a-lead", "b-helper", "c-boss", "c-kid"}})
	left := sessionsLeft(t, st)
	for _, id := range []string{owner, segment, "bad", "root", "cont"} {
		if !slices.Contains(left, id) {
			t.Fatalf("the prune deleted %s of a longer conversation, left %v", id, left)
		}
	}
	for _, id := range []string{"a-lead", "b-helper", "c-boss", "c-kid"} {
		if slices.Contains(left, id) {
			t.Fatalf("the prune left %s: %v", id, left)
		}
	}
}

// The write checks every candidate again: a session another writer deleted since the read counts as deleted by nobody, its route counted
// and swept after the commit; a session that ran a turn since, or moved to another profile, stays with its route; and the free one goes
// (upstream test_guarded_row_survives_and_keeps_its_routing_entry, the session that vanishes between the listing and the sweep)
func TestPruneListedChecksEachSessionAgain(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	r := routing{st}
	ctx := t.Context()
	neverActiveRow(t, st, "dead-junk", nil)
	neverActiveRow(t, st, "moved-junk", map[string]any{"profile": "work"})
	neverActiveRow(t, st, "woke-junk", map[string]any{"message_count": 1})
	for _, id := range []string{"dead-junk", "gone-junk", "moved-junk", "woke-junk"} {
		if err := st.SetRoute(ctx, "", "agent:main:chatapp:dm:"+id, `{"session_id":"`+id+`"}`); err != nil {
			t.Fatal(err)
		}
	}
	pruned, err := r.pruneListed(ctx, "default", now()-orphanAge.Seconds(), []string{"dead-junk", "gone-junk", "moved-junk", "woke-junk"})
	if err != nil || pruned.Sessions != 1 || pruned.Routes != 2 || pruned.Skipped != 0 ||
		!slices.Equal(pruned.Deleted, []string{"dead-junk", "gone-junk"}) || !slices.Equal(pruned.Removed, []string{"dead-junk"}) {
		t.Fatalf("pruneListed = %+v, %v", pruned, err)
	}
	if left := sessionsLeft(t, st); !slices.Equal(left, []string{"moved-junk", "woke-junk"}) {
		t.Fatalf("the sessions left are %v", left)
	}
	routesAre(t, st, "", map[string]string{"agent:main:chatapp:dm:moved-junk": `{"session_id":"moved-junk"}`,
		"agent:main:chatapp:dm:woke-junk": `{"session_id":"woke-junk"}`})
}

// The prune records the hosted documents that the settled inputs of a session it deletes name under the media root of the profile of that
// session, as every other delete does. An input that settled without a message leaves its session never active, so a session of the work
// profile with such an input is pruned, its input is kept as a tombstone, and its document is the one media candidate, under the digest of
// its path (upstream prune_never_active, which hands its media_root to the delete)
func TestPruneNeverActiveRecordsHostedDocumentsUnderTheProfileMediaRoot(t *testing.T) {
	t.Parallel()
	st, l, epoch, _ := admOpen(t)
	r := routing{st}
	ctx := t.Context()
	neverActiveRow(t, st, "junk-work", map[string]any{"profile": "work"})
	digest := strings.Repeat("d", 64)
	path := filepath.Join(st.mediaRoot("work"), digest, "notes.pdf")
	row := admAdmit(t, l, admInput(epoch, "junk-work", "hosted:room:1", "see"+ledgerHostedLine+path+"\n"), true)
	admSettle(t, l, admClaim(t, l, epoch, "junk-work", row.ID))
	if ids := neverActiveIDs(t, r, "work", orphanAge); !slices.Equal(ids, []string{"junk-work"}) {
		t.Fatalf("the never active sessions of the work profile are %v, want the session whose input settled", ids)
	}
	prunedIs(t, r, "work", sessions.NeverActivePrune{Sessions: 1, Deleted: []string{"junk-work"}, Removed: []string{"junk-work"}})
	if n := readCount(t, st, `SELECT COUNT(*) FROM retired_admissions WHERE admission_id = ? AND session_id = 'junk-work'`, row.ID); n != 1 {
		t.Fatalf("the prune kept %d tombstones of the settled input, want 1", n)
	}
	candidates, err := ledger{st}.RetiredCandidates(ctx, authority.CandidateMedia)
	if err != nil || len(candidates) != 1 {
		t.Fatalf("RetiredCandidates() = %v, %v, want the one document", candidates, err)
	}
	sum := sha256.Sum256([]byte(path))
	object, ok := candidates[0].Value.(*jsonx.Object)
	if !ok || candidates[0].Key != hex.EncodeToString(sum[:]) || object.Value("path") != path || object.Value("sha256") != digest {
		t.Fatalf("the candidate is %s %s, want the path %q under its digest", candidates[0].Key, jsonx.Text(candidates[0].Value), path)
	}
}
