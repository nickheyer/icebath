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

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// pruneAll returns a PruneRequest matching all profiles and sessions active before an hour from now.
func pruneAll() *sessionsv1.PruneRequest {
	return &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{ActiveBefore: timestampOf(fromSeconds(now() + 3600))}}
}

// answeredIDs returns the session IDs from out in response order.
func answeredIDs(out *sessionsv1.PruneResponse) []string {
	var ids []string
	for _, session := range out.GetSessions() {
		ids = append(ids, session.GetId())
	}
	return ids
}

// sessionCount returns the number of rows stored for id.
func sessionCount(t *testing.T, st *store, id string) int {
	t.Helper()
	return readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE id = ?`, id)
}

// Prune deletes unlocked conversations, preserves sessions with queued work,
// sets expiry markers by session type, and cleans up expired sweep tombstones.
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
		t.Fatalf("Prune skipped %v, want %s with queued input", out.GetSkipped(), busy)
	}
	listed := answeredIDs(out)
	slices.Sort(listed)
	want := []string{quiet, api}
	slices.Sort(want)
	if out.GetDeleted() != 2 || !slices.Equal(listed, want) {
		t.Fatalf("Prune deleted %d and listed %v, want %v", out.GetDeleted(), listed, want)
	}
	if sessionCount(t, st, busy) != 1 || admStatus(t, st, queued.ID) != "queued:" {
		t.Fatalf("skipped session or its queued input was removed")
	}
	if got := retiredExpires(t, st, quiet); got != "1" {
		t.Fatalf("swept session expires = %q, want 1", got)
	}
	if got := retiredExpires(t, st, api); got != "0" {
		t.Fatalf("swept API session expires = %q, want 0", got)
	}
	if got := retiredExpires(t, st, busy); got != "" {
		t.Fatalf("skipped session expires = %q, want empty", got)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM retired_sessions WHERE session_id = 'aged'`); n != 0 {
		t.Fatalf("aged sweep tombstone was not deleted")
	}
}

// Verify dry-run pruning skips tombstone cleanup while an empty prune still deletes aged tombstones.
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
		t.Fatalf("dry run deleted tombstone")
	}
	out, err := st.Prune(ctx, pruneAll())
	if err != nil || out.GetDeleted() != 0 {
		t.Fatalf("Prune() = %v, %v, want nothing deleted", out, err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM retired_sessions`); n != 0 {
		t.Fatalf("empty prune left aged tombstone behind")
	}
}

// Pins on any conversation segment protect the entire conversation from pruning and archiving.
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
		t.Fatalf("dry run listed %v with %d pinned, %v, want empty list and 1 pinned", answeredIDs(out), out.GetPinned(), err)
	}
	if out, err = st.Prune(ctx, pruneAll()); err != nil || out.GetDeleted() != 0 {
		t.Fatalf("Prune deleted %d, %v, want 0", out.GetDeleted(), err)
	}
	if sessionCount(t, st, "older") != 1 || sessionCount(t, st, "tip") != 1 {
		t.Fatalf("pinned conversation segment was deleted")
	}
	archived, err := st.Archive(ctx, &sessionsv1.Filter{ActiveBefore: timestampOf(fromSeconds(now() + 3600))}, false)
	if err != nil || archived.GetArchived() != 0 || archived.GetPinned() != 1 {
		t.Fatalf("Archive archived %d with %d pinned, %v, want 0 archived and 1 pinned", archived.GetArchived(), archived.GetPinned(), err)
	}
	dry.Filter.IncludePinned = true
	if out, err = st.Prune(ctx, dry); err != nil || !slices.Equal(answeredIDs(out), []string{"tip"}) {
		t.Fatalf("dry run with IncludePinned listed %v, %v, want tip", answeredIDs(out), err)
	}
	if _, err := st.archive(ctx, "tip", true); !errors.Is(err, errArchivePinned) {
		t.Fatalf("idle archive of pinned conversation = %v, want errArchivePinned", err)
	}
}

// Verify pruning records hosted input documents (including paths with lone surrogates) under the profile media root.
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
	// Settled turns have no live owner, so both sessions are eligible for pruning.
	fencedExec(t, st, `UPDATE sessions SET owner = ''`)
	fencedExec(t, st, `DELETE FROM session_turn_leases`)
	out, err := st.Prune(ctx, pruneAll())
	if err != nil || out.GetDeleted() != 2 || len(out.GetSkipped()) != 0 {
		t.Fatalf("Prune() deleted %d and skipped %v, %v, want both deleted", out.GetDeleted(), out.GetSkipped(), err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM admissions`); n != 0 {
		t.Fatalf("Prune left %d inputs in admissions ledger", n)
	}
	candidates, err := ledger{st}.RetiredCandidates(ctx, authority.CandidateMedia)
	if err != nil || len(candidates) != 1 {
		t.Fatalf("RetiredCandidates() = %v, %v, want 1 document", candidates, err)
	}
	sum := sha256.Sum256([]byte(path))
	object, ok := candidates[0].Value.(*jsonx.Object)
	if !ok || candidates[0].Key != hex.EncodeToString(sum[:]) || object.Value("path") != path {
		t.Fatalf("candidate = %s %s, want path %q under digest", candidates[0].Key, jsonx.Text(candidates[0].Value), path)
	}
}

