package gateway

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// QQ message, file, and button action type constants.
const (
	asText, asMarkdown, asTyping, asMedia          = 0, 2, 6, 7
	keptImage, keptVideo, keptVoice, keptFile      = 1, 2, 3, 4
	opensAddress, sendsBack, anyone, mostButtonRow = 0, 1, 2, 5
)

// QQ button styles and shared choice group ID.
const (
	grey, blue  = 0, 1
	choiceGroup = "choices"
)

// style maps gateway button styles to QQ button style codes.
func style(look string) int {
	if look == gateway.ButtonStop {
		return grey
	}
	return blue
}

// mostButtons is the maximum button rows per QQ message.
const mostButtons = 5

// sequences wraps outbound msg_seq values to avoid collisions across restarts.
const sequences = 65536

// Typing indicator duration and refresh interval.
const (
	typingSeconds = 60
	typingAgain   = 50 * time.Second
)

// hashedStart is the prefix length for QQ's md5_10m upload checksum.
const hashedStart = 10_002_432

// QQ file upload quota and part-processing error codes.
const (
	spentToday = 40093002
	pieceAgain = 40093001
)

// Default and maximum retry durations while waiting for uploaded parts.
const (
	pieceLimit = 2 * time.Minute
	pieceMost  = 10 * time.Minute
)

// Upload concurrency cap, retry count, and per-part PUT timeout.
const (
	mostPieces = 10
	moreTries  = 2
	pieceTime  = 5 * time.Minute
)

// uploadLimit caps QQ file uploads at 100 MiB.
const uploadLimit = 100 << 20

// target returns the REST message and file paths for chat; guild chats have no file path.
func target(chat gateway.Chat) (messages, files string) {
	switch {
	case strings.HasSuffix(chat.ID, inGroup):
		base := "/v2/groups/" + url.PathEscape(strings.TrimSuffix(chat.ID, inGroup))
		return base + "/messages", base
	case strings.HasSuffix(chat.ID, inChannel):
		return "/channels/" + url.PathEscape(strings.TrimSuffix(chat.ID, inChannel)) + "/messages", ""
	case strings.HasSuffix(chat.ID, inGuild):
		return "/dms/" + url.PathEscape(strings.TrimSuffix(chat.ID, inGuild)) + "/messages", ""
	}
	base := "/v2/users/" + url.PathEscape(chat.ID)
	return base + "/messages", base
}

// settled wraps non-retryable 4xx QQ errors in gateway.Refuse.
func settled(err error) error {
	if failed, ok := errors.AsType[*refusal](err); ok && failed.Status/100 == 4 && failed.Status != http.StatusTooManyRequests {
		return gateway.Refuse(err)
	}
	return err
}

// next returns the next outbound msg_seq value.
func (b *bot) next() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.counter++
	return b.counter%sequences + 1
}

// post sends a message payload, replying to the latest message first and falling back to a proactive send if refused.
func (b *bot) post(ctx context.Context, chat gateway.Chat, body map[string]any, reply string) (string, error) {
	messages, files := target(chat)
	b.mu.Lock()
	answered := strs.Filled(reply, b.last[chat.ID])
	b.mu.Unlock()
	// Guild channels and direct messages do not use msg_seq numbering
	if files != "" {
		body["msg_seq"] = b.next()
	}
	var sent struct {
		ID string `json:"id"`
	}
	if answered != "" {
		body["msg_id"] = answered
		err := b.call(ctx, http.MethodPost, messages, body, &sent)
		if _, refused := errors.AsType[*refusal](err); !refused {
			return strs.Filled(sent.ID, strs.Random(12)), err
		}
		delete(body, "msg_id")
	}
	if err := b.call(ctx, http.MethodPost, messages, body, &sent); err != nil {
		// QQ forbidding the bot to post in a chat means it lost the chat for good, so scheduled deliveries stop trying it until it is
		// reached again.
		if refused, ok := errors.AsType[*refusal](err); ok && refused.Status == http.StatusForbidden {
			return "", gateway.RefuseGone(err)
		}
		return "", settled(err)
	}
	return strs.Filled(sent.ID, strs.Random(12)), nil
}

