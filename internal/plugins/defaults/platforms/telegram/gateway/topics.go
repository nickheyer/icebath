package gateway

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"html"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	telegramconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// topicName is Telegram's documented 128 character limit for a forum topic name. A name can't be split, so a longer one is cut at the
// limit with "...". setupWait is how long before a user is shown the BotFather settings picture again, and remindEvery is how long before
// a direct chat kept for commands is reminded of that again.
const (
	topicName   = 128
	setupWait   = 5 * time.Minute
	remindEvery = 30 * time.Second
)

// Most topics just made that are remembered, how long one is, and how many seconds after the last message it took in a message its
// maker sends outside any topic still goes into it
const (
	openedKept = 256
	openedFor  = 10 * time.Minute
	openedNear = 5
)

// Name of the topic the bot makes in a direct chat kept for commands, for the commands and what the bot tells of itself
const systemTopic = "System"

// Words after /topic that ask for its help or turn the keeping of the chat for commands off, which take up no session in a topic
var topicWords = map[string]bool{"help": true, "?": true, "-h": true, "--help": true, "off": true, "disable": true, "stop": true}

// Most of the user's earlier sessions /topic lists in the main chat
const restorableMost = 10

// What a direct chat kept for commands says
const (
	lobbyReminder = "This chat is kept for commands. To start a talk, write in All Messages at the top of the chat, and Telegram makes " +
		"a topic for it: each topic talks to its own session. /topic off makes the bot answer in this chat again."
	lobbyNew = "To start another talk, write in All Messages at the top of the chat, and Telegram makes a topic for it. /new inside a " +
		"topic starts that topic's session over."
	topicNew = "To work on something else beside this, write in All Messages at the top of the chat, and Telegram makes a new topic " +
		"for it: /new here starts this topic's session over."
	topicElsewhere = "/topic keeps your own chat with the bot for commands, and each talk runs in its own topic, so it works only " +
		"there."
	systemIntro = "This topic is for icebath's commands and its messages about itself."
	topicHelp   = "/topic keeps this chat for commands, and each talk runs in its own topic:\n\n" +
		"/topic turns that on, or shows the status: in this chat, your earlier sessions that a topic can resume, and inside a " +
		"topic, the session it talks to.\n/topic off makes the bot answer in this chat again.\n" +
		"/topic and the id or title of an earlier session, sent inside a topic, takes that session up there.\n/topic help shows this."
)

// What BotFather's settings of threads look like, shown to a person whose bot has no topics yet
//
//go:embed assets/botfather-threads.jpg
var setupPicture []byte

// A topic as Telegram describes one it made
type forumTopic struct {
	Thread int64  `json:"message_thread_id"`
	Name   string `json:"name"`
}

// Kind of the connection's records that keep what the bot knows of each topic
const topicRecords = "topics"

// What the bot knows of one topic, kept among the connection's records in the profile's session store
type topic struct {
	Chat   string `json:"chat"`
	Thread int64  `json:"thread"`
	Name   string `json:"name,omitempty"`
	// A user gave the topic its name, so the bot leaves the name as it is
	Named bool `json:"named,omitempty"`
	// The name the bot made the topic under, for the settings or as the System topic of a direct chat, which finds it again by that name
	Made string `json:"made,omitempty"`
}

// The topics of the bot's chats as far as the bot learned of them. What each is called and the topics the bot made are kept among the
// connection's records in the profile's session store, and the direct chats kept for commands with the session each of their topics is
// bound to are kept in the topic tables of that store, so a deleted session loses its topic with its row
type topics struct {
	link *gateway.Link
	mu   sync.Mutex
	// What the bot knows of each topic, by its chat and number
	known map[string]*topic
	// Whether each direct chat is kept for commands, as last read from or written to the session store
	lobbies map[string]bool
	// When each chat was last shown the picture of BotFather's settings
	shown map[string]time.Time
}

// A topic a person just made in their direct chat, the time in seconds since 1970 of the last message it took in, and when it was noted
type opening struct {
	thread int64
	sent   int64
	noted  time.Time
}

