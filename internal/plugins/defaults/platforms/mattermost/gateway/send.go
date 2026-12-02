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

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most threads remembered as gone, past which the memory starts over
const goneKept = 512

// Posts the message into the chat's thread when it has one, with its files uploaded and attached five to a post, as the server takes no
// more on one, the text and the choices going with the first. The people the text calls are called by their names on the server, and any
// other name written in it calls nobody, as what the agent writes is no call to whoever it names. A message for one person alone is shown
// to them alone where the server lets the bot, and posted in the chat where it does not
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

// The text with each person it calls written as the server calls them, by their user name, and whether it calls anyone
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

// The user name of a person, from the alias that calls them on the server; empty where none is known
func handle(person gateway.Person) string {
	for _, alias := range person.Aliases {
		if name, ok := strings.CutPrefix(alias, "@"); ok && name != "" {
			return name
		}
	}
	return ""
}

// What a post carries beside its text: that the names in it call nobody, unless it calls people on purpose, and the choices under it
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

// The text with the buttons that open an address written under it as links, as a post of Mattermost has no such buttons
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

// Shows a message to one person alone: the answer of a slash command at the address the server gave with it, or a post only the person
// it is for sees, which the server lets a bot make where its account may. False when neither was done, so it is posted in the chat
func (b *bot) private(ctx context.Context, place gateway.Chat, out gateway.Outgoing, text string) bool {
	if address := b.answerTo(out.Reply); address != "" {
		asking, cancel := context.WithTimeout(ctx, callLimit)
		err := wire.JSON(asking, b.client, http.MethodPost, address, nil, map[string]any{"response_type": "ephemeral", "text": text}, nil)
		cancel()
		if err == nil {
			return true
		}
		b.link.Log().Debug().Err(err).Msg("The answer of a slash command could not be shown to the one who typed it alone")
	}
	if out.To.ID == "" {
		return false
	}
	shown := map[string]any{"channel_id": place.ID, "message": text}
	if place.Thread != "" {
		shown["root_id"] = place.Thread
	}
	if err := b.call(ctx, http.MethodPost, "/posts/ephemeral", map[string]any{"user_id": out.To.ID, "post": shown}, nil); err != nil {
		b.link.Log().Debug().Err(err).Msg("A notice could not be shown to one person alone, so it is posted in the chat")
		return false
	}
	return true
}

// Posts into the chat's thread when it has one. The thread of an answer can be gone, its first post taken out: the answer then goes into
// the channel, the first post of it with a line that says so, as the person waits for it, and so does every later post of it, a reply
// that grows being the answer from its first post. Anything else written in a thread that is gone, such as the lines of what the reply
// does, is given up for good, as no later try mends it
func (b *bot) post(ctx context.Context, place gateway.Chat, body map[string]any, answer bool) (string, error) {
	var posted post
	if place.Thread != "" && b.lost(place.Thread) {
		if !answer {
			return "", gateway.Refuse(errors.New("The thread the post was for is gone."))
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
			return "", gateway.Refuse(fmt.Errorf("The thread the post was for is gone: %w", err))
		}
		b.link.Log().Warn().Str("channel", place.ID).Str("thread", place.Thread).
			Msg("The thread of an answer is gone, so the answer goes into the channel")
		delete(body, "root_id")
		text, _ := body["message"].(string)
		body["message"] = strings.TrimSpace("The thread this answers is gone, so the answer is posted here.\n\n" + text)
		err = b.call(ctx, http.MethodPost, "/posts", body, &posted)
	}
	if err != nil {
		return "", err
	}
	return posted.ID, nil
}

// Whether the thread was found gone
func (b *bot) lost(thread string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.gone[thread]
}

// Whether the server refused a post for the thread it names, which no longer has its first post. The server names the root of the thread
// in such a refusal, so one that names the post alone, such as one of a message too long, is none
func rootless(err error) bool {
	said := strings.ToLower(err.Error())
	names := func(words ...string) bool {
		return slices.ContainsFunc(words, func(word string) bool { return strings.Contains(said, word) })
	}
	return names("root_id", "rootid", "root id", "thread") && names("invalid", "not found", "does not exist", "missing")
}

// Uploads a file to the channel and gives the id the server keeps it under, again after the wait the server names where it turned the
// upload away for coming too often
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

// Uploads a file to the channel once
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
		return "", errors.New("The Mattermost server kept no file of the upload.")
	}
	return uploaded.Files[0].ID, nil
}

// Changes the text of a post the bot wrote and the choices under it, the names in it calling only the people it calls on purpose
func (b *bot) Edit(ctx context.Context, _ gateway.Chat, id string, out gateway.Outgoing) error {
	text, calls := b.called(out.Text, out.Mentions)
	return b.call(ctx, http.MethodPut, "/posts/"+url.PathEscape(id)+"/patch", map[string]any{"message": linked(text, out.Buttons),
		"props": b.props(out, calls)}, nil)
}

func (b *bot) Delete(ctx context.Context, _ gateway.Chat, id string) error {
	return b.call(ctx, http.MethodDelete, "/posts/"+url.PathEscape(id), nil, nil)
}

// Shows that the bot is writing, which the server keeps showing for a few seconds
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

// Pins a post in its channel
func (b *bot) Pin(ctx context.Context, _ gateway.Chat, id string) error {
	return b.call(ctx, http.MethodPost, "/posts/"+url.PathEscape(id)+"/pin", nil, nil)
}

func (b *bot) Unpin(ctx context.Context, _ gateway.Chat, id string) error {
	return b.call(ctx, http.MethodPost, "/posts/"+url.PathEscape(id)+"/unpin", nil, nil)
}

// A thread of Mattermost is the post it hangs under, so starting one under a post is answering there
func (b *bot) Thread(_ context.Context, place gateway.Chat, under, _ string) (gateway.Chat, error) {
	if under == "" {
		return gateway.Chat{}, errors.New("A thread of Mattermost starts under a post.")
	}
	place.Thread = under
	return place, nil
}

// Reads the bytes of a file a person posted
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
		return nil, fmt.Errorf("The Mattermost server answered %s for the file.", response.Status)
	}
	return response.Body, nil
}
