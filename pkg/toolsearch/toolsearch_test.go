package toolsearch

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestPorter2Stemmer(t *testing.T) {
	for word, want := range map[string]string{
		"issues": "issu", "running": "run", "generously": "generous", "agreed": "agre", "caresses": "caress", "ponies": "poni",
		"ties": "tie", "cats": "cat", "conditional": "condit", "hopping": "hop", "fizzed": "fizz", "relational": "relat",
		"skies": "sky", "news": "news", "happily": "happili", "cry": "cri", "say": "say", "rational": "ration",
	} {
		if got := Stem(word); got != want {
			t.Errorf("%s stems to %s, want %s", word, got, want)
		}
	}
}

// entry builds a test Entry with MCP source metadata.
func entry(name, description string, parameters ...string) Entry {
	return Entry{Name: name, Description: description, Source: SourceMCP, SourceName: "mcp-test", Parameters: parameters}
}

func named(entries []Entry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Name
	}
	return out
}

func found(entries []Entry, name string) bool {
	for _, e := range entries {
		if e.Name == name {
			return true
		}
	}
	return false
}

func TestRetrieval(t *testing.T) {
	catalog := NewCatalog([]Entry{
		entry("github_create_issue", "Open a new issue in a GitHub repository", "title", "body"),
		entry("github_search_repos", "Search GitHub for matching repositories", "query"),
		entry("slack_send_message", "Post a message into a Slack channel", "channel", "text"),
		entry("calendar_create_event", "Add an event to the user's calendar", "title", "start"),
	})
	if hits := catalog.Search("create github issue", 5); len(hits) == 0 || hits[0].Name != "github_create_issue" {
		t.Fatalf("create github issue finds %v", named(hits))
	}
	if hits := catalog.Search("github", 1); len(hits) != 1 {
		t.Fatalf("limit=1 returned %v", named(hits))
	}
	if hits := catalog.Search("issues", 5); len(hits) == 0 || hits[0].Name != "github_create_issue" {
		t.Fatalf("stemmed query 'issues' returned %v", named(hits))
	}
	if hits := catalog.Search("zebra", 5); len(hits) != 0 {
		t.Fatalf("unmatched query returned %v", named(hits))
	}
}

func TestRelevanceFloor(t *testing.T) {
	catalog := NewCatalog([]Entry{
		entry("github_rerun_failed_workflow_run_jobs", "Re-run failed jobs in a workflow run", "run_id"),
		entry("github_create_issue", "Open a new issue in a GitHub repository", "title", "body"),
		entry("github_list_issues", "List issues in a repository", "repo"),
		entry("slack_send_message", "Post a message into a Slack channel", "channel", "text"),
		entry("gist_save_snippet", "Save a shell command snippet as a gist", "content"),
		entry("codeql_scan", "Scan code for vulnerabilities and execute analysis", "repo"),
	})
	if hits := catalog.Search("run shell command execute code", 5); len(hits) != 0 {
		t.Fatalf("scattered multi-tool query returned %v", named(hits))
	}
	if !found(catalog.Search("list issues", 5), "github_list_issues") {
		t.Fatal("short query missed github_list_issues")
	}
	if !found(catalog.Search("send message", 5), "slack_send_message") {
		t.Fatal("short query missed slack_send_message")
	}
	hits := catalog.Search("create issue github repository title", 5)
	if len(hits) == 0 || hits[0].Name != "github_create_issue" || found(hits, "github_rerun_failed_workflow_run_jobs") {
		t.Fatalf("long query returned %v", named(hits))
	}
	if hits := catalog.Search("github_create_issue", 5); len(hits) == 0 || hits[0].Name != "github_create_issue" {
		t.Fatalf("exact name query returned %v", named(hits))
	}
}

func TestLabelIsSearched(t *testing.T) {
	catalog := NewCatalog([]Entry{{Name: "mcp__acme__create", Description: "Make a record", Label: "acme"},
		{Name: "mcp__other__create", Description: "Make a record", Label: "other"}})
	if hits := catalog.Search("acme record", 5); len(hits) != 1 || hits[0].Name != "mcp__acme__create" {
		t.Fatalf("label query returned %v", named(hits))
	}
	if hits := catalog.Search("mcp", 5); len(hits) != 0 {
		t.Fatalf("mcp prefix query returned %v", named(hits))
	}
}

