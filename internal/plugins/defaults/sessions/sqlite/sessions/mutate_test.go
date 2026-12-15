package sessions

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// mutCounters returns the current runtime revision and generation for session id.
func mutCounters(t *testing.T, st *store, id string) (authority.Revision, authority.Generation) {
	t.Helper()
	read, err := st.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return authority.Revision(read.GetRuntimeRevision()), authority.Generation(read.GetRuntimeGeneration())
}

// mutSend executes command against session with explicit request, revision, and generation.
func mutSend(t *testing.T, st *store, epoch authority.Epoch, session, request string, revision authority.Revision,
	generation authority.Generation, command authority.Command) (authority.Mutated, error) {
	t.Helper()
	return runtimes{st}.Mutate(t.Context(), epoch, authority.Mutation{MutationRequest: authority.MutationRequest{Principal: "local:p",
		Session: session, Request: request, Revision: revision, Generation: &generation, Command: command}})
}

// mutNow executes command using the session's current runtime counters.
func mutNow(t *testing.T, st *store, epoch authority.Epoch, session, request string, command authority.Command) authority.Mutated {
	t.Helper()
	revision, generation := mutCounters(t, st, session)
	out, err := mutSend(t, st, epoch, session, request, revision, generation, command)
	if err != nil {
		t.Fatalf("%s of %s: %v", command.Operation(), session, err)
	}
	return out
}

// mutReason extracts the fault refusal reason from err, or empty if none.
func mutReason(err error) string {
	refusal, ok := fault.Refused(err)
	if !ok {
		return ""
	}
	return refusal.Reason
}

// mutTitle returns the stored title for session id.
func mutTitle(t *testing.T, st *store, id string) string {
	t.Helper()
	return fencedText(t, st, `SELECT title FROM sessions WHERE id = ?`, id)
}

// Verify Mutate replays exact retries by request ID, rejects digest mismatches with admission_conflict,
// and rejects stale revisions, stale generations, or retired epochs.
func TestMutateReplaysAnExactRetryByRequestID(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "mutate")
	id := authoritySession(t, st)
	first, err := mutSend(t, st, epoch, id, "req-1", 0, 0, authority.Rename{Title: "First"})
	if err != nil {
		t.Fatal(err)
	}
	// The receipt keeps the fence the request was checked against, which a retry that names none is fenced with again.
	want := map[string]any{"session_id": id, "revision": int64(1), "execution_generation": int64(0), "operation": "rename", "title": "First",
		"expected_revision": int64(0), "expected_generation": int64(0)}
	if first.Replayed || first.Gone != nil || !jsonx.Equal(first.Result, want) {
		t.Fatalf("rename returned %+v, want %v", first, want)
	}
	retry, err := mutSend(t, st, epoch, id, "req-1", 0, 0, authority.Rename{Title: "First"})
	if err != nil || !retry.Replayed || retry.Gone != nil || !jsonx.Equal(retry.Result, first.Result) {
		t.Fatalf("exact retry returned %+v, %v, want stored result", retry, err)
	}
	if _, err := mutSend(t, st, epoch, id, "req-1", 0, 0, authority.Rename{Title: "Second"}); mutReason(err) != fault.ReasonAdmissionConflict {
		t.Fatalf("reused request ID returned %v, want admission_conflict", err)
	}
	_, err = mutSend(t, st, epoch, id, "req-2", 0, 0, authority.Rename{Title: "Second"})
	if stale, ok := errors.AsType[*fault.Stale](err); !ok || stale.Kind != fault.RevisionConflict {
		t.Fatalf("stale revision returned %v, want revision_conflict", err)
	}
	if _, err := mutSend(t, st, epoch, id, "req-3", 1, 4, authority.Rename{Title: "Second"}); mutReason(err) != fault.ReasonStaleGeneration {
		t.Fatalf("stale generation returned %v, want stale_generation", err)
	}
	if got := mutTitle(t, st, id); got != "First" {
		t.Fatalf("title after refused mutations = %q, want First", got)
	}
	// A newer epoch fences retries under the retired epoch while still replaying under the active epoch.
	later := begunEpoch(t, st, "mutate")
	if _, err := mutSend(t, st, epoch, id, "req-1", 0, 0, authority.Rename{Title: "First"}); !errors.Is(err, fault.ErrStaleEpoch) {
		t.Fatalf("retry under retired epoch returned %v, want stale_epoch", err)
	}
	if again, err := mutSend(t, st, later, id, "req-1", 0, 0, authority.Rename{Title: "First"}); err != nil || !again.Replayed {
		t.Fatalf("retry under live epoch returned %+v, %v, want replay", again, err)
	}
	if held, err := (runtimes{st}).HasMutationReceipt(t.Context(), "local:p", id, "req-1"); err != nil || !held {
		t.Fatalf("HasMutationReceipt(req-1) = %v, %v, want true", held, err)
	}
}

