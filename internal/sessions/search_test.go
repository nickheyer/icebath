package sessions

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// TestSanitize checks the cleaning every search route reads: the special characters, the percent rule, stars, operators at the ends,
// joined words and kept phrases, with the cases upstream's sanitizer tests pin
func TestSanitize(t *testing.T) {
	for _, c := range []struct{ query, want string }{
		{"hello world", "hello world"},
		{`"exact phrase"`, `"exact phrase"`},
		{"my-app.config.ts", `"my-app.config.ts"`},
		{"chat-send", `"chat-send"`},
		{"P2.2", `"P2.2"`},
		{"gate*", "gate*"},
		{"it's", "it s"},
		{"gateway/run.py", `gateway "run.py"`},
		{"user@host", "user host"},
		{"a,b", "a b"},
		{"why?", "why"},
		{"e=mc2", "e mc2"},
		{"a;b a!b a&b a|b x~y", "a b a b a b a b x y"},
		{"#tag $dollar [bracket] <tag>", "tag  dollar  bracket   tag"},
		{`C:\path\file`, "C  path file"},
		{"50%", "50"},
		{"完成50%", "完成50%"},
		{`say "hi`, "say  hi"},
		{`"a-b" c-d`, `"a-b" "c-d"`},
		{`"x" and "y"`, `"x" and "y"`},
		{"**foo bar**", "foo bar*"},
		{"a *b", "a b"},
		{"AND foo", "foo"},
		{"or foo", "foo"},
		{"ORANGE juice", "ORANGE juice"},
		{"NOT-x", "-x"},
		{"foo AND", "foo"},
		{"foo or", "foo"},
		{"fooAND", "fooAND"},
		{"AND OR", "OR"},
		{"AND foo OR", "foo"},
		{"\x1cOR foo", "foo"},
		{"foo\u3000AND", "foo"},
		{"café-bar", `"café-bar"`},
		{"a_b", `"a_b"`},
		{"a_", "a_"},
		{"___a", `"___a"`},
		{"a.-b-c", `a.-"b-c"`},
		{"foo.bar.", `"foo.bar".`},
		{"", ""},
		{"   ", ""},
		{`"" -`, `"" -`},
	} {
		if got := Sanitize(c.query); got != c.want {
			t.Errorf("Sanitize(%q) = %q, want %q", c.query, got, c.want)
		}
	}
}

// TestSanitizeCutsAtTheQueryLimit checks that only the first MaxSearchQuery characters are read, counted as characters and not bytes
func TestSanitizeCutsAtTheQueryLimit(t *testing.T) {
	got := Sanitize(strings.Repeat("é", MaxSearchQuery+500))
	if n := utf8.RuneCountInString(got); n != MaxSearchQuery {
		t.Fatalf("Sanitize kept %d characters, want %d", n, MaxSearchQuery)
	}
}

// TestAnyTerm checks the any term retry with upstream's vectors: implicit AND and explicit AND become OR, a quoted phrase is one unit, and
// one unit or an explicit OR or NOT gives no retry
func TestAnyTerm(t *testing.T) {
	for _, c := range []struct {
		query, want string
		ok          bool
	}{
		{"sarah standup scheduled", "sarah OR standup OR scheduled", true},
		{"alpha AND beta", "alpha OR beta", true},
		{`"docker networking" tls`, `"docker networking" OR tls`, true},
		{"my-app.config.ts tls", `"my-app.config.ts" OR tls`, true},
		{"standup", "", false},
		{`"docker networking"`, "", false},
		{"alpha OR beta", "", false},
		{"python NOT java", "", false},
		{"alpha or beta", "", false},
		{"", "", false},
	} {
		got, ok := AnyTerm(c.query)
		if got != c.want || ok != c.ok {
			t.Errorf("AnyTerm(%q) = %q, %v, want %q, %v", c.query, got, ok, c.want, c.ok)
		}
	}
}

// TestQueryTokens checks that a quoted phrase with text between its quotes is one token, that any other run up to whitespace is one
// token, and that Unicode whitespace splits tokens
func TestQueryTokens(t *testing.T) {
	for _, c := range []struct {
		query string
		want  []string
	}{
		{`a "b c" d""e "x`, []string{"a", `"b c"`, `d""e`, `"x`}},
		{`"" b`, []string{`""`, "b"}},
		{"甲\u3000乙\x1f丙", []string{"甲", "乙", "丙"}},
		{"  ", nil},
	} {
		if got := QueryTokens(c.query); !slices.Equal(got, c.want) {
			t.Errorf("QueryTokens(%q) = %q, want %q", c.query, got, c.want)
		}
	}
	if got := QueryWords("a\u3000b\x1cc  d"); !slices.Equal(got, []string{"a", "b", "c", "d"}) {
		t.Errorf("QueryWords split into %q", got)
	}
}

