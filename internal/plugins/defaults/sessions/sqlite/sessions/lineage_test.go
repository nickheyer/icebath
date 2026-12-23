package sessions

import (
	"database/sql"
	"errors"
	"math"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// continuedFrom publishes a continuation of id starting with list (or a default summary) and returns its ID.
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

func madeFrom(t *testing.T, st *store, parent, relation string) string {
	t.Helper()
	created, err := st.Create(t.Context(), &sessionsv1.Session{Profile: "default", Source: "app", ParentId: parent, Relation: relation})
	if err != nil {
		t.Fatal(err)
	}
	return created.GetId()
}

// lineageChild inserts a raw child session row with relation, bypassing Create restrictions on continuations and empty relations.
func lineageChild(t *testing.T, exec func(string, ...any), id, parent, relation string, started time.Time) {
	t.Helper()
	exec(`INSERT INTO sessions (id, profile, source, relation, conversation_id, parent_session_id, started_at) VALUES (?, 'default', 'app', ?, ?, ?, ?)`,
		id, relation, id, parent, seconds(started))
}

func storedIn(t *testing.T, st *store, id string, m *sessionsv1.Message) {
	t.Helper()
	if err := st.write(t.Context(), func(tx *sql.Tx) error { return insert(t.Context(), tx, id, m) }); err != nil {
		t.Fatal(err)
	}
}

func lineageTexts(list []*sessionsv1.Message) []string {
	out := make([]string, len(list))
	for i, m := range list {
		out[i] = m.GetText()
	}
	return out
}

// TestChainWalksForwardFromTheSession verifies Chain walks forward to the preferred tip without ancestors (upstream get_compression_chain,
// test_chain_walks_forward_from_the_segment_to_the_tip).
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
		t.Errorf("Chain(\"\") = %v, %v, want empty", got, err)
	}
	// A newer open continuation of mid becomes the preferred walk target, matching Tip.
	lineageChild(t, exec, "second-continuation", mid, sessions.RelationContinuation, time.Now().Add(time.Hour))
	want := []string{root, mid, "second-continuation"}
	if got, err := st.Chain(ctx, root); err != nil || !slices.Equal(got, want) {
		t.Errorf("Chain(%s) = %v, %v, want %v", root, got, err, want)
	}
	if got, err := st.Tip(ctx, root); err != nil || got != want[len(want)-1] {
		t.Errorf("Tip(%s) = %q, %v, want %s", root, got, err, want[len(want)-1])
	}
}

// TestRootClimbsEveryRelation verifies Root climbs across continuations, subagents, branches, and reset children (upstream
// get_conversation_root).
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
			t.Errorf("Root(%q) = %q, %v, want %q", id, got, err, id)
		}
	}
}

