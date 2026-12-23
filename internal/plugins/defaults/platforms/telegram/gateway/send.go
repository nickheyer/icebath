package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	telegramconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Patterns for stripping Telegram HTML tags and unwrapping anchor hrefs on plain-text fallback.
var (
	tag    = lazyRegexp(`</?(?:b|i|s|u|a|code|pre|blockquote|tg-spoiler)(?:\s[^>]*)?>`)
	anchor = lazyRegexp(`<a\s+href="([^"]*)"[^>]*>(.*?)</a>`)
)

// Telegram callback_data byte limit and max stored long-payload entries.
const (
	carryLimit = 64
	carriedMax = 1024
)

// nearest returns the map from unsupported reaction emoji to the closest emoji in Telegram's built-in set.
var nearest = sync.OnceValue(func() map[string]string {
	return map[string]string{"✅": "👍", "✔️": "👍", "❌": "👎", "🚫": "👎", "⚠️": "🤔", "⏳": "👀", "🤖": "👾"}
})

// markable lists Telegram's supported standard bot reaction emoji.
var markable = []string{"👍", "👎", "❤", "🔥", "🥰", "👏", "😁", "🤔", "🤯", "😱", "🤬", "😢", "🎉", "🤩", "🤮", "💩", "🙏", "👌", "🕊", "🤡", "🥱",
	"🥴", "😍", "🐳", "❤‍🔥", "🌚", "🌭", "💯", "🤣", "⚡", "🍌", "🏆", "💔", "🤨", "😐", "🍓", "🍾", "💋", "🖕", "😈", "😴", "😭", "🤓", "👻",
	"👨‍💻", "👀", "🎃", "🙈", "😇", "😨", "🤝", "✍", "🤗", "🫡", "🎅", "🎄", "☃", "💅", "🤪", "🗿", "🆒", "💘", "🙉", "🦄", "😘", "💊", "🙊",
	"😎", "👾", "🤷‍♂", "🤷", "🤷‍♀", "😡"}

// retypeEvery throttles re-sending typing indicators after interim/streaming messages.
const retypeEvery = 2 * time.Second

// target resolves a chat ID to an integer ID, migrated supergroup ID, or @username.
func (b *bot) target(id string) any {
	b.mu.Lock()
	if moved, ok := b.moved[id]; ok {
		id = moved
	}
	b.mu.Unlock()
	if number, err := strconv.ParseInt(id, 10, 64); err == nil {
		return number
	}
	if strings.HasPrefix(id, "@") {
		return id
	}
	return "@" + id
}

// within adds thread routing parameters (business connection, channel DM topic, or forum topic > 1) to params.
// Telegram requires omitting message_thread_id for General topic 1.
func within(params map[string]any, thread string) {
	if connection, ok := business(thread); ok {
		params["business_connection_id"] = connection
	} else if topic, ok := directTopic(thread); ok {
		params["direct_messages_topic_id"] = topic
	} else if number, err := strconv.ParseInt(thread, 10, 64); err == nil && number > 1 {
		params["message_thread_id"] = number
	}
}

// addressed builds common Bot API parameters for chat target, thread, reply target, notification setting, and inline buttons.
func (b *bot) addressed(place gateway.Chat, out gateway.Outgoing) map[string]any {
	params := map[string]any{"chat_id": b.target(place.ID)}
	within(params, place.Thread)
	if reply, err := strconv.ParseInt(out.Reply, 10, 64); err == nil && reply > 0 {
		params["reply_parameters"] = map[string]any{"message_id": reply, "allow_sending_without_reply": true}
	}
	if out.Silent {
		params["disable_notification"] = true
	}
	if keys := b.keyboard(out.Buttons); keys != nil {
		params["reply_markup"] = keys
	}
	return params
}

