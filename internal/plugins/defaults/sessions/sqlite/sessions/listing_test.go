package sessions

import (
	"maps"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// listedIDs lists the sessions the filter matches and returns their ids in order, failing the test when the read fails
func listedIDs(t *testing.T, st *store, f *sessionsv1.Filter) []string {
	t.Helper()
	list, _, err := st.List(t.Context(), f)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, len(list))
	for i, session := range list {
		ids[i] = session.GetId()
	}
	return ids
}

// titledSession stores a session with the id and the title, started at the second, so the default listing shows it
func titledSession(t *testing.T, st *store, id, title string, started float64) string {
	t.Helper()
	storedSession(t, st, &sessionsv1.Session{Id: id, Title: title})
	storedExec(t, st, `UPDATE sessions SET started_at = ? WHERE id = ?`, started, id)
	return id
}

// The status of a session is read from its last stored message of any visibility in one read: an error finish reason, compared trimmed
// and in lower case, wins, an interrupted finish, a user or tool tail and an assistant tail that calls tools read as interrupted, any other
// tail as complete, and a session without messages, a missing session among them, as empty. A listing that asks for statuses reads the
// same (upstream session_lifecycle_statuses, classify_session_status; test_sessions.py statuses)
func TestStatusesReadTheLastRowOfAnyVisibility(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	user := func(text string) *sessionsv1.Message {
		return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: text}
	}
	reply := func(text, finish string) *sessionsv1.Message {
		return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text, FinishReason: finish}
	}
	cases := map[string][]*sessionsv1.Message{
		"empty":       nil,
		"asked":       {user("hi")},
		"tooled":      {user("hi"), {Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "c1", Name: "read", Arguments: "{}"}}}},
		"tool tail":   {{Role: sessionsv1.Role_ROLE_TOOL, Text: "done", ToolCallId: "c1", ToolName: "read"}},
		"failed":      {user("hi"), reply("partial", " Agent_Error ")},
		"filtered":    {user("hi"), reply("", "content_filter")},
		"stopped":     {user("hi"), reply("half", "Interrupted")},
		"answered":    {user("hi"), reply("hello", "stop")},
		"taken back":  {user("hi"), {Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "gone", Removed: true}},
		"error first": {reply("bad", "error"), user("again"), reply("fine", "")},
	}
	want := map[string]string{"empty": sessions.StatusEmpty, "asked": sessions.StatusInterrupted, "tooled": sessions.StatusInterrupted,
		"tool tail": sessions.StatusInterrupted, "failed": sessions.StatusError, "filtered": sessions.StatusError,
		"stopped": sessions.StatusInterrupted, "answered": sessions.StatusComplete, "taken back": sessions.StatusComplete,
		"error first": sessions.StatusComplete, "missing": sessions.StatusEmpty}
	ids := map[string]string{"missing": "missing"}
	for _, name := range slices.Sorted(maps.Keys(cases)) {
		id := storedSession(t, st, &sessionsv1.Session{Title: name})
		storedMessages(t, st, id, cases[name]...)
		ids[name] = id
	}
	got, err := st.Statuses(ctx, append(slices.Collect(maps.Values(ids)), ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, blank := got[""]; blank || len(got) != len(ids) {
		t.Errorf("Statuses answered %d ids with %v, want the %d non-empty ids", len(got), got, len(ids))
	}
	for name, id := range ids {
		if got[id] != want[name] {
			t.Errorf("the status of %s is %q, want %q", name, got[id], want[name])
		}
	}
	list, _, err := st.List(ctx, &sessionsv1.Filter{Status: true, IncludeEmpty: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, session := range list {
		if session.GetStatus() != want[session.GetTitle()] {
			t.Errorf("the listing gives %s the status %q, want %q", session.GetTitle(), session.GetStatus(), want[session.GetTitle()])
		}
	}
	if empty, err := st.Statuses(ctx, nil); err != nil || len(empty) != 0 {
		t.Errorf("no ids give %v, %v", empty, err)
	}
}

// Count, BySource and AtLeast count by the rules of the listing: the archived, hidden, empty and continued sessions the listing leaves out
// are left out of the counts too, an empty source counts under the surface an empty source names, and AtLeast counts every session of the
// profile, archived and hidden ones included (upstream session_count, session_count_by_source, session_count_ge; test_sessions_contract.py
// counts match listing)
func TestCountsMatchTheListing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	for i, source := range []string{"app", "app", "telegram", "cron"} {
		storedSession(t, st, &sessionsv1.Session{Source: source, Title: "counted " + string(rune('a'+i))})
	}
	archived := storedSession(t, st, &sessionsv1.Session{Source: "app", Title: "archived"})
	storedExec(t, st, `UPDATE sessions SET archived = 1 WHERE id = ?`, archived)
	hidden := storedSession(t, st, &sessionsv1.Session{Source: "app", Title: "hidden", Hidden: true})
	storedSession(t, st, &sessionsv1.Session{Source: "app"})
	blank := storedSession(t, st, &sessionsv1.Session{Title: "blank"})
	storedExec(t, st, `UPDATE sessions SET source = '' WHERE id = ?`, blank)
	for _, f := range []*sessionsv1.Filter{{}, {IncludeArchived: true}, {Source: "app"}, {IncludeHidden: true, IncludeEmpty: true}, {OnlyArchived: true}} {
		n, err := st.Count(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		if listed := listedIDs(t, st, f); n != len(listed) {
			t.Errorf("Count(%v) = %d, the listing holds %d", f, n, len(listed))
		}
		bySource, err := st.BySource(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		total := 0
		for _, k := range bySource {
			total += k
		}
		if total != n {
			t.Errorf("BySource(%v) = %v sums to %d, Count gives %d", f, bySource, total, n)
		}
	}
	bySource, err := st.BySource(ctx, &sessionsv1.Filter{})
	if want := map[string]int{"app": 2, "telegram": 1, "cron": 1, surfaceName(""): 1}; err != nil || !maps.Equal(bySource, want) {
		t.Errorf("BySource = %v, %v, want %v", bySource, err, want)
	}
	if n, err := st.Count(ctx, &sessionsv1.Filter{IncludeHidden: true, Ids: []string{hidden, archived}, IncludeArchived: true}); err != nil || n != 2 {
		t.Errorf("Count of the hidden and the archived session by id = %d, %v, want 2", n, err)
	}
	for _, check := range []struct {
		profile string
		n       int
		want    bool
	}{{"default", 8, true}, {"default", 9, false}, {"", 8, true}, {"other", 1, false}, {"other", 0, true}} {
		if got, err := st.AtLeast(ctx, check.profile, check.n); err != nil || got != check.want {
			t.Errorf("AtLeast(%q, %d) = %v, %v, want %v", check.profile, check.n, got, err, check.want)
		}
	}
}

// With KeepPins a listing adds after its page every pinned session the filter matches that the page left out, archived ones included,
// the newest started first, while hidden ones stay out unless the filter shows them; a session already on the page is never listed twice
// (upstream list_sessions_rich include_pinned; test_sessions_contract.py pinned back-fill carries archived pins)
func TestKeepPinsAddsThePinsThePageMissed(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	recent := titledSession(t, st, "recent", "recent", 400)
	shown := titledSession(t, st, "shown-pin", "shown pin", 300)
	old := titledSession(t, st, "old-pin", "old pin", 100)
	archived := titledSession(t, st, "archived-pin", "archived pin", 200)
	hidden := titledSession(t, st, "hidden-pin", "hidden pin", 250)
	storedExec(t, st, `UPDATE sessions SET pinned = 1 WHERE id IN (?, ?, ?, ?)`, shown, old, archived, hidden)
	storedExec(t, st, `UPDATE sessions SET archived = 1 WHERE id = ?`, archived)
	storedExec(t, st, `UPDATE sessions SET hidden = 1 WHERE id = ?`, hidden)
	if got, want := listedIDs(t, st, &sessionsv1.Filter{Limit: 2, KeepPins: true, ByStart: true}), []string{recent, shown, archived, old}; !slices.Equal(got, want) {
		t.Errorf("a page with its missed pins lists %v, want %v", got, want)
	}
	if got, want := listedIDs(t, st, &sessionsv1.Filter{Limit: 2, KeepPins: true, ByStart: true, IncludeHidden: true}),
		[]string{recent, shown, hidden, archived, old}; !slices.Equal(got, want) {
		t.Errorf("a page that shows hidden sessions lists %v, want %v", got, want)
	}
	if got, want := listedIDs(t, st, &sessionsv1.Filter{Limit: 2, ByStart: true}), []string{recent, shown}; !slices.Equal(got, want) {
		t.Errorf("a page without KeepPins lists %v, want %v", got, want)
	}
}

// A folder filter and a workspace key match the folder and every folder under it with either separator, never a sibling whose name only
// starts the same or a path whose LIKE wildcard would match, the key matches the repository root first, and the archived view admits the
// hidden sessions it holds (upstream _cwd_prefix_clause, _workspace_key_clause, list_sessions include_hidden; test_sessions_contract.py
// cwd prefix and workspace key)
func TestFoldersAndWorkspaceKeys(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	at := func(id, dir, root string) string {
		t.Helper()
		storedSession(t, st, &sessionsv1.Session{Id: id, Title: id, Directory: dir, GitRoot: root})
		return id
	}
	plain := at("plain", "/work/repo", "")
	nested := at("nested", "/work/repo/deep", "")
	windows := at("windows", `C:\work\repo\x`, "")
	sibling := at("sibling", "/work/repo-other", "")
	wild := at("wild", "/workXrepo/a", "")
	rooted := at("rooted", "/elsewhere", "/work/repo")
	outside := at("outside", "/work/repo/sub", "/elsewhere")
	sorted := func(ids []string) []string { return slices.Sorted(slices.Values(ids)) }
	if got, want := sorted(listedIDs(t, st, &sessionsv1.Filter{Directory: "/work/repo/"})), sorted([]string{plain, nested, outside}); !slices.Equal(got, want) {
		t.Errorf("the folder /work/repo holds %v, want %v", got, want)
	}
	if got := listedIDs(t, st, &sessionsv1.Filter{Directory: `C:\work\repo`}); !slices.Equal(got, []string{windows}) {
		t.Errorf("a Windows folder holds %v", got)
	}
	if got := listedIDs(t, st, &sessionsv1.Filter{Directory: "/work_repo"}); len(got) != 0 {
		t.Errorf("an underscore matched another character: %v", got)
	}
	if got, want := sorted(listedIDs(t, st, &sessionsv1.Filter{WorkspaceKey: "/work/repo"})), sorted([]string{plain, nested, rooted}); !slices.Equal(got, want) {
		t.Errorf("the workspace key /work/repo holds %v, want %v", got, want)
	}
	if got, want := sorted(listedIDs(t, st, &sessionsv1.Filter{Directory: "/"})), sorted([]string{plain, nested, sibling, wild, rooted, outside}); !slices.Equal(got, want) {
		t.Errorf("the root holds %v, want every unix folder %v", got, want)
	}
	storedExec(t, st, `UPDATE sessions SET archived = 1, hidden = 1 WHERE id = ?`, plain)
	if got := listedIDs(t, st, &sessionsv1.Filter{OnlyArchived: true}); !slices.Equal(got, []string{plain}) {
		t.Errorf("the archived view holds %v, want the hidden archived session", got)
	}
	if got := listedIDs(t, st, &sessionsv1.Filter{IncludeArchived: true, Directory: "/work/repo"}); slices.Contains(got, plain) {
		t.Errorf("a listing that is not the archived view showed the hidden session: %v", got)
	}
}

// A search matches the id or the title of any session of the conversation and lists the conversation at its tip, a title with its
// punctuation taken out matches words without it, and the first prompt of the listed session matches too (upstream _chain_search_where;
// test_listing_search_order.py)
func TestSearchMatchesTheWholeConversation(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	root := titledSession(t, st, "root-0001", "AN-94 Rifle", 100)
	storedExec(t, st, `UPDATE sessions SET ended_at = 150, end_reason = 'compression' WHERE id = ?`, root)
	storedExec(t, st, `INSERT INTO sessions (id, profile, source, relation, conversation_id, parent_session_id, started_at, message_count)
		VALUES ('tip-0002', 'default', 'app', 'continuation', ?, ?, 200, 1)`, root, root)
	asked := storedSession(t, st, &sessionsv1.Session{Id: "other", Title: "unrelated"})
	storedMessages(t, st, asked, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "Please look at the AN94 numbers"})
	for words, want := range map[string][]string{"an94": {"other", "tip-0002"}, "rifle": {"tip-0002"}, "ROOT-00": {"tip-0002"},
		"tip-00": {"tip-0002"}, "numbers": {"other"}, "nothing": nil} {
		if got := slices.Sorted(slices.Values(listedIDs(t, st, &sessionsv1.Filter{Search: words}))); !slices.Equal(got, want) {
			t.Errorf("the search %q lists %v, want %v", words, got, want)
		}
	}
}

// A compressed conversation is listed at its tip, and an untitled tip shows the title of the nearest earlier session of its chain that has
// one, the root's or a middle session's, while its title source stays its own; a search by that title finds the tip alone, and a title of
// the tip's own wins with its source (upstream session_list.project_compression_tips; test_session_titles.py
// test_projected_tip_inherits_root_title_when_untitled)
func TestAnUntitledTipShowsTheNearestTitleOfItsChain(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	root, mid, tip := sessionFrom(t, st, "cli"), sessionFrom(t, st, "cli"), sessionFrom(t, st, "cli")
	fencedExec(t, st, "UPDATE sessions SET ended_at = 1, end_reason = ?, message_count = 1 WHERE id IN (?, ?)", sessions.EndCompression, root, mid)
	fencedExec(t, st, "UPDATE sessions SET relation = ?, parent_session_id = ?, conversation_id = ? WHERE id = ?", sessions.RelationContinuation,
		root, root, mid)
	fencedExec(t, st, "UPDATE sessions SET relation = ?, parent_session_id = ?, conversation_id = ? WHERE id = ?", sessions.RelationContinuation,
		mid, root, tip)
	titled := func(id, title string) {
		t.Helper()
		if _, err := st.SetTitle(ctx, id, title, sessions.TitleUser); err != nil {
			t.Fatal(err)
		}
	}
	// listedTip lists the profile and returns the one row it holds, failing the test unless that row is the tip
	listedTip := func(search string) *sessionsv1.Session {
		t.Helper()
		list, _, err := st.List(ctx, &sessionsv1.Filter{Profile: "default", IncludeEmpty: true, Search: search})
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 1 || list[0].GetId() != tip {
			ids := make([]string, len(list))
			for i, session := range list {
				ids[i] = session.GetId()
			}
			t.Fatalf("the listing searched for %q holds %v, want the tip %s alone", search, ids, tip)
		}
		return list[0]
	}
	titled(root, "Needle root")
	for _, search := range []string{"", "needle root"} {
		if got := listedTip(search); got.GetTitle() != "Needle root" || got.GetTitleSource() != "" {
			t.Errorf("the tip listed for %q reads %q from %q, want the root's title with no source of its own", search, got.GetTitle(),
				got.GetTitleSource())
		}
	}
	titled(mid, "Middle")
	if got := listedTip(""); got.GetTitle() != "Middle" || got.GetTitleSource() != "" {
		t.Errorf("the tip reads %q from %q, want the nearest titled session's title Middle", got.GetTitle(), got.GetTitleSource())
	}
	titled(tip, "renamed tip")
	if got := listedTip(""); got.GetTitle() != "renamed tip" || got.GetTitleSource() != sessions.TitleUser {
		t.Errorf("the tip reads %q from %q, want its own title from %q", got.GetTitle(), got.GetTitleSource(), sessions.TitleUser)
	}
}

// ByID lists the conversations whose session ids match: an equal id first, then an id that starts with the text, then one that contains
// it, each group by recency, every session of a conversation counting, and a blank text or a negative limit lists nothing (upstream
// search_sessions_by_id)
func TestByIDRanksEqualThenPrefixThenSubstring(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	inside := titledSession(t, st, "xxabcxx", "inside", 500)
	prefixed := titledSession(t, st, "abcde", "prefixed", 300)
	newer := titledSession(t, st, "abc-newer", "newer", 400)
	exact := titledSession(t, st, "abc", "exact", 100)
	titledSession(t, st, "zzz", "unmatched", 600)
	root := titledSession(t, st, "chained", "chained", 50)
	storedExec(t, st, `UPDATE sessions SET ended_at = 60, end_reason = 'compression' WHERE id = ?`, root)
	storedExec(t, st, `INSERT INTO sessions (id, profile, source, relation, conversation_id, parent_session_id, started_at, message_count)
		VALUES ('tip', 'default', 'app', 'continuation', ?, ?, 70, 1)`, root, root)
	ids := func(text string, f *sessionsv1.Filter) []string {
		t.Helper()
		list, err := st.ByID(ctx, text, f)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]string, len(list))
		for i, session := range list {
			out[i] = session.GetId()
		}
		return out
	}
	if got, want := ids(" ABC ", nil), []string{exact, newer, prefixed, inside}; !slices.Equal(got, want) {
		t.Errorf("ByID(abc) = %v, want %v", got, want)
	}
	if got, want := ids("abc", &sessionsv1.Filter{Limit: 2}), []string{exact, newer}; !slices.Equal(got, want) {
		t.Errorf("ByID(abc) with a limit = %v, want %v", got, want)
	}
	if got := ids("chained", nil); !slices.Equal(got, []string{"tip"}) {
		t.Errorf("an id earlier in a conversation lists %v, want its tip", got)
	}
	if got := ids("   ", nil); len(got) != 0 {
		t.Errorf("a blank text lists %v", got)
	}
	if got := ids("abc", &sessionsv1.Filter{Limit: -1}); len(got) != 0 {
		t.Errorf("a negative limit lists %v", got)
	}
}

// A key that differs in letter case alone from the goal key or from another indexed key has no index of its own, because SQLite reads
// index names without regard to case. Holding reads such a key without an index and lists the session that holds it, and each key with an
// index still lists along it the session that holds that key alone
func TestHoldingReadsAKeyOfAFoldedIndexWithoutIt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	st.registry.Register(keyNames{"inbox", "Inbox"})
	held := map[string]string{goalKey: configSession(t, st, "", `{"`+goalKey+`":1}`), "_GOAL": configSession(t, st, "", `{"_GOAL":1}`),
		"inbox": configSession(t, st, "", `{"inbox":1}`), "Inbox": configSession(t, st, "", `{"Inbox":1}`)}
	for _, key := range slices.Sorted(maps.Keys(held)) {
		listed, err := st.Holding(ctx, &sessionsv1.Filter{Profile: "default", IncludeEmpty: true}, key)
		if err != nil {
			t.Fatalf("Holding can't read %s: %v", key, err)
		}
		if len(listed) != 1 || listed[0].GetId() != held[key] {
			t.Errorf("Holding lists %v for %s, want %s alone", listed, key, held[key])
		}
	}
}