// keyboard builds QQ button rows and a plain-text fallback line for choices.
func keyboard(rows [][]gateway.Button) (map[string]any, string) {
	var out []map[string]any
	var labels []string
	count := 0
	for _, row := range rows {
		var buttons []map[string]any
		for _, button := range row {
			count++
			labels = append(labels, button.Label)
			shown := map[string]any{"id": fmt.Sprintf("b%d", count), "render_data": map[string]any{"label": button.Label,
				"visited_label": button.Label, "style": style(button.Style)}}
			if button.URL != "" {
				shown["action"] = map[string]any{"type": opensAddress, "data": button.URL, "permission": map[string]int{"type": anyone}}
			} else {
				shown["action"] = map[string]any{"type": sendsBack, "data": button.Data, "permission": map[string]int{"type": anyone},
					"click_limit": 1}
				shown["group_id"] = choiceGroup
			}
			buttons = append(buttons, shown)
			if len(buttons) == mostButtonRow {
				out = append(out, map[string]any{"buttons": buttons})
				buttons = nil
			}
		}
		if len(buttons) > 0 {
			out = append(out, map[string]any{"buttons": buttons})
		}
	}
	if len(out) == 0 {
		return nil, ""
	}
	return map[string]any{"content": map[string]any{"rows": out}}, "Answer with one of: " + strings.Join(labels, ", ")
}

// say sends text and buttons using Markdown where permitted, falling back to plain text.
func (b *bot) say(ctx context.Context, chat gateway.Chat, out gateway.Outgoing) (string, error) {
	_, files := target(chat)
	keys, named := keyboard(out.Buttons)
	b.mu.Lock()
	rich := b.markdown && files != ""
	b.mu.Unlock()
	if rich {
		body := map[string]any{"msg_type": asMarkdown, "markdown": map[string]string{"content": out.Text}}
		if keys != nil {
			body["keyboard"] = keys
		}
		id, err := b.post(ctx, chat, body, out.Reply)
		if _, refused := errors.AsType[*gateway.Refusal](err); !refused {
			return id, err
		}
		b.mu.Lock()
		b.markdown = false
		b.mu.Unlock()
		b.link.Log().Info().Err(err).Msg("QQ rejected Markdown; switching to plain text replies")
	}
	plain := func(text, reply string) map[string]any {
		body := map[string]any{"content": text}
		if files != "" {
			body["msg_type"] = asText
			// Plain text supports message_reference quotes.
			if reply != "" {
				body["message_reference"] = map[string]string{"message_id": reply}
			}
		}
		return body
	}
	text, reply := markup.Render(out.Text, markup.Plain), out.Reply
	if named != "" {
		// Send options separately if appending them exceeds messageLimit.
		if joined := strings.TrimSpace(text + "\n\n" + named); utf8.RuneCountInString(joined) <= messageLimit || strings.TrimSpace(text) == "" {
			text = joined
		} else {
			if _, err := b.post(ctx, chat, plain(text, reply), reply); err != nil {
				return "", err
			}
			text, reply = named, ""
		}
	}
	return b.post(ctx, chat, plain(text, reply), reply)
}