// topicKey is the key of a topic in the book and among the connection's records: its chat and its number
func topicKey(chat string, thread int64) string {
	return chat + ":" + strconv.FormatInt(thread, 10)
}

// Reads what the bot knows of its topics from the connection's records, nothing when it kept nothing yet or the records can't be read,
// in which case it learns the names again as messages arrive
func book(ctx context.Context, link *gateway.Link) *topics {
	t := &topics{link: link, known: map[string]*topic{}, lobbies: map[string]bool{}, shown: map[string]time.Time{}}
	kept, err := link.Records(ctx, topicRecords)
	if err != nil {
		link.Log().Warn().Err(err).Msg("What the bot knew of its topics could not be read, so it learns their names again")
	}
	for _, entry := range kept {
		var known topic
		if json.Unmarshal([]byte(entry), &known) == nil && known.Chat != "" && known.Thread > 0 {
			t.known[topicKey(known.Chat, known.Thread)] = &known
		}
	}
	return t
}

// Writes what the bot knows of the topic among the connection's records, called with the book held. One that could not be written is
// said in the log and written with the next change of the topic
func (t *topics) keep(known *topic) {
	data, err := json.Marshal(known)
	if err == nil {
		err = t.link.Record(t.link.Context(), topicRecords, topicKey(known.Chat, known.Thread), string(data))
	}
	if err != nil {
		t.link.Log().Warn().Str("chat", known.Chat).Int64("topic", known.Thread).Err(err).Msg("What the bot knows of a topic could not be kept")
	}
}

// Takes what a topic was first called, which says nothing of a topic the bot knows by a name already
func (t *topics) first(chat string, thread int64, name string) {
	if called, _ := t.of(chat, strconv.FormatInt(thread, 10)); called == "" {
		t.learn(chat, thread, name, false)
	}
}

// Takes what a topic is called now. A name a user gave is marked as theirs for good
func (t *topics) learn(chat string, thread int64, name string, person bool) {
	if thread <= 0 || strings.TrimSpace(name) == "" {
		return
	}
	key := topicKey(chat, thread)
	t.mu.Lock()
	defer t.mu.Unlock()
	known := t.known[key]
	if known != nil && known.Name == name && (known.Named || !person) {
		return
	}
	if known == nil {
		known = &topic{Chat: chat, Thread: thread}
		t.known[key] = known
	}
	known.Name, known.Named = name, known.Named || person
	t.keep(known)
}

// Notes that the bot made the topic under the name, for the settings or as the System topic, so the name finds it from then on
func (t *topics) made(chat string, thread int64, name string) {
	key := topicKey(chat, thread)
	t.mu.Lock()
	defer t.mu.Unlock()
	known := t.known[key]
	if known == nil {
		known = &topic{Chat: chat, Thread: thread, Name: name}
		t.known[key] = known
	}
	if known.Made == name {
		return
	}
	known.Made = name
	t.keep(known)
}

// The number of the topic the bot made in the chat under the name, zero for none
func (t *topics) madeAs(chat, name string) int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, known := range t.known {
		if known.Chat == chat && known.Made == name {
			return known.Thread
		}
	}
	return 0
}

// The number of a topic of the chat the bot heard called the name, in any case, zero for none
func (t *topics) called(chat, name string) int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	var found int64
	for _, known := range t.known {
		if known.Chat == chat && strings.EqualFold(known.Name, name) && (found == 0 || known.Thread < found) {
			found = known.Thread
		}
	}
	return found
}

// Notes that a user wrote in the topic of a direct chat kept for commands: the topic is bound to the session its chat talks to now, so the
// next message written outside any topic continues there. A binding that could not be written is said in the log and written with the
// next save of the chat
func (t *topics) open(chat, thread string) {
	if !t.lobby(chat) {
		return
	}
	if err := t.link.BindTopics(t.link.Context(), gateway.Chat{ID: chat, Kind: gateway.Direct, Thread: thread}); err != nil {
		t.link.Log().Debug().Str("chat", chat).Str("topic", thread).Err(err).Msg("A topic could not be bound to its session")
	}
}

