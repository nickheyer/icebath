package sessions

import (
	"database/sql"
	"errors"
	"math"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// continuedFrom publishes a continuation of the session that starts with the messages, a summary when none are given, and returns its id
func continuedFrom(t *testing.T, st *store, id string, list ...*sessionsv1.Message) string {
	t.Helper()
	if len(list) == 0 {
		list = []*sessionsv1.Message{compressionSummary("the summary of " + id)}
	}
	child, err := st.Continue(t.Context(), id, compressionRevision(t, st, id), &sessionsv1.Session{}, list)
	if err != nil {
		t.Fatal(err)
	}
	return child.GetId()
}

// madeFrom creates a session that came from the parent by the relation and returns its id. An empty parent makes a session of its own
func madeFrom(t *testing.T, st *store, parent, relation string) string {
	t.Helper()
	created, err := st.Create(t.Context(), &sessionsv1.Session{Profile: "default", Source: "app", ParentId: parent, Relation: relation})
	if err != nil {
		t.Fatal(err)
	}
	return created.GetId()
}

// lineageChild stores a session row under the parent with the relation as it is, the way an import or a reset stores one, which Create
// refuses for a continuation and for a child without a relation
func lineageChild(t *testing.T, exec func(string, ...any), id, parent, relation string, started time.Time) {
	t.Helper()
	exec(`INSERT INTO sessions (id, profile, source, relation, conversation_id, parent_session_id, started_at) VALUES (?, 'default', 'app', ?, ?, ?, ?)`,
		id, relation, id, parent, seconds(started))
}

// storedIn stores the message in the session as it is, whichever process runs the session
func storedIn(t *testing.T, st *store, id string, m *sessionsv1.Message) {
	t.Helper()
	if err := st.write(t.Context(), func(tx *sql.Tx) error { return insert(t.Context(), tx, id, m) }); err != nil {
		t.Fatal(err)
	}
}

// lineageTexts returns the text of each message
func lineageTexts(list []*sessionsv1.Message) []string {
	out := make([]string, len(list))
	for i, m := range list {
		out[i] = m.GetText()
	}
	return out
}

// The chain runs forward from the session to its tip without the sessions before it and takes the continuation a walk prefers where a
// parent has two. An empty id gives an empty list, and a session the store does not have is its own one-session chain (upstream
// get_compression_chain and test_chain_walks_forward_from_the_segment_to_the_tip)
func TestChainWalksForwardFromTheSession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, root, exec, _ := compressionStore(t, "")
	mid := continuedFrom(t, st, root)
	tip := continuedFrom(t, st, mid)
	for id, want := range map[string][]string{root: {root, mid, tip}, mid: {mid, tip}, tip: {tip}, "missing": {"missing"}} {
		if got, err := st.Chain(ctx, id); err != nil || !slices.Equal(got, want) {
			t.Errorf("Chain(%s) = %v, %v, want %v", id, got, err, want)
		}
	}
	if got, err := st.Chain(ctx, ""); err != nil || len(got) != 0 {
		t.Errorf("Chain(\"\") = %v, %v, want an empty list", got, err)
	}
	// A second open continuation of the middle session that is more recent than the tip takes the walk, as it takes Tip's
	lineageChild(t, exec, "second-continuation", mid, sessions.RelationContinuation, time.Now().Add(time.Hour))
	want := []string{root, mid, "second-continuation"}
	if got, err := st.Chain(ctx, root); err != nil || !slices.Equal(got, want) {
		t.Errorf("Chain(%s) = %v, %v, want %v", root, got, err, want)
	}
	if got, err := st.Tip(ctx, root); err != nil || got != want[len(want)-1] {
		t.Errorf("Tip(%s) = %q, %v, want the last session of the chain", root, got, err)
	}
}

// The root is the first session above the session over every relation: continuations, subagents, branches and the child a reset makes.
// A session without a parent, a session the store does not have and an empty id are their own root (upstream get_conversation_root)
func TestRootClimbsEveryRelation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, root, exec, _ := compressionStore(t, "")
	tip := continuedFrom(t, st, root)
	subagent := madeFrom(t, st, tip, sessions.RelationSubagent)
	branch := madeFrom(t, st, subagent, sessions.RelationBranch)
	lineageChild(t, exec, "reset-child", branch, "", time.Now())
	for _, id := range []string{root, tip, subagent, branch, "reset-child"} {
		if got, err := st.Root(ctx, id); err != nil || got != root {
			t.Errorf("Root(%s) = %q, %v, want %s", id, got, err, root)
		}
	}
	for _, id := range []string{"missing", ""} {
		if got, err := st.Root(ctx, id); err != nil || got != id {
			t.Errorf("Root(%q) = %q, %v, want the id itself", id, got, err)
		}
	}
}

