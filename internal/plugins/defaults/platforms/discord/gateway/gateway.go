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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	discordconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/discord/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/discord/voice"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Discord API limits: 2,000 characters per message, 100 per thread name, 80 per button label, 100 per select option label,
// 5 action rows of 5 buttons per message, 25 select menu options, and 10 files per message. Longer replies are split across messages;
// thread names and labels are truncated with "...".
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

// replyMost is the most messages one reply takes; a longer reply goes out whole as a Markdown file (gateway.Platform.MostParts), so a
// runaway reply cannot flood a channel.
const replyMost = 8

// Maximum custom_id byte length for buttons and maximum cached mappings for longer payloads.
const (
	carryLimit = 100
	carriedMax = 1024
)

// Most tracked bot mention windows before expired ones are pruned.
const taggedKept = 256

// Pattern matching a Discord channel or message URL (guild ID or @me, and channel ID).
var channelLink = lazyRegexp(`^https?://(?:(?:ptb|canary)\.)?discord(?:app)?\.com/channels/(@me|\d+)/(\d+)(?:/\d+)?/?$`)

// lazyRegexp returns an accessor that compiles expr on first use and returns the same regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Cache TTL for DM member roles and max number of own message IDs tracked to ignore self-deletions.
const (
	rolesKept  = 5 * time.Minute
	postedKept = 2048
)

// Interaction ack deadline, REST API timeout (including uploads), and retry delay when thread creation fails.
const (
	pressWait   = 3 * time.Second
	callLimit   = 2 * time.Minute
	threadAgain = 750 * time.Millisecond
)

// final lists Discord REST error codes that cannot succeed on retry (missing resource, missing permissions, DMs disabled, invalid content).
var final = []int{10003, 10004, 10008, 10013, 40005, 50001, 50006, 50007, 50008, 50013, 50024, 50035, 50083, 160005}

const hint = "You are on Discord. Markdown renders: bold, italic, strikethrough, headings, lists, quotes, inline code, and fenced code " +
	"blocks with a language for highlighting. Tables do not render and appear as plain text, so prefer lists. Messages are limited to " +
	"2000 characters, and longer replies are split. Wrap a link in angle brackets to suppress previews. To attach a file, put " +
	"MEDIA:/absolute/path on its own line."

// Register registers the Discord platform with the gateway registry.
// sounds is used for voice channel TTS and downloading the call encryption library, and listed supplies the skills offered by /skill.
func Register(registry *gateway.Registry, sounds *speech.Speech, listed *skills.Registry, commands *slash.Registry, offered *tools.Registry) {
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
		MostParts:    replyMost,
		Hint:         hint,
		// Channel or message URLs map directly to that channel. Otherwise parse chatID:threadID.
		Address: func(address string) gateway.Chat {
			address = strings.TrimSpace(address)
			if found := channelLink().FindStringSubmatch(address); found != nil {
				return gateway.Chat{ID: found[2], Scope: strings.TrimPrefix(found[1], "@me")}
			}
			id, thread, _ := strings.Cut(address, ":")
			return gateway.Chat{ID: strings.TrimSpace(id), Thread: strings.TrimSpace(thread)}
		},
		Access: discordconfig.Shape,
		Ready:  func(cfg *config.Config) bool { return strings.TrimSpace(cfg.GetString(discordconfig.Token)) != "" },
		Connect: func(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
			return connect(ctx, link, registry, sounds, listed, commands, offered)
		},
	})
}

