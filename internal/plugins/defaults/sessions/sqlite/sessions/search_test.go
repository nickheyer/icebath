package sessions

import (
	"database/sql"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// searchStart is the time the search tests place their sessions and rows around, in seconds since 1970
const searchStart = 1_790_000_000.0

// searchRow is a message row a search test stores as it is. State is empty for a live row, rewound for a row taken back and folded for a
// row a compaction folded away
type searchRow struct {
	role, content, tool, calls, kind, uid, state string
	at                                           float64
	modelOnly                                    bool
	slot                                         int64
	payload                                      []byte
}

// searchFixture stores sessions and rows straight into the tables of a store, the way the store leaves them, for the search tests
type searchFixture struct {
	t     *testing.T
	st    *store
	count int
}

func newSearchFixture(t *testing.T) *searchFixture {
	t.Helper()
	st, _ := openTestStore(t, t.TempDir())
	return &searchFixture{t: t, st: st}
}

// session stores a session of the default profile from the source, started at the time
func (f *searchFixture) session(id, source string, started float64) {
	f.t.Helper()
	f.sessionIn(id, "default", source, started)
}

func (f *searchFixture) sessionIn(id, profile, source string, started float64) {
	f.t.Helper()
	storeExec(f.t, f.st)(`INSERT INTO sessions (id, profile, source, started_at, model) VALUES (?, ?, ?, ?, 'm')`, id, profile, source, started)
}

// add stores the row in the session and returns its id
func (f *searchFixture) add(session string, r searchRow) int64 {
	f.t.Helper()
	f.count++
	if r.uid == "" {
		r.uid = "row-" + strconv.Itoa(f.count)
	}
	active, compacted := 1, 0
	switch r.state {
	case "rewound":
		active = 0
	case "folded":
		active, compacted = 0, 1
	}
	var id int64
	if err := f.st.write(f.t.Context(), func(tx *sql.Tx) error {
		result, err := tx.ExecContext(f.t.Context(), `INSERT INTO messages (session_id, role, content, tool_name, tool_calls, timestamp, active,
			compacted, display_kind, model_only, message_uid, display_slot, payload) VALUES (?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, NULLIF(?, ''),
			?, ?, NULLIF(?, 0), ?)`, session, r.role, r.content, r.tool, r.calls, r.at, active, compacted, r.kind, r.modelOnly, r.uid, r.slot, r.payload)
		if err != nil {
			return err
		}
		id, err = result.LastInsertId()
		return err
	}); err != nil {
		f.t.Fatalf("storing %q: %v", r.content, err)
	}
	return id
}

// rows stores the rows of (role, content, tool name) in the session, one second apart from searchStart plus start, and returns their ids
func (f *searchFixture) rows(session string, start float64, rows [][3]string) []int64 {
	f.t.Helper()
	ids := make([]int64, len(rows))
	for i, row := range rows {
		ids[i] = f.add(session, searchRow{role: row[0], content: row[1], tool: row[2], at: searchStart + start + float64(i)})
	}
	return ids
}

func (f *searchFixture) hits(r *sessionsv1.SearchRequest) []*sessionsv1.Hit {
	f.t.Helper()
	hits, err := f.st.Search(f.t.Context(), r)
	if err != nil {
		f.t.Fatalf("searching %q: %v", r.GetQuery(), err)
	}
	return hits
}

// ids returns the ids of the hits of the search, in their order
func (f *searchFixture) ids(r *sessionsv1.SearchRequest) []int64 {
	f.t.Helper()
	var out []int64
	for _, hit := range f.hits(r) {
		out = append(out, hit.GetId())
	}
	return out
}

// set returns the ids sorted, for an answer whose order is the index's rank
func sortedIDs(ids []int64) []int64 {
	out := slices.Clone(ids)
	slices.Sort(out)
	return out
}

// picked returns the ids at the positions
func picked(ids []int64, at ...int) []int64 {
	out := make([]int64, len(at))
	for i, n := range at {
		out[i] = ids[n]
	}
	return out
}

func searchFor(text string) *sessionsv1.SearchRequest {
	return &sessionsv1.SearchRequest{Query: text, Unlimited: true}
}

// lexicon is upstream's corpus of the search contract, its marked word renamed
var lexicon = [][3]string{
	{"user", "the quick brown fox"},
	{"assistant", "deploy chat-send now via my-app.config.ts"},
	{"user", "unrelated haystack needle"},
	{"tool", "toolbody quick result", "web_search"},
	{"user", "brown the fox quick"},
	{"user", "concatenate the corpus"},
	{"assistant", "WARN fix the quick parser"},
	{"user", "quick_brown underscore"},
	{"user", "Café crème brûlée"},
	{"tool", "independent result body", "hammer"},
	{"tool", "deployment logs attached", "hammer"},
	{"user", "修改youer服务端"},
	{"user", "Sarah prefers the standup meeting scheduled on Thursday"},
	{"user", "P2.2 release plan"},
	{"user", "QUICK uppercase Fox"},
}

// A word matches whole words of a row's text, tool name and tool call JSON in any role, without regard to case or Latin accents, and an
// underscore splits words
func TestSearchMatchesWholeWordsOfTextToolNamesAndCalls(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("lex", "cli", searchStart)
	lex := f.rows("lex", 1, lexicon)
	calls := f.add("lex", searchRow{role: "assistant", content: "hello", at: searchStart + 50,
		calls: `[{"id":"c1","type":"function","function":{"name":"callneedle","arguments":"{}"}}]`})
	if got := sortedIDs(f.ids(searchFor("quick"))); !slices.Equal(got, picked(lex, 0, 3, 4, 6, 7, 14)) {
		t.Errorf("quick finds %v", got)
	}
	if got := f.ids(searchFor("web_search")); !slices.Equal(got, picked(lex, 3)) {
		t.Errorf("web_search finds %v", got)
	}
	if got := f.ids(searchFor("callneedle")); !slices.Equal(got, []int64{calls}) {
		t.Errorf("callneedle finds %v", got)
	}
	for _, text := range []string{"cafe", "crème", "creme"} {
		if got := f.ids(searchFor(text)); !slices.Equal(got, picked(lex, 8)) {
			t.Errorf("%s finds %v", text, got)
		}
	}
}

// Phrases, prefixes and the operators bind as the syntax says, punctuated words are phrases, and the characters the index refuses are
// spaces
func TestSearchQuerySyntax(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("lex", "cli", searchStart)
	lex := f.rows("lex", 1, lexicon)
	six := []int{0, 3, 4, 6, 7, 14}
	for text, want := range map[string][]int{`"quick brown fox"`: {0}, `"quick brown"`: {0, 7}, "dep*": {1, 10}, "qui*": six, "hay*": {2},
		"quick AND fox": {0, 4, 14}, "needle OR deploy": {1, 2}, "quick NOT fox": {3, 6, 7}, "quick NOT brown fox": {3, 6, 7, 14},
		"quick NOT parser AND fox": {0, 4, 14}, "quick fox OR needle": {0, 2, 4, 14}, "fox OR needle NOT haystack": {0, 4, 14}, "chat-send": {1},
		"my-app.config.ts": {1}, "P2.2": {13}, "quick_brown": {0, 7}, "WARN: fix": {6}, "fox+brown": {0, 4}, `"quick bro"*`: {0, 7},
		"quick*fox*": {0, 4, 14}, "NOT quick": six, "quick OR": six, "quick%": six} {
		if got := sortedIDs(f.ids(searchFor(text))); !slices.Equal(got, sortedIDs(picked(lex, want...))) {
			t.Errorf("%s finds %v, want the rows %v", text, got, want)
		}
	}
}

// Blank text, text the sanitizer leaves empty and text the index syntax still refuses match nothing, with no retry
func TestSearchOfNothingSearchableMatchesNothing(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("lex", "cli", searchStart)
	f.rows("lex", 1, append(slices.Clone(lexicon), [3]string{"user", "or not and"}))
	nul := string(rune(0))
	for _, text := range []string{"", "   ", ":::", "OR", "AND NOT", `""`, "(^~)", "((((", "a OR NOT b", "-quick", "quick.", "fox -brown",
		nul + "quick", nul + "0" + nul, "quick AND AND fox", "and"} {
		if got := f.ids(searchFor(text)); len(got) > 0 {
			t.Errorf("%q finds %v", text, got)
		}
	}
}

// A word that matches no whole word is tried again as a part of a word of rows that are not tool rows and not in cron or subagent
// sessions, when every word has three characters or more, and then an implicit AND query is tried with its words joined by OR. An explicit
// OR or NOT is never loosened
func TestSearchMissRetriesPartsOfWordsThenAnyWord(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("lex", "cli", searchStart)
	lex := f.rows("lex", 1, lexicon)
	f.session("cron", "cron", searchStart)
	cron := f.rows("cron", 40, [][3]string{{"user", "concatenated cron digest"}})
	tool := f.add("lex", searchRow{role: "tool", content: "toolconcatenation", at: searchStart + 60})
	if got := f.ids(searchFor("cat")); !slices.Equal(got, picked(lex, 5)) || slices.Contains(got, cron[0]) || slices.Contains(got, tool) {
		t.Errorf("cat finds %v", got)
	}
	if got := f.ids(searchFor("youer")); !slices.Equal(got, picked(lex, 11)) {
		t.Errorf("youer finds %v", got)
	}
	if got := f.ids(searchFor("ca")); len(got) > 0 {
		t.Errorf("ca finds %v", got)
	}
	f.session("decoy", "cli", searchStart)
	decoy := f.add("decoy", searchRow{role: "user", content: "brown the fox quick zebra", at: searchStart + 70})
	if got := f.ids(searchFor(`"quick zebra"`)); !slices.Contains(got, decoy) {
		t.Errorf("the phrase finds %v", got)
	}
	for text, want := range map[string][]int64{"sarah standup weekly": picked(lex, 12), "sarah AND weekly": picked(lex, 12),
		"zebrafish OR weekly": nil, "sarah zebrafish NOT weekly": nil} {
		if got := f.ids(searchFor(text)); !slices.Equal(got, want) {
			t.Errorf("%s finds %v, want %v", text, got, want)
		}
	}
}

// A tool role filter scans the stored text: the words of an OR group must all appear without regard to ASCII case, NOT leaves out the next
// word, and the whole tool result is read, newest first and by id at equal times. The snippet is the text around the first word, unmarked
func TestToolRoleSearchScansTheStoredText(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("tools", "cli", searchStart)
	long := "tool body " + strings.Repeat("y", 9000) + " deepneedle"
	rows := f.rows("tools", 1, [][3]string{{"user", "the quick brown fox"}, {"tool", "toolbody quick result", "web_search"},
		{"tool", "independent result body", "hammer"}, {"tool", "deployment logs attached", "hammer"}, {"user", "QUICK uppercase"},
		{"tool", long, "shell"}, {"user", "hello plain"}})
	tool, both := []string{"tool"}, []string{"tool", "user"}
	for _, c := range []struct {
		text  string
		roles []string
		sort  string
		want  []int
	}{{"dep", tool, "", []int{3, 2}}, {"dep*", tool, "", []int{3, 2}}, {"hammer", tool, "", []int{3, 2}}, {"Quick", both, "", []int{4, 1, 0}},
		{"Quick", both, "oldest", []int{0, 1, 4}}, {"quick NOT toolbody", both, "", []int{4, 0}}, {"fox OR body", both, "", []int{5, 2, 1, 0}}} {
		if got := f.ids(&sessionsv1.SearchRequest{Query: c.text, Roles: c.roles, Sort: c.sort}); !slices.Equal(got, picked(rows, c.want...)) {
			t.Errorf("%s in %v finds %v, want the rows %v", c.text, c.roles, got, c.want)
		}
	}
	if got := f.ids(searchFor("deepneedle")); len(got) > 0 {
		t.Errorf("the word index finds %v past the start of a long tool result", got)
	}
	hits := f.hits(&sessionsv1.SearchRequest{Query: "deepneedle", Roles: tool})
	start := strings.Index(long, "deepneedle") - 40
	if len(hits) != 1 || hits[0].GetId() != rows[5] || hits[0].GetSnippet() != long[start:min(start+120, len(long))] {
		t.Errorf("the tool scan finds %v", hits)
	}
	if hits := f.hits(&sessionsv1.SearchRequest{Query: "dep", Roles: tool}); len(hits) == 0 || hits[0].GetSnippet() != "deployment logs attached" {
		t.Errorf("the snippet of dep reads %v", hits)
	}
	var tied []int64
	for i := range 3 {
		tied = append(tied, f.add("tools", searchRow{role: "tool", content: "tiedtool " + string(rune('a'+i)), at: searchStart + 99}))
	}
	if got := f.ids(&sessionsv1.SearchRequest{Query: "tiedtool", Roles: tool}); !slices.Equal(got, []int64{tied[2], tied[1], tied[0]}) {
		t.Errorf("tied rows come newest first as %v", got)
	}
	if got := f.ids(&sessionsv1.SearchRequest{Query: "tiedtool", Roles: tool, Sort: "oldest"}); !slices.Equal(got, tied) {
		t.Errorf("tied rows come oldest first as %v", got)
	}
}

// cjkRows is upstream's CJK corpus of the search contract
var cjkRows = [][3]string{{"user", "广西漓江的风景"}, {"user", "hello english only"}, {"user", "桂林山水甲天下"}, {"user", "漓字和江字和水字分开出现"},
	{"user", "今天漓江水很清"}, {"tool", "工具输出也包含漓江水字样", "terminal"}, {"user", "桂林ABC"}, {"user", "桂林abc"}, {"user", "前𠀀𠀁后"},
	{"user", "上海的夏天"}}

// Short CJK text matches any one word as plain text, newest first whatever the sort, operators ignored and tool rows included. A store
// that pairs CJK letters finds the same rows for runs of two letters or more, in its own order
func TestShortCJKMatchesAnyWordNewestFirst(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("cjk", "cli", searchStart)
	rows := f.rows("cjk", 1, cjkRows)
	cases := map[string][]int{"西": {0}, "桂林": {7, 6, 2}, "广西 桂林": {7, 6, 2, 0}, "广西 OR 桂林": {7, 6, 2, 0}, "桂林*": {7, 6, 2},
		"漓江水 NOT 今天": {5, 4}, "桂林abc": {7, 6}, "𠀀": {8}, "夏天 OR 风景": {9, 0}}
	for text, want := range cases {
		if got := sortedIDs(f.ids(searchFor(text))); !slices.Equal(got, sortedIDs(picked(rows, want...))) {
			t.Errorf("with the bigram index %s finds %v, want the rows %v", text, got, want)
		}
	}
	f.st.bigram.Store(false)
	for text, want := range cases {
		for _, sort := range []string{"", "oldest"} {
			if got := f.ids(&sessionsv1.SearchRequest{Query: text, Sort: sort}); !slices.Equal(got, picked(rows, want...)) {
				t.Errorf("%s sorted %q finds %v, want the rows %v", text, sort, got, want)
			}
		}
	}
	if hits := f.hits(searchFor("西")); len(hits) != 1 || hits[0].GetSnippet() != "广西漓江的风景" {
		t.Errorf("the snippet of 西 reads %v", hits)
	}
}

// CJK words of three characters or more match parts of the rows the trigram index holds, with marked snippets. The index leaves out tool
// rows and cron and subagent sessions, which a filter for them and shorter text still reach
func TestLongCJKMatchesPartsOfIndexedRows(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("cjk", "cli", searchStart)
	rows := f.rows("cjk", 1, cjkRows)
	if hits := f.hits(searchFor("漓江水")); len(hits) != 1 || hits[0].GetId() != rows[4] || hits[0].GetSnippet() != "今天>>>漓江水<<<很清" {
		t.Errorf("漓江水 finds %v", hits)
	}
	if got := f.ids(&sessionsv1.SearchRequest{Query: `"漓江水"`, Sort: "oldest"}); !slices.Equal(got, picked(rows, 4)) {
		t.Errorf("the quoted word finds %v", got)
	}
	for _, text := range []string{"漓江水", "漓"} {
		if got := f.ids(&sessionsv1.SearchRequest{Query: text, Roles: []string{"tool"}}); !slices.Equal(got, picked(rows, 5)) {
			t.Errorf("%s in tool rows finds %v", text, got)
		}
	}
	sourced := map[string]int64{}
	for _, source := range []string{"cron", "subagent", "telegram"} {
		f.session("s-"+source, source, searchStart)
		sourced[source] = f.rows("s-"+source, 20, [][3]string{{"user", "sourced 桂林山水 row"}})[0]
	}
	if got := sortedIDs(f.ids(searchFor("桂林山水"))); !slices.Equal(got, sortedIDs([]int64{rows[2], sourced["telegram"]})) {
		t.Errorf("桂林山水 finds %v", got)
	}
	if got := f.ids(&sessionsv1.SearchRequest{Query: "桂林山水", ExcludeSources: []string{"telegram"}}); !slices.Equal(got, picked(rows, 2)) {
		t.Errorf("桂林山水 without telegram finds %v", got)
	}
	for _, r := range []*sessionsv1.SearchRequest{{Query: "桂林山水", Sources: []string{"cron"}},
		{Query: "桂林山水", SourceScope: &sessionsv1.SourceScope{Names: []string{"cron"}}}} {
		if got := f.ids(r); !slices.Equal(got, []int64{sourced["cron"]}) {
			t.Errorf("桂林山水 of cron finds %v", got)
		}
	}
	want := sortedIDs([]int64{rows[2], rows[6], rows[7], sourced["cron"], sourced["subagent"], sourced["telegram"]})
	if got := sortedIDs(f.ids(searchFor("桂林"))); !slices.Equal(got, want) {
		t.Errorf("桂林 finds %v, want %v", got, want)
	}
}

// Live and folded rows match, a row taken back only with include_inactive, and a row hidden from the person or one only the model reads
// never
func TestSearchVisibility(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("vis", "cli", searchStart)
	live := f.add("vis", searchRow{role: "user", content: "visterm alpha live", at: searchStart + 1})
	rewound := f.add("vis", searchRow{role: "assistant", content: "visterm trailing rewound", at: searchStart + 2, state: "rewound"})
	f.add("vis", searchRow{role: "user", content: "visterm hidden scaffold", at: searchStart + 3, kind: "hidden"})
	notice := f.add("vis", searchRow{role: "user", content: "visterm notice shown", at: searchStart + 4, kind: "async_delegation_complete"})
	folded := f.add("vis", searchRow{role: "user", content: "visterm echo original", at: searchStart + 5, state: "folded"})
	f.add("vis", searchRow{role: "tool", content: "visterm model copy", at: searchStart + 6, modelOnly: true})
	if got := sortedIDs(f.ids(searchFor("visterm"))); !slices.Equal(got, sortedIDs([]int64{live, notice, folded})) {
		t.Errorf("visterm finds %v", got)
	}
	every := &sessionsv1.SearchRequest{Query: "visterm", IncludeInactive: true, Unlimited: true}
	if got := sortedIDs(f.ids(every)); !slices.Equal(got, sortedIDs([]int64{live, rewound, notice, folded})) {
		t.Errorf("visterm with taken back rows finds %v", got)
	}
	if got := f.ids(searchFor("trailing")); len(got) > 0 {
		t.Errorf("trailing finds %v", got)
	}
	if got := f.ids(&sessionsv1.SearchRequest{Query: "trailing", IncludeInactive: true}); !slices.Equal(got, []int64{rewound}) {
		t.Errorf("trailing with taken back rows finds %v", got)
	}
	for _, roles := range [][]string{nil, {"tool", "user"}} {
		for _, text := range []string{"hidden", "copy"} {
			if got := f.ids(&sessionsv1.SearchRequest{Query: text, IncludeInactive: true, Roles: roles}); len(got) > 0 {
				t.Errorf("%s in %v finds %v", text, roles, got)
			}
		}
	}
}

// A session scope keeps the rows of its sessions and a scope with none keeps nothing. Compacted_in keeps the rows of that session that
// left its live transcript: folded rows and an original taken back while a copy with its uid holds other text, which the hit marks, also
// once that copy is folded itself
func TestSearchScopesAndRowsThatLeftASession(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("own", "cli", searchStart)
	f.session("near", "telegram", searchStart)
	folded := f.add("own", searchRow{role: "user", content: "scopeterm archived", at: searchStart + 1, state: "folded"})
	f.add("own", searchRow{role: "assistant", content: "scopeterm undone", at: searchStart + 2, state: "rewound"})
	original := f.add("own", searchRow{role: "tool", content: "scopeterm full body", tool: "terminal", at: searchStart + 3, state: "rewound",
		uid: "u-tail"})
	f.add("own", searchRow{role: "tool", content: "scopeterm demoted text", tool: "terminal", at: searchStart + 4, uid: "u-tail"})
	f.add("own", searchRow{role: "user", content: "scopeterm verbatim", at: searchStart + 5, state: "rewound", uid: "u-same"})
	live := f.add("own", searchRow{role: "user", content: "scopeterm verbatim", at: searchStart + 6, uid: "u-same"})
	near := f.add("near", searchRow{role: "user", content: "scopeterm elsewhere", at: searchStart + 7})
	if got := f.ids(&sessionsv1.SearchRequest{Query: "scopeterm", Sessions: &sessionsv1.SessionScope{Ids: []string{"near"}}}); !slices.Equal(got,
		[]int64{near}) {
		t.Errorf("the scope of near finds %v", got)
	}
	if got := f.ids(&sessionsv1.SearchRequest{Query: "scopeterm", Sessions: &sessionsv1.SessionScope{}}); len(got) > 0 {
		t.Errorf("an empty scope finds %v", got)
	}
	if got := f.ids(&sessionsv1.SearchRequest{Query: "scopeterm", SourceScope: &sessionsv1.SourceScope{}}); len(got) > 0 {
		t.Errorf("an empty source scope finds %v", got)
	}
	if got := f.ids(&sessionsv1.SearchRequest{Query: "scopeterm", SourceScope: &sessionsv1.SourceScope{Names: []string{"telegram"}}}); !slices.Equal(got,
		[]int64{near}) {
		t.Errorf("the telegram scope finds %v", got)
	}
	for _, c := range []struct {
		roles []string
		want  int64
	}{{[]string{"user", "assistant"}, folded}, {[]string{"tool"}, original}} {
		hits := f.hits(&sessionsv1.SearchRequest{Query: "scopeterm", Roles: c.roles, CompactedIn: "own", IncludeInactive: true})
		if len(hits) != 1 || hits[0].GetId() != c.want {
			t.Errorf("the rows of own that left it in %v are %v, want %d", c.roles, hits, c.want)
		} else if hits[0].GetSuperseded() != (c.want == original) {
			t.Errorf("the hit %d is marked superseded %v", c.want, hits[0].GetSuperseded())
		}
	}
	if got := f.ids(&sessionsv1.SearchRequest{Query: "scopeterm", Roles: []string{"user"}, CompactedIn: "own"}); slices.Contains(got, live) {
		t.Errorf("the live row is among the rows that left the session: %v", got)
	}
	second := f.add("own", searchRow{role: "tool", content: "scopeterm second body", tool: "terminal", at: searchStart + 8, state: "rewound",
		uid: "u-gone"})
	f.add("own", searchRow{role: "tool", content: "scopeterm archived copy", tool: "terminal", at: searchStart + 9, state: "folded", uid: "u-gone"})
	got := f.ids(&sessionsv1.SearchRequest{Query: "scopeterm", Roles: []string{"tool"}, CompactedIn: "own", Unlimited: true})
	if !slices.Contains(got, second) || !slices.Contains(got, original) {
		t.Errorf("the tool rows that left own are %v, want %d and %d among them", got, original, second)
	}
	for _, hit := range f.hits(&sessionsv1.SearchRequest{Query: "scopeterm", IncludeInactive: true, Unlimited: true}) {
		if want := hit.GetId() == original || hit.GetId() == second; hit.GetSuperseded() != want {
			t.Errorf("the hit %d is marked superseded %v", hit.GetId(), hit.GetSuperseded())
		}
	}
}

// Sources keeps sessions of those sources, exclude_sources drops them, an empty role list filters nothing, after is inclusive and before
// exclusive on the start of the session, and the profile keeps its own sessions
func TestSearchFilters(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	found := map[string]int64{}
	for i, source := range []string{"cron", "subagent", "telegram"} {
		f.session("s-"+source, source, searchStart+100*float64(i+2))
		found[source] = f.rows("s-"+source, float64(i), [][3]string{{"user", "sourced needle row"}})[0]
	}
	f.session("s-early", "cli", searchStart)
	early := f.rows("s-early", 9, [][3]string{{"user", "sourced needle row"}})[0]
	f.sessionIn("s-other", "other", "cli", searchStart)
	other := f.rows("s-other", 9, [][3]string{{"user", "sourced needle row"}})[0]
	every := sortedIDs([]int64{found["cron"], found["subagent"], found["telegram"], early})
	at := func(seconds float64) *sessionsv1.SearchRequest {
		return &sessionsv1.SearchRequest{After: timestampOf(fromSeconds(seconds))}
	}
	for name, c := range map[string]struct {
		r    *sessionsv1.SearchRequest
		want []int64
	}{
		"every":      {&sessionsv1.SearchRequest{}, every},
		"cron":       {&sessionsv1.SearchRequest{Sources: []string{"cron"}}, []int64{found["cron"]}},
		"not cron":   {&sessionsv1.SearchRequest{ExcludeSources: []string{"cron"}}, sortedIDs([]int64{found["subagent"], found["telegram"], early})},
		"no roles":   {&sessionsv1.SearchRequest{Roles: []string{}}, every},
		"assistant":  {&sessionsv1.SearchRequest{Roles: []string{"assistant"}}, nil},
		"after 200":  {at(searchStart + 200), sortedIDs([]int64{found["cron"], found["subagent"], found["telegram"]})},
		"after 201":  {at(searchStart + 201), sortedIDs([]int64{found["subagent"], found["telegram"]})},
		"before 300": {&sessionsv1.SearchRequest{Before: timestampOf(fromSeconds(searchStart + 300))}, sortedIDs([]int64{early, found["cron"]})},
		"between 200, 400": {&sessionsv1.SearchRequest{After: at(searchStart + 200).GetAfter(),
			Before: timestampOf(fromSeconds(searchStart + 400))}, sortedIDs([]int64{found["cron"], found["subagent"]})},
		"the other profile": {&sessionsv1.SearchRequest{Profile: "other"}, []int64{other}},
	} {
		r := proto.Clone(c.r).(*sessionsv1.SearchRequest)
		r.Query = "sourced"
		if c.r.GetProfile() == "" {
			r.Profile = "default"
		}
		if got := sortedIDs(f.ids(r)); !slices.Equal(got, c.want) {
			t.Errorf("%s finds %v, want %v", name, got, c.want)
		}
	}
	scan := at(searchStart + 300)
	scan.Query, scan.Roles, scan.Profile = "sourced", []string{"tool", "user"}, "default"
	if got := f.ids(scan); !slices.Equal(got, []int64{found["telegram"], found["subagent"]}) {
		t.Errorf("the scan after 300 finds %v", got)
	}
}

// The sorts order by message time, the limit and the offset slice the ordered hits, a negative limit or unlimited keeps every hit, a
// negative offset is zero, equal times keep every hit once across pages, and an offset past the end of a smaller result reaches the next
// retry
func TestSearchSortLimitAndOffsortedIDs(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("order", "cli", searchStart)
	var items [][3]string
	for i := range 7 {
		items = append(items, [3]string{"user", "pagetoken item " + string(rune('a'+i))})
	}
	rows := f.rows("order", 1, items)
	reversed := slices.Clone(rows)
	slices.Reverse(reversed)
	for name, c := range map[string]struct {
		r    *sessionsv1.SearchRequest
		want []int64
	}{
		"newest":              {&sessionsv1.SearchRequest{Sort: "newest"}, reversed},
		"oldest":              {&sessionsv1.SearchRequest{Sort: "oldest"}, rows},
		"page":                {&sessionsv1.SearchRequest{Sort: "oldest", Limit: 3, Offset: 2}, rows[2:5]},
		"negative limit":      {&sessionsv1.SearchRequest{Sort: "oldest", Limit: -1}, rows},
		"unlimited":           {&sessionsv1.SearchRequest{Sort: "oldest", Limit: 2, Unlimited: true}, rows},
		"negative offset":     {&sessionsv1.SearchRequest{Sort: "oldest", Limit: 2, Offset: -3}, rows[:2]},
		"offset past the end": {&sessionsv1.SearchRequest{Sort: "oldest", Offset: 7}, nil},
	} {
		c.r.Query = "pagetoken"
		if got := f.ids(c.r); !slices.Equal(got, c.want) {
			t.Errorf("%s finds %v, want %v", name, got, c.want)
		}
	}
	if n := len(f.ids(&sessionsv1.SearchRequest{Query: "pagetoken"})); n != 7 {
		t.Errorf("the default limit gives %d hits", n)
	}
	if n := len(f.ids(&sessionsv1.SearchRequest{Query: "pagetoken", Limit: 5})); n != 5 {
		t.Errorf("a limit of 5 gives %d hits", n)
	}
	var tied []int64
	for i := range 4 {
		tied = append(tied, f.add("order", searchRow{role: "user", content: "tiedterm " + string(rune('a'+i)), at: searchStart + 50}))
	}
	first := f.ids(&sessionsv1.SearchRequest{Query: "tiedterm", Sort: "oldest", Limit: 3})
	second := f.ids(&sessionsv1.SearchRequest{Query: "tiedterm", Sort: "oldest", Limit: 3, Offset: 3})
	if len(first) != 3 || len(second) != 1 || !slices.Equal(sortedIDs(append(first, second...)), sortedIDs(tied)) {
		t.Errorf("the pages of tied rows are %v and %v", first, second)
	}
	g := newSearchFixture(t)
	g.session("edge", "cli", searchStart)
	edge := g.rows("edge", 1, [][3]string{{"user", "the quick brown fox"}, {"user", "quick bridge"}, {"user", "brown quick"},
		{"user", "quick needle"}, {"user", "QUICK"}, {"user", "unrelated words"}})
	if got := g.ids(&sessionsv1.SearchRequest{Query: "quick brown", Sort: "oldest"}); !slices.Equal(got, picked(edge, 0, 2)) {
		t.Errorf("quick brown finds %v", got)
	}
	if got := g.ids(&sessionsv1.SearchRequest{Query: "quick brown", Sort: "oldest", Offset: 2}); !slices.Equal(got, picked(edge, 2, 3, 4)) {
		t.Errorf("quick brown past the exact hits finds %v", got)
	}
}

// A hit carries the row's id, session, role, time and tool name, its session's source, model and start, and a snippet that marks each match
// and marks cuts of long text
func TestSearchHitFieldsAndSnippets(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	storeExec(t, f.st)(`INSERT INTO sessions (id, profile, source, started_at, model, title) VALUES ('lex', 'default', 'cli', ?, 'lex-model',
		'The lexicon')`, searchStart-5)
	rows := f.rows("lex", 1, lexicon)
	hits := f.hits(searchFor("toolbody"))
	if len(hits) != 1 {
		t.Fatalf("toolbody finds %v", hits)
	}
	hit := hits[0]
	if hit.GetId() != rows[3] || hit.GetSessionId() != "lex" || hit.GetRole() != sessionsv1.Role_ROLE_TOOL || hit.GetToolName() != "web_search" ||
		!hit.GetTime().AsTime().Equal(fromSeconds(searchStart+4)) {
		t.Errorf("the hit of the row reads %v", hit)
	}
	if hit.GetSource() != "cli" || hit.GetModel() != "lex-model" || hit.GetTitle() != "The lexicon" ||
		!hit.GetSessionStarted().AsTime().Equal(fromSeconds(searchStart-5)) {
		t.Errorf("the hit of the session reads %v", hit)
	}
	if hit.GetSnippet() != ">>>toolbody<<< quick result" {
		t.Errorf("the snippet reads %q", hit.GetSnippet())
	}
	if hits := f.hits(searchFor("web_search")); len(hits) != 1 || hits[0].GetSnippet() != ">>>web_search<<<" {
		t.Errorf("the tool name snippet reads %v", hits)
	}
	var snippets []string
	for _, hit := range f.hits(searchFor("quick fox")) {
		snippets = append(snippets, hit.GetSnippet())
	}
	slices.Sort(snippets)
	if want := []string{">>>QUICK<<< uppercase >>>Fox<<<", "brown the >>>fox<<< >>>quick<<<", "the >>>quick<<< brown >>>fox<<<"}; !slices.Equal(snippets,
		want) {
		t.Errorf("the snippets read %q", snippets)
	}
	f.add("lex", searchRow{role: "assistant", content: strings.Repeat("prefix ", 300) + "zanzibar " + strings.Repeat("suffix ", 300),
		at: searchStart + 60})
	if hits := f.hits(searchFor("zanzibar")); len(hits) != 1 || !strings.HasPrefix(hits[0].GetSnippet(), "...prefix") ||
		!strings.HasSuffix(hits[0].GetSnippet(), "suffix...") || !strings.Contains(hits[0].GetSnippet(), ">>>zanzibar<<<") ||
		len(hits[0].GetSnippet()) >= 400 {
		t.Errorf("the long snippet reads %v", hits)
	}
}

// The context of a hit is the row its session shows at the next lower place, the hit itself and the row shown at the next higher place:
// taken back rows and rows only the model reads are passed over, a row with media and no text reads as such, each text is cut to 200
// characters, and the folded original of a pruned message sits at the place of the message, not at its late id, so it is the next row of
// the message stored before the prune and the rows stored after the prune come after it
func TestSearchContextIsTheShownNeighbours(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("ctx", "cli", searchStart)
	media, err := proto.Marshal(&sessionsv1.Message{Media: []*sessionsv1.Media{{MimeType: "image/png", Data: []byte{1}}}})
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("y", 300) + " tail"
	f.add("ctx", searchRow{role: "user", content: "ctxterm alpha lead", at: searchStart + 1})
	f.add("ctx", searchRow{role: "assistant", content: "rewound reply", at: searchStart + 2, state: "rewound"})
	f.add("ctx", searchRow{role: "user", content: "middle ctxterm", at: searchStart + 3})
	f.add("ctx", searchRow{role: "assistant", content: "model copy", at: searchStart + 4, modelOnly: true})
	f.add("ctx", searchRow{role: "user", content: "", at: searchStart + 5, payload: media})
	f.add("ctx", searchRow{role: "assistant", content: long, at: searchStart + 6})
	f.add("ctx", searchRow{role: "user", content: "closing ctxterm", at: searchStart + 7})
	pruned := f.add("ctx", searchRow{role: "tool", content: "short replacement", tool: "terminal", at: searchStart + 8, modelOnly: true,
		uid: "u-pruned"})
	f.add("ctx", searchRow{role: "user", content: "after the prune", at: searchStart + 9})
	f.add("ctx", searchRow{role: "tool", content: "prunedbody original text", tool: "terminal", at: searchStart + 8, state: "folded",
		uid: "u-pruned", slot: pruned})
	texts := func(text string) map[string][]string {
		t.Helper()
		out := map[string][]string{}
		for _, hit := range f.hits(&sessionsv1.SearchRequest{Query: text, Sort: "oldest", Context: true}) {
			for _, row := range hit.GetContext() {
				out[hit.GetSnippet()] = append(out[hit.GetSnippet()], row.GetText())
			}
		}
		return out
	}
	got := texts("ctxterm")
	for snippet, want := range map[string][]string{">>>ctxterm<<< alpha lead": {"ctxterm alpha lead", "middle ctxterm"},
		"middle >>>ctxterm<<<":  {"ctxterm alpha lead", "middle ctxterm", multimodal},
		"closing >>>ctxterm<<<": {strings.Repeat("y", 200), "closing ctxterm", "prunedbody original text"}} {
		if !slices.Equal(got[snippet], want) {
			t.Errorf("the context of %q reads %q, want %q", snippet, got[snippet], want)
		}
	}
	if got := texts("prunedbody"); !slices.Equal(got[">>>prunedbody<<< original text"], []string{"closing ctxterm", "prunedbody original text",
		"after the prune"}) {
		t.Errorf("the context of the pruned original reads %q", got)
	}
	if got := f.ids(searchFor("replacement")); len(got) > 0 {
		t.Errorf("the row only the model reads is a hit: %v", got)
	}
	if hits := f.hits(searchFor("middle")); len(hits) != 1 || len(hits[0].GetContext()) > 0 {
		t.Errorf("a search that does not ask for context reads %v", hits)
	}
	if hits := f.hits(&sessionsv1.SearchRequest{Query: "middle", Fields: []string{"context"}}); len(hits) != 1 || len(hits[0].GetContext()) != 3 ||
		hits[0].GetContext()[1].GetRole() != sessionsv1.Role_ROLE_USER {
		t.Errorf("a search that names the context field reads %v", hits)
	}
}

// Fields projects each hit to the fields it names, and a name that is no hit field is refused before the query is read
func TestSearchFieldsProjectTheHit(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("lex", "cli", searchStart)
	rows := f.rows("lex", 1, lexicon)
	want := &sessionsv1.Hit{Id: rows[3], Role: sessionsv1.Role_ROLE_TOOL}
	if hits := f.hits(&sessionsv1.SearchRequest{Query: "toolbody", Fields: []string{"role", "id"}}); len(hits) != 1 || !proto.Equal(hits[0], want) {
		t.Errorf("the projection reads %v, want %v", hits, want)
	}
	hits := f.hits(&sessionsv1.SearchRequest{Query: "toolbody", Fields: []string{"context", "snippet"}})
	if len(hits) != 1 || len(hits[0].GetContext()) == 0 || hits[0].GetSnippet() == "" || hits[0].GetId() != 0 || hits[0].GetTime() != nil {
		t.Errorf("the projection of context and snippet reads %v", hits)
	}
	for _, text := range []string{"toolbody", ""} {
		_, err := f.st.Search(t.Context(), &sessionsv1.SearchRequest{Query: text, Fields: []string{"id", "bogus"}})
		if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "fields" {
			t.Errorf("an unknown field in a search of %q gave %v", text, err)
		}
	}
}

// Rows the store's own verbs write are found with the fields of their session (upstream test_public_transcript_writes_are_searchable)
func TestSearchFindsWhatTheStoreVerbsWrote(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	if err := st.Append(t.Context(), id, plainMessage(sessionsv1.Role_ROLE_USER, "publicneedle body")); err != nil {
		t.Fatal(err)
	}
	hits, err := st.Search(t.Context(), searchFor("publicneedle"))
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].GetSessionId() != id || hits[0].GetSource() != "app" || hits[0].GetSessionStarted() == nil ||
		hits[0].GetRole() != sessionsv1.Role_ROLE_USER {
		t.Errorf("the search finds %v", hits)
	}
}

