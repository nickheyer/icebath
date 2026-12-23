package sessions

import (
	"database/sql"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// searchStart is the base timestamp in Unix seconds used by search tests.
const searchStart = 1_790_000_000.0

// searchRow defines a message row inserted directly for search tests ("", "rewound", or "folded").
type searchRow struct {
	role, content, tool, calls, kind, uid, state string
	at                                           float64
	modelOnly                                    bool
	slot                                         int64
	payload                                      []byte
}

// searchFixture manages a test store and direct message insertions for search tests.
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

// session inserts a session in the default profile from source at started.
func (f *searchFixture) session(id, source string, started float64) {
	f.t.Helper()
	f.sessionIn(id, "default", source, started)
}

func (f *searchFixture) sessionIn(id, profile, source string, started float64) {
	f.t.Helper()
	storeExec(f.t, f.st)(`INSERT INTO sessions (id, profile, source, started_at, model) VALUES (?, ?, ?, ?, 'm')`, id, profile, source, started)
}

// add inserts a message row into session and returns its row ID.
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

// rows inserts (role, content, tool) rows spaced 1s apart from searchStart + start and returns their IDs.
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

// ids returns hit IDs returned by r in result order.
func (f *searchFixture) ids(r *sessionsv1.SearchRequest) []int64 {
	f.t.Helper()
	var out []int64
	for _, hit := range f.hits(r) {
		out = append(out, hit.GetId())
	}
	return out
}

// sortedIDs returns a sorted copy of ids for comparing rank-ordered results.
func sortedIDs(ids []int64) []int64 {
	out := slices.Clone(ids)
	slices.Sort(out)
	return out
}

// picked returns the elements of ids at the given indices.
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

// lexicon is the standard search contract corpus.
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

// Word queries match full tokens across content, tool_name, and tool_calls case- and accent-insensitively, splitting on underscores.
func TestSearchMatchesWholeWordsOfTextToolNamesAndCalls(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("lex", "cli", searchStart)
	lex := f.rows("lex", 1, lexicon)
	calls := f.add("lex", searchRow{role: "assistant", content: "hello", at: searchStart + 50,
		calls: `[{"id":"c1","type":"function","function":{"name":"callneedle","arguments":"{}"}}]`})
	if got := sortedIDs(f.ids(searchFor("quick"))); !slices.Equal(got, picked(lex, 0, 3, 4, 6, 7, 14)) {
		t.Errorf("quick hits = %v", got)
	}
	if got := f.ids(searchFor("web_search")); !slices.Equal(got, picked(lex, 3)) {
		t.Errorf("web_search hits = %v", got)
	}
	if got := f.ids(searchFor("callneedle")); !slices.Equal(got, []int64{calls}) {
		t.Errorf("callneedle hits = %v", got)
	}
	for _, text := range []string{"cafe", "crème", "creme"} {
		if got := f.ids(searchFor(text)); !slices.Equal(got, picked(lex, 8)) {
			t.Errorf("%s hits = %v", text, got)
		}
	}
}

// Phrases, prefixes, boolean operators, and sanitized punctuation match according to FTS5 syntax rules.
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
			t.Errorf("%s hits = %v, want rows %v", text, got, want)
		}
	}
}

// Empty, stop-only, or syntactically invalid FTS queries return no matches without fallback retries.
func TestSearchOfNothingSearchableMatchesNothing(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("lex", "cli", searchStart)
	f.rows("lex", 1, append(slices.Clone(lexicon), [3]string{"user", "or not and"}))
	nul := string(rune(0))
	for _, text := range []string{"", "   ", ":::", "OR", "AND NOT", `""`, "(^~)", "((((", "a OR NOT b", "-quick", "quick.", "fox -brown",
		nul + "quick", nul + "0" + nul, "quick AND AND fox", "and"} {
		if got := f.ids(searchFor(text)); len(got) > 0 {
			t.Errorf("%q hits = %v, want empty", text, got)
		}
	}
}