// A listing with a fewest number of messages counts them over the whole conversation: a compressed conversation is listed at its tip when
// an earlier session of it holds them, though the tip holds only what the summary carried, and Count agrees, while a session alone counts
// its own (upstream _LINEAGE_MESSAGE_FLOOR_SQL)
func TestMinMessagesCountOverTheWholeConversation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	root := titledSession(t, st, "floor-root", "Long talk", 100)
	storedExec(t, st, `UPDATE sessions SET ended_at = 150, end_reason = 'compression', message_count = 5 WHERE id = ?`, root)
	storedExec(t, st, `INSERT INTO sessions (id, profile, source, relation, conversation_id, parent_session_id, started_at, message_count)
		VALUES ('floor-tip', 'default', 'app', 'continuation', ?1, ?1, 200, 1)`, root)
	short := titledSession(t, st, "floor-short", "Short talk", 300)
	storedExec(t, st, `UPDATE sessions SET message_count = 2 WHERE id = ?`, short)
	two, five, six := int64(2), int64(5), int64(6)
	for _, check := range []struct {
		filter *sessionsv1.Filter
		want   []string
	}{
		{&sessionsv1.Filter{MinMessages: &two}, []string{"floor-short", "floor-tip"}},
		{&sessionsv1.Filter{MinMessages: &five}, []string{"floor-tip"}},
		{&sessionsv1.Filter{MinMessages: &six}, nil},
	} {
		if got := slices.Sorted(slices.Values(listedIDs(t, st, check.filter))); !slices.Equal(got, check.want) {
			t.Errorf("at least %d messages lists %v, want %v", check.filter.GetMinMessages(), got, check.want)
		}
		if n, err := st.Count(ctx, check.filter); err != nil || n != len(check.want) {
			t.Errorf("Count with at least %d messages = %d, %v, want %d", check.filter.GetMinMessages(), n, err, len(check.want))
		}
	}
}