// A resume loads the tip of the chain, then the deepest continuation below it that holds a message of any visibility, taking the latest
// started continuation at each step. It never enters a branch, a subagent, a fork, a spawned session or the child of a reset, goes on
// below a session that ended at a boundary through a continuation, and lands on the tip when nothing on the way holds a message (upstream
// resolve_resume_session_id, test_resume_target_counts_rows_of_every_visibility,
// test_resume_target_honours_every_conversation_boundary_reason and test_prefers_most_recent_child_when_fork_exists)
func TestResumeTargetIsTheDeepestHolderBelowTheTip(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, root, exec, _ := compressionStore(t, "")
	tip := continuedFrom(t, st, root)
	target := func(want string) {
		t.Helper()
		if got, err := st.ResumeTarget(ctx, root); err != nil || got != want {
			t.Errorf("ResumeTarget(%s) = %q, %v, want %s", root, got, err, want)
		}
	}
	target(tip)
	// An empty continuation below a tip that did not end does not move the target, and it does once it holds a message
	lineageChild(t, exec, "deeper", tip, sessions.RelationContinuation, time.Now().Add(time.Minute))
	target(tip)
	newer := plainMessage(sessionsv1.Role_ROLE_USER, "newer")
	storedIn(t, st, "deeper", newer)
	target("deeper")
	// A message taken back still holds the session
	exec(`UPDATE messages SET active = 0, compacted = 0 WHERE id = ?`, newer.GetId())
	target("deeper")
	// So does a message a compaction folded
	exec(`UPDATE messages SET active = 0, compacted = 1 WHERE id = ?`, newer.GetId())
	target("deeper")
	// Children that start a conversation of their own never take the resume, whatever they hold
	for _, relation := range []string{sessions.RelationBranch, sessions.RelationSubagent, sessions.RelationFork, sessions.RelationSpawned} {
		storedIn(t, st, madeFrom(t, st, "deeper", relation), plainMessage(sessionsv1.Role_ROLE_USER, relation))
	}
	lineageChild(t, exec, "reset-child", "deeper", "", time.Now().Add(2*time.Minute))
	storedIn(t, st, "reset-child", plainMessage(sessionsv1.Role_ROLE_USER, "after the reset"))
	target("deeper")
	// A continuation below holds the resume, also once the session above it ended at a boundary: only the relation of a child says
	// whether it goes on with the conversation, and the child a reset makes carries none
	lineageChild(t, exec, "past", "deeper", sessions.RelationContinuation, time.Now().Add(3*time.Minute))
	storedIn(t, st, "past", plainMessage(sessionsv1.Role_ROLE_USER, "past"))
	target("past")
	exec(`UPDATE sessions SET ended_at = ?, end_reason = ? WHERE id = 'deeper'`, seconds(time.Now()), sessions.EndIdle)
	target("past")
	// Of two continuations of one session the walk takes the latest started, and stays above it while it holds nothing
	lineageChild(t, exec, "newest", "deeper", sessions.RelationContinuation, time.Now().Add(4*time.Minute))
	target("deeper")
	storedIn(t, st, "newest", plainMessage(sessionsv1.Role_ROLE_USER, "newest"))
	target("newest")
	// Nothing on the way holds a message: the tip, which is the session itself when nothing continued it
	empty := madeFrom(t, st, "", "")
	exec(`UPDATE sessions SET ended_at = ?, end_reason = ? WHERE id = ?`, seconds(time.Now()), sessions.EndCompression, empty)
	lineageChild(t, exec, "empty-tip", empty, sessions.RelationContinuation, time.Now())
	for id, want := range map[string]string{empty: "empty-tip", "empty-tip": "empty-tip", "missing": "missing", "": ""} {
		if got, err := st.ResumeTarget(ctx, id); err != nil || got != want {
			t.Errorf("ResumeTarget(%q) = %q, %v, want %q", id, got, err, want)
		}
	}
}

// A display resume reads the climb over continuations of parents that ended for compression, oldest first and the session last. A
// branch, a subagent, a continuation of a parent that did not end for compression, a session without a parent, an empty id and a session
// the store does not have read alone (upstream _resume_lineage_ids and test_a_delegated_child_reads_its_own_lineage_only_once_marked)
func TestResumeLineageClimbsCompressionEdges(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, root, exec, _ := compressionStore(t, "")
	mid := continuedFrom(t, st, root)
	tip := continuedFrom(t, st, mid)
	branch := madeFrom(t, st, tip, sessions.RelationBranch)
	subagent := madeFrom(t, st, tip, sessions.RelationSubagent)
	lineageChild(t, exec, "loose", branch, sessions.RelationContinuation, time.Now())
	for id, want := range map[string][]string{tip: {root, mid, tip}, mid: {root, mid}, root: {root}, branch: {branch}, subagent: {subagent},
		"loose": {"loose"}} {
		if got, err := st.ResumeLineage(ctx, id); err != nil || !slices.Equal(got, want) {
			t.Errorf("ResumeLineage(%s) = %v, %v, want %v", id, got, err, want)
		}
	}
	for _, id := range []string{"missing", ""} {
		if got, err := st.ResumeLineage(ctx, id); err != nil || !slices.Equal(got, []string{id}) {
			t.Errorf("ResumeLineage(%q) = %v, %v, want the id alone", id, got, err)
		}
	}
}

// The subagent sessions of a session are those below it and below the sessions it continues, at every depth and with their own
// continuations. A subagent session owns none, the walk up stops at a branch, and another session's subagents are never among them
// (upstream delegate_descendant_ids)
func TestDelegatesWalkUpThenDown(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	delegates := func(st *store, id string, want ...string) {
		t.Helper()
		got, err := st.Delegates(ctx, id)
		if err != nil || !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))) {
			t.Errorf("Delegates(%s) = %v, %v, want %v", id, got, err, want)
		}
	}
	st, root, _, _ := compressionStore(t, "")
	tip := continuedFrom(t, st, root)
	kid := madeFrom(t, st, tip, sessions.RelationSubagent)
	early := madeFrom(t, st, root, sessions.RelationSubagent)
	grandkid := madeFrom(t, st, kid, sessions.RelationSubagent)
	other := madeFrom(t, st, "", "")
	madeFrom(t, st, other, sessions.RelationSubagent)
	delegates(st, tip, kid, early, grandkid)
	delegates(st, kid)
	delegates(st, "missing")
	delegates(st, "")

	// A subagent session's continuation belongs to the subagent's owner with its own subagents, and walks up to the subagent session alone
	parent := madeFrom(t, st, "", "")
	helper := madeFrom(t, st, parent, sessions.RelationSubagent)
	if err := st.Own(ctx, helper); err != nil {
		t.Fatal(err)
	}
	helperTip := continuedFrom(t, st, helper)
	helperKid := madeFrom(t, st, helperTip, sessions.RelationSubagent)
	delegates(st, parent, helper, helperTip, helperKid)
	delegates(st, helperTip, helperKid)

	// A branch owns its own subagents and none of its parent's, and the parent owns none of the branch's
	top := madeFrom(t, st, "", "")
	topKid := madeFrom(t, st, top, sessions.RelationSubagent)
	branch := madeFrom(t, st, top, sessions.RelationBranch)
	branchKid := madeFrom(t, st, branch, sessions.RelationSubagent)
	delegates(st, branch, branchKid)
	delegates(st, top, topKid)
}