// Full-word misses fall back to trigram/bigram substring matching (>=3 runes, excluding tool/cron/subagent for trigram) and then OR-joined terms.
func TestSearchMissRetriesPartsOfWordsThenAnyWord(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("lex", "cli", searchStart)
	lex := f.rows("lex", 1, lexicon)
	f.session("cron", "cron", searchStart)
	cron := f.rows("cron", 40, [][3]string{{"user", "concatenated cron digest"}})
	tool := f.add("lex", searchRow{role: "tool", content: "toolconcatenation", at: searchStart + 60})
	if got := f.ids(searchFor("cat")); !slices.Equal(got, picked(lex, 5)) || slices.Contains(got, cron[0]) || slices.Contains(got, tool) {
		t.Errorf("cat hits = %v", got)
	}
	if got := f.ids(searchFor("youer")); !slices.Equal(got, picked(lex, 11)) {
		t.Errorf("youer hits = %v", got)
	}
	if got := f.ids(searchFor("ca")); len(got) > 0 {
		t.Errorf("ca hits = %v", got)
	}
	f.session("decoy", "cli", searchStart)
	decoy := f.add("decoy", searchRow{role: "user", content: "brown the fox quick zebra", at: searchStart + 70})
	if got := f.ids(searchFor(`"quick zebra"`)); !slices.Contains(got, decoy) {
		t.Errorf("phrase hits = %v", got)
	}
	for text, want := range map[string][]int64{"sarah standup weekly": picked(lex, 12), "sarah AND weekly": picked(lex, 12),
		"zebrafish OR weekly": nil, "sarah zebrafish NOT weekly": nil} {
		if got := f.ids(searchFor(text)); !slices.Equal(got, want) {
			t.Errorf("%s hits = %v, want %v", text, got, want)
		}
	}
}

// Filtering by role=tool scans full stored tool outputs via LIKE in timestamp order with unmarked snippets.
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
			t.Errorf("%s in %v = %v, want rows %v", c.text, c.roles, got, c.want)
		}
	}
	if got := f.ids(searchFor("deepneedle")); len(got) > 0 {
		t.Errorf("word index unexpectedly matched %v beyond tool prefix", got)
	}
	hits := f.hits(&sessionsv1.SearchRequest{Query: "deepneedle", Roles: tool})
	start := strings.Index(long, "deepneedle") - 40
	if len(hits) != 1 || hits[0].GetId() != rows[5] || hits[0].GetSnippet() != long[start:min(start+120, len(long))] {
		t.Errorf("tool scan hits = %v", hits)
	}
	if hits := f.hits(&sessionsv1.SearchRequest{Query: "dep", Roles: tool}); len(hits) == 0 || hits[0].GetSnippet() != "deployment logs attached" {
		t.Errorf("dep snippet = %v", hits)
	}
	var tied []int64
	for i := range 3 {
		tied = append(tied, f.add("tools", searchRow{role: "tool", content: "tiedtool " + string(rune('a'+i)), at: searchStart + 99}))
	}
	if got := f.ids(&sessionsv1.SearchRequest{Query: "tiedtool", Roles: tool}); !slices.Equal(got, []int64{tied[2], tied[1], tied[0]}) {
		t.Errorf("tied newest-first hits = %v", got)
	}
	if got := f.ids(&sessionsv1.SearchRequest{Query: "tiedtool", Roles: tool, Sort: "oldest"}); !slices.Equal(got, tied) {
		t.Errorf("tied oldest-first hits = %v", got)
	}
}

// cjkRows is the CJK search contract corpus.
var cjkRows = [][3]string{{"user", "广西漓江的风景"}, {"user", "hello english only"}, {"user", "桂林山水甲天下"}, {"user", "漓字和江字和水字分开出现"},
	{"user", "今天漓江水很清"}, {"tool", "工具输出也包含漓江水字样", "terminal"}, {"user", "桂林ABC"}, {"user", "桂林abc"}, {"user", "前𠀀𠀁后"},
	{"user", "上海的夏天"}}

