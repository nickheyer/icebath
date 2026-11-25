package sessions

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
)

// Text is split as alpha's tokenizer splits it: runs of two letters or more into their overlapping pairs, a run of one letter alone, every
// other word as it is
func TestTextIsSplitIntoPairs(t *testing.T) {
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
			t.Errorf("%q splits into %q, want %q", text, got, want)
		}
	}
	for query, want := range map[string]bool{"東京": false, "東 京都": true, "ab일cd": true, "graphiti": false, "東京都": false} {
		if got := lone(query); got != want {
			t.Errorf("lone(%q) = %v, want %v", query, got, want)
		}
	}
	if got := bigramQuery(`東京都 OR "graphiti" Go言語`); got != `"東京 京都" OR "graphiti" "Go 言語"` {
		t.Errorf("the query reads %s", got)
	}
}

// The index finds a word of two letters or more wherever it stands in a run, holds no tool output, and its triggers keep it in step as
// messages change and go
func TestTheBigramIndexFindsWordsInsideRuns(t *testing.T) {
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
		tool_calls TEXT); CREATE TABLE state_meta (key TEXT PRIMARY KEY, value TEXT);`+bigramSchema); err != nil {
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
		return ids
	}
	for query, want := range map[string][]int{"일본": {1}, "선순": {1}, "京都": {3}, "東京都": {3}, "Go": {5}, "言語": {5}, "구글 OR 일본": {1, 2},
		"住んで": {3}} {
		if got := found(query); !slices.Equal(got, want) {
			t.Errorf("%q finds %v, want %v", query, got, want)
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
			t.Errorf("after the change, %q finds %v, want %v", query, got, want)
		}
	}
}