// The topic of the direct chat its person was bound to a session in last and what it is called, empty when none is bound. In a direct
// chat the person's id is the chat's
func (t *topics) newest(chat string) (string, string) {
	tables, ok := t.link.Topics()
	if !ok {
		return "", ""
	}
	bindings, err := tables.ChatTopics(t.link.Context(), t.link.Profile(), chat)
	if err != nil {
		t.link.Log().Debug().Str("chat", chat).Err(err).Msg("The topics of a direct chat could not be read")
		return "", ""
	}
	for _, binding := range bindings {
		if binding.User == chat && binding.Thread != "" {
			called, _ := t.of(chat, binding.Thread)
			return binding.Thread, called
		}
	}
	return "", ""
}

// Whether the direct chat is kept for commands: its person turned topics on there and they are still on. In a direct chat the person's id
// is the chat's. What the session store answered is remembered until the bot turns topics on or off or lets a topic go
func (t *topics) lobby(chat string) bool {
	t.mu.Lock()
	on, read := t.lobbies[chat]
	t.mu.Unlock()
	if read {
		return on
	}
	tables, ok := t.link.Topics()
	if !ok {
		return false
	}
	on, err := tables.TopicsOn(t.link.Context(), t.link.Profile(), chat, chat)
	if err != nil {
		t.link.Log().Debug().Str("chat", chat).Err(err).Msg("Whether a direct chat is kept for commands could not be read")
		return false
	}
	t.mu.Lock()
	t.lobbies[chat] = on
	t.mu.Unlock()
	return on
}

// Keeps the direct chat for commands, turned on by the user with the capability flags Telegram gave, or no longer, which lets go of the
// bindings of its topics. It reports false when the chat stood so already, and nothing is kept where the session store keeps no topic
// tables. The topics of the chat that talk to sessions already are bound to them as topics are turned on
func (t *topics) keepFor(ctx context.Context, chat, user string, on bool, threads, creates *bool) (bool, error) {
	tables, ok := t.link.Topics()
	if !ok {
		return false, nil
	}
	was := t.lobby(chat)
	if !on && !was {
		return false, nil
	}
	var err error
	if on {
		err = tables.EnableTopics(ctx, t.link.Profile(), chat, user, threads, creates)
	} else {
		err = tables.DisableTopics(ctx, t.link.Profile(), chat, true)
	}
	t.mu.Lock()
	delete(t.lobbies, chat)
	if err == nil {
		t.lobbies[chat] = on
	}
	t.mu.Unlock()
	if err != nil {
		return false, err
	}
	if on {
		if err := t.link.BindTopics(ctx, gateway.Chat{ID: chat, Kind: gateway.Direct}); err != nil {
			t.link.Log().Warn().Str("chat", chat).Err(err).Msg("The topics of a direct chat could not be bound to their sessions")
		}
	}
	return was != on, nil
}

// Lets go of a topic that is gone, so a topic of its name is made again the next time one is asked for, and its binding to a session
// goes, which turns topics off for a chat whose last bound topic it was
func (t *topics) forget(chat, thread string) {
	number, err := strconv.ParseInt(thread, 10, 64)
	if err != nil {
		return
	}
	key := topicKey(chat, number)
	t.mu.Lock()
	_, known := t.known[key]
	delete(t.known, key)
	t.mu.Unlock()
	if known {
		if err := t.link.Record(t.link.Context(), topicRecords, key, ""); err != nil {
			t.link.Log().Warn().Str("chat", chat).Str("topic", thread).Err(err).Msg("A topic that is gone could not be let go of")
		}
	}
	tables, ok := t.link.Topics()
	if !ok {
		return
	}
	if _, err := tables.DeleteTopic(t.link.Context(), t.link.Profile(), chat, thread); err != nil {
		t.link.Log().Warn().Str("chat", chat).Str("topic", thread).Err(err).Msg("The binding of a topic that is gone could not be deleted")
	}
	// The chat is read again the next time it is asked about, as its last bound topic going turns topics off there
	t.mu.Lock()
	delete(t.lobbies, chat)
	t.mu.Unlock()
}

// What the topic is called and whether a user named it, as far as the bot knows
func (t *topics) of(chat, thread string) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if known := t.known[chat+":"+thread]; known != nil {
		return known.Name, known.Named
	}
	return "", false
}

