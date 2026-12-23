package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	feishuconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/feishu/config"
	feishu "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/feishu/gateway"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// bot mocks a Feishu Documents connection, recording issued requests and returning canned JSON responses.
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

// hosting mocks the gateway host, returning bot unless gone is true.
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
		t.Fatalf("unexpected toolset counts: %v", sets)
	}
	env := &tools.Env{Config: cfg}
	// Tools are offered only when AppID and AppSecret are configured.
	if defs["feishu_doc_read"].Check(env) {
		t.Error("tools should not be offered without credentials")
	}
	if err := cfg.Set(feishuconfig.AppID, "cli_1"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(feishuconfig.AppSecret, "SECRET"); err != nil {
		t.Fatal(err)
	}
	if !defs["feishu_doc_read"].Check(env) {
		t.Error("tools should be offered once credentials are set")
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

	// Reading docx, legacy doc, and wiki-backed documents as plain text.
	if got := call("feishu_doc_read", map[string]any{"doc_token": " DOCX "}); got["success"] != true || got["content"] != "The plan: ship in May." ||
		last() != "GET /open-apis/docx/v1/documents/DOCX/raw_content" {
		t.Errorf("docx read = %v, request=%q", got, last())
	}
	if got := call("feishu_doc_read", map[string]any{"doc_token": "OLD", "file_type": "doc"}); got["content"] != "An older plan." {
		t.Errorf("doc read = %v", got)
	}
	if got := call("feishu_doc_read", map[string]any{"doc_token": "WIKI", "file_type": "wiki"}); got["content"] != "The plan: ship in May." ||
		b.asked[len(b.asked)-2] != "GET /open-apis/wiki/v2/spaces/get_node?token=WIKI" {
		t.Errorf("wiki read = %v, requests=%q", got, b.asked)
	}
	if got := call("feishu_doc_read", map[string]any{"doc_token": "BLANK"}); got["success"] != true || got["content"] != "" {
		t.Errorf("blank document read = %v", got)
	}
	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{}, "doc_token is required"},
		{map[string]any{"doc_token": "S1", "file_type": "sheet"}, "Cannot read sheet as text"},
		{map[string]any{"doc_token": "NONE"}, "No content returned from document API"},
	} {
		if got := call("feishu_doc_read", c.args); !strings.HasPrefix(got["error"].(string), c.want) {
			t.Errorf("%v gave %v, want %q", c.args, got, c.want)
		}
	}

	// Listing file comments and replies.
	listed := call("feishu_drive_list_comments", map[string]any{"file_token": "DOCX", "is_whole": true, "page_size": 500, "page_token": "p2"})
	if listed["has_more"] != false || len(listed["items"].([]any)) != 1 ||
		last() != "GET /open-apis/drive/v1/files/DOCX/comments?file_type=docx&is_whole=true&page_size=100&page_token=p2&user_id_type=open_id" {
		t.Errorf("list_comments = %v, request=%q", listed, last())
	}
	replies := call("feishu_drive_list_comment_replies", map[string]any{"file_token": "DOCX", "comment_id": "c1", "file_type": "doc", "page_size": 20})
	if len(replies["items"].([]any)) != 1 || last() != "GET /open-apis/drive/v1/files/DOCX/comments/c1/replies?file_type=doc&page_size=20&user_id_type=open_id" {
		t.Errorf("list_comment_replies = %v, request=%q", replies, last())
	}
	// Adding replies and whole-document comments.
	replied := call("feishu_drive_reply_comment", map[string]any{"file_token": "DOCX", "comment_id": "c1", "content": "May is right."})
	body, _ := json.Marshal(b.bodies[len(b.bodies)-1])
	if replied["success"] != true || last() != "POST /open-apis/drive/v1/files/DOCX/comments/c1/replies?file_type=docx" ||
		string(body) != `{"content":{"elements":[{"text_run":{"text":"May is right."},"type":"text_run"}]}}` {
		t.Errorf("reply_comment = %v, request=%q, body=%s", replied, last(), body)
	}
	added := call("feishu_drive_add_comment", map[string]any{"file_token": "DOCX", "content": "Looks good."})
	body, _ = json.Marshal(b.bodies[len(b.bodies)-1])
	if added["success"] != true || added["data"].(map[string]any)["comment_id"] != "c2" || last() != "POST /open-apis/drive/v1/files/DOCX/new_comments" ||
		string(body) != `{"file_type":"docx","reply_elements":[{"text":"Looks good.","type":"text"}]}` {
		t.Errorf("add_comment = %v, request=%q, body=%s", added, last(), body)
	}
	before := len(b.asked)
	for name, want := range map[string]string{"feishu_drive_list_comments": "file_token is required",
		"feishu_drive_list_comment_replies": "file_token and comment_id are required",
		"feishu_drive_reply_comment":        "file_token, comment_id, and content are required",
		"feishu_drive_add_comment":          "file_token and content are required"} {
		if got := call(name, map[string]any{"file_type": "docx"}); got["error"] != want {
			t.Errorf("%s missing required args = %v", name, got)
		}
	}
	if len(b.asked) != before {
		t.Errorf("invalid call reached Feishu API: %v", b.asked[before:])
	}

	// API errors include Feishu error codes, and disconnected clients report unavailable.
	b.refuse = &feishu.Refused{Code: 1069302, Message: "comment is closed"}
	if got := call("feishu_drive_reply_comment", map[string]any{"file_token": "DOCX", "comment_id": "c1", "content": "x"}); got["error"] !=
		"Reply comment failed: code=1069302 msg=comment is closed" {
		t.Errorf("refused reply_comment = %v", got)
	}
	if got := call("feishu_doc_read", map[string]any{"doc_token": "DOCX"}); got["error"] != "Failed to read document: code=1069302 msg=comment is closed" {
		t.Errorf("refused doc_read = %v", got)
	}
	h.gone = true
	if got := call("feishu_doc_read", map[string]any{"doc_token": "DOCX"}); got["error"] != "Feishu client not available (Feishu is not connected)" {
		t.Errorf("disconnected doc_read = %v", got)
	}
	if got := call("feishu_drive_add_comment", map[string]any{"file_token": "DOCX", "content": "x"}); got["error"] != "Feishu client not available" {
		t.Errorf("disconnected add_comment = %v", got)
	}
}
