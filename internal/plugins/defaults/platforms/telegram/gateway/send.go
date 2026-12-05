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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	telegramconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// A tag of the HTML the bot writes, which a message Telegram could not read as HTML is sent again without, and a link of it, whose
// address the text keeps
var (
	tag    = regexp.MustCompile(`</?(?:b|i|s|u|a|code|pre|blockquote|tg-spoiler)(?:\s[^>]*)?>`)
	anchor = regexp.MustCompile(`<a\s+href="([^"]*)"[^>]*>(.*?)</a>`)
)

// Most bytes a button carries back when pressed, and how many of the longer things buttons stand for are kept
const (
	carryLimit = 64
	carriedMax = 1024
)

// Emoji Telegram marks messages with in place of those the host marks with that Telegram has no mark for
var nearest = map[string]string{"✅": "👍", "✔️": "👍", "❌": "👎", "🚫": "👎", "⚠️": "🤔", "⏳": "👀", "🤖": "👾"}

// The emoji a bot may mark a message with on Telegram, which has a set of its own. A chat may allow fewer of them
var markable = []string{"👍", "👎", "❤", "🔥", "🥰", "👏", "😁", "🤔", "🤯", "😱", "🤬", "😢", "🎉", "🤩", "🤮", "💩", "🙏", "👌", "🕊", "🤡", "🥱",
	"🥴", "😍", "🐳", "❤‍🔥", "🌚", "🌭", "💯", "🤣", "⚡", "🍌", "🏆", "💔", "🤨", "😐", "🍓", "🍾", "💋", "🖕", "😈", "😴", "😭", "🤓", "👻",
	"👨‍💻", "👀", "🎃", "🙈", "😇", "😨", "🤝", "✍", "🤗", "🫡", "🎅", "🎄", "☃", "💅", "🤪", "🗿", "🆒", "💘", "🙉", "🦄", "😘", "💊", "🙊",
	"😎", "👾", "🤷‍♂", "🤷", "🤷‍♀", "😡"}

// Least time between two showings of the bot writing that follow a message it posted while the reply goes on
const retypeEvery = 2 * time.Second

// The chat as the Bot API names it: its number, the number of the supergroup a group became, or the handle of a public chat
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

// within adds the call's destination in the chat to its parameters: the business account to write as, a user's topic in a channel's
// direct messages chat, or the topic. Telegram requires calls to a forum's first topic, which is the chat itself, to omit the topic id
func within(params map[string]any, thread string) {
	if connection, ok := business(thread); ok {
		params["business_connection_id"] = connection
	} else if topic, ok := directTopic(thread); ok {
		params["direct_messages_topic_id"] = topic
	} else if number, err := strconv.ParseInt(thread, 10, 64); err == nil && number > 1 {
		params["message_thread_id"] = number
	}
}

// The parameters every post in the chat carries: the chat and where in it, the message answered, and no sound when asked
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

// Rows of buttons as Telegram takes them under a message. What a button carries past what Telegram lets it carry is kept here, the
// button carrying a short word that stands for it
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

// What a button carries: the data itself when it fits, otherwise a short word kept for it
func (b *bot) carry(data string) string {
	if len(data) <= carryLimit {
		return data
	}
	word := "~" + strs.Token(24)
	b.mu.Lock()
	b.carried[word] = data
	b.carrying = append(b.carrying, word)
	for len(b.carrying) > carriedMax {
		delete(b.carried, b.carrying[0])
		b.carrying = b.carrying[1:]
	}
	b.mu.Unlock()
	return word
}

// The data a pressed button stands for, the data itself when it carried it whole
func (b *bot) uncarried(data string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if whole, ok := b.carried[data]; ok {
		return whole
	}
	return data
}

// Whether Telegram refused the text for its markup, which the same text without markup mends
func unreadable(err error) bool {
	refused, ok := errors.AsType[*failure](err)
	return ok && refused.Code == 400 && strings.Contains(strings.ToLower(refused.Description), "can't parse entities")
}

