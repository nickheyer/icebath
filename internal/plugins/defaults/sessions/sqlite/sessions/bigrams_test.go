package sessions

import (
	"context"
	"database/sql"
	"slices"
	"strconv"
	"strings"
	"testing"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// bigrams splits runs of two or more CJK characters into overlapping bigrams while leaving single CJK characters and non-CJK tokens intact.
func TestTextIsSplitIntoPairs(t *testing.T) {
	t.Parallel()
	for text, want := range map[string][]string{
		"graphiti":    {"graphiti"},
		"캘린더":         {"캘린", "린더"},
		"ab일cd":       {"ab", "일", "cd"},
		"项目x":         {"项目", "x"},
		"東京都に住む":      {"東京", "京都", "都に", "に住", "住む"},
		"東京、大阪":       {"東京", "、", "大阪"},
		"ヴァイオリン ー":    {"ヴァ", "ァイ", "イオ", "オリ", "リン", "ー"},
		"plain words": {"plain", "words"},
	} {
		if got := strings.Fields(bigrams(text)); !slices.Equal(got, want) {
			t.Errorf("bigrams(%q) = %q, want %q", text, got, want)
		}
	}
	for query, want := range map[string]bool{"東京": false, "東 京都": true, "ab일cd": true, "graphiti": false, "東京都": false} {
		if got := lone(query); got != want {
			t.Errorf("lone(%q) = %v, want %v", query, got, want)
		}
	}
	if got := bigramQuery(`東京都 OR "graphiti" Go言語`); got != `"東京 京都" OR "graphiti" "Go 言語"` {
		t.Errorf("bigramQuery = %s", got)
	}
}

// The bigram index matches multi-character terms inside CJK runs, excludes tool rows, and stays synchronized via triggers.
func TestTheBigramIndexFindsWordsInsideRuns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	if err := registerBigrams(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file::memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, `CREATE TABLE messages (id INTEGER PRIMARY KEY, session_id TEXT, role TEXT, content TEXT, tool_name TEXT,
		tool_calls TEXT); CREATE TABLE state_meta (key TEXT PRIMARY KEY, value TEXT);`+bigramSchema()); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		id            int
		role, content string
	}{{1, "assistant", "일본 MCP 후보 우선순위 정리했습니다"}, {2, "user", "구글 검색"}, {3, "user", "東京都に住んでいます"}, {4, "tool", "東京都"},
		{5, "assistant", "Go言語で書いた"}} {
		if _, err := db.ExecContext(ctx, `INSERT INTO messages (id, session_id, role, content) VALUES (?, 's', ?, ?)`, row.id, row.role,
			row.content); err != nil {
			t.Fatal(err)
		}
	}
	found := func(query string) []int {
		t.Helper()
		rows, err := db.QueryContext(ctx, `SELECT rowid FROM messages_fts_cjk WHERE messages_fts_cjk MATCH ? ORDER BY rowid`, bigramQuery(query))
		if err != nil {
			t.Fatalf("%q: %v", query, err)
		}
		defer rows.Close()
		var ids []int
		for rows.Next() {
			var id int
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("%q: %v", query, err)
		}
		return ids
	}
	for query, want := range map[string][]int{"일본": {1}, "선순": {1}, "京都": {3}, "東京都": {3}, "Go": {5}, "言語": {5}, "구글 OR 일본": {1, 2},
		"住んで": {3}} {
		if got := found(query); !slices.Equal(got, want) {
			t.Errorf("query %q = %v, want %v", query, got, want)
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE messages SET content = '大阪に住んでいます' WHERE id = 3`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM messages WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	for query, want := range map[string][]int{"京都": nil, "大阪": {3}, "구글": nil} {
		if got := found(query); !slices.Equal(got, want) {
			t.Errorf("after update/delete, query %q = %v, want %v", query, got, want)
		}
	}
}

// Construct combining dot above and precomposed dotted I from code points to avoid raw combining characters in source.
const (
	dotAbove = string(rune(0x0307))
	dottedI  = string(rune(0x0130))
)

// pairedWords restricts bigram index routing to pure CJK runs of length >= 2, preventing false matches on Latin combining marks.
func TestPairedWordsKeepTheBigramIndexToRunsOfLetters(t *testing.T) {
	t.Parallel()
	for query, want := range map[string]bool{"東京": true, "東京都 大阪": true, `東京 OR "大阪"`: true, "東 京都": false, "東": false, "Go言語": false,
		"山水湖i" + dotAbove: false, "山水湖": true, "東京、大阪": false, "OR": false} {
		if got := pairedWords(query); got != want {
			t.Errorf("pairedWords(%q) = %v, want %v", query, got, want)
		}
	}
	if got := strings.Fields(bigrams("山水湖i" + dotAbove)); !slices.Equal(got, []string{"山水", "水湖", "i" + dotAbove}) {
		t.Errorf("marked Latin run = %q", got)
	}
}

// Combining marks trailing a CJK run remain searchable across trigram and table-scan routes (upstream test_search_combining_marks.py).
func TestCombiningMarksAfterCJKStayPartOfTheSearchedText(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	texts := []string{"山水湖I" + dotAbove, "山水湖i" + dotAbove, "山水湖" + dottedI, "山水湖i"}
	cases := map[string][]int{"山水湖i" + dotAbove: {0, 1}, "山水湖i" + dotAbove + "*": {0, 1}, "山水湖i": {0, 1, 3}, `"山水湖i` + dotAbove + `"`: {0, 1}}
	for _, route := range []struct {
		name            string
		trigram, bigram bool
	}{{"trigram", true, true}, {"scan with bigram", false, true}, {"scan", false, false}} {
		st, _ := openTestStore(t, t.TempDir())
		write := storeExec(t, st)
		write(`INSERT INTO sessions (id, profile, source, started_at) VALUES ('marks', 'default', 'cli', 1)`)
		for i, text := range texts {
			write(`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('marks', 'user', ?, ?, ?)`, text, 1700000000+i,
				"u"+strconv.Itoa(i))
		}
		db, done, err := st.read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		ids := firstColumn(t, db, `SELECT id FROM messages WHERE session_id = 'marks' ORDER BY id`)
		done()
		positions := map[int64]int{}
		for i, id := range ids {
			n, err := strconv.ParseInt(id, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			positions[n] = i
		}
		st.trigram.Store(route.trigram)
		st.bigram.Store(route.bigram)
		for query, want := range cases {
			hits, err := st.Search(ctx, &sessionsv1.SearchRequest{Query: query, Unlimited: true})
			if err != nil {
				t.Fatalf("%s: %q: %v", route.name, query, err)
			}
			var got []int
			for _, hit := range hits {
				got = append(got, positions[hit.GetId()])
			}
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Errorf("%s: %q matched %v, want %v", route.name, query, got, want)
			}
		}
	}
}