// A ranked search over an index posting whose row the index lost reports damage that SQLite masks as damage to the whole file. The probe
// finds it is the index's own, so the store sets the indexes aside, answers from the stored rows, and keeps the file open for writes
// (upstream test_fts_rank_corruption_scope.py)
func TestRankedSearchOverADamagedIndexStaysIndexScoped(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("s", "cli", searchStart)
	f.add("s", searchRow{role: "user", content: "orphanword survives in this row", at: searchStart + 1})
	orphan := f.add("s", searchRow{role: "user", content: "orphanword keepword", at: searchStart + 2})
	storeExec(t, f.st)(`INSERT INTO messages_fts(messages_fts, rowid, content, tool_name, tool_calls) VALUES ('delete', ?, 'keepword', NULL, NULL)`,
		orphan)
	hits := f.hits(searchFor("orphanword"))
	if !slices.ContainsFunc(hits, func(hit *sessionsv1.Hit) bool { return strings.Contains(hit.GetSnippet(), "survives") }) {
		t.Errorf("the search over the damaged index finds %v", hits)
	}
	if !f.st.stale.Load() {
		t.Error("the damaged index was not set aside")
	}
	if err := f.st.health(); err != nil {
		t.Errorf("the store took index damage for damage to the file: %v", err)
	}
	f.session("after", "cli", searchStart)
}