// keyboard encodes button rows as a Telegram inline_keyboard, substituting short tokens for payloads exceeding 64 bytes.
func (b *bot) keyboard(rows [][]gateway.Button) map[string]any {
	if len(rows) == 0 {
		return nil
	}
	var out [][]map[string]any
	for _, row := range rows {
		var keys []map[string]any
		for _, button := range row {
			key := map[string]any{"text": button.Label}
			if button.URL != "" {
				key["url"] = button.URL
			} else {
				key["callback_data"] = b.carry(button.Data)
			}
			keys = append(keys, key)
		}
		out = append(out, keys)
	}
	return map[string]any{"inline_keyboard": out}
}

// carry returns data directly if within carryLimit, or stores it under a short token, reusing the token data already has.
func (b *bot) carry(data string) string {
	if len(data) <= carryLimit {
		return data
	}
	b.mu.Lock()
	for word, whole := range b.carried {
		if whole == data {
			b.mu.Unlock()
			return word
		}
	}
	word := "~" + strs.Token(24)
	b.carried[word] = data
	b.carrying = append(b.carrying, word)
	for len(b.carrying) > carriedMax {
		delete(b.carried, b.carrying[0])
		b.carrying = b.carrying[1:]
	}
	b.mu.Unlock()
	return word
}

// uncarried resolves a callback token back to its full payload data, or returns data as-is.
func (b *bot) uncarried(data string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if whole, ok := b.carried[data]; ok {
		return whole
	}
	return data
}

// unreadable reports whether Telegram rejected a message due to invalid HTML entities.
func unreadable(err error) bool {
	refused, ok := errors.AsType[*failure](err)
	return ok && refused.Code == 400 && strings.Contains(strings.ToLower(refused.Description), "can't parse entities")
}

// bare strips HTML tags from text while preserving link URLs in parentheses (except tg://user mention links).
func bare(text string) string {
	links, tags := anchor(), tag()
	text = links.ReplaceAllStringFunc(text, func(found string) string {
		parts := links.FindStringSubmatch(found)
		words := tags.ReplaceAllString(parts[2], "")
		switch {
		case strings.HasPrefix(parts[1], "tg://user"):
			return words
		case words != "" && html.UnescapeString(words) != html.UnescapeString(parts[1]):
			return words + " (" + parts[1] + ")"
		}
		return parts[1]
	})
	return html.UnescapeString(tags.ReplaceAllString(text, ""))
}

// mentionable reports whether called needs a tg://user link to trigger a Telegram notification
// (numeric user ID with non-empty text that is not already the user's @username).
func mentionable(called gateway.Mention) bool {
	words := strings.TrimSpace(called.Text)
	if number, err := strconv.ParseInt(called.Person.ID, 10, 64); err != nil || number <= 0 || words == "" {
		return false
	}
	return !strings.HasPrefix(words, "@") || !slices.ContainsFunc(called.Person.Aliases, func(alias string) bool {
		return strings.EqualFold(alias, words)
	})
}

// mentioned wraps the first standalone occurrence of each mentionable name outside links/code in a tg://user HTML link.
func mentioned(text string, mentions []gateway.Mention) string {
	for _, called := range mentions {
		if !mentionable(called) {
			continue
		}
		inside := 0
		for at := 0; at < len(text); {
			if text[at] == '<' {
				end := strings.IndexByte(text[at:], '>')
				if end < 0 {
					break
				}
				name, _, _ := strings.Cut(strings.TrimPrefix(strings.ToLower(text[at+1:at+end]), "/"), " ")
				if name == "a" || name == "code" || name == "pre" {
					if strings.HasPrefix(text[at:], "</") {
						inside--
					} else {
						inside++
					}
				}
				at += end + 1
				continue
			}
			stop := strings.IndexByte(text[at:], '<')
			if stop < 0 {
				stop = len(text) - at
			}
			if found := alone(text[:at+stop], called.Text, at); inside == 0 && found >= 0 {
				text = text[:found] + `<a href="tg://user?id=` + called.Person.ID + `">` + called.Text + "</a>" + text[found+len(called.Text):]
				break
			}
			at += stop
		}
	}
	return text
}

