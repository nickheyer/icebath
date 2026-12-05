package gateway

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"
	"github.com/gorilla/websocket"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	discordconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/discord/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/discord/voice"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Discord's documented limits: 2,000 characters in a message, 100 in a thread name, 80 in a button label and 100 in a select menu option
// label, 5 action rows of 5 buttons under a message, 25 options in a select menu, and 10 files in a message. The host splits a longer reply
// into several messages. A thread name or a label can't be split, so a longer one is cut at its limit with "...".
const (
	messageLimit = 2000
	threadName   = 100
	labelLimit   = 80
	optionLimit  = 100
	mostRows     = 5
	rowButtons   = 5
	menuChoices  = 25
	mostFiles    = 10
)

// Most bytes a button carries back when pressed, and how many of the longer things buttons stand for are kept
const (
	carryLimit = 100
	carriedMax = 1024
)

// How long after another bot called this one its next message in the channel still does, as the part of a long message that follows,
// and how many such moments are kept before those long over are let go
const (
	tagWindow  = 2 * time.Second
	taggedKept = 256
)

// A link Discord gives to a channel or to a message of it: the server, @me for a direct chat, and the channel
var channelLink = regexp.MustCompile(`^https?://(?:(?:ptb|canary)\.)?discord(?:app)?\.com/channels/(@me|\d+)/(\d+)(?:/\d+)?/?$`)

// Largest file Discord takes from a bot in a server of each level of boosts, and in a direct chat
var uploadLimits = map[discordgo.PremiumTier]int64{discordgo.PremiumTierNone: 10 << 20, discordgo.PremiumTier1: 10 << 20,
	discordgo.PremiumTier2: 50 << 20, discordgo.PremiumTier3: 100 << 20}

// How long the roles a user holds in the server that lets people write directly are remembered, and how many messages the bot posted
// are known as its own
const (
	rolesKept  = 5 * time.Minute
	postedKept = 2048
)

// How long Discord waits for the first answer to a pressed button, how long a call of Discord's API may take, an upload among them, and
// how long a thread Discord would not start waits to be started again
const (
	pressWait   = 3 * time.Second
	callLimit   = 2 * time.Minute
	threadAgain = 750 * time.Millisecond
)

// final lists Discord refusal codes that a retry never fixes: the channel, server, message or user is missing, the bot is not allowed
// to read or write there, the user does not accept direct messages from the bot, the channel does not accept text, or Discord rejects
// the sent content in any form
var final = map[int]bool{10003: true, 10004: true, 10008: true, 10013: true, 40005: true, 50001: true, 50006: true, 50007: true,
	50008: true, 50013: true, 50024: true, 50035: true, 50083: true, 160005: true}

const hint = "You are on Discord. Markdown renders: bold, italic, struck text, headings, lists, quotes, code and blocks of code with a " +
	"language for highlighting. Tables do not render, so they are shown as a block of plain text. Prefer lists. A message has a 2000 " +
	"character limit, and a longer reply is split. Wrap a link in angle brackets to post it without a preview. To send a file, put " +
	"MEDIA:/absolute/path on its own line, and it is attached to the reply."

// Registers Discord with the chat apps. The speech of the computer, when there is any, is what the bot plays files and says short
// words with in voice channels, and what fetches the library Discord encrypts calls with
func Register(registry *gateway.Registry, sounds *speech.Speech) {
	registry.Register(gateway.Platform{
		Name:         discordconfig.Name,
		Title:        "Discord",
		About:        "Your Discord bot",
		VoiceFormat:  "ogg",
		Limit:        messageLimit,
		Render:       func(markdown string) string { return markup.Render(markdown, markup.Discord) },
		Buttons:      true,
		MostButtons:  mostRows * rowButtons,
		LongestLabel: labelLimit,
		Lists:        true,
		MostFiles:    mostFiles,
		Hint:         hint,
		// A link to a channel or to a message of it names that channel. Any other address is the chat, then the thread after a colon
		Address: func(address string) gateway.Chat {
			address = strings.TrimSpace(address)
			if found := channelLink.FindStringSubmatch(address); found != nil {
				return gateway.Chat{ID: found[2], Scope: strings.TrimPrefix(found[1], "@me")}
			}
			id, thread, _ := strings.Cut(address, ":")
			return gateway.Chat{ID: strings.TrimSpace(id), Thread: strings.TrimSpace(thread)}
		},
		Access: discordconfig.Shape,
		Ready:  func(cfg *config.Config) bool { return strings.TrimSpace(cfg.GetString(discordconfig.Token)) != "" },
		Connect: func(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
			return connect(ctx, link, sounds)
		},
	})
}

// A profile's bot on Discord
type bot struct {
	link    *gateway.Link
	session *discordgo.Session
	// The connection closed, after which the gateway is opened no more, and what wakes keep() when the gateway fell
	closed atomic.Bool
	wake   chan struct{}
	// When Discord last sent anything on the gateway, in nanoseconds of the clock, and whether a catch up on missed messages runs
	heard    atomic.Int64
	catching atomic.Bool

	mu sync.Mutex
	// Roles people hold in the server that lets people write directly, each with when it was read
	roles map[string]held
	// Presses waiting for their answer, by the token the host answers them with
	presses map[string]*discordgo.Interaction
	// Slash commands people ran, by the id the host knows each by, and the answers that went only to the one who ran one, by message,
	// each with the command it answers, while Discord takes answers to it (commands.go)
	commands map[string]*discordgo.Interaction
	privates map[string]*discordgo.Interaction
	// Messages the bot posted, as a set and oldest first, so their going is not told as a user's doing
	posted   map[string]bool
	postings []string
	// Threads Discord lets the bot rename again only after a while, with when
	renamed map[string]time.Time
	// What buttons carry that is longer than Discord lets a button carry, by the short word the button carries in its place, and those
	// words, the oldest first
	words    map[string]string
	wordings []string
	// Until when the messages of another bot in a channel call this one, as that bot called it a moment before, by channel and bot
	tagged map[string]time.Time
	// Servers Discord has yet to tell of since it said the bot is ready, which a catch up waits for, and what the catch up keeps of the
	// messages of the channels it reads, with whether that changed since it was last written (missed.go)
	pending map[string]bool
	book    *ledger
	changed bool
	// booked wakes the ledger writer as the ledger changes.
	booked chan struct{}
	// Messages that grow until they take their last form, by id (missed.go)
	growing map[string]growth
	// What lets one write of what the catch up keeps run at a time
	writing sync.Mutex
	// The speech of the computer, nil when it has none
	speech *speech.Speech
	// Voice channels the bot is in, by server, and what lets one join or leave of a server run at a time (voice.go)
	rooms map[string]*room
	gates map[string]*sync.Mutex
	// The short words the bot says while it works as sound, by the voice that said each and the words
	acks map[string][]byte
	// What tells Discord which voice channel the bot is in and what turns sound into Opus, the bot's own gateway and libopus when nil
	main  voice.Main
	codec *voice.Codec
}

type held struct {
	roles []string
	at    time.Time
}

