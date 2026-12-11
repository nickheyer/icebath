package gateway

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"html"
	"path/filepath"
	"slices"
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

// topicName is Telegram's 128-character limit for forum topic names. setupWait and remindEvery throttle setup image and lobby reminder frequency.
const (
	topicName   = 128
	setupWait   = 5 * time.Minute
	remindEvery = 30 * time.Second
)

// Tracking limits for recently created direct-chat topics: max entries, TTL, and arrival window for follow-up messages outside a topic.
const (
	openedKept = 256
	openedFor  = 10 * time.Minute
	openedNear = 5
)

// systemTopic is the reserved direct-chat topic name for icebath commands and system notices.
const systemTopic = "System"

// topicWords lists /topic subcommands that show help or disable topic mode rather than resuming a session.
var topicWords = map[string]bool{"help": true, "?": true, "-h": true, "--help": true, "off": true, "disable": true, "stop": true}

// restorableMost caps the number of unbound historical sessions listed by /topic.
const restorableMost = 10

// User-facing messages for /topic mode.
const (
	lobbyReminder = "This chat is dedicated to commands. To start a conversation, write in All Messages at the top of the chat to create a " +
		"topic (each topic has its own session). Send /topic off to reply directly in this chat again."
	lobbyNew = "To start a new conversation, write in All Messages at the top of the chat to create a topic. Send /new inside a topic " +
		"to reset that topic's session."
	topicNew = "To start a separate conversation, write in All Messages at the top of the chat to create a new topic; /new resets this " +
		"topic's session."
	topicElsewhere = "/topic organizes your direct chat with the bot into per-session topics, so it only works in direct chats."
	systemIntro    = "This topic is for icebath commands and system notices."
	topicHelp      = "/topic keeps this chat for commands and runs each conversation in its own topic:\n\n" +
		"/topic enables topic mode or shows status (resumable sessions in the main chat, or the bound session inside a topic).\n" +
		"/topic off resumes replying directly in this chat.\n" +
		"/topic <id or title> inside a topic resumes an earlier session there.\n/topic help shows this help."
)

// setupPicture is the @BotFather Threads Settings screenshot shown when direct-chat topics are disabled.
//
//go:embed assets/botfather-threads.jpg
var setupPicture []byte

// forumTopic decodes the Telegram ForumTopic response.
type forumTopic struct {
	Thread int64  `json:"message_thread_id"`
	Name   string `json:"name"`
}

// topicRecords is the connection record namespace for known forum topics.
const topicRecords = "topics"

// topic stores cached metadata for a forum topic in the connection record store.
type topic struct {
	Chat   string `json:"chat"`
	Thread int64  `json:"thread"`
	Name   string `json:"name,omitempty"`
	// Named is true when a user explicitly renamed the topic, preventing automatic session-title renames.
	Named bool `json:"named,omitempty"`
	// Made stores the configured or system name used when creating this topic.
	Made string `json:"made,omitempty"`
}

// topics tracks forum topic metadata and direct-chat topic-mode state across the session store.
type topics struct {
	link  *gateway.Link
	mu    sync.Mutex
	known map[string]*topic
	// lobbies caches per-chat topic-mode state from the session store.
	lobbies map[string]bool
	// shown throttles how often setupPicture is sent per chat.
	shown map[string]time.Time
}

// opening tracks a recently created direct-chat topic so immediate unthreaded follow-ups route into it.
type opening struct {
	thread int64
	sent   int64
	noted  time.Time
}

// topicKey returns the record key for a chat and topic ID.
func topicKey(chat string, thread int64) string {
	return chat + ":" + strconv.FormatInt(thread, 10)
}