// mentionedMarkdown wraps the first standalone occurrence of each mentionable name outside Markdown code/links in a tg://user link.
func mentionedMarkdown(markdown string, mentions []gateway.Mention) string {
	for _, called := range mentions {
		if !mentionable(called) {
			continue
		}
		fenced, code, brackets, target := false, false, 0, false
		for at := 0; at < len(markdown); at++ {
			switch c := markdown[at]; {
			case (at == 0 || markdown[at-1] == '\n') && strings.HasPrefix(markdown[at:], "```"):
				fenced = !fenced
				at += 2
				continue
			case fenced:
				continue
			case c == '`':
				code = !code
				continue
			case code:
				continue
			case target:
				target = c != ')'
				continue
			case c == '[':
				brackets++
				continue
			case c == ']' && brackets > 0:
				brackets--
				if target = strings.HasPrefix(markdown[at+1:], "("); target {
					at++
				}
				continue
			case brackets > 0:
				continue
			}
			if strings.HasPrefix(markdown[at:], called.Text) && !wordy(markdown[:at], true) && !wordy(markdown[at+len(called.Text):], false) {
				markdown = markdown[:at] + "[" + called.Text + "](tg://user?id=" + called.Person.ID + ")" + markdown[at+len(called.Text):]
				break
			}
		}
	}
	return markdown
}

// alone finds the first whole-word match of target in text at or after from, or -1 if none.
func alone(text, target string, from int) int {
	if target == "" {
		return -1
	}
	for from <= len(text) {
		found := strings.Index(text[from:], target)
		if found < 0 {
			return -1
		}
		start, end := from+found, from+found+len(target)
		if !wordy(text[:start], true) && !wordy(text[end:], false) {
			return start
		}
		from = start + 1
	}
	return -1
}

// wordy reports whether the boundary rune of side (last if before, first otherwise) is a word character.
func wordy(side string, before bool) bool {
	r, _ := utf8.DecodeRuneInString(side)
	if before {
		r, _ = utf8.DecodeLastRuneInString(side)
	}
	return r != utf8.RuneError && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_')
}

// settled wraps non-retryable Bot API failures as *gateway.Refusal.
func settled(err error) error {
	refused, ok := errors.AsType[*failure](err)
	switch {
	case ok && refused.gone():
		return gateway.RefuseGone(err)
	case ok && refused.final():
		return gateway.Refuse(err)
	}
	return err
}

// Send posts text (falling back to plain text on HTML parse errors) and attached media/files,
// handling supergroup migrations and deleted forum topics automatically.
func (b *bot) Send(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	var sent gateway.Sent
	err := b.paced(ctx, place.ID, func() error {
		var err error
		sent, err = b.send(ctx, place, out)
		if _, maybe := errors.AsType[*unconfirmed](err); maybe {
			// The upload left and its answer was lost, so it may already be in the chat: report it sent rather than resend it.
			b.link.Log().Warn().Err(err).Str("chat", place.ID).Msg("Telegram did not confirm an upload that may already be in the chat")
			return nil
		}
		if refused, ok := errors.AsType[*failure](err); ok && refused.Migrated != 0 {
			b.mu.Lock()
			b.moved[place.ID] = strconv.FormatInt(refused.Migrated, 10)
			b.mu.Unlock()
			sent, err = b.send(ctx, place, out)
		}
		if refused, ok := errors.AsType[*failure](err); ok && refused.topicless() && place.Thread != "" && !marked(place.Thread) {
			name, gone := b.topics.madeName(place.ID, place.Thread), place.Thread
			b.topics.forget(place.ID, place.Thread)
			// A topic the bot created by name (a configured topic, or one a delivery addressed by name) that was deleted after it was
			// cached is created again once, so the message still lands in it. A topic configured by its ID cannot be made again.
			if name != "" {
				again, made := b.Topic(ctx, gateway.Chat{ID: place.ID, Kind: place.Kind, Scope: place.Scope, Title: place.Title}, name)
				if made == nil && again.Thread != "" && again.Thread != gone {
					b.link.Log().Warn().Str("chat", place.ID).Str("topic", name).Msg("Forum topic missing, created it again")
					place.Thread, place.Topic = again.Thread, again.Topic
					more, retried := b.send(ctx, place, out)
					sent.IDs, err = append(sent.IDs, more.IDs...), retried
					return err
				}
			}
			b.link.Log().Warn().Str("chat", place.ID).Str("topic", place.Thread).Msg("Forum topic missing, sending message to main chat")
			place.Thread, place.Topic = "", ""
			more, retried := b.send(ctx, place, out)
			sent.IDs, err = append(sent.IDs, more.IDs...), retried
		}
		return err
	})
	// Sending a message clears Telegram's typing indicator, so refresh it while a reply continues.
	if err == nil && (out.Role == gateway.Interim || out.Growing && out.Role == gateway.Answer) {
		b.retype(place)
	}
	// Index the buttons on the message that carries them, so each press can be bound to it.
	if err == nil && len(out.Buttons) > 0 {
		if first, parsed := strconv.ParseInt(sent.ID(), 10, 64); parsed == nil {
			b.cards.remember(place, first, b.buttonData(out.Buttons), bare(out.Text))
		}
	}
	return sent, settled(err)
}

