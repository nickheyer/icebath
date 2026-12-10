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

// mutCounters reads the runtime revision and generation the session has now
func mutCounters(t *testing.T, st *store, id string) (authority.Revision, authority.Generation) {
	t.Helper()
	read, err := st.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return authority.Revision(read.GetRuntimeRevision()), authority.Generation(read.GetRuntimeGeneration())
}

// mutSend sends the command to the session through the runtime facet under the request id of the local sender, with the counters given
func mutSend(t *testing.T, st *store, epoch authority.Epoch, session, request string, revision authority.Revision,
	generation authority.Generation, command authority.Command) (authority.Mutated, error) {
	t.Helper()
	return runtimes{st}.Mutate(t.Context(), epoch, authority.Mutation{MutationRequest: authority.MutationRequest{Principal: "local:p",
		Session: session, Request: request, Revision: revision, Generation: &generation, Command: command}})
}

// mutNow sends the command with the counters the session has now and fails the test when the change is refused
func mutNow(t *testing.T, st *store, epoch authority.Epoch, session, request string, command authority.Command) authority.Mutated {
	t.Helper()
	revision, generation := mutCounters(t, st, session)
	out, err := mutSend(t, st, epoch, session, request, revision, generation, command)
	if err != nil {
		t.Fatalf("%s of %s: %v", command.Operation(), session, err)
	}
	return out
}

// mutReason returns the refusal reason that err carries, empty for none
func mutReason(err error) string {
	refusal, ok := fault.Refused(err)
	if !ok {
		return ""
	}
	return refusal.Reason
}

// mutTitle returns the title of the session, empty for none
func mutTitle(t *testing.T, st *store, id string) string {
	t.Helper()
	return fencedText(t, st, `SELECT title FROM sessions WHERE id = ?`, id)
}

// The receipt of a change answers the exact retry with the stored result before the revision check, a request id reused for another
// change refuses admission_conflict, and a change carrying a revision or a generation the session moved past refuses as stale
// (upstream test_runtime_mutations.py replay, digest conflict, stale epoch then new epoch replays)
func TestMutateReplaysAnExactRetryByRequestID(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "mutate")
	id := authoritySession(t, st)
	first, err := mutSend(t, st, epoch, id, "req-1", 0, 0, authority.Rename{Title: "First"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"session_id": id, "revision": int64(1), "execution_generation": int64(0), "operation": "rename", "title": "First"}
	if first.Replayed || first.Gone != nil || !jsonx.Equal(first.Result, want) {
		t.Fatalf("the rename answered %+v, want the result %v", first, want)
	}
	retry, err := mutSend(t, st, epoch, id, "req-1", 0, 0, authority.Rename{Title: "First"})
	if err != nil || !retry.Replayed || retry.Gone != nil || !jsonx.Equal(retry.Result, first.Result) {
		t.Fatalf("the exact retry answered %+v, %v, want the stored result", retry, err)
	}
	if _, err := mutSend(t, st, epoch, id, "req-1", 0, 0, authority.Rename{Title: "Second"}); mutReason(err) != fault.ReasonAdmissionConflict {
		t.Fatalf("another change under a spent request id answered %v, want admission_conflict", err)
	}
	_, err = mutSend(t, st, epoch, id, "req-2", 0, 0, authority.Rename{Title: "Second"})
	if stale, ok := errors.AsType[*fault.Stale](err); !ok || stale.Kind != fault.RevisionConflict {
		t.Fatalf("a change with a revision the session moved past answered %v, want revision_conflict", err)
	}
	if _, err := mutSend(t, st, epoch, id, "req-3", 1, 4, authority.Rename{Title: "Second"}); mutReason(err) != fault.ReasonStaleGeneration {
		t.Fatalf("a change with a generation the session never had answered %v, want stale_generation", err)
	}
	if got := mutTitle(t, st, id); got != "First" {
		t.Fatalf("the refused changes left the title %q, want First", got)
	}
	// A later epoch of this process retires the first, which then fences also the exact retry, and the retry under the live epoch replays
	later := begunEpoch(t, st, "mutate")
	if _, err := mutSend(t, st, epoch, id, "req-1", 0, 0, authority.Rename{Title: "First"}); !errors.Is(err, fault.ErrStaleEpoch) {
		t.Fatalf("the retry under a retired epoch answered %v, want stale_epoch", err)
	}
	if again, err := mutSend(t, st, later, id, "req-1", 0, 0, authority.Rename{Title: "First"}); err != nil || !again.Replayed {
		t.Fatalf("the retry under the live epoch answered %+v, %v, want a replay", again, err)
	}
	if held, err := (runtimes{st}).HasMutationReceipt(t.Context(), "local:p", id, "req-1"); err != nil || !held {
		t.Fatalf("HasMutationReceipt(req-1) = %v, %v, want true", held, err)
	}
}

