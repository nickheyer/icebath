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

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Largest picture and largest file Feishu takes
const (
	imageLimit = 10 << 20
	fileLimit  = 30 << 20
)

// How often Feishu lets the text of a message be changed
const mostEdits = 20

// Codes of a refusal no later try mends: a chat the bot is not in, a message that is gone, a person out of the app's reach, content
// the platform takes none of
var settledCodes = map[int]bool{230002: true, 230006: true, 230011: true, 230013: true, 230015: true, 230020: true, 230025: true,
	230027: true, 230099: true, 231003: true, 232009: true, 232010: true, 232011: true}

// Kinds of document Feishu shows as such, by the end of their names
var documents = map[string]string{".pdf": "pdf", ".doc": "doc", ".docx": "doc", ".xls": "xls", ".xlsx": "xls", ".ppt": "ppt", ".pptx": "ppt"}

// Wraps a refusal no later try mends, so the host gives the message up
func settled(err error) error {
	if failed, ok := errors.AsType[*apiError](err); ok && settledCodes[failed.Code] {
		return gateway.Refuse(err)
	}
	return err
}

// Text as a formatted message of Feishu's holds it
func post(text string) string {
	content, _ := json.Marshal(map[string]any{"zh_cn": map[string]any{"content": [][]map[string]string{{{"tag": "md", "text": text}}}}})
	return string(content)
}

// The kind of button of a card each look of a choice is drawn as, the default one for a plain choice
var looks = map[string]string{gateway.ButtonGo: "primary_filled", gateway.ButtonMain: "primary", gateway.ButtonStop: "danger"}

// Text and the choices under it as a card, each row of choices side by side, each choice drawn as its look asks
func card(text string, rows [][]gateway.Button) string {
	var elements []map[string]any
	if text != "" {
		elements = append(elements, map[string]any{"tag": "markdown", "content": text})
	}
	for _, row := range rows {
		var columns []map[string]any
		for _, button := range row {
			behavior := map[string]any{"type": "callback", "value": map[string]string{"icebath": button.Data}}
			if button.URL != "" {
				behavior = map[string]any{"type": "open_url", "default_url": button.URL}
			}
			columns = append(columns, map[string]any{"tag": "column", "width": "auto", "elements": []map[string]any{{"tag": "button",
				"text": map[string]string{"tag": "plain_text", "content": button.Label}, "type": strs.Filled(looks[button.Style], "default"),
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

// How the platform names who a message is for, by what the id of the chat looks like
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

// A message of the thread, which a reply into the thread answers: the last one heard there, otherwise the last one the platform lists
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
		// A message that is gone can't be answered, which is no reason to lose the reply. In a thread there is nowhere else for it
		if failed, ok := errors.AsType[*apiError](err); !ok || chat.Thread != "" || (failed.Code != 230011 && failed.Code != 231003) {
			return "", settled(err)
		}
	}
	err := b.call(ctx, http.MethodPost, "/open-apis/im/v1/messages", url.Values{"receive_id_type": {receiver(chat.ID)}},
		map[string]any{"receive_id": chat.ID, "msg_type": kind, "content": content, "uuid": strs.Random(24)}, &sent)
	if err != nil {
		return "", settled(err)
	}
	b.remember(sent.ID, chat, kind == "interactive")
	return sent.ID, nil
}

// Posts the message: its text, as a card when it has choices or shows a reply still being written, since a card can be changed as often
// as such a reply needs and plain text only so many times, then each file by its kind. In the comments of a document it is posted into
// the thread of the comment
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

// Uploads a file and posts the message that shows it: a picture as a picture, Opus audio as a voice message, an MP4 as a video, and
// anything else as a document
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
			return "", settled(fmt.Errorf("Feishu would not take the picture: %w.", err))
		}
		content, _ := json.Marshal(map[string]string{"image_key": uploaded.Data.Image})
		return b.say(ctx, chat, "image", string(content), "")
	}
	if size > fileLimit {
		return "", gateway.Refuse(fmt.Errorf("The file is %s, more than the %s Feishu takes.", strs.Size(float64(size)), strs.Size(fileLimit)))
	}
	if size == 0 {
		return "", gateway.Refuse(errors.New("The file is empty, and Feishu does not accept empty files."))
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
	case documents[ending] != "":
		kind = documents[ending]
	}
	fields["file_type"] = kind
	err = wire.Form(ctx, b.client, b.domain+"/open-apis/im/v1/files", header, fields, []wire.Part{{Field: "file", Name: name, Body: body}},
		&uploaded)
	if err := answered(err, uploaded.Code, uploaded.Message); err != nil {
		return "", settled(fmt.Errorf("Feishu would not take the file: %w.", err))
	}
	content, _ := json.Marshal(map[string]string{"file_key": uploaded.Data.File})
	return b.say(ctx, chat, shown, string(content), "")
}

// The failure of an upload, whether the call itself failed or the platform's answer says so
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

// Changes a message the bot posted to the text and choices given. A card is changed as often as needed, and plain text as often as
// Feishu allows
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
		return gateway.Refuse(errors.New("Feishu only supports choices on cards, and that message is not a card."))
	}
	if edits >= mostEdits {
		return gateway.Refuse(fmt.Errorf("Feishu lets the text of a message be changed %d times, which that message was.", mostEdits))
	}
	err := b.call(ctx, http.MethodPut, path, nil, map[string]any{"msg_type": "post", "content": post(out.Text)}, nil)
	// A message nothing is remembered of may be a card, which is changed the other way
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

// Takes back a message the bot posted
func (b *bot) Delete(ctx context.Context, chat gateway.Chat, target string) error {
	if file, token, ok := document(chat.ID); ok {
		comment, reply, ok := replyOf(target)
		if !ok {
			return gateway.Refuse(errors.New("That comment can't be taken back."))
		}
		return settled(b.call(ctx, http.MethodDelete, "/open-apis/drive/v1/files/"+url.PathEscape(token)+"/comments/"+url.PathEscape(comment)+
			"/replies/"+url.PathEscape(reply), url.Values{"file_type": {file}}, nil, nil))
	}
	return settled(b.call(ctx, http.MethodDelete, "/open-apis/im/v1/messages/"+url.PathEscape(target), nil, nil, nil))
}

// The name Feishu gives an emoji, false for one it has none for
func emojiName(emoji string) (string, bool) {
	name, ok := emojiTypes[strings.ReplaceAll(strings.TrimSpace(emoji), "️", "")]
	return name, ok
}

// The emoji Feishu marks a message with, those it has names of its own for, so a prompt names and sets no other
func (b *bot) Marks() []string {
	return slices.Sorted(maps.Keys(emojiTypes))
}

// Marks a message with the emoji, which Feishu has names of its own for
func (b *bot) React(ctx context.Context, chat gateway.Chat, target, emoji string) error {
	name, ok := emojiName(emoji)
	if !ok {
		return gateway.Refuse(fmt.Errorf("Feishu has no mark for %s.", emoji))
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

// Takes the bot's mark off a message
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