// Send delivers text, buttons, and file attachments to chat.
func (b *bot) Send(ctx context.Context, chat gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	var sent gateway.Sent
	if out.Text != "" || len(out.Buttons) > 0 {
		id, err := b.say(ctx, chat, out)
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

// linked formats a remote file URL and optional caption as text.
func linked(file gateway.File) string {
	return strings.TrimSpace(file.Caption + "\n" + file.URL)
}

// file uploads or registers a file with QQ and posts the resulting media message.
func (b *bot) file(ctx context.Context, chat gateway.Chat, file gateway.File) (string, error) {
	_, base := target(chat)
	name := strs.Filled(file.Name, filepath.Base(file.Path), "file")
	if base == "" {
		if file.URL != "" && file.Path == "" {
			return b.post(ctx, chat, map[string]any{"content": linked(file)}, "")
		}
		return "", gateway.Refuse(errors.New("QQ accepts bot files in direct chats and groups, but not in guild " +
			"channels."))
	}
	kind := keptFile
	switch file.Kind {
	case gateway.Image, gateway.Sticker, gateway.Animation:
		kind = keptImage
	case gateway.Video:
		kind = keptVideo
	case gateway.Voice:
		kind = keptVoice
	}
	var kept struct {
		Info string `json:"file_info"`
	}
	if file.Path == "" {
		if err := b.fetched(ctx, base, file.URL, name, kind, &kept); err != nil {
			b.link.Log().Info().Err(err).Msg("QQ could not fetch remote file; sending URL instead")
			return b.post(ctx, chat, map[string]any{"content": linked(file), "msg_type": asText}, "")
		}
	} else if err := b.upload(ctx, base, file.Path, name, kind, &kept); err != nil {
		return "", err
	}
	if kept.Info == "" {
		return "", errors.New("QQ accepted the file without returning file_info.")
	}
	body := map[string]any{"msg_type": asMedia, "media": map[string]string{"file_info": kept.Info}}
	if caption := strings.TrimSpace(file.Caption); caption != "" {
		body["content"] = caption
	}
	return b.post(ctx, chat, body, "")
}

// fetched asks QQ to pull a remote file URL, retrying transient errors.
func (b *bot) fetched(ctx context.Context, base, address, name string, kind int, kept any) error {
	body := map[string]any{"file_type": kind, "url": address, "srv_send_msg": false}
	if kind == keptFile {
		body["file_name"] = name
	}
	for try := 0; ; try++ {
		err := settled(b.call(ctx, http.MethodPost, base+"/files", body, kept))
		if err == nil {
			return nil
		}
		if _, refused := errors.AsType[*gateway.Refusal](err); refused || try == moreTries || ctx.Err() != nil {
			return fmt.Errorf("QQ failed to fetch remote file: %w", err)
		}
		if !wire.Sleep(ctx, time.Duration(3*(try+1))*time.Second/2) {
			return ctx.Err()
		}
	}
}

// layout describes QQ's chunked upload plan.
type layout struct {
	ID      string  `json:"upload_id"`
	Size    int64   `json:"block_size"`
	Parts   []piece `json:"parts"`
	List    []piece `json:"part_list"`
	Workers int     `json:"concurrency"`
	Retry   float64 `json:"retry_timeout"`
}

// piece describes a single chunk in a QQ upload plan.
type piece struct {
	Index   int    `json:"part_index"`
	Number  int    `json:"index"`
	URL     string `json:"presigned_url"`
	Address string `json:"url"`
	Size    int64  `json:"block_size"`
}

// unwrapped extracts the inner data field from a QQ response if present.
func unwrapped(answer json.RawMessage) json.RawMessage {
	var wrapped struct {
		Data json.RawMessage `json:"data"`
	}
	if json.Unmarshal(answer, &wrapped) == nil && len(wrapped.Data) > 0 && string(wrapped.Data) != "null" {
		return wrapped.Data
	}
	return answer
}

// upload performs a chunked file upload to QQ.
func (b *bot) upload(ctx context.Context, base, path, name string, kind int, kept any) error {
	source, err := os.Open(path)
	if err != nil {
		return err
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return err
	}
	if info.Size() > uploadLimit {
		return gateway.Refuse(fmt.Errorf("File size %s exceeds QQ's %s limit.", strs.Size(float64(info.Size())),
			strs.Size(uploadLimit)))
	}
	if info.Size() == 0 {
		return gateway.Refuse(errors.New("Cannot upload an empty file to QQ."))
	}
	whole, start, sha := md5.New(), md5.New(), sha1.New()
	if _, err := io.Copy(io.MultiWriter(whole, sha), io.TeeReader(io.LimitReader(source, hashedStart), start)); err != nil {
		return err
	}
	if _, err := io.Copy(io.MultiWriter(whole, sha), source); err != nil {
		return err
	}
	var answer json.RawMessage
	err = b.call(ctx, http.MethodPost, base+"/upload_prepare", map[string]any{"file_type": kind, "file_name": name, "file_size": info.Size(),
		"md5": hex.EncodeToString(whole.Sum(nil)), "sha1": hex.EncodeToString(sha.Sum(nil)), "md5_10m": hex.EncodeToString(start.Sum(nil))},
		&answer)
	if failed, ok := errors.AsType[*refusal](err); ok && failed.code() == spentToday {
		return gateway.Refuse(fmt.Errorf("Reached QQ's daily file quota; %s (%s) was not sent. Try again tomorrow.",
			name, strs.Size(float64(info.Size()))))
	}
	if err != nil {
		return settled(fmt.Errorf("QQ upload preparation failed: %w", err))
	}
	var plan layout
	if err := json.Unmarshal(unwrapped(answer), &plan); err != nil {
		return fmt.Errorf("Invalid QQ upload plan: %w", err)
	}
	parts := slices.Concat(plan.Parts, plan.List)
	if plan.ID == "" || len(parts) == 0 || plan.Size <= 0 {
		return errors.New("Invalid QQ upload plan.")
	}
	patience := pieceLimit
	if plan.Retry > 0 {
		patience = min(time.Duration(plan.Retry*float64(time.Second)), pieceMost)
	}
	// Cancel remaining part uploads on the first failure.
	putting, stop := context.WithCancel(ctx)
	defer stop()
	queue := make(chan piece, len(parts))
	for _, part := range parts {
		queue <- part
	}
	close(queue)
	failures := make(chan error, len(parts))
	var group sync.WaitGroup
	for range min(max(plan.Workers, 1), mostPieces, len(parts)) {
		group.Go(func() {
			for part := range queue {
				if err := b.put(putting, base, source, info.Size(), plan, part, patience); err != nil {
					failures <- err
					stop()
					return
				}
			}
		})
	}
	group.Wait()
	select {
	case err := <-failures:
		return err
	default:
	}
	var done json.RawMessage
	for try := 0; ; try++ {
		err := settled(b.call(ctx, http.MethodPost, base+"/files", map[string]string{"upload_id": plan.ID}, &done))
		if err == nil {
			break
		}
		if _, refused := errors.AsType[*gateway.Refusal](err); refused || try == moreTries || ctx.Err() != nil {
			return fmt.Errorf("QQ upload finalization failed: %w", err)
		}
		if !wire.Sleep(ctx, time.Duration(2<<try)*time.Second) {
			return ctx.Err()
		}
	}
	// Empty responses leave kept unchanged so the caller reports missing file_info.
	if err := json.Unmarshal(unwrapped(done), kept); err != nil && len(bytes.TrimSpace(done)) > 0 {
		return fmt.Errorf("Failed to decode QQ upload response: %w", err)
	}
	return nil
}

// put uploads one chunk to its presigned URL and registers completion with QQ.
func (b *bot) put(ctx context.Context, base string, source *os.File, size int64, plan layout, part piece, patience time.Duration) error {
	index := part.Index
	if index == 0 {
		index = part.Number
	}
	length := plan.Size
	if part.Size > 0 {
		length = part.Size
	}
	offset := int64(index-1) * plan.Size
	if offset < 0 || offset >= size {
		return errors.New("QQ upload part offset exceeds file size.")
	}
	data := make([]byte, min(length, size-offset))
	if n, err := source.ReadAt(data, offset); n < len(data) {
		return err
	}
	for try := 0; ; try++ {
		putting, cancel := context.WithTimeout(ctx, pieceTime)
		request, err := http.NewRequestWithContext(putting, http.MethodPut, strs.Filled(part.URL, part.Address), bytes.NewReader(data))
		if err == nil {
			err = wire.Do(b.client, request, nil)
		}
		cancel()
		if err == nil {
			break
		}
		if try == moreTries || ctx.Err() != nil {
			return fmt.Errorf("Failed uploading file chunk to QQ: %w", err)
		}
		if !wire.Sleep(ctx, time.Duration(1<<try)*time.Second) {
			return ctx.Err()
		}
	}
	sum := md5.Sum(data)
	told := map[string]any{"upload_id": plan.ID, "part_index": index, "block_size": len(data), "md5": hex.EncodeToString(sum[:])}
	// Poll upload_part_finish while QQ reports the chunk is not yet visible.
	for began := time.Now(); ; {
		err := b.call(ctx, http.MethodPost, base+"/upload_part_finish", told, nil)
		if err == nil {
			return nil
		}
		if failed, ok := errors.AsType[*refusal](err); !ok || failed.code() != pieceAgain || time.Since(began) > patience {
			return settled(fmt.Errorf("QQ rejected file chunk completion: %w", err))
		}
		if !wire.Sleep(ctx, time.Second) {
			return ctx.Err()
		}
	}
}

// Typing sends a throttled typing notification for C2C chats with a recent message.
func (b *bot) Typing(ctx context.Context, chat gateway.Chat) error {
	messages, files := target(chat)
	b.mu.Lock()
	last, shown := b.last[chat.ID], b.typed[chat.ID]
	if files == "" || last == "" || !strings.HasPrefix(messages, "/v2/users/") || time.Since(shown) < typingAgain {
		b.mu.Unlock()
		return nil
	}
	b.typed[chat.ID] = time.Now()
	b.mu.Unlock()
	err := b.call(ctx, http.MethodPost, messages, map[string]any{"msg_type": asTyping, "msg_id": last, "msg_seq": b.next(),
		"input_notify": map[string]int{"input_type": 1, "input_second": typingSeconds}}, nil)
	if err != nil {
		b.mu.Lock()
		delete(b.typed, chat.ID)
		b.mu.Unlock()
	}
	return err
}

// React adds an emoji reaction to a guild channel message.
func (b *bot) React(ctx context.Context, chat gateway.Chat, target, emoji string) error {
	return b.mark(ctx, http.MethodPut, chat, target, emoji)
}

// Unreact removes an emoji reaction from a guild channel message.
func (b *bot) Unreact(ctx context.Context, chat gateway.Chat, target, emoji string) error {
	return b.mark(ctx, http.MethodDelete, chat, target, emoji)
}

// mark adds or removes a single-rune Unicode emoji or numeric QQ face ID reaction.
func (b *bot) mark(ctx context.Context, method string, chat gateway.Chat, target, emoji string) error {
	channel, ok := strings.CutSuffix(chat.ID, inChannel)
	if !ok {
		return gateway.Refuse(errors.New("QQ only supports reactions in guild channels."))
	}
	// Strip variation selector U+FE0F.
	key := strings.ReplaceAll(strings.TrimSpace(emoji), string(rune(0xfe0f)), "")
	symbols := []rune(key)
	path := "/channels/" + url.PathEscape(channel) + "/messages/" + url.PathEscape(target) + "/reactions/"
	switch {
	case len(symbols) == 1 && symbols[0] > unicode.MaxASCII:
		path += fmt.Sprintf("2/%d", symbols[0])
	case key != "" && strings.Trim(key, "0123456789") == "":
		path += "1/" + key
	default:
		return gateway.Refuse(fmt.Errorf("QQ reactions require a single emoji or numeric face ID; got %q.", emoji))
	}
	return settled(b.call(ctx, method, path, nil, nil))
}

// Confidential reports that a direct chat here reaches only the person in it (a c2c chat or a guild direct message with one person), so /login may post a sign-in link and code
// there.
func (b *bot) Confidential(chat gateway.Chat) bool { return chat.Kind == gateway.Direct }
