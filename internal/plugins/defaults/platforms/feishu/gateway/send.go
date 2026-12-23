package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Maximum image and file upload sizes accepted by Feishu.
const (
	imageLimit = 10 << 20
	fileLimit  = 30 << 20
)

// Maximum number of edits Feishu allows on a non-card message.
const mostEdits = 20

// Feishu API error codes indicating a permanent failure that should not be retried.
var settledCodes = []int{230002, 230006, 230011, 230013, 230015, 230020, 230025, 230027, 230099, 231003, 232009, 232010, 232011}

// documents returns the map from file extensions to Feishu document upload types.
var documents = sync.OnceValue(func() map[string]string {
	return map[string]string{".pdf": "pdf", ".doc": "doc", ".docx": "doc", ".xls": "xls", ".xlsx": "xls", ".ppt": "ppt", ".pptx": "ppt"}
})

// lostCodes are Feishu message errors proving the bot lost a chat for good: it is not in the chat or may not post there, the chat was
// dissolved, or the person is outside the app's availability.
var lostCodes = []int{230002, 230013, 230035, 232009, 232011}

// settled wraps permanent Feishu API errors with gateway.Refuse so the host does not retry them.
func settled(err error) error {
	if failed, ok := errors.AsType[*apiError](err); ok && slices.Contains(settledCodes, failed.Code) {
		return gateway.Refuse(err)
	}
	return err
}

// settledSend is settled for a message sent to a chat: a refusal proving the bot lost the chat is marked gone, so scheduled deliveries
// stop trying it until it is reached again.
func settledSend(err error) error {
	if failed, ok := errors.AsType[*apiError](err); ok && slices.Contains(lostCodes, failed.Code) {
		return gateway.RefuseGone(err)
	}
	return settled(err)
}

// post encodes Markdown text as a Feishu post message payload.
func post(text string) string {
	content, _ := json.Marshal(map[string]any{"zh_cn": map[string]any{"content": [][]map[string]string{{{"tag": "md", "text": text}}}}})
	return string(content)
}

// looks returns the map from gateway button styles to Feishu card button types.
var looks = sync.OnceValue(func() map[string]string {
	return map[string]string{gateway.ButtonGo: "primary_filled", gateway.ButtonMain: "primary", gateway.ButtonStop: "danger"}
})

// card encodes text and button rows as a Feishu interactive v2 card payload.
func card(text string, rows [][]gateway.Button) string {
	var elements []map[string]any
	if text != "" {
		elements = append(elements, map[string]any{"tag": "markdown", "content": text})
	}
	types := looks()
	for _, row := range rows {
		var columns []map[string]any
		for _, button := range row {
			behavior := map[string]any{"type": "callback", "value": map[string]string{"icebath": button.Data}}
			if button.URL != "" {
				behavior = map[string]any{"type": "open_url", "default_url": button.URL}
			}
			columns = append(columns, map[string]any{"tag": "column", "width": "auto", "elements": []map[string]any{{"tag": "button",
				"text": map[string]string{"tag": "plain_text", "content": button.Label}, "type": strs.Filled(types[button.Style], "default"),
				"behaviors": []map[string]any{behavior}}}})
		}
		if len(columns) > 0 {
			elements = append(elements, map[string]any{"tag": "column_set", "flex_mode": "flow", "columns": columns})
		}
	}
	content, _ := json.Marshal(map[string]any{"schema": "2.0", "config": map[string]any{"update_multi": true},
		"body": map[string]any{"elements": elements}})
	return string(content)
}

// receiver returns the Feishu receive_id_type parameter matching chat ID id.
func receiver(id string) string {
	switch {
	case strings.HasPrefix(id, "ou_"):
		return "open_id"
	case strings.HasPrefix(id, "on_"):
		return "union_id"
	case strings.Contains(id, "@"):
		return "email"
	}
	return "chat_id"
}

