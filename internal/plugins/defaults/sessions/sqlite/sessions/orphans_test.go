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

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// orphanDay is 1 day in seconds, and orphanAge is the retention age used by never-active tests.
const (
	orphanDay = 86400.0
	orphanAge = 30 * 24 * time.Hour
)

// orphanRow inserts a chatapp session row in the default profile started at 100 with column overrides. nil stores NULL.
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

// orphanMessage inserts a message in session at timestamp at.
func orphanMessage(t *testing.T, st *store, session string, at float64) {
	t.Helper()
	fencedExec(t, st, `INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES (?, 'user', 'hi', ?,
		lower(hex(randomblob(8))))`, session, at)
}

// orphanIncident builds the incident fixture: a keyed stale session ended idle at 5000 and an unkeyed live session active from 5060 to 9000.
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

// orphansOf reads orphan reports for profile with gap and fails the test on error.
func orphansOf(t *testing.T, r routing, profile string, gap time.Duration) []sessions.Orphan {
	t.Helper()
	found, err := r.Orphans(t.Context(), profile, gap)
	if err != nil {
		t.Fatalf("Orphans(%q, %s): %v", profile, gap, err)
	}
	return found
}

// orphanIs fails the test unless got matches want (comparing timestamps as instants).
func orphanIs(t *testing.T, got, want sessions.Orphan) {
	t.Helper()
	times := got.Started.Equal(want.Started) && got.Active.Equal(want.Active)
	got.Started, got.Active, want.Started, want.Active = time.Time{}, time.Time{}, time.Time{}, time.Time{}
	if !times || got != want {
		t.Fatalf("orphan = %+v, want %+v", got, want)
	}
}

// orphanColumns returns pipe-delimited session identity columns and open/ended status.
func orphanColumns(t *testing.T, st *store, id string) string {
	t.Helper()
	return fencedText(t, st, `SELECT COALESCE(session_key, '') || '|' || COALESCE(chat_id, '') || '|' || COALESCE(chat_type, '') || '|' ||
		COALESCE(thread_id, '') || '|' || COALESCE(user_id, '') || '|' || COALESCE(origin_json, '') || '|' || COALESCE(display_name, '') || '|' ||
		COALESCE(parent_session_id, '') || '|' || COALESCE(end_reason, '') || '|' || CASE WHEN ended_at IS NULL THEN 'open' ELSE 'ended' END
		FROM sessions WHERE id = ?`, id)
}

// Unkeyed sessions match the keyed session that went idle within the gap window. Empty or subagent sessions are excluded.
// Narrow, zero, and negative gaps behave as specified (upstream test_incident_orphan_is_adoptable_by_contiguity,
// test_sessions_without_messages_are_not_reported, test_delegate_children_are_not_orphans, test_orphan_report_by_contiguity_window).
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
		t.Fatalf("Orphans with default gap = %+v, want live session only", found)
	}
	orphanIs(t, found[0], want)
	for gap, seconds := range map[time.Duration]string{30 * time.Second: "30s", 0: "0s", -time.Second: "-1s"} {
		found := orphansOf(t, r, "", gap)
		if len(found) != 1 {
			t.Fatalf("Orphans(%s) = %+v", gap, found)
		}
		orphanIs(t, found[0], sessions.Orphan{ID: "live", Surface: "chatapp", Messages: 6, Started: fromSeconds(5060), Active: fromSeconds(9000),
			Reason: "no keyed session of this chat app went quiet within " + seconds + " of this session's start"})
	}
	// A zero gap matches a donor active at the orphan's exact start timestamp.
	fencedExec(t, st, `UPDATE sessions SET last_activity_at = 5060 WHERE id = 'stale'`)
	fencedExec(t, st, `UPDATE messages SET timestamp = 5060 WHERE session_id = 'stale'`)
	if found := orphansOf(t, r, "", 0); len(found) != 1 || found[0].Donor != "stale" || !found[0].Adoptable {
		t.Fatalf("Orphans(0) = %+v, want donor matching start timestamp", found)
	}
	// Orphans() is read-only.
	if got := orphanColumns(t, st, "live"); got != "||||u7|||||open" {
		t.Fatalf("Orphans modified orphan to %q", got)
	}
}