// Signs the bot in and opens its gateway, which Discord's library keeps open and opens again when it falls
func connect(ctx context.Context, link *gateway.Link, sounds *speech.Speech) (gateway.Connection, error) {
	session, err := discordgo.New("Bot " + strings.TrimSpace(link.Config.GetString(discordconfig.Token)))
	if err != nil {
		return nil, err
	}
	env := link.Env()
	session.Client = link.Client(callLimit)
	session.Dialer = &websocket.Dialer{Proxy: httpx.Proxy(env), HandshakeTimeout: 30 * time.Second, NetDialContext: httpx.Dial,
		TLSClientConfig: &tls.Config{RootCAs: httpx.Pool(env), MinVersion: tls.VersionTLS12}}
	session.Identify.Intents = discordgo.IntentsGuilds | discordgo.IntentsGuildMessages | discordgo.IntentsDirectMessages |
		discordgo.IntentsMessageContent | discordgo.IntentsGuildMessageReactions | discordgo.IntentsDirectMessageReactions |
		discordgo.IntentsGuildVoiceStates
	// The gateway is opened again by keep() rather than by Discord's library, which would go on opening it after the connection closed
	// and never tells of a refusal for good. Its warnings reach the log. What it says below them holds the token
	session.ShouldReconnectOnError, session.ShouldRetryOnRateLimit = false, true
	session.LogLevel = discordgo.LogWarning
	b := &bot{link: link, session: session, roles: map[string]held{}, presses: map[string]*discordgo.Interaction{}, speech: sounds,
		wake: make(chan struct{}, 1), booked: make(chan struct{}, 1)}
	session.AddHandler(func(_ *discordgo.Session, _ *discordgo.Disconnect) {
		select {
		case b.wake <- struct{}{}:
		default:
		}
	})
	// Whatever Discord sends says the gateway is alive, which the checks of the connection look at
	session.AddHandler(func(_ *discordgo.Session, _ *discordgo.Event) { b.heard.Store(time.Now().UnixNano()) })
	// Discord says the bot is ready each time a gateway opens again rather than taking up the session it had, which leaves out what was
	// sent meanwhile: that is caught up on once the servers it then tells of came
	session.AddHandler(func(_ *discordgo.Session, r *discordgo.Ready) { b.ready(r) })
	session.AddHandler(func(_ *discordgo.Session, g *discordgo.GuildCreate) {
		if g.Guild != nil {
			b.told(g.ID)
		}
	})
	session.AddHandler(func(_ *discordgo.Session, m *discordgo.MessageCreate) {
		if m.Message != nil {
			b.saw(m.ChannelID, m.GuildID, m.ID)
		}
		b.arrived(m.Message, false)
	})
	// A message its writer changed is read where no session read it yet, and one taken back goes from what was kept of it. Discord
	// tells of a change for other things too, such as the preview of a link, which carry no time of a change
	session.AddHandler(func(_ *discordgo.Session, m *discordgo.MessageUpdate) {
		if m.Message != nil && m.EditedTimestamp != nil {
			b.arrived(m.Message, true)
		}
	})
	session.AddHandler(func(_ *discordgo.Session, m *discordgo.MessageDelete) {
		if m.Message != nil {
			b.deleted(m.ChannelID, m.GuildID, m.ID)
		}
	})
	session.AddHandler(func(_ *discordgo.Session, m *discordgo.MessageDeleteBulk) {
		for _, id := range m.Messages {
			b.deleted(m.ChannelID, m.GuildID, id)
		}
	})
	session.AddHandler(func(_ *discordgo.Session, i *discordgo.InteractionCreate) {
		b.pressed(i.Interaction)
		b.commanded(i.Interaction)
	})
	// An emoji a user sets on a message or takes off it is the host's to weigh, such as an answer to a prompt
	session.AddHandler(func(_ *discordgo.Session, r *discordgo.MessageReactionAdd) {
		if r.MessageReaction != nil {
			b.reacted(r.MessageReaction, r.Member, false)
		}
	})
	session.AddHandler(func(_ *discordgo.Session, r *discordgo.MessageReactionRemove) {
		if r.MessageReaction != nil {
			b.reacted(r.MessageReaction, nil, true)
		}
	})
	session.AddHandler(func(_ *discordgo.Session, v *discordgo.VoiceStateUpdate) { b.voiceState(v) })
	session.AddHandler(func(_ *discordgo.Session, v *discordgo.VoiceServerUpdate) { b.voiceServer(v) })
	opened := make(chan error, 1)
	go func() { opened <- session.Open() }()
	select {
	case err = <-opened:
	case <-ctx.Done():
		go func() {
			if <-opened == nil {
				session.Close()
			}
		}()
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, explained(err)
	}
	go b.keep(link.Context())
	go b.watch(link.Context())
	go b.keepBook(link.Context())
	if guilds := len(session.State.Guilds); guilds == 0 && session.State.User != nil {
		link.Tell("The Discord bot is in no server yet. Invite it with " + invite(session.State.User.ID) + " and pick a server.")
	}
	return b, nil
}

// Address that invites the bot into a server with what it needs there: to read and write messages and their history, threads, files,
// links, reactions and voice, and its commands
func invite(id string) string {
	var need int64 = discordgo.PermissionViewChannel | discordgo.PermissionSendMessages | discordgo.PermissionSendMessagesInThreads |
		discordgo.PermissionReadMessageHistory | discordgo.PermissionCreatePublicThreads | discordgo.PermissionAttachFiles |
		discordgo.PermissionEmbedLinks | discordgo.PermissionAddReactions | discordgo.PermissionVoiceConnect |
		discordgo.PermissionVoiceSpeak
	return "https://discord.com/oauth2/authorize?client_id=" + id + "&scope=bot%20applications.commands&permissions=" +
		strconv.FormatInt(need, 10)
}

// Opens the gateway again each time it fell, sooner after a fall of the moment and later each time it fails, until the connection
// closes or Discord refuses the bot for good, which ends the connection with what to do about it
func (b *bot) keep(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-b.wake:
		}
		for failed := 0; !b.closed.Load(); failed++ {
			if failed > 0 && !wire.Sleep(ctx, wire.Backoff(failed, 10*time.Minute)) {
				return
			}
			if b.closed.Load() {
				return
			}
			err := b.session.Open()
			if err == nil || errors.Is(err, discordgo.ErrWSAlreadyOpen) {
				break
			}
			if refused(err) {
				b.link.Lost(explained(err))
				return
			}
			b.link.Log().Warn().Err(err).Msg("The Discord gateway could not be reopened")
		}
		// A close that came while the gateway opened again leaves no session behind
		if b.closed.Load() {
			b.session.Close()
			return
		}
	}
}

// Checks the gateway as often as the profile has it, on top of the heartbeats Discord's library keeps: Discord leaving a heartbeat
// unanswered for long, taking long to answer one, or sending nothing for long fails a check. Once as many checks in a row failed as the
// profile allows, the gateway is closed for keep() to open it again, which takes up the session it had with what was sent meanwhile
func (b *bot) watch(ctx context.Context) {
	cfg := b.link.Config
	every := cfg.GetDuration(discordconfig.CheckEvery)
	if every <= 0 {
		return
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	failed := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		why := b.unwell()
		if why == "" {
			if failed > 0 {
				b.link.Log().Info().Int("failed", failed).Msg("The Discord gateway recovered")
			}
			failed = 0
			continue
		}
		failed++
		b.link.Log().Warn().Str("why", why).Int("failed", failed).Msg("A Discord gateway check failed")
		if failed < cfg.GetInt(discordconfig.CheckFailures) || b.closed.Load() {
			continue
		}
		failed = 0
		b.link.Log().Warn().Str("why", why).Msg("The Discord gateway is reopened because it failed its checks")
		// A close of another kind than a plain one leaves the session to be taken up again
		if err := b.session.CloseWithCode(websocket.CloseServiceRestart); err != nil {
			b.link.Log().Debug().Err(err).Msg("The Discord gateway did not close cleanly")
		}
	}
}

