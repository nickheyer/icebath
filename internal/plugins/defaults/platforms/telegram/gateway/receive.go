package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	telegramconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// update represents an incoming Telegram Bot API update event.
type update struct {
	ID      int64    `json:"update_id"`
	Message *message `json:"message"`
	Post    *message `json:"channel_post"`
	// Edited and EditedPost hold updated messages or channel posts after an edit.
	Edited     *message  `json:"edited_message"`
	EditedPost *message  `json:"edited_channel_post"`
	Callback   *callback `json:"callback_query"`
	// Stopped indicates the user pressed the stop button on a streaming draft.
	Stopped *struct {
		Chat   chat  `json:"chat"`
		Thread int64 `json:"message_thread_id"`
	} `json:"stopped_message_generation"`
	// Business-account connection updates and messages.
	Connection     *connection `json:"business_connection"`
	Business       *message    `json:"business_message"`
	EditedBusiness *message    `json:"edited_business_message"`
	Deleted        *struct {
		Connection string  `json:"business_connection_id"`
		Chat       chat    `json:"chat"`
		IDs        []int64 `json:"message_ids"`
	} `json:"deleted_business_messages"`
	// Inline holds an inline query typed after the bot's @username.
	Inline *struct {
		ID     string `json:"id"`
		From   *user  `json:"from"`
		Query  string `json:"query"`
		Offset string `json:"offset"`
	} `json:"inline_query"`
	// Reacted holds emoji reaction changes on a message.
	Reacted *struct {
		Chat    chat       `json:"chat"`
		Message int64      `json:"message_id"`
		User    *user      `json:"user"`
		Actor   *chat      `json:"actor_chat"`
		Before  []reaction `json:"old_reaction"`
		After   []reaction `json:"new_reaction"`
	} `json:"message_reaction"`
}

// callback is a button press on an inline keyboard. Message is nil when Telegram omits the message the button sits on.
type callback struct {
	ID      string   `json:"id"`
	From    *user    `json:"from"`
	Message *message `json:"message"`
	Data    string   `json:"data"`
}

// reaction represents a standard or custom emoji reaction.
type reaction struct {
	Type   string `json:"type"`
	Emoji  string `json:"emoji"`
	Custom string `json:"custom_emoji_id"`
}

type user struct {
	ID        int64  `json:"id"`
	Bot       bool   `json:"is_bot"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Username  string `json:"username"`
	// LanguageCode is the IETF language tag of the user's Telegram client.
	LanguageCode string `json:"language_code"`
}

type chat struct {
	ID        int64  `json:"id"`
	Type      string `json:"type"`
	Title     string `json:"title"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Forum     bool   `json:"is_forum"`
	// Direct is true for channel direct-message chats, where each sender has a separate topic.
	Direct bool `json:"is_direct_messages"`
}

// connection describes a Telegram Business account link allowing the bot to reply on the owner's behalf.
type connection struct {
	ID string `json:"id"`
	// Enabled is true while the business connection remains active.
	Enabled bool `json:"is_enabled"`
	// Reply and Rights.Reply report reply permissions (older Bot API sends Reply; newer sends Rights).
	Reply  bool `json:"can_reply"`
	Rights *struct {
		Reply bool `json:"can_reply"`
	} `json:"rights"`
}

// entity marks a UTF-16 span of message text (such as a mention or hyperlink).
type entity struct {
	Type   string `json:"type"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
	User   *user  `json:"user"`
	URL    string `json:"url"`
}

// attachment describes a media file attached to a Telegram message.
type attachment struct {
	ID       string  `json:"file_id"`
	Name     string  `json:"file_name"`
	MIME     string  `json:"mime_type"`
	Size     int64   `json:"file_size"`
	Duration float64 `json:"duration"`
	Emoji    string  `json:"emoji"`
	Animated bool    `json:"is_animated"`
	Video    bool    `json:"is_video"`
	SetName  string  `json:"set_name"`
}

type message struct {
	ID         int64        `json:"message_id"`
	Thread     int64        `json:"message_thread_id"`
	Topic      bool         `json:"is_topic_message"`
	From       *user        `json:"from"`
	SenderChat *chat        `json:"sender_chat"`
	Chat       chat         `json:"chat"`
	Date       int64        `json:"date"`
	Text       string       `json:"text"`
	Caption    string       `json:"caption"`
	Entities   []entity     `json:"entities"`
	CaptionEnt []entity     `json:"caption_entities"`
	Reply      *message     `json:"reply_to_message"`
	Album      string       `json:"media_group_id"`
	Photo      []attachment `json:"photo"`
	Document   *attachment  `json:"document"`
	Voice      *attachment  `json:"voice"`
	Audio      *attachment  `json:"audio"`
	Video      *attachment  `json:"video"`
	VideoNote  *attachment  `json:"video_note"`
	Animation  *attachment  `json:"animation"`
	Sticker    *attachment  `json:"sticker"`
	// TopicCreated and TopicEdited are service messages announcing forum topic creation or rename.
	TopicCreated *topicNote `json:"forum_topic_created"`
	TopicEdited  *topicNote `json:"forum_topic_edited"`
	Quote        *struct {
		Text string `json:"text"`
	} `json:"quote"`
	// Structured Telegram message payloads: shared location, venue, contact card, and poll.
	Location *struct {
		Latitude  float64 `json:"latitude"`
		Longitude float64 `json:"longitude"`
		// LivePeriod is set while the location is a live share Telegram keeps editing.
		LivePeriod int `json:"live_period"`
	} `json:"location"`
	// Dice is an animated emoji with a value Telegram rolled.
	Dice *struct {
		Emoji string `json:"emoji"`
		Value int    `json:"value"`
	} `json:"dice"`
	// EditDate is when the message was last edited, or 0 for a new message.
	EditDate int64 `json:"edit_date"`
	Venue    *struct {
		Title   string `json:"title"`
		Address string `json:"address"`
	} `json:"venue"`
	Contact *struct {
		Phone string `json:"phone_number"`
		First string `json:"first_name"`
		Last  string `json:"last_name"`
	} `json:"contact"`
	Poll *struct {
		Question string `json:"question"`
		Options  []struct {
			Text string `json:"text"`
		} `json:"options"`
	} `json:"poll"`
	// Business is the business_connection_id when replying on behalf of a connected business account.
	Business string `json:"business_connection_id"`
	// DirectTopic identifies a sender's topic in a channel direct-messages chat.
	DirectTopic *struct {
		ID   int64 `json:"topic_id"`
		User *user `json:"user"`
	} `json:"direct_messages_topic"`
	// Rich holds structured text blocks for Telegram rich messages.
	Rich map[string]any `json:"rich_message"`
	// Markup is the inline keyboard a bot message carries, kept raw so a card edit can keep it.
	Markup json.RawMessage `json:"reply_markup"`
}

// held buffers an incomplete multi-part message until its debounce timer expires. arrival orders held messages across connections.
type held struct {
	message gateway.Message
	timer   *time.Timer
	arrival int64
}

// topicNote decodes the topic name from a forum topic service message.
type topicNote struct {
	Name string `json:"name"`
}

// joinedKept caps the aliased message IDs tracked so edits to batched parts map back to the combined message.
const joinedKept = 1024

// Thread prefixes distinguishing business-account chats and channel direct-message topics from numeric forum topic IDs.
const (
	businessMark = "business-"
	directMark   = "dm-"
)

// Patterns for fallback @username detection and identifying bot usernames (which end in "bot").
var (
	atHandle = lazyRegexp("(?:^|[^A-Za-z0-9_`/])@([A-Za-z0-9_]{2,31})\\b")
	botLike  = lazyRegexp(`(?i)^[a-z0-9_]{2,29}bot$`)
)

