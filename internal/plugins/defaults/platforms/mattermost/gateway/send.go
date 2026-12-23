package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Maximum deleted thread root IDs cached before clearing.
const goneKept = 512

// Send uploads files in batches of 5 and posts text and interactive buttons in the target channel or thread.
// Explicit gateway mentions resolve to @username, and other @mentions in text are suppressed via disable_mentions.
func (b *bot) Send(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	text, calls := b.called(out.Text, out.Mentions)
	if out.Private && len(out.Files) == 0 && b.private(ctx, place, out, text) {
		return gateway.Sent{}, nil
	}
	var files []string
	for _, file := range out.Files {
		id, err := b.upload(ctx, place, file)
		if err != nil {
			return gateway.Sent{}, err
		}
		files = append(files, id)
	}
	var sent gateway.Sent
	text, props := linked(text, out.Buttons), b.props(out, calls)
	// Mention expansion and appended links can exceed MaxPostSize, so split and attach buttons/files to the last post.
	if parts := b.split(text); len(parts) > 1 {
		for _, part := range parts[:len(parts)-1] {
			id, err := b.post(ctx, place, map[string]any{"channel_id": place.ID, "message": part}, out.Role == gateway.Answer)
			if err != nil {
				return sent, err
			}
			sent.IDs = append(sent.IDs, id)
		}
		text = parts[len(parts)-1]
	}
	for first := true; first || len(files) > 0; first = false {
		batch := files[:min(len(files), filesPerPost)]
		files = files[len(batch):]
		body := map[string]any{"channel_id": place.ID, "message": text, "props": props}
		if len(batch) > 0 {
			body["file_ids"] = batch
		}
		id, err := b.post(ctx, place, body, out.Role == gateway.Answer)
		if err != nil {
			return sent, err
		}
		sent.IDs = append(sent.IDs, id)
		text, props = "", b.props(gateway.Outgoing{}, false)
	}
	return sent, nil
}

// called rewrites explicit gateway.Mention spans to @username and reports whether any mention was applied.
func (b *bot) called(text string, mentions []gateway.Mention) (string, bool) {
	calls := false
	for _, mention := range mentions {
		name := handle(mention.Person)
		if name == "" && mention.Person.ID != "" {
			name = handle(b.person(mention.Person.ID))
		}
		if name == "" || mention.Text == "" || !strings.Contains(text, mention.Text) {
			continue
		}
		text, calls = strings.ReplaceAll(text, mention.Text, "@"+name), true
	}
	return text, calls
}

// handle returns the Mattermost @username (without leading @) from the user's aliases.
func handle(person gateway.Person) string {
	for _, alias := range person.Aliases {
		if name, ok := strings.CutPrefix(alias, "@"); ok && name != "" {
			return name
		}
	}
	return ""
}

// props builds Mattermost post props controlling mention suppression and interactive attachments.
func (b *bot) props(out gateway.Outgoing, calls bool) map[string]any {
	props := map[string]any{}
	if !calls {
		props["disable_mentions"] = true
	}
	if attachments := b.choices(out.Buttons, out.List); len(attachments) > 0 {
		props["attachments"] = attachments
	}
	return props
}

// linked appends URL buttons as Markdown links because Mattermost integration actions do not open external URLs.
func linked(text string, rows [][]gateway.Button) string {
	var links []string
	for _, row := range rows {
		for _, button := range row {
			if button.URL != "" {
				links = append(links, "["+button.Label+"]("+button.URL+")")
			}
		}
	}
	if len(links) == 0 {
		return text
	}
	return strings.TrimSpace(text + "\n\n" + strings.Join(links, " · "))
}