// TestResumeTargetIsTheDeepestHolderBelowTheTip checks ResumeTarget resolves to the deepest latest continuation holding any message row
// (upstream resolve_resume_session_id, test_resume_target_counts_rows_of_every_visibility,
// test_resume_target_honours_every_conversation_boundary_reason, test_prefers_most_recent_child_when_fork_exists).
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
	// Empty continuation below tip is skipped until it contains a message.
	lineageChild(t, exec, "deeper", tip, sessions.RelationContinuation, time.Now().Add(time.Minute))
	target(tip)
	newer := plainMessage(sessionsv1.Role_ROLE_USER, "newer")
	storedIn(t, st, "deeper", newer)
	target("deeper")
	// Inactive/rewound rows still qualify a continuation.
	exec(`UPDATE messages SET active = 0, compacted = 0 WHERE id = ?`, newer.GetId())
	target("deeper")
	// Compacted rows still qualify a continuation.
	exec(`UPDATE messages SET active = 0, compacted = 1 WHERE id = ?`, newer.GetId())
	target("deeper")
	// Branches, subagents, forks, spawned sessions, and reset children are ignored.
	for _, relation := range []string{sessions.RelationBranch, sessions.RelationSubagent, sessions.RelationFork, sessions.RelationSpawned} {
		storedIn(t, st, madeFrom(t, st, "deeper", relation), plainMessage(sessionsv1.Role_ROLE_USER, relation))
	}
	lineageChild(t, exec, "reset-child", "deeper", "", time.Now().Add(2*time.Minute))
	storedIn(t, st, "reset-child", plainMessage(sessionsv1.Role_ROLE_USER, "after the reset"))
	target("deeper")
	// Continuations remain traversable even below a parent that ended with a boundary reason.
	lineageChild(t, exec, "past", "deeper", sessions.RelationContinuation, time.Now().Add(3*time.Minute))
	storedIn(t, st, "past", plainMessage(sessionsv1.Role_ROLE_USER, "past"))
	target("past")
	exec(`UPDATE sessions SET ended_at = ?, end_reason = ? WHERE id = 'deeper'`, seconds(time.Now()), sessions.EndIdle)
	target("past")
	// Among sibling continuations, select the most recently started non-empty branch.
	lineageChild(t, exec, "newest", "deeper", sessions.RelationContinuation, time.Now().Add(4*time.Minute))
	target("deeper")
	storedIn(t, st, "newest", plainMessage(sessionsv1.Role_ROLE_USER, "newest"))
	target("newest")
	// When no continuation has messages, resolve to the tip.
	empty := madeFrom(t, st, "", "")
	exec(`UPDATE sessions SET ended_at = ?, end_reason = ? WHERE id = ?`, seconds(time.Now()), sessions.EndCompression, empty)
	lineageChild(t, exec, "empty-tip", empty, sessions.RelationContinuation, time.Now())
	for id, want := range map[string]string{empty: "empty-tip", "empty-tip": "empty-tip", "missing": "missing", "": ""} {
		if got, err := st.ResumeTarget(ctx, id); err != nil || got != want {
			t.Errorf("ResumeTarget(%q) = %q, %v, want %q", id, got, err, want)
		}
	}
}

// TestResumeLineageClimbsCompressionEdges checks ResumeLineage traverses only continuations of compression-ended parents (upstream
// _resume_lineage_ids, test_a_delegated_child_reads_its_own_lineage_only_once_marked).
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
			t.Errorf("ResumeLineage(%q) = %v, %v, want [%q]", id, got, err, id)
		}
	}
}

// TestDelegatesWalkUpThenDown verifies Delegates collects descendant subagents across continuations while stopping at branches and
// subagent boundaries (upstream delegate_descendant_ids).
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

	// A subagent's continuation resolves back up only to the subagent itself and has its own nested subagents.
	parent := madeFrom(t, st, "", "")
	helper := madeFrom(t, st, parent, sessions.RelationSubagent)
	if err := st.Own(ctx, helper); err != nil {
		t.Fatal(err)
	}
	helperTip := continuedFrom(t, st, helper)
	helperKid := madeFrom(t, st, helperTip, sessions.RelationSubagent)
	delegates(st, parent, helper, helperTip, helperKid)
	delegates(st, helperTip, helperKid)

	// Branches isolate subagent visibility from their parent lineage.
	top := madeFrom(t, st, "", "")
	topKid := madeFrom(t, st, top, sessions.RelationSubagent)
	branch := madeFrom(t, st, top, sessions.RelationBranch)
	branchKid := madeFrom(t, st, branch, sessions.RelationSubagent)
	delegates(st, branch, branchKid)
	delegates(st, top, topKid)
}