// inThread returns a message ID inside thread to reply to, using the cache or querying Feishu.
func (b *bot) inThread(ctx context.Context, thread string) string {
	b.mu.Lock()
	known := b.threads[thread]
	b.mu.Unlock()
	if known != "" {
		return known
	}
	var listed struct {
		Items []struct {
			ID string `json:"message_id"`
		} `json:"items"`
	}
	b.call(ctx, http.MethodGet, "/open-apis/im/v1/messages", url.Values{"container_id_type": {"thread"}, "container_id": {thread},
		"sort_type": {"ByCreateTimeDesc"}, "page_size": {"1"}}, nil, &listed)
	if len(listed.Items) > 0 {
		return listed.Items[0].ID
	}
	return ""
}

// say posts a message with the given kind and content into the chat: as a reply to the given message, in the chat's thread when the chat
// has a thread, and otherwise as a standalone message.
func (b *bot) say(ctx context.Context, chat gateway.Chat, kind, content, reply string) (string, error) {
	var sent struct {
		ID string `json:"message_id"`
	}
	answered := reply
	if answered == "" && chat.Thread != "" {
		answered = b.inThread(ctx, chat.Thread)
	}
	if answered != "" {
		err := b.call(ctx, http.MethodPost, "/open-apis/im/v1/messages/"+url.PathEscape(answered)+"/reply", nil,
			map[string]any{"msg_type": kind, "content": content, "reply_in_thread": chat.Thread != "", "uuid": strs.Random(24)}, &sent)
		if err == nil {
			b.remember(sent.ID, chat, kind == "interactive")
			return sent.ID, nil
		}
		// Fall back to sending a standalone message if the target message was deleted (unless inside a thread).
		if failed, ok := errors.AsType[*apiError](err); !ok || chat.Thread != "" || (failed.Code != 230011 && failed.Code != 231003) {
			return "", settledSend(err)
		}
	}
	err := b.call(ctx, http.MethodPost, "/open-apis/im/v1/messages", url.Values{"receive_id_type": {receiver(chat.ID)}},
		map[string]any{"receive_id": chat.ID, "msg_type": kind, "content": content, "uuid": strs.Random(24)}, &sent)
	if err != nil {
		return "", settledSend(err)
	}
	b.remember(sent.ID, chat, kind == "interactive")
	return sent.ID, nil
}

// Send posts text, interactive cards, and attachments to a Feishu chat, thread, or document comment.
// Messages with buttons or streaming updates use interactive cards because Feishu caps edits on plain posts.
func (b *bot) Send(ctx context.Context, chat gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	if _, _, ok := document(chat.ID); ok {
		return b.comment(ctx, chat, out)
	}
	var sent gateway.Sent
	if out.Text != "" || len(out.Buttons) > 0 {
		kind, content := "post", post(out.Text)
		if len(out.Buttons) > 0 || out.Growing {
			kind, content = "interactive", card(out.Text, out.Buttons)
		}
		id, err := b.say(ctx, chat, kind, content, out.Reply)
		if err != nil {
			return sent, err
		}
		sent.IDs = append(sent.IDs, id)
	}
	for _, file := range out.Files {
		id, err := b.file(ctx, chat, file)
		if err != nil {
			return sent, err
		}
		sent.IDs = append(sent.IDs, id)
	}
	return sent, nil
}