// Explicit parent_id links match regardless of elapsed time. Unkeyed parents on the same chat app do not fall back to the window
// (upstream test_parent_link_is_used_without_a_time_window, test_orphan_with_an_unkeyed_or_missing_parent_is_not_adoptable).
func TestOrphansFollowTheParentLink(t *testing.T) {
	t.Parallel()
	st, r := orphanIncident(t)
	fencedExec(t, st, `UPDATE sessions SET last_activity_at = 200, ended_at = 200 WHERE id = 'stale'`)
	fencedExec(t, st, `UPDATE messages SET timestamp = 200 WHERE session_id = 'stale'`)
	fencedExec(t, st, `UPDATE sessions SET parent_session_id = 'stale' WHERE id = 'live'`)
	found := orphansOf(t, r, "", 0)
	if len(found) != 1 {
		t.Fatalf("Orphans = %+v", found)
	}
	orphanIs(t, found[0], sessions.Orphan{ID: "live", Surface: "chatapp", Messages: 6, Started: fromSeconds(5060), Active: fromSeconds(9000),
		Donor: "stale", Key: "agent:main:chatapp:dm:7", Evidence: sessions.EvidenceLineage, Adoptable: true})
	orphanRow(t, st, "near", map[string]any{"session_key": "agent:main:chatapp:dm:8", "last_activity_at": 5050.0})
	orphanRow(t, st, "unkeyed-parent", map[string]any{"started_at": 50.0})
	fencedExec(t, st, `UPDATE sessions SET parent_session_id = 'unkeyed-parent' WHERE id = 'live'`)
	found = orphansOf(t, r, "", 0)
	if len(found) != 1 {
		t.Fatalf("Orphans = %+v", found)
	}
	orphanIs(t, found[0], sessions.Orphan{ID: "live", Surface: "chatapp", Messages: 6, Started: fromSeconds(5060), Active: fromSeconds(9000),
		Reason: "the parent session has no chat identity for this chat app"})
}

// Multiple donors in the window, multiple orphans claiming the same donor, and donors on other chat apps fail closed
// (upstream test_two_predecessors_in_the_window_fail_closed, test_two_orphans_claiming_one_predecessor_fail_closed,
// test_a_predecessor_of_another_platform_is_not_a_donor, test_orphans_claiming_one_donor_are_all_demoted_and_reports_are_oldest_first).
func TestOrphansFailClosedOnAmbiguity(t *testing.T) {
	t.Parallel()
	st, r := orphanIncident(t)
	orphanRow(t, st, "second", map[string]any{"user_id": "u7", "started_at": 5090.0, "last_activity_at": 8000.0})
	orphanMessage(t, st, "second", 8000)
	found := orphansOf(t, r, "", sessions.OrphanGap)
	if len(found) != 2 {
		t.Fatalf("Orphans = %+v", found)
	}
	for i, id := range []string{"live", "second"} {
		if found[i].ID != id || found[i].Donor != "stale" || found[i].Evidence != sessions.EvidenceContiguity || found[i].Adoptable ||
			found[i].Reason != "ambiguous: more than one unkeyed session claims this donor" {
			t.Fatalf("orphan[%d] = %+v, want donor %s contested", i, found[i], id)
		}
	}
	fencedExec(t, st, `DELETE FROM messages WHERE session_id = 'second'`)
	orphanRow(t, st, "other-chat", map[string]any{"session_key": "agent:main:chatapp:dm:9", "last_activity_at": 5010.0})
	found = orphansOf(t, r, "", sessions.OrphanGap)
	if len(found) != 1 {
		t.Fatalf("Orphans = %+v", found)
	}
	orphanIs(t, found[0], sessions.Orphan{ID: "live", Surface: "chatapp", Messages: 6, Started: fromSeconds(5060), Active: fromSeconds(9000),
		Reason: "ambiguous: more than one keyed session matches this window"})
	fencedExec(t, st, `DELETE FROM sessions WHERE id = 'other-chat'`)
	fencedExec(t, st, `UPDATE sessions SET surface = 'otherapp' WHERE id = 'stale'`)
	found = orphansOf(t, r, "", sessions.OrphanGap)
	if len(found) != 1 || found[0].Donor != "" || found[0].Adoptable || !strings.HasPrefix(found[0].Reason, "no keyed session") {
		t.Fatalf("matched keyed session from another chat app: %+v", found)
	}
}