// book loads persisted topic metadata from link's record store.
func book(ctx context.Context, link *gateway.Link) *topics {
	t := &topics{link: link, known: map[string]*topic{}, lobbies: map[string]bool{}, shown: map[string]time.Time{}}
	kept, err := link.Records(ctx, topicRecords)
	if err != nil {
		link.Log().Warn().Err(err).Msg("Failed to load saved topic metadata, relearning from incoming messages")
	}
	for _, entry := range kept {
		var known topic
		if json.Unmarshal([]byte(entry), &known) == nil && known.Chat != "" && known.Thread > 0 {
			t.known[topicKey(known.Chat, known.Thread)] = &known
		}
	}
	return t
}

// keep persists known to the connection record store. Caller must hold t.mu.
func (t *topics) keep(known *topic) {
	data, err := json.Marshal(known)
	if err == nil {
		err = t.link.Record(t.link.Context(), topicRecords, topicKey(known.Chat, known.Thread), string(data))
	}
	if err != nil {
		t.link.Log().Warn().Str("chat", known.Chat).Int64("topic", known.Thread).Err(err).Msg("Failed to save topic metadata")
	}
}

// first records the initial topic name if not already known.
func (t *topics) first(chat string, thread int64, name string) {
	if called, _ := t.of(chat, strconv.FormatInt(thread, 10)); called == "" {
		t.learn(chat, thread, name, false)
	}
}

// learn updates the cached topic title, marking user-edited names as permanently user-owned.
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

// made stores the configured or reserved name used when creating this topic.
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

// madeAs returns the topic ID created by the bot under name in chat, or 0 if none.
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

// called returns the lowest topic ID in chat with a known name matching name case-insensitively, or 0 if none.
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

// open updates the active topic binding in the session store when direct-chat topic mode is enabled.
func (t *topics) open(chat, thread string) {
	if !t.lobby(chat) {
		return
	}
	if err := t.link.BindTopics(t.link.Context(), gateway.Chat{ID: chat, Kind: gateway.Direct, Thread: thread}); err != nil {
		t.link.Log().Debug().Str("chat", chat).Str("topic", thread).Err(err).Msg("Failed to bind topic to session")
	}
}

// newest returns the most recently bound topic ID and title for direct chat, or empty strings if none.
func (t *topics) newest(chat string) (string, string) {
	tables, ok := t.link.Topics()
	if !ok {
		return "", ""
	}
	bindings, err := tables.ChatTopics(t.link.Context(), t.link.Profile(), chat)
	if err != nil {
		t.link.Log().Debug().Str("chat", chat).Err(err).Msg("Failed to read direct-chat topic bindings")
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

// lobby reports whether direct-chat topic mode is enabled for chat, caching the session store lookup.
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
		t.link.Log().Debug().Str("chat", chat).Err(err).Msg("Failed to read direct-chat topic mode state")
		return false
	}
	t.mu.Lock()
	t.lobbies[chat] = on
	t.mu.Unlock()
	return on
}

// keepFor enables or disables direct-chat topic mode for chat and updates topic bindings accordingly.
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
			t.link.Log().Warn().Str("chat", chat).Err(err).Msg("Failed to bind direct-chat topics to sessions")
		}
	}
	return was != on, nil
}

// forget removes cached metadata and session bindings for a deleted topic.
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
			t.link.Log().Warn().Str("chat", chat).Str("topic", thread).Err(err).Msg("Failed to delete topic metadata record")
		}
	}
	tables, ok := t.link.Topics()
	if !ok {
		return
	}
	if _, err := tables.DeleteTopic(t.link.Context(), t.link.Profile(), chat, thread); err != nil {
		t.link.Log().Warn().Str("chat", chat).Str("topic", thread).Err(err).Msg("Failed to delete topic session binding")
	}
	// Invalidate lobby cache because deleting the last bound topic disables topic mode.
	t.mu.Lock()
	delete(t.lobbies, chat)
	t.mu.Unlock()
}

// of returns the known title for thread and whether a user explicitly named it.
func (t *topics) of(chat, thread string) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if known := t.known[chat+":"+thread]; known != nil {
		return known.Name, known.Named
	}
	return "", false
}

