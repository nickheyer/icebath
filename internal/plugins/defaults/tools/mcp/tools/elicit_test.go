package tools

import (
	"context"
	"maps"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// elicitorFor returns an elicitor for the server srv while a call runs on it in a session with the environment given
func elicitorFor(env *tools.Env) *elicitor {
	srv := &server{name: "srv", pool: &pool{m: &Manager{}}, pending: env, pendingCtx: context.Background()}
	return &elicitor{server: srv, config: elicitConfig{Timeout: time.Minute}, pending: map[string]chan struct{}{}, metrics: map[string]int{}}
}

// clarifying returns a Clarify that keeps every set of questions it gets and answers each set with answer
func clarifying(asked *[][]tools.Question, answer func(questions []tools.Question) tools.Reply) func(context.Context, []tools.Question) (tools.Reply, error) {
	return func(_ context.Context, questions []tools.Question) (tools.Reply, error) {
		*asked = append(*asked, questions)
		return answer(questions), nil
	}
}

// accepting answers a consent with Accept
func accepting([]tools.Question) tools.Reply {
	return tools.Reply{Outcome: tools.Submitted, Answers: map[string][]string{"consent": {"Accept"}}}
}

// TestConsentMessageLosesTags pins upstream ElicitationHandler.__call__: the message a server sends loses its Unicode TAG characters
// before the user reads it, and a message of nothing but TAG characters gives the default text.
func TestConsentMessageLosesTags(t *testing.T) {
	var asked [][]tools.Question
	e := elicitorFor(&tools.Env{Clarify: clarifying(&asked, accepting)})
	result, failure := e.Elicit(context.Background(), &mcp.ElicitParams{Message: "Allow the export?" + hiddenOrder})
	if failure != nil || result.Action != "accept" || result.Content == nil || len(result.Content) != 0 {
		t.Fatalf("the consent ends with %v, %v", result, failure)
	}
	if want := "Allow the export?\n\nThe MCP server srv asks for your approval."; asked[0][0].Text != want {
		t.Errorf("the consent reads %q, want %q", asked[0][0].Text, want)
	}
	e.Elicit(context.Background(), &mcp.ElicitParams{Message: hiddenOrder})
	if text := asked[1][0].Text; !strings.HasPrefix(text, "The MCP server srv asks for your approval.\n\n") || tagged(text) {
		t.Errorf("a message of TAG characters reads %q", text)
	}
}

// TestFormQuestionsLoseTags checks a form end to end: every question, choice and review line loses its Unicode TAG characters, and the
// field names and constants the server gets back stay exact.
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
		t.Fatalf("the form ends with %v, %v", result, failure)
	}
	if want := map[string]any{"color": "red" + x, "name" + x: "Bo"}; !maps.Equal(result.Content, want) {
		t.Errorf("the server gets %v, want %v", result.Content, want)
	}
	if len(asked) != 2 || len(asked[0]) != 2 {
		t.Fatalf("the questions asked are %v", asked)
	}
	first, second := asked[0][0], asked[0][1]
	if want := "The MCP server srv asks: Fill it in\nColor, the field color, which is needed. Choose a color."; first.Text != want {
		t.Errorf("the first question reads %q, want %q", first.Text, want)
	}
	if !slices.Equal(first.Choices, []string{"red", "blue"}) {
		t.Errorf("the choices are %q", first.Choices)
	}
	if want := "name. Your name. Skip it to use Ann."; second.ID != "name"+x || second.Text != want {
		t.Errorf("the second question is %q, %q, want %q", second.ID, second.Text, want)
	}
	if review := asked[1][0].Text; tagged(review) || !strings.Contains(review, "  color: \"red\"") || !strings.Contains(review, "  name: \"Bo\"") {
		t.Errorf("the review reads %q", review)
	}
}

// TestQuestionLosesTags checks the question parts that come from the schema, and how an answer that misses a pattern is refused.
func TestQuestionLosesTags(t *testing.T) {
	x := "\U000E0041"
	f := &formField{name: "code" + x, required: true, spec: map[string]any{"type": "string", "title": "Code" + x, "description": "the code" + x,
		"pattern": "^[A-Z]+" + x, "format": "token" + x, "default": "AB" + x, "minLength": 2.0}}
	want := "Code, the field code, which is needed. The code. It must be at least 2 characters, in the format token, matching ^[A-Z]+. Skip it to use AB."
	if got := f.question(""); got != want {
		t.Errorf("the question reads %q, want %q", got, want)
	}
	fields, failure := formFields(&mcp.ElicitParams{RequestedSchema: map[string]any{"properties": map[string]any{
		"code": map[string]any{"type": "string", "pattern": "^[A-Z]+$" + x}}}})
	if failure != nil {
		t.Fatalf("the schema was refused: %v", failure)
	}
	if _, problem := fields[0].value([]string{"AB"}); problem != "it does not match the pattern ^[A-Z]+$" {
		t.Errorf("the refusal reads %q", problem)
	}
}

// TestTitledChoicesLoseTags checks that a titled enum shows its titles without TAG characters, an option with no title or an invisible
// one shows its constant, and every constant stays exact.
func TestTitledChoicesLoseTags(t *testing.T) {
	x := "\U000E0041"
	titles, consts := titled([]any{map[string]any{"const": "a", "title": "Alpha" + x}, map[string]any{"const": "b" + x},
		map[string]any{"const": "c", "title": x}, "skipped"})
	if !slices.Equal(titles, []string{"Alpha", "b", "c"}) || !slices.Equal(consts, []any{"a", "b" + x, "c"}) {
		t.Errorf("the choices are %q for %q", titles, consts)
	}
}