// Donor selection is scoped by profile (upstream test_donor_must_share_the_orphans_profile).
func TestOrphansKeepToTheirProfile(t *testing.T) {
	t.Parallel()
	st, r := orphanIncident(t)
	fencedExec(t, st, `UPDATE sessions SET profile = 'work' WHERE id = 'stale'`)
	for _, profile := range []string{"", "default"} {
		found := orphansOf(t, r, profile, sessions.OrphanGap)
		if len(found) != 1 || found[0].ID != "live" || found[0].Donor != "" || found[0].Adoptable {
			t.Fatalf("Orphans(%q) = %+v, want live session without donor", profile, found)
		}
	}
	if found := orphansOf(t, r, "work", 0); len(found) != 0 {
		t.Fatalf("other-profile orphans = %+v", found)
	}
	fencedExec(t, st, `UPDATE sessions SET parent_session_id = 'stale' WHERE id = 'live'`)
	if found := orphansOf(t, r, "", 0); len(found) != 1 || found[0].Donor != "" ||
		found[0].Reason != "the parent session has no chat identity for this chat app" {
		t.Fatalf("matched foreign-profile parent: %+v", found)
	}
	fencedExec(t, st, `UPDATE sessions SET profile = 'default' WHERE id = 'stale'`)
	if found := orphansOf(t, r, "", 0); len(found) != 1 || found[0].Donor != "stale" || found[0].Evidence != sessions.EvidenceLineage {
		t.Fatalf("same-profile parent was not matched: %+v", found)
	}
}

// AdoptOrphan transfers donor key and missing metadata to the orphan, marks the donor superseded, and is idempotent
// (upstream test_adoption_moves_recovery_to_the_live_conversation, test_predecessor_is_retired_under_a_non_resumable_reason,
// test_adoption_is_idempotent, test_adopt_orphan_stamps_fills_nulls_and_retires_the_donor).
func TestAdoptOrphanGivesTheChatIdentity(t *testing.T) {
	t.Parallel()
	st, r := orphanIncident(t)
	ctx := t.Context()
	peer := &sessionsv1.Peer{ChatId: "7", UserId: "u7", ChatType: "dm"}
	if id, err := st.PeerSession(ctx, "chatapp", peer); err != nil || id != "stale" {
		t.Fatalf("chat before repair resolved to %q, %v", id, err)
	}
	if adopted, err := r.AdoptOrphan(ctx, "", "live", "stale"); err != nil || !adopted {
		t.Fatalf("AdoptOrphan = %v, %v", adopted, err)
	}
	want := `agent:main:chatapp:dm:7|7|dm||u7|{"platform":"chatapp","chat_id":"7"}|Donor|stale||open`
	if got := orphanColumns(t, st, "live"); got != want {
		t.Fatalf("adopted orphan = %q, want %q", got, want)
	}
	if got := orphanColumns(t, st, "stale"); !strings.HasSuffix(got, "|"+sessions.EndSupersededByRepair+"|ended") {
		t.Fatalf("donor = %q, want ended by repair", got)
	}
	if at := fencedText(t, st, `SELECT CASE WHEN ended_at = 5000 THEN 'unchanged' ELSE CAST(ended_at AS TEXT) END FROM sessions
		WHERE id = 'stale'`); at != "unchanged" {
		t.Fatalf("donor ended_at changed to %s", at)
	}
	if id, err := st.PeerSession(ctx, "chatapp", peer); err != nil || id != "live" {
		t.Fatalf("chat after repair resolved to %q, %v", id, err)
	}
	if adopted, err := r.AdoptOrphan(ctx, "", "live", "stale"); err != nil || adopted {
		t.Fatalf("second AdoptOrphan = %v, %v", adopted, err)
	}
	if found := orphansOf(t, r, "", 0); len(found) != 0 {
		t.Fatalf("repaired session still reported as orphan: %+v", found)
	}
}