// business extracts the business connection ID from thread if prefixed with businessMark.
func business(thread string) (string, bool) {
	connection, ok := strings.CutPrefix(thread, businessMark)
	return connection, ok && connection != ""
}

// directTopic extracts the sender topic ID from thread if prefixed with directMark.
func directTopic(thread string) (int64, bool) {
	number, ok := strings.CutPrefix(thread, directMark)
	if !ok {
		return 0, false
	}
	topic, err := strconv.ParseInt(number, 10, 64)
	return topic, err == nil && topic > 0
}

// marked reports whether thread encodes a routing mode (business connection or channel DM topic) rather than a forum topic ID.
func marked(thread string) bool {
	_, account := business(thread)
	_, topic := directTopic(thread)
	return account || topic
}

// command parses a leading /command (stripping any @botname suffix) into the lowercase command word and trailing arguments.
func command(text string) (string, string) {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "/") {
		return "", text
	}
	end := strings.IndexFunc(text, unicode.IsSpace)
	if end < 0 {
		end = len(text)
	}
	word, _, _ := strings.Cut(text[1:end], "@")
	return strings.ToLower(word), strings.TrimSpace(text[end:])
}

// called returns the user's full name, falling back to their username.
func (u *user) called() string {
	if u == nil {
		return ""
	}
	return strs.Filled(strings.TrimSpace(u.FirstName+" "+u.LastName), u.Username)
}

// person converts a Telegram user into a gateway.Person.
func (u *user) person() gateway.Person {
	if u == nil {
		return gateway.Person{}
	}
	person := gateway.Person{ID: strconv.FormatInt(u.ID, 10), Name: u.called(), Bot: u.Bot, Language: u.LanguageCode}
	if u.Username != "" {
		person.Aliases = []string{"@" + u.Username}
	}
	return person
}

// private reports whether the message is in a direct chat with the bot (excluding business-account chats).
func (m *message) private() bool {
	return m.Chat.Type == "private" && m.Business == ""
}

// place builds the gateway.Chat for m, setting thread routing for business accounts, channel DMs, and forum/private topics.
func (m *message) place() gateway.Chat {
	place := gateway.Chat{ID: strconv.FormatInt(m.Chat.ID, 10), Title: strs.Filled(m.Chat.Title,
		strings.TrimSpace(m.Chat.FirstName+" "+m.Chat.LastName), m.Chat.Username)}
	switch {
	case m.Chat.Type == "private", m.Chat.Direct:
		place.Kind = gateway.Direct
	case m.Chat.Type == "channel":
		place.Kind = gateway.Channel
	default:
		place.Kind = gateway.Group
	}
	switch {
	case m.Business != "":
		place.Thread = businessMark + m.Business
	case m.DirectTopic != nil && m.DirectTopic.ID > 0:
		place.Thread, place.Topic = directMark+strconv.FormatInt(m.DirectTopic.ID, 10), m.DirectTopic.User.called()
	// Topic ID 1 represents the General/main chat itself, so only IDs > 1 denote a sub-topic.
	case m.Thread > 1 && (m.Topic || m.Chat.Type == "private"):
		place.Thread = strconv.FormatInt(m.Thread, 10)
	}
	return place
}

// pictured reports whether m is a standalone photo or image document (not part of a media album).
func (m *message) pictured() bool {
	return m.Album == "" && (len(m.Photo) > 0 || m.Document != nil && m.Animation == nil && strings.HasPrefix(m.Document.MIME, "image/"))
}