func listed(name, description string) Listed {
	return Listed{Name: name, Summary: Short(description, SummaryChars)}
}

func TestListingLayout(t *testing.T) {
	huge := Group{Label: "layouthuge"}
	for i := range 800 {
		huge.Tools = append(huge.Tools, listed(fmt.Sprintf("layouthuge_op_%04d", i), "Do a huge-server thing."))
	}
	small := Group{Label: "layoutsmall", Tools: []Listed{listed("layoutsmall_render", "Render the current scene to a file."),
		listed("layoutsmall_inspect", "Summarize the objects in the scene.")}}
	text, form := Listing([]Group{huge, small}, nil, 1000, nil, false)
	if form != Mixed || !strings.Contains(text, "layouthuge (800 tools, names not listed") || strings.Contains(text, "layouthuge_op_0000") {
		t.Fatalf("form %s\n%s", form, text)
	}
	if !strings.Contains("\n"+text+"\n", "\n- layoutsmall_render: Render the current scene to a file.\n") {
		t.Fatalf("small server missing descriptions:\n%s", text)
	}
	pair := Group{Label: "layoutpair", Tools: []Listed{listed("layoutpair_b", "Second paired tool."), listed("layoutpair_a", "First paired tool.")}}
	solo := Group{Label: "layoutsolo", Tools: []Listed{listed("layoutsolo_only", "The only solo tool.")}}
	text, form = Listing([]Group{pair, solo}, nil, 4000, nil, false)
	want := "- layoutsolo_only: The only solo tool.|layoutpair tools (2):|- layoutpair_a: First paired tool.|- layoutpair_b: Second paired tool."
	if lines := strings.Split(text, "\n"); form != Full || strings.Join(lines[1:], "|") != want {
		t.Fatalf("form %s\n%s", form, text)
	}
	hidden := []Hidden{{Name: "down", Tools: 3, Reason: "The down server is not connected."}}
	if text, _ := Listing(nil, hidden, 4000, nil, false); !strings.Contains(text, "down (3 tools unavailable: The down server is not connected.)") {
		t.Fatalf("hidden server missing from listing:\n%s", text)
	}
	if text, form := Listing([]Group{huge}, nil, 5, nil, false); form != None || text != "" {
		t.Fatalf("oversized listing returned form %s:\n%s", form, text)
	}
	if text, form := Listing([]Group{huge}, nil, 5, nil, true); form != Groups || !strings.Contains(text, "layouthuge (800 tools") {
		t.Fatalf("always=true listing returned form %s:\n%s", form, text)
	}
}

func TestShort(t *testing.T) {
	if got := Short("Opens a page, e.g. the docs. Then more.", 80); got != "Opens a page, e.g. the docs." {
		t.Fatalf("e.g. broke sentence detection: %q", got)
	}
	if got := Short("Visit example.com/path for details. Next.", 80); got != "Visit example.com/path for details." {
		t.Fatalf("domain dot broke sentence detection: %q", got)
	}
	if got := Short(strings.Repeat("word ", 40), 80); !strings.HasSuffix(got, "...") || len([]rune(got)) > 83 {
		t.Fatalf("truncated description = %q", got)
	}
}

func TestEstimate(t *testing.T) {
	if Estimate(strings.Repeat("x", 4000)) <= Estimate("x") || Estimate("abcde") != 2 {
		t.Fatal("Estimate did not scale with text length")
	}
}

// refused unmarshals a JSON refusal message from Validate.
func refused(t *testing.T, text string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("%q is not a JSON object: %v", text, err)
	}
	return out
}

func object(properties map[string]any, required ...string) map[string]any {
	list := make([]any, len(required))
	for i, name := range required {
		list[i] = name
	}
	return map[string]any{"type": "object", "properties": properties, "required": list}
}

