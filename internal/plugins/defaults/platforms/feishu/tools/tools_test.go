package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	feishuconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/feishu/config"
	feishu "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/feishu/gateway"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// A bot of the test's own: what it was asked, and what it answers each path with
type bot struct {
	asked   []string
	bodies  []any
	answers map[string]string
	refuse  error
}

func (b *bot) Send(context.Context, gateway.Chat, gateway.Outgoing) (gateway.Sent, error) {
	return gateway.Sent{}, nil
}

func (b *bot) Close() error { return nil }

func (b *bot) Call(_ context.Context, method, path string, query url.Values, body any) (json.RawMessage, error) {
	asked := method + " " + path
	if len(query) > 0 {
		asked += "?" + query.Encode()
	}
	b.asked, b.bodies = append(b.asked, asked), append(b.bodies, body)
	if b.refuse != nil {
		return nil, b.refuse
	}
	return json.RawMessage(b.answers[path]), nil
}

// A host of the test's own, with the bot connected unless it is said to be gone
type hosting struct {
	bot  *bot
	gone bool
}

func (h *hosting) Connection(profile, name string) (gateway.Connection, error) {
	if h.gone || name != feishuconfig.Name || profile != "default" {
		return nil, errors.New("Feishu is not connected right now.")
	}
	return h.bot, nil
}