// While the indexes are set aside, a search scans the stored rows, and a miss of an implicit AND query is tried again with its words
// joined by OR
func TestStaleSearchRetriesAnyWord(t *testing.T) {
	t.Parallel()
	st := staleStore(t)
	hits, err := st.Search(t.Context(), searchFor("kept zebra"))
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || !strings.Contains(hits[0].GetSnippet(), "kept before the damage") {
		t.Errorf("the scan of kept zebra finds %v", hits)
	}
	if hits, err := st.Search(t.Context(), searchFor("detached")); err != nil || len(hits) != 1 {
		t.Errorf("the scan finds %v, %v for a row written while the indexes were set aside", hits, err)
	}
	if hits, err := st.Search(t.Context(), searchFor("kept OR")); err != nil || len(hits) != 1 {
		t.Errorf("the scan finds %v, %v for kept", hits, err)
	}
}

// While the trigram and bigram indexes fill after they were made again, they serve the messages they hold, and the messages their backfills
// have yet to reach are scanned for beside them, so a part of a word finds what it found before: still no tool rows and no cron or
// subagent sessions for the trigram index. Once the backfills are done the indexes answer the same
func TestSearchFindsPartsOfWordsWhileTheTrigramIndexFills(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newSearchFixture(t)
	f.session("lex", "cli", searchStart)
	lex := f.rows("lex", 1, lexicon)
	cjk := f.rows("lex", 30, cjkRows)
	f.session("cron", "cron", searchStart)
	f.rows("cron", 60, [][3]string{{"user", "concatenated cron digest"}, {"user", "cron 漓江水 digest"}})
	f.add("lex", searchRow{role: "tool", content: "toolconcatenation", at: searchStart + 70})
	queries := []string{"cat", "youer", "漓江水", "桂林", "桂林山水"}
	before := answers(f, queries...)
	if !slices.Equal(before["cat"], picked(lex, 5)) || !slices.Equal(before["漓江水"], picked(cjk, 4)) {
		t.Fatalf("before the indexes were made again cat finds %v and 漓江水 finds %v", before["cat"], before["漓江水"])
	}
	if err := f.st.reindex(ctx); err != nil {
		t.Fatal(err)
	}
	for done := false; !done; {
		var err error
		if done, _, _, _, err = f.st.chunk(ctx, wordIndex, 1000); err != nil {
			t.Fatal(err)
		}
	}
	if n := readCount(t, f.st, `SELECT COUNT(*) FROM messages_fts_trigram_docsize`); n != 0 {
		t.Fatalf("the trigram index made again holds %d rows before its backfill", n)
	}
	sameAnswers(t, "while the trigram and bigram indexes fill", answers(f, queries...), before)
	if err := f.st.fill(ctx, false, nil); err != nil {
		t.Fatal(err)
	}
	sameAnswers(t, "once the backfills are done", answers(f, queries...), before)
}