// Why the gateway looks unwell, empty while it looks well or while it is not open, which keep() sees to
func (b *bot) unwell() string {
	cfg := b.link.Config
	b.session.RLock()
	open, acked, sent := b.session.DataReady, b.session.LastHeartbeatAck, b.session.LastHeartbeatSent
	b.session.RUnlock()
	if !open {
		return ""
	}
	if limit, waited := cfg.GetDuration(discordconfig.CheckAck), time.Since(acked); limit > 0 && waited > limit {
		return "Discord did not answer a heartbeat for " + strs.Span(waited)
	}
	if limit, took := cfg.GetDuration(discordconfig.CheckLatency), acked.Sub(sent); limit > 0 && took > limit {
		return "Discord took " + strs.Span(took) + " to answer a heartbeat"
	}
	if last := b.heard.Load(); last != 0 {
		if limit, quiet := cfg.GetDuration(discordconfig.CheckSilence), time.Since(time.Unix(0, last)); limit > 0 && quiet > limit {
			return "Discord sent nothing for " + strs.Span(quiet)
		}
	}
	return ""
}

// The code Discord closed its gateway with, zero when it did not close it
func closeCode(err error) int {
	if closed, ok := errors.AsType[*websocket.CloseError](err); ok {
		return closed.Code
	}
	return 0
}

// Whether Discord refused the bot for good, as for a token or events it does not take, so opening the gateway again changes nothing
func refused(err error) bool {
	code := closeCode(err)
	return code == 4004 || code >= 4010 && code <= 4014
}

// Why Discord would not let the bot in, in words that say what to do
func explained(err error) error {
	said, code := err.Error(), closeCode(err)
	switch {
	case code == 4004 || code == 0 && strings.Contains(said, "4004"):
		return errors.New("Discord does not know the bot's token. Copy it again from your application's Bot page into Token in " +
			"/settings discord.")
	case code == 4014 || code == 0 && strings.Contains(said, "4014"):
		return errors.New("Discord refuses the bot's requested intents. Turn on Message Content Intent on your application's Bot page " +
			"at discord.com/developers.")
	case code == 4010 || code == 4011:
		return errors.New("Discord says the bot is in too many servers for one connection. Create a separate bot for this profile.")
	case code == 4012:
		return errors.New("Discord no longer takes the version of its gateway this icebath speaks. Update icebath.")
	case code == 4013:
		return errors.New("Discord refuses the events the bot asks for. Update icebath.")
	}
	return fmt.Errorf("Discord could not be reached: %w", err)
}

// Discord's library says what it does through the log of icebath, its warnings and errors kept and the rest left for debugging
func init() {
	discordgo.Logger = func(level, _ int, format string, a ...any) {
		line := fmt.Sprintf(format, a...)
		switch level {
		case discordgo.LogError:
			log.Warn().Msg("discord: " + line)
		case discordgo.LogWarning:
			log.Info().Msg("discord: " + line)
		default:
			log.Debug().Msg("discord: " + line)
		}
	}
}

// Who the bot is on Discord
func (b *bot) Identity() gateway.Person {
	self := b.session.State.User
	if self == nil {
		return gateway.Person{Bot: true}
	}
	return gateway.Person{ID: self.ID, Name: self.DisplayName(), Aliases: []string{self.Username}, Bot: true}
}

func (b *bot) self() string {
	if self := b.session.State.User; self != nil {
		return self.ID
	}
	return ""
}

func (b *bot) Close() error {
	b.closed.Store(true)
	b.hangUp()
	err := b.session.Close()
	b.write()
	return err
}

// The channel of the id, from what the gateway told so far, otherwise asked of Discord
func (b *bot) channel(id string) (*discordgo.Channel, error) {
	if channel, err := b.session.State.Channel(id); err == nil {
		return channel, nil
	}
	channel, err := b.session.Channel(id)
	if err != nil {
		return nil, err
	}
	b.session.State.ChannelAdd(channel)
	return channel, nil
}

// Where a message of the channel is written as the host knows chats: a direct chat by its channel, a channel of a server by its id with
// the server as its scope, and a thread as the thread of the channel it was started in
func (b *bot) place(channelID, guildID string) gateway.Chat {
	place := gateway.Chat{ID: channelID, Kind: gateway.Direct, Scope: guildID}
	channel, err := b.channel(channelID)
	if err != nil {
		if guildID != "" {
			place.Kind = gateway.Channel
		}
		return place
	}
	switch {
	case channel.Type == discordgo.ChannelTypeDM:
		return place
	case channel.Type == discordgo.ChannelTypeGroupDM:
		place.Kind, place.Title = gateway.Group, channel.Name
		return place
	case channel.IsThread():
		place.ID, place.Thread, place.Kind, place.Topic = channel.ParentID, channel.ID, gateway.Channel, channel.Name
		if parent, err := b.channel(channel.ParentID); err == nil {
			place.Title = "#" + parent.Name
		}
		return place
	}
	place.Kind, place.Title = gateway.Channel, "#"+channel.Name
	return place
}

// Channel a post in the chat goes to: its thread, which is a channel of its own, otherwise the chat
func target(place gateway.Chat) string {
	return strs.Filled(place.Thread, place.ID)
}

// The user as the host knows people, with the roles held in the server the message came from, or for a direct chat in the server the
// profile names for that
func (b *bot) person(user *discordgo.User, member *discordgo.Member, direct bool) gateway.Person {
	if user == nil {
		return gateway.Person{}
	}
	person := gateway.Person{ID: user.ID, Name: user.DisplayName(), Aliases: []string{user.Username}, Bot: user.Bot, Language: user.Locale}
	if member != nil {
		person.Roles = member.Roles
		if member.Nick != "" {
			person.Name = member.Nick
		}
	} else if server := strings.TrimSpace(b.link.Config.GetString(discordconfig.RoleServer)); direct && server != "" {
		person.Roles = b.rolesIn(server, user.ID)
	}
	return person
}

// Roles the user holds in the server, remembered a few minutes
func (b *bot) rolesIn(server, user string) []string {
	b.mu.Lock()
	known, ok := b.roles[user]
	b.mu.Unlock()
	if ok && time.Since(known.at) < rolesKept {
		return known.roles
	}
	ctx, cancel := context.WithTimeout(b.link.Context(), 15*time.Second)
	defer cancel()
	member, err := b.session.GuildMember(server, user, discordgo.WithContext(ctx))
	// A failure to ask is not kept, so Discord is asked again with the next message
	if err != nil {
		return nil
	}
	roles := b.roleNames(server, member.Roles)
	b.mu.Lock()
	b.roles[user] = held{roles: roles, at: time.Now()}
	b.mu.Unlock()
	return roles
}