// Existing orphan chat, user, and display_name are preserved. An open donor ends with the repair reason and becomes parent
// (upstream test_existing_columns_are_never_overwritten, test_adopt_orphan_keeps_the_orphans_own_values_and_ends_a_live_donor).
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
		t.Fatalf("adopted orphan = %q, want %q", got, want)
	}
	if got, want := orphanColumns(t, st, "ld"), "agent:main:chatapp:dm:1|1|dm||u1||Donor||"+sessions.EndSupersededByRepair+"|ended"; got != want {
		t.Fatalf("donor = %q, want %q", got, want)
	}
	if ended := fencedText(t, st, `SELECT CASE WHEN ended_at >= ? THEN 'after' ELSE CAST(ended_at AS TEXT) END FROM sessions WHERE id = 'ld'`,
		before); ended != "after" {
		t.Fatalf("open donor ended_at = %s, want >= %v", ended, before)
	}
}

// Calling AdoptOrphan with invalid inputs returns false without writing (upstream test_adopt_orphan_refusals_write_nothing,
// test_cross_source_adoption_is_refused, test_unkeyed_donor_is_refused).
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
				t.Fatalf("AdoptOrphan(%q, %q, %q) modified revision", pair.profile, pair.orphan, pair.donor)
			}
		}
	}
	if got := orphanColumns(t, st, "live"); got != "||||u7|||||open" {
		t.Fatalf("refused adoption altered orphan to %q", got)
	}
	if got := orphanColumns(t, st, "stale"); !strings.HasSuffix(got, "|"+sessions.EndIdle+"|ended") {
		t.Fatalf("refused adoption altered donor to %q", got)
	}
	for _, id := range []string{"foreign", "keyed"} {
		if got := orphanColumns(t, st, id); !strings.HasSuffix(got, "||open") {
			t.Fatalf("refused adoption ended %s: %q", id, got)
		}
	}
	if adopted, err := r.AdoptOrphan(ctx, "default", "live", "stale"); err != nil || !adopted {
		t.Fatalf("AdoptOrphan in shared profile = %v, %v", adopted, err)
	}
}

// Summary and reset end reasons remain preserved on adopted donors so chains and lineage checks continue working.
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
		t.Fatalf("summarized donor = %q, want %q", got, want)
	}
	if got, want := orphanColumns(t, st, "was-reset"), "agent:main:chatapp:dm:r||||||||"+sessions.EndReset+"|ended"; got != want {
		t.Fatalf("reset donor = %q, want %q", got, want)
	}
	if step, err := compressionStep(ctx, readDB(t, st), "summed"); err != nil || step != "next" {
		t.Fatalf("summarized donor chain resolved to %q, %v", step, err)
	}
	for orphan, key := range map[string]string{"next": "agent:main:chatapp:dm:s", "after-reset": "agent:main:chatapp:dm:r"} {
		if got := orphanColumns(t, st, orphan); !strings.HasPrefix(got, key+"|") {
			t.Fatalf("orphan %s = %q, want key %s", orphan, got, key)
		}
	}
}

