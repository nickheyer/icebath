package sessions

import (
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A create names its id first in its write: an id a session has is a conflict with its own sentence, an id a user's delete retired is
// refused as not found for good, a sweep's marker refuses the id until it ages out past the retry horizon, and a free id is made (upstream
// create_conflict, insert_session_row_in_transaction; test_sessions_contract.py retirement and create tests)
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
		t.Fatalf("a second create of an id gave %v, want a conflict on the session", err)
	}
	if want := "A session with the id taken already exists, so no session was created."; err.Error() != want {
		t.Errorf("the conflict says %q, want %q", err.Error(), want)
	}
	retiredMarker(t, st, "deleted", now(), false)
	err = create("deleted")
	retired, ok := errors.AsType[*fault.Retired](err)
	if !ok || retired.Session != "deleted" || retired.Reason != fault.ReasonNotFound || !errors.Is(err, fault.ErrRetired) {
		t.Fatalf("a create of a deleted id gave %v, want a retired id refused as not found", err)
	}
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonNotFound {
		t.Errorf("the refusal of a deleted id carries %+v, want the reason not_found", refusal)
	}
	if want := "The session or record the request asks for does not exist, so nothing was changed."; err.Error() != want {
		t.Errorf("the refusal of a deleted id says %q, want %q", err.Error(), want)
	}
	retiredMarker(t, st, "swept", now(), true)
	if _, ok := errors.AsType[*fault.Retired](create("swept")); !ok {
		t.Errorf("a sweep's marker inside the horizon let the id be made again")
	}
	retiredMarker(t, st, "aged", fenceHorizon()-60, true)
	if err := create("aged"); err != nil {
		t.Errorf("a sweep's marker past the horizon still refused the id: %v", err)
	}
	if err := create("free"); err != nil {
		t.Errorf("a free id was refused: %v", err)
	}
	if got, err := st.Get(ctx, "deleted"); err == nil {
		t.Errorf("the refused create stored the deleted id: %v", got)
	}
}

// A stored instant reaches the record only inside the trust window: a start past the window reads as no start and no activity, an
// activity outside the window reads as the start, an end and an owner stamp outside it read as no time, and the unread watermark 0 reads
// as the first instant of the window (upstream stored_instant; test_corrupt_stored_instant.py)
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
		t.Errorf("a start and an end past the window read as %v, %v and %v, want no times", got.GetCreated(), got.GetUpdated(), got.GetEnded())
	}
	if got.GetEndReason() != "new_session" {
		t.Errorf("the end reason of a session with an untrusted end is %q", got.GetEndReason())
	}
	before := storedSession(t, st, nil)
	storedExec(t, st, `UPDATE sessions SET started_at = 1000, last_activity_at = -1, last_read_at = 0, ended_at = 2000.5 WHERE id = ?`, before)
	got, err = st.Get(ctx, before)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetCreated().AsTime().Unix() != 1000 || got.GetUpdated().AsTime().Unix() != 1000 {
		t.Errorf("an activity before the window reads as %v with the start %v, want the start", got.GetUpdated(), got.GetCreated())
	}
	if ended := got.GetEnded().AsTime(); got.GetEnded() == nil || ended.Unix() != 2000 || ended.Nanosecond() != 500_000_000 {
		t.Errorf("a trusted end reads as %v, want 2000.5 seconds", got.GetEnded())
	}
	if got.GetRead() == nil || got.GetRead().AsTime().Unix() != 0 {
		t.Errorf("the unread watermark reads as %v, want the first instant of the window", got.GetRead())
	}
}

// The record carries the runtime columns a listing reads beside the rest: the runtime revision and generation, the fork point, the billing
// mode, the project and the transport profile, as the row stores them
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
			t.Errorf("the record reads the runtime columns as %d, %d, %d, %q, %q, %q", got.GetRuntimeRevision(), got.GetRuntimeGeneration(),
				got.GetForkAfterRowId(), got.GetBillingMode(), got.GetProjectId(), got.GetTransportProfile())
		}
	}
}

// receiptedBranch reserves a local session, stores four active messages on it, a user's, an assistant's, a tool's and an assistant's, and
// branches it through the receipted branch command. It returns the parent and the branch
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
		t.Fatalf("the branch = %+v", out)
	}
	return id, child
}

