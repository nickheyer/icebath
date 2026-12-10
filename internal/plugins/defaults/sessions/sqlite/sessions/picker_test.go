package sessions

import (
	"maps"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A session is in a workspace when its git repo root is the workspace, or when it has no repo root and its folder is the workspace or
// under it with either separator. A path character that LIKE reads as a wildcard matches only itself, a workspace of separators alone is
// the root of its disk, and the ids come back in their order (upstream sessions_in_workspace and _workspace_key_clause)
func TestInWorkspaceMatchesTheRepoOrTheFolder(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	at := func(dir, root string) string {
		return storedSession(t, st, &sessionsv1.Session{Directory: dir, GitRoot: root})
	}
	repo := at("/work/repo/sub", "/work/repo")
	plain := at("/work/repo", "")
	nested := at("/work/repo/deep/er", "")
	sibling := at("/work/repo-other", "")
	elsewhere := at("/work/repo/sub", "/elsewhere")
	windows := at(`C:\work\repo\x`, "")
	wild := at("/workXrepo/a", "")
	in := func(ids []string, workspace string) []string {
		t.Helper()
		got, err := st.InWorkspace(ctx, ids, workspace)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got, want := in([]string{sibling, nested, repo, "missing", plain, elsewhere, repo, windows}, "/work/repo/"), []string{nested, repo, plain}; !slices.Equal(got, want) {
		t.Errorf("the repo's workspace holds %v, want %v", got, want)
	}
	if got, want := in([]string{windows, plain}, `C:\work\repo`), []string{windows}; !slices.Equal(got, want) {
		t.Errorf("a folder with backslashes holds %v, want %v", got, want)
	}
	if got := in([]string{wild, plain}, "/work_repo"); len(got) != 0 {
		t.Errorf("an underscore matched another character: %v", got)
	}
	if got, want := in([]string{plain, nested, windows}, "/"), []string{plain, nested}; !slices.Equal(got, want) {
		t.Errorf("the root holds %v, want %v", got, want)
	}
	if got := in([]string{plain}, "  "); got != nil {
		t.Errorf("a blank workspace holds %v", got)
	}
	if got := in(nil, "/work"); got != nil {
		t.Errorf("no ids give %v", got)
	}
}

// The picker reads in one read where each root was opened, the columns of each segment and the newest reply a person is shown of each
// session: live or folded, with text, never hidden and never the notice of a failed turn, a carrier shown as the reply it wraps and a
// handoff alone passed over. A reply that calls tools counts with the text a display read shows of it: its own text, also when that text
// opens the way a handoff does, and nothing for a bare tool marker. An id the store does not have is left out of every map (upstream
// picker_session_facts, _last_reply and test_picker_last_reply_shows_a_tool_calling_reply_the_transcript_shows)
func TestPickerReadsTheFactsOfARow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	stamp := func(seconds int64) *timestamppb.Timestamp { return timestamppb.New(time.Unix(seconds, 0)) }
	assistant := func(text string, seconds int64) *sessionsv1.Message {
		return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text, Time: stamp(seconds)}
	}
	home := storedSession(t, st, &sessionsv1.Session{Directory: "/w/app", GitRoot: "/w", GitBranch: "main"})
	storedExec(t, st, `UPDATE sessions SET pinned = 1, last_activity_at = 5000 WHERE id = ?`, home)
	hidden, calling, failed := assistant("secret", 300), assistant("calling", 400), assistant("That turn did not finish.", 500)
	hidden.Display, failed.Display = "hidden", ledgerFailedTurn
	calling.ToolCalls = []*sessionsv1.ToolCall{{Id: "c1", Name: "terminal", Arguments: "{}"}}
	shortened, takenBack := assistant("shortened", 600), assistant("taken back", 700)
	shortened.ModelOnly, takenBack.Removed = true, true
	storedMessages(t, st, home, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "first prompt", Time: stamp(100)}, assistant("reply one", 200),
		hidden, calling, failed, shortened, takenBack)
	// An activity time outside the trust window gives way to the newest message, and a session without trusted times reads the zero time
	drifted := storedSession(t, st, nil)
	storedMessages(t, st, drifted, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "hi", Time: stamp(300)})
	storedExec(t, st, `UPDATE sessions SET last_activity_at = 1e15 WHERE id = ?`, drifted)
	blank := storedSession(t, st, nil)
	storedExec(t, st, `UPDATE sessions SET started_at = -5, last_activity_at = NULL WHERE id = ?`, blank)
	started := storedSession(t, st, nil)
	storedExec(t, st, `UPDATE sessions SET started_at = 42, last_activity_at = NULL WHERE id = ?`, started)
	// A carrier shows the reply it wraps, and a handoff alone shows nothing, so the reply before it stands
	wrapped := storedSession(t, st, nil)
	carrier := assistant("wrapped reply", 200)
	carrier.Sent = contexts.PriorHeader + "\nwrapped reply\n\n" + contexts.Delimiter + "\n\n" + contexts.Handoff + " so far\n\n" + contexts.EndMarker
	carrier.Summary = true
	storedMessages(t, st, wrapped, assistant("answer before", 100), carrier)
	alone := storedSession(t, st, nil)
	handoff := assistant(contexts.Handoff+" so far\n\n"+contexts.EndMarker, 200)
	handoff.Summary = true
	storedMessages(t, st, alone, assistant("answer before", 100), handoff)
	silent := storedSession(t, st, nil)
	storedMessages(t, st, silent, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "anyone there", Time: stamp(100)})
	// A reply that calls tools shows its text even when it reads like a reworded handoff, and a bare tool marker shows nothing
	working := storedSession(t, st, nil)
	reworded := assistant("[CONTEXT COMPACTION — REFERENCE ONLY] The prior turns were compacted into this handoff.\n\n"+
		"## Historical Task Snapshot\n- checking the parser", 200)
	reworded.ToolCalls = []*sessionsv1.ToolCall{{Id: "c2", Name: "terminal", Arguments: "{}"}}
	storedMessages(t, st, working, assistant("answer before", 100), reworded)
	marking := storedSession(t, st, nil)
	marker := assistant("[memory]", 200)
	marker.ToolCalls = []*sessionsv1.ToolCall{{Id: "c3", Name: "memory", Arguments: "{}"}}
	storedMessages(t, st, marking, assistant("answer before", 100), marker)

	facts, err := st.Picker(ctx, []string{home, "missing"}, []string{home, drifted, blank, started, "missing"},
		[]string{home, wrapped, alone, silent, working, marking, "missing", home})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]sessions.PickerRoot{home: {Directory: "/w/app", GitRoot: "/w"}}; !maps.Equal(facts.Roots, want) {
		t.Errorf("the roots read %v, want %v", facts.Roots, want)
	}
	if len(facts.Segments) != 4 {
		t.Errorf("the segments read %v, want the four the store has", facts.Segments)
	}
	segment := facts.Segments[home]
	if segment.Preview != "first prompt" || segment.Branch != "main" || !segment.Pinned || !segment.Active.Equal(time.Unix(5000, 0)) {
		t.Errorf("the segment with every column reads %+v", segment)
	}
	if got := facts.Segments[drifted]; got.Preview != "hi" || got.Pinned || !got.Active.Equal(time.Unix(300, 0)) {
		t.Errorf("a segment with an untrusted activity time reads %+v, want the time of its newest message", got)
	}
	if got := facts.Segments[blank]; got.Preview != "" || !got.Active.IsZero() {
		t.Errorf("a segment without trusted times reads %+v", got)
	}
	if got := facts.Segments[started]; !got.Active.Equal(time.Unix(42, 0)) {
		t.Errorf("a segment with only its start reads %+v", got)
	}
	if want := map[string]string{home: "calling", wrapped: "wrapped reply", alone: "answer before", marking: "answer before",
		working: "[CONTEXT COMPACTION — REFERENCE ONLY] The prior turns were compacted into this handoff. ## Historical Task Snapshot - checking " +
			"the parser"}; !maps.Equal(facts.Replies, want) {
		t.Errorf("the replies read %v, want %v", facts.Replies, want)
	}
	empty, err := st.Picker(ctx, nil, nil, nil)
	if err != nil || empty.Roots == nil || empty.Segments == nil || empty.Replies == nil || len(empty.Roots)+len(empty.Segments)+len(empty.Replies) != 0 {
		t.Errorf("a picker read of nothing gives %+v (%v)", empty, err)
	}
}