func TestFeishuTools(t *testing.T) {
	cfg := gatewaytest.Config(t, feishuconfig.Register, nil)
	b := &bot{answers: map[string]string{
		"/open-apis/docx/v1/documents/DOCX/raw_content":      `{"content":"The plan: ship in May."}`,
		"/open-apis/doc/v2/OLD/raw_content":                  `{"content":"An older plan."}`,
		"/open-apis/wiki/v2/spaces/get_node":                 `{"node":{"obj_token":"DOCX","obj_type":"docx"}}`,
		"/open-apis/docx/v1/documents/BLANK/raw_content":     `{"content":""}`,
		"/open-apis/drive/v1/files/DOCX/comments":            `{"has_more":false,"items":[{"comment_id":"c1","is_whole":true}]}`,
		"/open-apis/drive/v1/files/DOCX/comments/c1/replies": `{"items":[{"reply_id":"r1"}]}`,
		"/open-apis/drive/v1/files/DOCX/new_comments":        `{"comment_id":"c2"}`,
	}}
	h := &hosting{bot: b}
	r := registrant{host: func() host { return h }}
	defs := map[string]tools.Def{}
	sets := map[string]int{}
	for _, def := range r.Tools() {
		defs[def.Name] = def
		sets[def.Toolset]++
		if def.Schema == nil || def.About == "" || len(def.About) > 70 || strings.HasSuffix(def.About, ".") {
			t.Errorf("%s is declared as %+v", def.Name, def)
		}
	}
	if len(defs) != 5 || sets["feishu_doc"] != 1 || sets["feishu_drive"] != 4 {
		t.Fatalf("the tools are declared as %v", sets)
	}
	env := &tools.Env{Config: cfg}
	// The tools are offered once the profile has a bot
	if defs["feishu_doc_read"].Check(env) {
		t.Error("the tools are offered without a bot")
	}
	if err := cfg.Set(feishuconfig.AppID, "cli_1"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(feishuconfig.AppSecret, "SECRET"); err != nil {
		t.Fatal(err)
	}
	if !defs["feishu_doc_read"].Check(env) {
		t.Error("the tools are not offered with a bot")
	}
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(args)
		var decoded map[string]any
		json.Unmarshal(raw, &decoded)
		answer := defs[name].Handler(context.Background(), &tools.Call{Name: name, Args: decoded, RawArgs: string(raw), Env: env})
		var out map[string]any
		if err := json.Unmarshal([]byte(answer), &out); err != nil {
			t.Fatalf("%s answered %q", name, answer)
		}
		return out
	}
	last := func() string { return b.asked[len(b.asked)-1] }

	// A document is read as text: one of now, one of the older kind, and the one a wiki page holds
	if got := call("feishu_doc_read", map[string]any{"doc_token": " DOCX "}); got["success"] != true || got["content"] != "The plan: ship in May." ||
		last() != "GET /open-apis/docx/v1/documents/DOCX/raw_content" {
		t.Errorf("the document reads %v, asked as %q", got, last())
	}
	if got := call("feishu_doc_read", map[string]any{"doc_token": "OLD", "file_type": "doc"}); got["content"] != "An older plan." {
		t.Errorf("the older document reads %v", got)
	}
	if got := call("feishu_doc_read", map[string]any{"doc_token": "WIKI", "file_type": "wiki"}); got["content"] != "The plan: ship in May." ||
		b.asked[len(b.asked)-2] != "GET /open-apis/wiki/v2/spaces/get_node?token=WIKI" {
		t.Errorf("the wiki page reads %v, asked as %q", got, b.asked)
	}
	if got := call("feishu_doc_read", map[string]any{"doc_token": "BLANK"}); got["success"] != true || got["content"] != "" {
		t.Errorf("a document that says nothing reads %v", got)
	}
	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{}, "doc_token is required"},
		{map[string]any{"doc_token": "S1", "file_type": "sheet"}, "A sheet can't be read as text"},
		{map[string]any{"doc_token": "NONE"}, "No content returned from document API"},
	} {
		if got := call("feishu_doc_read", c.args); !strings.HasPrefix(got["error"].(string), c.want) {
			t.Errorf("%v gave %v, want %q", c.args, got, c.want)
		}
	}

	// The comments of a file and the replies to one are listed as Feishu gives them
	listed := call("feishu_drive_list_comments", map[string]any{"file_token": "DOCX", "is_whole": true, "page_size": 500, "page_token": "p2"})
	if listed["has_more"] != false || len(listed["items"].([]any)) != 1 ||
		last() != "GET /open-apis/drive/v1/files/DOCX/comments?file_type=docx&is_whole=true&page_size=100&page_token=p2&user_id_type=open_id" {
		t.Errorf("the comments are %v, asked as %q", listed, last())
	}
	replies := call("feishu_drive_list_comment_replies", map[string]any{"file_token": "DOCX", "comment_id": "c1", "file_type": "doc", "page_size": 20})
	if len(replies["items"].([]any)) != 1 || last() != "GET /open-apis/drive/v1/files/DOCX/comments/c1/replies?file_type=doc&page_size=20&user_id_type=open_id" {
		t.Errorf("the replies are %v, asked as %q", replies, last())
	}
	// A reply and a comment go as plain text, and say they were made
	replied := call("feishu_drive_reply_comment", map[string]any{"file_token": "DOCX", "comment_id": "c1", "content": "May is right."})
	body, _ := json.Marshal(b.bodies[len(b.bodies)-1])
	if replied["success"] != true || last() != "POST /open-apis/drive/v1/files/DOCX/comments/c1/replies?file_type=docx" ||
		string(body) != `{"content":{"elements":[{"text_run":{"text":"May is right."},"type":"text_run"}]}}` {
		t.Errorf("the reply gave %v, asked as %q with %s", replied, last(), body)
	}
	added := call("feishu_drive_add_comment", map[string]any{"file_token": "DOCX", "content": "Looks good."})
	body, _ = json.Marshal(b.bodies[len(b.bodies)-1])
	if added["success"] != true || added["data"].(map[string]any)["comment_id"] != "c2" || last() != "POST /open-apis/drive/v1/files/DOCX/new_comments" ||
		string(body) != `{"file_type":"docx","reply_elements":[{"text":"Looks good.","type":"text"}]}` {
		t.Errorf("the comment gave %v, asked as %q with %s", added, last(), body)
	}
	before := len(b.asked)
	for name, want := range map[string]string{"feishu_drive_list_comments": "file_token is required",
		"feishu_drive_list_comment_replies": "file_token and comment_id are required",
		"feishu_drive_reply_comment":        "file_token, comment_id, and content are required",
		"feishu_drive_add_comment":          "file_token and content are required"} {
		if got := call(name, map[string]any{"file_type": "docx"}); got["error"] != want {
			t.Errorf("%s without what it needs gave %v", name, got)
		}
	}
	if len(b.asked) != before {
		t.Errorf("a call without what it needs reached Feishu: %v", b.asked[before:])
	}

	// What Feishu refuses is told with its code, and a bot that is not connected is said to be gone
	b.refuse = &feishu.Refused{Code: 1069302, Message: "comment is whole"}
	if got := call("feishu_drive_reply_comment", map[string]any{"file_token": "DOCX", "comment_id": "c1", "content": "x"}); got["error"] !=
		"Reply comment failed: code=1069302 msg=comment is whole" {
		t.Errorf("a refused reply gave %v", got)
	}
	if got := call("feishu_doc_read", map[string]any{"doc_token": "DOCX"}); got["error"] != "Failed to read document: code=1069302 msg=comment is whole" {
		t.Errorf("a refused read gave %v", got)
	}
	h.gone = true
	if got := call("feishu_doc_read", map[string]any{"doc_token": "DOCX"}); got["error"] != "Feishu client not available (Feishu is not connected)" {
		t.Errorf("a read without a connection gave %v", got)
	}
	if got := call("feishu_drive_add_comment", map[string]any{"file_token": "DOCX", "content": "x"}); got["error"] != "Feishu client not available" {
		t.Errorf("a comment without a connection gave %v", got)
	}
}