// listedRow returns the row of the session in the listing of the default profile, empty sessions included, and fails the test when the
// listing has no row for it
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
	t.Fatalf("the listing of the default profile has no row for %s", id)
	return nil
}

// A receipted branch records in its own row the highest message id it copied, its relation, its parent and the source of its title, and a
// second store opened on the same folder reads them back in the record and in the listing (upstream
// test_branch_fork_boundary_reload.py:15-87, the read half of _mutation_publish.branch_in_transaction)
func TestBranchRecordSurvivesAReopen(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	st, _ := openTestStore(t, dir)
	id, child := receiptedBranch(t, st)
	want := fencedText(t, st, "SELECT MAX(id) FROM messages WHERE session_id = ?", child)
	if want == "" || want == "0" {
		t.Fatalf("the branch copied no message: MAX(id) = %q", want)
	}
	reopened, _ := openTestStore(t, dir)
	got, err := reopened.Get(ctx, child)
	if err != nil {
		t.Fatal(err)
	}
	if strconv.FormatInt(got.GetForkAfterRowId(), 10) != want || got.GetRelation() != sessions.RelationBranch || got.GetParentId() != id ||
		got.GetTitleSource() != sessions.TitleDerived {
		t.Errorf("the reopened record of the branch reads the fork point %d, the relation %q, the parent %q and the title source %q; want %s, %q, %q "+
			"and %q", got.GetForkAfterRowId(), got.GetRelation(), got.GetParentId(), got.GetTitleSource(), want, sessions.RelationBranch, id,
			sessions.TitleDerived)
	}
	if listed := listedRow(t, reopened, child); strconv.FormatInt(listed.GetForkAfterRowId(), 10) != want {
		t.Errorf("the reopened listing reads the fork point of the branch as %d, want %s", listed.GetForkAfterRowId(), want)
	}
}

// The first message a branch shows is the first message the user sent in it after the messages it copied: the first of its own turns,
// never a later one and never a copied one, chosen by id so that own rows stamped before the copied ones still count as the branch's own.
// A second store on the same folder reads it in the record and in the listing, and the parent's row reads none (upstream
// test_branch_fork_boundary_reload.py:15-87 and :90-153)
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
			t.Errorf("the reopened %s of the branch reads the first branch message %q, want %q", what, got.GetFirstBranchMessage(), first)
		}
	}
	for what, got := range map[string]*sessionsv1.Session{"record": mustGet(t, reopened, id), "listing": listedRow(t, reopened, id)} {
		if got.GetFirstBranchMessage() != "" {
			t.Errorf("the reopened %s of the parent reads the first branch message %q, want none", what, got.GetFirstBranchMessage())
		}
	}
}

// The first message of a branch and the preview of a session take the row a user is shown of each message, at its place: a copied message
// the branch pruned keeps the place of the copy, so its archived body never counts as the branch's own, a pruned message of the branch
// reads as its archived body, and the preview reads the archived body of a pruned first message rather than its shortened row
func TestBranchFirstMessageFollowsTheShownRow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	_, child := receiptedBranch(t, st)
	// prune makes the row model only with the shortened text and stores its archived body as a twin with the row's uid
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
		t.Errorf("the first branch message of a branch with pruned messages is %q, want %q", got, first)
	}
	listed, err := st.Sessions(ctx, []string{child})
	if err != nil || len(listed) != 1 {
		t.Fatalf("Sessions = %v, %v", listed, err)
	}
	if listed[0].GetPreview() != "user text" || listed[0].GetFirstBranchMessage() != first {
		t.Errorf("the branch with pruned messages previews %q with the first branch message %q, want %q and %q", listed[0].GetPreview(),
			listed[0].GetFirstBranchMessage(), "user text", first)
	}
}