// The HTML as the text it shows, each link with its address after its words, and a mention of a user as the words that call them
func bare(text string) string {
	text = anchor.ReplaceAllStringFunc(text, func(found string) string {
		parts := anchor.FindStringSubmatch(found)
		words := tag.ReplaceAllString(parts[2], "")
		switch {
		case strings.HasPrefix(parts[1], "tg://user"):
			return words
		case words != "" && html.UnescapeString(words) != html.UnescapeString(parts[1]):
			return words + " (" + parts[1] + ")"
		}
		return parts[1]
	})
	return html.UnescapeString(tag.ReplaceAllString(text, ""))
}

// Whether Telegram tells the user a text calls of it only when the words that call them are made a mention: a person of Telegram whom
// the words do not call by a handle of theirs, which Telegram tells of by itself
func mentionable(called gateway.Mention) bool {
	words := strings.TrimSpace(called.Text)
	if number, err := strconv.ParseInt(called.Person.ID, 10, 64); err != nil || number <= 0 || words == "" {
		return false
	}
	return !strings.HasPrefix(words, "@") || !slices.ContainsFunc(called.Person.Aliases, func(alias string) bool {
		return strings.EqualFold(alias, words)
	})
}

// The HTML with the first words that call each person the text mentions, outside its links and code, made a mention Telegram tells them
// of, where it would not tell them otherwise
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

// The Markdown with the first words that call each person the text mentions, outside its code and links, made a link to them that
// Telegram tells them of, where it would not tell them otherwise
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

// Where in the text, from the place given on, the words first stand as words of their own, nothing of a word running into them before
// or after; -1 for nowhere
func alone(text, words string, from int) int {
	if words == "" {
		return -1
	}
	for from <= len(text) {
		found := strings.Index(text[from:], words)
		if found < 0 {
			return -1
		}
		start, end := from+found, from+found+len(words)
		if !wordy(text[:start], true) && !wordy(text[end:], false) {
			return start
		}
		from = start + 1
	}
	return -1
}

// Whether the text beside words runs into them: a letter, a digit or an underscore at its end, before the words, or at its start, after
func wordy(side string, before bool) bool {
	r, _ := utf8.DecodeRuneInString(side)
	if before {
		r, _ = utf8.DecodeLastRuneInString(side)
	}
	return r != utf8.RuneError && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_')
}

// Wraps a failure no later try mends so the host gives the message up
func settled(err error) error {
	if refused, ok := errors.AsType[*failure](err); ok && refused.final() {
		return gateway.Refuse(err)
	}
	return err
}

// Posts the message in the chat's turn: its text as HTML, as plain text when Telegram could not read the markup, and each of its files by
// its kind with the text as the caption of the first where it fits. A group that became a supergroup is written to under its new number
// from then on, and a topic that is gone has the message posted in its chat instead, the topic forgotten so one of its name is made again
// when asked for
func (b *bot) Send(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	var sent gateway.Sent
	err := b.paced(ctx, place.ID, func() error {
		var err error
		sent, err = b.send(ctx, place, out)
		if refused, ok := errors.AsType[*failure](err); ok && refused.Migrated != 0 {
			b.mu.Lock()
			b.moved[place.ID] = strconv.FormatInt(refused.Migrated, 10)
			b.mu.Unlock()
			sent, err = b.send(ctx, place, out)
		}
		if refused, ok := errors.AsType[*failure](err); ok && refused.topicless() && place.Thread != "" && !marked(place.Thread) {
			b.link.Log().Warn().Str("chat", place.ID).Str("topic", place.Thread).Msg("A topic is gone, so the message goes into its chat")
			b.topics.forget(place.ID, place.Thread)
			place.Thread, place.Topic = "", ""
			more, retried := b.send(ctx, place, out)
			sent.IDs, err = append(sent.IDs, more.IDs...), retried
		}
		return err
	})
	// Telegram stops showing the bot writing once it posts, so a reply that goes on after what was posted shows it again
	if err == nil && (out.Role == gateway.Interim || out.Growing && out.Role == gateway.Answer) {
		b.retype(place)
	}
	return sent, settled(err)
}

// Shows the bot writing in the chat again, at once and without waiting for it, at most once in a while for each chat and place in it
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

// Telegram marks messages with emoji of a set of its own, so the host sets no other under its prompts and questions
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
	// Pictures sent together go as an album, which carries no buttons, so a text with buttons goes as a message of its own before it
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
		// The buttons and the message answered belong to the text alone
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