// A quoted run keeps a prefix star after it and matches only where its words follow one another, and its snippet marks the run whole. A
// phrase of punctuation finds its literal text as a part of a word, while the same characters unquoted are cleaned away or refused by the
// index syntax and match nothing (upstream test_search_quoted_prefix.py and the phrase cases of test_reference_message_parity.py)
func TestSearchQuotedPrefixesAndPunctuationPhrases(t *testing.T) {
	t.Parallel()
	corpus := func(texts ...string) (*searchFixture, []int64) {
		f := newSearchFixture(t)
		f.session("q", "cli", searchStart)
		rows := make([][3]string, len(texts))
		for i, text := range texts {
			rows[i] = [3]string{"user", text}
		}
		return f, f.rows("q", 1, rows)
	}
	f, rows := corpus("quick brown fox", "quick brood fox", "zebra quick", "zeb quick")
	for text, want := range map[string][]int{`"quick bro"*`: {0, 1}, `"quick bro"**`: {0, 1}, `"zeb"*`: {2, 3}, `"zeb"* AND quick`: {2, 3},
		`"zebra*"`: {2}} {
		if got := sortedIDs(f.ids(searchFor(text))); !slices.Equal(got, sortedIDs(picked(rows, want...))) {
			t.Errorf("%s finds %v, want the rows %v", text, got, want)
		}
	}
	senders := []string{"chat sender", "chat-send", "chat x sender", "sender chat"}
	for _, c := range []struct {
		text  string
		texts []string
		want  []int
	}{{`"quick br"*`, []string{"quick brown", "quick bridge", "quick x brown", "brown quick"}, []int{0, 1}}, {`"chat-se"*`, senders, []int{0, 1}},
		{"chat-se*", senders, []int{0, 1}}, {" dep* ", []string{"deployment", "independent"}, []int{0}}} {
		f, rows := corpus(c.texts...)
		var got []int64
		for i, hit := range f.hits(&sessionsv1.SearchRequest{Query: c.text, Sort: "oldest", Unlimited: true}) {
			got = append(got, hit.GetId())
			if i < len(c.want) && hit.GetSnippet() != ">>>"+c.texts[c.want[i]]+"<<<" {
				t.Errorf("%s gives the snippet %q", c.text, hit.GetSnippet())
			}
		}
		if !slices.Equal(got, picked(rows, c.want...)) {
			t.Errorf("%s finds %v, want the rows %v", c.text, got, c.want)
		}
	}
	f, rows = corpus("plain text", "!!!", "???", "!!", "!", ".", "...", "prefix !!! suffix")
	for text, want := range map[string][]int{"!!!": {1, 7}, "???": {2}, "...": {6}, "!!": nil, "!": nil, ";;;": nil} {
		if got := f.ids(&sessionsv1.SearchRequest{Query: `"` + text + `"`, Sort: "oldest", Unlimited: true}); !slices.Equal(got, picked(rows, want...)) {
			t.Errorf("the phrase %q finds %v, want the rows %v", text, got, want)
		}
		if got := f.ids(searchFor(text)); len(got) > 0 {
			t.Errorf("%q unquoted finds %v", text, got)
		}
	}
}