// The prefix of a session is what a display of its resume lineage shows from the sessions before it, oldest first and without row ids:
// rows join by uid across the sessions, a message shows its newest candidate at the place of its first row, a message whose newest row of
// any kind was taken back shows nothing, a message whose shown row the session stores belongs to the session, and a bare tool marker reads
// as no text (upstream get_ancestor_display_prefix, whose _rows_to_conversation strips stale tool call markers)
func TestAncestorPrefixIsWhatTheSessionsBeforeShow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	user := func(text string) *sessionsv1.Message { return plainMessage(sessionsv1.Role_ROLE_USER, text) }
	appended := func(st *store, id string, list ...*sessionsv1.Message) {
		t.Helper()
		if err := st.Append(ctx, id, list...); err != nil {
			t.Fatal(err)
		}
	}
	prefix := func(st *store, id string, want ...string) []*sessionsv1.Message {
		t.Helper()
		got, err := st.AncestorPrefix(ctx, id)
		if err != nil || !slices.Equal(lineageTexts(got), want) {
			t.Errorf("AncestorPrefix(%s) = %v, %v, want %v", id, lineageTexts(got), err, want)
		}
		for _, m := range got {
			if m.GetId() != 0 {
				t.Errorf("the prefix of %s keeps the row id %d of %q", id, m.GetId(), m.GetText())
			}
		}
		return got
	}

	// Every session before the session, oldest first; a session in the middle has only what lies above it
	st, root, exec, _ := compressionStore(t, "")
	first := user("root 1")
	appended(st, root, first, user("root 2"))
	exec(`INSERT INTO message_reactions (message_id, session_id, author, emoji, at, seen) VALUES (?, ?, 'user', 'thumbs up', 5, 1)`, first.GetId(), root)
	mid := continuedFrom(t, st, root, compressionSummary("first summary"))
	appended(st, mid, user("mid 1"))
	tip := continuedFrom(t, st, mid, compressionSummary("second summary"))
	appended(st, tip, user("tip 1"))
	got := prefix(st, tip, "root 1", "root 2", "first summary", "mid 1")
	if len(got) > 0 {
		if reactions := got[0].GetReactions(); len(reactions) != 1 || reactions[0].GetEmoji() != "thumbs up" || reactions[0].GetAuthor() != "user" ||
			!reactions[0].GetSeen() {
			t.Errorf("the first message of the prefix has the reactions %v, want the one it got", reactions)
		}
	}
	prefix(st, mid, "root 1", "root 2")
	prefix(st, root)
	prefix(st, "missing")
	prefix(st, "")

	// A message folded by a compaction shows once, beside the summary that took its place
	st, root, _, _ = compressionStore(t, "")
	appended(st, root, user("archived by compaction"))
	if err := st.Compact(ctx, root, math.MaxInt64, compressionRevision(t, st, root), []*sessionsv1.Message{compressionSummary("summary")}, nil, nil); err != nil {
		t.Fatal(err)
	}
	prefix(st, continuedFrom(t, st, root), "archived by compaction", "summary")

	// A message the session carries forward shows in the session, and so is not in the prefix
	st, root, _, _ = compressionStore(t, "")
	kept := user("protected tail")
	appended(st, root, user("older"), kept)
	prefix(st, continuedFrom(t, st, root, compressionSummary("summary"), &sessionsv1.Message{Role: kept.GetRole(), Text: kept.GetText(), Uid: kept.GetUid()}),
		"older")

	// The active row of an earlier session outshows the session's own copy that a compaction folded, so the prefix shows it
	st, root, _, _ = compressionStore(t, "")
	carried := user("carried")
	appended(st, root, carried)
	kid := continuedFrom(t, st, root, compressionSummary("summary"), &sessionsv1.Message{Role: carried.GetRole(), Text: "carried", Uid: carried.GetUid()})
	if err := st.Compact(ctx, kid, math.MaxInt64, compressionRevision(t, st, kid), []*sessionsv1.Message{compressionSummary("later summary")}, nil, nil); err != nil {
		t.Fatal(err)
	}
	prefix(st, kid, "carried")

	// A message whose newest row was taken back in a later session shows nothing, and a carried copy shows at the place of its first row
	st, root, exec, _ = compressionStore(t, "")
	a, b, gone := user("a"), user("b"), user("taken back")
	appended(st, root, a, b, gone)
	mid = continuedFrom(t, st, root, compressionSummary("summary"), &sessionsv1.Message{Role: a.GetRole(), Text: "a as carried", Uid: a.GetUid()},
		&sessionsv1.Message{Role: gone.GetRole(), Text: gone.GetText(), Uid: gone.GetUid()})
	exec(`UPDATE messages SET active = 0, compacted = 0 WHERE session_id = ? AND message_uid = ?`, mid, gone.GetUid())
	tip = continuedFrom(t, st, mid)
	prefix(st, tip, "a as carried", "b", "summary")

	// A branch, a subagent and a continuation of a parent that did not end for compression read alone, so they have no prefix
	branch := madeFrom(t, st, tip, sessions.RelationBranch)
	storedIn(t, st, branch, user("branch"))
	prefix(st, branch)
	prefix(st, madeFrom(t, st, tip, sessions.RelationSubagent))
	lineageChild(t, exec, "loose", branch, sessions.RelationContinuation, time.Now())
	prefix(st, "loose")

	// A bare tool marker as the text of a reply that calls tools reads as no text, and the calls stay
	st, root, _, _ = compressionStore(t, "")
	marker := callMessage("m1", "{}")
	marker.Text = "[memory]"
	appended(st, root, user("save this"), marker, resultMessage("m1", "saved"))
	if got = prefix(st, continuedFrom(t, st, root), "save this", "", "saved"); len(got) == 3 && len(got[1].GetToolCalls()) != 1 {
		t.Errorf("the marked reply of the prefix has the calls %v", got[1].GetToolCalls())
	}
}