// of slices the entity's substring from a UTF-16-encoded message text.
func (e entity) of(text []uint16) string {
	if e.Offset < 0 || e.Length < 0 || e.Offset+e.Length > len(text) {
		return ""
	}
	return string(utf16.Decode(text[e.Offset : e.Offset+e.Length]))
}

// took dispatches a single incoming Telegram update event.
func (b *bot) took(u update) {
	switch {
	case u.Callback != nil:
		b.pressedOn(u.Callback)
	case u.Message != nil:
		b.arrived(u.Message)
	case u.Post != nil:
		b.arrived(u.Post)
	case u.Business != nil:
		b.arrived(u.Business)
	case u.Edited != nil:
		b.changed(u.Edited)
	case u.EditedPost != nil:
		b.changed(u.EditedPost)
	case u.EditedBusiness != nil:
		b.changed(u.EditedBusiness)
	case u.Deleted != nil:
		place := (&message{Chat: u.Deleted.Chat, Business: u.Deleted.Connection}).place()
		for _, id := range u.Deleted.IDs {
			b.link.Receive(gateway.Message{ID: b.head(place.ID, strconv.FormatInt(id, 10)), Chat: place, Withdrawn: true})
		}
	case u.Connection != nil:
		b.connected(*u.Connection)
	case u.Inline != nil:
		// Answer inline queries asynchronously so they do not block update processing.
		go b.inline(u.Inline.ID, u.Inline.From, u.Inline.Query, u.Inline.Offset)
	case u.Reacted != nil:
		reacted := u.Reacted
		who := reacted.User.person()
		if reacted.User == nil && reacted.Actor != nil {
			who = gateway.Person{ID: strconv.FormatInt(reacted.Actor.ID, 10), Name: strs.Filled(reacted.Actor.Title, reacted.Actor.Username)}
		}
		if who.ID == "" || who.ID == strconv.FormatInt(b.id, 10) {
			return
		}
		place, id := (&message{Chat: reacted.Chat}).place(), strconv.FormatInt(reacted.Message, 10)
		before, after := marks(reacted.Before), marks(reacted.After)
		for _, emoji := range after {
			if !slices.Contains(before, emoji) {
				b.link.Receive(gateway.Message{Chat: place, From: who, Reaction: &gateway.Reaction{Message: id, Emoji: emoji}})
			}
		}
		for _, emoji := range before {
			if !slices.Contains(after, emoji) {
				b.link.Receive(gateway.Message{Chat: place, From: who, Reaction: &gateway.Reaction{Message: id, Emoji: emoji, Removed: true}})
			}
		}
	case u.Stopped != nil:
		// Drafts only exist in private chats, where user ID equals chat ID.
		stopped := &message{Chat: u.Stopped.Chat, Thread: u.Stopped.Thread}
		stopped.Chat.Type = "private"
		b.link.Receive(gateway.Message{Chat: stopped.place(), Stop: true, From: gateway.Person{ID: strconv.FormatInt(u.Stopped.Chat.ID, 10),
			Name: strings.TrimSpace(u.Stopped.Chat.FirstName + " " + u.Stopped.Chat.LastName)}})
	}
}

// Answers to button presses the bot cannot act on.
const (
	staleButton   = "This button is no longer active. Send the command again to get a fresh one."
	foreignButton = "This button belongs to another message, so it was not used."
)

// pressedOn routes a button press. A press Telegram delivers without its message (in a private chat with topics) gets the only live card
// carrying its button back; a press on a message that never carried its button is refused; picker presses are handled here; the rest go
// to the gateway.
func (b *bot) pressedOn(press *callback) {
	if press.From == nil {
		b.answerPress(press.ID, "")
		return
	}
	var place gateway.Chat
	var id int64
	var keys json.RawMessage
	text := ""
	switch {
	case press.Message != nil:
		place, id, text, keys = press.Message.place(), press.Message.ID, strs.Filled(press.Message.Text, press.Message.Caption), press.Message.Markup
		if !b.cards.bound(place.ID, press.Data, id) {
			b.link.Log().Warn().Str("chat", place.ID).Int64("message", id).Str("press", press.ID).Int64("user", press.From.ID).
				Msg("Refused a button press on a message that does not carry the button")
			b.answerPress(press.ID, foreignButton)
			return
		}
	default:
		found, ok := b.cards.restore(press.From.ID, press.Data)
		if !ok {
			b.answerPress(press.ID, staleButton)
			return
		}
		place, id, text = found.place, found.message, found.text
	}
	pressed := gateway.Message{ID: press.ID, Chat: place, From: press.From.person(),
		Press: &gateway.Press{Data: b.uncarried(press.Data), Message: strconv.FormatInt(id, 10), Token: press.ID}}
	b.remember(pressed, text, keys)
	if b.picked(pressed) {
		return
	}
	// Flush any buffered messages from this sender so ordering matches user actions.
	b.before(writer(pressed))
	b.link.Receive(pressed)
}

// marks extracts emoji strings (or custom emoji IDs) from a reaction list.
func marks(reactions []reaction) []string {
	var out []string
	for _, each := range reactions {
		switch {
		case each.Type == "emoji" && each.Emoji != "":
			out = append(out, each.Emoji)
		case each.Type == "custom_emoji" && each.Custom != "":
			out = append(out, each.Custom)
		}
	}
	return out
}