// Short CJK text matches by plain text, which ignores ASCII case alone, newest first whatever the sort, with unmarked snippets and a
// trailing star dropped. CJK text of three characters or more goes through the trigram index, which folds the case of one character at a
// time and never makes one character two, and its snippet marks the text as stored (upstream test_reference_message_parity.py: the CJK
// substring, prefix, case and folding cases)
func TestSearchCJKCaseFollowsItsRoute(t *testing.T) {
	t.Parallel()
	corpus := func(texts ...string) (*searchFixture, []int64) {
		f := newSearchFixture(t)
		f.session("cjk-case", "cli", searchStart)
		rows := make([][3]string, len(texts))
		for i, text := range texts {
			rows[i] = [3]string{"user", text}
		}
		return f, f.rows("cjk-case", 1, rows)
	}
	f, rows := corpus("桂林ABC", "桂林abc", "前桂林ABC后", "桂林xyz")
	for _, text := range []string{"桂林abc", "桂林ab*"} {
		var got []int64
		var snippets []string
		for _, hit := range f.hits(&sessionsv1.SearchRequest{Query: text, Sort: "oldest", Unlimited: true}) {
			got, snippets = append(got, hit.GetId()), append(snippets, hit.GetSnippet())
		}
		if !slices.Equal(got, picked(rows, 2, 1, 0)) || !slices.Equal(snippets, []string{"前桂林ABC后", "桂林abc", "桂林ABC"}) {
			t.Errorf("%s finds %v with the snippets %q", text, got, snippets)
		}
	}
	for text, texts := range map[string][]string{"林": {"桂林山水", "林山水", "桂山水"}, "桂林ab": {"前桂林ABC后", "桂林abc", "桂林xyz"}} {
		f, rows := corpus(texts...)
		hits := f.hits(searchFor(text + "*"))
		if got := f.ids(searchFor(text + "*")); !slices.Equal(got, picked(rows, 1, 0)) {
			t.Errorf("%s* finds %v", text, got)
		}
		for _, hit := range hits {
			if !strings.Contains(strings.ToLower(hit.GetSnippet()), strings.ToLower(text)) {
				t.Errorf("%s* gives the snippet %q", text, hit.GetSnippet())
			}
		}
	}
	for query, want := range map[string][]int{"桂林é": {1}, "山桂林é": {0, 1}} {
		stem := strings.TrimSuffix(query, "é")
		f, rows := corpus(stem+"É", query, stem+"e")
		for _, text := range []string{query, `"` + query + `"`, query + "*"} {
			if got := sortedIDs(f.ids(searchFor(text))); !slices.Equal(got, sortedIDs(picked(rows, want...))) {
				t.Errorf("%s finds %v, want the rows %v", text, got, want)
			}
		}
	}
	dotless, kelvin, longS, sharpS := string(rune(0x0131)), string(rune(0x212A)), string(rune(0x017F)), string(rune(0x1E9E))
	for _, c := range []struct {
		query string
		texts []string
		want  []int
	}{
		{"山水湖i", []string{"山水湖I", "山水湖i", "山水湖" + dotless, "山水湖" + dottedI, "山水湖x"}, []int{0, 1}},
		{"山水湖" + dottedI, []string{"山水湖I", "山水湖i", "山水湖" + dotless, "山水湖" + dottedI}, []int{3}},
		{"山水湖k", []string{"山水湖K", "山水湖k", "山水湖" + kelvin, "山水湖x"}, []int{0, 1, 2}},
		{"山水湖s", []string{"山水湖S", "山水湖s", "山水湖" + longS, "山水湖x"}, []int{0, 1, 2}},
		{"山水湖ß", []string{"山水湖ß", "山水湖" + sharpS, "山水湖ss"}, []int{0, 1}},
		{"山水湖σ", []string{"山水湖Σ", "山水湖σ", "山水湖ς", "山水湖x"}, []int{0, 1, 2}},
	} {
		f, rows := corpus(c.texts...)
		for _, text := range []string{c.query, `"` + c.query + `"`, c.query + "*"} {
			var got []int64
			var snippets []string
			for _, hit := range f.hits(&sessionsv1.SearchRequest{Query: text, Sort: "oldest", Unlimited: true}) {
				got, snippets = append(got, hit.GetId()), append(snippets, hit.GetSnippet())
			}
			var marked []string
			for _, at := range c.want {
				marked = append(marked, ">>>"+c.texts[at]+"<<<")
			}
			if !slices.Equal(got, picked(rows, c.want...)) || !slices.Equal(snippets, marked) {
				t.Errorf("%q finds %v with the snippets %q, want the rows %v", text, got, snippets, c.want)
			}
		}
		if got := f.ids(searchFor("山水湖z")); len(got) > 0 {
			t.Errorf("山水湖z finds %v", got)
		}
	}
	f, rows = corpus(dottedI + "前 山水湖I 后山水湖" + dotless)
	if hits := f.hits(searchFor("山水湖i")); len(hits) != 1 || hits[0].GetId() != rows[0] ||
		hits[0].GetSnippet() != dottedI+"前 >>>山水湖I<<< 后山水湖"+dotless {
		t.Errorf("the marks of the folded match read %v", hits)
	}
}