// Verify pre-store validation failures reject before writing a receipt.
func TestMutateRefusesBeforeTheStoreWithoutAReceipt(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "mutate")
	id := authoritySession(t, st)
	_, err := runtimes{st}.Mutate(t.Context(), epoch, authority.Mutation{MutationRequest: authority.MutationRequest{Principal: "local:p",
		Session: id, Request: "req-delete", Command: authority.Delete{}}})
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "expected_generation" {
		t.Fatalf("delete without generation returned %v, want invalid_params for expected_generation", err)
	}
	if held, err := (runtimes{st}).HasMutationReceipt(t.Context(), "local:p", id, "req-delete"); err != nil || held {
		t.Fatalf("HasMutationReceipt after refusal = %v, %v, want false", held, err)
	}
	if _, err := st.Get(t.Context(), id); err != nil {
		t.Fatalf("refused delete removed session: %v", err)
	}
}

// Verify KeepPinned deletes reject pinned sessions unless a guard refuses first,
// and plain deletes remove the session and emit a GoneDelete event.
func TestMutateKeepPinnedDeleteRefusesAPinnedSession(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "mutate")
	id := authoritySession(t, st)
	pinned := mutNow(t, st, epoch, id, "req-pin", authority.Sidebar{Pinned: new(true)})
	if !jsonx.Equal(pinned.Result["pinned"], true) || pinned.Gone != nil {
		t.Fatalf("pin returned %+v", pinned)
	}
	revision, generation := mutCounters(t, st, id)
	keep := authority.Delete{KeepPinned: new(true)}
	if _, err := mutSend(t, st, epoch, id, "req-keep", revision, generation, keep); mutReason(err) != fault.ReasonSessionPinned {
		t.Fatalf("KeepPinned delete returned %v, want session_pinned", err)
	}
	guard := &authority.GateRefusal{Reason: fault.ReasonCoordinationRequired, Field: "session_id", Detail: "owner refused"}
	_, err := runtimes{st}.Mutate(t.Context(), epoch, authority.Mutation{MutationRequest: authority.MutationRequest{Principal: "local:p",
		Session: id, Request: "req-guarded", Revision: revision, Generation: &generation, Command: keep, Guard: guard}})
	if mutReason(err) != fault.ReasonCoordinationRequired {
		t.Fatalf("guarded KeepPinned delete returned %v, want guard refusal", err)
	}
	for _, request := range []string{"req-keep", "req-guarded"} {
		if held, err := (runtimes{st}).HasMutationReceipt(t.Context(), "local:p", id, request); err != nil || held {
			t.Fatalf("HasMutationReceipt(%s) = %v, %v, want false", request, held, err)
		}
	}
	if _, err := st.Get(t.Context(), id); err != nil {
		t.Fatalf("refused deletes removed session: %v", err)
	}
	out, err := mutSend(t, st, epoch, id, "req-delete", revision, generation, authority.Delete{})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"session_id": id, "revision": int64(revision) + 1, "execution_generation": int64(generation), "operation": "delete",
		"deleted_ids": []any{id}, "expected_revision": int64(revision), "expected_generation": int64(generation)}
	if !jsonx.Equal(out.Result, want) || out.Gone == nil || out.Gone.Reason != authority.GoneDelete || !slices.Equal(out.Gone.Sessions, []string{id}) {
		t.Fatalf("delete returned %+v, want %v and GoneDelete", out, want)
	}
	if retired, err := st.RetiredSession(t.Context(), id); err != nil || !retired {
		t.Fatalf("RetiredSession after delete = %v, %v, want true", retired, err)
	}
}