// Notes that a person made a topic in their direct chat, as Telegram's app does with the first message of a talk they start: what they
// send outside any topic right after goes into it. The oldest notes give way
func (b *bot) made(chat string, person, thread, sent int64) {
	if thread <= 1 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for key, noted := range b.opened {
		if time.Since(noted.noted) > openedFor {
			delete(b.opened, key)
		}
	}
	for len(b.opened) >= openedKept {
		oldest := ""
		for key, noted := range b.opened {
			if oldest == "" || noted.noted.Before(b.opened[oldest].noted) {
				oldest = key
			}
		}
		delete(b.opened, oldest)
	}
	b.opened[chat+":"+strconv.FormatInt(person, 10)] = opening{thread: thread, sent: sent, noted: time.Now()}
}

// The topic a person just made that their message goes into, zero for none: the next message they send takes the note, and one sent
// outside any topic within a few seconds of the last that went into the topic goes there too
func (b *bot) adopted(chat string, person, sent int64, threaded bool) int64 {
	key := chat + ":" + strconv.FormatInt(person, 10)
	b.mu.Lock()
	defer b.mu.Unlock()
	made, ok := b.opened[key]
	if !ok || sent < made.sent {
		return 0
	}
	delete(b.opened, key)
	if threaded || sent-made.sent > openedNear {
		return 0
	}
	b.opened[key] = opening{thread: made.thread, sent: sent, noted: time.Now()}
	return made.thread
}

// lobbied reports whether a direct chat message continues to the host. When the chat is kept for commands, a non-command message outside
// any topic from an allowed user continues in the user's topic bound to a session last. Otherwise, the user is reminded where to write,
// and the message stops there. A reset word explains how to start another conversation. When the profile answers such messages in a new
// topic, the host creates that topic
func (b *bot) lobbied(out *gateway.Message) bool {
	if out.Chat.Thread != "" || !b.topics.lobby(out.Chat.ID) || strings.HasPrefix(strings.TrimSpace(out.Text), "/") ||
		b.ThreadsDirect(out.Chat) {
		return true
	}
	// Someone the profile does not let in is told nothing of how the chat is kept, the host answering them as it answers anyone
	if !b.link.Lets(out.Chat, out.From) {
		return true
	}
	if b.resets(out.Text) {
		b.say(out.Chat, lobbyNew)
		return false
	}
	if thread, name := b.topics.newest(out.Chat.ID); thread != "" {
		out.Chat.Thread, out.Chat.Topic = thread, name
		return true
	}
	b.mu.Lock()
	recent := time.Since(b.reminded[out.Chat.ID]) < remindEvery
	if !recent {
		b.reminded[out.Chat.ID] = time.Now()
	}
	b.mu.Unlock()
	if !recent {
		b.say(out.Chat, lobbyReminder)
	}
	return false
}

// Whether the text is one of the words that start a chat over in the profile, as the host takes them
func (b *bot) resets(text string) bool {
	said := strings.ToLower(strings.TrimSpace(text))
	word, rest := command(text)
	for _, entry := range b.link.Config.GetStringSlice(gatewayconfig.ResetWords) {
		if entry = strings.ToLower(strings.TrimSpace(entry)); entry != "" && (said == entry || word != "" && rest == "" && entry == "/"+word) {
			return true
		}
	}
	return false
}

// Posts a line of the bot's own in the chat, beside what the host posts there
func (b *bot) note(ctx context.Context, place gateway.Chat, text string) {
	if _, err := b.Send(ctx, place, gateway.Outgoing{Text: html.EscapeString(text)}); err != nil {
		b.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("A line of the bot's own could not be posted")
	}
}

// Posts a line of the bot's own without waiting for it, for what comes of a message while the bot takes in those after it
func (b *bot) say(place gateway.Chat, text string) {
	go b.note(b.link.Context(), place, text)
}

// A topic the settings have the bot keep
type keptTopic struct {
	name, chat, thread, icon string
	color                    int
}

