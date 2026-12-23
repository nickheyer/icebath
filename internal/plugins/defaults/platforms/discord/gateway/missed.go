package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	discordconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/discord/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Discord snowflake epoch in Unix milliseconds.
const discordEpoch = 1420070400000

// Catch-up timing, retention, and reply-scan limits.
const (
	readyWait   = 10 * time.Second
	claimed     = 10 * time.Minute
	keptFor     = 30 * 24 * time.Hour
	bookEvery   = 10 * time.Second
	answersRead = 25
)

// Maximum tracked streaming messages before clearing the map.
const growingKept = 1024

// Matches automated offline notices posted by external proxies that do not count as bot replies.
var downNotice = lazyRegexp(`\b(?:icebath|the agent|agent|the gateway|gateway)\s+` +
	`(?:is|was|appears to be|is currently|was currently)\s+(?:down|offline|unavailable|not running)\b`)

// ledger stores persistent missed-message catch-up state per bot user.
type ledger struct {
	// Highest message ID seen per channel, used as the lower bound for catch-up scans.
	Seen map[string]seen `json:"seen"`
	// Messages forwarded by catch-up, keyed by message ID.
	Handed map[string]*handed `json:"handed"`
	// IDs of the bot's status messages (progress lines and notices), oldest first, which history read for context skips (noise.go).
	Status []string `json:"status,omitempty"`
}

// seen records the latest message ID seen in a channel and whether it is a DM.
type seen struct {
	Last   string `json:"last"`
	Direct bool   `json:"direct,omitempty"`
}

// Catch-up message delivery attempts and reply status.
type handed struct {
	Channel  string    `json:"channel"`
	Tries    int       `json:"tries"`
	At       time.Time `json:"at"`
	Answered bool      `json:"answered,omitempty"`
}

// stamped returns the creation timestamp encoded in a Discord snowflake ID.
func stamped(id string) time.Time {
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.UnixMilli(int64(n>>22) + discordEpoch)
}

// snowflake returns the highest possible Discord snowflake ID for timestamp at.
func snowflake(at time.Time) string {
	return strconv.FormatUint(uint64(at.UnixMilli()-discordEpoch)<<22|(1<<22-1), 10)
}

// past reports whether id is newer than other (any valid ID is newer than an empty or invalid ID).
func past(id, other string) bool {
	a, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return false
	}
	b, err := strconv.ParseUint(other, 10, 64)
	return err != nil || a > b
}

// numeric reports whether text parses as an unsigned Discord snowflake ID.
func numeric(text string) bool {
	_, err := strconv.ParseUint(text, 10, 64)
	return err == nil
}

// byID compares two Discord snowflake IDs chronologically.
func byID(a, b string) int {
	x, _ := strconv.ParseUint(a, 10, 64)
	y, _ := strconv.ParseUint(b, 10, 64)
	return cmp.Compare(x, y)
}

// bookPath returns the ledger file path for the current bot user, or "" if unknown.
func (b *bot) bookPath() string {
	if self := b.self(); self != "" {
		return filepath.Join(b.link.Folder(), "missed-"+self+".json")
	}
	return ""
}

// kept loads and returns the catch-up ledger (caller must hold b.mu).
func (b *bot) kept() *ledger {
	if b.book != nil {
		return b.book
	}
	path := b.bookPath()
	if path == "" {
		return nil
	}
	book := &ledger{}
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, book); err != nil {
			b.link.Log().Warn().Err(err).Msg("Failed to parse saved Discord catch-up state, resetting ledger")
			book = &ledger{}
		}
	}
	if book.Seen == nil {
		book.Seen = map[string]seen{}
	}
	if book.Handed == nil {
		book.Handed = map[string]*handed{}
	}
	b.book = book
	return book
}