// Short CJK queries fall back to bigram matching (for >=2-rune runs) or LIKE scans newest-first across all roles.
func TestShortCJKMatchesAnyWordNewestFirst(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("cjk", "cli", searchStart)
	rows := f.rows("cjk", 1, cjkRows)
	cases := map[string][]int{"西": {0}, "桂林": {7, 6, 2}, "广西 桂林": {7, 6, 2, 0}, "广西 OR 桂林": {7, 6, 2, 0}, "桂林*": {7, 6, 2},
		"漓江水 NOT 今天": {5, 4}, "桂林abc": {7, 6}, "𠀀": {8}, "夏天 OR 风景": {9, 0}}
	for text, want := range cases {
		if got := sortedIDs(f.ids(searchFor(text))); !slices.Equal(got, sortedIDs(picked(rows, want...))) {
			t.Errorf("bigram %s hits = %v, want rows %v", text, got, want)
		}
	}
	f.st.bigram.Store(false)
	for text, want := range cases {
		for _, sort := range []string{"", "oldest"} {
			if got := f.ids(&sessionsv1.SearchRequest{Query: text, Sort: sort}); !slices.Equal(got, picked(rows, want...)) {
				t.Errorf("%s sort=%q hits = %v, want rows %v", text, sort, got, want)
			}
		}
	}
	if hits := f.hits(searchFor("西")); len(hits) != 1 || hits[0].GetSnippet() != "广西漓江的风景" {
		t.Errorf("snippet for 西 = %v", hits)
	}
}

// CJK terms with three or more runes use the trigram index with marked snippets, excluding tool rows and cron/subagent sessions unless filtered.
func TestLongCJKMatchesPartsOfIndexedRows(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("cjk", "cli", searchStart)
	rows := f.rows("cjk", 1, cjkRows)
	if hits := f.hits(searchFor("漓江水")); len(hits) != 1 || hits[0].GetId() != rows[4] || hits[0].GetSnippet() != "今天>>>漓江水<<<很清" {
		t.Errorf("漓江水 hits = %v", hits)
	}
	if got := f.ids(&sessionsv1.SearchRequest{Query: `"漓江水"`, Sort: "oldest"}); !slices.Equal(got, picked(rows, 4)) {
		t.Errorf("quoted trigram hits = %v", got)
	}
	for _, text := range []string{"漓江水", "漓"} {
		if got := f.ids(&sessionsv1.SearchRequest{Query: text, Roles: []string{"tool"}}); !slices.Equal(got, picked(rows, 5)) {
			t.Errorf("%s in tool rows = %v", text, got)
		}
	}
	sourced := map[string]int64{}
	for _, source := range []string{"cron", "subagent", "telegram"} {
		f.session("s-"+source, source, searchStart)
		sourced[source] = f.rows("s-"+source, 20, [][3]string{{"user", "sourced 桂林山水 row"}})[0]
	}
	if got := sortedIDs(f.ids(searchFor("桂林山水"))); !slices.Equal(got, sortedIDs([]int64{rows[2], sourced["telegram"]})) {
		t.Errorf("桂林山水 hits = %v", got)
	}
	if got := f.ids(&sessionsv1.SearchRequest{Query: "桂林山水", ExcludeSources: []string{"telegram"}}); !slices.Equal(got, picked(rows, 2)) {
		t.Errorf("桂林山水 excluding telegram = %v", got)
	}
	for _, r := range []*sessionsv1.SearchRequest{{Query: "桂林山水", Sources: []string{"cron"}},
		{Query: "桂林山水", SourceScope: &sessionsv1.SourceScope{Names: []string{"cron"}}}} {
		if got := f.ids(r); !slices.Equal(got, []int64{sourced["cron"]}) {
			t.Errorf("桂林山水 for cron = %v", got)
		}
	}
	want := sortedIDs([]int64{rows[2], rows[6], rows[7], sourced["cron"], sourced["subagent"], sourced["telegram"]})
	if got := sortedIDs(f.ids(searchFor("桂林"))); !slices.Equal(got, want) {
		t.Errorf("桂林 hits = %v, want %v", got, want)
	}
}