// The topics the profile has the bot keep, those that name both a chat and what they are called
func (b *bot) kept() []keptTopic {
	listed, _ := b.link.Config.Get(telegramconfig.Topics).([]any)
	var out []keptTopic
	for _, item := range listed {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		field := func(key string) string { return strings.TrimSpace(cast.ToString(entry[key])) }
		kept := keptTopic{name: field(telegramconfig.TopicName), chat: field(telegramconfig.TopicChat), thread: field(telegramconfig.TopicThread),
			icon: field(telegramconfig.TopicIcon), color: telegramconfig.TopicColors[strings.ToLower(field(telegramconfig.TopicColor))]}
		if kept.name != "" && kept.chat != "" {
			out = append(out, kept)
		}
	}
	return out
}

// Why Telegram made no topic, in words that say what to do about it
func topicFailure(err error) error {
	refused, ok := errors.AsType[*failure](err)
	if !ok {
		return err
	}
	switch said := strings.ToLower(refused.Description); {
	case strings.Contains(said, "not a forum"), strings.Contains(said, "forums_disabled"), strings.Contains(said, "topics"):
		return gateway.Refuse(errors.New("Telegram has no topics in this chat. For a direct chat, open @BotFather, choose your bot, open Bot " +
			"Settings, then Threads Settings, and turn on Threaded Mode. For a group, turn on Topics in the group and let the bot manage them."))
	case strings.Contains(said, "not enough rights"), strings.Contains(said, "have no rights"):
		return gateway.Refuse(errors.New("The bot may not make topics in this group. Make it an admin that manages topics."))
	}
	return settled(err)
}

// topicNamed is the name on one line, cut at Telegram's topic name limit.
func topicNamed(name string) string {
	return strs.Fit(strs.Line(name), topicName, "...")
}

// Makes a topic in the chat and gives back its number
func (b *bot) make(ctx context.Context, chat, name string, color int, icon string) (int64, error) {
	params := map[string]any{"chat_id": b.target(chat), "name": topicNamed(name)}
	if color != 0 {
		params["icon_color"] = color
	}
	if icon != "" {
		params["icon_custom_emoji_id"] = icon
	}
	var made forumTopic
	if err := b.call(ctx, "createForumTopic", params, &made); err != nil {
		return 0, topicFailure(err)
	}
	if made.Thread == 0 {
		return 0, errors.New("Telegram made a topic and did not say which.")
	}
	b.topics.learn(chat, made.Thread, strs.Filled(made.Name, name), false)
	return made.Thread, nil
}

// Starts a topic for a talk, which Telegram has in groups with topics and in the direct chats of a bot in Threaded Mode. A topic stands
// by itself there, so the message the talk began with stays where it was written
func (b *bot) Thread(ctx context.Context, place gateway.Chat, _, name string) (gateway.Chat, error) {
	thread, err := b.make(ctx, place.ID, name, 0, "")
	if err != nil {
		return gateway.Chat{}, err
	}
	place.Thread, place.Topic = strconv.FormatInt(thread, 10), topicNamed(name)
	return place, nil
}

// Whether a talk that begins in a direct chat outside any topic is moved into a topic made for it: the profile asks for that, and
// BotFather gave the bot topics in its direct chats
func (b *bot) ThreadsDirect(gateway.Chat) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.threaded && b.link.Config.GetBool(telegramconfig.AutoTopic)
}

// Gives a topic another name, where the profile has topics named after their sessions. A topic a user named keeps its name, as does
// one the settings have the bot keep, whose name is how it is found
func (b *bot) Rename(ctx context.Context, place gateway.Chat, _, to string) error {
	thread, err := strconv.ParseInt(place.Thread, 10, 64)
	if err != nil || thread <= 1 || !b.link.Config.GetBool(telegramconfig.RenameTopics) {
		return nil
	}
	to = topicNamed(to)
	if known, named := b.topics.of(place.ID, place.Thread); named || known == to || to == "" {
		return nil
	}
	if b.keeps(place.ID, thread) {
		return nil
	}
	if err := b.call(ctx, "editForumTopic", map[string]any{"chat_id": b.target(place.ID), "message_thread_id": thread, "name": to}, nil); err != nil {
		if refused, ok := errors.AsType[*failure](err); ok && strings.Contains(strings.ToLower(refused.Description), "not_modified") {
			return nil
		}
		return settled(err)
	}
	b.topics.learn(place.ID, thread, to, false)
	return nil
}