// Verify mediaRoot resolves to the native-inputs folder under the profile's cache documents directory.
func TestMediaRootIsTheNativeInputsOfTheProfile(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	want := fsx.Resolved(filepath.Join(st.config.ProfileDir("work"), "cache", "documents", nativeInputs))
	if got := st.mediaRoot("work"); got != want {
		t.Fatalf("mediaRoot(work) = %s, want %s", got, want)
	}
}

// Verify batches group conversation segments together within pruneBatch without splitting large conversations.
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
		t.Fatalf("batch sizes = %v, want [110 250 11]", sizes)
	}
	// Track which batch index contains each conversation.
	in := map[string]int{}
	for i, batch := range got {
		for _, id := range batch {
			key := cmp.Or(conversations[id], id)
			if at, seen := in[key]; seen && at != i {
				t.Fatalf("conversation %s split across batches %d and %d", key, at, i)
			}
			in[key] = i
		}
	}
	if last := got[2]; last[len(last)-1] != "alone" {
		t.Fatalf("standalone session missing from end of final batch: %v", last)
	}
}

// SweepEmpty removes stale ghost and open empty sessions while leaving young, titled, non-empty, open-tui, or pinned sessions.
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
	row("titled", map[string]any{"title": "saved"})
	row("populated", nil)
	orphanMessage(t, st, "populated", now()-3*day)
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
	if len(said) != 1 || !strings.Contains(said[0], "1 session of client apps that ended with no messages") || sessionCount(t, st, "ghost") != 1 {
		t.Fatalf("dry run output = %v, or modified ghost session", said)
	}
	found, err := st.sweepEmpty(ctx, "", false)
	if err != nil || !slices.Equal(found.Ghosts, []string{"ghost"}) || !slices.Equal(found.StaleOpen, []string{"scheduled"}) || found.StoppedEarly {
		t.Fatalf("sweepEmpty = %+v, %v, want ghost and scheduled", found, err)
	}
	for _, id := range []string{"ghost", "scheduled"} {
		if sessionCount(t, st, id) != 0 || retiredExpires(t, st, id) != "1" {
			t.Fatalf("%s remained or misses sweep expiry marker", id)
		}
	}
	for _, id := range []string{"young", "titled", "populated", "root", "continued", "open-app", "pinned"} {
		if sessionCount(t, st, id) != 1 {
			t.Fatalf("sweep unexpectedly removed %s", id)
		}
	}
	if err := st.SweepEmpty(ctx, &sessionsv1.MaintainRequest{}, progress); err == nil {
		t.Fatalf("SweepEmpty with nothing left returned nil error")
	}
}

// Recovered placeholder sessions expire via idle prune retention and empty sweep rules.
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
		t.Fatal("placeholder idle past retention was not deleted")
	}
	if got := fencedText(t, st, `SELECT source || '|' || (ended_at IS NULL) FROM sessions WHERE id = 'lost-fresh'`); got != recoveredSource+"|1" {
		t.Fatalf("fresh placeholder = %q, want open with %s source", got, recoveredSource)
	}
	orphanRow(t, st, "lost-empty", map[string]any{"conversation_id": "lost-empty", "source": recoveredSource, "surface": recoveredSource,
		"started_at": now() - 2*day, "last_activity_at": now() - 2*day})
	found, err := st.sweepEmpty(ctx, "", false)
	if err != nil || !slices.Equal(found.StaleOpen, []string{"lost-empty"}) || sessionCount(t, st, "lost-fresh") != 1 {
		t.Fatalf("empty sweep = %+v, %v, want only lost-empty", found, err)
	}
}