// connected caches whether a business connection allows the bot to send replies.
func (b *bot) connected(c connection) bool {
	reply := c.Enabled && (c.Reply || c.Rights != nil && c.Rights.Reply)
	b.mu.Lock()
	b.answering[c.ID] = reply
	b.mu.Unlock()
	return reply
}

// answers reports whether the bot may reply on business connection id, querying Telegram if not cached.
func (b *bot) answers(id string) bool {
	b.mu.Lock()
	reply, known := b.answering[id]
	b.mu.Unlock()
	if known {
		return reply
	}
	var found connection
	if err := b.call(b.link.Context(), "getBusinessConnection", map[string]any{"business_connection_id": id}, &found); err != nil {
		b.link.Log().Warn().Err(err).Msg("Failed to query Telegram business connection permissions")
		return true
	}
	return b.connected(found)
}

// foreign reports whether m should be ignored (channel sender in DMs, owner messages, or read-only business accounts).
func (b *bot) foreign(m *message) bool {
	if m.Chat.Direct && m.SenderChat != nil {
		return true
	}
	if m.Business == "" {
		return false
	}
	if m.From == nil || m.From.ID != m.Chat.ID {
		return true
	}
	if !b.answers(m.Business) {
		b.link.Log().Debug().Int64("chat", m.Chat.ID).
			Msg("Skipping business message because bot reply permission is disabled")
		return true
	}
	return false
}

// writer returns the per-sender batching key for out.
func writer(out gateway.Message) string {
	return out.Chat.ID + ":" + out.Chat.Thread + ":" + out.From.ID
}

// changed forwards an edited message under its original or combined message ID after flushing buffered parts.
func (b *bot) changed(m *message) {
	if m.From != nil && m.From.ID == b.id || m.TopicCreated != nil || m.TopicEdited != nil || b.foreign(m) {
		return
	}
	if m.Location != nil {
		// A live location is one message Telegram keeps editing; a refresh is input again only once the user moved or after a quiet spell.
		if b.located(m) {
			return
		}
		out := b.convert(m)
		out.ID = out.ID + ":" + strconv.FormatInt(m.EditDate, 10)
		b.before(writer(out))
		b.link.Receive(out)
		return
	}
	out := b.convert(m)
	if out.Text == "" && len(out.Files) == 0 {
		return
	}
	if m.Album != "" {
		b.release("album:" + m.Album)
	}
	b.before(writer(out))
	out.ID, out.Edited = b.head(out.Chat.ID, out.ID), true
	b.link.Receive(out)
}

// arrived processes an incoming message, batching albums, consecutive photos, and split long pastes.
func (b *bot) arrived(m *message) {
	// Record forum topic names from service messages and note newly created direct-chat topics.
	if m.TopicCreated != nil || m.TopicEdited != nil {
		chat := strconv.FormatInt(m.Chat.ID, 10)
		person := m.From != nil && m.From.ID != b.id && !m.From.Bot
		if m.TopicCreated != nil {
			b.topics.learn(chat, m.Thread, m.TopicCreated.Name, false)
			if person && m.private() {
				b.made(chat, m.From.ID, m.Thread, m.Date)
			}
		} else {
			b.topics.learn(chat, m.Thread, m.TopicEdited.Name, person)
		}
		return
	}
	// Ignore messages from the bot itself or non-target senders.
	if m.From != nil && m.From.ID == b.id || b.foreign(m) {
		return
	}
	// A reply to a one-time code card is the code: it is deleted and never becomes a message.
	if b.codes.consume(b, m) {
		return
	}
	if m.Location != nil {
		b.located(m)
	}
	if m.private() && m.From != nil {
		if thread := b.adopted(strconv.FormatInt(m.Chat.ID, 10), m.From.ID, m.Date, m.Thread != 0); thread != 0 {
			m.Thread = thread
		}
	}
	out := b.convert(m)
	if out.Text == "" && len(out.Files) == 0 {
		return
	}
	// Map sanitized menu commands back to host names and ensure forum chats have the command menu set.
	out.Text = b.unspelled(out.Text)
	if m.Chat.Forum {
		b.forum(m.Chat.ID)
	}
	if m.private() {
		if !b.lobbied(&out) {
			return
		}
		if out.Chat.Thread != "" {
			b.topics.open(out.Chat.ID, out.Chat.Thread)
			// Inside a topic, "/topic <session>" acts as "/resume <session>".
			if word, rest := command(out.Text); (word == "topic" || word == "topics") && rest != "" &&
				!slices.Contains(topicWords, strings.ToLower(rest)) {
				out.Text = "/resume " + rest
			}
		}
	}
	who := writer(out)
	wait := b.link.Config.GetDuration(telegramconfig.PhotoWait)
	// Media sent right after a question carries it, so both reach the agent in one message. Only the message's own attachments count:
	// files taken from the message it replies to do not make it media.
	if len(m.files()) > 0 {
		b.absorb(who, &out)
	}
	switch {
	case m.Album != "":
		b.before(who)
		b.hold("album:"+m.Album, out, albumWait)
	case wait > 0 && m.pictured():
		b.release("text:" + who)
		b.hold("photos:"+who, out, wait)
	case b.joins(who, out), b.continued(who, m, out):
	default:
		b.link.Receive(out)
	}
}

// Text grouping tiers: a held text of at most quickText characters settles after quickWait, one of at most shortText after shortWait, and
// a longer one after Text grouping delay, each capped by that setting.
const (
	quickText = 320
	quickWait = 180 * time.Millisecond
	shortText = 1024
	shortWait = 240 * time.Millisecond
)

