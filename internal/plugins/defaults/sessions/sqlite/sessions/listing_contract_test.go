package sessions

import (
	"slices"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// sessionsListingSeed stores upstream's _seed_listing: two app sessions, a telegram one, an ended one in /proj/a, an archived one and a
// hidden one, each titled so the rule for empty sessions lists it
func sessionsListingSeed(t *testing.T, st *store) {
	t.Helper()
	for _, record := range []*sessionsv1.Session{{Id: "sessions-li-app1", Title: "app one"}, {Id: "sessions-li-app2", Title: "app two"},
		{Id: "sessions-li-tg", Title: "telegram chat", Source: "telegram"}, {Id: "sessions-li-ended", Title: "ended", Directory: "/proj/a"},
		{Id: "sessions-li-arch", Title: "archived"}, {Id: "sessions-li-hid", Title: "hidden", Hidden: true}} {
		storedSession(t, st, record)
	}
	if err := st.End(t.Context(), "sessions-li-ended", sessions.EndNewSession); err != nil {
		t.Fatal(err)
	}
	storedExec(t, st, `UPDATE sessions SET archived = 1 WHERE id = 'sessions-li-arch'`)
}

// sessionsListed lists the filter and returns the ids it holds sorted, failing the test unless Count counts as many
func sessionsListed(t *testing.T, st *store, f *sessionsv1.Filter) []string {
	t.Helper()
	ids := slices.Sorted(slices.Values(listedIDs(t, st, f)))
	if n, err := st.Count(t.Context(), f); err != nil || n != len(ids) {
		t.Fatalf("Count(%v) = %d, %v, the listing holds %v", f, n, err, ids)
	}
	return ids
}

// The default listing leaves out archived and hidden sessions and keeps an ended one; the archive switches add or keep only the archived
// sessions and the hidden switch adds the hidden one; a source narrows, excluded sources go, and a source holds together with the archive
// switch; a folder admits the sessions at or under it; and each count matches its listing (upstream
// test_list_default_excludes_archived_and_hidden, test_list_archived_and_hidden_switches, test_list_source_filters,
// test_list_cwd_prefix_filter, test_session_counts_match_listing, test_kanban_rows_stay_out_of_the_session_list)
func TestSessionsContractListingSwitches(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	sessionsListingSeed(t, st)
	visible := []string{"sessions-li-app1", "sessions-li-app2", "sessions-li-ended", "sessions-li-tg"}
	for _, c := range []struct {
		filter *sessionsv1.Filter
		want   []string
	}{
		{&sessionsv1.Filter{}, visible},
		{&sessionsv1.Filter{IncludeArchived: true}, []string{"sessions-li-app1", "sessions-li-app2", "sessions-li-arch", "sessions-li-ended",
			"sessions-li-tg"}},
		{&sessionsv1.Filter{OnlyArchived: true}, []string{"sessions-li-arch"}},
		{&sessionsv1.Filter{IncludeHidden: true}, []string{"sessions-li-app1", "sessions-li-app2", "sessions-li-ended", "sessions-li-hid",
			"sessions-li-tg"}},
		{&sessionsv1.Filter{Source: "telegram"}, []string{"sessions-li-tg"}},
		{&sessionsv1.Filter{ExcludeSources: []string{"app"}}, []string{"sessions-li-tg"}},
		{&sessionsv1.Filter{ExcludeSources: []string{"cron", "kanban", "subagent", "tool"}}, visible},
		{&sessionsv1.Filter{Source: "app", OnlyArchived: true}, []string{"sessions-li-arch"}},
		{&sessionsv1.Filter{Source: "telegram", OnlyArchived: true}, nil},
		{&sessionsv1.Filter{Directory: "/proj"}, []string{"sessions-li-ended"}},
		{&sessionsv1.Filter{Directory: "/nowhere"}, nil},
	} {
		if got := sessionsListed(t, st, c.filter); !slices.Equal(got, c.want) {
			t.Errorf("the listing %v holds %v, want %v", c.filter, got, c.want)
		}
	}
}

// Pages by offset over a store that does not change lose and repeat nothing, and with KeepPins every page carries the pinned session, in
// its own place on its page and after the page elsewhere, also a page past the end (upstream test_list_windows_lose_and_duplicate_nothing,
// test_list_include_pinned_backfills_beyond_the_window)
func TestSessionsContractPagesLoseAndRepeatNothing(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	sessionsListingSeed(t, st)
	all := listedIDs(t, st, &sessionsv1.Filter{})
	for _, size := range []int32{1, 2, 3} {
		var paged []string
		for offset := int32(0); offset < int32(len(all)); offset += size {
			paged = append(paged, listedIDs(t, st, &sessionsv1.Filter{Limit: size, Offset: offset})...)
		}
		if !slices.Equal(paged, all) {
			t.Errorf("pages of %d hold %v, want %v once each", size, paged, all)
		}
	}
	pinned := "sessions-li-app1"
	storedExec(t, st, `UPDATE sessions SET pinned = 1 WHERE id = ?`, pinned)
	all = listedIDs(t, st, &sessionsv1.Filter{})
	var own []string
	for offset := range int32(len(all)) {
		page := listedIDs(t, st, &sessionsv1.Filter{Limit: 1, Offset: offset, KeepPins: true})
		if len(page) == 0 {
			t.Fatalf("the page at %d holds nothing", offset)
		}
		want := []string{page[0]}
		if page[0] != pinned {
			want = append(want, pinned)
		}
		if !slices.Equal(page, want) {
			t.Fatalf("the page at %d holds %v, want %v", offset, page, want)
		}
		own = append(own, page[0])
	}
	if !slices.Equal(own, all) {
		t.Errorf("the pages hold %v in their own places, want %v once each", own, all)
	}
	if past := listedIDs(t, st, &sessionsv1.Filter{Limit: 1, Offset: int32(len(all)), KeepPins: true}); !slices.Equal(past, []string{pinned}) {
		t.Errorf("a page past the end holds %v, want the pinned session alone", past)
	}
}

// A branch made from a session stays in the default listing while a subagent session stays out until the filter asks for children, and
// each count matches its listing; a session made from one a reset ended stays listed once that session is reopened; and a workspace key
// holds together with a source (upstream test_list_children_hidden_unless_included, test_reset_lineage_child_stays_listed_after_parent_reopen,
// test_search_sessions_workspace_key_admission)
func TestSessionsContractChildrenResetsAndWorkspaces(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	parent := storedSession(t, st, &sessionsv1.Session{Id: "sessions-ch-par", Title: "parent"})
	storedSession(t, st, &sessionsv1.Session{Id: "sessions-ch-sub", Title: "helper", ParentId: parent, Relation: sessions.RelationSubagent,
		Source: sessions.SourceSubagent})
	storedSession(t, st, &sessionsv1.Session{Id: "sessions-ch-branch", Title: "branch", ParentId: parent, Relation: sessions.RelationBranch})
	if got, want := sessionsListed(t, st, &sessionsv1.Filter{}), []string{"sessions-ch-branch", "sessions-ch-par"}; !slices.Equal(got, want) {
		t.Errorf("the default listing holds %v, want %v", got, want)
	}
	if got, want := sessionsListed(t, st, &sessionsv1.Filter{IncludeChildren: true}),
		[]string{"sessions-ch-branch", "sessions-ch-par", "sessions-ch-sub"}; !slices.Equal(got, want) {
		t.Errorf("the listing with children holds %v, want %v", got, want)
	}

	reset := storedSession(t, st, &sessionsv1.Session{Id: "sessions-reset-parent", Title: "before the reset", Source: "telegram",
		Peer: &sessionsv1.Peer{SessionKey: "agent:main:k1"}})
	if err := st.End(ctx, reset, sessions.EndReset); err != nil {
		t.Fatal(err)
	}
	storedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, conversation_id, parent_session_id, session_key, started_at, title,
		title_source) VALUES ('sessions-reset-child', 'default', 'telegram', 'telegram', 'sessions-reset-child', ?, 'agent:main:k1',
		(SELECT started_at + 1 FROM sessions WHERE id = ?), 'after the reset', 'user')`, reset, reset)
	listedChild := func(what string) {
		t.Helper()
		if !slices.Contains(sessionsListed(t, st, &sessionsv1.Filter{Source: "telegram"}), "sessions-reset-child") {
			t.Fatalf("%s: the session made after the reset is not listed", what)
		}
	}
	listedChild("before the reopen")
	if err := st.Reopen(ctx, reset); err != nil {
		t.Fatal(err)
	}
	listedChild("after the reopen")

	for _, record := range []*sessionsv1.Session{{Id: "sessions-ws-a", Title: "ws a", GitRoot: "/repo"},
		{Id: "sessions-ws-b", Title: "ws b", Directory: "/repo/sub"}, {Id: "sessions-ws-c", Title: "ws c", Directory: "/other"},
		{Id: "sessions-ws-tg", Title: "ws tg", Source: "telegram", Directory: "/repo/sub"}} {
		storedSession(t, st, record)
	}
	for _, c := range []struct {
		filter *sessionsv1.Filter
		want   []string
	}{
		{&sessionsv1.Filter{WorkspaceKey: "/repo"}, []string{"sessions-ws-a", "sessions-ws-b", "sessions-ws-tg"}},
		{&sessionsv1.Filter{WorkspaceKey: "/repo", Source: "app"}, []string{"sessions-ws-a", "sessions-ws-b"}},
	} {
		if got := sessionsListed(t, st, c.filter); !slices.Equal(got, c.want) {
			t.Errorf("the listing %v holds %v, want %v", c.filter, got, c.want)
		}
	}
}

// A message stamps the session as active, so a session that started earlier and took a message later lists before one that started later
// and took none, and its recency is the time of that message (upstream test_search_sessions_exposes_last_active_column)
func TestSessionsContractAMessageMovesASessionUp(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	active := storedSession(t, st, &sessionsv1.Session{Id: "sessions-active-later", Title: "active later"})
	started := storedSession(t, st, &sessionsv1.Session{Id: "sessions-started-later", Title: "started later"})
	storedExec(t, st, `UPDATE sessions SET started_at = CASE WHEN id = ? THEN 1000 ELSE 2000 END WHERE id IN (?, ?)`, active, active, started)
	if got := listedIDs(t, st, &sessionsv1.Filter{}); !slices.Equal(got, []string{started, active}) {
		t.Fatalf("before the message the listing holds %v, want %s first", got, started)
	}
	if err := st.Own(ctx, active); err != nil {
		t.Fatal(err)
	}
	before := time.Now().Add(-time.Second)
	if err := st.Append(ctx, active, plainMessage(sessionsv1.Role_ROLE_USER, "hi")); err != nil {
		t.Fatal(err)
	}
	if got := listedIDs(t, st, &sessionsv1.Filter{}); !slices.Equal(got, []string{active, started}) {
		t.Fatalf("after the message the listing holds %v, want %s first", got, active)
	}
	if last, err := st.LastActive(ctx, active); err != nil || last.Before(before) {
		t.Fatalf("the session's recency is %v, %v, want the time of its message", last, err)
	}
}

// A local conversation that a reset started over lists once, at the session the reset made, and counts once, also in the pinned back-fill
// with both sessions pinned, while every session of it is still a session of the store (upstream exclude_superseded_segments;
// tests/gateway/test_local_reset_lineage_one_conversation.py test_reset_lineage_lists_once_and_deleting_the_listed_row_deletes_it,
// tests/gateway/test_reset_lineage_session_count.py; the delete of either segment is TestDeleteFootprintWalksChainsSegmentsAndDelegates).
// The listing rule is the Lead line of seam 20261209T001500Z-G7J2b-to-Lead.md
func TestSessionsContractALocalResetLineageListsOnce(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	first := storedSession(t, st, &sessionsv1.Session{Id: "sessions-local-s0", Title: "before the reset", Source: "gui"})
	if err := st.End(ctx, first, sessions.EndReset); err != nil {
		t.Fatal(err)
	}
	storedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, conversation_id, parent_session_id, model_config, started_at,
		message_count) VALUES ('sessions-local-s1', 'default', 'gui', 'gui', 'sessions-local-s1', ?, ?, (SELECT started_at + 1 FROM sessions
		WHERE id = ?), 1)`, first, `{"`+resetMarker+`":"`+first+`"}`, first)
	storedExec(t, st, `INSERT INTO session_receipts (session_id, profile, principal_id, request_id, route, target_id, entry_json, policy_json,
		lineage_json, created_at) VALUES (?, 'default', 'local:p', 'sessions-local-request', 'sessions-local-route', 'sessions-local-s1', '{}', '{}',
		?, 1)`, first, `["`+first+`","sessions-local-s1"]`)
	storedExec(t, st, `INSERT INTO session_receipt_segments (segment_id, owner_id, position) VALUES (?, ?, 0), ('sessions-local-s1', ?, 1)`,
		first, first, first)
	once := []string{"sessions-local-s1"}
	if got := sessionsListed(t, st, &sessionsv1.Filter{}); !slices.Equal(got, once) {
		t.Errorf("the local reset lineage lists %v, want %v", got, once)
	}
	if bySource, err := st.BySource(ctx, &sessionsv1.Filter{}); err != nil || len(bySource) != 1 || bySource["gui"] != 1 {
		t.Errorf("BySource counts the local reset lineage as %v, %v, want one gui session", bySource, err)
	}
	storedExec(t, st, `UPDATE sessions SET pinned = 1 WHERE id IN (?, 'sessions-local-s1')`, first)
	if got := listedIDs(t, st, &sessionsv1.Filter{Limit: 50, KeepPins: true}); !slices.Equal(got, once) {
		t.Errorf("the pinned back-fill lists %v, want %v", got, once)
	}
	if got := listedIDs(t, st, &sessionsv1.Filter{Limit: 1, Offset: 1}); len(got) != 0 {
		t.Errorf("a second page of the one conversation holds %v", got)
	}
	if enough, err := st.AtLeast(ctx, "default", 2); err != nil || !enough {
		t.Errorf("AtLeast(2) = %v, %v, want both sessions of the store counted", enough, err)
	}
}