// bot manages a Discord gateway connection for a profile.
type bot struct {
	link    *gateway.Link
	session *discordgo.Session
	// Set on Close to stop keep() from reconnecting, and channel to wake keep() on disconnect.
	closed atomic.Bool
	wake   chan struct{}
	// Unix nanoseconds of the last gateway event received, and whether missed-message catch-up is active.
	heard    atomic.Int64
	catching atomic.Bool

	mu sync.Mutex
	// Cached member roles for DM access checks, keyed by user ID.
	roles map[string]held
	// Pending component interactions awaiting Acknowledge, keyed by interaction ID.
	presses map[string]*discordgo.Interaction
	// Active slash command interactions and their ephemeral reply mappings (commands.go).
	commands map[string]*discordgo.Interaction
	privates map[string]*discordgo.Interaction
	// IDs of messages sent by this bot (set + FIFO order) so self-deletions are not forwarded as user withdrawals.
	posted   map[string]bool
	postings []string
	// Per-thread rate-limit cooldown timestamps for Rename.
	renamed map[string]time.Time
	// Map from short custom_id hashes to full button/select payloads, with FIFO eviction order.
	words    map[string]string
	wordings []string
	// Expiry timestamps for bot-to-bot follow-up mention continuity, keyed by channelID:authorID.
	tagged map[string]time.Time
	// Openers of posted pickers keyed by message ID, and authors of received messages keyed by message ID (authorize.go).
	openers ring[opener]
	authors ring[gateway.Person]
	// What each recently sent or edited message shows, keyed by message ID, so identical edits are skipped (noise.go).
	shown ring[string]
	// Unavailable guilds pending Ready completion, and persistent catch-up ledger state (missed.go).
	pending map[string]bool
	// Closed once every guild unavailable at Ready has streamed in, which starts catch-up (missed.go).
	streamed chan struct{}
	book     *ledger
	changed  bool
	// booked wakes the ledger writer when ledger state changes.
	booked chan struct{}
	// One-time code cards waiting for their author, keyed by button token (vault.go).
	codes map[string]*codeCard
	// In-progress streaming messages keyed by message ID (missed.go).
	growing map[string]growth
	// Serializes writes to the catch-up ledger file.
	writing sync.Mutex
	// Speech engine for TTS and asset downloads (nil if unavailable).
	speech *speech.Speech
	// Skill registry listing the skills offered by /skill (nil if unavailable), and the command names last synced (skills.go).
	skills *skills.Registry
	synced []string
	// Original command names keyed by the clamped names synced in their place (commands.go).
	spelled map[string]string
	// Slash command registry telling skill commands apart from built-in ones (nil if unavailable).
	catalog *slash.Registry
	// Chat app registry, whose host posts operator alerts to the profile's other chat apps (authorize.go).
	apps *gateway.Registry
	// Tool registry telling whether the Discord tools are offered in Discord chats (triggering.go), nil if unavailable.
	tools *tools.Registry
	// Active voice channels keyed by guild ID, and per-guild join/leave locks (voice.go).
	rooms map[string]*room
	gates map[string]*sync.Mutex
	// Cached acknowledgment audio clips keyed by voice config + phrase.
	acks map[string][]byte
	// Optional overrides for testing voice gateway signaling and Opus encoding.
	main  voice.Main
	codec *voice.Codec
}

type held struct {
	roles []string
	at    time.Time
}

// connect authenticates the bot and opens the Discord gateway connection.
func connect(ctx context.Context, link *gateway.Link, apps *gateway.Registry, sounds *speech.Speech, listed *skills.Registry,
	commands *slash.Registry, offered *tools.Registry) (gateway.Connection, error) {
	logsRouted.Do(routeLogs)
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
	// Handle reconnects in keep() rather than discordgo so Close stops retries and fatal errors propagate immediately.
	// Keep log level at warning so debug output never logs the bot token.
	session.ShouldReconnectOnError, session.ShouldRetryOnRateLimit = false, true
	session.LogLevel = discordgo.LogWarning
	b := &bot{link: link, session: session, roles: map[string]held{}, presses: map[string]*discordgo.Interaction{}, speech: sounds,
		skills: listed, catalog: commands, apps: apps, tools: offered, wake: make(chan struct{}, 1), booked: make(chan struct{}, 1)}
	session.AddHandler(func(_ *discordgo.Session, _ *discordgo.Disconnect) {
		select {
		case b.wake <- struct{}{}:
		default:
		}
	})
	// Track timestamp of every incoming gateway event for connection health checks.
	session.AddHandler(func(_ *discordgo.Session, _ *discordgo.Event) { b.heard.Store(time.Now().UnixNano()) })
	// Run missed-message catch-up on each Ready event after unavailable guilds finish streaming.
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
	// Forward edited messages when EditedTimestamp is present, ignoring metadata-only updates such as link embeds.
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
		b.coded(i.Interaction)
		b.suggested(i.Interaction)
	})
	// Forward reaction add/remove events so the host can handle prompt responses.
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
	session.AddHandler(func(_ *discordgo.Session, t *discordgo.ThreadCreate) { b.threadCreated(t) })
	session.AddHandler(func(_ *discordgo.Session, t *discordgo.ThreadUpdate) { b.threadUpdated(t) })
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
		link.Tell("The Discord bot is not in any server yet. Invite it using " + invite(session.State.User.ID) + " and select a server.")
	}
	return b, nil
}