// Active and compacted rows match by default, rewound rows require include_inactive, and hidden or model-only rows never match.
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
		t.Errorf("visterm hits = %v", got)
	}
	every := &sessionsv1.SearchRequest{Query: "visterm", IncludeInactive: true, Unlimited: true}
	if got := sortedIDs(f.ids(every)); !slices.Equal(got, sortedIDs([]int64{live, rewound, notice, folded})) {
		t.Errorf("visterm include_inactive = %v", got)
	}
	if got := f.ids(searchFor("trailing")); len(got) > 0 {
		t.Errorf("trailing matched inactive row %v", got)
	}
	if got := f.ids(&sessionsv1.SearchRequest{Query: "trailing", IncludeInactive: true}); !slices.Equal(got, []int64{rewound}) {
		t.Errorf("trailing include_inactive = %v", got)
	}
	for _, roles := range [][]string{nil, {"tool", "user"}} {
		for _, text := range []string{"hidden", "copy"} {
			if got := f.ids(&sessionsv1.SearchRequest{Query: text, IncludeInactive: true, Roles: roles}); len(got) > 0 {
				t.Errorf("%s in %v matched %v", text, roles, got)
			}
		}
	}
}

// Session/source scopes restrict results, and compacted_in returns compacted rows and superseded originals.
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
		t.Errorf("session scope near = %v", got)
	}
	if got := f.ids(&sessionsv1.SearchRequest{Query: "scopeterm", Sessions: &sessionsv1.SessionScope{}}); len(got) > 0 {
		t.Errorf("empty session scope = %v", got)
	}
	if got := f.ids(&sessionsv1.SearchRequest{Query: "scopeterm", SourceScope: &sessionsv1.SourceScope{}}); len(got) > 0 {
		t.Errorf("empty source scope = %v", got)
	}
	if got := f.ids(&sessionsv1.SearchRequest{Query: "scopeterm", SourceScope: &sessionsv1.SourceScope{Names: []string{"telegram"}}}); !slices.Equal(got,
		[]int64{near}) {
		t.Errorf("telegram source scope = %v", got)
	}
	for _, c := range []struct {
		roles []string
		want  int64
	}{{[]string{"user", "assistant"}, folded}, {[]string{"tool"}, original}} {
		hits := f.hits(&sessionsv1.SearchRequest{Query: "scopeterm", Roles: c.roles, CompactedIn: "own", IncludeInactive: true})
		if len(hits) != 1 || hits[0].GetId() != c.want {
			t.Errorf("compacted_in own %v = %v, want %d", c.roles, hits, c.want)
		} else if hits[0].GetSuperseded() != (c.want == original) {
			t.Errorf("hit %d superseded = %v", c.want, hits[0].GetSuperseded())
		}
	}
	if got := f.ids(&sessionsv1.SearchRequest{Query: "scopeterm", Roles: []string{"user"}, CompactedIn: "own"}); slices.Contains(got, live) {
		t.Errorf("compacted_in included live row: %v", got)
	}
	second := f.add("own", searchRow{role: "tool", content: "scopeterm second body", tool: "terminal", at: searchStart + 8, state: "rewound",
		uid: "u-gone"})
	f.add("own", searchRow{role: "tool", content: "scopeterm archived copy", tool: "terminal", at: searchStart + 9, state: "folded", uid: "u-gone"})
	got := f.ids(&sessionsv1.SearchRequest{Query: "scopeterm", Roles: []string{"tool"}, CompactedIn: "own", Unlimited: true})
	if !slices.Contains(got, second) || !slices.Contains(got, original) {
		t.Errorf("compacted_in tool rows = %v, want %d and %d", got, original, second)
	}
	for _, hit := range f.hits(&sessionsv1.SearchRequest{Query: "scopeterm", IncludeInactive: true, Unlimited: true}) {
		if want := hit.GetId() == original || hit.GetId() == second; hit.GetSuperseded() != want {
			t.Errorf("hit %d superseded = %v, want %v", hit.GetId(), hit.GetSuperseded(), want)
		}
	}
}

// Search filters match sources, exclude_sources, roles, [after, before) session start bounds, and profile.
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
		"other profile": {&sessionsv1.SearchRequest{Profile: "other"}, []int64{other}},
	} {
		r := proto.Clone(c.r).(*sessionsv1.SearchRequest)
		r.Query = "sourced"
		if c.r.GetProfile() == "" {
			r.Profile = "default"
		}
		if got := sortedIDs(f.ids(r)); !slices.Equal(got, c.want) {
			t.Errorf("%s hits = %v, want %v", name, got, c.want)
		}
	}
	scan := at(searchStart + 300)
	scan.Query, scan.Roles, scan.Profile = "sourced", []string{"tool", "user"}, "default"
	if got := f.ids(scan); !slices.Equal(got, []int64{found["telegram"], found["subagent"]}) {
		t.Errorf("scan after 300 = %v", got)
	}
}