// file uploads an attachment to Feishu and posts it as an image, audio, video, or file message.
func (b *bot) file(ctx context.Context, chat gateway.Chat, file gateway.File) (string, error) {
	body, size, err := b.link.Open(ctx, file)
	if err != nil {
		return "", err
	}
	defer body.Close()
	name := strs.Filled(file.Name, filepath.Base(file.Path), "file")
	ending := strings.ToLower(filepath.Ext(name))
	token, err := b.token.Get(ctx)
	if err != nil {
		return "", err
	}
	header := http.Header{"Authorization": {"Bearer " + token}}
	var uploaded struct {
		Code    int    `json:"code"`
		Message string `json:"msg"`
		Data    struct {
			Image string `json:"image_key"`
			File  string `json:"file_key"`
		} `json:"data"`
	}
	picture := file.Kind == gateway.Image || file.Kind == gateway.Sticker || file.Kind == gateway.Animation
	if picture && size <= imageLimit {
		err := wire.Form(ctx, b.client, b.domain+"/open-apis/im/v1/images", header, map[string]string{"image_type": "message"},
			[]wire.Part{{Field: "image", Name: name, Body: body}}, &uploaded)
		if err := answered(err, uploaded.Code, uploaded.Message); err != nil {
			return "", settled(fmt.Errorf("Feishu rejected image upload: %w.", err))
		}
		content, _ := json.Marshal(map[string]string{"image_key": uploaded.Data.Image})
		return b.say(ctx, chat, "image", string(content), "")
	}
	if size > fileLimit {
		return "", gateway.Refuse(fmt.Errorf("File is %s, exceeding Feishu's %s limit.", strs.Size(float64(size)), strs.Size(fileLimit)))
	}
	if size == 0 {
		return "", gateway.Refuse(errors.New("File is empty, and Feishu does not accept empty files."))
	}
	kind, shown := "stream", "file"
	fields := map[string]string{"file_name": name}
	switch {
	case (file.Kind == gateway.Voice || file.Kind == gateway.Audio) && (ending == ".opus" || ending == ".ogg"):
		kind, shown = "opus", "audio"
		if file.Seconds > 0 {
			fields["duration"] = strconv.Itoa(int(file.Seconds * 1000))
		}
	case ending == ".mp4":
		kind, shown = "mp4", "media"
	case documents()[ending] != "":
		kind = documents()[ending]
	}
	fields["file_type"] = kind
	err = wire.Form(ctx, b.client, b.domain+"/open-apis/im/v1/files", header, fields, []wire.Part{{Field: "file", Name: name, Body: body}},
		&uploaded)
	if err := answered(err, uploaded.Code, uploaded.Message); err != nil {
		return "", settled(fmt.Errorf("Feishu rejected file upload: %w.", err))
	}
	content, _ := json.Marshal(map[string]string{"file_key": uploaded.Data.File})
	return b.say(ctx, chat, shown, string(content), "")
}

// answered normalizes upload HTTP errors and non-zero Feishu API status codes into *apiError.
func answered(err error, code int, message string) error {
	if failed, ok := errors.AsType[*wire.Error](err); ok {
		var status struct {
			Code    int    `json:"code"`
			Message string `json:"msg"`
		}
		if json.Unmarshal([]byte(failed.Body), &status) == nil && status.Code != 0 {
			return &apiError{Code: status.Code, Message: status.Message}
		}
	}
	if err != nil {
		return err
	}
	if code != 0 {
		return &apiError{Code: code, Message: message}
	}
	return nil
}

// Edit updates an existing message, card, or document comment reply.
func (b *bot) Edit(ctx context.Context, chat gateway.Chat, target string, out gateway.Outgoing) error {
	if _, _, ok := document(chat.ID); ok {
		return b.recomment(ctx, chat, target, out.Text)
	}
	b.mu.Lock()
	known := b.sent[target]
	isCard := known != nil && known.card
	edits := 0
	if known != nil {
		edits = known.edits
	}
	b.mu.Unlock()
	path := "/open-apis/im/v1/messages/" + url.PathEscape(target)
	if isCard {
		return settled(b.call(ctx, http.MethodPatch, path, nil, map[string]any{"content": card(out.Text, out.Buttons)}, nil))
	}
	if len(out.Buttons) > 0 {
		return gateway.Refuse(errors.New("Feishu only supports interactive buttons on card messages."))
	}
	if edits >= mostEdits {
		return gateway.Refuse(fmt.Errorf("Feishu limits message edits to %d times.", mostEdits))
	}
	err := b.call(ctx, http.MethodPut, path, nil, map[string]any{"msg_type": "post", "content": post(out.Text)}, nil)
	// If an uncached message fails to edit as a post, try patching it as an interactive card.
	if _, refused := errors.AsType[*apiError](err); refused && known == nil {
		if b.call(ctx, http.MethodPatch, path, nil, map[string]any{"content": card(out.Text, nil)}, nil) == nil {
			b.remember(target, chat, true)
			return nil
		}
	}
	if err != nil {
		return settled(err)
	}
	b.mu.Lock()
	if known != nil {
		known.edits++
	}
	b.mu.Unlock()
	return nil
}