// The checks that need no store refuse before the write and keep no receipt: a delete must send the generation its sender read
// (upstream test_runtime_contract.py input refusals before the store)
func TestMutateRefusesBeforeTheStoreWithoutAReceipt(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "mutate")
	id := authoritySession(t, st)
	_, err := runtimes{st}.Mutate(t.Context(), epoch, authority.Mutation{MutationRequest: authority.MutationRequest{Principal: "local:p",
		Session: id, Request: "req-delete", Command: authority.Delete{}}})
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "expected_generation" {
		t.Fatalf("a delete without a generation answered %v, want invalid_params for expected_generation", err)
	}
	if held, err := (runtimes{st}).HasMutationReceipt(t.Context(), "local:p", id, "req-delete"); err != nil || held {
		t.Fatalf("HasMutationReceipt after the refusal = %v, %v, want false", held, err)
	}
	if _, err := st.Get(t.Context(), id); err != nil {
		t.Fatalf("the refused delete removed the session: %v", err)
	}
}

// A delete that keeps pinned sessions refuses session_pinned in its own write and removes nothing, a guard set on it refuses with its own
// refusal ahead of the pin check, and a plain delete removes the session, answering the deleted ids with the expected revision plus one
// and the expected generation and owing the delete event (upstream test_delete_footprint_contract.py keep_pinned cases)
func TestMutateKeepPinnedDeleteRefusesAPinnedSession(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "mutate")
	id := authoritySession(t, st)
	pinned := mutNow(t, st, epoch, id, "req-pin", authority.Sidebar{Pinned: new(true)})
	if !jsonx.Equal(pinned.Result["pinned"], true) || pinned.Gone != nil {
		t.Fatalf("the pin answered %+v", pinned)
	}
	revision, generation := mutCounters(t, st, id)
	keep := authority.Delete{KeepPinned: new(true)}
	if _, err := mutSend(t, st, epoch, id, "req-keep", revision, generation, keep); mutReason(err) != fault.ReasonSessionPinned {
		t.Fatalf("a delete that keeps pinned sessions answered %v, want session_pinned", err)
	}
	guard := &authority.GateRefusal{Reason: fault.ReasonCoordinationRequired, Field: "session_id", Detail: "the owner refuses"}
	_, err := runtimes{st}.Mutate(t.Context(), epoch, authority.Mutation{MutationRequest: authority.MutationRequest{Principal: "local:p",
		Session: id, Request: "req-guarded", Revision: revision, Generation: &generation, Command: keep, Guard: guard}})
	if mutReason(err) != fault.ReasonCoordinationRequired {
		t.Fatalf("a guarded delete that keeps pinned sessions answered %v, want the refusal of its guard", err)
	}
	for _, request := range []string{"req-keep", "req-guarded"} {
		if held, err := (runtimes{st}).HasMutationReceipt(t.Context(), "local:p", id, request); err != nil || held {
			t.Fatalf("HasMutationReceipt(%s) = %v, %v, want false", request, held, err)
		}
	}
	if _, err := st.Get(t.Context(), id); err != nil {
		t.Fatalf("the refused deletes removed the session: %v", err)
	}
	out, err := mutSend(t, st, epoch, id, "req-delete", revision, generation, authority.Delete{})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"session_id": id, "revision": int64(revision) + 1, "execution_generation": int64(generation), "operation": "delete",
		"deleted_ids": []any{id}}
	if !jsonx.Equal(out.Result, want) || out.Gone == nil || out.Gone.Reason != authority.GoneDelete || !slices.Equal(out.Gone.Sessions, []string{id}) {
		t.Fatalf("the delete answered %+v, want the result %v and the delete event", out, want)
	}
	if retired, err := st.RetiredSession(t.Context(), id); err != nil || !retired {
		t.Fatalf("RetiredSession after the delete = %v, %v, want true", retired, err)
	}
}

