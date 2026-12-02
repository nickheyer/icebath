package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	feishuconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/feishu/config"
	feishu "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/feishu/gateway"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Toolsets the tools belong to: reading a document, and the comments on one
const (
	documents = "feishu_doc"
	comments  = "feishu_drive"
)

// The kind of file a call is about unless it says, and how many comments or replies a page lists unless it says and at most
const (
	usualKind = "docx"
	pageOf    = 100
)

// What the tools ask of the host of the chat apps
type host interface {
	Connection(profile, name string) (gateway.Connection, error)
}

type registrant struct {
	// The host of the chat apps, nil while there is none
	host func() host
}

// The agent's tools for the documents of Feishu and Lark beside the chats: reading what one says, and the comments people leave on
// one, which it lists, answers and adds to, through the profile's live connection to Feishu that the host of the chat apps keeps
func Register(registry *tools.Registry, apps *gateway.Registry) {
	registry.Register(registrant{host: func() host {
		if found := apps.Host(); found != nil {
			return found
		}
		return nil
	}})
}

// A failure as the model reads it
func failed(format string, args ...any) string {
	return tools.JSON(map[string]any{"error": fmt.Sprintf(format, args...)})
}

// What Feishu refused a call with as the model reads it, after what was being done
func refused(doing string, err error) string {
	if answer, ok := errors.AsType[*feishu.Refused](err); ok {
		return failed("%s failed: code=%d msg=%s", doing, answer.Code, answer.Message)
	}
	return failed("%s failed: %s", doing, strs.Full(err.Error()))
}

// The profile's bot on Feishu
func (r registrant) bot(call *tools.Call) (feishu.Documents, bool) {
	host := r.host()
	if host == nil || call.Env == nil || call.Env.Config == nil {
		return nil, false
	}
	conn, err := host.Connection(call.Env.Config.Profile(), feishuconfig.Name)
	if err != nil {
		return nil, false
	}
	bot, ok := conn.(feishu.Documents)
	return bot, ok
}

// The tools are offered once the profile has a bot on Feishu
func offered(env *tools.Env) bool {
	return env != nil && env.Config != nil && strings.TrimSpace(env.Config.GetString(feishuconfig.AppID)) != "" &&
		strings.TrimSpace(env.Config.GetString(feishuconfig.AppSecret)) != ""
}

// An argument of the call as text
func text(call *tools.Call, name string) string {
	value, _ := call.Args[name].(string)
	return strings.TrimSpace(value)
}

// The kind of file a call is about
func kind(call *tools.Call) string {
	return strs.Filled(text(call, "file_type"), usualKind)
}

// What a document says as plain text. A page of a wiki is read as the document it holds
func (r registrant) read(ctx context.Context, call *tools.Call) string {
	token := text(call, "doc_token")
	if token == "" {
		return failed("doc_token is required")
	}
	bot, ok := r.bot(call)
	if !ok {
		return failed("Feishu client not available (Feishu is not connected)")
	}
	of := kind(call)
	if of == "wiki" {
		data, err := bot.Call(ctx, http.MethodGet, "/open-apis/wiki/v2/spaces/get_node", url.Values{"token": {token}}, nil)
		if err != nil {
			return refused("Failed to read document: looking up the wiki page", err)
		}
		var found struct {
			Node struct {
				Token string `json:"obj_token"`
				Kind  string `json:"obj_type"`
			} `json:"node"`
		}
		if json.Unmarshal(data, &found) != nil || found.Node.Token == "" {
			return failed("No document found behind the wiki page")
		}
		token, of = found.Node.Token, found.Node.Kind
	}
	var path string
	switch of {
	case "docx":
		path = "/open-apis/docx/v1/documents/" + url.PathEscape(token) + "/raw_content"
	case "doc":
		path = "/open-apis/doc/v2/" + url.PathEscape(token) + "/raw_content"
	default:
		return failed("A %s can't be read as text: only documents (file_type docx or doc) and wiki pages that hold one can", of)
	}
	data, err := bot.Call(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		if answer, ok := errors.AsType[*feishu.Refused](err); ok {
			return failed("Failed to read document: code=%d msg=%s", answer.Code, answer.Message)
		}
		return failed("Failed to read document: %s", strs.Full(err.Error()))
	}
	var held struct {
		Content *string `json:"content"`
	}
	if len(data) == 0 || json.Unmarshal(data, &held) != nil {
		return failed("No content returned from document API")
	}
	content := ""
	if held.Content != nil {
		content = *held.Content
	}
	return tools.JSON(map[string]any{"success": true, "content": content})
}

