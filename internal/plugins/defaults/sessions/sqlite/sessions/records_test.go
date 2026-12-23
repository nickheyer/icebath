package sessions

import (
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Verify Create rejects duplicate active IDs with Fault.Conflict, permanently rejects user-deleted tombstones
// as not_found, respects sweep tombstones within the retry horizon, and permits free or expired IDs.
func TestCreateRefusesATakenOrRetiredID(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	create := func(id string) error {
		t.Helper()
		_, err := st.Create(ctx, &sessionsv1.Session{Id: id, Profile: "default", Source: "app"})
		return err
	}
	if err := create("taken"); err != nil {
		t.Fatal(err)
	}
	err := create("taken")
	conflict, ok := errors.AsType[*fault.Conflict](err)
	if !ok || !errors.Is(err, fault.ErrConflict) || conflict.ID != "taken" {
		t.Fatalf("duplicate Create error = %v, want *fault.Conflict", err)
	}
	if want := "A session with the id taken already exists, so no session was created."; err.Error() != want {
		t.Errorf("Conflict error = %q, want %q", err.Error(), want)
	}
	retiredMarker(t, st, "deleted", now(), false)
	err = create("deleted")
	retired, ok := errors.AsType[*fault.Retired](err)
	if !ok || retired.Session != "deleted" || retired.Reason != fault.ReasonNotFound || !errors.Is(err, fault.ErrRetired) {
		t.Fatalf("retired Create error = %v, want *fault.Retired with not_found", err)
	}
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonNotFound {
		t.Errorf("retired refusal = %+v, want not_found", refusal)
	}
	if want := "The requested session or record does not exist, so nothing was changed."; err.Error() != want {
		t.Errorf("retired error = %q, want %q", err.Error(), want)
	}
	retiredMarker(t, st, "swept", now(), true)
	if _, ok := errors.AsType[*fault.Retired](create("swept")); !ok {
		t.Errorf("unexpired sweep marker allowed duplicate ID creation")
	}
	retiredMarker(t, st, "aged", fenceHorizon()-60, true)
	if err := create("aged"); err != nil {
		t.Errorf("expired sweep marker rejected Create: %v", err)
	}
	if err := create("free"); err != nil {
		t.Errorf("free ID Create failed: %v", err)
	}
	if got, err := st.Get(ctx, "deleted"); err == nil {
		t.Errorf("refused Create created session: %v", got)
	}
}

// Verify scan clamps persisted timestamps outside sessions.Trusted, falls back Updated to Created,
// and treats last_read_at = 0 as Unix epoch.
func TestScanReadsTrustedInstantsOnly(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	far := storedSession(t, st, nil)
	storedExec(t, st, `UPDATE sessions SET started_at = 5e9, last_activity_at = NULL, ended_at = 5e9, end_reason = 'new_session' WHERE id = ?`, far)
	got, err := st.Get(ctx, far)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetCreated() != nil || got.GetUpdated() != nil || got.GetEnded() != nil {
		t.Errorf("untrusted timestamps = (%v, %v, %v), want nil", got.GetCreated(), got.GetUpdated(), got.GetEnded())
	}
	if got.GetEndReason() != "new_session" {
		t.Errorf("EndReason = %q, want new_session", got.GetEndReason())
	}
	before := storedSession(t, st, nil)
	storedExec(t, st, `UPDATE sessions SET started_at = 1000, last_activity_at = -1, last_read_at = 0, ended_at = 2000.5 WHERE id = ?`, before)
	got, err = st.Get(ctx, before)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetCreated().AsTime().Unix() != 1000 || got.GetUpdated().AsTime().Unix() != 1000 {
		t.Errorf("timestamps = (%v, %v), want 1000 for both", got.GetCreated(), got.GetUpdated())
	}
	if ended := got.GetEnded().AsTime(); got.GetEnded() == nil || ended.Unix() != 2000 || ended.Nanosecond() != 500_000_000 {
		t.Errorf("Ended = %v, want 2000.5s", got.GetEnded())
	}
	if got.GetRead() == nil || got.GetRead().AsTime().Unix() != 0 {
		t.Errorf("Read = %v, want Unix 0", got.GetRead())
	}
}

// Verify Get and Sessions populate runtime_revision, runtime_generation, fork_after_row_id, billing_mode, project_id, and transport_profile.
func TestScanReadsTheRuntimeColumns(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := storedSession(t, st, nil)
	storedExec(t, st, `UPDATE sessions SET runtime_revision = 4, runtime_generation = 7, fork_after_row_id = 12, billing_mode = 'subscription_included',
		project_id = 'proj', transport_profile = 'relay' WHERE id = ?`, id)
	listed, err := st.Sessions(ctx, []string{id})
	if err != nil || len(listed) != 1 {
		t.Fatalf("Sessions = %v, %v", listed, err)
	}
	for _, got := range []*sessionsv1.Session{listed[0], mustGet(t, st, id)} {
		if got.GetRuntimeRevision() != 4 || got.GetRuntimeGeneration() != 7 || got.GetForkAfterRowId() != 12 ||
			got.GetBillingMode() != "subscription_included" || got.GetProjectId() != "proj" || got.GetTransportProfile() != "relay" {
			t.Errorf("runtime columns = (%d, %d, %d, %q, %q, %q)", got.GetRuntimeRevision(), got.GetRuntimeGeneration(),
				got.GetForkAfterRowId(), got.GetBillingMode(), got.GetProjectId(), got.GetTransportProfile())
		}
	}
}

// receiptedBranch creates a local session with four active messages and branches it, returning parent and branch IDs.
func receiptedBranch(t *testing.T, st *store) (string, string) {
	t.Helper()
	epoch := begunEpoch(t, st, "local")
	id := reservedLocal(t, st, epoch, localBinding("req-1")).Session
	for _, role := range []string{"user", "assistant", "tool", "assistant"} {
		publishMessage(t, st, id, role, true, false)
	}
	out, err := publishRun(t, st, func(tx *sql.Tx) (applied, error) { return st.branchIn(t.Context(), tx, id, authority.Branch{}, nil) })
	if err != nil {
		t.Fatalf("branchIn: %v", err)
	}
	child, _ := out.fields["branched_session_id"].(string)
	if child == "" {
		t.Fatalf("branchIn result = %+v", out)
	}
	return id, child
}

// listedRow returns the matching session from the default profile List results.
func listedRow(t *testing.T, st *store, id string) *sessionsv1.Session {
	t.Helper()
	list, _, err := st.List(t.Context(), &sessionsv1.Filter{Profile: "default", IncludeEmpty: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, session := range list {
		if session.GetId() == id {
			return session
		}
	}
	t.Fatalf("default profile listing missing session %s", id)
	return nil
}

// Verify branch metadata (fork_after_row_id, relation, parent_session_id, title_source) persists across store reopen.
func TestBranchRecordSurvivesAReopen(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	st, _ := openTestStore(t, dir)
	id, child := receiptedBranch(t, st)
	want := fencedText(t, st, "SELECT MAX(id) FROM messages WHERE session_id = ?", child)
	if want == "" || want == "0" {
		t.Fatalf("branch copied no messages: MAX(id) = %q", want)
	}
	reopened, _ := openTestStore(t, dir)
	got, err := reopened.Get(ctx, child)
	if err != nil {
		t.Fatal(err)
	}
	if strconv.FormatInt(got.GetForkAfterRowId(), 10) != want || got.GetRelation() != sessions.RelationBranch || got.GetParentId() != id ||
		got.GetTitleSource() != sessions.TitleDerived {
		t.Errorf("reopened branch = fork:%d relation:%q parent:%q title_source:%q; want %s, %q, %q, %q",
			got.GetForkAfterRowId(), got.GetRelation(), got.GetParentId(), got.GetTitleSource(), want, sessions.RelationBranch, id,
			sessions.TitleDerived)
	}
	if listed := listedRow(t, reopened, child); strconv.FormatInt(listed.GetForkAfterRowId(), 10) != want {
		t.Errorf("reopened listed fork_after_row_id = %d, want %s", listed.GetForkAfterRowId(), want)
	}
}

// Verify FirstBranchMessage selects the first user message appended after fork_after_row_id
// regardless of timestamps, while returning empty for non-branch sessions.
func TestBranchFirstMessageSurvivesAReopen(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	st, _ := openTestStore(t, dir)
	id, child := receiptedBranch(t, st)
	if err := st.Own(ctx, child); err != nil {
		t.Fatal(err)
	}
	const first = "Try passkeys instead of magic links"
	if err := st.Append(ctx, child, plainMessage(sessionsv1.Role_ROLE_USER, first),
		plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "Sure, let us compare passkeys."),
		plainMessage(sessionsv1.Role_ROLE_USER, "Second branch follow-up")); err != nil {
		t.Fatal(err)
	}
	storedExec(t, st, `UPDATE messages SET timestamp = 1 WHERE session_id = ?1 AND id > (SELECT fork_after_row_id FROM sessions WHERE id = ?1)`,
		child)
	reopened, _ := openTestStore(t, dir)
	for what, got := range map[string]*sessionsv1.Session{"record": mustGet(t, reopened, child), "listing": listedRow(t, reopened, child)} {
		if got.GetFirstBranchMessage() != first {
			t.Errorf("reopened branch %s FirstBranchMessage = %q, want %q", what, got.GetFirstBranchMessage(), first)
		}
	}
	for what, got := range map[string]*sessionsv1.Session{"record": mustGet(t, reopened, id), "listing": listedRow(t, reopened, id)} {
		if got.GetFirstBranchMessage() != "" {
			t.Errorf("reopened parent %s FirstBranchMessage = %q, want empty", what, got.GetFirstBranchMessage())
		}
	}
}

// Verify FirstBranchMessage and Preview follow the display-slot rule when copied or branch messages are pruned.
func TestBranchFirstMessageFollowsTheShownRow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	_, child := receiptedBranch(t, st)
	// Rewrite row as model-only with shortened text and insert an archived display twin with the original UID.
	prune := func(id, shortened, body string) {
		t.Helper()
		uid := fencedText(t, st, "SELECT message_uid FROM messages WHERE id = ?", id)
		storedExec(t, st, `UPDATE messages SET model_only = 1, content = ? WHERE id = ?`, shortened, id)
		storedMessages(t, st, child, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: body, Uid: uid, Compacted: true})
	}
	prune(fencedText(t, st, "SELECT id FROM messages WHERE session_id = ? AND role = 'user' ORDER BY id LIMIT 1", child), "shortened", "user text")
	if err := st.Own(ctx, child); err != nil {
		t.Fatal(err)
	}
	const first = "Try passkeys instead of magic links"
	if err := st.Append(ctx, child, plainMessage(sessionsv1.Role_ROLE_USER, first),
		plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "Sure, let us compare passkeys.")); err != nil {
		t.Fatal(err)
	}
	prune(fencedText(t, st, "SELECT id FROM messages WHERE session_id = ? AND content = ?", child, first), "Try", first)
	if got := mustGet(t, st, child).GetFirstBranchMessage(); got != first {
		t.Errorf("FirstBranchMessage with pruned rows = %q, want %q", got, first)
	}
	listed, err := st.Sessions(ctx, []string{child})
	if err != nil || len(listed) != 1 {
		t.Fatalf("Sessions = %v, %v", listed, err)
	}
	if listed[0].GetPreview() != "user text" || listed[0].GetFirstBranchMessage() != first {
		t.Errorf("listed branch Preview=%q FirstBranchMessage=%q, want %q and %q", listed[0].GetPreview(),
			listed[0].GetFirstBranchMessage(), "user text", first)
	}
}