// The picture as Telegram would rather take it as a photo: one of this computer as a JPEG of the size of Telegram's photos where it is
// large or of a kind Telegram shows no photo of, with what removes that JPEG once it was sent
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

// Why a file is larger than Telegram takes from bots, which is refused before anything is sent. nil for one it takes
func (b *bot) oversized(file gateway.File) error {
	limit := int64(sendLimit)
	if b.local {
		limit = localSendLimit
	}
	if file.Size <= limit {
		return nil
	}
	said := fmt.Sprintf("%s is larger than the %s a bot may send on Telegram.", strs.Filled(file.Name, "The file"), strs.Size(float64(limit)))
	if !b.local {
		said += " Your own Bot API server, set as Address in /settings telegram, sends files up to 2 GB."
	}
	return gateway.Refuse(errors.New(said))
}

// The parameters of a call as the fields of a form, those that are no plain value as JSON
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

// album posts pictures as a single album with the caption on the first picture. Each picture is sent by its address when it has an
// address, otherwise by its bytes, and a large picture is sent as a JPEG at Telegram's photo size. When Telegram refuses the album, the
// host sends each picture separately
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
	err := post()
	if unreadable(err) && caption != "" {
		media[0]["caption"] = bare(caption)
		delete(media[0], "parse_mode")
		err = post()
	}
	return messages, err
}

// Method of the Bot API that posts a file of the kind, and the field of its form the file goes in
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

// file posts a single file: by its address when it has an address, which Telegram fetches itself, otherwise by its bytes, which are also
// sent when Telegram could not fetch the address. A large local picture is sent as a JPEG at Telegram's photo size. A video includes its
// dimensions, duration and a thumbnail, and a recording its duration, when this computer can read them. A picture that Telegram will not
// show as a photo, because of its size or shape, is sent as a document. A file over Telegram's bot upload limit is refused before
// anything is sent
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
	// What Telegram shows on a video before it plays and on a recording, kept off a document the file goes as instead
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
			// Telegram could not read the address, so its bytes are read here and sent
			delete(params, field)
		}
		body := enclosure{part: wire.Part{Field: field, Name: strs.Filled(file.Name, "file"), Type: file.MIME},
			open: func() (io.ReadCloser, error) {
				opened, _, err := b.link.Open(ctx, file)
				return opened, err
			}}
		return b.upload(ctx, call, form(params), append([]enclosure{body}, extra...), &m)
	}
	err := post(call, field, covers)
	if unreadable(err) {
		params["caption"] = bare(caption)
		delete(params, "parse_mode")
		err = post(call, field, covers)
	}
	if refused, ok := errors.AsType[*failure](err); ok && call != "sendDocument" && refused.Code == 400 && refused.Migrated == 0 && !refused.final() {
		delete(params, field)
		for _, name := range shown {
			delete(params, name)
		}
		err = post("sendDocument", "document", nil)
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// Whether Telegram could not read the file at the address it was given
func unfetched(refused *failure) bool {
	said := strings.ToLower(refused.Description)
	return refused.Code == http.StatusBadRequest && (strings.Contains(said, "failed to get http url content") ||
		strings.Contains(said, "wrong type of the web page content") || strings.Contains(said, "wrong file identifier/http url"))
}

// A parameter that is no plain value, as the JSON a field of a form carries it in
func encoded(value any) []byte {
	data, _ := json.Marshal(value)
	return data
}

// Changes the text of a message the bot posted, in the chat's turn. Text that is the same as before is no failure
func (b *bot) Edit(ctx context.Context, place gateway.Chat, id string, out gateway.Outgoing) error {
	number, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return gateway.Refuse(errors.New("Telegram names messages by numbers."))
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
		return nil
	}
	return settled(err)
}

// Takes back a message the bot posted, one of a business account's chat as the account
func (b *bot) Delete(ctx context.Context, place gateway.Chat, id string) error {
	number, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return gateway.Refuse(errors.New("Telegram names messages by numbers."))
	}
	if connection, ok := business(place.Thread); ok {
		params := map[string]any{"business_connection_id": connection, "message_ids": []int64{number}}
		return settled(b.call(ctx, "deleteBusinessMessages", params, nil))
	}
	return settled(b.call(ctx, "deleteMessage", map[string]any{"chat_id": b.target(place.ID), "message_id": number}, nil))
}