// A continuation takes its parent's route, peer, folder, git facts, tool list, pin, source and surface, its own model and settings as
// given, and the handoff as its active messages in order, and it is no fork; the parent ends for compression. A parent with no pin and no
// tool list gives a continuation with neither (upstream test_publish_ends_the_parent_and_lands_the_child_with_the_handoff,
// test_publish_child_continues_the_parents_whole_tool_pin, test_publish_child_inherits_an_empty_cwd_and_stores_its_config_as_given and
// the pin of test_publish_stamps_unset_ancestors_with_the_parents_surface_and_carries_its_state)
func TestContinueTakesTheParentsConversationFacts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const facts = `SELECT COALESCE(session_key, '') || '|' || COALESCE(chat_id, '') || '|' || COALESCE(chat_type, '') || '|' ||
		COALESCE(thread_id, '') || '|' || COALESCE(user_id, '') || '|' || COALESCE(cwd, '') || '|' || COALESCE(git_branch, '') || '|' ||
		COALESCE(git_repo_root, '') || '|' || COALESCE(tool_names, '') || '|' || COALESCE(tools_hash, '') || '|' || source || '|' || surface || '|' ||
		pinned FROM sessions WHERE id = ?`
	st, parent, exec, row := compressionStore(t, "")
	exec(`INSERT INTO system_prompts (hash, prompt) VALUES ('tools-1', '[{"name":"read_file"}]')`)
	exec(`UPDATE sessions SET session_key = 'agent:main:k', chat_id = 'c1', chat_type = 'dm', thread_id = 't1', user_id = 'u1', cwd = '/work/a',
		git_branch = 'main', git_repo_root = '/work', tool_names = 'read_file', tools_hash = 'tools-1', surface = 'telegram', pinned = 1 WHERE id = ?`,
		parent)
	child, err := st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{Model: "model-b", ModelConfig: `{"max_iterations":3}`},
		[]*sessionsv1.Message{compressionSummary("summary"), plainMessage(sessionsv1.Role_ROLE_USER, "protected tail")})
	if err != nil {
		t.Fatal(err)
	}
	if child.GetRelation() != sessions.RelationContinuation || child.GetParentId() != parent || sessions.Forked(child) || child.GetModel() != "model-b" ||
		child.GetModelConfig() != `{"max_iterations":3}` || child.GetMessages() != 2 {
		t.Fatalf("the continuation is %v", child)
	}
	var want, got string
	if err := row(facts, parent).Scan(&want); err != nil {
		t.Fatal(err)
	}
	if err := row(facts, child.GetId()).Scan(&got); err != nil || got != want || want != "agent:main:k|c1|dm|t1|u1|/work/a|main|/work|read_file|tools-1|app|telegram|1" {
		t.Fatalf("the continuation has the facts %q (%v), the parent %q", got, err, want)
	}
	left, err := st.Get(ctx, parent)
	if err != nil || left.GetEnded() == nil || left.GetEndReason() != sessions.EndCompression {
		t.Fatalf("the parent is %v, %v, want it ended for compression", left, err)
	}
	active, err := st.Messages(ctx, child.GetId(), sessions.Model)
	if err != nil || !slices.Equal(lineageTexts(active), []string{"summary", "protected tail"}) {
		t.Fatalf("the continuation holds %v, %v", lineageTexts(active), err)
	}
	if tip, err := st.Tip(ctx, parent); err != nil || tip != child.GetId() {
		t.Fatalf("Tip(%s) = %q, %v, want the continuation", parent, tip, err)
	}

	// A parent without a pin or a tool list
	st, parent, _, row = compressionStore(t, "")
	child, err = st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("s")})
	if err != nil {
		t.Fatal(err)
	}
	var bare bool
	if err := row(`SELECT c.tool_names IS p.tool_names AND c.tools_hash IS p.tools_hash AND c.pinned = 0 AND p.pinned = 0
		FROM sessions c JOIN sessions p ON p.id = c.parent_session_id WHERE c.id = ?`, child.GetId()).Scan(&bare); err != nil || !bare {
		t.Fatalf("the continuation of a parent without a pin or a tool list has one: %v", err)
	}
}