// saw updates the highest seen message ID for channel when missed-message catch-up is enabled.
func (b *bot) saw(channel, guild, id string) {
	if channel == "" || id == "" || !b.link.Config.GetBool(discordconfig.Missed) {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	book := b.kept()
	if book == nil {
		return
	}
	if mark := book.Seen[channel]; past(id, mark.Last) {
		book.Seen[channel] = seen{Last: id, Direct: guild == ""}
		b.touched()
	}
}

// touched marks the ledger dirty and wakes the background writer (caller must hold b.mu).
func (b *bot) touched() {
	b.changed = true
	select {
	case b.booked <- struct{}{}:
	default:
	}
}

// answered marks a catch-up message ID as replied so future catch-ups skip it.
func (b *bot) answered(id string) {
	if id == "" || !b.link.Config.GetBool(discordconfig.Missed) {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if book := b.kept(); book != nil {
		if record := book.Handed[id]; record != nil && !record.Answered {
			record.Answered = true
			b.touched()
		}
	}
}

// answeredIn marks pending catch-up messages in channel (including thread starter messages) as answered.
func (b *bot) answeredIn(channel string) {
	if channel == "" || !b.link.Config.GetBool(discordconfig.Missed) {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	book := b.kept()
	if book == nil {
		return
	}
	for id, record := range book.Handed {
		if !record.Answered && (record.Channel == channel || id == channel) {
			record.Answered = true
			b.touched()
		}
	}
}

// growth tracks an in-progress streaming reply until it settles.
type growth struct {
	channel, reply, role string
}

// answers records that a sent message answered out.Reply, deferring completion for streaming messages until Settle.
func (b *bot) answers(id, channel string, out gateway.Outgoing) {
	if id == "" || !b.link.Config.GetBool(discordconfig.Missed) {
		return
	}
	if !out.Growing {
		b.answered(out.Reply)
		if out.Role == gateway.Answer {
			b.answeredIn(channel)
		}
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.growing == nil || len(b.growing) >= growingKept {
		b.growing = map[string]growth{}
	}
	b.growing[id] = growth{channel: channel, reply: out.Reply, role: out.Role}
}

// regrow updates the role of a streaming message on edit.
func (b *bot) regrow(id, role string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if grown, ok := b.growing[id]; ok {
		grown.role = role
		b.growing[id] = grown
	}
}

// ungrow removes tracking for a deleted streaming message.
func (b *bot) ungrow(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.growing, id)
}

// Settle marks a finished streaming message as answered once it reaches the Answer role.
func (b *bot) Settle(_ context.Context, _ gateway.Chat, id string) error {
	b.mu.Lock()
	grown, ok := b.growing[id]
	delete(b.growing, id)
	b.mu.Unlock()
	if ok && grown.role == gateway.Answer {
		b.answered(grown.reply)
		b.answeredIn(grown.channel)
	}
	return nil
}

// handedOn increments the delivery attempt count for a message forwarded by catch-up.
func (b *bot) handedOn(m *discordgo.Message) {
	b.mu.Lock()
	defer b.mu.Unlock()
	book := b.kept()
	if book == nil {
		return
	}
	record := book.Handed[m.ID]
	if record == nil {
		record = &handed{Channel: m.ChannelID}
		book.Handed[m.ID] = record
	}
	record.Tries++
	record.At = time.Now()
	b.touched()
}

// keepBook flushes dirty ledger state to disk after a debounce interval until the connection closes.
func (b *bot) keepBook(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-b.booked:
		}
		// Coalesce rapid updates before writing to disk.
		gather := time.NewTimer(bookEvery)
		select {
		case <-ctx.Done():
			gather.Stop()
			return
		case <-gather.C:
		}
		b.write()
	}
}

// write prunes expired ledger entries and persists changes to disk under b.writing.
func (b *bot) write() {
	b.writing.Lock()
	defer b.writing.Unlock()
	b.mu.Lock()
	book, path := b.book, b.bookPath()
	if book == nil || !b.changed || path == "" {
		b.mu.Unlock()
		return
	}
	cutoff := time.Now().Add(-keptFor)
	for channel, mark := range book.Seen {
		if stamped(mark.Last).Before(cutoff) {
			delete(book.Seen, channel)
		}
	}
	for id, record := range book.Handed {
		if record.At.Before(cutoff) {
			delete(book.Handed, id)
		}
	}
	data, err := json.Marshal(book)
	b.changed = false
	b.mu.Unlock()
	if err == nil {
		err = fsx.Write(path, data, 0o600)
	}
	if err != nil {
		b.link.Log().Warn().Err(err).Msg("Failed to write Discord catch-up state")
	}
}

// ready starts missed-message catch-up after tracking unavailable guilds from Ready.
func (b *bot) ready(r *discordgo.Ready) {
	if r == nil || !b.link.Config.GetBool(discordconfig.Missed) {
		return
	}
	pending := map[string]bool{}
	for _, guild := range r.Guilds {
		if guild != nil && guild.Unavailable {
			pending[guild.ID] = true
		}
	}
	streamed := make(chan struct{})
	if len(pending) == 0 {
		close(streamed)
	}
	b.mu.Lock()
	b.pending, b.streamed = pending, streamed
	b.mu.Unlock()
	go b.catchUp(b.link.Context())
}

// told removes guild from the pending unavailable-guild set, and wakes catch-up once every guild has streamed in.
func (b *bot) told(guild string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.pending, guild)
	if len(b.pending) == 0 && b.streamed != nil {
		select {
		case <-b.streamed:
		default:
			close(b.streamed)
		}
	}
}