// Concurrent adoptions by two donors allow only one winner and retire only the winning donor
// (upstream test_two_adopters_for_one_orphan_exactly_one_wins).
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
		t.Fatalf("concurrent adoptions returned %v and %v", won, failed)
	}
	winner, loser := "d1", "d2"
	if won[1] {
		winner, loser = "d2", "d1"
	}
	if got, want := orphanColumns(t, st, "race"), "agent:main:chatapp:dm:"+winner[1:]+"|"+winner[1:]+"|dm|||||"+winner+"||open"; got != want {
		t.Fatalf("orphan = %q, want %q", got, want)
	}
	if got := orphanColumns(t, st, winner); !strings.HasSuffix(got, "|"+sessions.EndSupersededByRepair+"|ended") {
		t.Fatalf("winning donor = %q", got)
	}
	if got, want := orphanColumns(t, st, loser), "agent:main:chatapp:dm:"+loser[1:]+"|"+loser[1:]+"|dm|||||||open"; got != want {
		t.Fatalf("losing donor = %q, want %q", got, want)
	}
}

// neverActiveRow inserts a keyed open chatapp session started 45 days ago with column overrides, returning its started_at timestamp.
func neverActiveRow(t *testing.T, st *store, id string, columns map[string]any) float64 {
	t.Helper()
	row := map[string]any{"session_key": "agent:main:chatapp:dm:" + id, "chat_id": "chat-1", "chat_type": "dm", "user_id": "user-1",
		"started_at": now() - 45*orphanDay}
	maps.Copy(row, columns)
	orphanRow(t, st, id, row)
	return row["started_at"].(float64)
}

// neverActiveIDs returns NeverActive session IDs for profile at age, failing the test on error.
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

// prunedIs runs PruneGuarded for profile at orphanAge and fails unless the result matches want.
func prunedIs(t *testing.T, st *store, profile string, want sessions.NeverActivePrune) {
	t.Helper()
	days := float64(orphanAge) / float64(neverActiveDay)
	req := &sessionsv1.PruneRequest{NeverActiveDays: &days}
	if profile != "" {
		req.Filter = &sessionsv1.Filter{Profile: profile}
	}
	got, err := st.PruneGuarded(t.Context(), req, nil)
	if err != nil {
		t.Fatalf("PruneGuarded(%q) = %v, want %+v", profile, err, want)
	}
	deleted := make([]string, 0, len(got.GetSessions()))
	for _, s := range got.GetSessions() {
		deleted = append(deleted, s.GetId())
	}
	if int(got.GetDeleted()) != want.Sessions || int(got.GetRoutes()) != want.Routes || int(got.GetOwned()) != want.Skipped ||
		!slices.Equal(deleted, want.Deleted) || !slices.Equal(got.GetDeletedIds(), want.Removed) {
		t.Fatalf("PruneGuarded(%q) = sessions:%d routes:%d skipped:%d deleted:%v removed:%v, want %+v",
			profile, got.GetDeleted(), got.GetRoutes(), got.GetOwned(), deleted, got.GetDeletedIds(), want)
	}
}

// sessionsLeft returns sorted IDs of all sessions remaining in the store.
func sessionsLeft(t *testing.T, st *store) []string {
	t.Helper()
	return firstOf(t, readDB(t, st), `SELECT id FROM sessions ORDER BY id`)
}