// Verify post-commit delete side effects (watchers, OnOwning, divert cleanup, media retirement)
// execute once and are skipped on exact retry.
func TestMutateDeleteRunsWhatADeleteOwesAfterItsCommit(t *testing.T) {
	st, l, epoch, id := admOpen(t)
	ctx := t.Context()
	digest := strings.Repeat("c", 64)
	document := filepath.Join(st.mediaRoot("default"), digest, "doc.pdf")
	row := admAdmit(t, l, admInput(epoch, id, "hosted:room:1", "q"+ledgerHostedLine+document+"\n"), true)
	if _, err := l.Cancel(ctx, epoch, row.ID); err != nil {
		t.Fatalf("Cancel(%s): %v", row.ID, err)
	}
	left, err := sessions.Divert(st.config.Dir(), id, &sessionsv1.Message{Text: "kept for " + id})
	if err != nil {
		t.Fatal(err)
	}
	var owning atomic.Int32
	st.registry.OnOwning(func() { owning.Add(1) })
	changes, stop := st.Subscribe()
	defer stop()
	revision, generation := mutCounters(t, st, id)
	out, err := mutSend(t, st, epoch, id, "req-delete", revision, generation, authority.Delete{})
	if err != nil || out.Replayed || out.Gone == nil || out.Gone.Reason != authority.GoneDelete || !slices.Equal(out.Gone.Sessions, []string{id}) {
		t.Fatalf("delete returned %+v, %v, want GoneDelete for %s", out, err, id)
	}
	if told := lifecycleTold(t, changes); !slices.Equal(told, []string{id}) {
		t.Fatalf("watcher notified %v, want %s", told, id)
	}
	if got := owning.Load(); got != 1 {
		t.Fatalf("OnOwning fired %d times, want 1", got)
	}
	if _, err := os.Stat(left); !os.IsNotExist(err) {
		t.Fatalf("delete hooks left diverted file behind: %v", err)
	}
	listed, err := ledger{st}.RetiredCandidates(ctx, authority.CandidateMedia)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 {
		t.Fatalf("recorded %d media candidates, want 1", len(listed))
	}
	if object, _ := listed[0].Value.(*jsonx.Object); object == nil || jsonx.Text(object.Value("path")) != document ||
		jsonx.Text(object.Value("sha256")) != digest {
		t.Fatalf("recorded media candidate %v, want %s under profile media root", listed[0].Value, document)
	}
	replay, err := mutSend(t, st, epoch, id, "req-delete", revision, generation, authority.Delete{})
	if err != nil || !replay.Replayed || replay.Gone != nil || !jsonx.Equal(replay.Result, out.Result) {
		t.Fatalf("exact retry returned %+v, %v, want %v", replay, err, out.Result)
	}
	if got := owning.Load(); got != 1 {
		t.Fatalf("exact retry re-fired OnOwning (%d total calls)", got)
	}
}