// Verify compression continuations inherit FirstBranchMessage from the root branch session.
func TestBranchFirstMessageReachesItsContinuations(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	parent, child := receiptedBranch(t, st)
	if err := st.Own(ctx, child); err != nil {
		t.Fatal(err)
	}
	const first = "Try passkeys instead of magic links"
	if err := st.Append(ctx, child, plainMessage(sessionsv1.Role_ROLE_USER, first)); err != nil {
		t.Fatal(err)
	}
	// Close from with EndCompression and create a continuation tip containing a user message.
	continued := func(from, tip, title string) {
		t.Helper()
		storedExec(t, st, `INSERT INTO sessions (id, profile, source, relation, conversation_id, parent_session_id, started_at, title, title_source)
			SELECT ?, profile, source, ?, conversation_id, id, started_at + 1, ?, ? FROM sessions WHERE id = ?`, tip, sessions.RelationContinuation,
			title, sessions.TitleDerived, from)
		storedExec(t, st, `UPDATE sessions SET ended_at = started_at + 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, from)
		storedMessages(t, st, tip, plainMessage(sessionsv1.Role_ROLE_USER, "after the summary of "+from))
	}
	continued(child, "branch-tip", "Passkeys")
	continued(parent, "parent-tip", "Parent")
	for what, got := range map[string]*sessionsv1.Session{"record": mustGet(t, st, "branch-tip"), "listing": listedRow(t, st, "branch-tip")} {
		if got.GetFirstBranchMessage() != first {
			t.Errorf("branch continuation %s FirstBranchMessage = %q, want %q", what, got.GetFirstBranchMessage(), first)
		}
	}
	if got := mustGet(t, st, "parent-tip").GetFirstBranchMessage(); got != "" {
		t.Errorf("non-branch continuation FirstBranchMessage = %q, want empty", got)
	}
}

// Verify branchPrompt constant stays synchronized with firstPrompt("fm").
func TestBranchPromptIsFirstPromptWrittenOut(t *testing.T) {
	t.Parallel()
	if want := firstPrompt("fm"); branchPrompt != want {
		t.Errorf("branchPrompt is\n%s\nwant firstPrompt(\"fm\"):\n%s", branchPrompt, want)
	}
}

// Verify rowRecency constant stays synchronized with lastActive("s").
func TestRowRecencyIsLastActiveWrittenOut(t *testing.T) {
	t.Parallel()
	if got, want := strings.Join(strings.Fields(rowRecency), " "), strings.Join(strings.Fields(lastActive("s")), " "); got != want {
		t.Errorf("rowRecency is\n%s\nwant lastActive(\"s\"):\n%s", got, want)
	}
}

// Verify Unread reflects whether trusted activity or message timestamps postdate last_read_at.
func TestScanReadsUnreadFromTheWatermark(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := storedSession(t, st, &sessionsv1.Session{Title: "watched"})
	unread := func() bool {
		t.Helper()
		got, err := st.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		listed, _, err := st.List(ctx, &sessionsv1.Filter{Ids: []string{id}})
		if err != nil || len(listed) != 1 || listed[0].GetUnread() != got.GetUnread() {
			t.Fatalf("List=%v (%v) disagrees with Get Unread=%v", listed, err, got.GetUnread())
		}
		return got.GetUnread()
	}
	if unread() {
		t.Error("unmarked session reported unread")
	}
	if _, err := st.Mark(ctx, &sessionsv1.MarkRequest{Id: id, Read: true}); err != nil {
		t.Fatal(err)
	}
	if unread() {
		t.Error("session marked read reported unread")
	}
	storedExec(t, st, `UPDATE sessions SET last_activity_at = last_read_at + 10 WHERE id = ?`, id)
	if !unread() {
		t.Error("activity after last_read_at did not mark session unread")
	}
	storedExec(t, st, `UPDATE sessions SET last_activity_at = NULL WHERE id = ?`, id)
	if _, err := st.Mark(ctx, &sessionsv1.MarkRequest{Id: id, Unread: true}); err != nil {
		t.Fatal(err)
	}
	if !unread() {
		t.Error("session marked unread reported read")
	}
	if _, err := st.Mark(ctx, &sessionsv1.MarkRequest{Id: id, Read: true}); err != nil {
		t.Fatal(err)
	}
	storedMessages(t, st, id, plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "reply ahead of activity stamp"))
	storedExec(t, st, `UPDATE sessions SET last_activity_at = last_read_at - 5 WHERE id = ?`, id)
	storedExec(t, st, `UPDATE messages SET timestamp = (SELECT last_read_at FROM sessions WHERE id = ?1) + 20 WHERE session_id = ?1`, id)
	if !unread() {
		t.Error("newer message timestamp did not mark session unread")
	}
	storedExec(t, st, `UPDATE messages SET timestamp = 1e12 WHERE session_id = ?`, id)
	if unread() {
		t.Error("untrusted message timestamp marked session unread")
	}
}

// Verify Create inherits parent directory and git metadata (plus project_id for non-subagents) when unset.
func TestCreateFillsTheFolderAndProjectFromTheParent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	parent := storedSession(t, st, &sessionsv1.Session{Directory: "/work/repo", GitBranch: "main", GitRoot: "/work/repo"})
	storedExec(t, st, `UPDATE sessions SET project_id = 'proj-1' WHERE id = ?`, parent)
	fork := storedSession(t, st, &sessionsv1.Session{ParentId: parent, Relation: sessions.RelationFork})
	own := storedSession(t, st, &sessionsv1.Session{ParentId: parent, Relation: sessions.RelationSpawned, Directory: "/elsewhere"})
	sub := storedSession(t, st, &sessionsv1.Session{ParentId: parent, Relation: sessions.RelationSubagent, Source: sessions.SourceSubagent})
	plain := storedSession(t, st, &sessionsv1.Session{})
	for id, want := range map[string][4]string{fork: {"/work/repo", "main", "/work/repo", "proj-1"},
		own: {"/elsewhere", "main", "/work/repo", "proj-1"}, sub: {"/work/repo", "main", "/work/repo", ""}, plain: {}} {
		got, err := st.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if read := [4]string{got.GetDirectory(), got.GetGitBranch(), got.GetGitRoot(), got.GetProjectId()}; read != want {
			t.Errorf("%s inherited metadata = %q, want %q", got.GetRelation(), read, want)
		}
	}
}

// mustGet fetches a session by ID and fails the test on error.
func mustGet(t *testing.T, st *store, id string) *sessionsv1.Session {
	t.Helper()
	got, err := st.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return got
}