// A name that calls someone or a role, as Discord writes it into a message
var called = regexp.MustCompile(`<@[!&]?(\d+)>`)

// Tells the host that a user took a message back in a channel. One of the bot's own that went, as a part of a reply the host wrote
// again, is no one's doing to tell of
func (b *bot) deleted(channelID, guildID, id string) {
	if channelID == "" || id == "" || b.mine(id) {
		return
	}
	b.link.Receive(gateway.Message{ID: id, Chat: b.place(channelID, guildID), Withdrawn: true})
}

// Keeps the ids of messages the bot posted, the oldest let go past the most kept
func (b *bot) remember(ids ...string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.posted == nil {
		b.posted = map[string]bool{}
	}
	for _, id := range ids {
		if id != "" && !b.posted[id] {
			b.posted[id] = true
			b.postings = append(b.postings, id)
		}
	}
	for len(b.postings) > postedKept {
		delete(b.posted, b.postings[0])
		b.postings = b.postings[1:]
	}
}

// Whether the bot posted the message of the id, as far as it remembers
func (b *bot) mine(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.posted[id]
}

// A channel as Discord writes it into a message
var channelMark = regexp.MustCompile(`<#(\d+)>`)

// Whether a message of another bot, sent at the time, calls this one. One that writes this bot's name does, and opens a moment within
// which that bot's next messages in the channel do as well, as a long message of a bot comes in parts that name nobody, each part
// keeping the moment open
func (b *bot) continued(key string, at time.Time, typed, mentioned bool) bool {
	if at.IsZero() {
		at = time.Now()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.tagged == nil {
		b.tagged = map[string]time.Time{}
	}
	// Moments long over are let go once many were kept
	if len(b.tagged) > taggedKept {
		for other, until := range b.tagged {
			if time.Since(until) > tagWindow {
				delete(b.tagged, other)
			}
		}
	}
	switch until, open := b.tagged[key]; {
	case typed:
		b.tagged[key] = at.Add(tagWindow)
		return true
	case mentioned:
		return true
	case open && !at.After(until):
		b.tagged[key] = at.Add(tagWindow)
		return true
	}
	return false
}

// Whether the thread of the chat is one the bot started
func (b *bot) started(place gateway.Chat) bool {
	if place.Thread == "" {
		return false
	}
	thread, err := b.session.State.Channel(place.Thread)
	return err == nil && thread.OwnerID != "" && thread.OwnerID == b.self()
}

// Whether the profile has the chat answered without the bot being named, by the id of its channel or thread or the name of its channel
func (b *bot) free(place gateway.Chat) bool {
	for _, chat := range b.link.Config.GetStringSlice(accessconfig.Of(discordconfig.Key, accessconfig.FreeChats)) {
		switch chat = strings.TrimSpace(chat); chat {
		case "*", place.ID, place.Thread, place.Title, strings.TrimPrefix(place.Title, "#"):
			if chat != "" {
				return true
			}
		}
	}
	return false
}

// Whether a role of a server is the bot's own: the role Discord made for the bot, or, where Discord told nothing of the role, one the
// bot holds
func (b *bot) ownRole(guild, role string) bool {
	member, err := b.session.State.Member(guild, b.self())
	if err != nil || !slices.Contains(member.Roles, role) {
		return false
	}
	known, err := b.session.State.Role(guild, role)
	return err != nil || known.Managed
}

// The roles as the host knows them: each by its id, and by its name where Discord told it, so a rule may name either
func (b *bot) roleNames(guild string, roles []string) []string {
	out := slices.Clone(roles)
	for _, id := range roles {
		if role, err := b.session.State.Role(guild, id); err == nil && role.Name != "" && !slices.Contains(out, role.Name) {
			out = append(out, role.Name)
		}
	}
	return out
}

// The text of a message as the agent reads it: a name that calls the bot is dropped, a user is written by the name the server knows
// them by, a role and a channel by their names. Any other mark stays as it is
func (b *bot) written(m *discordgo.Message) string {
	self := b.self()
	text := called.ReplaceAllStringFunc(m.Content, func(mention string) string {
		id := called.FindStringSubmatch(mention)[1]
		if strings.HasPrefix(mention, "<@&") {
			if b.ownRole(m.GuildID, id) {
				return ""
			}
			if role, err := b.session.State.Role(m.GuildID, id); err == nil && role.Name != "" {
				return "@" + role.Name
			}
			return mention
		}
		if id == self {
			return ""
		}
		if member, err := b.session.State.Member(m.GuildID, id); err == nil && member.Nick != "" {
			return "@" + member.Nick
		}
		for _, user := range m.Mentions {
			if user.ID == id {
				return "@" + user.DisplayName()
			}
		}
		return mention
	})
	text = channelMark.ReplaceAllStringFunc(text, func(mark string) string {
		if channel, err := b.session.State.Channel(channelMark.FindStringSubmatch(mark)[1]); err == nil && channel.Name != "" {
			return "#" + channel.Name
		}
		return mark
	})
	return strings.TrimSpace(text)
}

// The files a message carries as the host knows them, those larger than the profile takes said in a line of the text instead. A sticker
// is a picture of it, or its name for one that moves without one
func (b *bot) carried(m *discordgo.Message) ([]gateway.File, []string) {
	var files []gateway.File
	var lines []string
	limit := int64(b.link.Config.GetInt(discordconfig.MaxAttachment))
	for _, a := range m.Attachments {
		if limit > 0 && int64(a.Size) > limit {
			lines = append(lines, fmt.Sprintf("[%s was left out: it is %s, more than Discord's attachment size here allows.]", a.Filename,
				strs.Size(float64(a.Size))))
			continue
		}
		kind := gateway.KindOf(a.Filename)
		if base, _, _ := mime.ParseMediaType(a.ContentType); kind == gateway.Document && base != "" {
			switch family, _, _ := strings.Cut(base, "/"); family {
			case "image":
				kind = gateway.Image
			case "audio":
				kind = gateway.Audio
			case "video":
				kind = gateway.Video
			}
		}
		if m.Flags&discordgo.MessageFlagsIsVoiceMessage != 0 && kind == gateway.Audio {
			kind = gateway.Voice
		}
		files = append(files, gateway.File{Kind: kind, Name: a.Filename, MIME: a.ContentType, Size: int64(a.Size),
			Seconds: a.DurationSecs, URL: a.URL})
	}
	for _, sticker := range m.StickerItems {
		switch sticker.FormatType {
		case discordgo.StickerFormatTypeLottie:
			lines = append(lines, "[a sticker: "+sticker.Name+"]")
		case discordgo.StickerFormatTypeGIF:
			files = append(files, gateway.File{Kind: gateway.Sticker, Name: sticker.Name + ".gif", MIME: "image/gif",
				URL: "https://media.discordapp.net/stickers/" + sticker.ID + ".gif"})
		default:
			files = append(files, gateway.File{Kind: gateway.Sticker, Name: sticker.Name + ".png", MIME: "image/png",
				URL: "https://media.discordapp.net/stickers/" + sticker.ID + ".png"})
		}
	}
	return files, lines
}

// Hands a message people wrote to the host: the bot's own and the notes Discord writes into a channel are left out. Edited says its
// writer changed it since it was first handed over
func (b *bot) arrived(m *discordgo.Message, edited bool) {
	if out, ok := b.message(m, edited); ok {
		b.link.Receive(out)
	}
}

// A message people wrote as the host knows messages, false for the bot's own, for the notes Discord writes into a channel and for one
// that carries nothing. What a forwarded message carries comes with it, and the files of the message a reply answers. A bot calls this
// one only by writing its name: Discord counting a reply to the bot as a call is no call from a bot
func (b *bot) message(m *discordgo.Message, edited bool) (gateway.Message, bool) {
	self := b.self()
	if m == nil || m.Author == nil || m.Author.ID == self {
		return gateway.Message{}, false
	}
	switch m.Type {
	case discordgo.MessageTypeDefault, discordgo.MessageTypeReply:
	default:
		return gateway.Message{}, false
	}
	place := b.place(m.ChannelID, m.GuildID)
	from := b.person(m.Author, m.Member, place.Kind == gateway.Direct)
	from.Roles = b.roleNames(m.GuildID, from.Roles)
	out := gateway.Message{ID: m.ID, Chat: place, From: from, Time: m.Timestamp, Mentioned: place.Kind == gateway.Direct, Edited: edited}
	typed := strings.Contains(m.Content, "<@"+self+">") || strings.Contains(m.Content, "<@!"+self+">")
	for _, user := range m.Mentions {
		switch {
		case user.ID == self:
			out.Mentioned = out.Mentioned || !m.Author.Bot || typed
		case user.Bot:
			out.Others = true
		}
	}
	// A name that calls the bot is a call whether or not Discord counted it among the people called, and so is the bot's own role
	out.Mentioned = out.Mentioned || typed
	for _, role := range m.MentionRoles {
		out.Mentioned = out.Mentioned || b.ownRole(m.GuildID, role)
	}
	if reply := m.ReferencedMessage; reply != nil && reply.Author != nil {
		out.Reply = &gateway.Quote{ID: reply.ID, From: b.person(reply.Author, nil, false), Text: b.written(reply), Own: reply.Author.ID == self}
		out.Mentioned = out.Mentioned || out.Reply.Own && !m.Author.Bot
	}
	if m.Author.Bot && !edited {
		out.Mentioned = b.continued(m.ChannelID+":"+m.Author.ID, m.Timestamp, typed, out.Mentioned)
	}
	// The bot takes part in a thread it started, where the profile may have it answer without being named
	out.Joined = b.started(place)
	// A message that names people and not the bot is left to them where the profile has it so, but in threads the bot started and in
	// chats answered without the bot being named
	if !out.Mentioned && place.Kind != gateway.Direct && b.link.Config.GetBool(discordconfig.IgnoreNoMention) &&
		slices.ContainsFunc(m.Mentions, func(user *discordgo.User) bool { return user.ID != self }) && !b.started(place) && !b.free(place) {
		out.Others = true
	}
	out.Others = out.Others && !out.Mentioned
	out.Text = b.written(m)
	files, lines := b.carried(m)
	for _, snapshot := range m.MessageSnapshots {
		if forwarded := snapshot.Message; forwarded != nil {
			more, notes := b.carried(forwarded)
			files, lines = append(files, more...), append(lines, notes...)
			if said := b.written(forwarded); said != "" {
				lines = append(lines, "[forwarded] "+said)
			}
		}
	}
	if reply := m.ReferencedMessage; reply != nil {
		more, _ := b.carried(reply)
		files = append(files, more...)
	}
	out.Files = files
	if len(lines) > 0 {
		out.Text = strings.TrimSpace(out.Text + "\n" + strings.Join(lines, "\n"))
	}
	return out, out.Text != "" || len(out.Files) > 0
}

// Hands the press of a button to the host, and a pick of a menu as the press of the choice picked. Discord waits three seconds for an
// answer, so the press is first told that its answer comes, and what the host answers follows as a line only the one who pressed sees
func (b *bot) pressed(i *discordgo.Interaction) {
	if i == nil || i.Type != discordgo.InteractionMessageComponent || i.Message == nil {
		return
	}
	user, member := i.User, i.Member
	if member != nil {
		user = member.User
	}
	if user == nil {
		return
	}
	ctx, cancel := context.WithTimeout(b.link.Context(), pressWait)
	err := b.session.InteractionRespond(i, &discordgo.InteractionResponse{Type: discordgo.InteractionResponseDeferredMessageUpdate},
		discordgo.WithContext(ctx))
	cancel()
	if err != nil {
		b.link.Log().Warn().Err(err).Msg("A pressed button could not be answered in time")
		return
	}
	b.mu.Lock()
	b.presses[i.ID] = i
	b.mu.Unlock()
	// Discord takes what follows a press for fifteen minutes
	time.AfterFunc(15*time.Minute, func() {
		b.mu.Lock()
		delete(b.presses, i.ID)
		b.mu.Unlock()
	})
	data := i.MessageComponentData()
	chosen := data.CustomID
	if len(data.Values) > 0 {
		chosen = data.Values[0]
	}
	place := b.place(i.ChannelID, i.GuildID)
	from := b.person(user, member, place.Kind == gateway.Direct)
	from.Roles = b.roleNames(i.GuildID, from.Roles)
	b.link.Receive(gateway.Message{ID: i.ID, Chat: place, From: from,
		Press: &gateway.Press{Data: b.uncarried(chosen), Message: i.Message.ID, Token: i.ID}})
}

// Hands the host an emoji a person set on a message or took off it, the bot's own left out
func (b *bot) reacted(r *discordgo.MessageReaction, member *discordgo.Member, removed bool) {
	if r.UserID == "" || r.UserID == b.self() || r.MessageID == "" {
		return
	}
	emoji := r.Emoji.Name
	if r.Emoji.ID != "" {
		emoji = r.Emoji.MessageFormat()
	}
	if emoji == "" {
		return
	}
	place := b.place(r.ChannelID, r.GuildID)
	who := gateway.Person{ID: r.UserID}
	if r.GuildID != "" {
		who = b.listener(r.GuildID, r.UserID, member)
	} else {
		ctx, cancel := context.WithTimeout(b.link.Context(), 15*time.Second)
		if user, err := b.session.User(r.UserID, discordgo.WithContext(ctx)); err == nil {
			who = b.person(user, nil, true)
		}
		cancel()
	}
	b.link.Receive(gateway.Message{Chat: place, From: who, Reaction: &gateway.Reaction{Message: r.MessageID, Emoji: emoji,
		Removed: removed}})
}

// Acknowledge shows the text to the user who pressed a button, and to nobody else in the chat, in as many ephemeral messages as Discord's
// message limit needs. The press was already answered when it arrived, so an empty text needs nothing more.
func (b *bot) Acknowledge(ctx context.Context, press gateway.Press, text string) error {
	b.mu.Lock()
	interaction := b.presses[press.Token]
	delete(b.presses, press.Token)
	b.mu.Unlock()
	if interaction == nil || text == "" {
		return nil
	}
	return b.followups(ctx, interaction, gateway.Split(text, messageLimit, plainText, utf8.RuneCountInString))
}

// plainText renders text unchanged, for text that Discord shows without markup changes.
func plainText(text string) string { return text }

// followups posts the parts in order as the interaction's ephemeral follow-up messages.
func (b *bot) followups(ctx context.Context, interaction *discordgo.Interaction, parts []string) error {
	for _, part := range parts {
		if _, err := b.session.FollowupMessageCreate(interaction, false, &discordgo.WebhookParams{Content: part,
			Flags: discordgo.MessageFlagsEphemeral}, discordgo.WithContext(ctx)); err != nil {
			return err
		}
	}
	return nil
}

// The code of Discord's refusal, zero for a failure of another kind
func rejection(err error) int {
	if refused, ok := errors.AsType[*discordgo.RESTError](err); ok && refused.Message != nil {
		return refused.Message.Code
	}
	return 0
}

// Wraps a refusal no later try mends so the host gives the message up
func settled(err error) error {
	if refused, ok := errors.AsType[*discordgo.RESTError](err); ok && refused.Message != nil && final[refused.Message.Code] {
		return gateway.Refuse(fmt.Errorf("Discord refused it: %s", refused.Message.Message))
	}
	return err
}

// Rows of buttons as Discord takes them under a message: five rows of five at most, so rows past that are laid out again five buttons
// to a row, and a label no longer than Discord shows
func components(rows [][]gateway.Button) []discordgo.MessageComponent {
	if len(rows) > mostRows || slices.ContainsFunc(rows, func(row []gateway.Button) bool { return len(row) > rowButtons }) {
		var all []gateway.Button
		for _, row := range rows {
			all = append(all, row...)
		}
		rows = nil
		for at := 0; at < len(all) && len(rows) < mostRows; at += rowButtons {
			rows = append(rows, all[at:min(at+rowButtons, len(all))])
		}
	}
	var out []discordgo.MessageComponent
	for _, row := range rows {
		var keys []discordgo.MessageComponent
		for _, button := range row {
			key := discordgo.Button{Label: strs.Fit(button.Label, labelLimit, "..."), Style: styled(button.Style), CustomID: button.Data}
			if button.URL != "" {
				key.Style, key.URL, key.CustomID = discordgo.LinkButton, button.URL, ""
			}
			keys = append(keys, key)
		}
		out = append(out, discordgo.ActionsRow{Components: keys})
	}
	return out
}

// The colour of a button as Discord has them: green for an answer that lets something go ahead, Discord's own for one that goes further,
// red for one that refuses, grey for any other
func styled(style string) discordgo.ButtonStyle {
	switch style {
	case gateway.ButtonGo:
		return discordgo.SuccessButton
	case gateway.ButtonMain:
		return discordgo.PrimaryButton
	case gateway.ButtonStop:
		return discordgo.DangerButton
	}
	return discordgo.SecondaryButton
}

// A list of choices as Discord takes it under a message: menus of 25 choices each, a row for each, five rows at most, a label no longer
// than Discord shows and what a pick carries kept as what a button carries is
func (b *bot) menus(choices []gateway.Button) []discordgo.MessageComponent {
	var out []discordgo.MessageComponent
	for at := 0; at < len(choices) && len(out) < mostRows; at += menuChoices {
		var options []discordgo.SelectMenuOption
		for _, choice := range choices[at:min(at+menuChoices, len(choices))] {
			value := choice.Data
			if len(value) > carryLimit {
				value = b.word(value)
			}
			options = append(options, discordgo.SelectMenuOption{Label: strs.Fit(strs.Filled(choice.Label, value), optionLimit, "..."),
				Value: value})
		}
		out = append(out, discordgo.ActionsRow{Components: []discordgo.MessageComponent{discordgo.SelectMenu{
			MenuType: discordgo.StringSelectMenu, CustomID: "~list-" + strconv.Itoa(at), Options: options}}})
	}
	return out
}

// What goes under a message: its menus first, then its rows of buttons, five rows at most as Discord takes them
func (b *bot) rows(out gateway.Outgoing) []discordgo.MessageComponent {
	rows := append(b.menus(out.List), components(b.carry(out.Buttons))...)
	return rows[:min(len(rows), mostRows)]
}

// The text with the people it calls written the way Discord calls them, so it calls those a message of the bot may call. A name that
// goes on into more of a word is no call of that name. A text that would grow past what a message holds keeps the names as they are
func pinged(text string, mentions []gateway.Mention) string {
	out := text
	for _, mention := range mentions {
		if mention.Text == "" || !numeric(mention.Person.ID) {
			continue
		}
		var written strings.Builder
		for rest := out; ; {
			at := strings.Index(rest, mention.Text)
			if at < 0 {
				written.WriteString(rest)
				break
			}
			end := at + len(mention.Text)
			next, _ := utf8.DecodeRuneInString(rest[end:])
			written.WriteString(rest[:at])
			if end < len(rest) && (unicode.IsLetter(next) || unicode.IsDigit(next)) {
				written.WriteString(mention.Text)
			} else {
				written.WriteString("<@" + mention.Person.ID + ">")
			}
			rest = rest[end:]
		}
		out = written.String()
	}
	if utf8.RuneCountInString(out) > messageLimit {
		return text
	}
	return out
}

// The rows with what each button carries fitting Discord: what is longer than a button carries is kept here, the button carrying a
// short word that stands for it, the same word each time for the same thing
func (b *bot) carry(rows [][]gateway.Button) [][]gateway.Button {
	if len(rows) == 0 {
		return rows
	}
	out := make([][]gateway.Button, 0, len(rows))
	for _, row := range rows {
		row = slices.Clone(row)
		for i, button := range row {
			if button.URL == "" && len(button.Data) > carryLimit {
				row[i].Data = b.word(button.Data)
			}
		}
		out = append(out, row)
	}
	return out
}

// The short word a button carries in the place of the data, kept until more words were made than are kept
func (b *bot) word(data string) string {
	sum := sha256.Sum256([]byte(data))
	word := "~" + base64.RawURLEncoding.EncodeToString(sum[:24])
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.words == nil {
		b.words = map[string]string{}
	}
	if _, known := b.words[word]; known {
		return word
	}
	b.words[word] = data
	b.wordings = append(b.wordings, word)
	for len(b.wordings) > carriedMax {
		delete(b.words, b.wordings[0])
		b.wordings = b.wordings[1:]
	}
	return word
}

// What a pressed button stands for, what it carried itself when it carried it whole
func (b *bot) uncarried(data string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if whole, ok := b.words[data]; ok {
		return whole
	}
	return data
}

// Posts the message with its files attached, answering the message it names without calling its author again. A recording to be heard
// as a voice message goes as one, the text that came with it in a message after it, as Discord takes no text with a voice message
func (b *bot) Send(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	out.Text = pinged(out.Text, out.Mentions)
	// An answer to a slash command goes to the one who ran it alone while Discord takes answers to it, otherwise into the chat, where the
	// command is no message to answer
	if out.Private {
		if sent, done, err := b.privately(ctx, out); done {
			return sent, err
		}
	}
	if b.command(out.Reply) {
		out.Reply = ""
	}
	// Discord takes ten files to a message, so more go in messages after the first, which carries the text, and into the post it opened
	if len(out.Files) > mostFiles {
		first := out
		first.Files = out.Files[:mostFiles]
		sent, err := b.Send(ctx, place, first)
		if err != nil {
			return sent, err
		}
		if sent.Thread != "" {
			place.Thread = sent.Thread
		}
		more, err := b.Send(ctx, place, gateway.Outgoing{Files: out.Files[mostFiles:], Silent: out.Silent, Role: out.Role})
		return gateway.Sent{IDs: append(sent.IDs, more.IDs...), Thread: sent.Thread}, err
	}
	if voiceNote(out) {
		id, done, err := b.sendVoiceNote(ctx, place, out)
		if err != nil {
			return gateway.Sent{}, err
		}
		if done {
			sent := gateway.Sent{IDs: []string{id}}
			b.answered(out.Reply)
			if out.Text == "" {
				return sent, nil
			}
			out.Files, out.Reply = nil, ""
			after, err := b.Send(ctx, place, out)
			return gateway.Sent{IDs: append(sent.IDs, after.IDs...)}, err
		}
	}
	send := &discordgo.MessageSend{Content: out.Text, Components: b.rows(out), AllowedMentions: b.mentions()}
	if out.Silent {
		send.Flags = discordgo.MessageFlagsSuppressNotifications
	}
	if out.Reply != "" {
		lenient := false
		send.Reference = &discordgo.MessageReference{MessageID: out.Reply, ChannelID: target(place), FailIfNotExists: &lenient}
	}
	limit := b.uploadLimit(place)
	for _, file := range out.Files {
		name := strs.Filled(file.Name, filepath.Base(file.Path), "file")
		if file.Size > limit {
			return gateway.Sent{}, gateway.Refuse(fmt.Errorf("%s is larger than the %s Discord takes from a bot here.", name,
				strs.Size(float64(limit))))
		}
		body, _, err := b.link.Open(ctx, file)
		if err != nil {
			return gateway.Sent{}, err
		}
		defer body.Close()
		send.Files = append(send.Files, &discordgo.File{Name: name, ContentType: strs.Filled(file.MIME,
			mime.TypeByExtension(strings.ToLower(filepath.Ext(name)))), Reader: body})
	}
	// A forum takes no message outside a post, so a message for the forum itself opens a post named for its first line
	if channel, _ := b.channel(place.ID); place.Thread == "" && channel != nil && (channel.Type == discordgo.ChannelTypeGuildForum ||
		channel.Type == discordgo.ChannelTypeGuildMedia) {
		title := strs.Fit(strs.Filled(heading(out.Text), "A new post"), threadName, "...")
		send.Reference = nil
		post, err := b.session.ForumThreadStartComplex(place.ID, &discordgo.ThreadStart{Name: title, AutoArchiveDuration: 1440}, send,
			discordgo.WithContext(ctx))
		if err != nil {
			return gateway.Sent{}, settled(err)
		}
		b.session.State.ChannelAdd(post)
		// The first message of a post has the id of the post, and the rest of what is posted goes on in it
		b.remember(post.ID)
		b.answers(post.ID, post.ID, out)
		return gateway.Sent{IDs: []string{post.ID}, Thread: post.ID}, nil
	}
	posted, err := b.session.ChannelMessageSendComplex(target(place), send, discordgo.WithContext(ctx))
	// A message that can't be answered, such as one Discord wrote itself, is posted without answering it
	if refused, ok := errors.AsType[*discordgo.RESTError](err); ok && send.Reference != nil && len(send.Files) == 0 && refused.Message != nil &&
		refused.Message.Code == 50035 && strings.Contains(strings.ToLower(string(refused.ResponseBody)), "reference") {
		send.Reference = nil
		posted, err = b.session.ChannelMessageSendComplex(target(place), send, discordgo.WithContext(ctx))
	}
	if err != nil {
		return gateway.Sent{}, settled(err)
	}
	b.remember(posted.ID)
	b.answers(posted.ID, target(place), out)
	return gateway.Sent{IDs: []string{posted.ID}}, nil
}

// The first line of a text that holds anything, without the marks of a heading, as the name of a post. A line of small type, such as
// the thinking above an answer, names the post only where no other line holds anything
func heading(text string) string {
	small := ""
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "-#"); ok && (rest == "" || strings.TrimLeft(rest, " \t") != rest) {
			if small == "" {
				small = strings.TrimSpace(rest)
			}
			continue
		}
		if line = strings.TrimSpace(strings.TrimLeft(line, "#")); line != "" {
			return line
		}
	}
	return small
}