// Verify Sidebar updates propagate across conversation segments, emit GoneArchive once, and keep hidden flags when pinning.
func TestMutateSidebarCoversTheConversation(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "mutate")
	root := authoritySession(t, st)
	if err := st.Own(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	tip := continuedFrom(t, st, root)
	if err := st.Disown(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	before := map[string]authority.Revision{}
	for _, id := range []string{root, tip} {
		before[id], _ = mutCounters(t, st, id)
	}
	out := mutNow(t, st, epoch, root, "req-archive", authority.Sidebar{Archived: new(true)})
	if out.Gone == nil || out.Gone.Reason != authority.GoneArchive || !slices.Equal(out.Gone.Sessions, slices.Sorted(slices.Values([]string{root, tip}))) {
		t.Fatalf("first archive Gone = %+v, want GoneArchive for both sessions", out.Gone)
	}
	for _, id := range []string{root, tip} {
		if got, _ := mutCounters(t, st, id); got != before[id]+1 {
			t.Errorf("%s revision = %d, want %d", id, got, before[id]+1)
		}
		if fencedText(t, st, `SELECT archived FROM sessions WHERE id = ?`, id) != "1" {
			t.Errorf("%s remained unarchived", id)
		}
	}
	if again := mutNow(t, st, epoch, root, "req-archive-again", authority.Archive{Archived: true}); again.Gone != nil {
		t.Fatalf("second archive Gone = %+v, want nil", again.Gone)
	}
	fencedExec(t, st, `UPDATE sessions SET hidden = 1`)
	mutNow(t, st, epoch, root, "req-pin", authority.Sidebar{Pinned: new(true)})
	if fencedText(t, st, `SELECT hidden FROM sessions WHERE id = ?`, tip) != "1" {
		t.Fatal("pinning cleared hidden flag")
	}
}

// Verify Rename targets the active compression tip while advancing the addressed segment's revision.
func TestMutateRenameLandsOnTheTip(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "mutate")
	root := authoritySession(t, st)
	if err := st.Own(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	tip := continuedFrom(t, st, root)
	if err := st.Disown(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	out := mutNow(t, st, epoch, root, "req-1", authority.Rename{Title: "Topic"})
	if got, _ := mutCounters(t, st, root); !jsonx.Equal(out.Result["title"], "Topic") || !jsonx.Equal(out.Result["revision"], int64(got)) {
		t.Fatalf("rename via root returned %v, want Topic and revision %d", out.Result, got)
	}
	if mutTitle(t, st, tip) != "Topic" || mutTitle(t, st, root) != "" {
		t.Fatalf("tip=%q, root=%q; want Topic on tip only", mutTitle(t, st, tip), mutTitle(t, st, root))
	}
	mutNow(t, st, epoch, root, "req-2", authority.Rename{Title: "Topic again"})
	if got := mutTitle(t, st, tip); got != "Topic again" {
		t.Fatalf("second rename left tip=%q", got)
	}
	fencedExec(t, st, `UPDATE sessions SET title = NULL, title_source = NULL WHERE id = ?`, tip)
	fencedExec(t, st, `UPDATE sessions SET title = 'Old name', title_source = 'user' WHERE id = ?`, root)
	mutNow(t, st, epoch, root, "req-3", authority.Rename{Title: "Old name"})
	if mutTitle(t, st, tip) != "Old name" || mutTitle(t, st, root) != "" {
		t.Fatalf("ancestor title did not move to tip: tip=%q, root=%q", mutTitle(t, st, tip), mutTitle(t, st, root))
	}
	stale, staleGeneration := mutCounters(t, st, root)
	mutNow(t, st, epoch, tip, "req-other", authority.Rename{Title: "Other client"})
	_, err := mutSend(t, st, epoch, root, "req-4", stale, staleGeneration, authority.Rename{Title: "Late"})
	if s, ok := errors.AsType[*fault.Stale](err); !ok || s.Kind != fault.RevisionConflict {
		t.Fatalf("stale root rename returned %v, want revision_conflict", err)
	}
	if got := mutTitle(t, st, tip); got != "Other client" {
		t.Fatalf("refused rename overwrote tip=%q", got)
	}
}

// Verify empty renames clear ancestor titles, stealing a title bumps the previous owner's revision,
// and clearing a hidden Bot Session is rejected.
func TestMutateRenameClearsAndFreesTitles(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "mutate")
	root := authoritySession(t, st)
	if err := st.Own(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	tip := continuedFrom(t, st, root)
	if err := st.Disown(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `UPDATE sessions SET title = 'Kept', title_source = 'user' WHERE id = ?`, root)
	out := mutNow(t, st, epoch, root, "req-clear", authority.Rename{Title: ""})
	if out.Result["title"] != nil || mutTitle(t, st, root) != "" || mutTitle(t, st, tip) != "" {
		t.Fatalf("clear returned %v, root=%q, tip=%q", out.Result["title"], mutTitle(t, st, root), mutTitle(t, st, tip))
	}
	other := authoritySession(t, st)
	fencedExec(t, st, `UPDATE sessions SET title = 'Freed', title_source = 'user', ended_at = 1 WHERE id = ?`, other)
	held, _ := mutCounters(t, st, other)
	mutNow(t, st, epoch, tip, "req-take", authority.Rename{Title: "Freed"})
	if got, _ := mutCounters(t, st, other); mutTitle(t, st, other) != "" || got != held+1 {
		t.Fatalf("previous owner title=%q revision=%d, want empty at %d", mutTitle(t, st, other), got, held+1)
	}
	bot := authoritySession(t, st)
	if err := st.Own(t.Context(), bot); err != nil {
		t.Fatal(err)
	}
	botTip := continuedFrom(t, st, bot)
	if err := st.Disown(t.Context(), bot); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `UPDATE sessions SET title = NULL, title_source = NULL WHERE id = ?`, botTip)
	fencedExec(t, st, `UPDATE sessions SET title = ?, title_source = 'user', hidden = 1 WHERE id = ?`, sessions.BotChat, bot)
	revision, generation := mutCounters(t, st, bot)
	_, err := mutSend(t, st, epoch, bot, "req-bot", revision, generation, authority.Rename{Title: ""})
	if _, ok := errors.AsType[*sessions.BotChatLocked](err); !ok {
		t.Fatalf("clearing hidden Bot Session returned %v, want BotChatLocked", err)
	}
	if found, err := st.Titled(t.Context(), "default", sessions.BotChat); err != nil || found.GetId() != bot {
		t.Fatalf("Bot Session lookup failed: %v, %v", found, err)
	}
}

// Verify Rewind returns the typed target message and updated counters, rejecting repeated rewinds to the same target.
func TestMutateRewindAnswersTheTypedTarget(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "mutate")
	id, list := turnDialogue(t, st)
	_, before := mutCounters(t, st, id)
	out := mutNow(t, st, epoch, id, "req-rewind", authority.Rewind{Target: list[2].GetId()})
	target, _ := out.Result["target_message"].(map[string]any)
	if !jsonx.Equal(out.Result["rewound_count"], int64(4)) || !jsonx.Equal(out.Result["new_head_id"], list[1].GetId()) ||
		out.Result["replacement_message_id"] != nil || target["text"] != "u2" {
		t.Fatalf("rewind returned %v", out.Result)
	}
	if _, after := mutCounters(t, st, id); after != before+1 || !jsonx.Equal(out.Result["execution_generation"], int64(after)) {
		t.Fatalf("generation = %d, want %d in session and result %v", after, before+1, out.Result)
	}
	revision, generation := mutCounters(t, st, id)
	_, err := mutSend(t, st, epoch, id, "req-again", revision, generation, authority.Rewind{Target: list[2].GetId()})
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "target_message_id" ||
		strings.HasPrefix(refusal.Detail, authority.CompactedPrefix) {
		t.Fatalf("second rewind returned %v, want invalid_params for target_message_id", err)
	}
}