// Verify pruning explicit IDs deletes through the runtime and sets permanent user tombstones.
func TestCleanUpOfAListingDeletesAsTheUser(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	id := authoritySession(t, st)
	out, err := st.Prune(ctx, &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{Ids: []string{id}}})
	if err != nil || out.GetDeleted() != 1 || !slices.Equal(answeredIDs(out), []string{id}) {
		t.Fatalf("cleanup deleted %d and listed %v, %v, want %s", out.GetDeleted(), answeredIDs(out), err, id)
	}
	if got := retiredExpires(t, st, id); got != "0" {
		t.Fatalf("cleaned up session expires = %q, want 0", got)
	}
}

func TestGuardedPruneKeepsSweepRetention(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	held, swept := authoritySession(t, st), authoritySession(t, st)
	out, err := st.PruneGuarded(t.Context(), pruneAll(), func(id string) bool { return id != held })
	if err != nil || !slices.Equal(answeredIDs(out), []string{swept}) || sessionCount(t, st, held) != 1 || retiredExpires(t, st, swept) != "1" {
		t.Fatalf("guarded sweep returned %v, %v, want only %s with an expiring tombstone", out, err, swept)
	}
}

func TestGuardedPruneRechecksNeverActiveAndCleansRoutes(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	for _, id := range []string{"held", "changed", "stale"} {
		neverActiveRow(t, st, id, map[string]any{"started_at": now() - 40*orphanDay})
	}
	if err := st.SetRoute(t.Context(), "ns", "agent:main:chatapp:dm:stale", `{"session_id":"stale"}`); err != nil {
		t.Fatal(err)
	}
	req := &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{Profile: "default"}, NeverActiveDays: new(30.0)}
	out, err := st.PruneGuarded(t.Context(), req, func(id string) bool {
		if id == "changed" {
			fencedExec(t, st, `UPDATE sessions SET title = 'saved' WHERE id = ?`, id)
		}
		return id != "held"
	})
	if err != nil || !slices.Equal(answeredIDs(out), []string{"stale"}) || out.GetRoutes() != 1 ||
		!slices.Equal(sessionsLeft(t, st), []string{"changed", "held"}) {
		t.Fatalf("guarded prune returned %v, %v, want only stale and its route removed", out, err)
	}
}

// Verify never_active_days pruning deletes old untitled never-active chat sessions for the profile
// and rejects invalid filter fields or negative/NaN day counts.
func TestPruneNeverActiveDays(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	neverActiveRow(t, st, "stale", map[string]any{"started_at": now() - 40*orphanDay})
	neverActiveRow(t, st, "young", map[string]any{"started_at": now() - 10*orphanDay})
	neverActiveRow(t, st, "titled", map[string]any{"title": "saved"})
	neverActiveRow(t, st, "elsewhere", map[string]any{"profile": "work"})
	if err := st.SetRoute(ctx, "ns", "agent:main:chatapp:dm:stale", `{"session_id":"stale"}`); err != nil {
		t.Fatal(err)
	}
	request := func(days float64, dry bool) *sessionsv1.PruneRequest {
		return &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{Profile: "default"}, NeverActiveDays: new(days), DryRun: dry}
	}
	bad := request(30, false)
	bad.Filter.Source = "chatapp"
	for what, refused := range map[string]*sessionsv1.PruneRequest{"non-profile filter": bad, "negative days": request(-1, false),
		"NaN days": request(math.NaN(), false)} {
		_, err := st.Prune(ctx, refused)
		refusedWith(t, err, fault.ReasonInvalidParams, what)
	}
	if left := sessionsLeft(t, st); len(left) != 4 {
		t.Fatalf("refused prune deleted sessions; %v remain", left)
	}
	dry, err := st.Prune(ctx, request(30, true))
	if err != nil || !slices.Equal(answeredIDs(dry), []string{"stale"}) || sessionCount(t, st, "stale") != 1 {
		t.Fatalf("dry run listed %v, %v, want stale and nothing deleted", answeredIDs(dry), err)
	}
	out, err := st.Prune(ctx, request(30, false))
	if err != nil || out.GetDeleted() != 1 || out.GetRoutes() != 1 || !slices.Equal(answeredIDs(out), []string{"stale"}) {
		t.Fatalf("Prune deleted %d with %d routes and listed %v, %v, want stale and 1 route", out.GetDeleted(),
			out.GetRoutes(), answeredIDs(out), err)
	}
	if out, err = st.Prune(ctx, request(0, false)); err != nil || !slices.Equal(answeredIDs(out), []string{"young"}) {
		t.Fatalf("Prune(0 days) listed %v, %v, want young", answeredIDs(out), err)
	}
	if left := sessionsLeft(t, st); !slices.Equal(left, []string{"elsewhere", "titled"}) {
		t.Fatalf("remaining sessions = %v, want [elsewhere titled]", left)
	}
}