// Who a message of the bot may call, as the profile has it: the people its text names, the people of the roles it names, everyone of
// a server, and the author of the message it answers. Nobody else is called, whatever the agent's words hold
func (b *bot) mentions() *discordgo.MessageAllowedMentions {
	cfg := b.link.Config
	allowed := &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{},
		RepliedUser: cfg.GetBool(discordconfig.MentionReplied)}
	if cfg.GetBool(discordconfig.MentionUsers) {
		allowed.Parse = append(allowed.Parse, discordgo.AllowedMentionTypeUsers)
	}
	if cfg.GetBool(discordconfig.MentionRoles) {
		allowed.Parse = append(allowed.Parse, discordgo.AllowedMentionTypeRoles)
	}
	if cfg.GetBool(discordconfig.MentionEveryone) {
		allowed.Parse = append(allowed.Parse, discordgo.AllowedMentionTypeEveryone)
	}
	return allowed
}

// Largest file Discord takes from the bot in the chat: by the boosts of its server, the least where none is known
func (b *bot) uploadLimit(place gateway.Chat) int64 {
	if guild, err := b.session.State.Guild(place.Scope); err == nil {
		if limit, ok := uploadLimits[guild.PremiumTier]; ok {
			return limit
		}
	}
	return uploadLimits[discordgo.PremiumTierNone]
}

