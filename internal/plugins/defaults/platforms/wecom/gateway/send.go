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
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Largest image, video, voice message and file WeCom takes from a bot, and the size of the pieces a file is uploaded in
const (
	imageLimit = 10 << 20
	videoLimit = 10 << 20
	voiceLimit = 2 << 20
	fileLimit  = 20 << 20
	pieceSize  = 512 << 10
)

// Most a reply that is still being written holds, in bytes. How long after its last change it is closed when nothing says it is whole;
// how many changes of it WeCom takes. And how long after it began WeCom takes changes of it
const (
	streamLimit = 20480
	closeAfter  = 5 * time.Minute
	mostFrames  = 85
	streamFor   = 330 * time.Second
)

// What the id of a message that shows a reply still being written starts with, before the request it answers and its own id
const growing = "s|"

// Wraps a refusal of WeCom's, which no later try mends, so the host gives the message up
func settled(err error) error {
	if _, refused := errors.AsType[*refusal](err); refused {
		return gateway.Refuse(err)
	}
	return err
}

// What the chat is told of a file that went as a document though it was of another kind, empty for one that went as its kind
func demoted(file gateway.File, name, kind string, size int64) string {
	if kind != "file" {
		return ""
	}
	switch file.Kind {
	case gateway.Image, gateway.Sticker, gateway.Animation:
		return fmt.Sprintf("%s went as a file, as WeCom shows no image of more than %s.", name, strs.Size(imageLimit))
	case gateway.Video:
		if size > videoLimit {
			return fmt.Sprintf("%s went as a file, as WeCom shows no video of more than %s.", name, strs.Size(videoLimit))
		}
		return name + " went as a file, as WeCom shows only MP4 videos in the chat."
	case gateway.Voice:
		if strings.EqualFold(filepath.Ext(name), ".amr") {
			return fmt.Sprintf("%s went as a file, as WeCom plays no voice message of more than %s.", name, strs.Size(voiceLimit))
		}
		return name + " went as a file, as WeCom plays only AMR recordings as voice messages."
	}
	return ""
}

// The request a reply to the message, or to the chat's last message, goes out under. Empty when none is remembered
func (b *bot) answering(chat gateway.Chat, reply string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if request := b.requests[reply]; request != "" {
		return request
	}
	return b.last[chat.ID]
}

// Posts text into the chat: as the answer to the user's message where one is remembered, otherwise on the bot's own accord
func (b *bot) say(ctx context.Context, chat gateway.Chat, text, reply string) (string, error) {
	body := map[string]any{"msgtype": "markdown", "markdown": map[string]string{"content": text}}
	if request := b.answering(chat, reply); request != "" {
		if _, err := b.request(ctx, respond, request, body); err == nil {
			return "m|" + strs.Random(12), nil
		}
	}
	// An answer WeCom no longer takes is no reason to lose the reply
	body["chatid"] = chat.ID
	id := push + "-" + strs.Random(16)
	if _, err := b.request(ctx, push, id, body); err != nil {
		return "", settled(err)
	}
	return "m|" + id, nil
}

// Posts the message. The text of a reply that is still being written goes into a message that grows with it, which WeCom has one of
// for each message of a user's. Any other text is posted whole, the lines of the tools at work among it, and each file by its kind
func (b *bot) Send(ctx context.Context, chat gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	var sent gateway.Sent
	if out.Text != "" {
		id := ""
		// The one stream of a user's message is the reply's: lines of progress that grow too go as messages of their own
		if out.Growing && out.Role != gateway.Progress {
			id = b.open(ctx, chat, out.Text, out.Reply)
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
		// What became of a file that went as another kind is said after it
		if note != "" {
			if told, err := b.say(ctx, chat, note, ""); err == nil {
				sent.IDs = append(sent.IDs, told)
			}
		}
	}
	return sent, nil
}

// Starts a reply that grows in the answer to a user's message: empty when no message waits for an answer, or when the one that does
// was answered this way before
func (b *bot) open(ctx context.Context, chat gateway.Chat, text, reply string) string {
	request := b.answering(chat, reply)
	b.mu.Lock()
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

// Writes the reply as it stands into its message, the last time to close it. A change past those WeCom takes of one reply waits for
// its last form, and a reply written for longer than WeCom takes changes of it is given up, so the host posts it again once it is whole
func (b *bot) grow(ctx context.Context, id, text string, last bool) error {
	b.mu.Lock()
	one := b.streams[id]
	b.mu.Unlock()
	if one == nil {
		return gateway.Refuse(errors.New("WeCom lets a reply be changed only while it is being written."))
	}
	for len(text) > streamLimit {
		_, size := utf8.DecodeLastRuneInString(text)
		text = text[:len(text)-size]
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
			return gateway.Refuse(errors.New("WeCom takes changes to a reply only for a few minutes, so the reply is posted again once it is whole."))
		}
		if spent {
			return nil
		}
	}
	_, err := b.request(ctx, respond, one.request, map[string]any{"msgtype": "stream", "stream": map[string]any{"id": one.id, "finish": last,
		"content": text}})
	if failed, ok := errors.AsType[*refusal](err); ok && (expired[failed.code] || last) {
		// A reply WeCom closed by itself can be written on no more, and one that is being closed needs no more
		b.forget(id)
		if last {
			return nil
		}
	}
	if err != nil {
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

// Lets go of a reply that can be written on no more
func (b *bot) forget(id string) {
	b.mu.Lock()
	if one := b.streams[id]; one != nil && one.timer != nil {
		one.timer.Stop()
	}
	delete(b.streams, id)
	b.mu.Unlock()
}

// Changes the text of a reply that is still being written
func (b *bot) Edit(ctx context.Context, _ gateway.Chat, target string, out gateway.Outgoing) error {
	if !strings.HasPrefix(target, growing) {
		return gateway.Refuse(errors.New("WeCom lets a reply be changed only while it is being written."))
	}
	return b.grow(ctx, target, out.Text, false)
}

// Closes a reply that took its last form, so WeCom no longer shows it as being written
func (b *bot) Settle(ctx context.Context, _ gateway.Chat, target string) error {
	b.mu.Lock()
	one := b.streams[target]
	b.mu.Unlock()
	if one == nil {
		return nil
	}
	return b.grow(ctx, target, one.content, true)
}

// Uploads a file in pieces over the socket and posts the message that shows it, with what the chat is told of a file that went as a
// document though it was of another kind. An image, video or voice message past what WeCom takes of its kind goes as a document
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
		return "", "", gateway.Refuse(fmt.Errorf("The file is more than the %s WeCom takes.", strs.Size(fileLimit)))
	}
	if len(data) == 0 {
		return "", "", gateway.Refuse(errors.New("The file is empty, and WeCom does not accept empty files."))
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
		return "", "", errors.New("WeCom gave no id to upload the file under.")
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
		return "", "", errors.New("WeCom accepted the file but did not return its reference.")
	}
	kind = strs.Filled(upload.Type, kind)
	id := push + "-" + strs.Random(16)
	shown := map[string]any{"chatid": chat.ID, "msgtype": kind, kind: map[string]string{"media_id": upload.Media}}
	if _, err := b.request(ctx, push, id, shown); err != nil {
		return "", "", settled(err)
	}
	return "m|" + id, note, nil
}
