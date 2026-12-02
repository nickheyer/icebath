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
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// One thing Telegram tells the bot of
type update struct {
	ID      int64    `json:"update_id"`
	Message *message `json:"message"`
	Post    *message `json:"channel_post"`
	// A message or a post its writer changed, as it stands now
	Edited     *message `json:"edited_message"`
	EditedPost *message `json:"edited_channel_post"`
	Callback   *struct {
		ID      string   `json:"id"`
		From    *user    `json:"from"`
		Message *message `json:"message"`
		Data    string   `json:"data"`
	} `json:"callback_query"`
	// The person pressed the button that stops the reply being written, which the draft of the reply shows
	Stopped *struct {
		Chat   chat  `json:"chat"`
		Thread int64 `json:"message_thread_id"`
	} `json:"stopped_message_generation"`
	// What happens in the chats of a business account whose owner has the bot answer for them: the bot was connected to the account or
	// what it may do there changed, a message of one of its chats arrived or was changed, and messages were deleted
	Connection     *connection `json:"business_connection"`
	Business       *message    `json:"business_message"`
	EditedBusiness *message    `json:"edited_business_message"`
	Deleted        *struct {
		Connection string  `json:"business_connection_id"`
		Chat       chat    `json:"chat"`
		IDs        []int64 `json:"message_ids"`
	} `json:"deleted_business_messages"`
	// What a person typed after the bot's handle in any chat, and the page of answers Telegram asks for
	Inline *struct {
		ID     string `json:"id"`
		From   *user  `json:"from"`
		Query  string `json:"query"`
		Offset string `json:"offset"`
	} `json:"inline_query"`
	// The emoji a person, or a chat in their name, set on a message, before and after they changed them
	Reacted *struct {
		Chat    chat       `json:"chat"`
		Message int64      `json:"message_id"`
		User    *user      `json:"user"`
		Actor   *chat      `json:"actor_chat"`
		Before  []reaction `json:"old_reaction"`
		After   []reaction `json:"new_reaction"`
	} `json:"message_reaction"`
}

// An emoji set on a message: one of Telegram's own, or a custom one by its id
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
	// Language of the person's Telegram, an IETF tag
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
	// A chat of the direct messages people send a channel, with a topic for each of them
	Direct bool `json:"is_direct_messages"`
}

// The bot's connection to a business account, whose owner has the bot answer in the account's chats
type connection struct {
	ID string `json:"id"`
	// The owner did not take the bot off the account
	Enabled bool `json:"is_enabled"`
	// The bot may answer in the account's chats, as older Bot APIs say it and as today's does
	Reply  bool `json:"can_reply"`
	Rights *struct {
		Reply bool `json:"can_reply"`
	} `json:"rights"`
}

// Part of a message's text that means something, such as a name that calls someone or words a link hides behind
type entity struct {
	Type   string `json:"type"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
	User   *user  `json:"user"`
	URL    string `json:"url"`
}

// A file as Telegram describes it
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
	// Marks a message that only says a forum topic was made, which every message of the topic then answers, and one that only says a
	// topic was given another name
	TopicCreated *topicNote `json:"forum_topic_created"`
	TopicEdited  *topicNote `json:"forum_topic_edited"`
	Quote        *struct {
		Text string `json:"text"`
	} `json:"quote"`
	// A place on the map, with the name and address of a venue there, a person's contact card, and a poll with its choices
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
	// Connection of the business account whose chat the message is of, where the bot answers for the account's owner
	Business string `json:"business_connection_id"`
	// Topic of a chat of the direct messages of a channel that the message is in, the one of the person who writes to the channel
	DirectTopic *struct {
		ID   int64 `json:"topic_id"`
		User *user `json:"user"`
	} `json:"direct_messages_topic"`
	// What a rich message says, as its blocks of text
	Rich map[string]any `json:"rich_message"`
}

// Messages held back a moment for what may yet join them, which go on as one once no more came for a while
type held struct {
	message gateway.Message
	timer   *time.Timer
}

// What a note of Telegram about a topic says of the topic
type topicNote struct {
	Name string `json:"name"`
}

// Most of the messages that went on as part of another that are remembered, so a change of one is told as a change of the whole
const joinedKept = 1024

// Starts of the threads that are no topics but ways of writing in a chat: a business account's connection, which writes in the chat as
// the account, and the topic of one person in a chat of the direct messages of a channel
const (
	businessMark = "business-"
	directMark   = "dm-"
)

// A handle written after an at sign that the character before it does not make part of a word, an address or a path, and a handle of a
// bot, which ends in bot as Telegram has the handle of every bot end
var (
	atHandle = regexp.MustCompile("(?:^|[^A-Za-z0-9_`/])@([A-Za-z0-9_]{2,31})\\b")
	botLike  = regexp.MustCompile(`(?i)^[a-z0-9_]{2,29}bot$`)
)