// A row hidden from the person never matches, on the word route or the scan, with or without the rows taken back, and it stays the
// neighbour it is in the context of the hit beside it (upstream test_search_excludes_hidden_candidates_but_keeps_context)
func TestSearchHidesHiddenRowsButKeepsThemAsContext(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("hidden", "cli", searchStart)
	f.add("hidden", searchRow{role: "user", content: "needle hidden", at: searchStart + 1, kind: "hidden"})
	visible := f.add("hidden", searchRow{role: "user", content: "needle notice", at: searchStart + 2, kind: "async_delegation_complete"})
	for _, inactive := range []bool{false, true} {
		for _, roles := range [][]string{nil, {"tool", "user"}} {
			hits := f.hits(&sessionsv1.SearchRequest{Query: "needle", IncludeInactive: inactive, Roles: roles, Context: true})
			if len(hits) != 1 || hits[0].GetId() != visible {
				t.Errorf("needle in %v with taken back rows %v finds %v", roles, inactive, hits)
				continue
			}
			if !slices.ContainsFunc(hits[0].GetContext(), func(row *sessionsv1.Neighbour) bool { return row.GetText() == "needle hidden" }) {
				t.Errorf("the context of the hit in %v leaves out the hidden row: %v", roles, hits[0].GetContext())
			}
		}
	}
}

