package gateway

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Media upload size caps and chunk size for WeCom bot messages.
const (
	imageLimit = 10 << 20
	videoLimit = 10 << 20
	voiceLimit = 2 << 20
	fileLimit  = 20 << 20
	pieceSize  = 512 << 10
)

// Streaming limits: WeCom caps streams at 20,480 bytes (messageLimit keeps messages under 16,000 bytes),
// 85 frames per stream, and 330 seconds total duration. closeAfter bounds idle stream auto-settlement.
const (
	closeAfter = 5 * time.Minute
	mostFrames = 85
	streamFor  = 330 * time.Second
)

// growing prefixes message IDs representing active streaming replies.
const growing = "s|"

// settled wraps WeCom API errors as permanent *gateway.Refusal failures.
func settled(err error) error {
	if _, refused := errors.AsType[*refusal](err); refused {
		return gateway.Refuse(err)
	}
	return err
}

// demoted returns a notice explaining why a media file was sent as a generic file instead of its native type.
func demoted(file gateway.File, name, kind string, size int64) string {
	if kind != "file" {
		return ""
	}
	switch file.Kind {
	case gateway.Image, gateway.Sticker, gateway.Animation:
		return fmt.Sprintf("%s was sent as a file because WeCom shows images only up to %s.", name, strs.Size(imageLimit))
	case gateway.Video:
		if size > videoLimit {
			return fmt.Sprintf("%s was sent as a file because WeCom shows videos only up to %s.", name, strs.Size(videoLimit))
		}
		return name + " was sent as a file because WeCom shows only MP4 videos in the chat."
	case gateway.Voice:
		if strings.EqualFold(filepath.Ext(name), ".amr") {
			return fmt.Sprintf("%s was sent as a file because WeCom plays voice messages only up to %s.", name, strs.Size(voiceLimit))
		}
		return name + " was sent as a file because WeCom plays only AMR recordings as voice messages."
	}
	return ""
}

// answering returns the stored incoming req_id for reply or the chat's most recent message, if any.
func (b *bot) answering(chat gateway.Chat, reply string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if request := b.requests[reply]; request != "" {
		return request
	}
	return b.last[chat.ID]
}

// say posts markdown text as a reply to an incoming req_id or proactively via aibot_send_msg.
func (b *bot) say(ctx context.Context, chat gateway.Chat, text, reply string) (string, error) {
	body := map[string]any{"msgtype": "markdown", "markdown": map[string]string{"content": text}}
	if request := b.answering(chat, reply); request != "" {
		if _, err := b.request(ctx, respond, request, body); err == nil {
			return "m|" + strs.Random(12), nil
		}
	}
	// Fall back to proactive push if the reply req_id was rejected or unavailable.
	body["chatid"] = chat.ID
	id := push + "-" + strs.Random(16)
	if _, err := b.request(ctx, push, id, body); err != nil {
		return "", settled(err)
	}
	return "m|" + id, nil
}

// Send delivers text (using an active stream for growing non-progress replies) and uploaded files.
func (b *bot) Send(ctx context.Context, chat gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	var sent gateway.Sent
	if out.Text != "" {
		id := ""
		// Reserve the single per-request stream for the main reply rather than progress updates. A whole reply sent at once fills the
		// bubble Typing opened, so no empty bubble is left beside it.
		switch {
		case out.Growing && out.Role != gateway.Progress:
			id = b.open(ctx, chat, out.Text, out.Reply)
		case out.Role == gateway.Answer:
			id = b.fill(ctx, chat, out.Text, out.Reply)
		}
		if id == "" {
			var err error
			if id, err = b.say(ctx, chat, out.Text, out.Reply); err != nil {
				return sent, err
			}
		}
		sent.IDs = append(sent.IDs, id)
	}
	for _, file := range out.Files {
		id, note, err := b.send(ctx, chat, file)
		if err != nil {
			return sent, err
		}
		sent.IDs = append(sent.IDs, id)
		// Post a follow-up note if the file type was downgraded to a generic file.
		if note != "" {
			if told, err := b.say(ctx, chat, note, ""); err == nil {
				sent.IDs = append(sent.IDs, told)
			}
		}
	}
	return sent, nil
}

// Typing opens the reply stream of the chat's pending request with an empty frame, the bubble WeCom shows while a reply is written,
// so the person sees it before the first word. The request's first growing send adopts the open stream instead of opening another. A
// failed seed leaves the request to ordinary sends.
func (b *bot) Typing(ctx context.Context, chat gateway.Chat) error {
	request := b.answering(chat, "")
	b.mu.Lock()
	if request == "" || b.used[request] || b.seeded[request] != "" {
		b.mu.Unlock()
		return nil
	}
	one := &stream{request: request, id: strs.Random(24), began: time.Now()}
	id := growing + request + "|" + one.id
	b.streams[id], b.seeded[request] = one, id
	b.mu.Unlock()
	if err := b.grow(ctx, id, "", false); err != nil {
		b.mu.Lock()
		delete(b.streams, id)
		delete(b.seeded, request)
		b.mu.Unlock()
		return err
	}
	return nil
}