// A subagent's conversation stays out of the lists and their counts, by its source or by the relation of its first session, a compression
// continuation of it too, until a filter asks for children, and a continuation of the parent lists the parent's conversation at its tip
// either way (upstream _session_filter_where include_subagents; test_show_subagents_listing.py)
func TestSubagentConversationsListOnlyWhenAsked(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	parent := titledSession(t, st, "sub-parent", "Parent", 100)
	storedExec(t, st, `UPDATE sessions SET ended_at = 150, end_reason = 'compression', message_count = 2 WHERE id = ?`, parent)
	storedExec(t, st, `INSERT INTO sessions (id, profile, source, relation, conversation_id, parent_session_id, started_at, message_count) VALUES
		('sub-parent-cont', 'default', 'desktop', 'continuation', ?1, ?1, 200, 1),
		('sub-run', 'default', 'desktop', 'subagent', 'sub-run', ?1, 120, 1),
		('sub-run-cont', 'default', 'desktop', 'continuation', 'sub-run', 'sub-run', 130, 1),
		('sub-made', 'default', 'subagent', 'subagent', 'sub-made', ?1, 140, 1)`, parent)
	storedExec(t, st, `UPDATE sessions SET ended_at = 125, end_reason = 'compression' WHERE id = 'sub-run'`)
	for _, check := range []struct {
		filter *sessionsv1.Filter
		want   []string
	}{
		{&sessionsv1.Filter{}, []string{"sub-parent-cont"}},
		{&sessionsv1.Filter{IncludeChildren: true}, []string{"sub-made", "sub-parent-cont", "sub-run-cont"}},
	} {
		if got := slices.Sorted(slices.Values(listedIDs(t, st, check.filter))); !slices.Equal(got, check.want) {
			t.Errorf("with children %v the listing holds %v, want %v", check.filter.GetIncludeChildren(), got, check.want)
		}
		if n, err := st.Count(ctx, check.filter); err != nil || n != len(check.want) {
			t.Errorf("with children %v Count = %d, %v, want %d", check.filter.GetIncludeChildren(), n, err, len(check.want))
		}
	}
}

