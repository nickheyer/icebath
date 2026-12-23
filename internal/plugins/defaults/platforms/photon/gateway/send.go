package gateway

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// typingEvery throttles repeated typing indicators per chat.
const typingEvery = 5 * time.Second

// final lists non-retryable sidecar error classes.
var final = []string{"auth_or_config", "target_not_allowed"}

// settled wraps permanent sidecar failures in gateway.Refuse.
func settled(err error) error {
	failed, ok := errors.AsType[*refusal](err)
	// A target the line may not message at all is lost for good, so scheduled deliveries stop trying it until it is reached again.
	if ok && !failed.later && failed.class == "target_not_allowed" {
		return gateway.RefuseGone(err)
	}
	if ok && (failed.status == http.StatusBadRequest || !failed.later && slices.Contains(final, failed.class)) {
		return gateway.Refuse(err)
	}
	return err
}

// deliver sends a sidecar request and records the returned message ID for reply and reaction matching.
func (b *bridge) deliver(ctx context.Context, path string, body map[string]any, said string) (string, error) {
	var told struct {
		ID string `json:"messageId"`
	}
	calling, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	if err := b.call(calling, b.current(), path, body, &told); err != nil {
		return "", settled(err)
	}
	if told.ID == "" {
		return "", nil
	}
	b.mu.Lock()
	b.sent = append(b.sent, told.ID)
	b.wrote[told.ID] = said
	if len(b.sent) > sentKept {
		for _, gone := range b.sent[:len(b.sent)-sentKept] {
			delete(b.wrote, gone)
		}
		b.sent = b.sent[len(b.sent)-sentKept:]
	}
	b.mu.Unlock()
	return told.ID, nil
}