// A search sees what the store's own verbs write: an appended row, the same row after a rebuild of the indexes, its new text and not its
// old one after an edit, and nothing of it once it is taken back unless the request asks for rows taken back (upstream
// test_search_observes_public_transcript_writes)
func TestSearchFollowsTheWritesOfTheStoreVerbs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	if err := st.Append(ctx, id, plainMessage(sessionsv1.Role_ROLE_USER, "uniqueapple brown fox")); err != nil {
		t.Fatal(err)
	}
	row := []int64{int64(readCount(t, st, `SELECT MAX(id) FROM messages WHERE session_id = ?`, id))}
	found := func(text string, inactive bool) []int64 {
		t.Helper()
		hits, err := st.Search(ctx, &sessionsv1.SearchRequest{Query: text, IncludeInactive: inactive, Unlimited: true})
		if err != nil {
			t.Fatal(err)
		}
		var ids []int64
		for _, hit := range hits {
			ids = append(ids, hit.GetId())
		}
		return ids
	}
	if got := found("uniqueapple", false); !slices.Equal(got, row) {
		t.Fatalf("the appended row is found as %v", got)
	}
	if _, err := st.RebuildSearch(ctx); err != nil {
		t.Fatal(err)
	}
	if got := found("uniqueapple", false); !slices.Equal(got, row) {
		t.Errorf("after the rebuild the row is found as %v", got)
	}
	if _, err := st.SetUserText(ctx, id, row[0], "uniquebanana", nil); err != nil {
		t.Fatal(err)
	}
	if got := found("uniqueapple", false); len(got) > 0 {
		t.Errorf("the old text is found in %v after the edit", got)
	}
	if got := found("uniquebanana", false); !slices.Equal(got, row) {
		t.Errorf("the new text is found as %v", got)
	}
	if _, err := st.Deactivate(ctx, id, row[0]); err != nil {
		t.Fatal(err)
	}
	if got := found("uniquebanana", false); len(got) > 0 {
		t.Errorf("the row taken back is found as %v", got)
	}
	if got := found("uniquebanana", true); !slices.Equal(got, row) {
		t.Errorf("the row taken back is found as %v with the rows taken back", got)
	}
}