// catchUp replays unseen and unanswered messages sent while the bot was offline.
// It waits briefly for unavailable guilds, fetches missed history in round-robin order across channels, skips already-replied messages,
// and forwards up to MissedReplies addressed messages.
func (b *bot) catchUp(ctx context.Context) {
	if !b.catching.CompareAndSwap(false, true) {
		return
	}
	defer b.catching.Store(false)
	b.mu.Lock()
	streamed := b.streamed
	b.mu.Unlock()
	if streamed != nil {
		timer := time.NewTimer(readyWait)
		select {
		case <-streamed:
		case <-timer.C:
		case <-ctx.Done():
		}
		timer.Stop()
	}
	if ctx.Err() != nil {
		return
	}
	cfg := b.link.Config
	since := time.Now().Add(-cfg.GetDuration(discordconfig.MissedWindow))
	read := cfg.GetInt(discordconfig.MissedRead)
	most := cfg.GetInt(discordconfig.MissedReplies)
	tries := cfg.GetInt(discordconfig.MissedTries)
	mention := cfg.GetBool(accessconfig.Of(discordconfig.Key, accessconfig.RequireMention))
	found := append(b.unanswered(ctx, since, tries), b.unseen(ctx, since, read)...)
	self, passed, called := b.self(), 0, 0
	members := map[string]*discordgo.Member{}
	for _, m := range found {
		if ctx.Err() != nil || called >= most {
			break
		}
		b.saw(m.ChannelID, m.GuildID, m.ID)
		if m.Author == nil || m.Author.ID == self || !authored(m) {
			continue
		}
		// Channel history responses omit Member. A recovered message acts on what its author may do now, so the member is fetched
		// fresh (once per author per catch-up) and a role removed while the bot was away is revoked; a failed fetch leaves no roles,
		// which fails closed for role rules.
		if m.Member == nil && m.GuildID != "" {
			key := m.GuildID + ":" + m.Author.ID
			member, known := members[key]
			if !known {
				if fetched, err := b.session.GuildMember(m.GuildID, m.Author.ID, discordgo.WithContext(ctx)); err == nil {
					fetched.GuildID = m.GuildID
					b.session.State.MemberAdd(fetched)
					member = fetched
				}
				members[key] = member
			}
			m.Member = member
		}
		out, ok := b.message(m, false)
		if !ok {
			continue
		}
		// Forward unaddressed channel messages as ambient context, and skip addressed messages if already replied.
		addressed := out.Mentioned || out.Chat.Kind == gateway.Direct || !mention || b.free(out.Chat) || b.started(out.Chat)
		if addressed && b.replied(ctx, m) {
			b.answered(m.ID)
			continue
		}
		b.link.Receive(out)
		passed++
		if addressed {
			b.handedOn(m)
			called++
		}
	}
	b.write()
	if len(found) > 0 {
		b.link.Log().Info().Int("read", len(found)).Int("handed", passed).Int("answered", called).
			Msg("Completed Discord offline message catch-up")
	}
}