// Changes the text, the menus and the buttons of a message the bot posted, one only the one who ran a command sees the way it went
func (b *bot) Edit(ctx context.Context, place gateway.Chat, id string, out gateway.Outgoing) error {
	out.Text = pinged(out.Text, out.Mentions)
	if command := b.answering(id); command != nil {
		return b.editPrivate(ctx, command, id, out)
	}
	b.regrow(id, out.Role)
	edit := discordgo.NewMessageEdit(target(place), id)
	edit.Content = &out.Text
	edit.AllowedMentions = b.mentions()
	keys := b.rows(out)
	if keys == nil {
		keys = []discordgo.MessageComponent{}
	}
	edit.Components = &keys
	_, err := b.session.ChannelMessageEditComplex(edit, discordgo.WithContext(ctx))
	return settled(err)
}

// Takes back a message the bot posted, one only the one who ran a command sees the way it went
func (b *bot) Delete(ctx context.Context, place gateway.Chat, id string) error {
	if command := b.answering(id); command != nil {
		err := b.session.FollowupMessageDelete(command, id, discordgo.WithContext(ctx))
		if expired[rejection(err)] {
			return gateway.Refuse(fmt.Errorf("Discord no longer allows deleting a command's answer: %w", err))
		}
		return settled(err)
	}
	b.ungrow(id)
	return settled(b.session.ChannelMessageDelete(target(place), id, discordgo.WithContext(ctx)))
}