// Sort, limit, and offset paginate results deterministically across tied timestamps and fallback retries.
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
			t.Errorf("%s hits = %v, want %v", name, got, c.want)
		}
	}
	if n := len(f.ids(&sessionsv1.SearchRequest{Query: "pagetoken"})); n != 7 {
		t.Errorf("default limit hit count = %d", n)
	}
	if n := len(f.ids(&sessionsv1.SearchRequest{Query: "pagetoken", Limit: 5})); n != 5 {
		t.Errorf("limit=5 hit count = %d", n)
	}
	var tied []int64
	for i := range 4 {
		tied = append(tied, f.add("order", searchRow{role: "user", content: "tiedterm " + string(rune('a'+i)), at: searchStart + 50}))
	}
	first := f.ids(&sessionsv1.SearchRequest{Query: "tiedterm", Sort: "oldest", Limit: 3})
	second := f.ids(&sessionsv1.SearchRequest{Query: "tiedterm", Sort: "oldest", Limit: 3, Offset: 3})
	if len(first) != 3 || len(second) != 1 || !slices.Equal(sortedIDs(append(first, second...)), sortedIDs(tied)) {
		t.Errorf("tied pages = %v and %v", first, second)
	}
	g := newSearchFixture(t)
	g.session("edge", "cli", searchStart)
	edge := g.rows("edge", 1, [][3]string{{"user", "the quick brown fox"}, {"user", "quick bridge"}, {"user", "brown quick"},
		{"user", "quick needle"}, {"user", "QUICK"}, {"user", "unrelated words"}})
	if got := g.ids(&sessionsv1.SearchRequest{Query: "quick brown", Sort: "oldest"}); !slices.Equal(got, picked(edge, 0, 2)) {
		t.Errorf("quick brown hits = %v", got)
	}
	if got := g.ids(&sessionsv1.SearchRequest{Query: "quick brown", Sort: "oldest", Offset: 2}); !slices.Equal(got, picked(edge, 2, 3, 4)) {
		t.Errorf("quick brown offset=2 hits = %v", got)
	}
}

// Hits populate message and session metadata along with highlighted and ellipsized snippets.
func TestSearchHitFieldsAndSnippets(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	storeExec(t, f.st)(`INSERT INTO sessions (id, profile, source, started_at, model, title) VALUES ('lex', 'default', 'cli', ?, 'lex-model',
		'The lexicon')`, searchStart-5)
	rows := f.rows("lex", 1, lexicon)
	hits := f.hits(searchFor("toolbody"))
	if len(hits) != 1 {
		t.Fatalf("toolbody hits = %v", hits)
	}
	hit := hits[0]
	if hit.GetId() != rows[3] || hit.GetSessionId() != "lex" || hit.GetRole() != sessionsv1.Role_ROLE_TOOL || hit.GetToolName() != "web_search" ||
		!hit.GetTime().AsTime().Equal(fromSeconds(searchStart+4)) {
		t.Errorf("hit message fields = %v", hit)
	}
	if hit.GetSource() != "cli" || hit.GetModel() != "lex-model" || hit.GetTitle() != "The lexicon" ||
		!hit.GetSessionStarted().AsTime().Equal(fromSeconds(searchStart-5)) {
		t.Errorf("hit session fields = %v", hit)
	}
	if hit.GetSnippet() != ">>>toolbody<<< quick result" {
		t.Errorf("snippet = %q", hit.GetSnippet())
	}
	if hits := f.hits(searchFor("web_search")); len(hits) != 1 || hits[0].GetSnippet() != ">>>web_search<<<" {
		t.Errorf("tool_name snippet = %v", hits)
	}
	var snippets []string
	for _, hit := range f.hits(searchFor("quick fox")) {
		snippets = append(snippets, hit.GetSnippet())
	}
	slices.Sort(snippets)
	if want := []string{">>>QUICK<<< uppercase >>>Fox<<<", "brown the >>>fox<<< >>>quick<<<", "the >>>quick<<< brown >>>fox<<<"}; !slices.Equal(snippets,
		want) {
		t.Errorf("snippets = %q", snippets)
	}
	f.add("lex", searchRow{role: "assistant", content: strings.Repeat("prefix ", 300) + "zanzibar " + strings.Repeat("suffix ", 300),
		at: searchStart + 60})
	if hits := f.hits(searchFor("zanzibar")); len(hits) != 1 || !strings.HasPrefix(hits[0].GetSnippet(), "...prefix") ||
		!strings.HasSuffix(hits[0].GetSnippet(), "suffix...") || !strings.Contains(hits[0].GetSnippet(), ">>>zanzibar<<<") ||
		len(hits[0].GetSnippet()) >= 400 {
		t.Errorf("long snippet = %v", hits)
	}
}

