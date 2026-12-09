package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	telegramconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// update is one event that Telegram sends the bot
type update struct {
	ID      int64    `json:"update_id"`
	Message *message `json:"message"`
	Post    *message `json:"channel_post"`
	// Edited and EditedPost carry a message or a channel post after its writer changed it
	Edited     *message `json:"edited_message"`
	EditedPost *message `json:"edited_channel_post"`
	Callback   *struct {
		ID      string   `json:"id"`
		From    *user    `json:"from"`
		Message *message `json:"message"`
		Data    string   `json:"data"`
	} `json:"callback_query"`
	// Stopped reports that the user pressed the stop button on a draft reply
	Stopped *struct {
		Chat   chat  `json:"chat"`
		Thread int64 `json:"message_thread_id"`
	} `json:"stopped_message_generation"`
	// The next four fields come from business account chats where the account owner lets the bot answer: the bot connection to the
	// account or a change to its rights, a new or changed message in an account chat, and deleted messages
	Connection     *connection `json:"business_connection"`
	Business       *message    `json:"business_message"`
	EditedBusiness *message    `json:"edited_business_message"`
	Deleted        *struct {
		Connection string  `json:"business_connection_id"`
		Chat       chat    `json:"chat"`
		IDs        []int64 `json:"message_ids"`
	} `json:"deleted_business_messages"`
	// Inline carries the text that a user typed after the bot handle in any chat, with the query id and the result page offset
	Inline *struct {
		ID     string `json:"id"`
		From   *user  `json:"from"`
		Query  string `json:"query"`
		Offset string `json:"offset"`
	} `json:"inline_query"`
	// Reacted carries the emoji that a user, or a chat on behalf of a user, set on a message, before and after the change
	Reacted *struct {
		Chat    chat       `json:"chat"`
		Message int64      `json:"message_id"`
		User    *user      `json:"user"`
		Actor   *chat      `json:"actor_chat"`
		Before  []reaction `json:"old_reaction"`
		After   []reaction `json:"new_reaction"`
	} `json:"message_reaction"`
}

// reaction is an emoji on a message: a standard Telegram emoji, or a custom emoji with its id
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
	// LanguageCode is the IETF language tag for the user's Telegram app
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
	// Direct marks the chat where users send direct messages to a channel, with one topic for each sender
	Direct bool `json:"is_direct_messages"`
}

// connection is the bot connection to a business account, where the account owner lets the bot answer in the account chats
type connection struct {
	ID string `json:"id"`
	// Enabled reports that the owner has not removed the bot from the account
	Enabled bool `json:"is_enabled"`
	// Reply and Rights.Reply report that the bot may answer in the account chats. The older Bot API sends Reply, and the current Bot API
	// sends Rights
	Reply  bool `json:"can_reply"`
	Rights *struct {
		Reply bool `json:"can_reply"`
	} `json:"rights"`
}

// entity marks a part of the message text with a meaning, for example a mention or the words that hide a link
type entity struct {
	Type   string `json:"type"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
	User   *user  `json:"user"`
	URL    string `json:"url"`
}

// attachment describes a file in a Telegram message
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
	// TopicCreated marks the service message that announces a new forum topic. Every later message in that topic replies to the
	// announcement. TopicEdited marks the service message that announces a new topic name
	TopicCreated *topicNote `json:"forum_topic_created"`
	TopicEdited  *topicNote `json:"forum_topic_edited"`
	Quote        *struct {
		Text string `json:"text"`
	} `json:"quote"`
	// Location, Venue, Contact and Poll carry a shared map point, the venue title and address at that point, a contact card, and a poll
	// with its options
	Location *struct {
		Latitude  float64 `json:"latitude"`
		Longitude float64 `json:"longitude"`
	} `json:"location"`
	Venue *struct {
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
	// Business is the business connection id when the chat belongs to a business account and the bot answers for the account owner
	Business string `json:"business_connection_id"`
	// DirectTopic is the message topic in a chat for direct messages to a channel, together with the user who writes to the channel
	DirectTopic *struct {
		ID   int64 `json:"topic_id"`
		User *user `json:"user"`
	} `json:"direct_messages_topic"`
	// Rich carries the text blocks in a rich message
	Rich map[string]any `json:"rich_message"`
}

// held is a message that the bot keeps back for a short wait, because more parts may join it. The parts reach the host as one message
// after a wait passes with no new part
type held struct {
	message gateway.Message
	timer   *time.Timer
}

// topicNote is the topic name in a Telegram service message about a forum topic
type topicNote struct {
	Name string `json:"name"`
}

// joinedKept caps the joined message ids that the bot remembers, so an edit to a joined part reaches the host as an edit to the combined
// message
const joinedKept = 1024

// businessMark starts a thread value for a business account connection, and the bot writes in that chat as the account. directMark
// starts a thread value for the topic that belongs to one sender in a chat for direct messages to a channel. These thread values never
// identify a forum topic
const (
	businessMark = "business-"
	directMark   = "dm-"
)

// atHandle finds a handle after an at sign when the character before the at sign does not join the handle to a word, an address or a
// path. botLike matches a bot handle, which always ends in bot on Telegram
var (
	atHandle = regexp.MustCompile("(?:^|[^A-Za-z0-9_`/])@([A-Za-z0-9_]{2,31})\\b")
	botLike  = regexp.MustCompile(`(?i)^[a-z0-9_]{2,29}bot$`)
)