// Verify Import inserts new sessions, skips existing ones, and rejects mismatched primary IDs or deleted sessions.
func TestMutateImportStoresSkipsAndRefuses(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "mutate")
	existing := authoritySession(t, st)
	entry := func(id string) *jsonx.Object {
		object := jsonx.NewObject()
		object.Set("id", id)
		object.Set("profile_name", "default")
		object.Set("source", "cli")
		object.Set("messages", []any{})
		return object
	}
	// New sessions have no generation yet; sending one would fail with stale_generation.
	imported := func(session, request string, entries ...any) (authority.Mutated, error) {
		return runtimes{st}.Mutate(t.Context(), epoch, authority.Mutation{MutationRequest: authority.MutationRequest{Principal: "local:p",
			Session: session, Request: request, Command: authority.Import{Sessions: entries}}})
	}
	fresh := "import-fresh"
	out, err := imported(fresh, "req-import", entry(fresh), entry(existing))
	if err != nil {
		t.Fatal(err)
	}
	if !jsonx.Equal(out.Result["imported_ids"], []any{fresh}) || !jsonx.Equal(out.Result["skipped_ids"], []any{existing}) ||
		!jsonx.Equal(out.Result["revision"], int64(1)) {
		t.Fatalf("import returned %v", out.Result)
	}
	if _, err := st.Get(t.Context(), fresh); err != nil {
		t.Fatalf("imported session %s missing: %v", fresh, err)
	}
	_, err = imported("import-other", "req-mismatch", entry(fresh))
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "sessions" {
		t.Fatalf("mismatched import returned %v, want invalid_params for sessions", err)
	}
	mutNow(t, st, epoch, existing, "req-delete", authority.Delete{})
	_, err = imported(existing, "req-restore", entry(existing))
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonAdmissionConflict || refusal.Field != "sessions" {
		t.Fatalf("import of deleted session returned %v, want admission_conflict for sessions", err)
	}
}