// invite builds an OAuth2 invite URL with the permissions required for messaging, threads, reactions, voice, and slash commands.
func invite(id string) string {
	var need int64 = discordgo.PermissionViewChannel | discordgo.PermissionSendMessages | discordgo.PermissionSendMessagesInThreads |
		discordgo.PermissionReadMessageHistory | discordgo.PermissionCreatePublicThreads | discordgo.PermissionAttachFiles |
		discordgo.PermissionEmbedLinks | discordgo.PermissionAddReactions | discordgo.PermissionVoiceConnect |
		discordgo.PermissionVoiceSpeak
	return "https://discord.com/oauth2/authorize?client_id=" + id + "&scope=bot%20applications.commands&permissions=" +
		strconv.FormatInt(need, 10)
}

// keep reconnects the Discord gateway with exponential backoff after disconnects until closed or fatally rejected.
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
			b.link.Log().Warn().Err(err).Msg("Failed to reopen Discord gateway")
		}
		// Close immediately if Close() was called while Open() was in flight.
		if b.closed.Load() {
			b.session.Close()
			return
		}
	}
}

// watch periodically checks gateway heartbeat acks, latency, and event silence, forcing a resume reconnect after repeated failures.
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
				b.link.Log().Info().Int("failed", failed).Msg("Discord gateway recovered")
			}
			failed = 0
			continue
		}
		failed++
		b.link.Log().Warn().Str("why", why).Int("failed", failed).Msg("Discord gateway health check failed")
		if failed < cfg.GetInt(discordconfig.CheckFailures) || b.closed.Load() {
			continue
		}
		failed = 0
		b.link.Log().Warn().Str("why", why).Msg("Reopening Discord gateway after failed health checks")
		// Close with ServiceRestart so discordgo resumes the session rather than invalidating it.
		if err := b.session.CloseWithCode(websocket.CloseServiceRestart); err != nil {
			b.link.Log().Debug().Err(err).Msg("Discord gateway did not close cleanly")
		}
	}
}

// unwell returns a reason string if the gateway appears unhealthy, or "" when healthy or not yet connected.
func (b *bot) unwell() string {
	cfg := b.link.Config
	b.session.RLock()
	open, acked, sent := b.session.DataReady, b.session.LastHeartbeatAck, b.session.LastHeartbeatSent
	b.session.RUnlock()
	if !open {
		return ""
	}
	if limit, waited := cfg.GetDuration(discordconfig.CheckAck), time.Since(acked); limit > 0 && waited > limit {
		return "Discord did not acknowledge a heartbeat for " + strs.Span(waited)
	}
	if limit, took := cfg.GetDuration(discordconfig.CheckLatency), acked.Sub(sent); limit > 0 && took > limit {
		return "Discord took " + strs.Span(took) + " to acknowledge a heartbeat"
	}
	if last := b.heard.Load(); last != 0 {
		if limit, quiet := cfg.GetDuration(discordconfig.CheckSilence), time.Since(time.Unix(0, last)); limit > 0 && quiet > limit {
			return "Discord sent no gateway events for " + strs.Span(quiet)
		}
	}
	return ""
}

// closeCode extracts the WebSocket close code from err, or returns 0.
func closeCode(err error) int {
	if closed, ok := errors.AsType[*websocket.CloseError](err); ok {
		return closed.Code
	}
	return 0
}

// refused reports whether err is a permanent Discord close code that should not be retried.
func refused(err error) bool {
	code := closeCode(err)
	return code == 4004 || code >= 4010 && code <= 4014
}

// explained translates a fatal Discord gateway error into an actionable user-facing error.
func explained(err error) error {
	said, code := err.Error(), closeCode(err)
	switch {
	case code == 4004 || code == 0 && strings.Contains(said, "4004"):
		return errors.New("Discord rejected the bot's token. Copy it again from your application's Bot page into Token in " +
			"/settings discord.")
	case code == 4014 || code == 0 && strings.Contains(said, "4014"):
		return errors.New("Discord rejected the bot's requested intents. Enable Message Content Intent on your application's Bot page " +
			"at discord.com/developers.")
	case code == 4010 || code == 4011:
		return errors.New("Discord reported that the bot is in too many servers for one connection. Create a separate bot for this profile.")
	case code == 4012:
		return errors.New("Discord no longer supports the gateway version used by icebath. Update icebath.")
	case code == 4013:
		return errors.New("Discord rejected the events requested by the bot. Update icebath.")
	}
	return fmt.Errorf("Discord could not be reached: %w", err)
}

// logsRouted guards the single assignment of discordgo's package logger, made before the first session is created.
var logsRouted sync.Once