// NeverActive returns keyed, open, untitled sessions older than age with zero activity/usage/messages, ordered oldest-first,
// scoped by profile (upstream TestSelector, test_never_active_lists_only_keyed_open_silent_unpinned_rows,
// test_never_active_refuses_a_negative_retention).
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
		"output_tokens": 12, "title": "titled by the user", "last_activity_at": 1785354069.0, "pinned": 1, "archived": 1} {
		neverActiveRow(t, st, "used-"+column, map[string]any{column: value})
	}
	neverActiveRow(t, st, "stale-counter", nil)
	orphanMessage(t, st, "stale-counter", now()-44*orphanDay)
	if ids := neverActiveIDs(t, r, "", orphanAge); !slices.Equal(ids, []string{"junk-a", "junk-b", "junk-work"}) {
		t.Fatalf("all-profile never-active sessions = %v", ids)
	}
	if ids := neverActiveIDs(t, r, "default", orphanAge); !slices.Equal(ids, []string{"junk-a", "junk-b"}) {
		t.Fatalf("default-profile never-active sessions = %v", ids)
	}
	if ids := neverActiveIDs(t, r, "work", orphanAge); !slices.Equal(ids, []string{"junk-work"}) {
		t.Fatalf("work-profile never-active sessions = %v", ids)
	}
	if ids := neverActiveIDs(t, r, "", 60*24*time.Hour); len(ids) != 0 {
		t.Fatalf("never-active sessions before cutoff = %v", ids)
	}
	found, err := r.NeverActive(t.Context(), "", orphanAge)
	if err != nil {
		t.Fatal(err)
	}
	if got := found[0]; got.ID != "junk-a" || got.Key != "agent:main:chatapp:dm:junk-a" || got.Surface != "chatapp" || got.Chat != "chat-1" ||
		got.ChatType != "dm" || got.User != "user-1" || !got.Started.Equal(fromSeconds(first)) {
		t.Fatalf("oldest never-active session = %+v", got)
	}
	_, err = r.NeverActive(t.Context(), "", -time.Second)
	refusedWith(t, err, fault.ReasonInvalidParams, "NeverActive with a negative age")
	neg := -1.0
	_, err = st.PruneGuarded(t.Context(), &sessionsv1.PruneRequest{NeverActiveDays: &neg}, nil)
	refusedWith(t, err, fault.ReasonInvalidParams, "PruneGuarded with a negative age")
	if left := sessionsLeft(t, st); len(left) != 17 {
		t.Fatalf("refused prune deleted sessions, %d remaining: %v", len(left), left)
	}
}

// PruneNeverActive deletes matching sessions, their routing rows, and their artifact directories, retiring their IDs
// (upstream TestPrune, test_drops_routing_entries_pointing_at_deleted_rows,
// test_prune_never_active_removes_routing_entries_in_every_routing_scope_then_the_rows,
// test_prune_never_active_removes_the_artifacts_of_every_id_it_deleted).
func TestPruneNeverActiveDeletesTheSilentSessions(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	st.registry.Register(beside{})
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
	prunedIs(t, st, "default", sessions.NeverActivePrune{Sessions: 2, Routes: 2, Deleted: []string{"junk-a", "junk-b"},
		Removed: []string{"junk-a", "junk-b"}})
	if left := sessionsLeft(t, st); !slices.Equal(left, []string{"junk-work", "keeper-used", "keeper-young"}) {
		t.Fatalf("remaining sessions = %v", left)
	}
	routesAre(t, st, "ns-a", map[string]string{})
	routesAre(t, st, "ns-b", map[string]string{})
	routesAre(t, st, "ns-c", map[string]string{"agent:main:chatapp:dm:keeper-young": `{"session_id":"keeper-young"}`})
	retiredAs(t, st, "junk-a", true)
	retiredAs(t, st, "junk-b", true)
	retiredAs(t, st, "keeper-young", false)
	keptBeside(t, st, "junk-a", "", "default")
	keptBeside(t, st, "keeper-young", "default", "default")
	prunedIs(t, st, "default", sessions.NeverActivePrune{Deleted: []string{}, Removed: []string{}})
	prunedIs(t, st, "", sessions.NeverActivePrune{Sessions: 1, Routes: 1, Deleted: []string{"junk-work"}, Removed: []string{"junk-work"}})
	routesAre(t, st, "ns-d", map[string]string{})
	prunedIs(t, st, "", sessions.NeverActivePrune{Deleted: []string{}, Removed: []string{}})
}

