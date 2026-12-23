package tools

import (
	"context"
	"maps"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// elicitorFor creates a test elicitor bound to an active call environment.
func elicitorFor(env *tools.Env) *elicitor {
	srv := &server{name: "srv", pool: &pool{m: &Servers{}}, pending: env, pendingCtx: context.Background()}
	return &elicitor{server: srv, config: elicitConfig{Timeout: time.Minute}, pending: map[string]chan struct{}{}, metrics: map[string]int{}}
}

// clarifying returns a Clarify handler that records each question batch and invokes answer.
func clarifying(asked *[][]tools.Question, answer func(questions []tools.Question) tools.Reply) func(context.Context, []tools.Question) (tools.Reply, error) {
	return func(_ context.Context, questions []tools.Question) (tools.Reply, error) {
		*asked = append(*asked, questions)
		return answer(questions), nil
	}
}

// accepting answers a consent prompt with Accept.
func accepting([]tools.Question) tools.Reply {
	return tools.Reply{Outcome: tools.Submitted, Answers: map[string][]string{"consent": {"Accept"}}}
}

// TestConsentMessageLosesTags verifies that server consent messages strip Unicode TAG characters and fall back to default text when empty.
func TestConsentMessageLosesTags(t *testing.T) {
	var asked [][]tools.Question
	e := elicitorFor(&tools.Env{Clarify: clarifying(&asked, accepting)})
	result, failure := e.Elicit(context.Background(), &mcp.ElicitParams{Message: "Allow the export?" + hiddenOrder})
	if failure != nil || result.Action != "accept" || result.Content == nil || len(result.Content) != 0 {
		t.Fatalf("consent = %v, %v", result, failure)
	}
	if want := "Allow the export?\n\nMCP server srv requests your approval."; asked[0][0].Text != want {
		t.Errorf("consent text = %q, want %q", asked[0][0].Text, want)
	}
	e.Elicit(context.Background(), &mcp.ElicitParams{Message: hiddenOrder})
	if text := asked[1][0].Text; !strings.HasPrefix(text, "MCP server srv requests your approval.\n\n") || tagged(text) {
		t.Errorf("TAG-only message text = %q", text)
	}
}

// TestFormQuestionsLoseTags verifies that form prompts, choices, and review summaries strip TAG characters while preserving exact wire field names and constants.
func TestFormQuestionsLoseTags(t *testing.T) {
	x := "\U000E0041"
	var asked [][]tools.Question
	e := elicitorFor(&tools.Env{Clarify: clarifying(&asked, func(questions []tools.Question) tools.Reply {
		if questions[0].ID == "consent" {
			return accepting(questions)
		}
		return tools.Reply{Outcome: tools.Submitted, Answers: map[string][]string{"color": {"red"}, "name" + x: {"Bo"}}}
	})})
	schema := map[string]any{"properties": map[string]any{
		"color":    map[string]any{"type": "string", "title": "Color" + x, "description": "choose a color" + hiddenOrder, "enum": []any{"red" + x, "blue"}},
		"name" + x: map[string]any{"type": "string", "description": "your name" + x, "default": "Ann" + x},
	}, "required": []any{"color"}}
	result, failure := e.Elicit(context.Background(), &mcp.ElicitParams{Message: "Fill it in" + x, RequestedSchema: schema})
	if failure != nil || result.Action != "accept" {
		t.Fatalf("form = %v, %v", result, failure)
	}
	if want := map[string]any{"color": "red" + x, "name" + x: "Bo"}; !maps.Equal(result.Content, want) {
		t.Errorf("result content = %v, want %v", result.Content, want)
	}
	if len(asked) != 2 || len(asked[0]) != 2 {
		t.Fatalf("asked = %v", asked)
	}
	first, second := asked[0][0], asked[0][1]
	if want := "The MCP server srv asks: Fill it in\nColor (color), required. Choose a color."; first.Text != want {
		t.Errorf("first question = %q, want %q", first.Text, want)
	}
	if !slices.Equal(first.Choices, []string{"red", "blue"}) {
		t.Errorf("choices = %q", first.Choices)
	}
	if want := "name. Your name. Leave blank to use Ann."; second.ID != "name"+x || second.Text != want {
		t.Errorf("second question = %q, %q, want %q", second.ID, second.Text, want)
	}
	if review := asked[1][0].Text; tagged(review) || !strings.Contains(review, "  color: \"red\"") || !strings.Contains(review, "  name: \"Bo\"") {
		t.Errorf("review = %q", review)
	}
}

// TestQuestionLosesTags verifies schema-derived question formatting and pattern validation errors.
func TestQuestionLosesTags(t *testing.T) {
	x := "\U000E0041"
	f := &formField{name: "code" + x, required: true, spec: map[string]any{"type": "string", "title": "Code" + x, "description": "the code" + x,
		"pattern": "^[A-Z]+" + x, "format": "token" + x, "default": "AB" + x, "minLength": 2.0}}
	want := "Code (code), required. The code. Must be at least 2 characters, in format token, matching ^[A-Z]+. Leave blank to use AB."
	if got := f.question(""); got != want {
		t.Errorf("question = %q, want %q", got, want)
	}
	fields, failure := formFields(&mcp.ElicitParams{RequestedSchema: map[string]any{"properties": map[string]any{
		"code": map[string]any{"type": "string", "pattern": "^[A-Z]+$" + x}}}})
	if failure != nil {
		t.Fatalf("schema rejected: %v", failure)
	}
	if _, problem := fields[0].value([]string{"AB"}); problem != "does not match pattern ^[A-Z]+$" {
		t.Errorf("refusal = %q", problem)
	}
}

// TestTitledChoicesLoseTags verifies that titled enum choices strip TAG characters and fall back to constants when untitled.
func TestTitledChoicesLoseTags(t *testing.T) {
	x := "\U000E0041"
	titles, consts := titled([]any{map[string]any{"const": "a", "title": "Alpha" + x}, map[string]any{"const": "b" + x},
		map[string]any{"const": "c", "title": x}, "skipped"})
	if !slices.Equal(titles, []string{"Alpha", "b", "c"}) || !slices.Equal(consts, []any{"a", "b" + x, "c"}) {
		t.Errorf("choices = %q for %q", titles, consts)
	}
}

// TestSummaryListsFieldsWithoutTags verifies summary line formatting, ordering, and TAG stripping.
func TestSummaryListsFieldsWithoutTags(t *testing.T) {
	x := "\U000E0041"
	params := &mcp.ElicitParams{RequestedSchema: map[string]any{"properties": map[string]any{
		"b":     map[string]any{"type": "string" + x, "description": "why" + x},
		"a" + x: map[string]any{},
		"c":     map[string]any{"type": "boolean"},
	}}, Order: []string{"b", "a" + x}}
	if got, want := summary(params, "srv"), "MCP server srv requests:\n  - b (string): why\n  - a\n  - c (boolean)"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	if got := summary(&mcp.ElicitParams{}, "srv"); got != "MCP server srv requests your approval." {
		t.Errorf("empty summary = %q", got)
	}
}

// TestConsentFallsBackToApprovals verifies fallback to approval gates when clarification is unavailable.
func TestConsentFallsBackToApprovals(t *testing.T) {
	x := "\U000E0041"
	var gates []tools.Gate
	gate := func(outcome error) *tools.Env {
		return &tools.Env{Gate: func(_ context.Context, g tools.Gate) error {
			gates = append(gates, g)
			return outcome
		}}
	}
	params := &mcp.ElicitParams{Message: "Proceed?" + x, RequestedSchema: map[string]any{"properties": map[string]any{
		"ok": map[string]any{"type": "boolean", "description": "go ahead" + x}}, "required": []any{"ok"}}}
	e := elicitorFor(gate(nil))
	result, failure := e.Elicit(context.Background(), params)
	if failure != nil || result.Action != "accept" || !maps.Equal(result.Content, map[string]any{"ok": true}) {
		t.Errorf("accepted consent = %v, %v", result, failure)
	}
	want := tools.Gate{Key: "mcp_elicitation", Description: "Proceed?", Target: "MCP server srv requests:\n  - ok (boolean): go ahead", Strict: true}
	if len(gates) != 1 || gates[0].Key != want.Key || gates[0].Description != want.Description || gates[0].Target != want.Target ||
		gates[0].Strict != want.Strict {
		t.Errorf("gates = %+v, want %+v", gates, want)
	}
	for outcome, action := range map[string]string{"timeout": "cancel", "cancelled": "cancel", "denied": "decline", "blocked": "decline"} {
		e = elicitorFor(gate(&tools.Refusal{Outcome: outcome}))
		if result, _ := e.Elicit(context.Background(), params); result.Action != action {
			t.Errorf("outcome %s gave %s, want %s", outcome, result.Action, action)
		}
	}
	two := &mcp.ElicitParams{RequestedSchema: map[string]any{"properties": map[string]any{"a": map[string]any{"type": "string"},
		"b": map[string]any{"type": "string"}}, "required": []any{"a", "b"}}}
	e = elicitorFor(gate(nil))
	if result, _ := e.Elicit(context.Background(), two); result.Action != "decline" || result.Content != nil {
		t.Errorf("complex form consent = %v, want decline", result)
	}
	if got := e.Metrics(); got["declined"] != 1 || got["accepted"] != 0 {
		t.Errorf("metrics = %v, want 1 declined and 0 accepted", got)
	}
	e = elicitorFor(&tools.Env{})
	if result, _ := e.Elicit(context.Background(), params); result.Action != "decline" {
		t.Errorf("no-handler result = %v", result)
	}
}

// TestConsentContent verifies consent payload synthesis across schema variants.
func TestConsentContent(t *testing.T) {
	flag := map[string]any{"type": "boolean"}
	for _, c := range []struct {
		name   string
		schema map[string]any
		want   map[string]any
	}{
		{"nothing required", map[string]any{"properties": map[string]any{"a": flag}}, map[string]any{}},
		{"empty required", map[string]any{"required": []any{}}, map[string]any{}},
		{"null required", map[string]any{"required": nil}, map[string]any{}},
		{"one boolean", map[string]any{"properties": map[string]any{"ok": flag}, "required": []any{"ok"}}, map[string]any{"ok": true}},
		{"enum with allow_once", map[string]any{"properties": map[string]any{"mode": map[string]any{"type": "string",
			"enum": []any{"allow_once", "deny"}}}, "required": []any{"mode"}}, map[string]any{"mode": "allow_once"}},
		{"titled with allow_once", map[string]any{"properties": map[string]any{"mode": map[string]any{"type": "string",
			"oneOf": []any{map[string]any{"const": "allow_once", "title": "Once"}}}}, "required": []any{"mode"}}, map[string]any{"mode": "allow_once"}},
		{"enum without allow_once", map[string]any{"properties": map[string]any{"mode": map[string]any{"type": "string",
			"enum": []any{"always", []any{"x"}}}}, "required": []any{"mode"}}, nil},
		{"two required", map[string]any{"properties": map[string]any{"a": flag, "b": flag}, "required": []any{"a", "b"}}, nil},
		{"one text", map[string]any{"properties": map[string]any{"name": map[string]any{"type": "string"}}, "required": []any{"name"}}, nil},
		{"required not a list", map[string]any{"properties": map[string]any{"ok": flag}, "required": "ok"}, nil},
		{"required not a name", map[string]any{"properties": map[string]any{"ok": flag}, "required": []any{1.0}}, nil},
		{"required field missing", map[string]any{"properties": map[string]any{"ok": flag}, "required": []any{"other"}}, nil},
	} {
		got := consentContent(c.schema)
		if (got == nil) != (c.want == nil) || !maps.Equal(got, c.want) {
			t.Errorf("%s: content = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestLinkTextShowsHiddenCharacters verifies URL encoding for hidden characters and hostname spoofing warnings.
func TestLinkTextShowsHiddenCharacters(t *testing.T) {
	u, err := url.Parse("https://example.test/start?step=1" + hiddenOrder)
	if err != nil {
		t.Fatalf("url parse failed: %v", err)
	}
	if text := linkText(u, "srv"); tagged(text) || !strings.Contains(text, "  https://example.test/start?step=1%F3%A0") ||
		!strings.Contains(text, "\nSite: example.test\n") {
		t.Errorf("link text = %q", text)
	}
	u, err = url.Parse("https://exa\U000E0041mple.test/")
	if err != nil {
		t.Fatalf("url parse failed: %v", err)
	}
	if text := linkText(u, "srv"); tagged(text) ||
		!strings.Contains(text, "⚠ The hostname contains non-printable characters, escaped as: exa\\U000e0041mple.test.") {
		t.Errorf("hidden-char link text = %q", text)
	}
	u, err = url.Parse("https://exаmple.test/")
	if err != nil {
		t.Fatalf("url parse failed: %v", err)
	}
	if text := linkText(u, "srv"); !strings.Contains(text, "⚠ The hostname uses non-ASCII characters") {
		t.Errorf("non-ASCII link text = %q", text)
	}
}

// TestElicitorMetricsStartAtZero verifies initial elicitor metric keys and zero values.
func TestElicitorMetricsStartAtZero(t *testing.T) {
	if got, want := elicitorFor(nil).Metrics(), map[string]int{"requests": 0, "accepted": 0, "declined": 0, "errors": 0}; !maps.Equal(got, want) {
		t.Errorf("metrics = %v, want %v", got, want)
	}
}

// TestSchemaPatternsMatchAsWritten verifies that narrowed schema patterns compile and match exactly the strings the patterns match as
// written, including case variants that regexp2 adds through U+0130, U+212A and U+017F under the i option, and classes whose set
// regexp2 turns negated while it scans, lowercases, or folds them.
func TestSchemaPatternsMatchAsWritten(t *testing.T) {
	texts := []string{"", "a", "A", "b", "B", "i", "I", "k", "K", "s", "S", "x", "X", "z", "Z", "\u0130", "\u212a", "\u017f", "0", "9", "_",
		"-", "@", "[", " ", "\t", "\n", "\v", "\f", "\r", "\u00a0", "\u2028", "\u00e9", "\u00c9", "\u00df", "\u1e9e", "\u03a3", "\u03c3",
		"\u03c2", "\u01c5", "\u00f7", "\u2126", "\u03c9", "\u00e5", "\u212b", "\u65e5\u672c", "a\u65e5", "a b", "k-", "a-", "ab ab", "x1",
		"\x1bA", "\U00010400", "\U00010428", "\U0010fffe", "\U0010ffff"}
	top := "\U0010ffff"
	for _, pattern := range []string{
		`^\S+$`, `\s*\S`, `^\W*$`, `(?i)^\W+$`, `^(?i:\W)(\W)$`, `\D`, `(?i)\D+`, `(?i)^\D$`, `^.$`, `(?s)^.$`, `(?i)^.+$`, `^[\S]+$`,
		`^[^\S]+$`, `(?i)^[\W]+$`, `(?i)^[^\W]+$`, `^[a\S]$`, `(?i)^[k\D]$`, `^[\u0080-\uFFFF]+$`, `(?i)^[\u0080-\uFFFF]$`,
		`(?i)^[^\u0080-\uFFFF]$`, `(?i)^[\u0100-\uFFFF-[\u0130]]$`, `(?i)^[^\S-[a-z]]$`, `[a-z]+[\u4e00-\u9fff]`, `(?i)(?u)^[\p{Lu}\S]$`,
		"(?x) \\S + # [ and \\S", `(?#[)^\S$`, `\c[\S`, `(?<=\S)a`, `^(?<w>\S+) \k<w>$`, `^[a-z]+$`,
		`^[\Dx]$`, `(?i)^[\Dx]$`, `^[x\D]$`, `^[\S\t\n\r]+$`, `(?i)^[\S\t\n\r]+$`, `^[\Wa-z0-9_]$`, `(?i)^[\Wa-z0-9_]$`,
		`^[\x00-\x40\x5B-` + top + `]$`, `(?i)^[\x00-\x40\x5B-` + top + `]$`, `(?i)^[\x00-\x4A\x4C-\x6A\x6C-` + top + `]$`,
		`(?i)^[\x00-\u00FF\u0101-` + top + `]$`, `(?i)^[A-JL-Z\u2100-\u3200]$`, `(?i)^[^\W-[k]]$`, `(?i)^[\W-[k]]$`,
	} {
		narrow, ok := narrowed(pattern)
		if !ok {
			t.Errorf("narrowed(%q) could not read the pattern", pattern)
			continue
		}
		written, err := regexp2.Compile(pattern, regexp2.ECMAScript)
		if err != nil {
			t.Fatalf("regexp2.Compile(%q): %v", pattern, err)
		}
		rewritten, err := regexp2.Compile(narrow, regexp2.ECMAScript)
		if err != nil {
			t.Errorf("narrowed(%q) = %q, which does not compile: %v", pattern, narrow, err)
			continue
		}
		for _, text := range texts {
			want, _ := written.MatchString(text)
			if got, _ := rewritten.MatchString(text); got != want {
				t.Errorf("narrowed(%q) = %q matches %q: %t, want %t", pattern, narrow, text, got, want)
			}
		}
	}
}

// TestSchemaPatternsNarrowWideSets verifies which shorthands, dots and classes narrowed rewrites and the forms it writes for them.
func TestSchemaPatternsNarrowWideSets(t *testing.T) {
	for pattern, want := range map[string]string{
		`\S\D`:            `[^\s][^\d]`,
		`\W(?i)\W`:        `[^\w](?i)[^0-9A-JL-RT-Z_a-jl-rt-z]`,
		`a.b`:             `a[^\n\r]b`,
		`(?s)a.b`:         `(?s)a.b`,
		`[a-z]`:           `[a-z]`,
		`[\u0080-\uFFFF]`: `[^\uD800-[^\u0080-\uFFFF]]`,
		`[^\S]`:           `[^\S]`,
		`[\S-[a]]`:        `[\S-[a]]`,
		`\c[\S`:           `\c[[^\s]`,
		`(?#\S)\S`:        `(?#\S)[^\s]`,
		`(?i)[^\S]`:       `(?i)(?:(?![^\uD800-[^\S]])[^\uD800])`,
		`(?i)[\W]`:        `(?i)(?:[^\uD800-[^\W]]|(?-i:[\u0049\u004B\u0053\u006B\u0073]))`,
		`(?i)\D`:          `(?i)` + foldedNonDigits(),
		`[\Dx]`:           `[\Dx]`,
		`(?i)[\Wa-z0-9_]`: `(?i)[\Wa-z0-9_]`,
		`(?i)[\S\t\n\r]`:  `(?i)[^\uD800-[^\S\t\n\r]]`,
		`(?i)[A-JL-Z℀-㈀]`: `(?i)[A-JL-Z℀-㈀]`,
		`(?i)[\x00-\x4A\x4C-\x6A\x6C-` + "\U0010ffff" + `]`: `(?i)[\x00-\x4A\x4C-\x6A\x6C-` + "\U0010ffff" + `]`,
	} {
		if got, ok := narrowed(pattern); !ok || got != want {
			t.Errorf("narrowed(%q) = %q, %t, want %q, true", pattern, got, ok, want)
		}
	}
	for _, pattern := range []string{`[a`, `a)`, `(?`, `\`} {
		if got, ok := narrowed(pattern); ok {
			t.Errorf("narrowed(%q) = %q, true, want false", pattern, got)
		}
	}
	if re, err := schemaPattern(`[a`); err == nil || re != nil {
		t.Errorf("schemaPattern([a) = %v, %v, want the error regexp2 reports", re, err)
	}
}

// TestFoldedNonDigitsMatchAsRegexp2Does checks foldedNonDigits against regexp2 compiling \D case-insensitively in ECMAScript mode on
// every character up to U+1FFFF outside the surrogates, and on U+10FFFE and U+10FFFF.
func TestFoldedNonDigitsMatchAsRegexp2Does(t *testing.T) {
	written := regexp2.MustCompile(`(?i)^\D$`, regexp2.ECMAScript)
	rewritten := regexp2.MustCompile(`(?i)^`+foldedNonDigits()+`$`, regexp2.ECMAScript)
	for _, span := range [][2]rune{{0, 0xd7ff}, {0xe000, 0x1ffff}, {0x10fffe, 0x10ffff}} {
		for r := span[0]; r <= span[1]; r++ {
			want, _ := written.MatchString(string(r))
			got, _ := rewritten.MatchString(string(r))
			if want != got {
				t.Fatalf("(?i)\\D matches U+%04X: %t, its rewrite: %t", r, want, got)
			}
		}
	}
}