// Shows that the bot is writing, which Discord keeps showing for ten seconds
func (b *bot) Typing(ctx context.Context, place gateway.Chat) error {
	return b.session.ChannelTyping(target(place), discordgo.WithContext(ctx))
}

// Channel a mark on a message goes to: a thread started under a message has the id of that message, which is in the channel above
func marked(place gateway.Chat, id string) string {
	if id == place.Thread {
		return place.ID
	}
	return target(place)
}

func (b *bot) React(ctx context.Context, place gateway.Chat, id, emoji string) error {
	return settled(b.session.MessageReactionAdd(marked(place, id), id, emoji, discordgo.WithContext(ctx)))
}

func (b *bot) Unreact(ctx context.Context, place gateway.Chat, id, emoji string) error {
	return settled(b.session.MessageReactionRemove(marked(place, id), id, emoji, "@me", discordgo.WithContext(ctx)))
}

// Pins a message in its channel, which takes the Manage Messages permission there
func (b *bot) Pin(ctx context.Context, place gateway.Chat, id string) error {
	return settled(b.session.ChannelMessagePin(marked(place, id), id, discordgo.WithContext(ctx)))
}

func (b *bot) Unpin(ctx context.Context, place gateway.Chat, id string) error {
	return settled(b.session.ChannelMessageUnpin(marked(place, id), id, discordgo.WithContext(ctx)))
}