// Hit context includes adjacent visible rows in display-slot order, skipping inactive and model-only rows and truncating to 200 chars.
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
			t.Errorf("context for %q = %q, want %q", snippet, got[snippet], want)
		}
	}
	if got := texts("prunedbody"); !slices.Equal(got[">>>prunedbody<<< original text"], []string{"closing ctxterm", "prunedbody original text",
		"after the prune"}) {
		t.Errorf("context for pruned original = %q", got)
	}
	if got := f.ids(searchFor("replacement")); len(got) > 0 {
		t.Errorf("model-only row matched: %v", got)
	}
	if hits := f.hits(searchFor("middle")); len(hits) != 1 || len(hits[0].GetContext()) > 0 {
		t.Errorf("unrequested context populated: %v", hits)
	}
	if hits := f.hits(&sessionsv1.SearchRequest{Query: "middle", Fields: []string{"context"}}); len(hits) != 1 || len(hits[0].GetContext()) != 3 ||
		hits[0].GetContext()[1].GetRole() != sessionsv1.Role_ROLE_USER {
		t.Errorf("context-only field projection = %v", hits)
	}
}

// Fields projects hits to requested fields and rejects unknown field names before querying.
func TestSearchFieldsProjectTheHit(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	f.session("lex", "cli", searchStart)
	rows := f.rows("lex", 1, lexicon)
	want := &sessionsv1.Hit{Id: rows[3], Role: sessionsv1.Role_ROLE_TOOL}
	if hits := f.hits(&sessionsv1.SearchRequest{Query: "toolbody", Fields: []string{"role", "id"}}); len(hits) != 1 || !proto.Equal(hits[0], want) {
		t.Errorf("projection = %v, want %v", hits, want)
	}
	hits := f.hits(&sessionsv1.SearchRequest{Query: "toolbody", Fields: []string{"context", "snippet"}})
	if len(hits) != 1 || len(hits[0].GetContext()) == 0 || hits[0].GetSnippet() == "" || hits[0].GetId() != 0 || hits[0].GetTime() != nil {
		t.Errorf("context/snippet projection = %v", hits)
	}
	for _, text := range []string{"toolbody", ""} {
		_, err := f.st.Search(t.Context(), &sessionsv1.SearchRequest{Query: text, Fields: []string{"id", "bogus"}})
		if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "fields" {
			t.Errorf("unknown field for %q = %v", text, err)
		}
	}
}

// Messages written via store.Append are indexed with session metadata.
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
		t.Errorf("search hits = %v", hits)
	}
}

// Ranked search corruption isolated to an FTS index detaches the indexes, falls back to scan, and leaves the database writable.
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
		t.Errorf("damaged-index fallback hits = %v", hits)
	}
	if !f.st.stale.Load() {
		t.Error("damaged index was not marked stale")
	}
	if err := f.st.health(); err != nil {
		t.Errorf("store treated index corruption as database corruption: %v", err)
	}
	f.session("after", "cli", searchStart)
}

// Stale search scans stored rows and retries implicit AND queries with OR terms on miss.
func TestStaleSearchRetriesAnyWord(t *testing.T) {
	t.Parallel()
	st := staleStore(t)
	hits, err := st.Search(t.Context(), searchFor("kept zebra"))
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || !strings.Contains(hits[0].GetSnippet(), "kept before the damage") {
		t.Errorf("stale OR fallback hits = %v", hits)
	}
	if hits, err := st.Search(t.Context(), searchFor("detached")); err != nil || len(hits) != 1 {
		t.Errorf("stale scan for detached row = %v, %v", hits, err)
	}
	if hits, err := st.Search(t.Context(), searchFor("kept OR")); err != nil || len(hits) != 1 {
		t.Errorf("stale scan for kept = %v, %v", hits, err)
	}
}