// private tries to deliver a message ephemerally via slash command response_url or /posts/ephemeral. It returns false to fall back to a public post.
func (b *bot) private(ctx context.Context, place gateway.Chat, out gateway.Outgoing, text string) bool {
	if address := b.answerTo(out.Reply); address != "" {
		asking, cancel := context.WithTimeout(ctx, callLimit)
		err := wire.JSON(asking, b.client, http.MethodPost, address, nil, map[string]any{"response_type": "ephemeral", "text": text}, nil)
		cancel()
		if err == nil {
			return true
		}
		b.link.Log().Debug().Err(err).Msg("Failed to post ephemeral slash command response")
	}
	if out.To.ID == "" {
		return false
	}
	shown := map[string]any{"channel_id": place.ID, "message": text}
	if place.Thread != "" {
		shown["root_id"] = place.Thread
	}
	if err := b.call(ctx, http.MethodPost, "/posts/ephemeral", map[string]any{"user_id": out.To.ID, "post": shown}, nil); err != nil {
		b.link.Log().Debug().Err(err).Msg("Failed to post ephemeral message, falling back to channel post")
		return false
	}
	return true
}

// post creates a post in place.Thread (when set). If the thread's root post was deleted, answers fall back to the channel with a short
// notice, while non-answer posts (such as status updates) fail permanently.
func (b *bot) post(ctx context.Context, place gateway.Chat, body map[string]any, answer bool) (string, error) {
	var posted post
	if place.Thread != "" && b.lost(place.Thread) {
		if !answer {
			return "", gateway.Refuse(errors.New("Target thread root post no longer exists."))
		}
		place.Thread = ""
	}
	if place.Thread != "" {
		body["root_id"] = place.Thread
	}
	err := b.call(ctx, http.MethodPost, "/posts", body, &posted)
	if err != nil && place.Thread != "" && rootless(err) {
		b.mu.Lock()
		if len(b.gone) >= goneKept {
			clear(b.gone)
		}
		b.gone[place.Thread] = true
		b.mu.Unlock()
		if !answer {
			return "", gateway.Refuse(fmt.Errorf("Target thread root post no longer exists: %w", err))
		}
		b.link.Log().Warn().Str("channel", place.ID).Str("thread", place.Thread).
			Msg("Reply thread root was deleted, posting answer to channel instead")
		delete(body, "root_id")
		text, _ := body["message"].(string)
		body["message"] = strings.TrimSpace("Original thread was deleted, so this reply is posted in the channel.\n\n" + text)
		err = b.call(ctx, http.MethodPost, "/posts", body, &posted)
	}
	// A refused post that is not about its thread root means the bot may not post in the channel or the channel is gone: it lost the
	// channel for good, so scheduled deliveries stop trying it until it is reached again.
	if refused, ok := errors.AsType[*rejection](err); ok && !rootless(err) {
		return "", gateway.RefuseGone(refused)
	}
	if err != nil {
		return "", err
	}
	return posted.ID, nil
}

// lost reports whether thread was previously observed as deleted.
func (b *bot) lost(thread string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.gone[thread]
}

// rootless reports whether err indicates the target root_id thread post is missing or invalid.
func rootless(err error) bool {
	said := strings.ToLower(err.Error())
	names := func(words ...string) bool {
		return slices.ContainsFunc(words, func(word string) bool { return strings.Contains(said, word) })
	}
	return names("root_id", "rootid", "root id", "thread") && names("invalid", "not found", "does not exist", "missing")
}

// upload transfers file to Mattermost, retrying short rate limits.
func (b *bot) upload(ctx context.Context, place gateway.Chat, file gateway.File) (string, error) {
	for tries := 1; ; tries++ {
		id, err := b.uploadOnce(ctx, place, file)
		wait, limited := throttled(err)
		if !limited || tries >= throttleTries || wait > throttleWait {
			return id, settled(err)
		}
		if !wire.Sleep(ctx, wait) {
			return "", ctx.Err()
		}
	}
}

// uploadOnce performs a single multipart file upload to Mattermost.
func (b *bot) uploadOnce(ctx context.Context, place gateway.Chat, file gateway.File) (string, error) {
	body, _, err := b.link.Open(ctx, file)
	if err != nil {
		return "", err
	}
	defer body.Close()
	name := strs.Filled(file.Name, filepath.Base(file.Path), "file")
	var uploaded struct {
		Files []struct {
			ID string `json:"id"`
		} `json:"file_infos"`
	}
	err = wire.Form(ctx, b.client, b.base+"/api/v4/files", b.header(), map[string]string{"channel_id": place.ID},
		[]wire.Part{{Field: "files", Name: name, Type: file.MIME, Body: body}}, &uploaded)
	if err != nil {
		return "", err
	}
	if len(uploaded.Files) == 0 {
		return "", errors.New("Mattermost upload response did not include a file ID.")
	}
	return uploaded.Files[0].ID, nil
}