// routeLogs sends discordgo warnings and errors through icebath's logger.
func routeLogs() {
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

// Identity returns the bot's own user identity on Discord.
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

// channel returns cached channel metadata or fetches it from Discord.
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

// place converts a Discord channel and guild ID into a gateway.Chat (DM, group DM, channel, or thread).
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

// target returns the Discord channel ID to post to (the thread ID when in a thread, otherwise the channel ID).
func target(place gateway.Chat) string {
	return strs.Filled(place.Thread, place.ID)
}

// person converts a Discord user and optional guild member into a gateway.Person, fetching DM roles from RoleServer if configured.
// fresh skips the role cache: a button press or slash command acts on what the person may do now, so a removed role is revoked at once.
func (b *bot) person(user *discordgo.User, member *discordgo.Member, direct, fresh bool) gateway.Person {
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
		person.Roles = b.rolesIn(server, user.ID, fresh)
	}
	return person
}

// rolesIn returns cached role names for a user in server, refreshing after rolesKept or at once when fresh is set.
func (b *bot) rolesIn(server, user string, fresh bool) []string {
	b.mu.Lock()
	known, ok := b.roles[user]
	b.mu.Unlock()
	if ok && !fresh && time.Since(known.at) < rolesKept {
		return known.roles
	}
	ctx, cancel := context.WithTimeout(b.link.Context(), 15*time.Second)
	defer cancel()
	member, err := b.session.GuildMember(server, user, discordgo.WithContext(ctx))
	// Do not cache lookup failures so the next message retries.
	if err != nil {
		return nil
	}
	roles := b.roleNames(server, member.Roles)
	b.mu.Lock()
	b.roles[user] = held{roles: roles, at: time.Now()}
	b.mu.Unlock()
	return roles
}

// Matches Discord user and role mentions in message text.
var called = lazyRegexp(`<@[!&]?(\d+)>`)

// deleted notifies the host that a user deleted a message, naming its author when known and ignoring messages deleted by this bot.
func (b *bot) deleted(channelID, guildID, id string) {
	if channelID == "" || id == "" || b.mine(id) {
		return
	}
	b.link.Receive(gateway.Message{ID: id, Chat: b.place(channelID, guildID), From: b.author(id), Withdrawn: true})
}

// remember records sent message IDs in FIFO order, evicting the oldest entries past postedKept.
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

// mine reports whether id was recently sent by this bot.
func (b *bot) mine(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.posted[id]
}

// Matches Discord channel mentions in message text.
var channelMark = lazyRegexp(`<#(\d+)>`)