// Verify Delete retires hosted documents only under its MediaRoot without re-running on exact retry.
func TestRuntimeDeleteRecordsTheHostedDocumentsUnderItsMediaRoot(t *testing.T) {
	t.Parallel()
	st, l, epoch, first := admOpen(t)
	ctx := t.Context()
	second := authoritySession(t, st)
	root, other := t.TempDir(), t.TempDir()
	inDigest, outDigest := strings.Repeat("a", 64), strings.Repeat("b", 64)
	inside, outside := filepath.Join(root, inDigest, "doc.pdf"), filepath.Join(other, outDigest, "doc.pdf")
	text := "q" + ledgerHostedLine + inside + "\n" + ledgerHostedLine + outside + "\n"
	for _, session := range []string{first, second} {
		row := admAdmit(t, l, admInput(epoch, session, "hosted:room:1", text), true)
		if _, err := l.Cancel(ctx, epoch, row.ID); err != nil {
			t.Fatalf("Cancel(%s): %v", row.ID, err)
		}
	}
	recorded := func() []string {
		t.Helper()
		listed, err := ledger{st}.RetiredCandidates(ctx, authority.CandidateMedia)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, candidate := range listed {
			object, _ := candidate.Value.(*jsonx.Object)
			out = append(out, jsonx.Text(object.Value("path"))+" "+jsonx.Text(object.Value("sha256")))
		}
		slices.Sort(out)
		return out
	}
	counters := map[string]*sessionsv1.Session{}
	for _, id := range []string{first, second} {
		read, err := st.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		counters[id] = read
	}
	deleted := func(session, mediaRoot string) authority.Mutated {
		t.Helper()
		generation := authority.Generation(counters[session].GetRuntimeGeneration())
		out, err := runtimes{st}.Mutate(ctx, epoch, authority.Mutation{MutationRequest: authority.MutationRequest{Principal: "local:p",
			Session: session, Request: "req-delete", Revision: authority.Revision(counters[session].GetRuntimeRevision()), Generation: &generation,
			Command: authority.Delete{}}, MediaRoot: mediaRoot})
		if err != nil {
			t.Fatalf("delete(%s, %s): %v", session, mediaRoot, err)
		}
		return out
	}
	firstDelete := deleted(first, root)
	if got, want := recorded(), []string{inside + " " + inDigest}; !slices.Equal(got, want) {
		t.Fatalf("candidates under root = %q, want %q", got, want)
	}
	replay := deleted(first, other)
	if !replay.Replayed || !jsonx.Equal(replay.Result, firstDelete.Result) || replay.Gone != nil {
		t.Fatalf("retry under different root returned %+v, want %+v", replay, firstDelete)
	}
	if got, want := recorded(), []string{inside + " " + inDigest}; !slices.Equal(got, want) {
		t.Fatalf("retry under different root recorded %q, want %q", got, want)
	}
	deleted(second, other)
	if got, want := recorded(), slices.Sorted(slices.Values([]string{inside + " " + inDigest, outside + " " + outDigest})); !slices.Equal(got, want) {
		t.Fatalf("candidates under second root = %q, want %q", got, want)
	}
}