// Finished closes a stream Typing opened for the chat's pending request when the reply ended without using it (it said nothing, or
// chose silence), so the bubble does not stay open until its idle timer.
func (b *bot) Finished(ctx context.Context, chat gateway.Chat) {
	request := b.answering(chat, "")
	b.mu.Lock()
	id := b.seeded[request]
	delete(b.seeded, request)
	b.mu.Unlock()
	if id == "" {
		return
	}
	if err := b.grow(ctx, id, "", true); err != nil {
		b.link.Log().Debug().Err(err).Msg("Could not close an unused WeCom reply bubble")
	}
}

// fill finishes the stream Typing opened for the request reply answers with text, returning its ID, or empty when no unused stream is
// open for the request or WeCom refused it.
func (b *bot) fill(ctx context.Context, chat gateway.Chat, text, reply string) string {
	request := b.answering(chat, reply)
	b.mu.Lock()
	id := b.seeded[request]
	if id == "" || b.used[request] {
		b.mu.Unlock()
		return ""
	}
	delete(b.seeded, request)
	b.used[request] = true
	b.mu.Unlock()
	// The text goes out as an update first, which reports a refusal; the closing frame after it is best effort, as Settle's is.
	if err := b.grow(ctx, id, text, false); err != nil {
		b.forget(id)
		return ""
	}
	if err := b.grow(ctx, id, text, true); err != nil {
		b.link.Log().Debug().Err(err).Msg("Could not close a WeCom reply bubble")
	}
	return id
}

// open starts a streaming reply for the chat's pending request ID, returning empty if unavailable or already used. A stream Typing
// opened for the request is adopted.
func (b *bot) open(ctx context.Context, chat gateway.Chat, text, reply string) string {
	request := b.answering(chat, reply)
	b.mu.Lock()
	if id := b.seeded[request]; id != "" && !b.used[request] {
		delete(b.seeded, request)
		b.used[request] = true
		b.mu.Unlock()
		if err := b.grow(ctx, id, text, false); err == nil {
			return id
		}
		b.forget(id)
		return ""
	}
	taken := request == "" || b.used[request]
	if !taken {
		b.used[request] = true
	}
	b.mu.Unlock()
	if taken {
		return ""
	}
	one := &stream{request: request, id: strs.Random(24), began: time.Now()}
	id := growing + request + "|" + one.id
	b.mu.Lock()
	b.streams[id] = one
	b.mu.Unlock()
	if err := b.grow(ctx, id, text, false); err != nil {
		b.mu.Lock()
		delete(b.streams, id)
		b.mu.Unlock()
		return ""
	}
	return id
}