// TestAncestorPrefixIsWhatTheSessionsBeforeShow checks folded display messages, reactions, zeroed IDs, and bare tool-marker stripping
// (upstream get_ancestor_display_prefix).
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
				t.Errorf("prefix of %s retained row ID %d on %q", id, m.GetId(), m.GetText())
			}
		}
		return got
	}

	// Walk all earlier segments oldest first; intermediate segments exclude descendant messages.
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
			t.Errorf("first prefix message reactions = %v, want thumbs up", reactions)
		}
	}
	prefix(st, mid, "root 1", "root 2")
	prefix(st, root)
	prefix(st, "missing")
	prefix(st, "")

	// Compacted messages remain visible alongside their summary.
	st, root, _, _ = compressionStore(t, "")
	appended(st, root, user("archived by compaction"))
	if err := st.Compact(ctx, root, math.MaxInt64, compressionRevision(t, st, root), []*sessionsv1.Message{compressionSummary("summary")}, nil, nil); err != nil {
		t.Fatal(err)
	}
	prefix(st, continuedFrom(t, st, root), "archived by compaction", "summary")

	// Messages copied forward into the target session belong to the target session, not the prefix.
	st, root, _, _ = compressionStore(t, "")
	kept := user("protected tail")
	appended(st, root, user("older"), kept)
	prefix(st, continuedFrom(t, st, root, compressionSummary("summary"), &sessionsv1.Message{Role: kept.GetRole(), Text: kept.GetText(), Uid: kept.GetUid()}),
		"older")

	// Active ancestor copy outranks a compacted copy in the child, so it stays in the prefix.
	st, root, _, _ = compressionStore(t, "")
	carried := user("carried")
	appended(st, root, carried)
	kid := continuedFrom(t, st, root, compressionSummary("summary"), &sessionsv1.Message{Role: carried.GetRole(), Text: "carried", Uid: carried.GetUid()})
	if err := st.Compact(ctx, kid, math.MaxInt64, compressionRevision(t, st, kid), []*sessionsv1.Message{compressionSummary("later summary")}, nil, nil); err != nil {
		t.Fatal(err)
	}
	prefix(st, kid, "carried")

	// Deactivated messages in later segments hide earlier copies; copied rows retain their original display position.
	st, root, exec, _ = compressionStore(t, "")
	a, b, gone := user("a"), user("b"), user("taken back")
	appended(st, root, a, b, gone)
	mid = continuedFrom(t, st, root, compressionSummary("summary"), &sessionsv1.Message{Role: a.GetRole(), Text: "a as carried", Uid: a.GetUid()},
		&sessionsv1.Message{Role: gone.GetRole(), Text: gone.GetText(), Uid: gone.GetUid()})
	exec(`UPDATE messages SET active = 0, compacted = 0 WHERE session_id = ? AND message_uid = ?`, mid, gone.GetUid())
	tip = continuedFrom(t, st, mid)
	prefix(st, tip, "a as carried", "b", "summary")

	// Branches, subagents, and non-compression continuations have no ancestor prefix.
	branch := madeFrom(t, st, tip, sessions.RelationBranch)
	storedIn(t, st, branch, user("branch"))
	prefix(st, branch)
	prefix(st, madeFrom(t, st, tip, sessions.RelationSubagent))
	lineageChild(t, exec, "loose", branch, sessions.RelationContinuation, time.Now())
	prefix(st, "loose")

	// Bare tool markers are cleared while preserving tool calls.
	st, root, _, _ = compressionStore(t, "")
	marker := callMessage("m1", "{}")
	marker.Text = "[memory]"
	appended(st, root, user("save this"), marker, resultMessage("m1", "saved"))
	if got = prefix(st, continuedFrom(t, st, root), "save this", "", "saved"); len(got) == 3 && len(got[1].GetToolCalls()) != 1 {
		t.Errorf("tool calls = %v, want 1", got[1].GetToolCalls())
	}
}

// TestContinueTakesTheParentsConversationFacts checks inherited route, peer, workspace, tools, pin, and model fields on Continue (upstream
// test_publish_ends_the_parent_and_lands_the_child_with_the_handoff, test_publish_child_continues_the_parents_whole_tool_pin,
// test_publish_child_inherits_an_empty_cwd_and_stores_its_config_as_given, test_publish_stamps_unset_ancestors_with_the_parents_surface_and_carries_its_state).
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
		t.Fatalf("child = %v", child)
	}
	var want, got string
	if err := row(facts, parent).Scan(&want); err != nil {
		t.Fatal(err)
	}
	if err := row(facts, child.GetId()).Scan(&got); err != nil || got != want || want != "agent:main:k|c1|dm|t1|u1|/work/a|main|/work|read_file|tools-1|app|telegram|1" {
		t.Fatalf("continuation facts = %q (%v), parent = %q", got, err, want)
	}
	left, err := st.Get(ctx, parent)
	if err != nil || left.GetEnded() == nil || left.GetEndReason() != sessions.EndCompression {
		t.Fatalf("parent = %v, %v, want EndCompression", left, err)
	}
	active, err := st.Messages(ctx, child.GetId(), sessions.Model)
	if err != nil || !slices.Equal(lineageTexts(active), []string{"summary", "protected tail"}) {
		t.Fatalf("continuation messages = %v, %v", lineageTexts(active), err)
	}
	if tip, err := st.Tip(ctx, parent); err != nil || tip != child.GetId() {
		t.Fatalf("Tip(%s) = %q, %v, want %s", parent, tip, err, child.GetId())
	}

	// Unpinned parent without tools.
	st, parent, _, row = compressionStore(t, "")
	child, err = st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("s")})
	if err != nil {
		t.Fatal(err)
	}
	var bare bool
	if err := row(`SELECT c.tool_names IS p.tool_names AND c.tools_hash IS p.tools_hash AND c.pinned = 0 AND p.pinned = 0
		FROM sessions c JOIN sessions p ON p.id = c.parent_session_id WHERE c.id = ?`, child.GetId()).Scan(&bare); err != nil || !bare {
		t.Fatalf("unpinned continuation inherited tools or pin: %v", err)
	}
}