// A continuation of a branch reads the first message of the branch its conversation opens with, so a listing that shows a compressed branch
// at its tip shows the branch's first message there, and a continuation of a conversation that no branch opens reads none (upstream
// session_list.project_compression_tips with portability.hydrate_branch_first_messages over the lineage root)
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
	// continued ends the session for compression and stores the continuation with the title and a user message of its own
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
			t.Errorf("the %s of the continuation of the branch reads the first branch message %q, want %q", what, got.GetFirstBranchMessage(), first)
		}
	}
	if got := mustGet(t, st, "parent-tip").GetFirstBranchMessage(); got != "" {
		t.Errorf("the continuation of a conversation that no branch opens reads the first branch message %q, want none", got)
	}
}

// The first message of a branch takes its rows by the rule a preview takes them by, which columns writes out because it is a constant, so
// a change to the shown-row rule or to the rows a preview may open with fails here until columns follows it
func TestBranchPromptIsFirstPromptWrittenOut(t *testing.T) {
	t.Parallel()
	if want := firstPrompt("fm"); branchPrompt != want {
		t.Errorf("branchPrompt is\n%s\nwant firstPrompt(\"fm\"):\n%s", branchPrompt, want)
	}
}

// The unread state reads the recency of a session by the rule of lastActive, which columns writes out because it is a constant, so a
// change to that rule fails here until columns follows it
func TestRowRecencyIsLastActiveWrittenOut(t *testing.T) {
	t.Parallel()
	if got, want := strings.Join(strings.Fields(rowRecency), " "), strings.Join(strings.Fields(lastActive("s")), " "); got != want {
		t.Errorf("rowRecency is\n%s\nwant lastActive(\"s\"):\n%s", got, want)
	}
}

// A session reads as unread while its recency came after the read watermark: a session never marked reads as read, a mark read reads as
// read until later activity or a later stored message, a message time outside the trust window counts for nothing, and a mark unread reads
// as unread, in Get and in the lists alike (upstream session_unread over _sql_session_last_active; test_session_read_state.py)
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
			t.Fatalf("the list reads %v, %v, Get reads unread %v", listed, err, got.GetUnread())
		}
		return got.GetUnread()
	}
	if unread() {
		t.Error("a session never marked reads as unread")
	}
	if _, err := st.Mark(ctx, &sessionsv1.MarkRequest{Id: id, Read: true}); err != nil {
		t.Fatal(err)
	}
	if unread() {
		t.Error("a session just marked read reads as unread")
	}
	storedExec(t, st, `UPDATE sessions SET last_activity_at = last_read_at + 10 WHERE id = ?`, id)
	if !unread() {
		t.Error("activity after the mark read does not read as unread")
	}
	storedExec(t, st, `UPDATE sessions SET last_activity_at = NULL WHERE id = ?`, id)
	if _, err := st.Mark(ctx, &sessionsv1.MarkRequest{Id: id, Unread: true}); err != nil {
		t.Fatal(err)
	}
	if !unread() {
		t.Error("a session marked unread reads as read")
	}
	if _, err := st.Mark(ctx, &sessionsv1.MarkRequest{Id: id, Read: true}); err != nil {
		t.Fatal(err)
	}
	storedMessages(t, st, id, plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "a reply the activity stamp has not caught up with"))
	storedExec(t, st, `UPDATE sessions SET last_activity_at = last_read_at - 5 WHERE id = ?`, id)
	storedExec(t, st, `UPDATE messages SET timestamp = (SELECT last_read_at FROM sessions WHERE id = ?1) + 20 WHERE session_id = ?1`, id)
	if !unread() {
		t.Error("a message stored after the mark read, newer than the activity stamp, does not read as unread")
	}
	storedExec(t, st, `UPDATE messages SET timestamp = 1e12 WHERE session_id = ?`, id)
	if unread() {
		t.Error("a message time outside the trust window reads as unread")
	}
}

// A session made from another takes its parent's folder and git facts where it has none, and a session that is no subagent its parent's
// project too, while a value of its own stays (upstream _inherit_parent_session_metadata; test_sessions_contract.py inheritance)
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
			t.Errorf("%s reads the folder, branch, root and project %q, want %q", got.GetRelation(), read, want)
		}
	}
}

// mustGet reads the session and fails the test when the read fails
func mustGet(t *testing.T, st *store, id string) *sessionsv1.Session {
	t.Helper()
	got, err := st.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return got
}