// Delete deletes a sent message or document comment reply.
func (b *bot) Delete(ctx context.Context, chat gateway.Chat, target string) error {
	if file, token, ok := document(chat.ID); ok {
		comment, reply, ok := replyOf(target)
		if !ok {
			return gateway.Refuse(errors.New("That comment cannot be deleted."))
		}
		return settled(b.call(ctx, http.MethodDelete, "/open-apis/drive/v1/files/"+url.PathEscape(token)+"/comments/"+url.PathEscape(comment)+
			"/replies/"+url.PathEscape(reply), url.Values{"file_type": {file}}, nil, nil))
	}
	return settled(b.call(ctx, http.MethodDelete, "/open-apis/im/v1/messages/"+url.PathEscape(target), nil, nil, nil))
}

// emojiName maps an emoji to Feishu's internal reaction type name.
func emojiName(emoji string) (string, bool) {
	name, ok := emojiTypes()[strings.ReplaceAll(strings.TrimSpace(emoji), "️", "")]
	return name, ok
}

// Marks returns all emojis supported by Feishu reactions.
func (b *bot) Marks() []string {
	return slices.Sorted(maps.Keys(emojiTypes()))
}

// React adds an emoji reaction to a message or comment reply.
func (b *bot) React(ctx context.Context, chat gateway.Chat, target, emoji string) error {
	name, ok := emojiName(emoji)
	if !ok {
		return gateway.Refuse(fmt.Errorf("Feishu does not support reaction %s.", emoji))
	}
	if file, token, ok := document(chat.ID); ok {
		return b.mark(ctx, file, token, target, name, "add")
	}
	var marked struct {
		ID string `json:"reaction_id"`
	}
	if err := b.call(ctx, http.MethodPost, "/open-apis/im/v1/messages/"+url.PathEscape(target)+"/reactions", nil,
		map[string]any{"reaction_type": map[string]string{"emoji_type": name}}, &marked); err != nil {
		return settled(err)
	}
	b.mu.Lock()
	if len(b.marks) >= mostKnown {
		clear(b.marks)
	}
	b.marks[target+" "+name] = marked.ID
	b.mu.Unlock()
	return nil
}

// Unreact removes a bot emoji reaction from a message or comment reply.
func (b *bot) Unreact(ctx context.Context, chat gateway.Chat, target, emoji string) error {
	name, ok := emojiName(emoji)
	if !ok {
		return nil
	}
	if file, token, ok := document(chat.ID); ok {
		return b.mark(ctx, file, token, target, name, "delete")
	}
	b.mu.Lock()
	id := b.marks[target+" "+name]
	delete(b.marks, target+" "+name)
	b.mu.Unlock()
	if id == "" {
		return nil
	}
	return settled(b.call(ctx, http.MethodDelete, "/open-apis/im/v1/messages/"+url.PathEscape(target)+"/reactions/"+url.PathEscape(id), nil, nil, nil))
}

// Confidential reports that a direct chat here reaches only the person in it (a p2p chat with one person), so /login may post a sign-in link and code
// there.
func (b *bot) Confidential(chat gateway.Chat) bool { return chat.Kind == gateway.Direct }
