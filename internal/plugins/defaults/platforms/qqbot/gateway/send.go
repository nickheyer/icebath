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

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Kinds of message QQ takes, and kinds of file it keeps
const (
	asText, asMarkdown, asTyping, asMedia          = 0, 2, 6, 7
	keptImage, keptVideo, keptVoice, keptFile      = 1, 2, 3, 4
	opensAddress, sendsBack, anyone, mostButtonRow = 0, 1, 2, 5
)

// How QQ draws a button, grey or blue, and the group the choices of one message share, so that a press of one greys the others
const (
	grey, blue  = 0, 1
	choiceGroup = "choices"
)

// How a button of the look is drawn: grey for one that refuses, blue for any other choice
func style(look string) int {
	if look == gateway.ButtonStop {
		return grey
	}
	return blue
}

// Most choices one message carries: QQ shows five rows of buttons, and a message of many choices has one choice to a row
const mostButtons = 5

// The numbers the messages to a chat carry go round within this many, starting where the clock stands, so a bot started again does not
// number an answer the way it numbered one it sent before
const sequences = 65536

// How long QQ shows that an answer is being written, and how soon it is shown again in a chat
const (
	typingSeconds = 60
	typingAgain   = 50 * time.Second
)

// How many bytes of a file the hash of its start covers, which QQ asks for beside the hash of the whole
const hashedStart = 10_002_432

// Codes QQ answers with when the bot sent all the files it may send today, and when it has yet to see a piece of an upload it was told of
const (
	spentToday = 40093002
	pieceAgain = 40093001
)

// How long QQ is told of a piece again while it has yet to see it, unless it names a time of its own, and the longest time it may name
const (
	pieceLimit = 2 * time.Minute
	pieceMost  = 10 * time.Minute
)

// Most pieces put at once however many QQ allows, how many times more putting a piece, finishing an upload or handing QQ the address of
// a file is tried after it failed, and how long putting one piece may take
const (
	mostPieces = 10
	moreTries  = 2
	pieceTime  = 5 * time.Minute
)

// Largest file that is sent
const uploadLimit = 100 << 20

// Where a chat is written to: the path of its messages and of its files, by what its id ends in. A chat of a guild takes no files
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

// Wraps a refusal no later try mends, so the host gives the message up
func settled(err error) error {
	if failed, ok := errors.AsType[*refusal](err); ok && failed.Status/100 == 4 && failed.Status != http.StatusTooManyRequests {
		return gateway.Refuse(err)
	}
	return err
}

// The number the next message to a chat carries
func (b *bot) next() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.counter++
	return b.counter%sequences + 1
}

// Posts one message into the chat. It goes as an answer to the message named, or to the chat's last, since QQ lets a bot write on its
// own accord only a few times a month. An answer QQ no longer takes for its age goes on the bot's own accord after all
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
		return "", settled(err)
	}
	return strs.Filled(sent.ID, strs.Random(12)), nil
}

// The choices under a message as QQ's rows of buttons, and as a line of text for where QQ shows none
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

// Posts text into the chat with the choices under it. Markdown and buttons go where QQ shows them, in chats with one person and in
// groups of a bot that may write Markdown. Elsewhere the text goes plain, its marks taken out and the choices named in a line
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
		b.link.Log().Info().Err(err).Msg("QQ refused the bot's Markdown, so its replies are sent as plain text")
	}
	plain := func(text, reply string) map[string]any {
		body := map[string]any{"content": text}
		if files != "" {
			body["msg_type"] = asText
			// Plain text refers to the message it answers, which Markdown can't do
			if reply != "" {
				body["message_reference"] = map[string]string{"message_id": reply}
			}
		}
		return body
	}
	text, reply := markup.Render(out.Text, markup.Plain), out.Reply
	if named != "" {
		// The line of choices is sent separately when it would take the text past messageLimit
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

// Posts the message: its text with its choices, then each file by its kind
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

// A file with an address of its own as a message that names the address, under its caption
func linked(file gateway.File) string {
	return strings.TrimSpace(file.Caption + "\n" + file.URL)
}

// Hands a file to QQ and posts the message that shows it with its caption: a file with an address of its own is fetched by QQ itself,
// its address sent in its place when QQ can't fetch it, and one of this computer is uploaded in pieces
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
			b.link.Log().Info().Err(err).Msg("QQ could not fetch a file, so its address is sent")
			return b.post(ctx, chat, map[string]any{"content": linked(file), "msg_type": asText}, "")
		}
	} else if err := b.upload(ctx, base, file.Path, name, kind, &kept); err != nil {
		return "", err
	}
	if kept.Info == "" {
		return "", errors.New("QQ accepted the file but did not return its reference.")
	}
	body := map[string]any{"msg_type": asMedia, "media": map[string]string{"file_info": kept.Info}}
	if caption := strings.TrimSpace(file.Caption); caption != "" {
		body["content"] = caption
	}
	return b.post(ctx, chat, body, "")
}

// Has QQ fetch a file from its address, tried again a little later while QQ fails for what a later try may mend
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
			return fmt.Errorf("QQ would not fetch the file: %w", err)
		}
		if !wire.Sleep(ctx, time.Duration(3*(try+1))*time.Second/2) {
			return ctx.Err()
		}
	}
}

// How QQ lays an upload out: its id, the size of each piece, the pieces, how many may be put at once, and how many seconds QQ may take to
// see a piece it was told of. QQ names the pieces by either of two names
type layout struct {
	ID      string  `json:"upload_id"`
	Size    int64   `json:"block_size"`
	Parts   []piece `json:"parts"`
	List    []piece `json:"part_list"`
	Workers int     `json:"concurrency"`
	Retry   float64 `json:"retry_timeout"`
}