// retype triggers a throttled asynchronous typing indicator for place.
func (b *bot) retype(place gateway.Chat) {
	key := place.ID + ":" + place.Thread
	b.mu.Lock()
	recent := time.Since(b.retyped[key]) < retypeEvery
	if !recent {
		for each, at := range b.retyped {
			if time.Since(at) >= retypeEvery {
				delete(b.retyped, each)
			}
		}
		b.retyped[key] = time.Now()
	}
	b.mu.Unlock()
	if !recent {
		go b.Typing(b.link.Context(), place)
	}
}

// Marks returns Telegram's supported reaction emoji set.
func (b *bot) Marks() []string {
	return markable
}

func (b *bot) send(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	var sent gateway.Sent
	posted := func(m *message) {
		if m != nil && m.ID != 0 {
			sent.IDs = append(sent.IDs, strconv.FormatInt(m.ID, 10))
		}
	}
	text := mentioned(out.Text, out.Mentions)
	// Media groups do not support inline keyboards, so send text with buttons as a separate message first.
	together := len(out.Files) > 1 && !slices.ContainsFunc(out.Files, func(file gateway.File) bool { return file.Kind != gateway.Image })
	captioned := len(out.Files) > 0 && text != "" && markup.UTF16(text) <= captionLimit && !(together && len(out.Buttons) > 0)
	if text != "" && !captioned {
		params := b.addressed(place, out)
		params["text"], params["parse_mode"] = text, "HTML"
		params["link_preview_options"] = map[string]any{"is_disabled": !b.link.Config.GetBool(telegramconfig.Previews)}
		var m message
		err := b.call(ctx, "sendMessage", params, &m)
		if unreadable(err) {
			delete(params, "parse_mode")
			params["text"] = bare(text)
			err = b.call(ctx, "sendMessage", params, &m)
		}
		if err != nil {
			return sent, err
		}
		posted(&m)
		// Attach buttons and reply reference only to the first message.
		out.Buttons, out.Reply = nil, ""
	}
	if together {
		caption := ""
		if captioned {
			caption = text
		}
		messages, err := b.album(ctx, place, out, caption)
		for i := range messages {
			posted(&messages[i])
		}
		return sent, err
	}
	for i, file := range out.Files {
		caption := ""
		if captioned && i == 0 {
			caption = text
		}
		m, err := b.file(ctx, place, out, file, caption)
		if err != nil {
			return sent, err
		}
		posted(m)
		out.Buttons, out.Reply = nil, ""
	}
	return sent, nil
}