// Sessions blocked by live turns, inputs, foreign owners, or unknown executions (directly or via subagents) are skipped
// (upstream TestPruneSkipsLiveTurns, test_prune_never_active_skips_a_row_under_a_live_turn_lease).
func TestPruneNeverActiveSkipsHeldSessions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	other, _ := openTestStore(t, dir)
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
	prunedIs(t, st, "", sessions.NeverActivePrune{Sessions: 1, Skipped: 5, Deleted: []string{"dead-junk"}, Removed: []string{"dead-junk"}})
	if left := sessionsLeft(t, st); !slices.Equal(left, []string{"busy-junk", "lead-junk", "lead-kid", "live-junk", "lost-junk", "owned-junk"}) {
		t.Fatalf("remaining sessions = %v", left)
	}
	routesAre(t, st, "", map[string]string{"agent:main:chatapp:dm:live-junk": `{"session_id":"live-junk"}`})
	if err := (coordination{st}).ReleaseTurnLease(ctx, "live-junk", holder); err != nil {
		t.Fatal(err)
	}
	prunedIs(t, st, "", sessions.NeverActivePrune{Sessions: 1, Routes: 1, Skipped: 4, Deleted: []string{"live-junk"},
		Removed: []string{"live-junk"}})
	routesAre(t, st, "", map[string]string{})
}

// Multi-segment conversations, compression chains, and invalid-receipt sessions remain unpruned. Subagent cascades count as deleted
// (upstream test_prune_never_active_reports_the_delegate_children_its_delete_cascades_to).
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
			t.Fatalf("NeverActive %v omitted %s", listed, id)
		}
	}
	prunedIs(t, st, "", sessions.NeverActivePrune{Sessions: 3, Deleted: []string{"a-lead", "b-helper", "c-boss"},
		Removed: []string{"a-lead", "b-helper", "c-boss", "c-kid"}})
	left := sessionsLeft(t, st)
	for _, id := range []string{owner, segment, "bad", "root", "cont"} {
		if !slices.Contains(left, id) {
			t.Fatalf("prune deleted %s from multi-segment conversation, remaining %v", id, left)
		}
	}
	for _, id := range []string{"a-lead", "b-helper", "c-boss", "c-kid"} {
		if slices.Contains(left, id) {
			t.Fatalf("prune retained %s: %v", id, left)
		}
	}
}

// Write-time revalidation handles concurrent deletions, profile moves, and newly active sessions
// (upstream test_guarded_row_survives_and_keeps_its_routing_entry).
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
		t.Fatalf("remaining sessions = %v", left)
	}
	routesAre(t, st, "", map[string]string{"agent:main:chatapp:dm:moved-junk": `{"session_id":"moved-junk"}`,
		"agent:main:chatapp:dm:woke-junk": `{"session_id":"woke-junk"}`})
}

// Prune retires hosted documents referenced by settled inputs under the session's profile media root
// (upstream prune_never_active).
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
		t.Fatalf("work-profile never-active sessions = %v, want settled-input session", ids)
	}
	prunedIs(t, st, "work", sessions.NeverActivePrune{Sessions: 1, Deleted: []string{"junk-work"}, Removed: []string{"junk-work"}})
	if n := readCount(t, st, `SELECT COUNT(*) FROM retired_admissions WHERE admission_id = ? AND session_id = 'junk-work'`, row.ID); n != 1 {
		t.Fatalf("retained %d settled-input tombstones, want 1", n)
	}
	candidates, err := ledger{st}.RetiredCandidates(ctx, authority.CandidateMedia)
	if err != nil || len(candidates) != 1 {
		t.Fatalf("RetiredCandidates() = %v, %v, want 1 document", candidates, err)
	}
	sum := sha256.Sum256([]byte(path))
	object, ok := candidates[0].Value.(*jsonx.Object)
	if !ok || candidates[0].Key != hex.EncodeToString(sum[:]) || object.Value("path") != path || object.Value("sha256") != digest {
		t.Fatalf("candidate = %s %s, want path %q under digest", candidates[0].Key, jsonx.Text(candidates[0].Value), path)
	}
}