// Substring and CJK queries combine partial trigram/bigram indexes with unreached-row scans during backfill.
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
		t.Fatalf("pre-reindex answers: cat=%v 漓江水=%v", before["cat"], before["漓江水"])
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
		t.Fatalf("trigram index has %d rows before backfill, want 0", n)
	}
	sameAnswers(t, "during trigram/bigram backfill", answers(f, queries...), before)
	if err := f.st.fill(ctx, false, nil); err != nil {
		t.Fatal(err)
	}
	sameAnswers(t, "after backfill", answers(f, queries...), before)
}

// Quoted prefixes match adjacent terms with highlighted spans; quoted punctuation matches substrings while unquoted punctuation is ignored.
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
			t.Errorf("%s hits = %v, want rows %v", text, got, want)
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
				t.Errorf("%s snippet = %q", c.text, hit.GetSnippet())
			}
		}
		if !slices.Equal(got, picked(rows, c.want...)) {
			t.Errorf("%s hits = %v, want rows %v", c.text, got, c.want)
		}
	}
	f, rows = corpus("plain text", "!!!", "???", "!!", "!", ".", "...", "prefix !!! suffix")
	for text, want := range map[string][]int{"!!!": {1, 7}, "???": {2}, "...": {6}, "!!": nil, "!": nil, ";;;": nil} {
		if got := f.ids(&sessionsv1.SearchRequest{Query: `"` + text + `"`, Sort: "oldest", Unlimited: true}); !slices.Equal(got, picked(rows, want...)) {
			t.Errorf("phrase %q hits = %v, want rows %v", text, got, want)
		}
		if got := f.ids(searchFor(text)); len(got) > 0 {
			t.Errorf("unquoted %q matched %v", text, got)
		}
	}
}

// Short CJK queries match case-insensitively on ASCII in newest-first scan order; >=3-rune CJK queries use trigram case folding.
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
			t.Errorf("%s = %v snippets=%q", text, got, snippets)
		}
	}
	for text, texts := range map[string][]string{"林": {"桂林山水", "林山水", "桂山水"}, "桂林ab": {"前桂林ABC后", "桂林abc", "桂林xyz"}} {
		f, rows := corpus(texts...)
		hits := f.hits(searchFor(text + "*"))
		if got := f.ids(searchFor(text + "*")); !slices.Equal(got, picked(rows, 1, 0)) {
			t.Errorf("%s* hits = %v", text, got)
		}
		for _, hit := range hits {
			if !strings.Contains(strings.ToLower(hit.GetSnippet()), strings.ToLower(text)) {
				t.Errorf("%s* snippet = %q", text, hit.GetSnippet())
			}
		}
	}
	for query, want := range map[string][]int{"桂林é": {1}, "山桂林é": {0, 1}} {
		stem := strings.TrimSuffix(query, "é")
		f, rows := corpus(stem+"É", query, stem+"e")
		for _, text := range []string{query, `"` + query + `"`, query + "*"} {
			if got := sortedIDs(f.ids(searchFor(text))); !slices.Equal(got, sortedIDs(picked(rows, want...))) {
				t.Errorf("%s hits = %v, want rows %v", text, got, want)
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
				t.Errorf("%q = %v snippets=%q, want rows %v", text, got, snippets, c.want)
			}
		}
		if got := f.ids(searchFor("山水湖z")); len(got) > 0 {
			t.Errorf("山水湖z matched %v", got)
		}
	}
	f, rows = corpus(dottedI + "前 山水湖I 后山水湖" + dotless)
	if hits := f.hits(searchFor("山水湖i")); len(hits) != 1 || hits[0].GetId() != rows[0] ||
		hits[0].GetSnippet() != dottedI+"前 >>>山水湖I<<< 后山水湖"+dotless {
		t.Errorf("folded match hits = %v", hits)
	}
}