// The connection of the business account a thread stands for, false for a thread that stands for none
func business(thread string) (string, bool) {
	connection, ok := strings.CutPrefix(thread, businessMark)
	return connection, ok && connection != ""
}

// The number of the topic of one person in a chat of the direct messages of a channel that a thread stands for, false for any other
func directTopic(thread string) (int64, bool) {
	number, ok := strings.CutPrefix(thread, directMark)
	if !ok {
		return 0, false
	}
	topic, err := strconv.ParseInt(number, 10, 64)
	return topic, err == nil && topic > 0
}

// Whether the thread is a way of writing in a chat rather than a topic of it
func marked(thread string) bool {
	_, account := business(thread)
	_, topic := directTopic(thread)
	return account || topic
}

// The word of a command a text starts with, in small letters and without the slash and the handle of a bot after it, and the rest of the
// text; empty for a text that is no command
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

// What a person is called: both names, else the handle
func (u *user) called() string {
	if u == nil {
		return ""
	}
	return strs.Filled(strings.TrimSpace(u.FirstName+" "+u.LastName), u.Username)
}

// The person as the host knows people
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

// Whether the message is of a chat of one person with the bot itself, rather than of a business account the bot answers for
func (m *message) private() bool {
	return m.Chat.Type == "private" && m.Business == ""
}

// Where a message was written: the chat by its number, and the forum topic or the topic of a direct chat it is in. A chat of a business
// account the bot answers for is apart from the bot's own chat with the same person, and each person who writes to a channel has a topic
// of their own in the chat of its direct messages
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
	// The first topic of a direct chat is the chat itself, as the first topic of a forum is
	case m.Thread > 1 && (m.Topic || m.Chat.Type == "private"):
		place.Thread = strconv.FormatInt(m.Thread, 10)
	}
	return place
}

// Whether the message is a photo, or a picture sent as a file, which more of them sent right after it join
func (m *message) pictured() bool {
	return m.Album == "" && (len(m.Photo) > 0 || m.Document != nil && m.Animation == nil && strings.HasPrefix(m.Document.MIME, "image/"))
}

// The text of an entity, which Telegram places in UTF-16 units
func (e entity) of(text []uint16) string {
	if e.Offset < 0 || e.Length < 0 || e.Offset+e.Length > len(text) {
		return ""
	}
	return string(utf16.Decode(text[e.Offset : e.Offset+e.Length]))
}

// What comes of one update: a pressed button goes on as a press, a message as the host knows messages, and what a business account's
// chats tell of as what happens there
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
		// What the person sent before they pressed goes on first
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
		// Telegram waits for the answer, which the messages after this one need not wait for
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
		// Drafts are of chats of one person, whose id on Telegram is the chat's
		stopped := &message{Chat: u.Stopped.Chat, Thread: u.Stopped.Thread}
		stopped.Chat.Type = "private"
		b.link.Receive(gateway.Message{Chat: stopped.place(), Stop: true, From: gateway.Person{ID: strconv.FormatInt(u.Stopped.Chat.ID, 10),
			Name: strings.TrimSpace(u.Stopped.Chat.FirstName + " " + u.Stopped.Chat.LastName)}})
	}
}

// The emoji of reactions, a custom one by its id, and none for a reaction that is no emoji, such as a paid one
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

// Keeps whether the bot may answer in the chats of a business account, as a connection to it says, and gives it back
func (b *bot) connected(c connection) bool {
	reply := c.Enabled && (c.Reply || c.Rights != nil && c.Rights.Reply)
	b.mu.Lock()
	b.answering[c.ID] = reply
	b.mu.Unlock()
	return reply
}

// Whether the bot may answer in the chats of the business account of the connection, asked of Telegram the first time a message of the
// account arrives. Where Telegram does not say, the bot answers, as the account's owner connected it for that
func (b *bot) answers(id string) bool {
	b.mu.Lock()
	reply, known := b.answering[id]
	b.mu.Unlock()
	if known {
		return reply
	}
	var found connection
	if err := b.call(b.link.Context(), "getBusinessConnection", map[string]any{"business_connection_id": id}, &found); err != nil {
		b.link.Log().Warn().Err(err).Msg("Telegram did not say what the bot may do for a business account")
		return true
	}
	return b.connected(found)
}