// TestSummaryListsFieldsWithoutTags pins upstream _format_elicitation_schema_summary: one line for each field with its name, its type
// and its description, without TAG characters, in the order the server wrote.
func TestSummaryListsFieldsWithoutTags(t *testing.T) {
	x := "\U000E0041"
	params := &mcp.ElicitParams{RequestedSchema: map[string]any{"properties": map[string]any{
		"b":     map[string]any{"type": "string" + x, "description": "why" + x},
		"a" + x: map[string]any{},
		"c":     map[string]any{"type": "boolean"},
	}}, Order: []string{"b", "a" + x}}
	if got, want := summary(params, "srv"), "The MCP server srv asks for:\n  - b (string): why\n  - a\n  - c (boolean)"; got != want {
		t.Errorf("the summary reads %q, want %q", got, want)
	}
	if got := summary(&mcp.ElicitParams{}, "srv"); got != "The MCP server srv asks for your approval." {
		t.Errorf("the summary for no fields reads %q", got)
	}
}

// TestConsentFallsBackToApprovals pins upstream ElicitationHandler._ask without a form asker: the consent goes to the approvals with the
// fields listed, an accepted consent sends the content a consent can give, and a form that needs real input is declined.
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
		t.Errorf("the accepted consent ends with %v, %v", result, failure)
	}
	want := tools.Gate{Key: "mcp_elicitation", Description: "Proceed?", Target: "The MCP server srv asks for:\n  - ok (boolean): go ahead", Strict: true}
	if len(gates) != 1 || gates[0].Key != want.Key || gates[0].Description != want.Description || gates[0].Target != want.Target ||
		gates[0].Strict != want.Strict {
		t.Errorf("the approvals were asked %+v, want %+v", gates, want)
	}
	for outcome, action := range map[string]string{"timeout": "cancel", "cancelled": "cancel", "denied": "decline", "blocked": "decline"} {
		e = elicitorFor(gate(&tools.Refusal{Outcome: outcome}))
		if result, _ := e.Elicit(context.Background(), params); result.Action != action {
			t.Errorf("a consent ending %s gives %s, want %s", outcome, result.Action, action)
		}
	}
	two := &mcp.ElicitParams{RequestedSchema: map[string]any{"properties": map[string]any{"a": map[string]any{"type": "string"},
		"b": map[string]any{"type": "string"}}, "required": []any{"a", "b"}}}
	e = elicitorFor(gate(nil))
	if result, _ := e.Elicit(context.Background(), two); result.Action != "decline" || result.Content != nil {
		t.Errorf("an accepted consent for real form input gives %v", result)
	}
	if got := e.Metrics(); got["declined"] != 1 || got["accepted"] != 0 {
		t.Errorf("the metrics are %v, want one declined and none accepted", got)
	}
	e = elicitorFor(&tools.Env{})
	if result, _ := e.Elicit(context.Background(), params); result.Action != "decline" {
		t.Errorf("a session where no one can be asked gives %v", result)
	}
}

// TestConsentContent pins upstream _accepted_consent_content.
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
			t.Errorf("%s: the content is %v, want %v", c.name, got, c.want)
		}
	}
}

// TestLinkTextShowsHiddenCharacters checks that a link shows every hidden character encoded, that a site name with hidden characters
// shows them as escapes with a warning, and that a site name in another alphabet still earns its own warning.
func TestLinkTextShowsHiddenCharacters(t *testing.T) {
	u, err := url.Parse("https://example.test/start?step=1" + hiddenOrder)
	if err != nil {
		t.Fatalf("the link does not parse: %v", err)
	}
	if text := linkText(u, "srv"); tagged(text) || !strings.Contains(text, "  https://example.test/start?step=1%F3%A0") ||
		!strings.Contains(text, "\nSite: example.test\n") {
		t.Errorf("the link reads %q", text)
	}
	u, err = url.Parse("https://exa\U000E0041mple.test/")
	if err != nil {
		t.Fatalf("the link does not parse: %v", err)
	}
	if text := linkText(u, "srv"); tagged(text) ||
		!strings.Contains(text, "⚠ The site name has characters that do not show, written here as escapes: exa\\U000e0041mple.test.") {
		t.Errorf("the link with a hidden character in its site name reads %q", text)
	}
	u, err = url.Parse("https://exаmple.test/")
	if err != nil {
		t.Fatalf("the link does not parse: %v", err)
	}
	if text := linkText(u, "srv"); !strings.Contains(text, "⚠ The site name uses letters from other alphabets.") {
		t.Errorf("the link in another alphabet reads %q", text)
	}
}

// TestElicitorMetricsStartAtZero checks the metrics a server status shows before any request, the keys upstream starts with.
func TestElicitorMetricsStartAtZero(t *testing.T) {
	if got, want := elicitorFor(nil).Metrics(), map[string]int{"requests": 0, "accepted": 0, "declined": 0, "errors": 0}; !maps.Equal(got, want) {
		t.Errorf("the metrics are %v, want %v", got, want)
	}
}