// say sends text (or a rich link card for standalone links), splitting overlong messages.
func (b *bridge) say(ctx context.Context, chat gateway.Chat, markdown string) ([]string, error) {
	if address := bareLink(markdown); address != "" && b.markdown {
		id, err := b.deliver(ctx, "/send-richlink", map[string]any{"spaceId": chat.ID, "url": address}, address)
		if err == nil {
			b.mu.Lock()
			b.links[chat.ID] = time.Now()
			b.mu.Unlock()
			return []string{id}, nil
		}
		b.link.Log().Warn().Err(err).Msg("Failed to send iMessage rich link card; falling back to plain text")
	}
	measure := func(part string) int {
		text, _ := b.worded(part)
		return utf8.RuneCountInString(text)
	}
	var ids []string
	for _, part := range gateway.Split(markdown, messageLimit, func(part string) string { return part }, measure) {
		text, format := b.worded(part)
		id, err := b.deliver(ctx, "/send", map[string]any{"spaceId": chat.ID, "text": text, "format": format}, text)
		if err != nil {
			return ids, err
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// Send delivers text, interactive choices (as a poll or text options), and attachments.
func (b *bridge) Send(ctx context.Context, chat gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	var sent gateway.Sent
	add := func(id string, err error) error {
		if err == nil && id != "" {
			sent.IDs = append(sent.IDs, id)
		}
		return err
	}
	said := func(ids []string, err error) error {
		for _, id := range ids {
			if id != "" {
				sent.IDs = append(sent.IDs, id)
			}
		}
		return err
	}
	offered, links := map[string]string{}, []string(nil)
	var titles []any
	for _, row := range out.Buttons {
		for _, button := range row {
			label := strings.TrimSpace(button.Label)
			switch {
			case button.URL != "":
				links = append(links, label+": "+button.URL)
			case label != "" && offered[label] == "":
				offered[label] = button.Data
				titles = append(titles, label)
			}
		}
	}
	text := out.Text
	if len(links) > 0 {
		text = strings.TrimSpace(text + "\n\n" + strings.Join(links, "\n"))
	}
	switch {
	case len(titles) >= 2:
		// Send multiple choices as an iMessage poll, splitting overlong prompt text first.
		question, asked := markup.Render(strs.Filled(text, "Pick one"), markup.Plain), text
		if utf8.RuneCountInString(question) > messageLimit {
			if err := said(b.say(ctx, chat, text)); err != nil {
				return sent, err
			}
			question, asked = "Pick one", ""
		}
		err := add(b.deliver(ctx, "/send-poll", map[string]any{"spaceId": chat.ID, "title": question, "options": titles}, question))
		if err != nil {
			// Fall back to text options if polls are unsupported.
			b.link.Log().Warn().Err(err).Msg("Failed to send iMessage poll; falling back to text options")
			named := make([]string, len(titles))
			for i, title := range titles {
				named[i] = title.(string)
			}
			if err = said(b.say(ctx, chat, strings.TrimSpace(asked+"\n\nAnswer with one of: "+strings.Join(named, ", ")))); err != nil {
				return sent, err
			}
		}
		b.mu.Lock()
		b.choices[chat.ID] = offered
		b.mu.Unlock()
	case len(titles) == 1:
		if err := said(b.say(ctx, chat, strings.TrimSpace(text+"\n\nAnswer with: "+titles[0].(string)))); err != nil {
			return sent, err
		}
		b.mu.Lock()
		b.choices[chat.ID] = offered
		b.mu.Unlock()
	case text != "":
		if err := said(b.say(ctx, chat, text)); err != nil {
			return sent, err
		}
	}
	for _, file := range out.Files {
		path, drop, err := b.local(ctx, file)
		if err != nil {
			return sent, err
		}
		kind := "attachment"
		if file.Kind == gateway.Voice {
			kind = "voice"
		}
		body := map[string]any{"spaceId": chat.ID, "path": path, "kind": kind}
		if file.Name != "" {
			body["name"] = file.Name
		}
		if media := strs.Filled(file.MIME, mime.TypeByExtension(strings.ToLower(filepath.Ext(path)))); media != "" {
			body["mimeType"], _, _ = strings.Cut(media, ";")
		}
		if file.Caption != "" {
			body["caption"] = file.Caption
		}
		// Record caption or file summary for future reply context.
		said := strs.Filled(file.Caption, "["+kind+": "+strs.Filled(file.Name, filepath.Base(path))+"]")
		err = add(b.deliver(ctx, "/send-attachment", body, said))
		drop()
		if err != nil {
			return sent, err
		}
	}
	b.mu.Lock()
	delete(b.typing, chat.ID)
	b.mu.Unlock()
	return sent, nil
}

// local returns a local path for file, downloading remote files temporarily.
func (b *bridge) local(ctx context.Context, file gateway.File) (string, func(), error) {
	if file.Path != "" {
		return file.Path, func() {}, nil
	}
	body, _, err := b.link.Open(ctx, file)
	if err != nil {
		return "", nil, err
	}
	defer body.Close()
	dir := filepath.Join(b.link.Folder(), "outgoing", strs.Random(8))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	path := filepath.Join(dir, strs.Filled(filepath.Base(file.Name), "file"))
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		_, err = io.Copy(out, body)
		if closing := out.Close(); err == nil {
			err = closing
		}
	}
	if err != nil {
		os.RemoveAll(dir)
		return "", nil, err
	}
	return path, func() { os.RemoveAll(dir) }, nil
}

// Typing sends a throttled typing indicator to chat.
func (b *bridge) Typing(ctx context.Context, chat gateway.Chat) error {
	b.mu.Lock()
	if time.Since(b.typing[chat.ID]) < typingEvery {
		b.mu.Unlock()
		return nil
	}
	b.typing[chat.ID] = time.Now()
	b.mu.Unlock()
	calling, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	b.call(calling, b.current(), "/typing", map[string]any{"spaceId": chat.ID, "state": "start"}, nil)
	return nil
}

// Finished stops the typing indicator if one is still active for chat.
func (b *bridge) Finished(ctx context.Context, chat gateway.Chat) {
	b.mu.Lock()
	_, shown := b.typing[chat.ID]
	delete(b.typing, chat.ID)
	b.mu.Unlock()
	if !shown {
		return
	}
	calling, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	b.call(calling, b.current(), "/typing", map[string]any{"spaceId": chat.ID, "state": "stop"}, nil)
}

// React adds an emoji reaction to id, or the latest message in chat if empty.
func (b *bridge) React(ctx context.Context, chat gateway.Chat, id, emoji string) error {
	b.mu.Lock()
	id = strs.Filled(id, b.last[chat.ID])
	b.mu.Unlock()
	if id == "" {
		return gateway.Refuse(errors.New("No message in this chat to react to yet."))
	}
	var told struct {
		ID string `json:"reactionId"`
	}
	calling, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	if err := b.call(calling, b.current(), "/react", map[string]any{"spaceId": chat.ID, "messageId": id, "emoji": emoji}, &told); err != nil {
		return settled(err)
	}
	b.mu.Lock()
	b.marks[chat.ID+"\x00"+id] = told.ID
	b.mu.Unlock()
	return nil
}

// Unreact removes a reaction from id, or the latest message in chat if empty.
func (b *bridge) Unreact(ctx context.Context, chat gateway.Chat, id, _ string) error {
	b.mu.Lock()
	id = strs.Filled(id, b.last[chat.ID])
	mark := b.marks[chat.ID+"\x00"+id]
	delete(b.marks, chat.ID+"\x00"+id)
	b.mu.Unlock()
	if id == "" {
		return gateway.Refuse(errors.New("No message in this chat to remove a reaction from yet."))
	}
	body := map[string]any{"spaceId": chat.ID, "messageId": id}
	if mark != "" {
		body["reactionId"] = mark
	}
	calling, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	return settled(b.call(calling, b.current(), "/unreact", body, nil))
}

// Confidential reports that a direct chat here reaches only the person in it (a one-to-one iMessage chat; group spaces arrive as group chats), so /login may post a sign-in link and code
// there.
func (b *bridge) Confidential(chat gateway.Chat) bool { return chat.Kind == gateway.Direct }