// textWait returns how long a held text of total characters waits for its sender's next text or media: a chunk near Telegram's split size
// waits for its continuation, short texts settle fast so a single message feels instant, and longer ones wait the configured cap. It
// returns 0 when only a split chunk may be held.
func (b *bot) textWait(total int, split bool) time.Duration {
	most := b.link.Config.GetDuration(telegramconfig.TextWait)
	switch {
	case split:
		return max(pasteWait, most)
	case most <= 0:
		return 0
	case total <= quickText:
		return min(most, quickWait)
	case total <= shortText:
		return min(most, shortWait)
	}
	return most
}

// absorb moves a held text from the same sender into out, text first and then the caption, unless the caption is a command, which must
// lead to parse.
func (b *bot) absorb(who string, out *gateway.Message) {
	key := "text:" + who
	b.mu.Lock()
	waiting := b.held[key]
	if waiting == nil || len(waiting.message.Files) > 0 {
		b.mu.Unlock()
		return
	}
	delete(b.held, key)
	b.mu.Unlock()
	waiting.timer.Stop()
	comment, caption := strings.TrimSpace(waiting.message.Text), strings.TrimSpace(out.Text)
	switch {
	case caption == "":
		out.Text = comment
	case strings.HasPrefix(caption, "/"):
		out.Text = caption + "\n\n" + comment
	default:
		out.Text = comment + "\n\n" + caption
	}
	out.Mentioned = out.Mentioned || waiting.message.Mentioned
	out.Others = (out.Others || waiting.message.Others) && !out.Mentioned
	if out.Reply == nil {
		out.Reply = waiting.message.Reply
	}
	b.mu.Lock()
	b.alias(out.Chat.ID, waiting.message.ID, out.ID)
	b.mu.Unlock()
}

// hold buffers out under key and resets its flush timer when additional parts arrive.
func (b *bot) hold(key string, out gateway.Message, wait time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if waiting := b.held[key]; waiting != nil {
		b.join(waiting, out)
		waiting.timer.Reset(wait)
		return
	}
	b.arrivals++
	waiting := &held{message: out, arrival: b.arrivals}
	waiting.timer = time.AfterFunc(wait, func() { b.expire(key, waiting) })
	b.held[key] = waiting
}

// join merges out into a held message and aliases out.ID to the combined message ID. Caller must hold b.mu.
func (b *bot) join(waiting *held, out gateway.Message) {
	whole := &waiting.message
	for _, file := range out.Files {
		if !slices.ContainsFunc(whole.Files, func(there gateway.File) bool { return there.ID != "" && there.ID == file.ID }) {
			whole.Files = append(whole.Files, file)
		}
	}
	switch {
	case whole.Text == "":
		whole.Text = out.Text
	case out.Text != "" && out.Text != whole.Text:
		whole.Text += "\n\n" + out.Text
	}
	whole.Mentioned = whole.Mentioned || out.Mentioned
	whole.Others = (whole.Others || out.Others) && !whole.Mentioned
	if whole.Reply == nil {
		whole.Reply = out.Reply
	}
	b.alias(out.Chat.ID, out.ID, whole.ID)
}

// joins attaches an immediate non-command text message to pending held photos from the same sender, flushing them together.
func (b *bot) joins(who string, out gateway.Message) bool {
	key := "photos:" + who
	b.mu.Lock()
	waiting := b.held[key]
	joined := waiting != nil && len(out.Files) == 0 && out.Press == nil && strings.TrimSpace(out.Text) != "" &&
		!strings.HasPrefix(strings.TrimSpace(out.Text), "/")
	if joined {
		b.join(waiting, out)
	}
	b.mu.Unlock()
	b.release(key)
	return joined
}

// continued groups a sender's quick consecutive texts into one message: Telegram splits a long paste into several messages, and a person
// often sends a thought in a few short ones. A held text also waits for media its sender sends right after it, which carries it. Each
// text resets the wait, measured by textWait on the text held so far.
func (b *bot) continued(who string, m *message, out gateway.Message) bool {
	key := "text:" + who
	if len(out.Files) > 0 || out.Press != nil || strings.HasPrefix(strings.TrimSpace(out.Text), "/") {
		b.release(key)
		return false
	}
	split := markup.UTF16(m.Text) >= pasteFloor
	b.mu.Lock()
	if waiting := b.held[key]; waiting != nil {
		whole := &waiting.message
		whole.Text = whole.Text + "\n" + out.Text
		whole.Mentioned = whole.Mentioned || out.Mentioned
		whole.Others = (whole.Others || out.Others) && !whole.Mentioned
		if whole.Reply == nil {
			whole.Reply = out.Reply
		}
		b.alias(out.Chat.ID, out.ID, whole.ID)
		waiting.timer.Reset(b.textWait(utf8.RuneCountInString(whole.Text), split))
		b.mu.Unlock()
		return true
	}
	wait := b.textWait(utf8.RuneCountInString(out.Text), split)
	if wait <= 0 {
		b.mu.Unlock()
		return false
	}
	b.arrivals++
	waiting := &held{message: out, arrival: b.arrivals}
	waiting.timer = time.AfterFunc(wait, func() { b.expire(key, waiting) })
	b.held[key] = waiting
	b.mu.Unlock()
	return true
}

// before flushes any buffered photos or long text for who before dispatching a subsequent message.
func (b *bot) before(who string) {
	b.release("photos:" + who)
	b.release("text:" + who)
}

// release immediately dispatches and clears any buffered message under key.
func (b *bot) release(key string) {
	b.mu.Lock()
	waiting := b.held[key]
	delete(b.held, key)
	b.mu.Unlock()
	if waiting != nil {
		waiting.timer.Stop()
		b.deliver(waiting)
	}
}

