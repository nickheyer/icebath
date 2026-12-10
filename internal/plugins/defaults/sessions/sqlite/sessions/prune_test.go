package sessions

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// pruneAll is a prune of every session of every profile, each last active before a time an hour ahead
func pruneAll() *sessionsv1.PruneRequest {
	return &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{ActiveBefore: timestampOf(fromSeconds(now() + 3600))}}
}

// answeredIDs returns the ids of the sessions a prune answered with, in their order
func answeredIDs(out *sessionsv1.PruneResponse) []string {
	var ids []string
	for _, session := range out.GetSessions() {
		ids = append(ids, session.GetId())
	}
	return ids
}

// sessionCount returns how many rows the store keeps under the id
func sessionCount(t *testing.T, st *store, id string) int {
	t.Helper()
	return readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE id = ?`, id)
}

// A prune sweeps every selected conversation that nothing holds and reports, by its newest session, the one whose queued input is live
// work, which stays whole with its input. A swept id carries a sweep's marker that ages out, an API generation keeps a user's marker for
// good, and the prune reaps a sweep's marker past the retry horizon (upstream test_delete_session_write_guards.py,
// test_chunked_prune.py, prune_retired_tombstones)
func TestPruneSkipsLiveWorkAndMarksWhatItSweeps(t *testing.T) {
	t.Parallel()
	st, l, epoch, busy := admOpen(t)
	ctx := t.Context()
	quiet := authoritySession(t, st)
	const api = "api-0123456789abcdef"
	orphanRow(t, st, api, map[string]any{"source": authority.APISource, "surface": authority.APISource, "conversation_id": api,
		"started_at": now() - 7200})
	queued := admAdmit(t, l, admInput(epoch, busy, "queued", "wait for me"), true)
	fencedExec(t, st, `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES ('aged', ?, 1)`, beyondHorizon())
	out, err := st.Prune(ctx, pruneAll())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(out.GetSkipped(), []string{busy}) {
		t.Fatalf("the prune skipped %v, want %s with its queued input", out.GetSkipped(), busy)
	}
	listed := answeredIDs(out)
	slices.Sort(listed)
	want := []string{quiet, api}
	slices.Sort(want)
	if out.GetDeleted() != 2 || !slices.Equal(listed, want) {
		t.Fatalf("the prune deleted %d and listed %v, want %v", out.GetDeleted(), listed, want)
	}
	if sessionCount(t, st, busy) != 1 || admStatus(t, st, queued.ID) != "queued:" {
		t.Fatalf("the skipped session or its queued input went")
	}
	if got := retiredExpires(t, st, quiet); got != "1" {
		t.Fatalf("the swept session carries the marker %q, want a sweep's", got)
	}
	if got := retiredExpires(t, st, api); got != "0" {
		t.Fatalf("the swept API generation carries the marker %q, want a user's", got)
	}
	if got := retiredExpires(t, st, busy); got != "" {
		t.Fatalf("the skipped session carries the marker %q", got)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM retired_sessions WHERE session_id = 'aged'`); n != 0 {
		t.Fatalf("the sweep's marker past the retry horizon stayed")
	}
}