// Each id maps to the session that holds its conversation now: the target of its local receipt, else the tip of the compression chain of
// a session compression ended, else itself, and an id the store does not have is left out (upstream session_current_segments and
// test_behavioral_parity_including_retargeted_and_malformed_receipts)
func TestSegmentsMapEachIDToItsSessionNow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	plain, owner, target, blank := storedSession(t, st, nil), storedSession(t, st, nil), storedSession(t, st, nil), storedSession(t, st, nil)
	receipt := func(session, target string) {
		storedExec(t, st, `INSERT INTO session_receipts (session_id, profile, principal_id, request_id, route, target_id, entry_json, policy_json,
			created_at) VALUES (?, 'default', 'local:test', ?, 'local', ?, '{}', '{}', 1)`, session, "request-"+session, target)
	}
	receipt(owner, target)
	receipt(blank, "")
	root := ownedTestSession(t, st)
	if err := st.Append(ctx, root, plainMessage(sessionsv1.Role_ROLE_USER, "hello")); err != nil {
		t.Fatal(err)
	}
	tip, err := st.Continue(ctx, root, compressionRevision(t, st, root), &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("so far")})
	if err != nil {
		t.Fatal(err)
	}
	got, err := st.Segments(ctx, []string{plain, owner, blank, root, tip.GetId(), "missing", owner})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{plain: plain, owner: target, blank: blank, root: tip.GetId(), tip.GetId(): tip.GetId()}
	if !maps.Equal(got, want) {
		t.Errorf("the segments read %v, want %v", got, want)
	}
	if none, err := st.Segments(ctx, nil); err != nil || none == nil || len(none) != 0 {
		t.Errorf("no ids read %v (%v)", none, err)
	}
}