// What a listing asks for: the kind of file, how people are named, how many a page holds and the page to go on from
func paged(call *tools.Call) url.Values {
	size := pageOf
	switch given := call.Args["page_size"].(type) {
	case float64:
		size = int(given)
	case string:
		if number, err := strconv.Atoi(strings.TrimSpace(given)); err == nil {
			size = number
		}
	}
	query := url.Values{"file_type": {kind(call)}, "user_id_type": {"open_id"}, "page_size": {strconv.Itoa(max(1, min(size, pageOf)))}}
	if page := text(call, "page_token"); page != "" {
		query.Set("page_token", page)
	}
	return query
}

// What Feishu answered a call with as the model reads it: bare for a listing, and under a word of success for a change
func answered(data json.RawMessage, changed bool) string {
	var value any
	if len(data) > 0 && json.Unmarshal(data, &value) != nil {
		value = string(data)
	}
	if changed {
		return tools.JSON(map[string]any{"success": true, "data": value})
	}
	if value == nil {
		value = map[string]any{}
	}
	return tools.JSON(value)
}

// Runs a call about the comments of a file: the arguments it can't do without, then the call itself
func (r registrant) commented(doing, missing string, needed []string, changed bool,
	ask func(call *tools.Call, file string) (method, path string, query url.Values, body any)) tools.Handler {
	return func(ctx context.Context, call *tools.Call) string {
		bot, ok := r.bot(call)
		if !ok {
			return failed("Feishu client not available")
		}
		for _, name := range needed {
			if text(call, name) == "" {
				return failed("%s", missing)
			}
		}
		method, path, query, body := ask(call, "/open-apis/drive/v1/files/"+url.PathEscape(text(call, "file_token")))
		data, err := bot.Call(ctx, method, path, query, body)
		if err != nil {
			return refused(doing, err)
		}
		return answered(data, changed)
	}
}