// photo converts oversized or unsupported local images to JPEG and returns a cleanup callback.
func (b *bot) photo(file gateway.File) (gateway.File, func()) {
	if file.Path == "" {
		return file, func() {}
	}
	small, ok := b.shrunk(file.Path)
	if !ok {
		return file, func() {}
	}
	file.Name = strings.TrimSuffix(strs.Filled(file.Name, "photo"), filepath.Ext(file.Name)) + ".jpg"
	file.Path, file.MIME = small, "image/jpeg"
	if info, err := os.Stat(small); err == nil {
		file.Size = info.Size()
	}
	return file, func() { os.Remove(small) }
}

// oversized returns a permanent refusal if file exceeds the Bot API upload limit.
func (b *bot) oversized(file gateway.File) error {
	limit := int64(sendLimit)
	if b.local {
		limit = localSendLimit
	}
	if file.Size <= limit {
		return nil
	}
	said := fmt.Sprintf("%s exceeds Telegram's %s bot upload limit.", strs.Filled(file.Name, "The file"), strs.Size(float64(limit)))
	if !b.local {
		said += " A self-hosted Bot API server (Address in /settings telegram) supports files up to 2 GB."
	}
	return gateway.Refuse(errors.New(said))
}

// form converts call parameters into multipart form fields, JSON-encoding non-primitive values.
func form(params map[string]any) map[string]string {
	fields := map[string]string{}
	for name, value := range params {
		switch v := value.(type) {
		case string:
			fields[name] = v
		case int64:
			fields[name] = strconv.FormatInt(v, 10)
		case bool:
			fields[name] = strconv.FormatBool(v)
		default:
			fields[name] = string(encoded(v))
		}
	}
	return fields
}

// album sends multiple images together via sendMediaGroup with an optional caption on the first item.
func (b *bot) album(ctx context.Context, place gateway.Chat, out gateway.Outgoing, caption string) ([]message, error) {
	params := b.addressed(place, out)
	delete(params, "reply_markup")
	var media []map[string]any
	var files []enclosure
	for i, file := range out.Files {
		file, done := b.photo(file)
		defer done()
		if err := b.oversized(file); err != nil {
			return nil, err
		}
		item := map[string]any{"type": "photo", "media": file.URL}
		if file.Path != "" || file.URL == "" {
			field := "photo" + strconv.Itoa(i)
			item["media"] = "attach://" + field
			files = append(files, enclosure{part: wire.Part{Field: field, Name: strs.Filled(file.Name, field+".jpg"), Type: file.MIME},
				open: func() (io.ReadCloser, error) {
					opened, _, err := b.link.Open(ctx, file)
					return opened, err
				}})
		}
		if i == 0 && caption != "" {
			item["caption"], item["parse_mode"] = caption, "HTML"
		}
		media = append(media, item)
	}
	params["media"] = media
	var messages []message
	post := func() error {
		if len(files) == 0 {
			return b.call(ctx, "sendMediaGroup", params, &messages)
		}
		return b.upload(ctx, "sendMediaGroup", form(params), files, &messages)
	}
	err := b.retrying(ctx, "sendMediaGroup", post)
	if unreadable(err) && caption != "" {
		media[0]["caption"] = bare(caption)
		delete(media[0], "parse_mode")
		err = b.retrying(ctx, "sendMediaGroup", post)
	}
	return messages, err
}

// method maps a gateway file kind to the Telegram Bot API upload method and form field name.
func method(kind string) (string, string) {
	switch kind {
	case gateway.Image, gateway.Sticker:
		return "sendPhoto", "photo"
	case gateway.Voice:
		return "sendVoice", "voice"
	case gateway.Audio:
		return "sendAudio", "audio"
	case gateway.Video:
		return "sendVideo", "video"
	case gateway.Animation:
		return "sendAnimation", "animation"
	}
	return "sendDocument", "document"
}