// A prune that selects nothing still reaps the sweep markers past the retry horizon, and a dry run writes nothing
func TestPruneReapsTombstonesWhenItSelectsNothing(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	fencedExec(t, st, `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES ('aged', ?, 1)`, beyondHorizon())
	dry := pruneAll()
	dry.DryRun = true
	if _, err := st.Prune(ctx, dry); err != nil {
		t.Fatal(err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM retired_sessions`); n != 1 {
		t.Fatalf("a dry run reaped the marker")
	}
	out, err := st.Prune(ctx, pruneAll())
	if err != nil || out.GetDeleted() != 0 {
		t.Fatalf("Prune() = %v, %v, want nothing deleted", out, err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM retired_sessions`); n != 0 {
		t.Fatalf("a prune that selected nothing left the aged marker")
	}
}

// A pin on any segment of a conversation keeps the whole conversation out of a prune and an archive, counted as pinned, and a prune that
// takes pinned sessions lists it (upstream _not_pinned_sql with its pinned tail, test_maintenance_contract.py pinned continuations)
func TestAPinOnAnySegmentKeepsTheConversation(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	orphanRow(t, st, "older", map[string]any{"conversation_id": "talk", "pinned": 1, "started_at": now() - 7200, "ended_at": now() - 3600,
		"end_reason": sessions.EndCompression})
	orphanRow(t, st, "tip", map[string]any{"conversation_id": "talk", "parent_session_id": "older", "relation": sessions.RelationContinuation,
		"started_at": now() - 3600})
	dry := pruneAll()
	dry.DryRun = true
	out, err := st.Prune(ctx, dry)
	if err != nil || len(out.GetSessions()) != 0 || out.GetPinned() != 1 {
		t.Fatalf("the dry run listed %v with %d pinned, %v, want none listed and one pinned", answeredIDs(out), out.GetPinned(), err)
	}
	if out, err = st.Prune(ctx, pruneAll()); err != nil || out.GetDeleted() != 0 {
		t.Fatalf("the prune deleted %d, %v, want nothing", out.GetDeleted(), err)
	}
	if sessionCount(t, st, "older") != 1 || sessionCount(t, st, "tip") != 1 {
		t.Fatalf("a segment of the pinned conversation went")
	}
	archived, err := st.Archive(ctx, &sessionsv1.Filter{ActiveBefore: timestampOf(fromSeconds(now() + 3600))}, false)
	if err != nil || archived.GetArchived() != 0 || archived.GetPinned() != 1 {
		t.Fatalf("the archive archived %d with %d pinned, %v, want none and one pinned", archived.GetArchived(), archived.GetPinned(), err)
	}
	dry.Filter.IncludePinned = true
	if out, err = st.Prune(ctx, dry); err != nil || !slices.Equal(answeredIDs(out), []string{"tip"}) {
		t.Fatalf("a dry run with pinned sessions listed %v, %v, want the tip", answeredIDs(out), err)
	}
	if _, err := st.archive(ctx, "tip", true); !errors.Is(err, errArchivePinned) {
		t.Fatalf("the idle archive of a pinned conversation gave %v, want errArchivePinned", err)
	}
}

// The prune sweep records the hosted documents of the inputs of the sessions it removes under the media root of their profile, as an
// explicit delete does, and a document path with a lone surrogate does not stop it (upstream test_runtime_admission.py
// test_a_stored_surrogate_document_path_does_not_abort_the_prune_sweep, maintenance.py prune_sessions media_root)
func TestPruneRecordsHostedDocumentsUnderTheProfileMediaRoot(t *testing.T) {
	t.Parallel()
	st, l, epoch, first := admOpen(t)
	ctx := t.Context()
	second := authoritySession(t, st)
	root := st.mediaRoot("default")
	path := filepath.Join(root, strings.Repeat("c", 64), "report \xed\xb3\x83.pdf")
	for _, in := range []authority.Input{
		admInput(epoch, first, "hosted:room:1", "see"+ledgerHostedLine+path+"\n"),
		admInput(epoch, second, "plain", "fine"),
	} {
		row := admAdmit(t, l, in, true)
		admSettle(t, l, admClaim(t, l, epoch, in.Session, row.ID))
	}
	// The settled turns leave nothing a process runs, so the prune selects both sessions
	fencedExec(t, st, `UPDATE sessions SET owner = ''`)
	fencedExec(t, st, `DELETE FROM session_turn_leases`)
	out, err := st.Prune(ctx, pruneAll())
	if err != nil || out.GetDeleted() != 2 || len(out.GetSkipped()) != 0 {
		t.Fatalf("Prune() deleted %d and skipped %v, %v, want both deleted", out.GetDeleted(), out.GetSkipped(), err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM admissions`); n != 0 {
		t.Fatalf("the prune left %d inputs in the ledger", n)
	}
	candidates, err := ledger{st}.RetiredCandidates(ctx, authority.CandidateMedia)
	if err != nil || len(candidates) != 1 {
		t.Fatalf("RetiredCandidates() = %v, %v, want the one document", candidates, err)
	}
	sum := sha256.Sum256([]byte(path))
	object, ok := candidates[0].Value.(*jsonx.Object)
	if !ok || candidates[0].Key != hex.EncodeToString(sum[:]) || object.Value("path") != path {
		t.Fatalf("the candidate is %s %s, want the path %q under its digest", candidates[0].Key, jsonx.Text(candidates[0].Value), path)
	}
}

// The media root of a profile is the native inputs folder among the documents of the profile folder
func TestMediaRootIsTheNativeInputsOfTheProfile(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	want := fsx.Resolved(filepath.Join(st.config.ProfileDir("work"), "cache", "documents", nativeInputs))
	if got := st.mediaRoot("work"); got != want {
		t.Fatalf("the media root of work is %s, want %s", got, want)
	}
}

// Batches keep the sessions of one conversation together in the order first seen, pack small conversations into one batch of at most
// pruneBatch sessions, give a larger conversation a batch of its own, and take each session once (upstream test_chunked_prune.py
// _group_lineage_batches)
func TestBatchesKeepConversationsWhole(t *testing.T) {
	t.Parallel()
	conversations := map[string]string{}
	var ids []string
	add := func(conversation string, n int) {
		for i := range n {
			id := fmt.Sprintf("%s-%d", conversation, i)
			conversations[id] = conversation
			ids = append(ids, id)
		}
	}
	add("small", 50)
	add("medium", 60)
	add("big", 250)
	add("tail", 10)
	ids = append(ids, "alone", ids[0])
	got := batches(ids, conversations)
	sizes := make([]int, len(got))
	for i, batch := range got {
		sizes[i] = len(batch)
	}
	if !slices.Equal(sizes, []int{110, 250, 11}) {
		t.Fatalf("the batches hold %v sessions, want 110, 250 and 11", sizes)
	}
	// in names the batch that holds each conversation
	in := map[string]int{}
	for i, batch := range got {
		for _, id := range batch {
			key := cmp.Or(conversations[id], id)
			if at, seen := in[key]; seen && at != i {
				t.Fatalf("the conversation %s is split across batches %d and %d", key, at, i)
			}
			in[key] = i
		}
	}
	if last := got[2]; last[len(last)-1] != "alone" {
		t.Fatalf("the session no conversation names is not its own group at the end: %v", last)
	}
}

// The empty sweep removes a terminal app session that ended a day ago with no title and no message and an open session a schedule left
// empty for a day, each with a sweep's marker, and leaves a young or titled one, one with a message, one a kept continuation continues,
// an open terminal app session and a pinned one. A dry run only reports them (upstream prune_empty_ghost_sessions,
// prune_stale_open_empty_sessions, test_chunked_prune.py ghost prune keeps the compression root)
func TestSweepEmptyRemovesGhostsAndStaleOpenSessions(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	day := emptyAge.Seconds()
	row := func(id string, columns map[string]any) {
		t.Helper()
		values := map[string]any{"conversation_id": id, "source": "tui", "surface": "tui", "started_at": now() - 3*day,
			"ended_at": now() - 2*day}
		for key, value := range columns {
			values[key] = value
		}
		orphanRow(t, st, id, values)
	}
	row("ghost", nil)
	row("young", map[string]any{"started_at": now() - 60, "ended_at": now() - 30})
	row("titled", map[string]any{"title": "kept"})
	row("spoken", nil)
	orphanMessage(t, st, "spoken", now()-3*day)
	row("root", map[string]any{"end_reason": sessions.EndCompression})
	row("continued", map[string]any{"conversation_id": "root", "parent_session_id": "root", "relation": sessions.RelationContinuation})
	orphanMessage(t, st, "continued", now()-2*day)
	row("scheduled", map[string]any{"source": "cron", "surface": "cron", "ended_at": nil})
	row("open-app", map[string]any{"ended_at": nil})
	row("pinned", map[string]any{"source": "cron", "surface": "cron", "ended_at": nil, "pinned": 1})
	var said []string
	progress := func(line string, _ sessions.Tone) { said = append(said, line) }
	if err := st.SweepEmpty(ctx, &sessionsv1.MaintainRequest{DryRun: true}, progress); err != nil {
		t.Fatal(err)
	}
	if len(said) != 1 || !strings.Contains(said[0], "1 session of the terminal app") || sessionCount(t, st, "ghost") != 1 {
		t.Fatalf("the dry run said %v and wrote", said)
	}
	found, err := st.sweepEmpty(ctx, "", false)
	if err != nil || !slices.Equal(found.Ghosts, []string{"ghost"}) || !slices.Equal(found.StaleOpen, []string{"scheduled"}) || found.StoppedEarly {
		t.Fatalf("the sweep removed %+v, %v, want the ghost and the scheduled session", found, err)
	}
	for _, id := range []string{"ghost", "scheduled"} {
		if sessionCount(t, st, id) != 0 || retiredExpires(t, st, id) != "1" {
			t.Fatalf("%s stayed or lacks a sweep's marker", id)
		}
	}
	for _, id := range []string{"young", "titled", "spoken", "root", "continued", "open-app", "pinned"} {
		if sessionCount(t, st, id) != 1 {
			t.Fatalf("the sweep removed %s", id)
		}
	}
	if err := st.SweepEmpty(ctx, &sessionsv1.MaintainRequest{}, progress); err == nil {
		t.Fatalf("a sweep with nothing left to remove did not say so")
	}
}

// The stand-in sessions a rescue makes never stay for good: the prune of the automatic cleanup, which takes an open session by how long it
// was idle, removes a stand-in last active before the retention, and a fresh one stays open as a rescue left it; an untitled open one with
// no message goes with the empty sweep once a day old, as the other sources a person never ends do (upstream
// test_sweep_orphaned_sessions.py:606 and :630, the two tests of the sessions a rescue makes, issue 114730)
func TestRescueStandInsAgeOut(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	day := emptyAge.Seconds()
	for i, standIn := range []struct {
		id string
		at float64
	}{{"lost-old", now() - 200*day}, {"lost-fresh", now() - 60}} {
		orphanRow(t, st, standIn.id, map[string]any{"conversation_id": standIn.id, "source": recoveredSource, "surface": recoveredSource,
			"title": fmt.Sprintf(standInTitle, i+1), "started_at": standIn.at, "last_activity_at": standIn.at})
		orphanMessage(t, st, standIn.id, standIn.at)
	}
	retention := fromSeconds(now() - 90*day)
	if _, err := st.Prune(ctx, &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{ActiveBefore: timestampOf(retention)}}); err != nil {
		t.Fatal(err)
	}
	if sessionCount(t, st, "lost-old") != 0 {
		t.Fatal("the stand-in idle past the retention stays")
	}
	if got := fencedText(t, st, `SELECT source || '|' || (ended_at IS NULL) FROM sessions WHERE id = 'lost-fresh'`); got != recoveredSource+"|1" {
		t.Fatalf("the fresh stand-in reads %q, want it open with its source", got)
	}
	orphanRow(t, st, "lost-empty", map[string]any{"conversation_id": "lost-empty", "source": recoveredSource, "surface": recoveredSource,
		"started_at": now() - 2*day, "last_activity_at": now() - 2*day})
	found, err := st.sweepEmpty(ctx, "", false)
	if err != nil || !slices.Equal(found.StaleOpen, []string{"lost-empty"}) || sessionCount(t, st, "lost-fresh") != 1 {
		t.Fatalf("the empty sweep removed %+v, %v, want the untitled empty stand-in alone", found, err)
	}
}

// A clean-up of listed sessions deletes each one through the runtime delete, which retires its id for good as a user's delete does
func TestCleanUpOfAListingDeletesAsTheUser(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	id := authoritySession(t, st)
	out, err := st.Prune(ctx, &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{Ids: []string{id}}})
	if err != nil || out.GetDeleted() != 1 || !slices.Equal(answeredIDs(out), []string{id}) {
		t.Fatalf("the clean-up deleted %d and listed %v, %v, want %s", out.GetDeleted(), answeredIDs(out), err, id)
	}
	if got := retiredExpires(t, st, id); got != "0" {
		t.Fatalf("the cleaned up session carries the marker %q, want a user's", got)
	}
}

// The prune of sessions that never ran a turn lists and deletes the keyed open sessions of the profile started more than the days ago,
// counting the routes that went with them, leaves a younger, a titled and another profile's session, takes every such session of the
// profile for 0 days, and refuses a filter beyond the profile and a count of days that is negative or not a number without deleting
// anything (upstream gateway/session_prune.py never_active_days)
func TestPruneNeverActiveDays(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	neverActiveRow(t, st, "stale", map[string]any{"started_at": now() - 40*orphanDay})
	neverActiveRow(t, st, "young", map[string]any{"started_at": now() - 10*orphanDay})
	neverActiveRow(t, st, "titled", map[string]any{"title": "kept"})
	neverActiveRow(t, st, "elsewhere", map[string]any{"profile": "work"})
	if err := st.SetRoute(ctx, "ns", "agent:main:chatapp:dm:stale", `{"session_id":"stale"}`); err != nil {
		t.Fatal(err)
	}
	request := func(days float64, dry bool) *sessionsv1.PruneRequest {
		return &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{Profile: "default"}, NeverActiveDays: new(days), DryRun: dry}
	}
	bad := request(30, false)
	bad.Filter.Source = "chatapp"
	for what, refused := range map[string]*sessionsv1.PruneRequest{"a filter beyond the profile": bad, "negative days": request(-1, false),
		"days that are not a number": request(math.NaN(), false)} {
		_, err := st.Prune(ctx, refused)
		refusedWith(t, err, fault.ReasonInvalidParams, what)
	}
	if left := sessionsLeft(t, st); len(left) != 4 {
		t.Fatalf("a refused prune deleted sessions, %v are left", left)
	}
	dry, err := st.Prune(ctx, request(30, true))
	if err != nil || !slices.Equal(answeredIDs(dry), []string{"stale"}) || sessionCount(t, st, "stale") != 1 {
		t.Fatalf("the dry run listed %v, %v, want the stale session and nothing deleted", answeredIDs(dry), err)
	}
	out, err := st.Prune(ctx, request(30, false))
	if err != nil || out.GetDeleted() != 1 || out.GetRoutes() != 1 || !slices.Equal(answeredIDs(out), []string{"stale"}) {
		t.Fatalf("the prune deleted %d with %d routes and listed %v, %v, want the stale session and its route", out.GetDeleted(),
			out.GetRoutes(), answeredIDs(out), err)
	}
	if out, err = st.Prune(ctx, request(0, false)); err != nil || !slices.Equal(answeredIDs(out), []string{"young"}) {
		t.Fatalf("a prune of 0 days listed %v, %v, want the young session", answeredIDs(out), err)
	}
	if left := sessionsLeft(t, st); !slices.Equal(left, []string{"elsewhere", "titled"}) {
		t.Fatalf("the prunes left %v, want the titled session and the session of the work profile", left)
	}
}