// Whether the topic is one the settings have the bot keep, by the number they name or the one the bot made for them, or the System topic
// of a direct chat kept for commands
func (b *bot) keeps(chat string, thread int64) bool {
	number := strconv.FormatInt(thread, 10)
	if b.topics.madeAs(chat, systemTopic) == thread {
		return true
	}
	for _, kept := range b.kept() {
		if kept.chat == chat && (kept.thread == number || b.topics.madeAs(chat, kept.name) == thread) {
			return true
		}
	}
	return false
}

// The topic a name stands for in the chat, a number standing for itself: one the settings have the bot keep, one the bot heard named
// so, or else a topic made under that name. A thread that is a way of writing in the chat, such as that of a business account, is that
// thread
func (b *bot) Topic(ctx context.Context, place gateway.Chat, name string) (gateway.Chat, error) {
	name = strings.TrimSpace(name)
	if _, err := strconv.ParseInt(name, 10, 64); err == nil || name == "" || marked(name) {
		place.Thread = name
		if called, _ := b.topics.of(place.ID, name); called != "" {
			place.Topic = called
		}
		return place, nil
	}
	found := func(thread int64) (gateway.Chat, error) {
		place.Thread, place.Topic = strconv.FormatInt(thread, 10), name
		return place, nil
	}
	var wanted keptTopic
	for _, kept := range b.kept() {
		if kept.chat == place.ID && strings.EqualFold(kept.name, name) {
			wanted = kept
			if thread, err := strconv.ParseInt(kept.thread, 10, 64); err == nil && thread > 0 {
				return found(thread)
			}
			break
		}
	}
	called := strs.Filled(wanted.name, name)
	made := b.topics.madeAs(place.ID, called)
	if made == 0 {
		made = b.topics.called(place.ID, name)
	}
	if made != 0 {
		return found(made)
	}
	thread, err := b.make(ctx, place.ID, called, wanted.color, wanted.icon)
	if err != nil {
		return gateway.Chat{}, err
	}
	b.topics.made(place.ID, thread, called)
	return found(thread)
}

// Makes the topics the settings have the bot keep that their chats lack, each marked with a first message so it shows in the chat. One
// that can't be made is said in the log and tried again the next time the bot connects
func (b *bot) keepTopics(ctx context.Context) {
	for _, kept := range b.kept() {
		if thread, err := strconv.ParseInt(kept.thread, 10, 64); err == nil && thread > 0 {
			b.topics.learn(kept.chat, thread, kept.name, false)
			continue
		}
		if b.topics.madeAs(kept.chat, kept.name) != 0 {
			continue
		}
		thread, err := b.make(ctx, kept.chat, kept.name, kept.color, kept.icon)
		if err != nil {
			b.link.Log().Warn().Str("chat", kept.chat).Str("topic", kept.name).Err(err).Msg("A topic from the settings could not be created")
			continue
		}
		b.topics.made(kept.chat, thread, kept.name)
		b.call(ctx, "sendMessage", map[string]any{"chat_id": b.target(kept.chat), "message_thread_id": thread, "text": "📌 " + kept.name}, nil)
	}
}

// Answers /topic in a direct chat, and in a chat of several people that it works in a direct chat alone. A word that starts a chat over
// written in a direct chat kept for commands says how to start another talk there. Inside one of its topics the host starts the topic's
// session over, after the user is told how to start another talk beside it
func (b *bot) Command(ctx context.Context, message gateway.Message) (string, bool) {
	if marked(message.Chat.Thread) {
		return "", false
	}
	word, rest := command(message.Text)
	direct := message.Chat.Kind == gateway.Direct
	switch {
	case (word == "topic" || word == "topics") && !direct:
		return topicElsewhere, true
	case word == "topic" || word == "topics":
		return b.topic(ctx, message, rest), true
	case !direct || !b.topics.lobby(message.Chat.ID) || !b.resets(message.Text):
		return "", false
	case message.Chat.Thread == "":
		return lobbyNew, true
	}
	b.note(ctx, message.Chat, topicNew)
	return "", false
}