// file sends a single attachment by URL (falling back to upload if Telegram cannot fetch it) or multipart upload,
// falling back to sendDocument if Telegram rejects the media format or dimensions.
func (b *bot) file(ctx context.Context, place gateway.Chat, out gateway.Outgoing, file gateway.File, caption string) (*message, error) {
	call, field := method(file.Kind)
	if call == "sendPhoto" {
		var done func()
		file, done = b.photo(file)
		defer done()
	}
	if err := b.oversized(file); err != nil {
		return nil, err
	}
	params := b.addressed(place, out)
	if caption != "" {
		params["caption"], params["parse_mode"] = caption, "HTML"
	}
	// Track media-specific fields to strip if falling back to sendDocument.
	var shown []string
	var covers []enclosure
	if file.Path != "" {
		switch call {
		case "sendVideo", "sendAnimation":
			measured := b.measured(ctx, file.Path)
			if measured.width > 0 && measured.height > 0 {
				params["width"], params["height"] = int64(measured.width), int64(measured.height)
				shown = append(shown, "width", "height")
			}
			if file.Seconds <= 0 {
				file.Seconds = measured.seconds
			}
			if cover := measured.cover; cover != "" {
				defer os.Remove(cover)
				params["thumbnail"] = "attach://cover"
				shown = append(shown, "thumbnail")
				covers = append(covers, enclosure{part: wire.Part{Field: "cover", Name: "cover.jpg", Type: "image/jpeg"},
					open: func() (io.ReadCloser, error) { return os.Open(cover) }})
			}
		case "sendVoice", "sendAudio":
			if file.Seconds <= 0 {
				file.Seconds = b.lasts(ctx, file.Path)
			}
		}
		// Telegram's music player shows the audio file's own artist, title, and cover art.
		if call == "sendAudio" {
			performer, title, cover := b.tagged(ctx, file.Path)
			if performer != "" {
				params["performer"] = performer
				shown = append(shown, "performer")
			}
			if title != "" {
				params["title"] = title
				shown = append(shown, "title")
			}
			if cover != "" {
				defer os.Remove(cover)
				params["thumbnail"] = "attach://cover"
				shown = append(shown, "thumbnail")
				covers = append(covers, enclosure{part: wire.Part{Field: "cover", Name: "cover.jpg", Type: "image/jpeg"},
					open: func() (io.ReadCloser, error) { return os.Open(cover) }})
			}
		}
	}
	if seconds := int64(file.Seconds + 0.5); seconds > 0 && (call == "sendVoice" || call == "sendAudio" || call == "sendVideo" ||
		call == "sendAnimation") {
		params["duration"] = seconds
		shown = append(shown, "duration")
	}
	var m message
	byAddress := file.Path == "" && file.URL != ""
	post := func(call, field string, extra []enclosure) error {
		if byAddress {
			params[field] = file.URL
			err := b.call(ctx, call, params, &m)
			refused, ok := errors.AsType[*failure](err)
			if !ok || !unfetched(refused) {
				return err
			}
			// Telegram could not fetch the URL directly, so stream and upload the bytes instead.
			delete(params, field)
		}
		body := enclosure{part: wire.Part{Field: field, Name: strs.Filled(file.Name, "file"), Type: file.MIME},
			open: func() (io.ReadCloser, error) {
				opened, _, err := b.link.Open(ctx, file)
				return opened, err
			}}
		return b.upload(ctx, call, form(params), append([]enclosure{body}, extra...), &m)
	}
	err := b.retrying(ctx, call, func() error { return post(call, field, covers) })
	if unreadable(err) {
		params["caption"] = bare(caption)
		delete(params, "parse_mode")
		err = b.retrying(ctx, call, func() error { return post(call, field, covers) })
	}
	if refused, ok := errors.AsType[*failure](err); ok && call != "sendDocument" && refused.Code == 400 && refused.Migrated == 0 && !refused.final() {
		delete(params, field)
		for _, name := range shown {
			delete(params, name)
		}
		err = b.retrying(ctx, "sendDocument", func() error { return post("sendDocument", "document", nil) })
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// unfetched reports whether Telegram failed to fetch a remote media URL.
func unfetched(refused *failure) bool {
	said := strings.ToLower(refused.Description)
	return refused.Code == http.StatusBadRequest && (strings.Contains(said, "failed to get http url content") ||
		strings.Contains(said, "wrong type of the web page content") || strings.Contains(said, "wrong file identifier/http url"))
}

// encoded serializes a complex form parameter to JSON.
func encoded(value any) []byte {
	data, _ := json.Marshal(value)
	return data
}

// Edit updates a posted message's text and inline buttons, ignoring no-op "message is not modified" errors.
func (b *bot) Edit(ctx context.Context, place gateway.Chat, id string, out gateway.Outgoing) error {
	number, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return gateway.Refuse(errors.New("Telegram message IDs must be numeric."))
	}
	text := mentioned(out.Text, out.Mentions)
	params := map[string]any{"chat_id": b.target(place.ID), "message_id": number, "text": text, "parse_mode": "HTML",
		"link_preview_options": map[string]any{"is_disabled": !b.link.Config.GetBool(telegramconfig.Previews)}}
	if connection, ok := business(place.Thread); ok {
		params["business_connection_id"] = connection
	}
	if keys := b.keyboard(out.Buttons); keys != nil {
		params["reply_markup"] = keys
	}
	err = b.paced(ctx, place.ID, func() error {
		err := b.call(ctx, "editMessageText", params, nil)
		if unreadable(err) {
			delete(params, "parse_mode")
			params["text"] = bare(text)
			err = b.call(ctx, "editMessageText", params, nil)
		}
		return err
	})
	if refused, ok := errors.AsType[*failure](err); ok && strings.Contains(strings.ToLower(refused.Description), "message is not modified") {
		err = nil
	}
	// An edit without buttons removes the card's keyboard, so its buttons leave the index too.
	if err == nil {
		if len(out.Buttons) > 0 {
			b.cards.remember(place, number, b.buttonData(out.Buttons), bare(out.Text))
		} else {
			b.cards.forget(place.ID, number)
		}
	}
	return settled(err)
}

// Delete deletes a message in a regular or business-account chat.
func (b *bot) Delete(ctx context.Context, place gateway.Chat, id string) error {
	number, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return gateway.Refuse(errors.New("Telegram message IDs must be numeric."))
	}
	b.cards.forget(place.ID, number)
	if connection, ok := business(place.Thread); ok {
		params := map[string]any{"business_connection_id": connection, "message_ids": []int64{number}}
		return settled(b.call(ctx, "deleteBusinessMessages", params, nil))
	}
	return settled(b.call(ctx, "deleteMessage", map[string]any{"chat_id": b.target(place.ID), "message_id": number}, nil))
}