// A delete sent without a media root records the hosted documents of the inputs of the removed session under the retained media root of
// its profile. Once its write commits, the delete itself tells the watchers of the removed session, has this process count again the
// sessions it runs and runs the session delete hooks, which remove the files the session left beside the store, so a caller such as the
// clean-up of a listing runs nothing after it. The exact retry answers the stored receipt and runs none of it again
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
		t.Fatalf("the delete answered %+v, %v, want the delete event of %s", out, err, id)
	}
	if told := lifecycleTold(t, changes); !slices.Equal(told, []string{id}) {
		t.Fatalf("the watchers were told of %v, want %s", told, id)
	}
	if got := owning.Load(); got != 1 {
		t.Fatalf("the delete had this process count the sessions it runs %d times, want once", got)
	}
	if _, err := os.Stat(left); !os.IsNotExist(err) {
		t.Fatalf("the delete hooks kept the set-aside messages of the removed session: %v", err)
	}
	listed, err := ledger{st}.RetiredCandidates(ctx, authority.CandidateMedia)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 {
		t.Fatalf("the delete recorded %d media candidates, want the hosted document alone", len(listed))
	}
	if object, _ := listed[0].Value.(*jsonx.Object); object == nil || jsonx.Text(object.Value("path")) != document ||
		jsonx.Text(object.Value("sha256")) != digest {
		t.Fatalf("the delete recorded %v, want %s under the retained media root of the profile", listed[0].Value, document)
	}
	replay, err := mutSend(t, st, epoch, id, "req-delete", revision, generation, authority.Delete{})
	if err != nil || !replay.Replayed || replay.Gone != nil || !jsonx.Equal(replay.Result, out.Result) {
		t.Fatalf("the exact retry answered %+v, %v, want the stored receipt %v", replay, err, out.Result)
	}
	if got := owning.Load(); got != 1 {
		t.Fatalf("the exact retry had this process count the sessions it runs again (%d times in all)", got)
	}
}

// The flags of a sidebar command cover the conversation and move the revision of each of its sessions, a first archive owes the archive
// event naming them and a second owes none, and pinning leaves the hidden flag as it is (upstream test_runtime_contract.py:52-96)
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
		t.Fatalf("the first archive owed %+v, want the archive event of both sessions", out.Gone)
	}
	for _, id := range []string{root, tip} {
		if got, _ := mutCounters(t, st, id); got != before[id]+1 {
			t.Errorf("the revision of %s is %d after the archive, want %d", id, got, before[id]+1)
		}
		if fencedText(t, st, `SELECT archived FROM sessions WHERE id = ?`, id) != "1" {
			t.Errorf("the archive left %s unarchived", id)
		}
	}
	if again := mutNow(t, st, epoch, root, "req-archive-again", authority.Archive{Archived: true}); again.Gone != nil {
		t.Fatalf("archiving an archived conversation owed %+v, want no event", again.Gone)
	}
	fencedExec(t, st, `UPDATE sessions SET hidden = 1`)
	mutNow(t, st, epoch, root, "req-pin", authority.Sidebar{Pinned: new(true)})
	if fencedText(t, st, `SELECT hidden FROM sessions WHERE id = ?`, tip) != "1" {
		t.Fatal("pinning showed a hidden session")
	}
}

// A rename addressed to a session that compression ended lands on the live tip of its chain: the tip takes the title and the root stays
// untitled, the receipt answers the revision of the addressed session, a second rename replaces the title of the tip, a title an ended
// ancestor holds moves to the tip, and a copy of any segment read before another client renamed the tip refuses revision_conflict
// (upstream test_rename_compressed_lineage.py:57,70,80)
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
		t.Fatalf("the rename through the root answered %v, want the title Topic and the revision %d of the root", out.Result, got)
	}
	if mutTitle(t, st, tip) != "Topic" || mutTitle(t, st, root) != "" {
		t.Fatalf("the tip holds %q and the root %q, want Topic on the tip alone", mutTitle(t, st, tip), mutTitle(t, st, root))
	}
	mutNow(t, st, epoch, root, "req-2", authority.Rename{Title: "Topic again"})
	if got := mutTitle(t, st, tip); got != "Topic again" {
		t.Fatalf("the second rename left the tip %q", got)
	}
	fencedExec(t, st, `UPDATE sessions SET title = NULL, title_source = NULL WHERE id = ?`, tip)
	fencedExec(t, st, `UPDATE sessions SET title = 'Old name', title_source = 'user' WHERE id = ?`, root)
	mutNow(t, st, epoch, root, "req-3", authority.Rename{Title: "Old name"})
	if mutTitle(t, st, tip) != "Old name" || mutTitle(t, st, root) != "" {
		t.Fatalf("the name of the ancestor did not move to the tip: tip %q, root %q", mutTitle(t, st, tip), mutTitle(t, st, root))
	}
	stale, staleGeneration := mutCounters(t, st, root)
	mutNow(t, st, epoch, tip, "req-other", authority.Rename{Title: "Other client"})
	_, err := mutSend(t, st, epoch, root, "req-4", stale, staleGeneration, authority.Rename{Title: "Late"})
	if s, ok := errors.AsType[*fault.Stale](err); !ok || s.Kind != fault.RevisionConflict {
		t.Fatalf("a rename with the revision of the root read before the tip changed answered %v, want revision_conflict", err)
	}
	if got := mutTitle(t, st, tip); got != "Other client" {
		t.Fatalf("the refused rename left the tip %q", got)
	}
}

