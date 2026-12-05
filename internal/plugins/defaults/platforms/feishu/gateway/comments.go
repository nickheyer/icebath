package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What the id of the chat a document's comments are starts with, before the kind of the document and its token
const documentPrefix = "doc:"

// What the id of a reply in a comment's thread starts with, before the comment and the reply
const replyPrefix = "reply:"

// noReply is the word the agent answers with when a comment does not need a reply
const noReply = "NO_REPLY"

// replyLimit is the most characters icebath puts in one comment reply: a longer reply is split into several replies. replyTries is how
// often Feishu is asked for a reply it does not list yet, and commentNotice is Feishu's error code for a comment that does not accept
// replies.
const (
	replyLimit    = 4000
	replyTries    = 6
	commentNotice = 1069302
)

// The kind and token of the document whose comments the chat is, false for a chat that is none
func document(chat string) (string, string, bool) {
	rest, ok := strings.CutPrefix(chat, documentPrefix)
	if !ok {
		return "", "", false
	}
	kind, token, ok := strings.Cut(rest, ":")
	return kind, token, ok && kind != "" && token != ""
}

// The comment and the reply an id of a message in a document's comments names
func replyOf(id string) (string, string, bool) {
	rest, ok := strings.CutPrefix(id, replyPrefix)
	if !ok {
		return "", "", false
	}
	comment, reply, ok := strings.Cut(rest, ":")
	return comment, reply, ok && comment != "" && reply != ""
}

// One reply in the thread of a comment
type commentReply struct {
	ID      string `json:"reply_id"`
	User    string `json:"user_id"`
	Content struct {
		Elements []struct {
			Type string `json:"type"`
			Text struct {
				Text string `json:"text"`
			} `json:"text_run"`
			Link struct {
				URL string `json:"url"`
			} `json:"docs_link"`
			Person struct {
				User string `json:"user_id"`
			} `json:"person"`
		} `json:"elements"`
	} `json:"content"`
}

// What a reply says, the name that calls the bot left out
func (b *bot) said(reply commentReply) string {
	var out strings.Builder
	for _, element := range reply.Content.Elements {
		switch element.Type {
		case "text_run":
			out.WriteString(element.Text.Text)
		case "docs_link":
			out.WriteString(element.Link.URL)
		case "person":
			if element.Person.User != b.id {
				out.WriteString("@" + strs.Filled(b.called(b.link.Context(), element.Person.User), element.Person.User))
			}
		}
	}
	return strings.Join(strings.Fields(out.String()), " ")
}