// TestContinueStampsTheHandoffItStores checks assigned row IDs/versions/UIDs and watermark tail cloning (upstream
// test_publish_returns_the_handoff_row_state_a_reflush_resolves_to, test_publish_watermark_variants,
// test_publish_clones_the_foreign_tail_after_the_watermark_up_to_the_ceiling).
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
	stored := func(st *store, id string, want ...string) []*sessionsv1.Message {
		t.Helper()
		active, err := st.Messages(ctx, id, sessions.Model)
		if err != nil || !slices.Equal(lineageTexts(active), want) {
			t.Fatalf("%s messages = %v, %v, want %v", id, lineageTexts(active), err, want)
		}
		return active
	}

	st, parent, _, _ := compressionStore(t, "", user("turn 0"))
	marked := stored(st, parent, "turn 0")[0].GetId()
	if err := st.Append(ctx, parent, user("foreign")); err != nil {
		t.Fatal(err)
	}
	foreign := stored(st, parent, "turn 0", "foreign")[1].GetId()
	summary, draft := compressionSummary("summary"), &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "draft"}
	summary.Time, draft.Time = timestamppb.New(time.Unix(1000, 0)), timestamppb.New(time.Unix(1001, 0))
	child := publish(st, parent, &marked, summary, draft)
	rows := stored(st, child.GetId(), "summary", "draft", "foreign")
	for i, m := range []*sessionsv1.Message{summary, draft} {
		if m.GetId() != rows[i].GetId() || m.GetUid() == "" || m.GetUid() != rows[i].GetUid() || m.GetVersion() == "" ||
			m.GetTime().AsTime().Unix() != int64(1000+i) {
			t.Errorf("handoff message %d = %v, stored = %v", i, m, rows[i])
		}
	}
	if rows[2].GetId() == foreign || child.GetMessages() != 3 {
		t.Errorf("copied tail ID = %d (source %d), count = %d, want new ID and count 3", rows[2].GetId(), foreign,
			child.GetMessages())
	}
	stored(st, parent, "turn 0", "foreign")
	final := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "final", Id: draft.GetId(), Version: draft.GetVersion()}
	if out := mendBatch(t, st, child.GetId(), final)[0]; out.ID != draft.GetId() || out.Disposition != sessions.BatchRepaired {
		t.Fatalf("mending draft = %+v, want repair of row %d", out, draft.GetId())
	}
	stored(st, child.GetId(), "summary", "final", "foreign")

	// Watermark of 0 copies all active messages on the parent.
	st, parent, _, _ = compressionStore(t, "")
	if err := st.Append(ctx, parent, user("arrived")); err != nil {
		t.Fatal(err)
	}
	zero := int64(0)
	stored(st, publish(st, parent, &zero, compressionSummary("s")).GetId(), "s", "arrived")
	// Nil watermark skips tail copying.
	st, parent, _, _ = compressionStore(t, "", user("turn 0"), user("turn 1"))
	stored(st, publish(st, parent, nil, compressionSummary("s")).GetId(), "s")
	// Watermark without ceiling copies all later active messages.
	st, parent, _, _ = compressionStore(t, "", user("turn 0"))
	marked = stored(st, parent, "turn 0")[0].GetId()
	if err := st.Append(ctx, parent, user("late 1"), user("late 2")); err != nil {
		t.Fatal(err)
	}
	unbounded := publish(st, parent, &marked, compressionSummary("s"))
	stored(st, unbounded.GetId(), "s", "late 1", "late 2")
	if unbounded.GetMessages() != 3 {
		t.Errorf("continuation message_count = %d, want 3", unbounded.GetMessages())
	}
}