// One piece of an upload, as QQ lays the upload out: its number and where it is put, each by either of two names, and its size when it
// is not the size of every piece
type piece struct {
	Index   int    `json:"part_index"`
	Number  int    `json:"index"`
	URL     string `json:"presigned_url"`
	Address string `json:"url"`
	Size    int64  `json:"block_size"`
}

// What QQ answered, out of the data some of its answers come wrapped in
func unwrapped(answer json.RawMessage) json.RawMessage {
	var wrapped struct {
		Data json.RawMessage `json:"data"`
	}
	if json.Unmarshal(answer, &wrapped) == nil && len(wrapped.Data) > 0 && string(wrapped.Data) != "null" {
		return wrapped.Data
	}
	return answer
}

// Uploads a file of this computer in the pieces QQ asks for: QQ is told what is coming, the pieces are put where QQ says, side by side as
// far as QQ allows, and each is told to QQ once it is there. At the end QQ says what the file is named by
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
		return gateway.Refuse(fmt.Errorf("The file is %s, more than the %s that is sent to QQ.", strs.Size(float64(info.Size())),
			strs.Size(uploadLimit)))
	}
	if info.Size() == 0 {
		return gateway.Refuse(errors.New("The file is empty, and QQ does not accept empty files."))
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
		return gateway.Refuse(fmt.Errorf("The bot reached QQ's daily file limit, so %s, which is %s, was not sent. It can be sent "+
			"again tomorrow.", name, strs.Size(float64(info.Size()))))
	}
	if err != nil {
		return settled(fmt.Errorf("QQ would not take the file: %w", err))
	}
	var plan layout
	if err := json.Unmarshal(unwrapped(answer), &plan); err != nil {
		return fmt.Errorf("QQ did not say how to upload the file: %w", err)
	}
	parts := slices.Concat(plan.Parts, plan.List)
	if plan.ID == "" || len(parts) == 0 || plan.Size <= 0 {
		return errors.New("QQ did not say how to upload the file.")
	}
	patience := pieceLimit
	if plan.Retry > 0 {
		patience = min(time.Duration(plan.Retry*float64(time.Second)), pieceMost)
	}
	// The first piece that fails ends the upload, and the pieces still being put with it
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
			return fmt.Errorf("QQ did not take the file: %w", err)
		}
		if !wire.Sleep(ctx, time.Duration(2<<try)*time.Second) {
			return ctx.Err()
		}
	}
	// An answer of nothing leaves the name unknown, which the caller says
	if err := json.Unmarshal(unwrapped(done), kept); err != nil && len(bytes.TrimSpace(done)) > 0 {
		return fmt.Errorf("QQ did not say what the file is named by: %w", err)
	}
	return nil
}

// Puts one piece of the file where QQ says, again a little later while that fails, and tells QQ it is there, again for as long as QQ
// may take to see it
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
		return errors.New("QQ laid the upload out in pieces the file does not have.")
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
			return fmt.Errorf("A piece of the file could not be put where QQ keeps it: %w", err)
		}
		if !wire.Sleep(ctx, time.Duration(1<<try)*time.Second) {
			return ctx.Err()
		}
	}
	sum := md5.Sum(data)
	told := map[string]any{"upload_id": plan.ID, "part_index": index, "block_size": len(data), "md5": hex.EncodeToString(sum[:])}
	// QQ may not have seen the piece yet when it is told of it, and says so with a code of its own
	for began := time.Now(); ; {
		err := b.call(ctx, http.MethodPost, base+"/upload_part_finish", told, nil)
		if err == nil {
			return nil
		}
		if failed, ok := errors.AsType[*refusal](err); !ok || failed.code() != pieceAgain || time.Since(began) > patience {
			return settled(fmt.Errorf("QQ did not take a piece of the file: %w", err))
		}
		if !wire.Sleep(ctx, time.Second) {
			return ctx.Err()
		}
	}
}

// Shows that an answer is being written, which QQ shows in a chat with one person as an answer to their last message for a minute, so
// it is shown again only once that minute nears its end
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

// Marks a message of a guild's channel with the emoji, the only place QQ lets a bot mark messages
func (b *bot) React(ctx context.Context, chat gateway.Chat, target, emoji string) error {
	return b.mark(ctx, http.MethodPut, chat, target, emoji)
}

// Takes the bot's mark off a message
func (b *bot) Unreact(ctx context.Context, chat gateway.Chat, target, emoji string) error {
	return b.mark(ctx, http.MethodDelete, chat, target, emoji)
}

// Puts a mark on a message or takes it off: an emoji of one character, or the number of one of QQ's own faces
func (b *bot) mark(ctx context.Context, method string, chat gateway.Chat, target, emoji string) error {
	channel, ok := strings.CutSuffix(chat.ID, inChannel)
	if !ok {
		return gateway.Refuse(errors.New("QQ only supports reactions in guild channels."))
	}
	// The mark that asks for an emoji in color is no part of which emoji it is
	key := strings.ReplaceAll(strings.TrimSpace(emoji), string(rune(0xfe0f)), "")
	symbols := []rune(key)
	path := "/channels/" + url.PathEscape(channel) + "/messages/" + url.PathEscape(target) + "/reactions/"
	switch {
	case len(symbols) == 1 && symbols[0] > unicode.MaxASCII:
		path += fmt.Sprintf("2/%d", symbols[0])
	case key != "" && strings.Trim(key, "0123456789") == "":
		path += "1/" + key
	default:
		return gateway.Refuse(fmt.Errorf("QQ marks a message with a single emoji or the number of one of its own faces, which %q is not.",
			emoji))
	}
	return settled(b.call(ctx, method, path, nil, nil))
}