// The messages a publication stores are stamped with the rows they became in the continuation, in order, with their uids, their given
// times and their versions, so a later write of a message names its row and repairs it in place; the copies of the parent's messages past
// the watermark follow them under new ids, are counted, and the originals stay in the parent. A watermark of 0 copies every active message,
// no watermark copies nothing, and a watermark without a ceiling copies everything after it (upstream
// test_publish_returns_the_handoff_row_state_a_reflush_resolves_to, test_publish_watermark_variants and
// test_publish_clones_the_foreign_tail_after_the_watermark_up_to_the_ceiling)
func TestContinueStampsTheHandoffItStores(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	user := func(text string) *sessionsv1.Message { return plainMessage(sessionsv1.Role_ROLE_USER, text) }
	publish := func(st *store, parent string, watermark *int64, list ...*sessionsv1.Message) *sessionsv1.Session {
		t.Helper()
		var child string
		if err := st.write(ctx, func(tx *sql.Tx) error {
			var err error
			child, err = st.continueTx(ctx, tx, publication{parent: parent, messages: list, watermark: watermark})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		got, err := st.Get(ctx, child)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	held := func(st *store, id string, want ...string) []*sessionsv1.Message {
		t.Helper()
		active, err := st.Messages(ctx, id, sessions.Model)
		if err != nil || !slices.Equal(lineageTexts(active), want) {
			t.Fatalf("%s holds %v, %v, want %v", id, lineageTexts(active), err, want)
		}
		return active
	}

	st, parent, _, _ := compressionStore(t, "", user("turn 0"))
	marked := held(st, parent, "turn 0")[0].GetId()
	if err := st.Append(ctx, parent, user("foreign")); err != nil {
		t.Fatal(err)
	}
	foreign := held(st, parent, "turn 0", "foreign")[1].GetId()
	summary, draft := compressionSummary("summary"), &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "draft"}
	summary.Time, draft.Time = timestamppb.New(time.Unix(1000, 0)), timestamppb.New(time.Unix(1001, 0))
	child := publish(st, parent, &marked, summary, draft)
	rows := held(st, child.GetId(), "summary", "draft", "foreign")
	for i, m := range []*sessionsv1.Message{summary, draft} {
		if m.GetId() != rows[i].GetId() || m.GetUid() == "" || m.GetUid() != rows[i].GetUid() || m.GetVersion() == "" ||
			m.GetTime().AsTime().Unix() != int64(1000+i) {
			t.Errorf("the handoff message %d is stamped %v, its row is %v", i, m, rows[i])
		}
	}
	if rows[2].GetId() == foreign || child.GetMessages() != 3 {
		t.Errorf("the copy of the parent's message has the id %d of the original %d, and the continuation counts %d messages", rows[2].GetId(), foreign,
			child.GetMessages())
	}
	held(st, parent, "turn 0", "foreign")
	final := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "final", Id: draft.GetId(), Version: draft.GetVersion()}
	if out := mendBatch(t, st, child.GetId(), final)[0]; out.ID != draft.GetId() || out.Disposition != sessions.BatchRepaired {
		t.Fatalf("the write of the stamped draft answered %+v, want the repair of row %d", out, draft.GetId())
	}
	held(st, child.GetId(), "summary", "final", "foreign")

	// A watermark of 0, the mark of a session without messages, copies every active message stored since
	st, parent, _, _ = compressionStore(t, "")
	if err := st.Append(ctx, parent, user("arrived")); err != nil {
		t.Fatal(err)
	}
	zero := int64(0)
	held(st, publish(st, parent, &zero, compressionSummary("s")).GetId(), "s", "arrived")
	// No watermark copies nothing
	st, parent, _, _ = compressionStore(t, "", user("turn 0"), user("turn 1"))
	held(st, publish(st, parent, nil, compressionSummary("s")).GetId(), "s")
	// A watermark without a ceiling copies everything after it
	st, parent, _, _ = compressionStore(t, "", user("turn 0"))
	marked = held(st, parent, "turn 0")[0].GetId()
	if err := st.Append(ctx, parent, user("late 1"), user("late 2")); err != nil {
		t.Fatal(err)
	}
	unbounded := publish(st, parent, &marked, compressionSummary("s"))
	held(st, unbounded.GetId(), "s", "late 1", "late 2")
	if unbounded.GetMessages() != 3 {
		t.Errorf("the continuation counts %d messages, want 3", unbounded.GetMessages())
	}
}

// A refused publication writes nothing: a summary that hands nothing over and a parent ended at a boundary leave the parent as it was and
// no continuation, a parent ended for compression is refused until ReopenOrphan gives it back and then continues, and a taken child id
// leaves the parent live and the session that has the id as it was. An end for a boundary after the publication keeps the end for
// compression and its time (upstream test_publish_input_shape_refusals_touch_nothing,
// test_publish_heals_an_automatic_end_but_refuses_a_deliberate_one, test_publish_refuses_a_child_id_already_recorded,
// test_publisher_and_explicit_end_both_commit_orders and test_reopen_and_publish_both_commit_orders)
func TestContinueRefusalsWriteNothing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, parent, exec, row := compressionStore(t, "", plainMessage(sessionsv1.Role_ROLE_USER, "turn 0"))
	continued := func(child string, list ...*sessionsv1.Message) (*sessionsv1.Session, error) {
		return st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{Id: child}, list)
	}
	left := func(ended bool, reason string) {
		t.Helper()
		var at sql.NullFloat64
		var got sql.NullString
		var children int
		if err := row(`SELECT ended_at, end_reason, (SELECT COUNT(*) FROM sessions WHERE parent_session_id = ?1) FROM sessions WHERE id = ?1`, parent).
			Scan(&at, &got, &children); err != nil {
			t.Fatal(err)
		}
		if at.Valid != ended || got.String != reason || children != 0 {
			t.Fatalf("the parent is ended %v for %q with %d children, want ended %v for %q and none", at.Valid, got.String, children, ended, reason)
		}
	}
	if _, err := continued(""); !errors.Is(err, fault.ErrCompressionPublishRefused) {
		t.Fatalf("an empty handoff = %v", err)
	}
	left(false, "")
	exec(`UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndReset, parent)
	if _, err := continued("", compressionSummary("s")); !errors.Is(err, fault.ErrCompressionPublishRefused) {
		t.Fatalf("a parent ended at a boundary = %v", err)
	}
	left(true, sessions.EndReset)
	// Continue reads an end for compression as a continuation published since its revision (sessions.Compression)
	exec(`UPDATE sessions SET end_reason = ? WHERE id = ?`, sessions.EndCompression, parent)
	if _, err := continued("", compressionSummary("s")); !errors.Is(err, sessions.ErrStale) {
		t.Fatalf("a parent ended for compression = %v", err)
	}
	left(true, sessions.EndCompression)
	if reopened, err := st.ReopenOrphan(ctx, parent); err != nil || !reopened {
		t.Fatalf("ReopenOrphan = %v, %v, want the parent back", reopened, err)
	}
	left(false, "")
	other := madeFrom(t, st, "", "")
	if _, err := continued(other, compressionSummary("s")); !errors.Is(err, fault.ErrConflict) {
		t.Fatalf("a taken child id = %v", err)
	}
	left(false, "")
	var otherParent string
	var otherRows int
	if err := row(`SELECT COALESCE(parent_session_id, ''), (SELECT COUNT(*) FROM messages WHERE session_id = ?1) FROM sessions WHERE id = ?1`, other).
		Scan(&otherParent, &otherRows); err != nil || otherParent != "" || otherRows != 0 {
		t.Fatalf("the session with the taken id has the parent %q and %d messages: %v", otherParent, otherRows, err)
	}
	child, err := continued("", compressionSummary("s"))
	if err != nil {
		t.Fatal(err)
	}
	var before float64
	if err := row(`SELECT ended_at FROM sessions WHERE id = ?`, parent).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if err := st.End(ctx, parent, sessions.EndReset); err != nil {
		t.Fatal(err)
	}
	var after float64
	var reason string
	if err := row(`SELECT ended_at, end_reason FROM sessions WHERE id = ?`, parent).Scan(&after, &reason); err != nil || after != before ||
		reason != sessions.EndCompression {
		t.Fatalf("an end after the publication left the parent ended at %v for %q, want %v for compression: %v", after, reason, before, err)
	}
	if tip, err := st.Tip(ctx, parent); err != nil || tip != child.GetId() {
		t.Fatalf("Tip(%s) = %q, %v, want the continuation", parent, tip, err)
	}
}

// A publication under the summary lock lands only for the holder of a live lock, or of an expired lock nobody took that it renews first,
// and the lock is still the holder's after it. Another holder's lock, no lock, a holder that never took one, a lock on another session and
// no holder at all are refused as busy and write nothing, and a refused publication leaves an expired lock as it found it (upstream
// test_publish_under_a_lease_succeeds_for_the_holder_and_refuses_everyone_else, test_publish_with_a_released_or_foreign_holder_is_lease_lost,
// test_publish_revives_the_holders_expired_but_unclaimed_lease and test_a_refused_publish_leaves_the_lease_as_it_found_it)
func TestPublicationFencesOnTheSummaryLock(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, parent, exec, row := compressionStore(t, "", plainMessage(sessionsv1.Role_ROLE_USER, "turn 0"))
	publish := func(child, holder string) error {
		return st.write(ctx, func(tx *sql.Tx) error {
			_, err := st.continueTx(ctx, tx, publication{parent: parent, child: child, messages: []*sessionsv1.Message{compressionSummary("s")},
				holder: holder, lease: true, refresh: holder != "", ttl: time.Minute})
			return err
		})
	}
	locked := func(holder string, expires float64) {
		t.Helper()
		exec(`DELETE FROM compression_locks WHERE session_id = ?`, parent)
		if holder != "" {
			exec(`INSERT INTO compression_locks (session_id, holder, acquired_at, expires_at) VALUES (?, ?, 1, ?)`, parent, holder, expires)
		}
	}
	refused := func(holder string) {
		t.Helper()
		if err := publish("refused", holder); !errors.Is(err, fault.ErrCompressionBusy) {
			t.Fatalf("a publication as %q = %v, want busy", holder, err)
		}
		var ended sql.NullFloat64
		var children int
		if err := row(`SELECT ended_at, (SELECT COUNT(*) FROM sessions WHERE parent_session_id = ?1) FROM sessions WHERE id = ?1`, parent).
			Scan(&ended, &children); err != nil || ended.Valid || children != 0 {
			t.Fatalf("a refused publication as %q left the parent ended %v with %d children: %v", holder, ended.Valid, children, err)
		}
	}
	// Another holder's live lock, also one that another holder took after the lock of the publication expired
	locked("holder-a", 9e9)
	refused("holder-b")
	locked("holder-b", 9e9)
	refused("holder-a")
	// No lock, a holder that never took one, a lock on another session and no holder at all
	locked("", 0)
	refused("holder-a")
	refused("never")
	exec(`INSERT INTO compression_locks (session_id, holder, acquired_at, expires_at) VALUES ('other', 'holder-a', 1, 9e9)`)
	refused("holder-a")
	refused("")
	// A publication refused after the renewal leaves the expired lock expired
	taken := madeFrom(t, st, "", "")
	locked("holder-a", 2)
	if err := publish(taken, "holder-a"); !errors.Is(err, fault.ErrConflict) {
		t.Fatalf("a publication to a taken id = %v", err)
	}
	var expires float64
	if err := row(`SELECT expires_at FROM compression_locks WHERE session_id = ?`, parent).Scan(&expires); err != nil || expires != 2 {
		t.Fatalf("the refused publication left the lock expiring at %v, want 2: %v", expires, err)
	}
	// The holder of the expired lock that nobody took renews it and lands, and the lock stays the holder's
	if err := publish("landed", "holder-a"); err != nil {
		t.Fatal(err)
	}
	var holder string
	if err := row(`SELECT holder, expires_at FROM compression_locks WHERE session_id = ?`, parent).Scan(&holder, &expires); err != nil ||
		holder != "holder-a" || expires <= now() {
		t.Fatalf("after the publication the lock is %q until %v, want holder-a's and live: %v", holder, expires, err)
	}
	if tip, err := st.Tip(ctx, parent); err != nil || tip != "landed" {
		t.Fatalf("Tip(%s) = %q, %v, want the continuation", parent, tip, err)
	}
}

// lineageRace runs the two writes at once and returns what each answered
func lineageRace(first, second func() error) [2]error {
	done := make(chan error, 1)
	go func() { done <- second() }()
	err := first()
	return [2]error{err, <-done}
}

// Writes racing on one session land on one of the states promised whatever their order: of two publications one lands and the other writes
// nothing, a publication and an end for a boundary either refuse the publication or keep the end for compression, of two reopens one
// reopens, a reopen racing a publication on a parent ended for compression always reopens and a continuation lands only after it, and of
// the renewal of an expired summary lock and a reopen exactly one wins (upstream test_two_unfenced_publishers_land_exactly_one_child,
// test_publisher_racing_an_explicit_end_lands_on_one_of_the_two_promised_states, test_two_reopeners_exactly_one_wins,
// test_reopener_racing_a_publisher_lands_on_one_of_the_two_promised_states and test_stale_refresh_racing_a_reopen_never_both_succeed)
func TestLineageWritesRaceToOneOutcome(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	endOf := func(row func(string, ...any) *sql.Row, id string) (bool, string) {
		t.Helper()
		var at sql.NullFloat64
		var reason sql.NullString
		if err := row(`SELECT ended_at, end_reason FROM sessions WHERE id = ?`, id).Scan(&at, &reason); err != nil {
			t.Fatal(err)
		}
		return at.Valid, reason.String
	}
	tipOf := func(st *store, id string) string {
		t.Helper()
		tip, err := st.Tip(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return tip
	}

	// Two publications
	st, parent, _, row := compressionStore(t, "", plainMessage(sessionsv1.Role_ROLE_USER, "turn 0"))
	revision := compressionRevision(t, st, parent)
	var children [2]string
	publishAs := func(i int) func() error {
		return func() error {
			child, err := st.Continue(ctx, parent, revision, &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("s")})
			if err == nil {
				children[i] = child.GetId()
			}
			return err
		}
	}
	errs := lineageRace(publishAs(0), publishAs(1))
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatalf("two publications answered %v, want one landed", errs)
	}
	winner := children[0] + children[1]
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE parent_session_id = ?`, parent); n != 1 || tipOf(st, parent) != winner {
		t.Fatalf("two publications left %d continuations, want the one that landed", n)
	}

	// A publication and an end for a boundary
	st, parent, _, row = compressionStore(t, "", plainMessage(sessionsv1.Role_ROLE_USER, "turn 0"))
	revision = compressionRevision(t, st, parent)
	var child *sessionsv1.Session
	errs = lineageRace(func() error {
		var err error
		child, err = st.Continue(ctx, parent, revision, &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("s")})
		return err
	}, func() error { return st.End(ctx, parent, sessions.EndReset) })
	if errs[1] != nil {
		t.Fatalf("the end failed: %v", errs[1])
	}
	_, reason := endOf(row, parent)
	switch {
	case errs[0] == nil:
		if reason != sessions.EndCompression || tipOf(st, parent) != child.GetId() {
			t.Fatalf("the publication landed and the parent ended for %q", reason)
		}
	case errors.Is(errs[0], fault.ErrCompressionPublishRefused):
		if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE parent_session_id = ?`, parent); reason != sessions.EndReset || n != 0 {
			t.Fatalf("the publication was refused and the parent ended for %q with %d continuations", reason, n)
		}
	default:
		t.Fatalf("a publication racing an end = %v", errs[0])
	}

	// Two reopens, then a reopen and a publication
	st, parent, exec, row := compressionStore(t, "", plainMessage(sessionsv1.Role_ROLE_USER, "turn 0"))
	revision = compressionRevision(t, st, parent)
	orphaned := func() {
		exec(`UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, parent)
	}
	orphaned()
	var reopened [2]bool
	reopenAs := func(i int) func() error {
		return func() error {
			var err error
			reopened[i], err = st.ReopenOrphan(ctx, parent)
			return err
		}
	}
	if errs = lineageRace(reopenAs(0), reopenAs(1)); errs[0] != nil || errs[1] != nil || reopened[0] == reopened[1] {
		t.Fatalf("two reopens answered %v and %v, want one reopened", reopened, errs)
	}
	orphaned()
	reopened = [2]bool{}
	var landed *sessionsv1.Session
	errs = lineageRace(reopenAs(0), func() error {
		var err error
		landed, err = st.Continue(ctx, parent, revision, &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("s")})
		return err
	})
	if errs[0] != nil || !reopened[0] {
		t.Fatalf("a reopen racing a publication = %v, %v, want the parent back", reopened[0], errs[0])
	}
	ended, reason := endOf(row, parent)
	switch {
	case errs[1] == nil:
		if reason != sessions.EndCompression || tipOf(st, parent) != landed.GetId() {
			t.Fatalf("the publication landed after the reopen and the parent ended for %q", reason)
		}
	case errors.Is(errs[1], sessions.ErrStale):
		if ended || tipOf(st, parent) != parent {
			t.Fatalf("the publication was refused and the parent is ended %v with the tip %q", ended, tipOf(st, parent))
		}
	default:
		t.Fatalf("a publication racing a reopen = %v", errs[1])
	}

	// A renewal of an expired lock and a reopen
	st, parent, exec, row = compressionStore(t, "")
	orphaned()
	exec(`INSERT INTO compression_locks (session_id, holder, acquired_at, expires_at) VALUES (?, 'compressor', 1, 2)`, parent)
	locks := coordination{st}
	var won, renewed bool
	errs = lineageRace(func() error {
		var err error
		won, err = st.ReopenOrphan(ctx, parent)
		return err
	}, func() error {
		var err error
		renewed, err = locks.RefreshCompressionLock(ctx, parent, "compressor", time.Minute)
		return err
	})
	if errs[0] != nil || errs[1] != nil || won == renewed {
		t.Fatalf("a reopen and a renewal answered %v and %v (%v), want exactly one", won, renewed, errs)
	}
	holder, err := locks.CompressionLockHolder(ctx, parent)
	if err != nil {
		t.Fatal(err)
	}
	ended, reason = endOf(row, parent)
	if won && (holder != "" || ended) || renewed && (holder != "compressor" || reason != sessions.EndCompression) {
		t.Fatalf("after the race the lock is %q and the parent is ended %v for %q", holder, ended, reason)
	}
}