// Starts a thread in the channel: under the message when one is named, otherwise on its own. In a forum, where a thread is a post, the post
// opens with the thread's name. A message that has a thread already gives that one. A thread Discord would not start is started under
// a message posted to carry it, and the whole is tried once more after a moment, as most such failures pass
func (b *bot) Thread(ctx context.Context, place gateway.Chat, under, name string) (gateway.Chat, error) {
	title := strs.Fit(strs.Filled(strs.Line(name), "A new thread"), threadName, "...")
	channel, _ := b.channel(place.ID)
	forum := channel != nil && (channel.Type == discordgo.ChannelTypeGuildForum || channel.Type == discordgo.ChannelTypeGuildMedia)
	var thread *discordgo.Channel
	var err error
	seed := ""
	for try := 0; ; try++ {
		if thread, err = b.begin(ctx, place.ID, under, title, forum); err == nil {
			break
		}
		code := rejection(err)
		// A message has one thread, which has the id of the message
		if code == 160004 && under != "" {
			if existing, missing := b.channel(under); missing == nil && existing.IsThread() {
				thread, err = existing, nil
				break
			}
		}
		// The bot may not start threads there, which no other way mends
		if code == 50001 || code == 50013 {
			break
		}
		if !forum {
			if seed == "" {
				carrier, failed := b.session.ChannelMessageSendComplex(place.ID, &discordgo.MessageSend{Content: "🧵 **" + title + "**",
					AllowedMentions: b.mentions()}, discordgo.WithContext(ctx))
				if failed == nil {
					seed = carrier.ID
					b.remember(seed)
				}
			}
			if seed != "" {
				if thread, err = b.begin(ctx, place.ID, seed, title, false); err == nil {
					break
				}
			}
		}
		if try > 0 || !wire.Sleep(ctx, threadAgain) {
			break
		}
	}
	if err != nil {
		return gateway.Chat{}, settled(err)
	}
	b.session.State.ChannelAdd(thread)
	place.Thread, place.Topic = thread.ID, thread.Name
	return place, nil
}

// begin starts a thread in the channel in the form Discord accepts there: a forum post, a thread under the given message, or a
// standalone thread
func (b *bot) begin(ctx context.Context, channel, under, title string, forum bool) (*discordgo.Channel, error) {
	start := &discordgo.ThreadStart{Name: title, AutoArchiveDuration: 1440}
	switch {
	case forum:
		return b.session.ForumThreadStartComplex(channel, start, &discordgo.MessageSend{Content: "**" + title + "**",
			AllowedMentions: b.mentions()}, discordgo.WithContext(ctx))
	case under != "":
		return b.session.MessageThreadStartComplex(channel, under, start, discordgo.WithContext(ctx))
	}
	start.Type = discordgo.ChannelTypeGuildPublicThread
	return b.session.ThreadStartComplex(channel, start, discordgo.WithContext(ctx))
}

// What Discord knows of a channel
func (b *bot) Describe(ctx context.Context, id string) (gateway.Chat, error) {
	channel, err := b.session.Channel(id, discordgo.WithContext(ctx))
	if err != nil {
		return gateway.Chat{}, settled(err)
	}
	b.session.State.ChannelAdd(channel)
	return b.place(channel.ID, channel.GuildID), nil
}

// The channels of the servers the bot is in that people write in
func (b *bot) Chats(ctx context.Context) ([]gateway.Chat, error) {
	b.session.State.RLock()
	guilds := make([]string, 0, len(b.session.State.Guilds))
	for _, guild := range b.session.State.Guilds {
		guilds = append(guilds, guild.ID)
	}
	b.session.State.RUnlock()
	var out []gateway.Chat
	var failed error
	for _, guild := range guilds {
		channels, err := b.session.GuildChannels(guild, discordgo.WithContext(ctx))
		if err != nil {
			// The other servers are still told of, the failure said only when none could be read
			failed = settled(err)
			continue
		}
		for _, channel := range channels {
			switch channel.Type {
			case discordgo.ChannelTypeGuildText, discordgo.ChannelTypeGuildNews, discordgo.ChannelTypeGuildForum, discordgo.ChannelTypeGuildMedia:
				out = append(out, gateway.Chat{ID: channel.ID, Kind: gateway.Channel, Title: "#" + channel.Name, Scope: guild})
			}
		}
	}
	if len(out) == 0 && failed != nil {
		return nil, failed
	}
	return out, nil
}

// Whether a message of the history of a chat is one somebody wrote, rather than a note of Discord's
func authored(m *discordgo.Message) bool {
	return m.Author != nil && (m.Type == discordgo.MessageTypeDefault || m.Type == discordgo.MessageTypeReply)
}

// The messages written in the chat before, oldest first, read a hundred at a time back to as many as asked for: their text as the agent
// reads it, their files, and the roles of whoever wrote them
func (b *bot) History(ctx context.Context, place gateway.Chat, limit int, before string) ([]gateway.Message, error) {
	limit = max(limit, 1)
	var found []*discordgo.Message
	for len(found) < limit {
		page, err := b.session.ChannelMessages(target(place), min(limit-len(found), 100), before, "", "", discordgo.WithContext(ctx))
		if err != nil {
			if len(found) > 0 {
				break
			}
			return nil, settled(err)
		}
		found = append(found, page...)
		if len(page) < 100 {
			break
		}
		before = page[len(page)-1].ID
	}
	self := b.self()
	out := make([]gateway.Message, 0, len(found))
	for i := len(found) - 1; i >= 0; i-- {
		m := found[i]
		if !authored(m) {
			continue
		}
		person := b.person(m.Author, m.Member, false)
		person.Bot = person.Bot || m.Author.ID == self
		person.Roles = b.roleNames(place.Scope, person.Roles)
		files, lines := b.carried(m)
		text := b.written(m)
		if len(lines) > 0 {
			text = strings.TrimSpace(text + "\n" + strings.Join(lines, "\n"))
		}
		out = append(out, gateway.Message{ID: m.ID, Chat: place, From: person, Text: text, Files: files, Time: m.Timestamp})
	}
	return out, nil
}