// topic runs /topic with its arguments. Without arguments it keeps the chat for commands, with each talk in its own topic, after
// saying what to turn on in BotFather when the bot has no topics, with a picture of the setting, and it shows the status. Off makes the
// bot answer in the chat again, and help explains all this.
func (b *bot) topic(ctx context.Context, message gateway.Message, rest string) string {
	place := message.Chat
	switch strings.ToLower(rest) {
	case "help", "?", "-h", "--help":
		return topicHelp
	case "off", "disable", "stop":
		changed, err := b.topics.keepFor(ctx, place.ID, message.From.ID, false, nil, nil)
		if err != nil {
			b.link.Log().Warn().Str("chat", place.ID).Err(err).Msg("Topics could not be turned off for a direct chat")
			return "Topics could not be turned off for this chat. Send /topic off again in a moment."
		}
		if !changed {
			return "This chat is not kept for commands, so a message written outside any topic is answered where it is written."
		}
		b.mu.Lock()
		delete(b.reminded, place.ID)
		b.mu.Unlock()
		b.topics.mu.Lock()
		delete(b.topics.shown, place.ID)
		b.topics.mu.Unlock()
		return "This chat is no longer kept for commands, and a message written outside any topic is answered there again. The topics " +
			"stay, each talking to its own session. Send /topic to keep this chat for commands again."
	case "":
	default:
		// Inside a topic the words name a session to take up there, which reach the agent as /resume does
		return "To resume a session in a topic, open the topic or write in All Messages to create a new topic, then send /topic and the " +
			"session inside it."
	}
	var me struct {
		Topics  bool `json:"has_topics_enabled"`
		Creates bool `json:"allows_users_to_create_topics"`
	}
	if err := b.call(ctx, "getMe", nil, &me); err != nil {
		return "Telegram did not tell whether this bot has topics. Send /topic again in a moment."
	}
	b.mu.Lock()
	b.threaded = me.Topics
	b.mu.Unlock()
	switch {
	case !me.Topics:
		b.picture(ctx, place)
		return "This bot has no topics in direct chats yet. To turn them on:\n\n1. Open @BotFather and tap Open.\n" +
			"2. Choose this bot, then Bot Settings, then Threads Settings.\n3. Turn on Threaded Mode.\n\nThen send /topic here again."
	case !me.Creates:
		b.picture(ctx, place)
		return "This bot has topics, and only the bot may make them. To start topics yourself, open @BotFather, choose this bot, then " +
			"Bot Settings, then Threads Settings, and turn off the switch that keeps people from making threads."
	}
	if _, err := b.topics.keepFor(ctx, place.ID, message.From.ID, true, &me.Topics, &me.Creates); err != nil {
		b.link.Log().Warn().Str("chat", place.ID).Err(err).Msg("Topics could not be turned on for a direct chat")
		return "Topics could not be turned on for this chat. Send /topic again in a moment."
	}
	if place.Thread != "" {
		listed, err := b.link.Resumable(ctx, place, message.From)
		if err != nil {
			b.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("The session a topic talks to could not be found")
		}
		return bound(listed)
	}
	listed, err := b.link.Unbound(ctx, message.From, restorableMost)
	if err != nil {
		b.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("The sessions a topic can take up could not be listed")
	}
	b.system(ctx, place)
	said := "Topics are on. Each topic in this chat has its own session, so several conversations can run side by side. Write in All " +
		"Messages to start a topic, and send /new inside a topic to restart it."
	if b.link.Config.GetBool(telegramconfig.AutoTopic) {
		said += " A message you write outside any topic is answered in a new topic."
	} else {
		said += " This chat itself is kept for commands: a message you write outside any topic continues in the topic you started or switched last. To " +
			"have it answered in a new topic instead, turn on New topics in /settings telegram. /topic off makes the bot answer in this " +
			"chat again."
	}
	if b.link.Config.GetBool(telegramconfig.RenameTopics) {
		said += " A topic takes its session's title, unless you give it a name yourself."
	}
	return said + "\n\n" + restorable(listed)
}