// Shows that the bot is writing, which Telegram keeps showing for five seconds. A chat where that failed lately in a way that passes is
// shown nothing for a while, and a user's topic of the direct messages of a channel has no typing to show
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

// React adds the emoji as the bot's reaction to a message, replacing any earlier reaction from the bot. Telegram allows only its own
// emoji set: a host emoji missing from that set is replaced with the nearest emoji in it, and any other refused emoji is refused with the
// emoji to use instead. A bot can't react in a business account's chat
func (b *bot) React(ctx context.Context, place gateway.Chat, id, emoji string) error {
	if _, ok := business(place.Thread); ok {
		return gateway.Refuse(errors.New("Telegram does not let a bot react to messages in a chat it answers for a business account."))
	}
	if near, ok := nearest[emoji]; ok {
		emoji = near
	}
	err := b.reaction(ctx, place, id, []map[string]any{{"type": "emoji", "emoji": emoji}})
	if refused, ok := errors.AsType[*failure](err); ok && strings.Contains(strings.ToLower(refused.Description), "reaction_invalid") {
		return gateway.Refuse(fmt.Errorf("Telegram has no mark %s. It marks messages with its own emoji, such as 👍, 👎, ❤, 🔥, 🎉, 🤔 or 👀.",
			emoji))
	}
	return err
}

// Takes the bot's mark off a message
func (b *bot) Unreact(ctx context.Context, place gateway.Chat, id, _ string) error {
	if _, ok := business(place.Thread); ok {
		return nil
	}
	return b.reaction(ctx, place, id, []map[string]any{})
}

// Pin pins a message at the top of its chat without notifying the chat's members. A bot can't pin messages in a business account's chat
func (b *bot) Pin(ctx context.Context, place gateway.Chat, id string) error {
	return b.pinning(ctx, "pinChatMessage", place, id)
}

// Unpins a message of its chat
func (b *bot) Unpin(ctx context.Context, place gateway.Chat, id string) error {
	return b.pinning(ctx, "unpinChatMessage", place, id)
}

// Pins or unpins a message, as the method names
func (b *bot) pinning(ctx context.Context, method string, place gateway.Chat, id string) error {
	if _, ok := business(place.Thread); ok {
		return gateway.Refuse(errors.New("Telegram does not let a bot pin messages in a chat it answers for a business account."))
	}
	number, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return gateway.Refuse(fmt.Errorf("%q is not a Telegram message id, which is a number.", id))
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
		return gateway.Refuse(fmt.Errorf("%q is not a Telegram message id, which is a number.", id))
	}
	return b.call(ctx, "setMessageReaction", map[string]any{"chat_id": b.target(place.ID), "message_id": number, "reaction": marks}, nil)
}

// pressKept is how long a pressed button's chat is remembered for its answer. Telegram refuses answers to older presses.
const pressKept = 15 * time.Minute

// pressed is where a button was pressed: the chat, the message the button is under, and when.
type pressed struct {
	place   gateway.Chat
	message string
	at      time.Time
}

// remember records where a button was pressed, so an answer too long for Telegram's toast can be posted in that chat. Presses older than
// pressKept are forgotten.
func (b *bot) remember(press gateway.Message) {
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
	b.presses[press.Press.Token] = pressed{place: press.Chat, message: press.Press.Message, at: now}
}

// Acknowledge answers a button press, which Telegram shows as waiting until it is answered. A text that fits Telegram's 200 character
// limit for an answer shows to the user who pressed: a short line as a toast, a longer one in a box they close. A longer text is posted in
// full in the chat, in reply to the button's message, split into several messages when it is over the message limit.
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
	render := func(markdown string) string { return markup.Render(markdown, markup.HTML) }
	for _, part := range gateway.Split(text, messageLimit, render, markup.UTF16) {
		if _, failed := b.Send(ctx, where.place, gateway.Outgoing{Text: part, Reply: where.message}); failed != nil {
			return failed
		}
	}
	return err
}

// Answers a press nothing can be made of, so the button stops showing as waiting
func (b *bot) answerPress(id, text string) {
	b.Acknowledge(b.link.Context(), gateway.Press{Token: id}, text)
}