// No text a user types fails a search: every hit is a stored row, and a search that was refused or failed gives back its search permit
// (upstream test_search_messages_never_raises_on_user_input and test_invalid_search_releases_admission)
func TestSearchNeverFailsOnUserInput(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("lex", "cli", searchStart)
	stored := f.rows("lex", 1, lexicon)
	nul := string(rune(0))
	for _, text := range []string{"a OR NOT b", "NEAR(quick fox)", "col:val quick", "-quick", "quick.", "quick_brown", `"quick" "`, "quick*fox*",
		"((((", nul + "quick", nul + "0" + nul, nul + "9999" + nul + " quick", nul + "Q0" + nul + ` "quick fox"`, "漓 OR", `"`, "*", "NOT"} {
		for _, roles := range [][]string{nil, {"tool"}} {
			for _, hit := range f.hits(&sessionsv1.SearchRequest{Query: text, Roles: roles, Limit: 10}) {
				if !slices.Contains(stored, hit.GetId()) {
					t.Errorf("%q in %v finds the row %d, which was not stored", text, roles, hit.GetId())
				}
			}
		}
	}
	for range searchPool * 2 {
		if _, err := f.st.Search(t.Context(), &sessionsv1.SearchRequest{Query: "quick", Fields: []string{"unknown"}}); err == nil {
			t.Fatal("a search naming an unknown field was not refused")
		}
	}
	if n := len(budgetOf(f.st.path).searches); n != 0 {
		t.Errorf("%d search permits are still out after every search ended", n)
	}
}

// Two rebuilds at once never run together: each rebuilds every attached index once the other let go of the rebuild lock, or gives 0 while
// the other holds it. A rebuild while this process holds the lock gives 0 and touches nothing, and the next one rebuilds. Every profile's
// search answers as before, and no backfill is left pending (upstream test_search.py: the race of two rebuilds, a rebuild denied by a live
// holder of the lock, and a rebuild that leaves the other scopes untouched)
func TestRebuildSearchContendersAndTheRebuildLock(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newSearchFixture(t)
	f.session("lex", "cli", searchStart)
	lex := f.rows("lex", 1, lexicon)
	f.sessionIn("other", "other", "cli", searchStart)
	f.rows("other", 1, [][3]string{{"user", "quick otherprofile row"}})
	queries := []string{"quick", "cat", "otherprofile"}
	before := answers(f, queries...)
	foreign := len(foreignHolders(f.st.path)) > 0
	var outcomes [2]int
	var wg sync.WaitGroup
	for i := range outcomes {
		wg.Go(func() {
			rebuilt, err := f.st.RebuildSearch(ctx)
			if err != nil {
				t.Error(err)
			}
			outcomes[i] = rebuilt
		})
	}
	wg.Wait()
	uncontended, err := f.st.RebuildSearch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if foreign && uncontended != 0 || !foreign && uncontended != 3 {
		t.Errorf("an uncontended rebuild with other holders %v rebuilt %d indexes", foreign, uncontended)
	}
	for _, rebuilt := range outcomes {
		if rebuilt != 0 && rebuilt != uncontended {
			t.Errorf("the contenders rebuilt %v, want each 0 or %d", outcomes, uncontended)
		}
	}
	sameAnswers(t, "after the contenders", answers(f, queries...), before)
	if got := indexing(t, f.st); got != nil {
		t.Errorf("the rebuilds left a backfill pending: %v", got)
	}
	release, held := admission(ctx, f.st.path, 0)
	if !held {
		t.Fatal("the test could not take the rebuild lock")
	}
	// The word index loses the first row, which only a rebuild that runs gives it back
	indexed := readCount(t, f.st, `SELECT COUNT(*) FROM messages_fts_docsize`)
	storeExec(t, f.st)(`INSERT INTO messages_fts(messages_fts, rowid, content, tool_name, tool_calls) VALUES ('delete', ?, ?, NULL, NULL)`, lex[0],
		lexicon[0][1])
	denied, err := f.st.RebuildSearch(ctx)
	release()
	if err != nil || denied != 0 {
		t.Errorf("a rebuild while the lock is held gave %d, %v", denied, err)
	}
	if n := readCount(t, f.st, `SELECT COUNT(*) FROM messages_fts_docsize`); n != indexed-1 {
		t.Errorf("a rebuild denied the lock left the word index with %d rows, want the %d it had", n, indexed-1)
	}
	rebuilt, err := f.st.RebuildSearch(ctx)
	if err != nil || foreign && rebuilt != 0 || !foreign && rebuilt != 3 {
		t.Errorf("the rebuild after the lock was let go gave %d, %v", rebuilt, err)
	}
	if !foreign {
		if n := readCount(t, f.st, `SELECT COUNT(*) FROM messages_fts_docsize`); n != indexed {
			t.Errorf("the rebuild left the word index with %d rows, want %d", n, indexed)
		}
		sameAnswers(t, "after the lock was let go", answers(f, queries...), before)
	}
}