// business returns the business connection id that a thread value carries, and false when the thread has no business connection
func business(thread string) (string, bool) {
	connection, ok := strings.CutPrefix(thread, businessMark)
	return connection, ok && connection != ""
}

// directTopic returns the sender topic number that a thread value carries for a chat with direct messages to a channel, and false when
// the thread value has no such topic number
func directTopic(thread string) (int64, bool) {
	number, ok := strings.CutPrefix(thread, directMark)
	if !ok {
		return 0, false
	}
	topic, err := strconv.ParseInt(number, 10, 64)
	return topic, err == nil && topic > 0
}

// marked reports whether the thread value marks a way to write in a chat, not a forum topic
func marked(thread string) bool {
	_, account := business(thread)
	_, topic := directTopic(thread)
	return account || topic
}

// command returns the command word at the start of the text, in lower case and without the slash or a bot handle after it, and the rest
// of the text. The word is empty when the text does not start with a command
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

// called returns the user's first and last names, or the handle when both names are empty
func (u *user) called() string {
	if u == nil {
		return ""
	}
	return strs.Filled(strings.TrimSpace(u.FirstName+" "+u.LastName), u.Username)
}

// person converts the user to a gateway.Person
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

// private reports whether the message comes from a direct chat between a user and the bot, not from a business account chat
func (m *message) private() bool {
	return m.Chat.Type == "private" && m.Business == ""
}

// place returns the chat where the message was written, with the chat id, and the forum topic or direct chat topic that has the message.
// A business account chat is separate from the bot's own chat with the same user, and each user who writes to a channel has a separate
// topic in the channel direct messages chat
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
	// The first topic in a direct chat is the chat itself, like the first topic in a forum
	case m.Thread > 1 && (m.Topic || m.Chat.Type == "private"):
		place.Thread = strconv.FormatInt(m.Thread, 10)
	}
	return place
}

// pictured reports whether the message is a photo or an image file outside an album. Photos that the user sends right after it join it
func (m *message) pictured() bool {
	return m.Album == "" && (len(m.Photo) > 0 || m.Document != nil && m.Animation == nil && strings.HasPrefix(m.Document.MIME, "image/"))
}

// of returns the entity text. Telegram gives the entity offset and length in UTF-16 units
func (e entity) of(text []uint16) string {
	if e.Offset < 0 || e.Length < 0 || e.Offset+e.Length > len(text) {
		return ""
	}
	return string(utf16.Decode(text[e.Offset : e.Offset+e.Length]))
}