// Typing sends a typing chat action unless suppressed or targeting a channel DM topic.
func (b *bot) Typing(ctx context.Context, place gateway.Chat) error {
	if _, direct := directTopic(place.Thread); direct || b.resting(place.ID) {
		return nil
	}
	params := map[string]any{"chat_id": b.target(place.ID), "action": "typing"}
	if connection, ok := business(place.Thread); ok {
		params["business_connection_id"] = connection
	} else if thread, err := strconv.ParseInt(place.Thread, 10, 64); err == nil && thread > 1 {
		params["message_thread_id"] = thread
	}
	err := b.call(ctx, "sendChatAction", params, nil)
	b.typed(place.ID, err)
	return err
}

// React sets the bot's reaction emoji on a message, mapping unsupported emoji to the closest Telegram option.
func (b *bot) React(ctx context.Context, place gateway.Chat, id, emoji string) error {
	if _, ok := business(place.Thread); ok {
		return gateway.Refuse(errors.New("Telegram bots cannot react to messages in business-account chats."))
	}
	if near, ok := nearest()[emoji]; ok {
		emoji = near
	}
	err := b.reaction(ctx, place, id, []map[string]any{{"type": "emoji", "emoji": emoji}})
	if refused, ok := errors.AsType[*failure](err); ok && strings.Contains(strings.ToLower(refused.Description), "reaction_invalid") {
		return gateway.Refuse(fmt.Errorf("Telegram does not support reaction %s. Supported emoji include 👍, 👎, ❤, 🔥, 🎉, 🤔, and 👀.",
			emoji))
	}
	return err
}