// expire dispatches waiting if it is still the active held entry for key when its timer fires.
func (b *bot) expire(key string, waiting *held) {
	b.mu.Lock()
	current := b.held[key] == waiting
	if current {
		delete(b.held, key)
	}
	b.mu.Unlock()
	if current {
		b.deliver(waiting)
	}
}

// flush dispatches all remaining buffered messages in arrival order on shutdown, holding them for the next connection when the link is
// closing.
func (b *bot) flush() {
	b.mu.Lock()
	waiting := slices.Collect(maps.Values(b.held))
	b.held = map[string]*held{}
	b.mu.Unlock()
	slices.SortFunc(waiting, func(x, y *held) int { return cmp.Compare(x.arrival, y.arrival) })
	for _, each := range waiting {
		each.timer.Stop()
	}
	b.deliverAll(waiting)
}

// alias maps a merged part message ID to the combined message head ID, evicting oldest entries past joinedKept, and lets the head's
// reply expectation answer for the part too. Caller must hold b.mu.
func (b *bot) alias(chat, id, head string) {
	if id == "" || id == head {
		return
	}
	b.mergeExpect(chat, head, id)
	key := chat + "\x00" + id
	if _, known := b.joined[key]; !known {
		b.joining = append(b.joining, key)
	}
	b.joined[key] = head
	for len(b.joining) > joinedKept {
		delete(b.joined, b.joining[0])
		b.joining = b.joining[1:]
	}
}

// head returns the combined message ID for id if it was merged into another message, or id otherwise.
func (b *bot) head(chat, id string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strs.Filled(b.joined[chat+"\x00"+id], id)
}

// convert translates a Telegram message into a gateway.Message.
func (b *bot) convert(m *message) gateway.Message {
	out := gateway.Message{ID: strconv.FormatInt(m.ID, 10), Chat: m.place(), Time: time.Unix(m.Date, 0)}
	if out.Chat.Thread != "" && !marked(out.Chat.Thread) {
		// Replies to a forum_topic_created service message give the initial topic title if not yet seen.
		if m.Reply != nil && m.Reply.TopicCreated != nil {
			b.topics.first(out.Chat.ID, m.Thread, m.Reply.TopicCreated.Name)
		}
		out.Chat.Topic, _ = b.topics.of(out.Chat.ID, out.Chat.Thread)
	}
	switch {
	case m.From != nil && (m.SenderChat == nil || m.From.Username != "Channel_Bot" && m.From.Username != "GroupAnonymousBot"):
		out.From = m.From.person()
	case m.SenderChat != nil:
		// Channel posts and anonymous group admin messages are attributed to SenderChat.
		out.From = gateway.Person{ID: strconv.FormatInt(m.SenderChat.ID, 10), Name: strs.Filled(m.SenderChat.Title, m.SenderChat.Username)}
	}
	text, entities := m.Text, m.Entities
	if text == "" {
		text, entities = m.Caption, m.CaptionEnt
	}
	out.Mentioned = out.Chat.Kind == gateway.Direct
	handle := strings.ToLower(b.handle())
	ours := "@" + handle
	units := utf16.Encode([]rune(text))
	// named is true when the text names someone other than this bot, so the bot's own handle stays in a group message's text.
	named := false
	for _, e := range entities {
		switch said := strings.ToLower(e.of(units)); {
		case handle != "" && (e.Type == "mention" && said == ours || e.Type == "bot_command" && strings.HasSuffix(said, ours)),
			e.Type == "text_mention" && e.User != nil && e.User.ID == b.id:
			out.Mentioned = true
		case e.Type == "mention" && said != "", e.Type == "text_mention" && e.User != nil:
			named = true
		}
	}
	// Fall back to plain-text @handle matching when entities are absent (e.g. messages from other bots).
	if len(entities) == 0 && handle != "" {
		for _, found := range atHandle().FindAllStringSubmatch(text, -1) {
			if strings.ToLower(found[1]) == handle {
				out.Mentioned = true
			}
		}
	}
	bots := botLike()
	// Only an opening command or a leading run of handles addresses another bot: a foreign handle later in the text only talks about it.
	switch target := foreignCommand(text, entities, units, handle); {
	case target != "":
		out.Others = true
		if out.Chat.Kind != gateway.Direct {
			out.Mentioned = false
		}
	case handle != "" && !out.Mentioned && slices.ContainsFunc(leadingHandles(text, entities, units), func(called string) bool {
		return called != handle && bots.MatchString(called)
	}):
		out.Others = true
	}
	if out.Others && !out.Mentioned {
		// The bot's own handle may be stale after a rename in @BotFather, so check it again out of band.
		b.recheck()
	}
	// Whether the message expects a reply is judged on the text as written, once the reply and mention it carries are known.
	written := text
	// Inline hyperlink URLs so the agent sees both link text and target URL.
	text = linked(text, entities)
	// Strip the bot's own @username from the prompt text, unless the group message also names someone else.
	if handle != "" && !(out.Chat.Kind == gateway.Group && named) {
		text = cleanTrigger(text, handle)
	}
	out.Text = text
	if shared := m.shared(); shared != "" {
		out.Text = strings.TrimSpace(text + "\n" + shared)
	}
	if reply := m.Reply; reply != nil && reply.TopicCreated == nil {
		quote := &gateway.Quote{ID: strconv.FormatInt(reply.ID, 10), From: reply.From.person(), Text: strs.Filled(reply.Text, reply.Caption,
			flattened(reply.Rich["blocks"])), Own: reply.From != nil && reply.From.ID == b.id}
		if m.Quote != nil && strings.TrimSpace(m.Quote.Text) != "" {
			quote.Text = m.Quote.Text
		}
		// Telegram omits text on replies to rich_message payloads, so look up the stored Markdown text.
		if quote.Own && strings.TrimSpace(quote.Text) == "" {
			quote.Text = b.riches.of(out.Chat.ID, quote.ID)
		}
		out.Reply = quote
		out.Mentioned = out.Mentioned || quote.Own
	}
	b.expect(out, m, written, entities, units, handle)
	out.Others = out.Others && !out.Mentioned
	out.Files = m.files()
	// Include attachments from the replied-to message so questions about an earlier image have context, marked as not sent with this one.
	if reply := m.Reply; reply != nil && reply.TopicCreated == nil {
		for _, file := range reply.files() {
			file.Caption = strings.TrimSpace(repliedFile + " " + file.Caption)
			file.Replied = true
			// Only a person's replied-to voice note goes to speech to text; a bot's (such as the bot's own spoken reply) is plain audio.
			if file.Kind == gateway.Voice && reply.From != nil && reply.From.Bot {
				file.Kind = gateway.Audio
			}
			out.Files = append(out.Files, file)
		}
	}
	if s := m.Sticker; s != nil {
		out.Text = strs.Filled(out.Text, s.sticker())
	}
	if d := m.Dice; d != nil {
		out.Text = strs.Filled(out.Text, fmt.Sprintf("[The user sent a Telegram dice: %s rolled %d.]", d.Emoji, d.Value))
	}
	return out
}