// The compact form of the search words keeps every letter and every number, as upstream keeps every word character, so a superscript
// digit still finds the title that writes it beside a dash and never a title without it (upstream _chain_search_where)
func TestSearchCompactWordsKeepEveryNumber(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	titledSession(t, st, "power-0001", "x²-y", 100)
	titledSession(t, st, "plain-0002", "xy", 200)
	if got := listedIDs(t, st, &sessionsv1.Filter{Search: "x² y"}); !slices.Equal(got, []string{"power-0001"}) {
		t.Errorf("the search lists %v, want the title with the superscript alone", got)
	}
}

// A session with no message and no title is an empty session a launch left behind, which the lists leave out, unless the ledger holds an
// input admitted to it, whose message row a restart may have kept from landing (upstream sql_common.py:204-217, search_sessions)
func TestAnAdmittedInputKeepsAnEmptySessionListed(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	left := storedSession(t, st, &sessionsv1.Session{Id: "launch-left"})
	admitted := storedSession(t, st, &sessionsv1.Session{Id: "launch-admitted"})
	ledgerInsert(t, st, "launch-input", admitted, `["`+admitted+`"]`, "queued", "", nil, nil)
	if got := listedIDs(t, st, &sessionsv1.Filter{}); !slices.Equal(got, []string{admitted}) {
		t.Errorf("the listing holds %v, want the session with an admitted input alone", got)
	}
	if got := slices.Sorted(slices.Values(listedIDs(t, st, &sessionsv1.Filter{IncludeEmpty: true}))); !slices.Equal(got, []string{admitted, left}) {
		t.Errorf("a listing of empty sessions holds %v, want both", got)
	}
}