// ReopenOrphan gives back a parent compression ended, with its messages, and answers false after; it leaves an end for a boundary as it is,
// keeps a parent with a continuation closed whether the continuation ended or not, and is not held back by a child that starts a
// conversation of its own (upstream test_reopen_gives_the_parent_back_when_nothing_claims_the_lineage and
// test_reopen_refuses_every_other_state)
func TestReopenOrphanLeavesEveryOtherState(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, parent, exec, row := compressionStore(t, "", plainMessage(sessionsv1.Role_ROLE_USER, "turn 0"), plainMessage(sessionsv1.Role_ROLE_USER, "turn 1"))
	ended := func(reason string) {
		exec(`UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, reason, parent)
	}
	reopen := func(want bool) {
		t.Helper()
		if got, err := st.ReopenOrphan(ctx, parent); err != nil || got != want {
			t.Fatalf("ReopenOrphan = %v, %v, want %v", got, err, want)
		}
	}
	ended(sessions.EndCompression)
	reopen(true)
	reopen(false)
	if active, err := st.Messages(ctx, parent, sessions.Model); err != nil || !slices.Equal(lineageTexts(active), []string{"turn 0", "turn 1"}) {
		t.Fatalf("the reopened parent holds %v, %v", lineageTexts(active), err)
	}
	// An end for a boundary stays
	ended(sessions.EndReset)
	reopen(false)
	var reason string
	if err := row(`SELECT end_reason FROM sessions WHERE id = ?`, parent).Scan(&reason); err != nil || reason != sessions.EndReset {
		t.Fatalf("the parent ended for a boundary now ends for %q: %v", reason, err)
	}
	// Children that start a conversation of their own leave the parent free
	ended(sessions.EndCompression)
	for _, relation := range []string{sessions.RelationBranch, sessions.RelationSubagent, sessions.RelationFork, sessions.RelationSpawned, ""} {
		lineageChild(t, exec, "kid-"+relation, parent, relation, time.Now())
	}
	reopen(true)
	// A continuation keeps it closed, whether the continuation ended or not
	ended(sessions.EndCompression)
	lineageChild(t, exec, "continued", parent, sessions.RelationContinuation, time.Now())
	reopen(false)
	exec(`UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = 'continued'`, sessions.EndReset)
	reopen(false)
}

// Overloads counted at once each get a count of their own, a count stored again replaces the one before and clamps at zero, a recovery
// clock disarmed is armed again by a later deadline, and an empty id and a session the store does not have read zero and write nothing
// (upstream test_overload_streak_defaults_clamps_and_increments_atomically, test_counters_default_persist_and_clamp and
// test_counters_unknown_session_reads_default_and_writes_nothing)
func TestCompressionCountersCountEachOverload(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, _, _ := compressionStore(t, "")
	if n, ok, err := st.Overloaded(ctx, id); err != nil || !ok || n != 1 {
		t.Fatalf("the first overload = %d, %v, %v", n, ok, err)
	}
	counts, failures := make(chan int, 8), make(chan error, 8)
	for range 8 {
		go func() {
			n, _, err := st.Overloaded(ctx, id)
			counts <- n
			failures <- err
		}()
	}
	var seen []int
	for range 8 {
		if err := <-failures; err != nil {
			t.Fatal(err)
		}
		seen = append(seen, <-counts)
	}
	if slices.Sort(seen); !slices.Equal(seen, []int{2, 3, 4, 5, 6, 7, 8, 9}) {
		t.Fatalf("eight overloads at once answered %v, want each its own count", seen)
	}
	for _, step := range []struct {
		counter sessions.Counter
		value   int
	}{{sessions.CounterOverload, 4}, {sessions.CounterOverload, -2}, {sessions.CounterFallback, 3}, {sessions.CounterFallback, -5},
		{sessions.CounterIneffective, 2}, {sessions.CounterIneffective, -1}} {
		if err := st.SetCounter(ctx, id, step.counter, step.value); err != nil {
			t.Fatal(err)
		}
		got, err := st.Counters(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if stored := map[sessions.Counter]int{sessions.CounterOverload: got.Overload, sessions.CounterFallback: got.Fallback,
			sessions.CounterIneffective: got.Ineffective}[step.counter]; stored != max(step.value, 0) {
			t.Fatalf("the counter %d stored as %d reads %d", step.counter, step.value, stored)
		}
	}
	deadline := time.Unix(2000000000, 0)
	for _, at := range []time.Time{deadline, {}, deadline.Add(time.Minute)} {
		if err := st.SetRecovery(ctx, id, at); err != nil {
			t.Fatal(err)
		}
		if got, err := st.Counters(ctx, id); err != nil || !got.Recovery.Equal(at) && !(at.IsZero() && got.Recovery.IsZero()) {
			t.Fatalf("the recovery clock set to %v reads %v, %v", at, got.Recovery, err)
		}
	}
	for _, missing := range []string{"", "missing"} {
		for _, counter := range []sessions.Counter{sessions.CounterFallback, sessions.CounterIneffective, sessions.CounterOverload} {
			if err := st.SetCounter(ctx, missing, counter, 3); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.SetRecovery(ctx, missing, deadline); err != nil {
			t.Fatal(err)
		}
		if got, err := st.Counters(ctx, missing); err != nil || got != (sessions.Counters{}) {
			t.Fatalf("Counters(%q) = %v, %v, want zero", missing, got, err)
		}
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE id IN ('', 'missing')`); n != 0 {
		t.Fatalf("the counters of sessions the store does not have made %d rows", n)
	}
}