// Hands a comment on a document that is meant for the bot to the host, as a message in the thread of the comment with the document
// as its chat. The agent is shown what the comment is on and the thread so far, as a comment alone says little
func (b *bot) commented(e envelope) {
	var notice struct {
		Comment string `json:"comment_id"`
		Reply   string `json:"reply_id"`
		Meta    struct {
			Token string `json:"file_token"`
			Type  string `json:"file_type"`
			Kind  string `json:"notice_type"`
			From  userID `json:"from_user_id"`
			To    userID `json:"to_user_id"`
		} `json:"notice_meta"`
	}
	if json.Unmarshal(e.Event, &notice) != nil {
		return
	}
	meta := notice.Meta
	if meta.From.OpenID == b.id || meta.To.OpenID != b.id || meta.Kind != "" && meta.Kind != "add_comment" && meta.Kind != "add_reply" ||
		meta.Token == "" || meta.Type == "" || notice.Comment == "" {
		return
	}
	ctx, cancel := context.WithTimeout(b.link.Context(), 2*time.Minute)
	defer cancel()
	var described struct {
		Metas []struct {
			Title string `json:"title"`
			URL   string `json:"url"`
		} `json:"metas"`
	}
	b.call(ctx, http.MethodPost, "/open-apis/drive/v1/metas/batch_query", nil, map[string]any{"with_url": true,
		"request_docs": []map[string]string{{"doc_token": meta.Token, "doc_type": meta.Type}}}, &described)
	title, address := "Untitled", ""
	if len(described.Metas) > 0 {
		title, address = strs.Filled(described.Metas[0].Title, title), described.Metas[0].URL
	}
	base := "/open-apis/drive/v1/files/" + url.PathEscape(meta.Token) + "/comments"
	query := url.Values{"file_type": {meta.Type}, "user_id_type": {"open_id"}}
	var found struct {
		Items []struct {
			Whole bool   `json:"is_whole"`
			Quote string `json:"quote"`
		} `json:"items"`
	}
	// A comment written a moment ago is not always there to be read yet
	for try := 0; try < replyTries; try++ {
		err := b.call(ctx, http.MethodPost, base+"/batch_query", query, map[string]any{"comment_ids": []string{notice.Comment}}, &found)
		if err == nil && len(found.Items) > 0 || !wait(ctx, time.Second) {
			break
		}
	}
	whole, quote := false, ""
	if len(found.Items) > 0 {
		whole, quote = found.Items[0].Whole, found.Items[0].Quote
	}
	var replies []commentReply
	for try := 0; try < replyTries; try++ {
		replies = b.replies(ctx, base+"/"+url.PathEscape(notice.Comment)+"/replies", query)
		listed := notice.Reply == ""
		for _, reply := range replies {
			listed = listed || reply.ID == notice.Reply
		}
		if listed || !wait(ctx, time.Second) {
			break
		}
	}
	// The comment to answer is the reply the notice names, otherwise the last one its writer wrote
	target := -1
	for i, reply := range replies {
		if notice.Reply != "" && reply.ID == notice.Reply {
			target = i
			break
		}
	}
	if target < 0 {
		for i, reply := range replies {
			if reply.User == meta.From.OpenID {
				target = i
			}
		}
	}
	if target < 0 {
		return
	}
	lines := []string{"[A comment on the Feishu document \"" + title + "\"" + strings.TrimRight(" "+address, " ") + ", file_type=" + meta.Type +
		" file_token=" + meta.Token + " comment_id=" + notice.Comment + ". This is a comment thread, not a chat: your reply is " +
		"posted into it as plain text, so write only the reply itself and no Markdown, and do not call feishu_drive_reply_comment or " +
		"feishu_drive_add_comment for it yourself. Do not guess at what the document says: when what is quoted here is not enough, read " +
		"the document with feishu_doc_read. Reply with only " + noReply + " when no reply is needed.]"}
	if whole {
		lines = append(lines, "The comment is on the document as a whole.")
	} else if quote != "" {
		lines = append(lines, "The comment is on this text of the document: \""+quote+"\"")
	}
	if shown := replies[:target]; len(shown) > 0 {
		lines = append(lines, "The thread so far:")
		for _, reply := range shown {
			who := "you"
			if reply.User != b.id {
				who = strs.Filled(b.called(ctx, reply.User), reply.User)
			}
			lines = append(lines, "- "+who+": "+b.said(reply))
		}
	}
	name := b.called(ctx, meta.From.OpenID)
	lines = append(lines, "The comment to answer, by "+strs.Filled(name, meta.From.OpenID)+": "+b.said(replies[target]))
	b.mu.Lock()
	if len(b.whole) >= mostKnown {
		clear(b.whole)
	}
	b.whole[notice.Comment] = whole
	b.mu.Unlock()
	b.link.Receive(gateway.Message{ID: replyPrefix + notice.Comment + ":" + replies[target].ID,
		Chat: gateway.Chat{ID: documentPrefix + meta.Type + ":" + meta.Token, Kind: gateway.Group, Title: title, Thread: notice.Comment},
		From: gateway.Person{ID: meta.From.OpenID, Name: name}, Text: strings.Join(lines, "\n"), Mentioned: true, Time: time.Now()})
}

// Waits a while, false when the connection ended meanwhile
func wait(ctx context.Context, length time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(length):
		return true
	}
}

// Every reply in the thread of a comment, oldest first
func (b *bot) replies(ctx context.Context, path string, query url.Values) []commentReply {
	var out []commentReply
	asked := url.Values{"page_size": {"100"}}
	for key, values := range query {
		asked[key] = values
	}
	for pages := 0; pages < 5; pages++ {
		var listed struct {
			Items []commentReply `json:"items"`
			More  bool           `json:"has_more"`
			Next  string         `json:"page_token"`
		}
		if b.call(ctx, http.MethodGet, path, asked, nil, &listed) != nil {
			break
		}
		out = append(out, listed.Items...)
		if !listed.More || listed.Next == "" {
			break
		}
		asked.Set("page_token", listed.Next)
	}
	return out
}

// What a reply to a comment holds, as the platform takes it
func replyBody(text string) map[string]any {
	text = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(text)
	return map[string]any{"content": map[string]any{"elements": []map[string]any{{"type": "text_run", "text_run": map[string]string{"text": text}}}}}
}