// unanswered returns previously forwarded catch-up messages that still have no reply and remain eligible for retry.
func (b *bot) unanswered(ctx context.Context, since time.Time, tries int) []*discordgo.Message {
	type due struct {
		channel, id string
	}
	var dues []due
	b.mu.Lock()
	if book := b.kept(); book != nil {
		for id, record := range book.Handed {
			if !record.Answered && record.Tries < tries && time.Since(record.At) >= claimed && stamped(id).After(since) {
				dues = append(dues, due{record.Channel, id})
			}
		}
	}
	b.mu.Unlock()
	slices.SortFunc(dues, func(x, y due) int { return byID(x.id, y.id) })
	var out []*discordgo.Message
	for _, each := range dues {
		m, err := b.session.ChannelMessage(each.channel, each.id, discordgo.WithContext(ctx))
		if err != nil {
			// Skip deleted messages or inaccessible channels.
			b.link.Log().Debug().Str("channel", each.channel).Err(err).Msg("Failed to re-fetch missed Discord message")
			continue
		}
		if channel, err := b.channel(each.channel); err == nil && m.GuildID == "" {
			m.GuildID = channel.GuildID
		}
		out = append(out, m)
	}
	return out
}

// unseen collects unseen messages across catch-up channels, threads, and DMs in round-robin order up to most messages.
func (b *bot) unseen(ctx context.Context, since time.Time, most int) []*discordgo.Message {
	var lists [][]*discordgo.Message
	for _, channel := range b.catchable() {
		for _, place := range b.threads(ctx, channel, since) {
			if ctx.Err() != nil {
				return nil
			}
			if found := b.after(ctx, place, since, most); len(found) > 0 {
				lists = append(lists, found)
			}
		}
	}
	var out []*discordgo.Message
	for turn := 0; len(out) < most; turn++ {
		took := false
		for _, found := range lists {
			if turn < len(found) && len(out) < most {
				out, took = append(out, found[turn]), true
			}
		}
		if !took {
			break
		}
	}
	return out
}

// catchable returns configured catch-up channels (or allowed/free chats by default) plus known DM channels, sorted by ID.
func (b *bot) catchable() []*discordgo.Channel {
	cfg := b.link.Config
	named := cfg.GetStringSlice(discordconfig.MissedChannels)
	if len(named) == 0 {
		named = slices.Concat(cfg.GetStringSlice(accessconfig.Of(discordconfig.Key, accessconfig.AllowedChats)),
			cfg.GetStringSlice(accessconfig.Of(discordconfig.Key, accessconfig.FreeChats)))
	}
	all := b.serverChannels()
	var out []*discordgo.Channel
	add := func(channel *discordgo.Channel) {
		if channel != nil && !slices.ContainsFunc(out, func(known *discordgo.Channel) bool { return known.ID == channel.ID }) {
			out = append(out, channel)
		}
	}
	for _, name := range named {
		switch name = strings.TrimSpace(name); {
		case name == "*":
			for _, channel := range all {
				add(channel)
			}
		case name == "":
		case numeric(name):
			if channel, err := b.channel(name); err == nil {
				copied := *channel
				add(&copied)
			} else {
				b.link.Log().Debug().Str("channel", name).Err(err).Msg("Failed to load Discord catch-up channel")
			}
		default:
			for _, channel := range all {
				if strings.EqualFold(channel.Name, strings.TrimPrefix(name, "#")) {
					add(channel)
				}
			}
		}
	}
	b.mu.Lock()
	var direct []string
	if book := b.kept(); book != nil {
		for id, mark := range book.Seen {
			if mark.Direct {
				direct = append(direct, id)
			}
		}
	}
	b.mu.Unlock()
	for _, id := range direct {
		if channel, err := b.channel(id); err == nil {
			copied := *channel
			add(&copied)
		}
	}
	slices.SortFunc(out, func(x, y *discordgo.Channel) int { return byID(x.ID, y.ID) })
	return out
}

// Channels the bot cannot see arrive with this flag set and this name in place of their own; reading or sending there always fails.
const (
	cloakedFlag = discordgo.ChannelFlags(1 << 17)
	cloakedName = "___hidden___"
)

// cloaked reports whether channel is a placeholder for a channel the bot cannot see, judged by its flag first and its name otherwise.
func cloaked(channel *discordgo.Channel) bool {
	return channel.Flags&cloakedFlag != 0 || channel.Name == cloakedName
}

// serverChannels returns shallow copies of message-capable channels across all cached guilds, leaving out channels the bot cannot see.
func (b *bot) serverChannels() []*discordgo.Channel {
	b.session.State.RLock()
	defer b.session.State.RUnlock()
	var out []*discordgo.Channel
	for _, guild := range b.session.State.Guilds {
		for _, channel := range guild.Channels {
			if cloaked(channel) {
				continue
			}
			switch channel.Type {
			case discordgo.ChannelTypeGuildText, discordgo.ChannelTypeGuildNews, discordgo.ChannelTypeGuildForum,
				discordgo.ChannelTypeGuildMedia:
				copied := *channel
				out = append(out, &copied)
			}
		}
	}
	return out
}