// continued reports whether a message from another bot arrives inside the window its recent mention of this one opened, so the chunks
// of a long handoff stay addressed, reply pings among them. A mention that admits the message, named, opens a window as long as the
// host's batch delay, and each chunk inside the window re-arms it, since Discord paces a bot's sends at about one per second. With
// batching off there is no window.
func (b *bot) continued(key string, at time.Time, named bool) bool {
	window := b.tagWindow()
	if window <= 0 {
		return false
	}
	if at.IsZero() {
		at = time.Now()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.tagged == nil {
		b.tagged = map[string]time.Time{}
	}
	// Prune expired entries once the map grows large.
	if len(b.tagged) > taggedKept {
		for other, until := range b.tagged {
			if time.Since(until) > window {
				delete(b.tagged, other)
			}
		}
	}
	until, open := b.tagged[key]
	inside := open && !at.After(until)
	if named || inside {
		b.tagged[key] = at.Add(window)
	}
	return inside
}

// started reports whether place is a thread created by this bot.
func (b *bot) started(place gateway.Chat) bool {
	if place.Thread == "" {
		return false
	}
	thread, err := b.session.State.Channel(place.Thread)
	return err == nil && thread.OwnerID != "" && thread.OwnerID == b.self()
}

// free reports whether place matches the configured free-chat list where mentions are not required.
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

// ownRole reports whether role belongs to the bot as its managed role or when role metadata is unavailable.
func (b *bot) ownRole(guild, role string) bool {
	member, err := b.session.State.Member(guild, b.self())
	if err != nil || !slices.Contains(member.Roles, role) {
		return false
	}
	known, err := b.session.State.Role(guild, role)
	return err != nil || known.Managed
}

// roleNames returns role IDs appended with their resolved display names so access rules can match either.
func (b *bot) roleNames(guild string, roles []string) []string {
	out := slices.Clone(roles)
	for _, id := range roles {
		if role, err := b.session.State.Role(guild, id); err == nil && role.Name != "" && !slices.Contains(out, role.Name) {
			out = append(out, role.Name)
		}
	}
	return out
}

// written resolves Discord user, role, and channel mentions in m.Content to readable names and strips mentions of this bot.
func (b *bot) written(m *discordgo.Message) string {
	self, calls, marks := b.self(), called(), channelMark()
	text := calls.ReplaceAllStringFunc(m.Content, func(mention string) string {
		id := calls.FindStringSubmatch(mention)[1]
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
	text = marks.ReplaceAllStringFunc(text, func(mark string) string {
		if channel, err := b.session.State.Channel(marks.FindStringSubmatch(mark)[1]); err == nil && channel.Name != "" {
			return "#" + channel.Name
		}
		return mark
	})
	return strings.TrimSpace(text)
}

// carried extracts attachments and stickers from m, noting oversized attachments as text lines.
func (b *bot) carried(m *discordgo.Message) ([]gateway.File, []string) {
	var files []gateway.File
	var lines []string
	limit := int64(b.link.Config.GetInt(discordconfig.MaxAttachment))
	for _, a := range m.Attachments {
		if limit > 0 && int64(a.Size) > limit {
			lines = append(lines, fmt.Sprintf("[%s was omitted: size is %s, exceeding Discord's attachment limit here.]", a.Filename,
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
			lines = append(lines, "[sticker: "+sticker.Name+"]")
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

// arrived converts a Discord message into a gateway.Message and forwards it to the host.
func (b *bot) arrived(m *discordgo.Message, edited bool) {
	if out, ok := b.message(m, edited); ok {
		b.link.Receive(out)
	}
}

// message builds a gateway.Message from m, returning false for own messages, system messages, or empty payloads.
// Forwarded snapshots and replied-to attachments are included. Replies from another bot do not count as mentions unless this bot is explicitly mentioned.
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
	from := b.person(m.Author, m.Member, place.Kind == gateway.Direct, false)
	from.Roles = b.roleNames(m.GuildID, from.Roles)
	robot := automated(m)
	from.Bot = robot
	// Another bot addresses this one by typing its mention; a reply ping alone counts only when inline mentions are not required.
	pings := !robot || !b.link.Config.GetBool(discordconfig.BotsInline)
	out := gateway.Message{ID: m.ID, Chat: place, From: from, Time: m.Timestamp, Mentioned: place.Kind == gateway.Direct, Edited: edited}
	typed := strings.Contains(m.Content, "<@"+self+">") || strings.Contains(m.Content, "<@!"+self+">")
	for _, user := range m.Mentions {
		switch {
		case user.ID == self:
			out.Mentioned = out.Mentioned || pings || typed
		case user.Bot:
			out.Others = true
		}
	}
	// Count explicit @bot syntax or managed bot-role mentions even if discordgo did not populate Mentions.
	out.Mentioned = out.Mentioned || typed
	for _, role := range m.MentionRoles {
		out.Mentioned = out.Mentioned || b.ownRole(m.GuildID, role)
	}
	if reply := m.ReferencedMessage; reply != nil && reply.Author != nil {
		out.Reply = &gateway.Quote{ID: reply.ID, From: b.person(reply.Author, nil, false, false), Text: b.written(reply),
			Own: reply.Author.ID == self}
		out.Mentioned = out.Mentioned || out.Reply.Own && pings
	}
	continuing := false
	if robot && !edited {
		// Only a mention that admits the message opens a window: a reply ping alone, which Discord also lists among the mentions, does
		// not when inline mentions are required.
		named := typed || pings && slices.ContainsFunc(m.Mentions, func(user *discordgo.User) bool { return user.ID == self })
		continuing = b.continued(m.ChannelID+":"+m.Author.ID, m.Timestamp, named)
		out.Mentioned = out.Mentioned || continuing
	}
	// A bot message without a typed mention, outside a mention's follow-up window, is dropped when inline mentions are required.
	if robot && !pings && !typed && !continuing {
		return gateway.Message{}, false
	}
	// Mark as joined when the bot created the thread so thread replies can proceed without @mentions.
	out.Joined = b.started(place)
	// Ignore messages mentioning other users unless inside a DM, bot-started thread, or free chat.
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
	b.wrote(m.ID, from)
	return out, out.Text != "" || len(out.Files) > 0
}

// pressed handles button clicks and select menu choices, deferring the Discord interaction within 3 seconds before forwarding to the host.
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
	data := i.MessageComponentData()
	// A one-time code card answers with a modal, which must be the interaction's first response.
	if b.vaultPressed(i, data.CustomID) {
		return
	}
	ctx, cancel := context.WithTimeout(b.link.Context(), pressWait)
	err := b.session.InteractionRespond(i, &discordgo.InteractionResponse{Type: discordgo.InteractionResponseDeferredMessageUpdate},
		discordgo.WithContext(ctx))
	cancel()
	if err != nil {
		b.link.Log().Warn().Err(err).Msg("Failed to acknowledge button interaction in time")
		return
	}
	b.mu.Lock()
	b.presses[i.ID] = i
	b.mu.Unlock()
	// Discord interaction tokens remain valid for 15 minutes.
	time.AfterFunc(15*time.Minute, func() {
		b.mu.Lock()
		delete(b.presses, i.ID)
		b.mu.Unlock()
	})
	chosen := data.CustomID
	if len(data.Values) > 0 {
		chosen = data.Values[0]
	}
	chosen = b.uncarried(chosen)
	if note := b.refusal(user, i.Message.ID, chosen); note != "" {
		b.mu.Lock()
		delete(b.presses, i.ID)
		b.mu.Unlock()
		ctx, cancel := context.WithTimeout(b.link.Context(), callLimit)
		b.refuse(ctx, i, note)
		cancel()
		return
	}
	place := b.place(i.ChannelID, i.GuildID)
	from := b.person(user, member, place.Kind == gateway.Direct, true)
	from.Roles = b.roleNames(i.GuildID, from.Roles)
	b.link.Receive(gateway.Message{ID: i.ID, Chat: place, From: from,
		Press: &gateway.Press{Data: chosen, Message: i.Message.ID, Token: i.ID}})
}

// reacted forwards user reaction add and remove events to the host, ignoring the bot's own reactions.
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
			who = b.person(user, nil, true, false)
		}
		cancel()
	}
	b.link.Receive(gateway.Message{Chat: place, From: who, Reaction: &gateway.Reaction{Message: r.MessageID, Emoji: emoji,
		Removed: removed}})
}

// Acknowledge sends ephemeral follow-up messages for a previously deferred component interaction.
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

// rejection returns the Discord API error code from err, or 0 for non-REST errors.
func rejection(err error) int {
	if refused, ok := errors.AsType[*discordgo.RESTError](err); ok && refused.Message != nil {
		return refused.Message.Code
	}
	return 0
}

// lost marks Discord refusals proving the bot lost a channel or person for good: the channel, server or user no longer exists, the bot
// has no access to the channel, or the person takes no messages from it.
var lost = []int{10003, 10004, 10013, 50001, 50007}

// settledIn is settled for a send to place: a refusal proving the bot lost the channel itself is marked gone, so scheduled deliveries
// stop trying it. Missing permissions count when the message carries no files, since only then is posting itself refused. A refusal
// inside a thread loses only that thread.
func settledIn(place gateway.Chat, files bool, err error) error {
	if refused, ok := errors.AsType[*discordgo.RESTError](err); ok && place.Thread == "" && refused.Message != nil &&
		(slices.Contains(lost, refused.Message.Code) || refused.Message.Code == 50013 && !files) {
		return gateway.RefuseGone(fmt.Errorf("Discord rejected the request: %s", refused.Message.Message))
	}
	return settled(err)
}

// settled wraps permanent Discord API errors with gateway.Refuse so the host does not retry them.
func settled(err error) error {
	if refused, ok := errors.AsType[*discordgo.RESTError](err); ok && refused.Message != nil && slices.Contains(final, refused.Message.Code) {
		return gateway.Refuse(fmt.Errorf("Discord rejected the request: %s", refused.Message.Message))
	}
	return err
}

// components converts button rows into Discord action rows, reflowing into 5x5 grids and truncating long labels.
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

// styled maps gateway button styles to Discord button styles.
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

// menus converts gateway list choices into Discord select menu action rows of up to 25 options each.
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

// rows combines select menus and button rows up to Discord's 5-row limit.
func (b *bot) rows(out gateway.Outgoing) []discordgo.MessageComponent {
	rows := append(b.menus(out.List), components(b.carry(out.Buttons))...)
	return rows[:min(len(rows), mostRows)]
}

// pinged replaces display mention text with Discord user mentions (<@id>), skipping word prefixes and reverting if the text exceeds messageLimit.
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

// carry replaces button payloads exceeding carryLimit with cached short hashes.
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

// word returns a deterministic short token for data and caches the mapping up to carriedMax entries.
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

// uncarried resolves a cached short token back to its original button payload.
func (b *bot) uncarried(data string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if whole, ok := b.words[data]; ok {
		return whole
	}
	return data
}

// Send posts text, components, and attachments to a Discord channel or thread, handling voice notes, multi-message file splits, and forum threads.
func (b *bot) Send(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	out.Text = pinged(out.Text, out.Mentions)
	// A picker posted in answer to a command or message takes answers from its opener and admins only.
	asked := out.Reply
	// Send ephemeral replies for active slash commands before falling back to channel messages.
	if out.Private {
		if sent, done, err := b.privately(ctx, out); done {
			return sent, err
		}
	}
	if b.command(out.Reply) {
		out.Reply = ""
	}
	// Discord allows at most 10 files per message. Split extra files into follow-up messages.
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
	// An approval prompt mentions the allowed users when approval mentions are on: inside the card when it has room, otherwise in a
	// line of its own posted just before it, so the command shown on the card is never cut.
	ping, inline := b.approvalPing(out), false
	if len(ping) > 0 {
		line := pings(ping)
		if inline = utf8.RuneCountInString(line)+1+utf8.RuneCountInString(out.Text) <= messageLimit; inline {
			out.Text = line + "\n" + out.Text
		} else if posted, err := b.session.ChannelMessageSendComplex(target(place), &discordgo.MessageSend{Content: line,
			AllowedMentions: &discordgo.MessageAllowedMentions{Users: ping}}, discordgo.WithContext(ctx)); err != nil {
			b.link.Log().Debug().Err(err).Msg("Could not mention the allowed users for an approval prompt")
		} else {
			b.remember(posted.ID)
			b.quieted(posted.ID)
		}
	}
	send := &discordgo.MessageSend{Content: out.Text, Components: b.rows(out), AllowedMentions: b.mentions()}
	if inline {
		send.AllowedMentions = &discordgo.MessageAllowedMentions{Users: ping}
	}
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
			return gateway.Sent{}, gateway.Refuse(fmt.Errorf("%s exceeds the %s upload limit for this Discord channel.", name,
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
	// Forum and media channels require opening a new post using the first heading/line as the title.
	if channel, _ := b.channel(place.ID); place.Thread == "" && channel != nil && (channel.Type == discordgo.ChannelTypeGuildForum ||
		channel.Type == discordgo.ChannelTypeGuildMedia) {
		title := strs.Fit(strs.Filled(heading(out.Text), "New post"), threadName, "...")
		send.Reference = nil
		post, err := b.session.ForumThreadStartComplex(place.ID, &discordgo.ThreadStart{Name: title, AutoArchiveDuration: 1440}, send,
			discordgo.WithContext(ctx))
		if err != nil {
			return gateway.Sent{}, settledIn(place, len(send.Files) > 0, err)
		}
		b.session.State.ChannelAdd(post)
		// The starter message shares the forum thread ID.
		b.remember(post.ID)
		b.showing(post.ID, out)
		if statusLike(out) {
			b.quieted(post.ID)
		}
		b.answers(post.ID, post.ID, out)
		return gateway.Sent{IDs: []string{post.ID}, Thread: post.ID}, nil
	}
	posted, err := b.session.ChannelMessageSendComplex(target(place), send, discordgo.WithContext(ctx))
	// Retry without MessageReference if Discord rejects replying to an unreplyable message (such as a system message).
	if refused, ok := errors.AsType[*discordgo.RESTError](err); ok && send.Reference != nil && len(send.Files) == 0 && refused.Message != nil &&
		refused.Message.Code == 50035 && strings.Contains(strings.ToLower(string(refused.ResponseBody)), "reference") {
		send.Reference = nil
		posted, err = b.session.ChannelMessageSendComplex(target(place), send, discordgo.WithContext(ctx))
	}
	if err != nil {
		return gateway.Sent{}, settledIn(place, len(send.Files) > 0, err)
	}
	b.remember(posted.ID)
	b.answers(posted.ID, target(place), out)
	b.showing(posted.ID, out)
	if statusLike(out) {
		b.quieted(posted.ID)
	}
	if len(out.Buttons) > 0 || len(out.List) > 0 {
		b.opened(posted.ID, asked, out.Asker)
	}
	return gateway.Sent{IDs: []string{posted.ID}}, nil
}

// heading extracts the first non-empty line for a forum post title, preferring normal lines over "-#" subtext.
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

// mentions builds AllowedMentions from the profile configuration.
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

// uploadLimit returns the maximum attachment size for the guild's boost tier: 50 MiB at tier 2, 100 MiB at tier 3, and 10 MiB without
// boosts, at tier 1, for an unknown tier and outside a server.
func (b *bot) uploadLimit(place gateway.Chat) int64 {
	if guild, err := b.session.State.Guild(place.Scope); err == nil {
		switch guild.PremiumTier {
		case discordgo.PremiumTier2:
			return 50 << 20
		case discordgo.PremiumTier3:
			return 100 << 20
		}
	}
	return 10 << 20
}

// Edit updates a previously sent message or ephemeral command reply.
func (b *bot) Edit(ctx context.Context, place gateway.Chat, id string, out gateway.Outgoing) error {
	out.Text = pinged(out.Text, out.Mentions)
	if command := b.answering(id); command != nil {
		return b.editPrivate(ctx, command, id, out)
	}
	if b.unchanged(id, out) {
		return nil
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
	if _, err := b.session.ChannelMessageEditComplex(edit, discordgo.WithContext(ctx)); err != nil {
		return settled(err)
	}
	b.showing(id, out)
	if out.Role == gateway.Answer || out.Role == gateway.Interim {
		b.spoke(id)
	}
	return nil
}

// Delete removes a previously sent message or ephemeral command reply.
func (b *bot) Delete(ctx context.Context, place gateway.Chat, id string) error {
	if command := b.answering(id); command != nil {
		err := b.session.FollowupMessageDelete(command, id, discordgo.WithContext(ctx))
		if slices.Contains(expired, rejection(err)) {
			return gateway.Refuse(fmt.Errorf("Discord no longer allows deleting this command response: %w", err))
		}
		return settled(err)
	}
	b.ungrow(id)
	return settled(b.session.ChannelMessageDelete(target(place), id, discordgo.WithContext(ctx)))
}

// Typing triggers the Discord typing indicator for 10 seconds.
func (b *bot) Typing(ctx context.Context, place gateway.Chat) error {
	return b.session.ChannelTyping(target(place), discordgo.WithContext(ctx))
}

// marked returns the channel ID containing message id (the parent channel when targeting a thread's starter message).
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

// Pin pins a message in its channel (requires Manage Messages permission).
func (b *bot) Pin(ctx context.Context, place gateway.Chat, id string) error {
	return settled(b.session.ChannelMessagePin(marked(place, id), id, discordgo.WithContext(ctx)))
}

func (b *bot) Unpin(ctx context.Context, place gateway.Chat, id string) error {
	return settled(b.session.ChannelMessageUnpin(marked(place, id), id, discordgo.WithContext(ctx)))
}

// Thread creates or returns a thread in place, falling back to a carrier message and one retry on transient Discord failures.
func (b *bot) Thread(ctx context.Context, place gateway.Chat, under, name string) (gateway.Chat, error) {
	title := strs.Fit(strs.Filled(strs.Line(name), "New thread"), threadName, "...")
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
		// Message already has a thread matching the starter message ID.
		if code == 160004 && under != "" {
			if existing, missing := b.channel(under); missing == nil && existing.IsThread() {
				thread, err = existing, nil
				break
			}
		}
		// Permission errors cannot be resolved by retrying or fallback messages.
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

// Describe fetches channel metadata from Discord and converts it to a gateway.Chat.
func (b *bot) Describe(ctx context.Context, id string) (gateway.Chat, error) {
	channel, err := b.session.Channel(id, discordgo.WithContext(ctx))
	if err != nil {
		return gateway.Chat{}, settled(err)
	}
	b.session.State.ChannelAdd(channel)
	return b.place(channel.ID, channel.GuildID), nil
}

// Chats lists all writable channels across guilds the bot belongs to.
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
			// Continue listing other guilds and only return an error if every guild fails.
			failed = settled(err)
			continue
		}
		for _, channel := range channels {
			// A channel the bot cannot see is listed as a placeholder that can never be read or sent to (missed.go cloaked).
			if cloaked(channel) {
				continue
			}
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

// authored reports whether m is a user or reply message rather than a Discord system message.
func authored(m *discordgo.Message) bool {
	return m.Author != nil && (m.Type == discordgo.MessageTypeDefault || m.Type == discordgo.MessageTypeReply)
}

// History fetches up to limit recent messages in place, returning them oldest first with resolved mentions, attachments, and roles.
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
	self, noise := b.self(), b.noise()
	out := make([]gateway.Message, 0, len(found))
	for i := len(found) - 1; i >= 0; i-- {
		m := found[i]
		if !authored(m) || noise[m.ID] {
			continue
		}
		person := b.person(m.Author, m.Member, false, false)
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

// Confidential reports that a direct chat here reaches only the person in it (a DM channel with one person; group DMs arrive as group chats), so /login may post a sign-in link and code
// there.
func (b *bot) Confidential(chat gateway.Chat) bool { return chat.Kind == gateway.Direct }

// Pointer returns the channel mention Discord renders as a link to thread, so a notice can point at a thread the bot opened.
func (b *bot) Pointer(thread gateway.Chat) string {
	if thread.Thread == "" {
		return ""
	}
	return "<#" + thread.Thread + ">"
}