// The receipt of each id is found by its primary key, the id itself, so the lookup of the session a conversation routes to never scans the
// receipts (upstream test_covering_index_created_and_used_by_all_three_queries)
func TestSegmentsFindTheReceiptByItsKey(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ledgerPlan(t, readDB(t, st), "sqlite_autoindex_session_receipts_1", segmentFactsQuery, `["local-001", "local-002"]`)
}

// The sessions of one subagent come newest started first, by id from the greatest when two started at once, and only sessions of subagent
// conversations count (upstream subagent_session_ids)
func TestSubagentSessionsNewestFirst(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	parent := storedSession(t, st, nil)
	spawn := func(id, subagent string, started int64, source string) {
		record := &sessionsv1.Session{Id: id, Source: source, SubagentId: subagent, Created: timestamppb.New(time.Unix(started, 0))}
		if source == sessions.SourceSubagent {
			record.Relation, record.ParentId = sessions.RelationSubagent, parent
		}
		storedSession(t, st, record)
	}
	spawn("sub-a", "agent-1", 100, sessions.SourceSubagent)
	spawn("sub-b", "agent-1", 200, sessions.SourceSubagent)
	spawn("sub-c", "agent-1", 200, sessions.SourceSubagent)
	spawn("sub-d", "agent-2", 300, sessions.SourceSubagent)
	spawn("app-e", "agent-1", 400, "app")
	if got, err := st.SubagentSessions(ctx, "agent-1"); err != nil || !slices.Equal(got, []string{"sub-c", "sub-b", "sub-a"}) {
		t.Errorf("the sessions of agent-1 are %v (%v)", got, err)
	}
	for _, subagent := range []string{"", "nobody"} {
		if got, err := st.SubagentSessions(ctx, subagent); err != nil || len(got) != 0 {
			t.Errorf("the subagent %q has the sessions %v (%v)", subagent, got, err)
		}
	}
}