func TestMutationReceiptStoresFenceFieldsAppropriately(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	epoch := begunEpoch(t, st, "receipt-fence")
	created, err := st.Create(ctx,
		&sessionsv1.Session{Profile: "default", Source: "app"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "hello"},
	)
	if err != nil {
		t.Fatal(err)
	}
	id := created.GetId()
	msgs, err := st.Messages(ctx, id, sessions.Model)
	if err != nil || len(msgs) == 0 {
		t.Fatalf("Messages = (%v, %v), want stored user message", msgs, err)
	}

	// First commit brings revision from 0 to 1 so expected_revision is non-zero in the next command.
	if _, err := (runtimes{st}).Mutate(ctx, epoch, authority.Mutation{MutationRequest: authority.MutationRequest{
		Principal: "local:p", Session: id, Request: "req-bump", Revision: 0, Command: authority.Rename{Title: "Seed"},
	}}); err != nil {
		t.Fatal(err)
	}

	// Command without Generation records expected_revision equal to the prior revision and omits expected_generation.
	revBefore, genBefore := mutCounters(t, st, id)
	renameOut, err := runtimes{st}.Mutate(ctx, epoch, authority.Mutation{MutationRequest: authority.MutationRequest{
		Principal: "local:p", Session: id, Request: "req-no-gen", Revision: revBefore, Command: authority.Rename{Title: "Renamed"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !jsonx.Equal(renameOut.Result["expected_revision"], int64(revBefore)) {
		t.Fatalf("rename receipt expected_revision = %v, want %d", renameOut.Result["expected_revision"], revBefore)
	}
	if _, hasGen := renameOut.Result["expected_generation"]; hasGen {
		t.Fatalf("rename receipt unexpectedly carried expected_generation: %v", renameOut.Result)
	}
	storedRename, ok, err := (runtimes{st}).MutationReceipt(ctx, "local:p", id, "req-no-gen")
	if err != nil || !ok || !jsonx.Equal(storedRename["expected_revision"], int64(revBefore)) {
		t.Fatalf("MutationReceipt(req-no-gen) = (%v, %v, %v), want expected_revision=%d", storedRename, ok, err, revBefore)
	}
	if _, hasGen := storedRename["expected_generation"]; hasGen {
		t.Fatalf("stored rename receipt unexpectedly carried expected_generation: %v", storedRename)
	}

	// Command carrying Generation records both expected_revision and expected_generation equal to the prior counters.
	revBefore, genBefore = mutCounters(t, st, id)
	genArg := genBefore
	rewindOut, err := runtimes{st}.Mutate(ctx, epoch, authority.Mutation{MutationRequest: authority.MutationRequest{
		Principal: "local:p", Session: id, Request: "req-with-gen", Revision: revBefore, Generation: &genArg,
		Command: authority.Rewind{Target: msgs[0].GetId()},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !jsonx.Equal(rewindOut.Result["expected_revision"], int64(revBefore)) || !jsonx.Equal(rewindOut.Result["expected_generation"], int64(genBefore)) {
		t.Fatalf("rewind receipt = %v, want expected_revision=%d expected_generation=%d", rewindOut.Result, revBefore, genBefore)
	}
	storedRewind, ok, err := (runtimes{st}).MutationReceipt(ctx, "local:p", id, "req-with-gen")
	if err != nil || !ok || !jsonx.Equal(storedRewind["expected_revision"], int64(revBefore)) ||
		!jsonx.Equal(storedRewind["expected_generation"], int64(genBefore)) {
		t.Fatalf("MutationReceipt(req-with-gen) = (%v, %v, %v), want expected_revision=%d expected_generation=%d",
			storedRewind, ok, err, revBefore, genBefore)
	}
}