// took handles one update: it passes a button press, a new or changed message, deleted business messages, a reaction or a pressed stop
// button to the host, records the rights from a business connection, and answers an inline query
func (b *bot) took(u update) {
	switch {
	case u.Callback != nil:
		press := u.Callback
		if press.Message == nil || press.From == nil {
			b.answerPress(press.ID, "")
			return
		}
		pressed := gateway.Message{ID: press.ID, Chat: press.Message.place(), From: press.From.person(),
			Press: &gateway.Press{Data: b.uncarried(press.Data), Message: strconv.FormatInt(press.Message.ID, 10), Token: press.ID}}
		b.remember(pressed)
		// The messages that the user sent before the press reach the host first
		b.before(writer(pressed))
		b.link.Receive(pressed)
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
		// Telegram waits for the inline answer, and later updates do not wait for it, so the answer runs in its own goroutine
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
		// Drafts exist only in direct chats, where the user id on Telegram equals the chat id
		stopped := &message{Chat: u.Stopped.Chat, Thread: u.Stopped.Thread}
		stopped.Chat.Type = "private"
		b.link.Receive(gateway.Message{Chat: stopped.place(), Stop: true, From: gateway.Person{ID: strconv.FormatInt(u.Stopped.Chat.ID, 10),
			Name: strings.TrimSpace(u.Stopped.Chat.FirstName + " " + u.Stopped.Chat.LastName)}})
	}
}

// marks returns the emoji in the reactions, with a custom emoji given by its id. A reaction without an emoji, for example a paid
// reaction, adds nothing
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

// connected records whether the business connection lets the bot answer in the account chats, and returns that answer
func (b *bot) connected(c connection) bool {
	reply := c.Enabled && (c.Reply || c.Rights != nil && c.Rights.Reply)
	b.mu.Lock()
	b.answering[c.ID] = reply
	b.mu.Unlock()
	return reply
}

// answers reports whether the business connection lets the bot answer in the account chats. The bot asks Telegram when the first message
// from the account arrives, and answers when Telegram does not reply, because the account owner connected the bot to answer
func (b *bot) answers(id string) bool {
	b.mu.Lock()
	reply, known := b.answering[id]
	b.mu.Unlock()
	if known {
		return reply
	}
	var found connection
	if err := b.call(b.link.Context(), "getBusinessConnection", map[string]any{"business_connection_id": id}, &found); err != nil {
		b.link.Log().Warn().Err(err).Msg("Telegram did not report the bot rights for a business account")
		return true
	}
	return b.connected(found)
}

// foreign reports whether the message comes from someone the bot does not answer. In a business account chat, the bot answers only the
// user with the chat id, never the account owner or the bot writing for the owner. In a channel direct messages chat, the bot does not
// answer the channel. The bot also skips every message from a business account where the owner lets the bot read without answering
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
			Msg("A business account lets the bot read its chats without answering, so the bot skips the message")
		return true
	}
	return false
}

// writer returns the key for one sender in one chat place: the chat id, the thread and the sender id
func writer(out gateway.Message) string {
	return out.Chat.ID + ":" + out.Chat.Thread + ":" + out.From.ID
}