// madeName returns the name the bot created topic thread of chat under (a configured topic or one a delivery addressed by name), or
// empty when the bot did not create it by name.
func (t *topics) madeName(chat, thread string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if known := t.known[chat+":"+thread]; known != nil {
		return known.Made
	}
	return ""
}

// made records a user-created direct-chat topic so immediate unthreaded messages follow into it.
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

// adopted returns a recently created direct-chat topic ID if a message arrived outside any topic within openedNear seconds.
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

// lobbied routes or intercepts unthreaded direct messages when topic mode is enabled for the chat.
// Returns false if the message was handled with a lobby notice and should not be forwarded to the host.
func (b *bot) lobbied(out *gateway.Message) bool {
	if out.Chat.Thread != "" || !b.topics.lobby(out.Chat.ID) || strings.HasPrefix(strings.TrimSpace(out.Text), "/") ||
		b.ThreadsDirect(out.Chat) {
		return true
	}
	// Do not expose topic-mode notices to unauthorized users.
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

// resets reports whether text matches a configured session reset trigger.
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

// note posts a plain-text status notice from the bot into place.
func (b *bot) note(ctx context.Context, place gateway.Chat, text string) {
	if _, err := b.Send(ctx, place, gateway.Outgoing{Text: html.EscapeString(text)}); err != nil {
		b.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("Failed to post bot notice")
	}
}

// say posts a bot notice asynchronously.
func (b *bot) say(place gateway.Chat, text string) {
	go b.note(b.link.Context(), place, text)
}

// keptTopic represents a parsed entry from the Managed topics config setting.
type keptTopic struct {
	name, chat, thread, icon string
	color                    int
}

// kept returns all valid Managed topics entries from config.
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

// topicFailure translates Telegram forum topic errors into actionable user messages.
func topicFailure(err error) error {
	refused, ok := errors.AsType[*failure](err)
	if !ok {
		return err
	}
	switch said := strings.ToLower(refused.Description); {
	case strings.Contains(said, "not a forum"), strings.Contains(said, "forums_disabled"), strings.Contains(said, "topics"):
		return gateway.Refuse(errors.New("Topics are not enabled in this chat. For direct chats, open @BotFather, select your bot -> Bot " +
			"Settings -> Threads Settings, and enable Threaded Mode. For groups, enable Topics and grant the bot topic management permissions."))
	case strings.Contains(said, "not enough rights"), strings.Contains(said, "have no rights"):
		return gateway.Refuse(errors.New("The bot does not have permission to create topics in this group. Promote it to admin with topic management rights."))
	}
	return settled(err)
}

// topicNamed normalizes name to a single line truncated at Telegram's topic name limit.
func topicNamed(name string) string {
	return strs.Fit(strs.Line(name), topicName, "...")
}

// make creates a new forum topic in chat and returns its thread ID.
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
		return 0, errors.New("Telegram created a topic without returning a topic ID.")
	}
	b.topics.learn(chat, made.Thread, strs.Filled(made.Name, name), false)
	return made.Thread, nil
}

// Thread creates a new Telegram topic for a conversation in place.
func (b *bot) Thread(ctx context.Context, place gateway.Chat, _, name string) (gateway.Chat, error) {
	thread, err := b.make(ctx, place.ID, name, 0, "")
	if err != nil {
		return gateway.Chat{}, err
	}
	place.Thread, place.Topic = strconv.FormatInt(thread, 10), topicNamed(name)
	return place, nil
}

// ThreadsDirect reports whether unthreaded direct messages should automatically open a new topic.
func (b *bot) ThreadsDirect(gateway.Chat) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.threaded && b.link.Config.GetBool(telegramconfig.AutoTopic)
}

// Rename updates a topic title to match its session unless user-named or managed by settings.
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

// keeps reports whether thread is a managed topic or the reserved System topic.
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