// Whether the message is none of the people the bot answers: one the owner of a business account wrote in a chat of the account, or the
// bot on their behalf, as the person there is the one whose number the chat has, and one the channel itself wrote in the chat of its
// direct messages. Nor is any message of an account whose owner lets the bot read and not answer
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
			Msg("A business account lets the bot read its chats and not answer, so a message there is left alone")
		return true
	}
	return false
}

// Key of what one person writes in one place of a chat
func writer(out gateway.Message) string {
	return out.Chat.ID + ":" + out.Chat.Thread + ":" + out.From.ID
}

// Hands the host a message its writer changed, as it stands now under the id it had, or under the id of the message it went on as part
// of. What of the writer's is held back goes on first. Telegram tells of a change for things the bot makes nothing of too, which the host
// takes as no change of what was read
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

// Hands a message to the host. The pictures of an album wait for the rest of the album, photos sent one after another for those that
// follow, and a long text for the rest of it, each going on as one. A text that is no command sent right after photos goes with them,
// and anything else the writer sends hands on what of theirs waits first, so their messages keep their order
func (b *bot) arrived(m *message) {
	// The notes Telegram writes into a chat are no messages to answer. Those about a topic say what the topic is called, a name a person
	// gave it being theirs to keep, and a topic a person just made in their direct chat takes what they send outside any topic right after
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
	// Nor is what the bot wrote itself, or what is no one's the bot answers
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
	// A command picked from the menu goes by the name the host knows it by, and a forum has the menu set for it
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
			// Inside a topic, /topic and a session takes that session up there, as /resume does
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

// Holds the message back for what may yet join it under the key, the wait starting again with each one that does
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

// Adds a message to one held back, called with the lock held: its files after those there, the files of a message both answer once, its
// text after the text there where it says something else, and whom it calls. The whole goes on under the id of the first, which stands
// for the message added from then on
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

// Whether a text the writer sent right after photos of theirs that wait joins them, which then go on with it at once. The photos go on
// in any case, before whatever else the writer sent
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

// Holds a long text a moment for the rest of it: Telegram's app cuts a text past the limit into messages of their own, so a text near the
// limit waits for the next one its writer sends in its chat, which joins it, and the whole goes on once no more came. False for a text
// that goes on at once, which hands on a long text of the writer's that waits first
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

// Hands on what of the writer's waits, photos and a long text, before something else of theirs goes on
func (b *bot) before(who string) {
	b.release("photos:" + who)
	b.release("text:" + who)
}

// Hands on what waits under the key now, nothing when nothing does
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

// Hands on what waited under the key, no more having joined it for a while: that alone, and not what waits there since it went on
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

// Hands on everything that waits, as the connection ends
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

// Notes that the message of the id went on as part of another, the oldest notes giving way; called with the lock held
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

// The id a message of the chat went on under: its own, or that of the message it went on as part of
func (b *bot) head(chat, id string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strs.Filled(b.joined[chat+"\x00"+id], id)
}

// A message of Telegram as the host knows messages
func (b *bot) convert(m *message) gateway.Message {
	out := gateway.Message{ID: strconv.FormatInt(m.ID, 10), Chat: m.place(), Time: time.Unix(m.Date, 0)}
	if out.Chat.Thread != "" && !marked(out.Chat.Thread) {
		// Every message of a topic answers the note that made the topic, which says what the topic was first called
		if m.Reply != nil && m.Reply.TopicCreated != nil {
			b.topics.first(out.Chat.ID, m.Thread, m.Reply.TopicCreated.Name)
		}
		out.Chat.Topic, _ = b.topics.of(out.Chat.ID, out.Chat.Thread)
	}
	switch {
	case m.From != nil && (m.SenderChat == nil || m.From.Username != "Channel_Bot" && m.From.Username != "GroupAnonymousBot"):
		out.From = m.From.person()
	case m.SenderChat != nil:
		// A post of a channel, or of a group's anonymous admin, is from the chat itself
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
	// A text Telegram marked nothing in, as another bot may send, names bots by the handles written in it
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
	// Telegram keeps the address a link hides apart from the words, so it is written after them for the agent to see
	text = linked(text, entities)
	// The bot's handle is no part of what the person asks, wherever it is written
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
		// Telegram tells nothing of what a rich message said, so the bot says what it wrote there itself
		if quote.Own && strings.TrimSpace(quote.Text) == "" {
			quote.Text = b.riches.of(out.Chat.ID, quote.ID)
		}
		out.Reply = quote
		out.Mentioned = out.Mentioned || quote.Own
	}
	out.Others = out.Others && !out.Mentioned
	out.Files = m.files()
	// The files of the message answered come with it, as what a person asks of a picture they answer is about that picture
	if reply := m.Reply; reply != nil && reply.TopicCreated == nil {
		out.Files = append(out.Files, reply.files()...)
	}
	if s := m.Sticker; s != nil {
		out.Text = strs.Filled(out.Text, s.sticker())
	}
	return out
}

// What a sticker says in words: its emoji and the set it is of, and that it moves where it does, as no picture of it is shown then
func (a *attachment) sticker() string {
	moving := a.Animated || a.Video
	said := "[The person sent a sticker"
	if moving {
		said = "[The person sent a moving sticker"
	}
	if a.Emoji != "" {
		said += " " + a.Emoji
	}
	if a.SetName != "" {
		said += " of the set " + a.SetName
	}
	if moving {
		said += ", which can't be shown"
	}
	return said + "]"
}

// The plain text of the blocks of a rich message, a list's items each after its mark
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

// The plain text of a piece of a block of a rich message: text itself, pieces one after another, or a piece whose text or children are
// the text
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

// The files a message carries, as the host knows files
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
		// The sizes of a picture come smallest first
		largest := m.Photo[len(m.Photo)-1]
		largest.MIME = "image/jpeg"
		add(gateway.Image, &largest, "photo.jpg")
	}
	add(gateway.Voice, m.Voice, "voice.ogg")
	add(gateway.Audio, m.Audio, "audio.mp3")
	add(gateway.Video, m.Video, "video.mp4")
	add(gateway.Video, m.VideoNote, "video.mp4")
	// An animation comes with a document that is the same file
	if m.Animation != nil {
		add(gateway.Animation, m.Animation, "animation.mp4")
	} else {
		add(gateway.Document, m.Document, "")
	}
	// A sticker that moves has no picture to show, so what it says in words alone stands for it
	if s := m.Sticker; s != nil && !s.Animated && !s.Video {
		still := *s
		still.MIME = "image/webp"
		add(gateway.Sticker, &still, "sticker.webp")
	}
	return out
}