// bound gives what /topic says inside a topic: the topic's session by its title and id, or that the topic gets its own session once the
// user writes there, and how to start it over, start another talk beside it, or resume an earlier session there.
func bound(listed []gateway.Resumable) string {
	for _, each := range listed {
		if each.Current {
			return "Topics are on. This topic talks to " + each.Title + ", `" + each.ID + "`. /new here starts it over, and a message " +
				"written in All Messages starts another talk in a new topic. /topic and an earlier session's id or title resumes " +
				"that session here, and /resume lists the sessions this topic can resume."
		}
	}
	return "Topics are on. This topic talks to its own session once you write in it. /new here starts that session over, and a " +
		"message written in All Messages starts another talk in a new topic. /topic and an earlier session's id or title " +
		"resumes that session here, and /resume lists the sessions this topic can resume."
}

// restorable returns what /topic says in the main chat about the user's earlier sessions that a topic can resume, as Link.Unbound lists
// them, most recent first: up to ten, each with its title, its id and what the user first wrote there, and how to resume one. Resuming a
// session shows its last reply in full.
func restorable(listed []gateway.Resumable) string {
	var lines []string
	first := ""
	for _, each := range listed {
		line := "- " + each.Title + " — `" + each.ID + "`"
		if each.Preview != "" {
			line += " — " + each.Preview
		}
		first = strs.Filled(first, each.ID)
		if lines = append(lines, line); len(lines) == restorableMost {
			break
		}
	}
	if len(lines) == 0 {
		return "You have no earlier sessions to resume in a topic."
	}
	return "Your earlier sessions that a topic can resume:\n\n" + strings.Join(lines, "\n") + "\n\nTo resume a session, open a topic or " +
		"write in All Messages to create a new topic, then send /topic and the session id inside it, such as /topic " + first + "."
}

// Makes the System topic of a direct chat kept for commands the first time the chat is kept so, with a first message that says what it is
// for, pinned. A topic that can't be made is said in the log and made the next time /topic is sent
func (b *bot) system(ctx context.Context, place gateway.Chat) {
	if b.topics.madeAs(place.ID, systemTopic) != 0 {
		return
	}
	thread, err := b.make(ctx, place.ID, systemTopic, 0, "")
	if err != nil {
		b.link.Log().Warn().Str("chat", place.ID).Err(err).Msg("A direct chat's System topic could not be created")
		return
	}
	b.topics.made(place.ID, thread, systemTopic)
	place.Thread, place.Topic = strconv.FormatInt(thread, 10), systemTopic
	sent, err := b.Send(ctx, place, gateway.Outgoing{Text: html.EscapeString(systemIntro), Silent: true})
	if err != nil {
		b.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("The System topic's first message could not be posted")
		return
	}
	number, err := strconv.ParseInt(sent.ID(), 10, 64)
	if err != nil {
		return
	}
	params := map[string]any{"chat_id": b.target(place.ID), "message_id": number, "disable_notification": true}
	if err := b.call(ctx, "pinChatMessage", params, nil); err != nil {
		b.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("The System topic's first message could not be pinned")
	}
}

// Shows the user where BotFather keeps the settings of threads, at most once in a while for each chat
func (b *bot) picture(ctx context.Context, place gateway.Chat) {
	b.topics.mu.Lock()
	last := b.topics.shown[place.ID]
	recent := !last.IsZero() && time.Since(last) < setupWait
	if !recent {
		b.topics.shown[place.ID] = time.Now()
	}
	b.topics.mu.Unlock()
	if recent {
		return
	}
	path := filepath.Join(b.link.Folder(), "botfather-threads.jpg")
	if err := fsx.Write(path, setupPicture, 0o600); err != nil {
		return
	}
	if _, err := b.Send(ctx, place, gateway.Outgoing{Text: "Threads Settings in @BotFather", Files: []gateway.File{{Kind: gateway.Image,
		Path: path, Name: "botfather-threads.jpg", MIME: "image/jpeg"}}}); err != nil {
		b.link.Log().Debug().Err(err).Msg("The picture of BotFather's settings could not be sent")
	}
}