// threads returns channel (unless forum/media) plus active and recently archived threads under it.
func (b *bot) threads(ctx context.Context, channel *discordgo.Channel, since time.Time) []*discordgo.Channel {
	var out []*discordgo.Channel
	if channel.Type != discordgo.ChannelTypeGuildForum && channel.Type != discordgo.ChannelTypeGuildMedia {
		out = append(out, channel)
	}
	if channel.GuildID == "" || channel.IsThread() {
		return out
	}
	if guild, err := b.session.State.Guild(channel.GuildID); err == nil {
		b.session.State.RLock()
		for _, thread := range guild.Threads {
			if thread.ParentID == channel.ID {
				copied := *thread
				out = append(out, &copied)
			}
		}
		b.session.State.RUnlock()
	}
	var before *time.Time
	for ctx.Err() == nil {
		page, err := b.session.ThreadsArchived(channel.ID, before, 100, discordgo.WithContext(ctx))
		if err != nil {
			b.link.Log().Debug().Str("channel", channel.ID).Err(err).Msg("Failed to list archived Discord threads")
			break
		}
		for _, thread := range page.Threads {
			if thread.ThreadMetadata != nil && thread.ThreadMetadata.ArchiveTimestamp.Before(since) {
				return out
			}
			out = append(out, thread)
		}
		if !page.HasMore || len(page.Threads) == 0 {
			break
		}
		last := page.Threads[len(page.Threads)-1]
		if last.ThreadMetadata == nil {
			break
		}
		stamp := last.ThreadMetadata.ArchiveTimestamp
		before = &stamp
	}
	return out
}

// after fetches up to most messages in channel newer than since and the last seen ID, returning them oldest first.
func (b *bot) after(ctx context.Context, channel *discordgo.Channel, since time.Time, most int) []*discordgo.Message {
	anchor := snowflake(since)
	b.mu.Lock()
	if book := b.kept(); book != nil && past(book.Seen[channel.ID].Last, anchor) {
		anchor = book.Seen[channel.ID].Last
	}
	b.mu.Unlock()
	// Skip channels with a last message already at or before anchor.
	if channel.LastMessageID != "" && !past(channel.LastMessageID, anchor) {
		return nil
	}
	var found []*discordgo.Message
	before := ""
	for len(found) < most {
		asked := min(most-len(found), 100)
		page, err := b.session.ChannelMessages(channel.ID, asked, before, "", "", discordgo.WithContext(ctx))
		if err != nil {
			b.link.Log().Debug().Str("channel", channel.ID).Err(err).Msg("Failed to read Discord channel for missed messages")
			break
		}
		done := len(page) < asked
		for _, m := range page {
			if !past(m.ID, anchor) {
				done = true
				break
			}
			if m.GuildID == "" {
				m.GuildID = channel.GuildID
			}
			found = append(found, m)
		}
		if done || len(page) == 0 {
			break
		}
		before = page[len(page)-1].ID
	}
	slices.Reverse(found)
	return found
}

// replied reports whether the bot already replied to m (ignoring automated offline notices).
func (b *bot) replied(ctx context.Context, m *discordgo.Message) bool {
	self, notice := b.self(), downNotice()
	answers := func(later *discordgo.Message, inThread bool) bool {
		if later.Author == nil || later.Author.ID != self || notice.MatchString(strings.ToLower(later.Content)) {
			return false
		}
		return inThread || later.MessageReference != nil && later.MessageReference.MessageID == m.ID
	}
	if after, err := b.session.ChannelMessages(m.ChannelID, answersRead, "", m.ID, "", discordgo.WithContext(ctx)); err == nil &&
		slices.ContainsFunc(after, func(later *discordgo.Message) bool { return answers(later, false) }) {
		return true
	}
	if m.Thread == nil {
		return false
	}
	inside, err := b.session.ChannelMessages(m.Thread.ID, answersRead, "", "", "", discordgo.WithContext(ctx))
	return err == nil && slices.ContainsFunc(inside, func(later *discordgo.Message) bool { return answers(later, true) })
}