// Hidden rows are excluded from search results while remaining visible in neighbor context.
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
				t.Errorf("needle roles=%v inactive=%v hits = %v", roles, inactive, hits)
				continue
			}
			if !slices.ContainsFunc(hits[0].GetContext(), func(row *sessionsv1.Neighbour) bool { return row.GetText() == "needle hidden" }) {
				t.Errorf("context in %v omitted hidden row: %v", roles, hits[0].GetContext())
			}
		}
	}
}

// Search observes Append, RebuildSearch, SetUserText, and Deactivate mutations immediately.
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
		t.Fatalf("appended row hits = %v", got)
	}
	if _, err := st.RebuildSearch(ctx); err != nil {
		t.Fatal(err)
	}
	if got := found("uniqueapple", false); !slices.Equal(got, row) {
		t.Errorf("post-rebuild hits = %v", got)
	}
	if _, err := st.SetUserText(ctx, id, row[0], "uniquebanana", nil); err != nil {
		t.Fatal(err)
	}
	if got := found("uniqueapple", false); len(got) > 0 {
		t.Errorf("stale text matched %v after edit", got)
	}
	if got := found("uniquebanana", false); !slices.Equal(got, row) {
		t.Errorf("edited text hits = %v", got)
	}
	if _, err := st.Deactivate(ctx, id, row[0]); err != nil {
		t.Fatal(err)
	}
	if got := found("uniquebanana", false); len(got) > 0 {
		t.Errorf("deactivated row matched %v", got)
	}
	if got := found("uniquebanana", true); !slices.Equal(got, row) {
		t.Errorf("deactivated row with include_inactive = %v", got)
	}
}

// Arbitrary user inputs never error during search, and invalid search requests always release their search permits.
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
					t.Errorf("%q in %v returned unknown row %d", text, roles, hit.GetId())
				}
			}
		}
	}
	for range searchPool * 2 {
		if _, err := f.st.Search(t.Context(), &sessionsv1.SearchRequest{Query: "quick", Fields: []string{"unknown"}}); err == nil {
			t.Fatal("expected unknown field search to fail")
		}
	}
	if n := len(budgetOf(f.st.path).searches); n != 0 {
		t.Errorf("%d search permits leaked", n)
	}
}

// RebuildSearch serializes on the rebuild lock, skips when owned by another caller, and rebuilds all indexes cleanly.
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
		t.Errorf("uncontended RebuildSearch (foreign=%v) = %d", foreign, uncontended)
	}
	for _, rebuilt := range outcomes {
		if rebuilt != 0 && rebuilt != uncontended {
			t.Errorf("concurrent rebuild outcomes = %v, want 0 or %d", outcomes, uncontended)
		}
	}
	sameAnswers(t, "after concurrent rebuilds", answers(f, queries...), before)
	if got := indexing(t, f.st); got != nil {
		t.Errorf("rebuild left pending backfill: %v", got)
	}
	release, held := admission(ctx, f.st.path, 0)
	if !held {
		t.Fatal("failed to acquire rebuild lock")
	}
	// Delete one FTS entry so only a full rebuild restores the count.
	indexed := readCount(t, f.st, `SELECT COUNT(*) FROM messages_fts_docsize`)
	storeExec(t, f.st)(`INSERT INTO messages_fts(messages_fts, rowid, content, tool_name, tool_calls) VALUES ('delete', ?, ?, NULL, NULL)`, lex[0],
		lexicon[0][1])
	denied, err := f.st.RebuildSearch(ctx)
	release()
	if err != nil || denied != 0 {
		t.Errorf("RebuildSearch while locked = %d, %v", denied, err)
	}
	if n := readCount(t, f.st, `SELECT COUNT(*) FROM messages_fts_docsize`); n != indexed-1 {
		t.Errorf("locked rebuild altered word index count to %d, want %d", n, indexed-1)
	}
	rebuilt, err := f.st.RebuildSearch(ctx)
	if err != nil || foreign && rebuilt != 0 || !foreign && rebuilt != 3 {
		t.Errorf("RebuildSearch after lock release = %d, %v", rebuilt, err)
	}
	if !foreign {
		if n := readCount(t, f.st, `SELECT COUNT(*) FROM messages_fts_docsize`); n != indexed {
			t.Errorf("rebuilt word index count = %d, want %d", n, indexed)
		}
		sameAnswers(t, "after lock release", answers(f, queries...), before)
	}
}