// grow pushes a stream update or closes the stream when last is true.
func (b *bot) grow(ctx context.Context, id, text string, last bool) error {
	b.mu.Lock()
	one := b.streams[id]
	b.mu.Unlock()
	if one == nil {
		return gateway.Refuse(errors.New("WeCom only supports editing replies while streaming is active."))
	}
	if !last {
		b.mu.Lock()
		old, spent := time.Since(one.began) >= streamFor, one.frames >= mostFrames
		if spent && !old {
			one.content = text
		}
		b.mu.Unlock()
		if old {
			b.forget(id)
			return gateway.Refuse(errors.New("WeCom streaming window expired; the complete reply will be posted when finished."))
		}
		if spent {
			return nil
		}
	}
	_, err := b.request(ctx, respond, one.request, map[string]any{"msgtype": "stream", "stream": map[string]any{"id": one.id, "finish": last,
		"content": text}})
	if failed, ok := errors.AsType[*refusal](err); ok && (slices.Contains(expired, failed.code) || last) {
		// Drop streams closed by WeCom or already being finalized.
		b.forget(id)
		if last {
			return nil
		}
	}
	if err != nil {
		if last {
			// A closing frame that failed leaves the stream with nothing to close it later, so it is dropped with its idle timer.
			b.forget(id)
		}
		return settled(err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	one.content = text
	one.frames++
	if one.timer != nil {
		one.timer.Stop()
	}
	if last {
		delete(b.streams, id)
		return nil
	}
	one.timer = time.AfterFunc(closeAfter, func() {
		ctx, cancel := context.WithTimeout(b.link.Context(), answerLimit)
		defer cancel()
		b.Settle(ctx, gateway.Chat{}, id)
	})
	return nil
}

// forget stops the idle timer and removes stream id from active tracking.
func (b *bot) forget(id string) {
	b.mu.Lock()
	b.drop(id)
	b.mu.Unlock()
}

// drop stops the idle timer of stream id and removes it from active tracking. Callers hold b.mu.
func (b *bot) drop(id string) {
	if one := b.streams[id]; one != nil && one.timer != nil {
		one.timer.Stop()
	}
	delete(b.streams, id)
}

// unseed drops the stream Typing opened for request, if it is still unused. Callers hold b.mu.
func (b *bot) unseed(request string) {
	if id := b.seeded[request]; id != "" {
		delete(b.seeded, request)
		b.drop(id)
	}
}

// unseedAll drops every stream Typing opened that no reply used yet. A stream opened on a socket that closed cannot be finished on
// the next one, so a reply after a reconnect starts its own.
func (b *bot) unseedAll() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for request := range b.seeded {
		b.unseed(request)
	}
}

// Edit updates an active streaming reply with new text.
func (b *bot) Edit(ctx context.Context, _ gateway.Chat, target string, out gateway.Outgoing) error {
	if !strings.HasPrefix(target, growing) {
		return gateway.Refuse(errors.New("WeCom only supports editing replies while streaming is active."))
	}
	return b.grow(ctx, target, out.Text, false)
}

// Settle marks an active streaming reply as finished.
func (b *bot) Settle(ctx context.Context, _ gateway.Chat, target string) error {
	b.mu.Lock()
	one := b.streams[target]
	b.mu.Unlock()
	if one == nil {
		return nil
	}
	return b.grow(ctx, target, one.content, true)
}

// send uploads a file in chunks over the WebSocket and sends it to chat, demoting oversized media to generic files.
func (b *bot) send(ctx context.Context, chat gateway.Chat, file gateway.File) (string, string, error) {
	body, _, err := b.link.Open(ctx, file)
	if err != nil {
		return "", "", err
	}
	data, err := io.ReadAll(io.LimitReader(body, fileLimit+1))
	body.Close()
	if err != nil {
		return "", "", err
	}
	if len(data) > fileLimit {
		return "", "", gateway.Refuse(fmt.Errorf("File exceeds WeCom's %s upload limit.", strs.Size(fileLimit)))
	}
	if len(data) == 0 {
		return "", "", gateway.Refuse(errors.New("Cannot upload an empty file to WeCom."))
	}
	name := strs.Filled(file.Name, filepath.Base(file.Path), "file")
	kind := "file"
	switch {
	case (file.Kind == gateway.Image || file.Kind == gateway.Sticker || file.Kind == gateway.Animation) && len(data) <= imageLimit:
		kind = "image"
	case file.Kind == gateway.Video && len(data) <= videoLimit:
		kind = "video"
	case file.Kind == gateway.Voice && len(data) <= voiceLimit && strings.EqualFold(filepath.Ext(name), ".amr"):
		kind = "voice"
	}
	note := demoted(file, name, kind, int64(len(data)))
	sum := md5.Sum(data)
	pieces := (len(data) + pieceSize - 1) / pieceSize
	begun, err := b.request(ctx, "aibot_upload_media_init", "upload-"+strs.Random(16), map[string]any{"type": kind, "filename": name,
		"total_size": len(data), "total_chunks": pieces, "md5": hex.EncodeToString(sum[:])})
	if err != nil {
		return "", "", settled(err)
	}
	var upload struct {
		ID    string `json:"upload_id"`
		Media string `json:"media_id"`
		Type  string `json:"type"`
	}
	if json.Unmarshal(begun.Body, &upload); upload.ID == "" {
		return "", "", errors.New("WeCom did not return an upload ID.")
	}
	for index := 0; index < pieces; index++ {
		piece := data[index*pieceSize : min((index+1)*pieceSize, len(data))]
		if _, err := b.request(ctx, "aibot_upload_media_chunk", "upload-"+strs.Random(16), map[string]any{"upload_id": upload.ID,
			"chunk_index": index, "base64_data": base64.StdEncoding.EncodeToString(piece)}); err != nil {
			return "", "", settled(err)
		}
	}
	done, err := b.request(ctx, "aibot_upload_media_finish", "upload-"+strs.Random(16), map[string]string{"upload_id": upload.ID})
	if err != nil {
		return "", "", settled(err)
	}
	if json.Unmarshal(done.Body, &upload); upload.Media == "" {
		return "", "", errors.New("WeCom upload finished without returning a media_id.")
	}
	kind = strs.Filled(upload.Type, kind)
	id := push + "-" + strs.Random(16)
	shown := map[string]any{"chatid": chat.ID, "msgtype": kind, kind: map[string]string{"media_id": upload.Media}}
	if _, err := b.request(ctx, push, id, shown); err != nil {
		return "", "", settled(err)
	}
	return "m|" + id, note, nil
}

// Confidential reports that a direct chat here reaches only the person in it (a single chat with one person), so /login may post a sign-in link and code
// there.
func (b *bot) Confidential(chat gateway.Chat) bool { return chat.Kind == gateway.Direct }