// TestIsCJK checks the CJK ranges at their ends and outside them
func TestIsCJK(t *testing.T) {
	for _, r := range []rune{'中', 0x4E00, 0x9FFF, 0x3400, 0x20000, 0x2A6DF, 0x3000, 'あ', 'ア', '가', 0xD7AF} {
		if !IsCJK(r) {
			t.Errorf("IsCJK(%U) = false", r)
		}
	}
	for _, r := range []rune{'a', 'é', 0x4DC0, 0x2A6E0, 0xD7B0, 0x2FFF} {
		if IsCJK(r) {
			t.Errorf("IsCJK(%U) = true", r)
		}
	}
}

// TestSearchProjection checks that the named fields come back in hit order without repeats, that no names keep every field, and that an
// unknown name refuses the request with invalid_params listing the unknown names in order
func TestSearchProjection(t *testing.T) {
	if got, err := SearchProjection(nil); got != nil || err != nil {
		t.Fatalf("SearchProjection(nil) = %q, %v", got, err)
	}
	got, err := SearchProjection([]string{"context", "model", "id", "model"})
	if err != nil || !slices.Equal(got, []string{"id", "model", "context"}) {
		t.Fatalf("SearchProjection = %q, %v", got, err)
	}
	if every, err := SearchProjection(HitFields()); err != nil || !slices.Equal(every, HitFields()) {
		t.Fatalf("SearchProjection(HitFields()) = %q, %v", every, err)
	}
	_, err = SearchProjection([]string{"id", "timestamp", "bogus", "bogus"})
	refusal, ok := fault.Refused(err)
	if !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "fields" ||
		refusal.Detail != "unknown hit fields: bogus, timestamp" {
		t.Fatalf("SearchProjection with unknown names = %v, %+v", err, refusal)
	}
	if !errors.Is(err, fault.ErrRefusal) {
		t.Fatalf("the refusal %v is not a fault.ErrRefusal", err)
	}
}

// TestSearchContext checks that named fields decide whether context is read, and the context switch decides otherwise
func TestSearchContext(t *testing.T) {
	for _, c := range []struct {
		request *sessionsv1.SearchRequest
		want    bool
	}{
		{&sessionsv1.SearchRequest{}, false},
		{&sessionsv1.SearchRequest{Context: true}, true},
		{&sessionsv1.SearchRequest{Context: true, Fields: []string{"id"}}, false},
		{&sessionsv1.SearchRequest{Fields: []string{"id", "context"}}, true},
		{nil, false},
	} {
		if got := SearchContext(c.request); got != c.want {
			t.Errorf("SearchContext(%v) = %v, want %v", c.request, got, c.want)
		}
	}
}

// TestSearchPage checks the default limit, every hit for a negative limit or the unlimited switch, and a negative offset read as zero
func TestSearchPage(t *testing.T) {
	for _, c := range []struct {
		request       *sessionsv1.SearchRequest
		limit, offset int
	}{
		{&sessionsv1.SearchRequest{}, DefaultSearchLimit, 0},
		{&sessionsv1.SearchRequest{Limit: 5, Offset: -3}, 5, 0},
		{&sessionsv1.SearchRequest{Limit: 7, Offset: 4}, 7, 4},
		{&sessionsv1.SearchRequest{Limit: -1}, -1, 0},
		{&sessionsv1.SearchRequest{Limit: 5, Unlimited: true}, -1, 0},
	} {
		if limit, offset := SearchPage(c.request); limit != c.limit || offset != c.offset {
			t.Errorf("SearchPage(%v) = %d, %d, want %d, %d", c.request, limit, offset, c.limit, c.offset)
		}
	}
}

// TestNeighbour checks that a context row keeps its role and the first NeighbourChars characters of its text
func TestNeighbour(t *testing.T) {
	row := Neighbour(sessionsv1.Role_ROLE_TOOL, strings.Repeat("é", NeighbourChars+50))
	if row.GetRole() != sessionsv1.Role_ROLE_TOOL || utf8.RuneCountInString(row.GetText()) != NeighbourChars {
		t.Fatalf("Neighbour gave role %v and %d characters", row.GetRole(), utf8.RuneCountInString(row.GetText()))
	}
	if short := Neighbour(sessionsv1.Role_ROLE_USER, "hi"); short.GetText() != "hi" {
		t.Fatalf("Neighbour cut a short text to %q", short.GetText())
	}
}

// TestRebuildProgress checks that no positive total means no pending rebuild, that indexed is kept as read, and that the percent is
// truncated toward zero and 100 at most
func TestRebuildProgress(t *testing.T) {
	for _, total := range []int64{0, -1} {
		if got := RebuildProgress(5, total); got != nil {
			t.Errorf("RebuildProgress(5, %d) = %v, want nil", total, got)
		}
	}
	for _, c := range []struct {
		indexed, total int64
		percent        int32
	}{
		{50, 200, 25}, {1, 3, 33}, {300, 200, 100}, {0, 10, 0}, {-5, 3, -166},
	} {
		got := RebuildProgress(c.indexed, c.total)
		if got.GetIndexed() != c.indexed || got.GetTotal() != c.total || got.GetPercent() != c.percent {
			t.Errorf("RebuildProgress(%d, %d) = %v, want percent %d", c.indexed, c.total, got, c.percent)
		}
	}
}
