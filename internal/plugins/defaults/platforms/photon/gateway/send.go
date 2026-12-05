package gateway

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How often a chat is shown that an answer is being written
const typingEvery = 5 * time.Second

// Kinds of failure the program names that no later try mends: Photon refused the project or the place it was asked to write to, or a
// shared line was asked to write first to someone who never texted it
var final = map[string]bool{"auth_or_config": true, "target_not_allowed": true}

// Wraps a failure of the program no later try mends, so the host gives the message up: one Photon refused for good, or a call the program
// could never take as it was made
func settled(err error) error {
	if failed, ok := errors.AsType[*refusal](err); ok && (failed.status == http.StatusBadRequest || !failed.later && final[failed.class]) {
		return gateway.Refuse(err)
	}
	return err
}

// Has the program send something and keeps the id of what was sent with what it said, which marks and answers on it are known by; no
// id when the program told none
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

// say posts text and returns the sent messages' ids. A web address on its own goes as an iMessage link card, and anything else as
// text, with formatting when the profile sends formatting and the text has no link. Text over messageLimit once worded, such as a reply
// with links added to it, is split into several messages, so nothing is cut.
func (b *bridge) say(ctx context.Context, chat gateway.Chat, markdown string) ([]string, error) {
	if address := bareLink(markdown); address != "" && b.markdown {
		id, err := b.deliver(ctx, "/send-richlink", map[string]any{"spaceId": chat.ID, "url": address}, address)
		if err == nil {
			b.mu.Lock()
			b.links[chat.ID] = time.Now()
			b.mu.Unlock()
			return []string{id}, nil
		}
		b.link.Log().Warn().Err(err).Msg("A link could not be sent as a card over iMessage, so it goes as text")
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

// Posts the message: its text, or its text as the question over its choices where it offers at least two, then each file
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
		// The choices go as an iMessage poll, and the poll's question is the message's text as plain text. A text over messageLimit is
		// sent first in separate messages, so the question is never cut
		question, asked := markup.Render(strs.Filled(text, "Pick one"), markup.Plain), text
		if utf8.RuneCountInString(question) > messageLimit {
			if err := said(b.say(ctx, chat, text)); err != nil {
				return sent, err
			}
			question, asked = "Pick one", ""
		}
		err := add(b.deliver(ctx, "/send-poll", map[string]any{"spaceId": chat.ID, "title": question, "options": titles}, question))
		if err != nil {
			// Where iMessage takes no poll the choices are named in words
			b.link.Log().Warn().Err(err).Msg("Choices could not be sent as a poll over iMessage, so they are named in words")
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
		// An answer to the file later is told what it answers: the caption, otherwise what the file was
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

// A file as one of this computer, which is what the program sends: one that has an address alone is fetched first, and let go of once
// it was sent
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

// Shows that an answer is being written, every few seconds at most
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

// The reply ended, so a chat still shown that one is being written, as no message of it came, stops showing it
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

// Marks a message with the emoji, the chat's last message when none is named
func (b *bridge) React(ctx context.Context, chat gateway.Chat, id, emoji string) error {
	b.mu.Lock()
	id = strs.Filled(id, b.last[chat.ID])
	b.mu.Unlock()
	if id == "" {
		return gateway.Refuse(errors.New("There is no message to mark in that chat yet."))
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

// Takes the profile's mark off a message
func (b *bridge) Unreact(ctx context.Context, chat gateway.Chat, id, _ string) error {
	b.mu.Lock()
	id = strs.Filled(id, b.last[chat.ID])
	mark := b.marks[chat.ID+"\x00"+id]
	delete(b.marks, chat.ID+"\x00"+id)
	b.mu.Unlock()
	if id == "" {
		return gateway.Refuse(errors.New("There is no message to take a mark off in that chat yet."))
	}
	body := map[string]any{"spaceId": chat.ID, "messageId": id}
	if mark != "" {
		body["reactionId"] = mark
	}
	calling, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	return settled(b.call(calling, b.current(), "/unreact", body, nil))
}