// Plain text of a reply as the comments of a document take it, with the choices a message carries named in a line, as a comment has
// no buttons
func plain(out gateway.Outgoing) string {
	text := strings.TrimSpace(markup.Render(out.Text, markup.Plain))
	var labels []string
	for _, row := range out.Buttons {
		for _, button := range row {
			labels = append(labels, button.Label)
		}
	}
	if len(labels) > 0 {
		text = strings.TrimSpace(text + "\nAnswer with one of: " + strings.Join(labels, ", "))
	}
	return text
}

// Posts a reply into the thread of a comment, in as many replies as its length asks for. Where the platform takes no reply into the
// thread, as under a comment on the whole document, the reply stands as a comment of its own
func (b *bot) comment(ctx context.Context, chat gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	file, token, _ := document(chat.ID)
	if len(out.Files) > 0 {
		return gateway.Sent{}, gateway.Refuse(errors.New("Feishu document comments only accept text, not files."))
	}
	text := plain(out)
	if text == "" || strings.Contains(text, noReply) {
		return gateway.Sent{}, nil
	}
	if chat.Thread == "" {
		return gateway.Sent{}, gateway.Refuse(errors.New("A reply to a Feishu document needs a comment thread, and it has no thread."))
	}
	b.mu.Lock()
	whole := b.whole[chat.Thread]
	b.mu.Unlock()
	base := "/open-apis/drive/v1/files/" + url.PathEscape(token)
	var sent gateway.Sent
	for _, part := range gateway.Split(text, replyLimit, markup.Same, func(part string) int { return len([]rune(part)) }) {
		if !whole {
			var posted struct {
				ID string `json:"reply_id"`
			}
			err := b.call(ctx, http.MethodPost, base+"/comments/"+url.PathEscape(chat.Thread)+"/replies", url.Values{"file_type": {file}},
				replyBody(part), &posted)
			if err == nil {
				sent.IDs = append(sent.IDs, replyPrefix+chat.Thread+":"+posted.ID)
				continue
			}
			if failed, ok := errors.AsType[*apiError](err); !ok || failed.Code != commentNotice {
				return sent, settled(err)
			}
			whole = true
		}
		var posted struct {
			ID string `json:"comment_id"`
		}
		err := b.call(ctx, http.MethodPost, base+"/new_comments", nil, map[string]any{"file_type": file,
			"reply_elements": []map[string]string{{"type": "text", "text": part}}}, &posted)
		if err != nil {
			return sent, settled(err)
		}
		sent.IDs = append(sent.IDs, "comment:"+posted.ID)
	}
	return sent, nil
}

// recomment changes a reply the bot posted into a comment thread, and takes it back when it changes to say that no reply is needed. A text
// over replyLimit fills the reply with its first part and continues in new replies in the thread, so nothing is cut.
func (b *bot) recomment(ctx context.Context, chat gateway.Chat, target, text string) error {
	file, token, _ := document(chat.ID)
	comment, reply, ok := replyOf(target)
	if !ok {
		return gateway.Refuse(errors.New("A posted comment on a whole Feishu document can't be changed."))
	}
	text = plain(gateway.Outgoing{Text: text})
	path := "/open-apis/drive/v1/files/" + url.PathEscape(token) + "/comments/" + url.PathEscape(comment) + "/replies/" + url.PathEscape(reply)
	if text == "" || strings.Contains(text, noReply) {
		return settled(b.call(ctx, http.MethodDelete, path, url.Values{"file_type": {file}}, nil, nil))
	}
	parts := gateway.Split(text, replyLimit, markup.Same, func(part string) int { return len([]rune(part)) })
	if err := b.call(ctx, http.MethodPut, path, url.Values{"file_type": {file}}, replyBody(parts[0]), nil); err != nil {
		return settled(err)
	}
	thread := "/open-apis/drive/v1/files/" + url.PathEscape(token) + "/comments/" + url.PathEscape(comment) + "/replies"
	for _, part := range parts[1:] {
		if err := b.call(ctx, http.MethodPost, thread, url.Values{"file_type": {file}}, replyBody(part), nil); err != nil {
			return settled(err)
		}
	}
	return nil
}

// Sets or takes off the bot's mark on a reply in the thread of a comment
func (b *bot) mark(ctx context.Context, file, token, target, emoji, action string) error {
	_, reply, ok := replyOf(target)
	if !ok {
		return nil
	}
	return settled(b.call(ctx, http.MethodPost, "/open-apis/drive/v2/files/"+url.PathEscape(token)+"/comments/reaction", url.Values{"file_type": {file}},
		map[string]any{"action": action, "reply_id": reply, "reaction_type": emoji}, nil))
}