// changed passes an edited message to the host with its current content, under its own id or under the combined message id when the
// edited message joined another message. The messages that the bot holds back for the same sender reach the host first. Telegram also
// reports edits to service messages and to messages without text or files, and changed drops those edits
func (b *bot) changed(m *message) {
	if m.From != nil && m.From.ID == b.id || m.TopicCreated != nil || m.TopicEdited != nil || b.foreign(m) {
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

// arrived passes a new message to the host. Album pictures wait for the rest of the album, a photo waits for the photos right after it,
// and a long text waits for its remaining parts, and each group reaches the host as one message. A text without a command right after
// photos joins them. Any other message from the same sender first releases the held messages from that sender, so the messages keep
// their order
func (b *bot) arrived(m *message) {
	// Telegram service messages in a chat do not need an answer. A note about a topic gives the topic name. When a user named the topic,
	// the bot keeps that name. When a user just made a topic in their direct chat, the messages they send right after outside any topic
	// go to that topic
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
	// The bot also skips its own messages and messages from senders it does not answer
	if m.From != nil && m.From.ID == b.id || b.foreign(m) {
		return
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
	// A command from the menu reaches the host under the host command name, and the bot sets the menu in each forum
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
			// Inside a topic, /topic with a session name resumes that session there, like /resume
			if word, rest := command(out.Text); (word == "topic" || word == "topics") && rest != "" && !topicWords[strings.ToLower(rest)] {
				out.Text = "/resume " + rest
			}
		}
	}
	who := writer(out)
	switch wait := b.link.Config.GetDuration(telegramconfig.PhotoWait); {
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

// hold keeps the message back under the key while more parts may join it. Each part that joins starts the wait again
func (b *bot) hold(key string, out gateway.Message, wait time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if waiting := b.held[key]; waiting != nil {
		b.join(waiting, out)
		waiting.timer.Reset(wait)
		return
	}
	waiting := &held{message: out}
	waiting.timer = time.AfterFunc(wait, func() { b.expire(key, waiting) })
	b.held[key] = waiting
}

// join adds a message to a held message and runs with the lock held. It appends the new files and skips each file already in the held
// message, appends the text when it differs, and merges the mentions. The combined message keeps the id from the first message, and
// the bot maps the added message id to that id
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

// joins reports whether a text that the sender sent right after their held photos joins those photos, which then reach the host at once
// with the text. The held photos reach the host in every case, before any other message from the sender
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

// continued holds a long text for a short wait, because the Telegram app splits a text over the limit into separate messages. A text
// near the limit waits for the next text from the same sender in the same chat place, which joins it, and the joined text reaches the
// host after a wait with no new part. continued returns false when the text goes straight to the host. A file, a press or a command
// first releases the long text held for the sender
func (b *bot) continued(who string, m *message, out gateway.Message) bool {
	key := "text:" + who
	if len(out.Files) > 0 || out.Press != nil || strings.HasPrefix(strings.TrimSpace(out.Text), "/") {
		b.release(key)
		return false
	}
	long := markup.UTF16(m.Text) >= pasteFloor
	b.mu.Lock()
	if waiting := b.held[key]; waiting != nil {
		whole := &waiting.message
		whole.Text = whole.Text + "\n" + out.Text
		whole.Mentioned = whole.Mentioned || out.Mentioned
		whole.Others = (whole.Others || out.Others) && !whole.Mentioned
		b.alias(out.Chat.ID, out.ID, whole.ID)
		if long {
			waiting.timer.Reset(pasteWait)
		} else {
			waiting.timer.Reset(pasteSettle)
		}
		b.mu.Unlock()
		return true
	}
	if !long {
		b.mu.Unlock()
		return false
	}
	waiting := &held{message: out}
	waiting.timer = time.AfterFunc(pasteWait, func() { b.expire(key, waiting) })
	b.held[key] = waiting
	b.mu.Unlock()
	return true
}

// before releases the photos and the long text held for the sender, so they reach the host before the next message from that sender
func (b *bot) before(who string) {
	b.release("photos:" + who)
	b.release("text:" + who)
}

// release passes the message held under the key to the host at once, and does nothing when no message waits there
func (b *bot) release(key string) {
	b.mu.Lock()
	waiting := b.held[key]
	delete(b.held, key)
	b.mu.Unlock()
	if waiting != nil {
		waiting.timer.Stop()
		if b.link.Context().Err() == nil {
			b.link.Receive(waiting.message)
		}
	}
}

// expire passes the held message to the host after its wait ends with no new part. It passes only that message, never a newer message
// held under the same key
func (b *bot) expire(key string, waiting *held) {
	b.mu.Lock()
	current := b.held[key] == waiting
	if current {
		delete(b.held, key)
	}
	b.mu.Unlock()
	if current && b.link.Context().Err() == nil {
		b.link.Receive(waiting.message)
	}
}

// flush passes every held message to the host when the connection ends
func (b *bot) flush() {
	b.mu.Lock()
	waiting := b.held
	b.held = map[string]*held{}
	b.mu.Unlock()
	for _, each := range waiting {
		each.timer.Stop()
		b.link.Receive(each.message)
	}
}

// alias records that the message with the id joined the combined message with the head id, and forgets the oldest records past
// joinedKept. It runs with the lock held
func (b *bot) alias(chat, id, head string) {
	if id == "" || id == head {
		return
	}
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

// head returns the host id for a chat message: the combined message id when the message joined another message, otherwise its own id
func (b *bot) head(chat, id string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strs.Filled(b.joined[chat+"\x00"+id], id)
}

// convert turns a Telegram message into a gateway message
func (b *bot) convert(m *message) gateway.Message {
	out := gateway.Message{ID: strconv.FormatInt(m.ID, 10), Chat: m.place(), Time: time.Unix(m.Date, 0)}
	if out.Chat.Thread != "" && !marked(out.Chat.Thread) {
		// Every message in a topic replies to the service message that announced the topic, and that message gives the first topic name
		if m.Reply != nil && m.Reply.TopicCreated != nil {
			b.topics.first(out.Chat.ID, m.Thread, m.Reply.TopicCreated.Name)
		}
		out.Chat.Topic, _ = b.topics.of(out.Chat.ID, out.Chat.Thread)
	}
	switch {
	case m.From != nil && (m.SenderChat == nil || m.From.Username != "Channel_Bot" && m.From.Username != "GroupAnonymousBot"):
		out.From = m.From.person()
	case m.SenderChat != nil:
		// A channel post or a post by an anonymous group admin comes from the chat itself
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
	for _, e := range entities {
		switch said := strings.ToLower(e.of(units)); {
		case handle != "" && (e.Type == "mention" && said == ours || e.Type == "bot_command" && strings.HasSuffix(said, ours)),
			e.Type == "text_mention" && e.User != nil && e.User.ID == b.id:
			out.Mentioned = true
		case e.Type == "mention" && botLike.MatchString(strings.TrimPrefix(said, "@")),
			e.Type == "text_mention" && e.User != nil && e.User.Bot, e.Type == "bot_command" && strings.Contains(said, "@"):
			out.Others = true
		}
	}
	// A text without entities, which another bot may send, mentions bots through the handles in the text
	if len(entities) == 0 {
		for _, found := range atHandle.FindAllStringSubmatch(text, -1) {
			switch called := strings.ToLower(found[1]); {
			case handle != "" && called == handle:
				out.Mentioned = true
			case botLike.MatchString(called):
				out.Others = true
			}
		}
	}
	// Telegram sends the link address apart from the link words, so the bot writes the address after the words for the agent
	text = linked(text, entities)
	// The bot handle is never part of the user's request, so convert removes the handle anywhere in the text
	if handle != "" {
		callout := regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_.@/])@` + regexp.QuoteMeta(handle) + `\b[,:\-]*\s*`)
		if rest := strings.TrimSpace(callout.ReplaceAllString(text, "${1}")); rest != "" {
			text = rest
		}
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
		// Telegram does not send the text for a rich message in a reply, so the bot uses the text that it posted there itself
		if quote.Own && strings.TrimSpace(quote.Text) == "" {
			quote.Text = b.riches.of(out.Chat.ID, quote.ID)
		}
		out.Reply = quote
		out.Mentioned = out.Mentioned || quote.Own
	}
	out.Others = out.Others && !out.Mentioned
	out.Files = m.files()
	// The reply also carries the files from the answered message, because a question in a reply to a picture is about that picture
	if reply := m.Reply; reply != nil && reply.TopicCreated == nil {
		out.Files = append(out.Files, reply.files()...)
	}
	if s := m.Sticker; s != nil {
		out.Text = strs.Filled(out.Text, s.sticker())
	}
	return out
}

// sticker describes the sticker in words: its emoji, its set and whether it moves. A moving sticker has no picture for the agent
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
		said += ", which can't be shown"
	}
	return said + "]"
}

// flattened returns the plain text in rich message blocks, with each list item after its label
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

// worded returns the plain text in one piece of a rich message block: a string, a list of pieces joined in order, or the text or
// children field in an object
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

// files returns the message files as gateway files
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
		// Telegram lists the photo sizes from smallest to largest
		largest := m.Photo[len(m.Photo)-1]
		largest.MIME = "image/jpeg"
		add(gateway.Image, &largest, "photo.jpg")
	}
	add(gateway.Voice, m.Voice, "voice.ogg")
	add(gateway.Audio, m.Audio, "audio.mp3")
	add(gateway.Video, m.Video, "video.mp4")
	add(gateway.Video, m.VideoNote, "video.mp4")
	// Telegram sends an animation together with a document for the same file
	if m.Animation != nil {
		add(gateway.Animation, m.Animation, "animation.mp4")
	} else {
		add(gateway.Document, m.Document, "")
	}
	// A moving sticker has no picture to show, so only its description in words reaches the agent
	if s := m.Sticker; s != nil && !s.Animated && !s.Video {
		still := *s
		still.MIME = "image/webp"
		add(gateway.Sticker, &still, "sticker.webp")
	}
	return out
}

// shared describes a shared map point, contact card or poll in one line for the agent. It returns an empty string when the message has
// no shared location, contact or poll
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
		return fmt.Sprintf("[The user posted a poll asking %s, with the choices %s]", m.Poll.Question, strs.And(choices))
	}
	return ""
}

// linked returns the text with each link address written after the link words. Telegram gives link offsets in UTF-16 units, so linked
// inserts the last address first and the earlier offsets stay valid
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

// Fetch opens a file that a user sent, after getFile finds the file by its id. Telegram's own servers give bots files up to 20 MB, and
// a Bot API server that the user runs gives larger files. A Bot API server on this computer answers with a local path, and Fetch reads
// that file from disk when served accepts the path. Every other file comes from the file address, which has the bot token in it, so
// every failure comes back without the token
func (b *bot) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	limit := int64(fetchLimit)
	if b.local {
		limit = localFetchLimit
	}
	if file.Size > limit {
		return nil, b.tooBig(file, limit)
	}
	var found struct {
		Path string `json:"file_path"`
	}
	if err := b.call(ctx, "getFile", map[string]any{"file_id": file.ID}, &found); err != nil {
		if refused, ok := errors.AsType[*failure](err); ok && strings.Contains(strings.ToLower(refused.Description), "file is too big") {
			return nil, b.tooBig(file, limit)
		}
		return nil, err
	}
	if b.local && served(found.Path, b.token) && fsx.IsFile(found.Path) {
		if kept, err := os.Open(found.Path); err == nil {
			return onDisk{file: kept, token: b.token}, nil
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
		return nil, &gateway.StatusError{Address: "Telegram's file " + file.ID, Code: response.StatusCode, Status: response.Status}
	}
	return response.Body, nil
}

// served reports whether a getFile path points to a file that a Bot API server on this computer keeps for the bot. Such a server keeps
// every file in a folder named after the bot token, so the path must be absolute, must have a folder named after the token with a name
// after that folder, and must not have a .. part. Fetch does not read any other file on this computer, so a Bot API server can't give
// the agent any other local file
func served(path, token string) bool {
	if token == "" || !filepath.IsAbs(path) {
		return false
	}
	parts := strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' })
	at := slices.Index(parts, token)
	return at >= 0 && at < len(parts)-1 && !slices.Contains(parts, "..")
}

// onDisk is a file that a Bot API server on this computer keeps in the folder named after the bot token. A failure to read or close the
// file includes its path, so onDisk returns each failure without the token
type onDisk struct {
	file  *os.File
	token string
}

// Read reads from the file and returns a failure without the token
func (d onDisk) Read(into []byte) (int, error) {
	n, err := d.file.Read(into)
	return n, scrub(err, d.token)
}

// Close closes the file and returns a failure without the token
func (d onDisk) Close() error {
	return scrub(d.file.Close(), d.token)
}

// tooBig refuses a file over the limit, and tells the user that their own Bot API server accepts larger files
func (b *bot) tooBig(file gateway.File, limit int64) error {
	said := fmt.Sprintf("%s is larger than the %s limit for files that a bot takes from Telegram.", strs.Filled(file.Name, "The file"),
		strs.Size(float64(limit)))
	if !b.local {
		said += " Your own Bot API server accepts files up to 2 GB. Put its address into Address in /settings telegram."
	}
	return gateway.Refuse(errors.New(said))
}

// Describe asks Telegram for the chat with the id and returns the chat place
func (b *bot) Describe(ctx context.Context, id string) (gateway.Chat, error) {
	var found chat
	if err := b.call(ctx, "getChat", map[string]any{"chat_id": b.target(id)}, &found); err != nil {
		return gateway.Chat{}, err
	}
	return (&message{Chat: found}).place(), nil
}