// A clear through an ended segment clears the title the conversation lists under, a title taken from another chat moves that chat's
// revision forward, and a clear through a hidden Bot Session ancestor is refused and keeps its name (upstream
// test_rename_compressed_lineage.py:91,100,111)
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
		t.Fatalf("the clear answered %v and left root %q, tip %q", out.Result["title"], mutTitle(t, st, root), mutTitle(t, st, tip))
	}
	other := authoritySession(t, st)
	fencedExec(t, st, `UPDATE sessions SET title = 'Freed', title_source = 'user', ended_at = 1 WHERE id = ?`, other)
	held, _ := mutCounters(t, st, other)
	mutNow(t, st, epoch, tip, "req-take", authority.Rename{Title: "Freed"})
	if got, _ := mutCounters(t, st, other); mutTitle(t, st, other) != "" || got != held+1 {
		t.Fatalf("the chat the title was taken from holds %q at revision %d, want no title at %d", mutTitle(t, st, other), got, held+1)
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
		t.Fatalf("a clear through a hidden Bot Session answered %v, want the Bot Session refusal", err)
	}
	if found, err := st.Titled(t.Context(), "default", sessions.BotChat); err != nil || found.GetId() != bot {
		t.Fatalf("the Bot Session no longer resolves by its name: %v, %v", found, err)
	}
}

// A rewind takes back the target user message and every active message after it, answers the typed target with the counts, and a second
// rewind to the same message refuses invalid_params for the target (upstream test_mutation_commands_contract.py rewind result shape)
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
		t.Fatalf("the rewind answered %v", out.Result)
	}
	if _, after := mutCounters(t, st, id); after != before+1 || !jsonx.Equal(out.Result["execution_generation"], int64(after)) {
		t.Fatalf("the rewind left the generation at %d, want %d in the session and the result %v", after, before+1, out.Result)
	}
	revision, generation := mutCounters(t, st, id)
	_, err := mutSend(t, st, epoch, id, "req-again", revision, generation, authority.Rewind{Target: list[2].GetId()})
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "target_message_id" ||
		strings.HasPrefix(refusal.Detail, authority.CompactedPrefix) {
		t.Fatalf("a second rewind to the same message answered %v, want invalid_params for target_message_id", err)
	}
}

// An import stores the sessions it lacks and skips those it has, refuses a first entry that is not the session the change names, and
// refuses a session a delete retired (upstream test_mutation_commands_contract.py import cases, test_runtime_mutation_retired_import.py)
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
	// A session that does not exist yet has no generation to send, and one sent for it would refuse stale_generation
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
		t.Fatalf("the import answered %v", out.Result)
	}
	if _, err := st.Get(t.Context(), fresh); err != nil {
		t.Fatalf("the import stored no session %s: %v", fresh, err)
	}
	_, err = imported("import-other", "req-mismatch", entry(fresh))
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "sessions" {
		t.Fatalf("an import whose first entry is another session answered %v, want invalid_params for sessions", err)
	}
	mutNow(t, st, epoch, existing, "req-delete", authority.Delete{})
	_, err = imported(existing, "req-restore", entry(existing))
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonAdmissionConflict || refusal.Field != "sessions" {
		t.Fatalf("an import of a deleted session answered %v, want admission_conflict for sessions", err)
	}
}

// The runtime delete records the hosted documents of the inputs of the removed session only under the media root it is given, and the
// root is in no payload, so the exact retry of the delete with another root answers the stored receipt and records nothing more
// (upstream test_admission_media_contract.py test_a_runtime_delete_retires_the_hosted_documents_under_its_media_root)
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
			t.Fatalf("the delete of %s under %s: %v", session, mediaRoot, err)
		}
		return out
	}
	firstDelete := deleted(first, root)
	if got, want := recorded(), []string{inside + " " + inDigest}; !slices.Equal(got, want) {
		t.Fatalf("after the delete under its root the candidates are %q, want %q", got, want)
	}
	replay := deleted(first, other)
	if !replay.Replayed || !jsonx.Equal(replay.Result, firstDelete.Result) || replay.Gone != nil {
		t.Fatalf("the exact retry under another root answered %+v, want the stored receipt %+v", replay, firstDelete)
	}
	if got, want := recorded(), []string{inside + " " + inDigest}; !slices.Equal(got, want) {
		t.Fatalf("the exact retry under another root recorded %q, want %q", got, want)
	}
	deleted(second, other)
	if got, want := recorded(), slices.Sorted(slices.Values([]string{inside + " " + inDigest, outside + " " + outDigest})); !slices.Equal(got, want) {
		t.Fatalf("after the delete under the other root the candidates are %q, want %q", got, want)
	}
}