// Unreact removes the bot's reaction from a message.
func (b *bot) Unreact(ctx context.Context, place gateway.Chat, id, _ string) error {
	if _, ok := business(place.Thread); ok {
		return nil
	}
	return b.reaction(ctx, place, id, []map[string]any{})
}

// Pin silently pins a message in a chat (unsupported in business-account chats).
func (b *bot) Pin(ctx context.Context, place gateway.Chat, id string) error {
	return b.pinning(ctx, "pinChatMessage", place, id)
}

// Unpin unpins a message in a chat.
func (b *bot) Unpin(ctx context.Context, place gateway.Chat, id string) error {
	return b.pinning(ctx, "unpinChatMessage", place, id)
}

// pinning calls pinChatMessage or unpinChatMessage for a numeric message ID.
func (b *bot) pinning(ctx context.Context, method string, place gateway.Chat, id string) error {
	if _, ok := business(place.Thread); ok {
		return gateway.Refuse(errors.New("Telegram bots cannot pin messages in business-account chats."))
	}
	number, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return gateway.Refuse(fmt.Errorf("Invalid Telegram message ID %q: expected a number.", id))
	}
	params := map[string]any{"chat_id": b.target(place.ID), "message_id": number}
	if method == "pinChatMessage" {
		params["disable_notification"] = true
	}
	return b.call(ctx, method, params, nil)
}

func (b *bot) reaction(ctx context.Context, place gateway.Chat, id string, marks []map[string]any) error {
	number, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return gateway.Refuse(fmt.Errorf("Invalid Telegram message ID %q: expected a number.", id))
	}
	return b.call(ctx, "setMessageReaction", map[string]any{"chat_id": b.target(place.ID), "message_id": number, "reaction": marks}, nil)
}

// pressKept bounds how long callback query chat targets are cached for long acknowledgement replies.
const pressKept = 15 * time.Minute

// pressed tracks the origin chat, message, and message text for an active callback query.
type pressed struct {
	place   gateway.Chat
	message string
	text    string
	markup  json.RawMessage
	at      time.Time
}

// remember caches press chat metadata and prunes entries older than pressKept.
func (b *bot) remember(press gateway.Message, text string, markup json.RawMessage) {
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.presses == nil {
		b.presses = map[string]pressed{}
	}
	for token, kept := range b.presses {
		if now.Sub(kept.at) > pressKept {
			delete(b.presses, token)
		}
	}
	b.presses[press.Press.Token] = pressed{place: press.Chat, message: press.Press.Message, text: text, markup: markup, at: now}
}

// Acknowledge answers a Telegram callback query via toast/alert, and posts the full text in a reply when it exceeds 200 characters.
func (b *bot) Acknowledge(ctx context.Context, press gateway.Press, text string) error {
	b.mu.Lock()
	where, known := b.presses[press.Token]
	delete(b.presses, press.Token)
	b.mu.Unlock()
	params := map[string]any{"callback_query_id": press.Token}
	long := utf8.RuneCountInString(text) > answerLimit
	if text != "" && !long {
		params["text"], params["show_alert"] = text, utf8.RuneCountInString(text) > 60 || strings.Contains(text, "\n")
	}
	err := b.call(ctx, "answerCallbackQuery", params, nil)
	if !long || !known {
		return err
	}
	for _, part := range gateway.Split(text, messageLimit, render, markup.UTF16) {
		if _, failed := b.Send(ctx, where.place, gateway.Outgoing{Text: part, Reply: where.message}); failed != nil {
			return failed
		}
	}
	return err
}

// answerPress dismisses an invalid or unactionable callback query so Telegram clears its loading spinner.
func (b *bot) answerPress(id, text string) {
	b.Acknowledge(b.link.Context(), gateway.Press{Token: id}, text)
}

// Confidential reports that a direct chat here reaches only the person in it (a private chat with one person; a topic of it is still that person's), so /login may post a sign-in link and code
// there.
func (b *bot) Confidential(chat gateway.Chat) bool { return chat.Kind == gateway.Direct }