// What a message shares that is no text and no file, as a line the agent reads: a place on the map, a contact card or a poll; empty for
// none
func (m *message) shared() string {
	switch {
	case m.Location != nil:
		at := fmt.Sprintf("%g, %g", m.Location.Latitude, m.Location.Longitude)
		place := "a place"
		if venue := m.Venue; venue != nil {
			place = strings.TrimSuffix(strings.Join([]string{venue.Title, venue.Address}, ", "), ", ")
		}
		return fmt.Sprintf("[The person shared %s at %s: https://maps.google.com/?q=%s]", place, at, url.QueryEscape(at))
	case m.Contact != nil:
		return fmt.Sprintf("[The person shared the contact %s, %s]", strs.Filled(strings.TrimSpace(m.Contact.First+" "+m.Contact.Last),
			"without a name"), m.Contact.Phone)
	case m.Poll != nil:
		choices := make([]string, 0, len(m.Poll.Options))
		for _, option := range m.Poll.Options {
			choices = append(choices, option.Text)
		}
		return fmt.Sprintf("[The person posted a poll asking %s, with the choices %s]", m.Poll.Question, strs.And(choices))
	}
	return ""
}

// The text with the address of every link written after the words that hide it. Telegram places links in UTF-16 units, so the last is
// written first and the places of those before it stay as Telegram gave them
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

// Reads the bytes of a file a person sent, which Telegram hands out by the id of the file. Telegram's own servers hand bots files of 20
// MB at most, a Bot API server of the person's own larger ones, and one running on this computer names the file it keeps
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
	if filepath.IsAbs(found.Path) {
		if kept, err := os.Open(found.Path); err == nil {
			return kept, nil
		}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, b.files+"/"+found.Path, nil)
	if err != nil {
		return nil, err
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

// Why a file people sent is too large to take, and what takes larger ones
func (b *bot) tooBig(file gateway.File, limit int64) error {
	said := fmt.Sprintf("%s is larger than the %s a bot may take from Telegram.", strs.Filled(file.Name, "The file"), strs.Size(float64(limit)))
	if !b.local {
		said += " A Bot API server of your own, set as Address in /settings telegram, takes files of up to 2 GB."
	}
	return gateway.Refuse(errors.New(said))
}

// What Telegram knows of a chat
func (b *bot) Describe(ctx context.Context, id string) (gateway.Chat, error) {
	var found chat
	if err := b.call(ctx, "getChat", map[string]any{"chat_id": b.target(id)}, &found); err != nil {
		return gateway.Chat{}, err
	}
	return (&message{Chat: found}).place(), nil
}