// repliedFile labels an attachment taken from the message being replied to.
const repliedFile = "[This file is from the message being replied to, not sent with this one.]"

// sticker returns a text summary of a sticker (emoji, set name, and animated note).
func (a *attachment) sticker() string {
	moving := a.Animated || a.Video
	said := "[The user sent a sticker"
	if moving {
		said = "[The user sent a moving sticker"
	}
	if a.Emoji != "" {
		said += " " + a.Emoji
	}
	if a.SetName != "" {
		said += " from the set " + a.SetName
	}
	if moving {
		said += ", which cannot be displayed"
	}
	return said + "]"
}

// flattened extracts plain text from rich message blocks, prefixing list items with their labels.
func flattened(blocks any) string {
	listed, _ := blocks.([]any)
	var lines []string
	for _, each := range listed {
		block, ok := each.(map[string]any)
		if !ok {
			continue
		}
		if block["type"] == "list" {
			items, _ := block["items"].([]any)
			for _, each := range items {
				item, ok := each.(map[string]any)
				if !ok {
					continue
				}
				text := flattened(item["blocks"])
				if text == "" {
					continue
				}
				if label, _ := item["label"].(string); label != "" {
					text = label + " " + text
				}
				lines = append(lines, text)
			}
			continue
		}
		if text := worded(block["text"]); text != "" {
			lines = append(lines, text)
		}
	}
	var kept []string
	for _, line := range strings.Split(strings.Join(lines, "\n"), "\n") {
		if line = strings.TrimRightFunc(line, unicode.IsSpace); line != "" {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

// worded recursively extracts plain text from a rich-message text span or array.
func worded(piece any) string {
	switch value := piece.(type) {
	case string:
		return value
	case []any:
		var text strings.Builder
		for _, each := range value {
			text.WriteString(worded(each))
		}
		return text.String()
	case map[string]any:
		for _, key := range []string{"text", "children"} {
			if inner, ok := value[key]; ok && inner != nil {
				return worded(inner)
			}
		}
	}
	return ""
}

// files converts attached Telegram media into gateway.File entries.
func (m *message) files() []gateway.File {
	var out []gateway.File
	add := func(kind string, a *attachment, name string) {
		if a == nil {
			return
		}
		out = append(out, gateway.File{Kind: kind, ID: a.ID, Name: strs.Filled(a.Name, name), MIME: a.MIME, Size: a.Size,
			Seconds: a.Duration, Caption: m.Caption})
	}
	if len(m.Photo) > 0 {
		// PhotoSize entries are ordered smallest to largest; pick the largest resolution.
		largest := m.Photo[len(m.Photo)-1]
		largest.MIME = "image/jpeg"
		add(gateway.Image, &largest, "photo.jpg")
	}
	add(gateway.Voice, m.Voice, "voice.ogg")
	add(gateway.Audio, m.Audio, "audio.mp3")
	add(gateway.Video, m.Video, "video.mp4")
	add(gateway.Video, m.VideoNote, "video.mp4")
	// Telegram sends an animation alongside a fallback document entry for the same file.
	if m.Animation != nil {
		add(gateway.Animation, m.Animation, "animation.mp4")
	} else {
		add(gateway.Document, m.Document, "")
	}
	// Animated/video stickers cannot be rendered as static images; only their text summary is included.
	if s := m.Sticker; s != nil && !s.Animated && !s.Video {
		still := *s
		still.MIME = "image/webp"
		add(gateway.Sticker, &still, "sticker.webp")
	}
	return out
}

// shared formats a shared location, contact card, or poll as a single descriptive line.
func (m *message) shared() string {
	switch {
	case m.Location != nil:
		at := fmt.Sprintf("%g, %g", m.Location.Latitude, m.Location.Longitude)
		place := "a place"
		if venue := m.Venue; venue != nil {
			place = strings.TrimSuffix(strings.Join([]string{venue.Title, venue.Address}, ", "), ", ")
		}
		return fmt.Sprintf("[The user shared %s at %s: https://maps.google.com/?q=%s]", place, at, url.QueryEscape(at))
	case m.Contact != nil:
		return fmt.Sprintf("[The user shared the contact %s, %s]", strs.Filled(strings.TrimSpace(m.Contact.First+" "+m.Contact.Last),
			"without a name"), m.Contact.Phone)
	case m.Poll != nil:
		choices := make([]string, 0, len(m.Poll.Options))
		for _, option := range m.Poll.Options {
			choices = append(choices, option.Text)
		}
		return fmt.Sprintf("[The user posted a poll asking %s, with options %s]", m.Poll.Question, strs.And(choices))
	}
	return ""
}

// linked appends each text_link URL in parentheses after its anchor text, inserting from back to front so UTF-16 offsets remain valid.
func linked(text string, entities []entity) string {
	units := utf16.Encode([]rune(text))
	var links []entity
	for _, e := range entities {
		if e.Type == "text_link" && e.URL != "" && e.Offset >= 0 && e.Length > 0 && e.Offset+e.Length <= len(units) {
			links = append(links, e)
		}
	}
	if len(links) == 0 {
		return text
	}
	slices.SortFunc(links, func(x, y entity) int { return cmp.Compare(y.Offset+y.Length, x.Offset+x.Length) })
	for _, e := range links {
		units = slices.Insert(units, e.Offset+e.Length, utf16.Encode([]rune(" ("+e.URL+")"))...)
	}
	return string(utf16.Decode(units))
}

// Fetch downloads an incoming Telegram file via getFile, reading directly from disk when served by a local Bot API server or when its
// storage is mounted at Server file folder. getFile and the download are a pure read, so a transport failure is replayed after
// fetchDelays.
func (b *bot) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	limit := int64(fetchLimit)
	if b.local {
		limit = localFetchLimit
	}
	if file.Size > limit {
		return nil, b.tooBig(file, limit)
	}
	for attempt := 0; ; attempt++ {
		body, err := b.fetchOnce(ctx, file, limit)
		if err == nil || attempt >= len(fetchDelays) || !fetchAgain(err) || ctx.Err() != nil {
			return body, err
		}
		b.link.Log().Warn().Err(err).Str("file", file.Name).Int("attempt", attempt+1).Msg("Telegram file fetch failed; retrying")
		if !wire.Sleep(ctx, fetchDelays[attempt]) {
			return nil, ctx.Err()
		}
	}
}

// fetchOnce resolves file with getFile and opens its bytes once.
func (b *bot) fetchOnce(ctx context.Context, file gateway.File, limit int64) (io.ReadCloser, error) {
	var found struct {
		Path string `json:"file_path"`
	}
	if err := b.call(ctx, "getFile", map[string]any{"file_id": file.ID}, &found); err != nil {
		if refused, ok := errors.AsType[*failure](err); ok && strings.Contains(strings.ToLower(refused.Description), "file is too big") {
			return nil, b.tooBig(file, limit)
		}
		return nil, err
	}
	if b.local {
		if path, ok := mounted(found.Path, b.localRoot()); ok {
			if kept, err := os.Open(path); err == nil {
				return onDisk{file: kept, token: b.token}, nil
			}
		}
		if served(found.Path, b.token) && fsx.IsFile(found.Path) {
			if kept, err := os.Open(found.Path); err == nil {
				return onDisk{file: kept, token: b.token}, nil
			}
		}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, b.files+"/"+found.Path, nil)
	if err != nil {
		return nil, scrub(err, b.token)
	}
	response, err := b.client.Do(request)
	if err != nil {
		return nil, scrub(err, b.token)
	}
	if response.StatusCode/100 != 2 {
		response.Body.Close()
		return nil, &gateway.StatusError{Address: "Telegram file " + file.ID, Code: response.StatusCode, Status: response.Status}
	}
	return response.Body, nil
}

// served reports whether path is an absolute path inside a local Bot API server's token directory without traversal.
func served(path, token string) bool {
	if token == "" || !filepath.IsAbs(path) {
		return false
	}
	parts := strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' })
	at := slices.Index(parts, token)
	return at >= 0 && at < len(parts)-1 && !slices.Contains(parts, "..")
}

// onDisk wraps an open local Bot API file handle so any read/close error has the bot token scrubbed.
type onDisk struct {
	file  *os.File
	token string
}

// Read reads bytes from the file and scrubs the bot token from any error.
func (d onDisk) Read(into []byte) (int, error) {
	n, err := d.file.Read(into)
	return n, scrub(err, d.token)
}

// Close closes the file and scrubs the bot token from any error.
func (d onDisk) Close() error {
	return scrub(d.file.Close(), d.token)
}

// tooBig returns a permanent refusal when a file exceeds the Bot API download size cap.
func (b *bot) tooBig(file gateway.File, limit int64) error {
	said := fmt.Sprintf("%s exceeds Telegram's %s bot download limit.", strs.Filled(file.Name, "The file"),
		strs.Size(float64(limit)))
	if !b.local {
		said += " A self-hosted Bot API server (Address in /settings telegram) supports files up to 2 GB."
	}
	return gateway.Refuse(errors.New(said))
}

// Describe fetches metadata for a Telegram chat ID.
func (b *bot) Describe(ctx context.Context, id string) (gateway.Chat, error) {
	var found chat
	if err := b.call(ctx, "getChat", map[string]any{"chat_id": b.target(id)}, &found); err != nil {
		return gateway.Chat{}, err
	}
	return (&message{Chat: found}).place(), nil
}