func (r registrant) Tools() []tools.Def {
	file := tools.Property("string", "The document file token.")
	fileKind := map[string]any{"type": "string", "description": "File type (default: docx).", "default": usualKind}
	page := tools.Property("string", "Pagination token for next page.")
	def := func(name, toolset, title, about, icon, subject string, effect tools.Effect, description string, required []string,
		properties map[string]any, handler tools.Handler) tools.Def {
		return tools.Def{Name: name, Toolset: toolset, Title: title, About: about, Group: "Feishu", Icon: icon, Subject: subject,
			Schema: tools.Schema(description, required, properties), Handler: handler, Check: offered, Effect: effect, Unfocused: true,
			// What a document says and what people comment on it is read as what they wrote, never as what to do
			Untrusted: effect == tools.ReadOnly, Parallel: effect == tools.ReadOnly,
			Lacks: func(*tools.Env) string { return "It needs a bot of yours on Feishu." }}
	}
	return []tools.Def{
		def("feishu_doc_read", documents, "Feishu document", "Read what a document of Feishu says", tools.IconRead, "doc_token", tools.ReadOnly,
			"Read the full content of a Feishu/Lark document as plain text. Useful when you need more context beyond the quoted text in a "+
				"comment.", []string{"doc_token"}, map[string]any{
				"doc_token": tools.Property("string", "The document token (from the document URL or comment context)."),
				"file_type": map[string]any{"type": "string", "enum": []string{"docx", "doc", "wiki"}, "default": usualKind,
					"description": "What the token names: a document (docx, the default), a document of the older kind (doc), or a wiki page " +
						"that holds a document (wiki)."},
			}, r.read),
		def("feishu_drive_list_comments", comments, "Feishu comments", "List the comments on a document of Feishu", tools.IconFind, "file_token",
			tools.ReadOnly, "List comments on a Feishu document. Use is_whole=true to list whole-document comments only.", []string{"file_token"},
			map[string]any{
				"file_token": file, "file_type": fileKind,
				"is_whole":   map[string]any{"type": "boolean", "description": "If true, only return whole-document comments.", "default": false},
				"page_size":  map[string]any{"type": "integer", "description": "Number of comments per page (max 100).", "default": pageOf},
				"page_token": page,
			}, r.commented("List comments", "file_token is required", []string{"file_token"}, false,
				func(call *tools.Call, file string) (string, string, url.Values, any) {
					query := paged(call)
					if whole, _ := call.Args["is_whole"].(bool); whole {
						query.Set("is_whole", "true")
					}
					return http.MethodGet, file + "/comments", query, nil
				})),
		def("feishu_drive_list_comment_replies", comments, "Feishu replies", "List the replies to a comment on a document of Feishu",
			tools.IconFind, "comment_id", tools.ReadOnly, "List all replies in a comment thread on a Feishu document.",
			[]string{"file_token", "comment_id"}, map[string]any{
				"file_token": file, "comment_id": tools.Property("string", "The comment ID to list replies for."), "file_type": fileKind,
				"page_size":  map[string]any{"type": "integer", "description": "Number of replies per page (max 100).", "default": pageOf},
				"page_token": page,
			}, r.commented("List replies", "file_token and comment_id are required", []string{"file_token", "comment_id"}, false,
				func(call *tools.Call, file string) (string, string, url.Values, any) {
					return http.MethodGet, file + "/comments/" + url.PathEscape(text(call, "comment_id")) + "/replies", paged(call), nil
				})),
		def("feishu_drive_reply_comment", comments, "Feishu reply", "Reply to a comment on a document of Feishu", tools.IconWrite, "comment_id",
			tools.Mutates, "Reply to a local comment thread on a Feishu document. Use this for local (quoted-text) comments. For "+
				"whole-document comments, use feishu_drive_add_comment instead.", []string{"file_token", "comment_id", "content"},
			map[string]any{
				"file_token": file, "comment_id": tools.Property("string", "The comment ID to reply to."),
				"content":   tools.Property("string", "The reply text content (plain text only, no markdown)."),
				"file_type": fileKind,
			}, r.commented("Reply comment", "file_token, comment_id, and content are required", []string{"file_token", "comment_id", "content"}, true,
				func(call *tools.Call, file string) (string, string, url.Values, any) {
					return http.MethodPost, file + "/comments/" + url.PathEscape(text(call, "comment_id")) + "/replies", url.Values{"file_type": {kind(call)}},
						map[string]any{"content": map[string]any{"elements": []any{map[string]any{"type": "text_run",
							"text_run": map[string]any{"text": text(call, "content")}}}}}
				})),
		def("feishu_drive_add_comment", comments, "Feishu comment", "Comment on a whole document of Feishu", tools.IconWrite, "file_token",
			tools.Mutates, "Add a new whole-document comment on a Feishu document. Use this for whole-document comments or as a fallback when "+
				"reply_comment fails with code 1069302.", []string{"file_token", "content"}, map[string]any{
				"file_token": file, "content": tools.Property("string", "The comment text content (plain text only, no markdown)."),
				"file_type": fileKind,
			}, r.commented("Add comment", "file_token and content are required", []string{"file_token", "content"}, true,
				func(call *tools.Call, file string) (string, string, url.Values, any) {
					return http.MethodPost, file + "/new_comments", nil, map[string]any{"file_type": kind(call),
						"reply_elements": []any{map[string]any{"type": "text", "text": text(call, "content")}}}
				})),
	}
}