// TestContinueRefusalsWriteNothing verifies Continue atomicity across empty handoffs, ended parents, ID conflicts, and subsequent boundary
// closes (upstream test_publish_input_shape_refusals_touch_nothing, test_publish_heals_an_automatic_end_but_refuses_a_deliberate_one,
// test_publish_refuses_a_child_id_already_recorded, test_publisher_and_explicit_end_both_commit_orders, test_reopen_and_publish_both_commit_orders).
func TestContinueRefusalsWriteNothing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, parent, exec, row := compressionStore(t, "", plainMessage(sessionsv1.Role_ROLE_USER, "turn 0"))
	continued := func(child string, list ...*sessionsv1.Message) (*sessionsv1.Session, error) {
		return st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{Id: child}, list)
	}
	assertParent := func(ended bool, reason string) {
		t.Helper()
		var at sql.NullFloat64
		var got sql.NullString
		var children int
		if err := row(`SELECT ended_at, end_reason, (SELECT COUNT(*) FROM sessions WHERE parent_session_id = ?1) FROM sessions WHERE id = ?1`, parent).
			Scan(&at, &got, &children); err != nil {
			t.Fatal(err)
		}
		if at.Valid != ended || got.String != reason || children != 0 {
			t.Fatalf("parent ended=%v reason=%q children=%d, want %v %q 0", at.Valid, got.String, children, ended, reason)
		}
	}
	if _, err := continued(""); !errors.Is(err, fault.ErrCompressionPublishRefused) {
		t.Fatalf("empty handoff Continue = %v, want ErrCompressionPublishRefused", err)
	}
	assertParent(false, "")
	exec(`UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndReset, parent)
	if _, err := continued("", compressionSummary("s")); !errors.Is(err, fault.ErrCompressionPublishRefused) {
		t.Fatalf("boundary-ended parent Continue = %v, want ErrCompressionPublishRefused", err)
	}
	assertParent(true, sessions.EndReset)
	// Compression-ended parent reports ErrStale against an older revision until ReopenOrphan clears it.
	exec(`UPDATE sessions SET end_reason = ? WHERE id = ?`, sessions.EndCompression, parent)
	if _, err := continued("", compressionSummary("s")); !errors.Is(err, sessions.ErrStale) {
		t.Fatalf("compression-ended parent Continue = %v, want ErrStale", err)
	}
	assertParent(true, sessions.EndCompression)
	if reopened, err := st.ReopenOrphan(ctx, parent); err != nil || !reopened {
		t.Fatalf("ReopenOrphan = %v, %v, want true, nil", reopened, err)
	}
	assertParent(false, "")
	other := madeFrom(t, st, "", "")
	if _, err := continued(other, compressionSummary("s")); !errors.Is(err, fault.ErrConflict) {
		t.Fatalf("conflicting child ID Continue = %v, want ErrConflict", err)
	}
	assertParent(false, "")
	var otherParent string
	var otherRows int
	if err := row(`SELECT COALESCE(parent_session_id, ''), (SELECT COUNT(*) FROM messages WHERE session_id = ?1) FROM sessions WHERE id = ?1`, other).
		Scan(&otherParent, &otherRows); err != nil || otherParent != "" || otherRows != 0 {
		t.Fatalf("existing session mutated: parent=%q messages=%d err=%v", otherParent, otherRows, err)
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
		t.Fatalf("End after Continue altered parent: ended_at=%v reason=%q (want %v, compression): %v", after, reason, before, err)
	}
	if tip, err := st.Tip(ctx, parent); err != nil || tip != child.GetId() {
		t.Fatalf("Tip(%s) = %q, %v, want %s", parent, tip, err, child.GetId())
	}
}

// TestPublicationFencesOnTheSummaryLock verifies compression-lock ownership checks and rollback of expired-lock renewals on publish failure
// (upstream test_publish_under_a_lease_succeeds_for_the_holder_and_refuses_everyone_else,
// test_publish_with_a_released_or_foreign_holder_is_lease_lost, test_publish_revives_the_holders_expired_but_unclaimed_lease,
// test_a_refused_publish_leaves_the_lease_as_it_found_it).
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
			t.Fatalf("publish(%q) = %v, want ErrCompressionBusy", holder, err)
		}
		var ended sql.NullFloat64
		var children int
		if err := row(`SELECT ended_at, (SELECT COUNT(*) FROM sessions WHERE parent_session_id = ?1) FROM sessions WHERE id = ?1`, parent).
			Scan(&ended, &children); err != nil || ended.Valid || children != 0 {
			t.Fatalf("refused publish(%q) mutated parent: ended=%v children=%d err=%v", holder, ended.Valid, children, err)
		}
	}
	// Reject non-owner holders even when an owner's lock expired and someone else took it.
	locked("holder-a", 9e9)
	refused("holder-b")
	locked("holder-b", 9e9)
	refused("holder-a")
	// Reject unlocked sessions, unknown holders, foreign-session locks, and empty holders.
	locked("", 0)
	refused("holder-a")
	refused("never")
	exec(`INSERT INTO compression_locks (session_id, holder, acquired_at, expires_at) VALUES ('other', 'holder-a', 1, 9e9)`)
	refused("holder-a")
	refused("")
	// Rolled-back publish failure must leave an expired lock unrenewed.
	taken := madeFrom(t, st, "", "")
	locked("holder-a", 2)
	if err := publish(taken, "holder-a"); !errors.Is(err, fault.ErrConflict) {
		t.Fatalf("publish to existing ID = %v, want ErrConflict", err)
	}
	var expires float64
	if err := row(`SELECT expires_at FROM compression_locks WHERE session_id = ?`, parent).Scan(&expires); err != nil || expires != 2 {
		t.Fatalf("lock expires_at after failed publish = %v, want 2: %v", expires, err)
	}
	// Unclaimed expired lock is renewed when publish succeeds.
	if err := publish("landed", "holder-a"); err != nil {
		t.Fatal(err)
	}
	var holder string
	if err := row(`SELECT holder, expires_at FROM compression_locks WHERE session_id = ?`, parent).Scan(&holder, &expires); err != nil ||
		holder != "holder-a" || expires <= now() {
		t.Fatalf("lock after publish = %q, %v (want holder-a, live): %v", holder, expires, err)
	}
	if tip, err := st.Tip(ctx, parent); err != nil || tip != "landed" {
		t.Fatalf("Tip(%s) = %q, %v, want landed", parent, tip, err)
	}
}

func lineageRace(first, second func() error) [2]error {
	done := make(chan error, 1)
	go func() { done <- second() }()
	err := first()
	return [2]error{err, <-done}
}

// TestLineageWritesRaceToOneOutcome verifies serialized race outcomes across concurrent Continue, End, ReopenOrphan, and lock refresh
// operations (upstream test_two_unfenced_publishers_land_exactly_one_child, test_publisher_racing_an_explicit_end_lands_on_one_of_the_two_promised_states,
// test_two_reopeners_exactly_one_wins, test_reopener_racing_a_publisher_lands_on_one_of_the_two_promised_states, test_stale_refresh_racing_a_reopen_never_both_succeed).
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

	// Concurrent Continue calls.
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
		t.Fatalf("concurrent Continue results = %v, want exactly one success", errs)
	}
	winner := children[0] + children[1]
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE parent_session_id = ?`, parent); n != 1 || tipOf(st, parent) != winner {
		t.Fatalf("concurrent Continue created %d children, want 1 (%s)", n, winner)
	}

	// Continue racing End.
	st, parent, _, row = compressionStore(t, "", plainMessage(sessionsv1.Role_ROLE_USER, "turn 0"))
	revision = compressionRevision(t, st, parent)
	var child *sessionsv1.Session
	errs = lineageRace(func() error {
		var err error
		child, err = st.Continue(ctx, parent, revision, &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("s")})
		return err
	}, func() error { return st.End(ctx, parent, sessions.EndReset) })
	if errs[1] != nil {
		t.Fatalf("End failed: %v", errs[1])
	}
	_, reason := endOf(row, parent)
	switch {
	case errs[0] == nil:
		if reason != sessions.EndCompression || tipOf(st, parent) != child.GetId() {
			t.Fatalf("Continue succeeded but parent end_reason = %q", reason)
		}
	case errors.Is(errs[0], fault.ErrCompressionPublishRefused):
		if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE parent_session_id = ?`, parent); reason != sessions.EndReset || n != 0 {
			t.Fatalf("Continue refused: reason=%q children=%d, want reset, 0", reason, n)
		}
	default:
		t.Fatalf("Continue racing End = %v", errs[0])
	}

	// Concurrent ReopenOrphan calls, then ReopenOrphan racing Continue.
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
		t.Fatalf("concurrent ReopenOrphan = %v, %v, want exactly one true", reopened, errs)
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
		t.Fatalf("ReopenOrphan racing Continue = %v, %v, want true, nil", reopened[0], errs[0])
	}
	ended, reason := endOf(row, parent)
	switch {
	case errs[1] == nil:
		if reason != sessions.EndCompression || tipOf(st, parent) != landed.GetId() {
			t.Fatalf("Continue succeeded after reopen but parent end_reason = %q", reason)
		}
	case errors.Is(errs[1], sessions.ErrStale):
		if ended || tipOf(st, parent) != parent {
			t.Fatalf("Continue returned ErrStale with ended=%v tip=%q", ended, tipOf(st, parent))
		}
	default:
		t.Fatalf("Continue racing ReopenOrphan = %v", errs[1])
	}

	// Expired lock renewal racing ReopenOrphan.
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
		t.Fatalf("ReopenOrphan=%v RefreshCompressionLock=%v (%v), want mutually exclusive", won, renewed, errs)
	}
	holder, err := locks.CompressionLockHolder(ctx, parent)
	if err != nil {
		t.Fatal(err)
	}
	ended, reason = endOf(row, parent)
	if won && (holder != "" || ended) || renewed && (holder != "compressor" || reason != sessions.EndCompression) {
		t.Fatalf("post-race state inconsistent: holder=%q ended=%v reason=%q", holder, ended, reason)
	}
}

// TestReopenOrphanLeavesEveryOtherState verifies ReopenOrphan only reopens compression-ended parents with no continuations (upstream
// test_reopen_gives_the_parent_back_when_nothing_claims_the_lineage, test_reopen_refuses_every_other_state).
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
		t.Fatalf("reopened parent messages = %v, %v", lineageTexts(active), err)
	}
	// Boundary end stays intact.
	ended(sessions.EndReset)
	reopen(false)
	var reason string
	if err := row(`SELECT end_reason FROM sessions WHERE id = ?`, parent).Scan(&reason); err != nil || reason != sessions.EndReset {
		t.Fatalf("boundary end_reason = %q, want %s: %v", reason, sessions.EndReset, err)
	}
	// Non-continuation children do not block ReopenOrphan.
	ended(sessions.EndCompression)
	for _, relation := range []string{sessions.RelationBranch, sessions.RelationSubagent, sessions.RelationFork, sessions.RelationSpawned, ""} {
		lineageChild(t, exec, "kid-"+relation, parent, relation, time.Now())
	}
	reopen(true)
	// Any continuation (open or ended) leaves the parent closed.
	ended(sessions.EndCompression)
	lineageChild(t, exec, "continued", parent, sessions.RelationContinuation, time.Now())
	reopen(false)
	exec(`UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = 'continued'`, sessions.EndReset)
	reopen(false)
}

// TestCompressionCountersCountEachOverload checks atomic overload increments, clamping, recovery deadlines, and missing-session no-ops
// (upstream test_overload_streak_defaults_clamps_and_increments_atomically, test_counters_default_persist_and_clamp,
// test_counters_unknown_session_reads_default_and_writes_nothing).
func TestCompressionCountersCountEachOverload(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, _, _ := compressionStore(t, "")
	if n, ok, err := st.Overloaded(ctx, id); err != nil || !ok || n != 1 {
		t.Fatalf("first Overloaded = %d, %v, %v", n, ok, err)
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
		t.Fatalf("concurrent Overloaded counts = %v, want 2..9", seen)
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
			t.Fatalf("counter %d stored %d = %d", step.counter, step.value, stored)
		}
	}
	deadline := time.Unix(2000000000, 0)
	for _, at := range []time.Time{deadline, {}, deadline.Add(time.Minute)} {
		if err := st.SetRecovery(ctx, id, at); err != nil {
			t.Fatal(err)
		}
		if got, err := st.Counters(ctx, id); err != nil || !got.Recovery.Equal(at) && !(at.IsZero() && got.Recovery.IsZero()) {
			t.Fatalf("recovery timestamp set to %v read back as %v, %v", at, got.Recovery, err)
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
		t.Fatalf("counter writes for missing sessions created %d rows", n)
	}
}