// Topic resolves a topic name or ID within place, creating the topic if it does not yet exist.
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

// keepTopics creates any configured Managed topics that do not yet exist in their target chats.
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
			b.link.Log().Warn().Str("chat", kept.chat).Str("topic", kept.name).Err(err).Msg("Failed to create managed topic")
			continue
		}
		b.topics.made(kept.chat, thread, kept.name)
		b.call(ctx, "sendMessage", map[string]any{"chat_id": b.target(kept.chat), "message_thread_id": thread, "text": "📌 " + kept.name}, nil)
	}
}

// Command handles /topic and reset-word notices in direct chats with topic mode enabled.
func (b *bot) Command(ctx context.Context, message gateway.Message) (string, bool) {
	if marked(message.Chat.Thread) {
		return "", false
	}
	word, rest := command(message.Text)
	direct := message.Chat.Kind == gateway.Direct
	// A bare /model opens the inline picker in place of the command; a bare command with listed values gets a choice picker beside its
	// own answer.
	if rest == "" && word == "model" && b.hosts.Providers != nil {
		return b.openModels(ctx, message), true
	}
	if rest == "" && slices.Contains(choosing, word) {
		b.openChoices(ctx, message, word)
	}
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

// topic executes /topic [help|off] in a direct chat.
func (b *bot) topic(ctx context.Context, message gateway.Message, rest string) string {
	place := message.Chat
	switch strings.ToLower(rest) {
	case "help", "?", "-h", "--help":
		return topicHelp
	case "off", "disable", "stop":
		changed, err := b.topics.keepFor(ctx, place.ID, message.From.ID, false, nil, nil)
		if err != nil {
			b.link.Log().Warn().Str("chat", place.ID).Err(err).Msg("Failed to disable direct-chat topics")
			return "Failed to disable topics for this chat. Try /topic off again shortly."
		}
		if !changed {
			return "Topic mode is already off. Messages outside topics receive replies in place."
		}
		b.mu.Lock()
		delete(b.reminded, place.ID)
		b.mu.Unlock()
		b.topics.mu.Lock()
		delete(b.topics.shown, place.ID)
		b.topics.mu.Unlock()
		return "Topic mode is disabled. Messages outside topics now receive replies in place. Existing topics keep their bound sessions. " +
			"Send /topic to re-enable topic mode."
	case "":
	default:
		// Inside a topic, arguments map to /resume. Outside a topic, instruct the user to open a topic first.
		return "To resume a session in a topic, open a topic (or write in All Messages to create a topic), then send /topic <id or title> inside it."
	}
	var me struct {
		Topics  bool `json:"has_topics_enabled"`
		Creates bool `json:"allows_users_to_create_topics"`
	}
	if err := b.call(ctx, "getMe", nil, &me); err != nil {
		return "Failed to check bot topic settings with Telegram. Try /topic again shortly."
	}
	b.mu.Lock()
	b.threaded = me.Topics
	b.mu.Unlock()
	switch {
	case !me.Topics:
		b.picture(ctx, place)
		return "Direct-chat topics are not enabled for this bot yet. To enable them:\n\n1. Open @BotFather and tap Open.\n" +
			"2. Select this bot, then Bot Settings -> Threads Settings.\n3. Turn on Threaded Mode.\n\nThen send /topic here again."
	case !me.Creates:
		b.picture(ctx, place)
		return "Topics are enabled, but only the bot can create them. To create topics yourself, open @BotFather, select this bot -> " +
			"Bot Settings -> Threads Settings, and allow users to create threads."
	}
	if _, err := b.topics.keepFor(ctx, place.ID, message.From.ID, true, &me.Topics, &me.Creates); err != nil {
		b.link.Log().Warn().Str("chat", place.ID).Err(err).Msg("Failed to enable direct-chat topics")
		return "Failed to enable topics for this chat. Try /topic again shortly."
	}
	if place.Thread != "" {
		listed, err := b.link.Resumable(ctx, place, message.From)
		if err != nil {
			b.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("Failed to query topic bound session")
		}
		return bound(listed)
	}
	listed, err := b.link.Unbound(ctx, message.From, restorableMost)
	if err != nil {
		b.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("Failed to list resumable sessions")
	}
	b.system(ctx, place)
	said := "Topics are on. Each topic has its own session so multiple conversations can run in parallel. Write in All Messages to " +
		"start a topic, and send /new inside a topic to reset it."
	if b.link.Config.GetBool(telegramconfig.AutoTopic) {
		said += " Messages written outside a topic receive replies in a new topic."
	} else {
		said += " This chat stays reserved for commands: messages outside a topic continue in your most recent topic. To create a new " +
			"topic automatically instead, turn on New topics in /settings telegram. Send /topic off to reply directly here again."
	}
	if b.link.Config.GetBool(telegramconfig.RenameTopics) {
		said += " Topics adopt their session titles unless renamed manually."
	}
	return said + "\n\n" + restorable(listed)
}

// bound formats the /topic status response when invoked inside a topic.
func bound(listed []gateway.Resumable) string {
	for _, each := range listed {
		if each.Current {
			return "Topics are on. This topic is bound to " + each.Title + " (`" + each.ID + "`). Send /new to reset it, or write in All " +
				"Messages to start a new topic. Send /topic <id or title> to resume another session here, or /resume to list sessions."
		}
	}
	return "Topics are on. This topic will bind to a new session on your next message. Send /new to reset it, or write in All " +
		"Messages to start a new topic. Send /topic <id or title> to resume an earlier session here, or /resume to list sessions."
}

// restorable formats up to restorableMost unbound sessions that can be resumed in a topic.
func restorable(listed []gateway.Resumable) string {
	var lines []string
	first := ""
	for _, each := range listed {
		line := "- " + each.Title + " - `" + each.ID + "`"
		if each.Preview != "" {
			line += " - " + each.Preview
		}
		first = strs.Filled(first, each.ID)
		if lines = append(lines, line); len(lines) == restorableMost {
			break
		}
	}
	if len(lines) == 0 {
		return "No earlier sessions are available to resume in a topic."
	}
	return "Earlier sessions you can resume in a topic:\n\n" + strings.Join(lines, "\n") + "\n\nOpen a topic (or write in All Messages " +
		"to create a topic), then send /topic <id>, such as /topic " + first + "."
}

// system creates and pins the reserved System topic in a direct chat on first activation.
func (b *bot) system(ctx context.Context, place gateway.Chat) {
	if b.topics.madeAs(place.ID, systemTopic) != 0 {
		return
	}
	thread, err := b.make(ctx, place.ID, systemTopic, 0, "")
	if err != nil {
		b.link.Log().Warn().Str("chat", place.ID).Err(err).Msg("Failed to create direct-chat System topic")
		return
	}
	b.topics.made(place.ID, thread, systemTopic)
	place.Thread, place.Topic = strconv.FormatInt(thread, 10), systemTopic
	sent, err := b.Send(ctx, place, gateway.Outgoing{Text: html.EscapeString(systemIntro), Silent: true})
	if err != nil {
		b.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("Failed to post System topic intro message")
		return
	}
	number, err := strconv.ParseInt(sent.ID(), 10, 64)
	if err != nil {
		return
	}
	params := map[string]any{"chat_id": b.target(place.ID), "message_id": number, "disable_notification": true}
	if err := b.call(ctx, "pinChatMessage", params, nil); err != nil {
		b.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("Failed to pin System topic intro message")
	}
}

// picture sends the @BotFather Threads Settings guide image, throttled per chat by setupWait.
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
		b.link.Log().Debug().Err(err).Msg("Failed to send @BotFather Threads Settings image")
	}
}