func TestValidate(t *testing.T) {
	docs := object(map[string]any{"document_id": map[string]any{"type": "string", "description": "Doc id"},
		"format": map[string]any{"type": "string"}}, "document_id")
	got := refused(t, Validate("mcp_probe_docs_get", docs, map[string]any{}))
	if !strings.Contains(got["error"].(string), "document_id") || got["path"] != "arguments" || got["constraint"] != "required" {
		t.Fatalf("missing required argument: %v", got)
	}
	if required := got["parameters"].(map[string]any)["required"].([]any); required[0] != "document_id" {
		t.Fatalf("parameters not echoed: %v", got)
	}
	if text := Validate("mcp_probe_docs_get", docs, map[string]any{"document_id": "abc"}); text != "" {
		t.Fatalf("valid call refused: %s", text)
	}
	if text := Validate("mcp_probe_docs_get", nil, map[string]any{}); text != "" {
		t.Fatalf("nil parameters refused: %s", text)
	}
	enum := object(map[string]any{"priority": map[string]any{"type": "string", "enum": []any{"low", "high"}}}, "priority")
	if got := refused(t, Validate("mcp_probe_enum", enum, map[string]any{"priority": "urgent"})); got["path"] != "arguments.priority" ||
		got["constraint"] != "enum" {
		t.Fatalf("enum: %v", got)
	}
	nested := object(map[string]any{"options": map[string]any{"type": "object", "properties": map[string]any{"count": map[string]any{"type": "integer"}},
		"required": []any{"count"}, "additionalProperties": false}}, "options")
	for _, c := range []struct {
		args             map[string]any
		path, constraint string
	}{
		{map[string]any{"options": map[string]any{"count": "not-an-integer"}}, "arguments.options.count", "type"},
		{map[string]any{"options": map[string]any{}}, "arguments.options", "required"},
		{map[string]any{"options": map[string]any{"count": 1.0, "extra": true}}, "arguments.options", "additionalProperties"},
	} {
		if got := refused(t, Validate("mcp_probe_nested", nested, c.args)); got["path"] != c.path || got["constraint"] != c.constraint {
			t.Fatalf("nested %v: %v", c.args, got)
		}
	}
	list := object(map[string]any{"items": map[string]any{"type": "array", "items": map[string]any{"type": "integer"}}}, "items")
	if got := refused(t, Validate("mcp_probe_list", list, map[string]any{"items": []any{1.0, "two"}})); got["path"] != "arguments.items[1]" {
		t.Fatalf("array item validation: %v", got)
	}
	nullable := object(map[string]any{"value": map[string]any{"type": "string", "nullable": true}}, "value")
	if text := Validate("mcp_probe_nullable", nullable, map[string]any{"value": nil}); text != "" {
		t.Fatalf("nullable refuses null: %s", text)
	}
	literal := map[string]any{"nullable": true, "$ref": "literal-not-a-schema"}
	enumLiteral := object(map[string]any{"value": map[string]any{"enum": []any{literal}}}, "value")
	if text := Validate("mcp_probe_literal", enumLiteral, map[string]any{"value": literal}); text != "" {
		t.Fatalf("literal enum object treated as schema: %s", text)
	}
	malformed := object(map[string]any{"value": map[string]any{"type": "not-a-json-schema-type"}})
	if text := Validate("mcp_probe_malformed", malformed, map[string]any{"value": "kept"}); text != "" {
		t.Fatalf("malformed schema refused: %s", text)
	}
	external := object(map[string]any{"payload": map[string]any{"$ref": "https://example.invalid/schema.json"}})
	if text := Validate("mcp_probe_external", external, map[string]any{"payload": map[string]any{"anything": true}}); text != "" {
		t.Fatalf("external $ref schema refused: %s", text)
	}
	formatted := object(map[string]any{"when": map[string]any{"type": "string", "format": "date-time"}}, "when")
	formatted["$schema"] = "http://json-schema.org/draft-07/schema#"
	if text := Validate("mcp_probe_format", formatted, map[string]any{"when": "tomorrow"}); text != "" {
		t.Fatalf("format constraint unexpectedly enforced: %s", text)
	}

	anyOf := object(map[string]any{
		"x": map[string]any{
			"anyOf": []any{
				map[string]any{"type": "string"},
				map[string]any{
					"type":       "object",
					"properties": map[string]any{"b": map[string]any{"type": "integer"}},
				},
			},
		},
	}, "x")
	if got := refused(t, Validate("mcp_probe_anyof", anyOf, map[string]any{"x": map[string]any{"b": "y"}})); got["path"] != "arguments.x.b" ||
		got["constraint"] != "type" {
		t.Fatalf("anyOf deeper branch mismatch: %v", got)
	}
	if got := refused(t, Validate("mcp_probe_anyof", anyOf, map[string]any{"x": 5})); got["path"] != "arguments.x" ||
		got["constraint"] != "anyOf" {
		t.Fatalf("anyOf tied branch mismatch: %v", got)
	}
	withReq := object(map[string]any{
		"req": map[string]any{"type": "string"},
		"x":   anyOf["properties"].(map[string]any)["x"],
	}, "req", "x")
	if got := refused(t, Validate("mcp_probe_anyof_req", withReq, map[string]any{"x": map[string]any{"b": "y"}})); got["path"] != "arguments" ||
		got["constraint"] != "required" {
		t.Fatalf("top-level required over anyOf: %v", got)
	}
	nestedReq := object(map[string]any{
		"outer": map[string]any{
			"type":       "object",
			"required":   []any{"req"},
			"properties": map[string]any{"req": map[string]any{"type": "string"}, "x": anyOf["properties"].(map[string]any)["x"]},
		},
	}, "outer")
	if got := refused(t, Validate("mcp_probe_nested_req", nestedReq, map[string]any{"outer": map[string]any{"x": map[string]any{"b": "y"}}})); got["path"] != "arguments.outer" ||
		got["constraint"] != "required" {
		t.Fatalf("shallow required over deeper anyOf: %v", got)
	}
}