// List and Bare drain the usage queue before they read, as their records carry the usage totals, while Count leaves it as it is (upstream
// list_sessions_rich flush_for_read)
func TestListingsDrainTheUsageQueue(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := usageStore(t)
	id := usageSession(t, st, "model-a")
	parkUsage(t, st)
	f := &sessionsv1.Filter{Ids: []string{id}, IncludeEmpty: true}
	for i, c := range []struct {
		name string
		read func() ([]*sessionsv1.Session, error)
	}{
		{"List", func() ([]*sessionsv1.Session, error) { list, _, err := st.List(ctx, f); return list, err }},
		{"Bare", func() ([]*sessionsv1.Session, error) { list, _, err := st.Bare(ctx, f); return list, err }},
	} {
		queue(t, st, id, usageCall(routeA, 7, 0, 1, 0))
		list, err := c.read()
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if left := waitingUsage(st); left != 0 || len(list) != 1 || list[0].GetUsage().GetInput() != int64(7*(i+1)) {
			t.Errorf("%s left %d deltas queued and read %v", c.name, left, list)
		}
	}
	queue(t, st, id, usageCall(routeA, 7, 0, 1, 0))
	if _, err := st.Count(ctx, f); err != nil {
		t.Fatal(err)
	}
	if left := waitingUsage(st); left != 1 {
		t.Errorf("Count left %d deltas queued, want the one it does not wait for", left)
	}
	flushed(t, st)
}