// Edit patches an existing post with the first split chunk and posts any overflow chunks as follow-up messages.
func (b *bot) Edit(ctx context.Context, place gateway.Chat, id string, out gateway.Outgoing) error {
	text, calls := b.called(out.Text, out.Mentions)
	parts := b.split(linked(text, out.Buttons))
	if len(parts) == 0 {
		parts = []string{""}
	}
	if err := b.call(ctx, http.MethodPut, "/posts/"+url.PathEscape(id)+"/patch", map[string]any{"message": parts[0],
		"props": b.props(out, calls)}, nil); err != nil {
		return err
	}
	for _, part := range parts[1:] {
		if _, err := b.post(ctx, place, map[string]any{"channel_id": place.ID, "message": part}, false); err != nil {
			return err
		}
	}
	return nil
}

// split divides text into chunks fitting the server's MaxPostSize rune limit.
func (b *bot) split(text string) []string {
	return gateway.Split(text, limitOf(b.link.Config), func(part string) string { return part }, utf8.RuneCountInString)
}

func (b *bot) Delete(ctx context.Context, _ gateway.Chat, id string) error {
	return b.call(ctx, http.MethodDelete, "/posts/"+url.PathEscape(id), nil, nil)
}

// Typing sends a typing indicator for the channel or thread.
func (b *bot) Typing(ctx context.Context, place gateway.Chat) error {
	body := map[string]any{"channel_id": place.ID}
	if place.Thread != "" {
		body["parent_id"] = place.Thread
	}
	return b.call(ctx, http.MethodPost, "/users/me/typing", body, nil)
}

func (b *bot) React(ctx context.Context, _ gateway.Chat, id, emoji string) error {
	name, ok := named(emoji)
	if !ok {
		return unnamed(emoji)
	}
	return b.call(ctx, http.MethodPost, "/reactions", map[string]any{"user_id": b.id, "post_id": id, "emoji_name": name}, nil)
}

func (b *bot) Unreact(ctx context.Context, _ gateway.Chat, id, emoji string) error {
	name, ok := named(emoji)
	if !ok {
		return unnamed(emoji)
	}
	return b.call(ctx, http.MethodDelete, "/users/me/posts/"+url.PathEscape(id)+"/reactions/"+url.PathEscape(name), nil, nil)
}

// Pin pins a post in its channel.
func (b *bot) Pin(ctx context.Context, _ gateway.Chat, id string) error {
	return b.call(ctx, http.MethodPost, "/posts/"+url.PathEscape(id)+"/pin", nil, nil)
}

func (b *bot) Unpin(ctx context.Context, _ gateway.Chat, id string) error {
	return b.call(ctx, http.MethodPost, "/posts/"+url.PathEscape(id)+"/unpin", nil, nil)
}

// Thread attaches a thread root post ID to place.
func (b *bot) Thread(_ context.Context, place gateway.Chat, under, _ string) (gateway.Chat, error) {
	if under == "" {
		return gateway.Chat{}, errors.New("Mattermost thread requires a root post ID.")
	}
	place.Thread = under
	return place, nil
}

// Fetch downloads an attachment file from the Mattermost API.
func (b *bot) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, b.base+"/api/v4/files/"+url.PathEscape(file.ID), nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+b.token)
	response, err := b.client.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode/100 != 2 {
		response.Body.Close()
		return nil, fmt.Errorf("Mattermost returned %s while downloading the file.", response.Status)
	}
	return response.Body, nil
}

// Confidential reports that a direct chat here reaches only the person in it (a D channel with one person; G channels arrive as group chats), so /login may post a sign-in link and code
// there.
func (b *bot) Confidential(chat gateway.Chat) bool { return chat.Kind == gateway.Direct }