func TestCalls(t *testing.T) {
	calls, refusal := Calls(`{"name": "mcp__res__probe", "arguments": {"x": 1}}`)
	if refusal != "" || len(calls) != 1 || calls[0].Name != "mcp__res__probe" || calls[0].Arguments != `{"x":1}` {
		t.Fatalf("single call shape: %v %s", calls, refusal)
	}
	for _, blank := range []string{`null`, `""`, `"   "`} {
		calls, refusal = Calls(`{"calls": [{"name": "mcp__res__probe", "arguments": ` + blank + `}]}`)
		if refusal != "" || len(calls) != 1 || calls[0].Arguments != "{}" {
			t.Fatalf("blank arguments %s: %v %s", blank, calls, refusal)
		}
	}
	if _, refusal = Calls(`{"name": "tool_call", "arguments": {}}`); !strings.Contains(refusal, "cannot invoke") {
		t.Fatalf("bridge self-call refusal: %s", refusal)
	}
	calls, refusal = Calls(`{"calls": "[{\"name\":\"mcp__res__probe\",\"arguments\":\"{\\\"a\\\":1,\\\"b\\\":1.0,\\\"big\\\":12345678901234567890}\"}]"}`)
	if refusal != "" || len(calls) != 1 || calls[0].Arguments != `{"a":1,"b":1.0,"big":12345678901234567890}` {
		t.Fatalf("JSON string calls: %v %s", calls, refusal)
	}
	if _, refusal = Calls(`{"calls": [{"name": "a", "arguments": "not json"}]}`); !strings.HasPrefix(refusal,
		"tool_call calls[0].arguments is not valid JSON: ") {
		t.Fatalf("non-JSON arguments: %s", refusal)
	}
	if _, refusal = Calls(`{"calls": [{"name": "a", "arguments": [1]}]}`); refusal != "tool_call calls[0].arguments must be an object" {
		t.Fatalf("non-object arguments: %s", refusal)
	}
	if _, refusal = Calls(`{"calls": []}`); refusal != "tool_call 'calls' must be a non-empty array of {name, arguments}" {
		t.Fatalf("empty calls: %s", refusal)
	}
	if _, refusal = Calls(`{}`); refusal != "tool_call requires 'calls' (an array of {name, arguments})" {
		t.Fatalf("empty object: %s", refusal)
	}
	calls, refusal = Calls(`{"calls": [{"name": "a", "arguments": {}}, {"name": " b ", "arguments": {"y": [1, 2]}}]}`)
	if refusal != "" || len(calls) != 2 || calls[1].Name != "b" || calls[1].Arguments != `{"y":[1,2]}` {
		t.Fatalf("batch calls: %v %s", calls, refusal)
	}
}
