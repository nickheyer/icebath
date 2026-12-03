package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	discordconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/discord/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Where the time of Discord's ids counts from, in milliseconds of the Unix clock
const discordEpoch = 1420070400000

// How long a catch up waits for the servers Discord tells of after it said the bot is ready, how long a message a catch up handed on is
// taken for one still being answered, how long what the catch up keeps of a message is kept, how often what changed of it is written,
// and how many messages after one are looked through for the bot's answer to it
const (
	readyWait   = 10 * time.Second
	claimed     = 10 * time.Minute
	keptFor     = 30 * 24 * time.Hour
	bookEvery   = 10 * time.Second
	answersRead = 25
)

// Most messages that grow are kept at a time, past which those kept are let go
const growingKept = 1024

// A line that says icebath is down, as a program may post in its place, which answers nothing
var downNotice = regexp.MustCompile(`\b(?:icebath|the agent|agent|the gateway|gateway)\s+` +
	`(?:is|was|appears to be|is currently|was currently)\s+(?:down|offline|unavailable|not running)\b`)

// What a catch up keeps of the messages of the channels it reads, in a file of the profile's folder for each bot
type ledger struct {
	// The newest message the bot saw in each channel, as it came or as a catch up read it, by the id of the channel: those before it
	// were seen already
	Seen map[string]seen `json:"seen"`
	// The messages a catch up handed on, by id
	Handed map[string]*handed `json:"handed"`
}

// The newest message the bot saw in a channel, and whether the channel is a direct chat, which a catch up always reads
type seen struct {
	Last   string `json:"last"`
	Direct bool   `json:"direct,omitempty"`
}

// A message a catch up handed on: the channel it is in, how often it was handed on and when last, and whether the bot answered it since
type handed struct {
	Channel  string    `json:"channel"`
	Tries    int       `json:"tries"`
	At       time.Time `json:"at"`
	Answered bool      `json:"answered,omitempty"`
}

// The time an id of Discord was made at, the zero time for what is no id
func stamped(id string) time.Time {
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.UnixMilli(int64(n>>22) + discordEpoch)
}

// The highest id Discord could have made at the time, which every message made later is past
func snowflake(at time.Time) string {
	return strconv.FormatUint(uint64(at.UnixMilli()-discordEpoch)<<22|(1<<22-1), 10)
}

// Whether the id is past the other, every id being past what is no id
func past(id, other string) bool {
	a, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return false
	}
	b, err := strconv.ParseUint(other, 10, 64)
	return err != nil || a > b
}

// Whether the text is an id of Discord
func numeric(text string) bool {
	_, err := strconv.ParseUint(text, 10, 64)
	return err == nil
}

// Ids of Discord in the order they were made
func byID(a, b string) int {
	x, _ := strconv.ParseUint(a, 10, 64)
	y, _ := strconv.ParseUint(b, 10, 64)
	return cmp.Compare(x, y)
}

// The file the ledger of the bot is kept in, empty while the bot's own user is not known
func (b *bot) bookPath() string {
	if self := b.self(); self != "" {
		return filepath.Join(b.link.Folder(), "missed-"+self+".json")
	}
	return ""
}

// The ledger, read from its file the first time, nil while the bot's own user is not known; the lock held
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
			b.link.Log().Warn().Err(err).Msg("What the catch up on missed messages of Discord kept could not be read, so it starts anew")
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

// Notes that a message of the channel came, where the profile has missed messages caught up on: a catch up reads the channel only past
// it. Guild names the server of the channel, none for a direct chat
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

// touched marks the ledger changed and wakes its writer, with the lock held.
func (b *bot) touched() {
	b.changed = true
	select {
	case b.booked <- struct{}{}:
	default:
	}
}

// Notes that the bot answered a message, which a catch up then hands on no more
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

// Notes that the agent's answer was posted in a channel, which answers what a catch up handed on there before, and what it handed on
// in the channel above a thread started under it, whose id the thread has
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

// A message that grows: the channel it is in, the message it answers, and what it is of the reply as it was last posted or changed
type growth struct {
	channel, reply, role string
}

// Notes what a message posted in the channel answers, where the profile has missed messages caught up on. One posted whole answers the
// message it quotes, and the agent's answer whatever a catch up handed on in the channel. One that grows, a reply still being written
// or the lines of tool progress, is kept until it took its last form, as only then is it known to be the answer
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

// What a message that grows is of the reply now, as a change of it says
func (b *bot) regrow(id, role string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if grown, ok := b.growing[id]; ok {
		grown.role = role
		b.growing[id] = grown
	}
}

// Lets go of a message that grew, as it was taken back
func (b *bot) ungrow(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.growing, id)
}

// Notes that a message that showed a reply or the lines of tool progress took its last form: an answer whole answers the message it
// quotes and what a catch up handed on in its channel, as one posted whole does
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

// Notes that a catch up handed the message on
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

// keepBook writes the ledger a short while after each change, until the connection closes.
func (b *bot) keepBook(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-b.booked:
		}
		// Changes close together go out in one write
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

// Writes the ledger when it changed, what is older than is kept let go first. One write runs at a time, so an older ledger never lands
// after a newer one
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
		b.link.Log().Warn().Err(err).Msg("What the catch up on missed messages of Discord keeps could not be written")
	}
}

// Discord said the bot is ready, as it does once a gateway opened anew: what was sent meanwhile is caught up on, where the profile has
// it so, once the servers Discord has yet to tell of came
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
	b.mu.Lock()
	b.pending = pending
	b.mu.Unlock()
	go b.catchUp(b.link.Context())
}

// Discord told of a server, which a catch up waits for
func (b *bot) told(guild string) {
	b.mu.Lock()
	delete(b.pending, guild)
	b.mu.Unlock()
}

// Answers what people sent while the bot was offline. The messages of the catch-up channels, of the threads in them and of the direct
// chats the bot had that it did not see, as far back as the profile has it, are read newest first in each and a channel at a time in
// turn, as many as the profile has read, and handed on oldest first as they would have been as they came. A message a catch up handed on
// before that nothing answered since is handed on again, as often as the profile allows. One the bot answered already, as a reply of its
// own says, is left alone, and no more are answered than the profile has answered at a time. One catch up runs at a time
func (b *bot) catchUp(ctx context.Context) {
	if !b.catching.CompareAndSwap(false, true) {
		return
	}
	defer b.catching.Store(false)
	for until := time.Now().Add(readyWait); time.Now().Before(until); {
		b.mu.Lock()
		waiting := len(b.pending)
		b.mu.Unlock()
		if waiting == 0 || !wire.Sleep(ctx, 250*time.Millisecond) {
			break
		}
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
	for _, m := range found {
		if ctx.Err() != nil || called >= most {
			break
		}
		b.saw(m.ChannelID, m.GuildID, m.ID)
		if m.Author == nil || m.Author.ID == self || !authored(m) {
			continue
		}
		// A message of a server Discord read out of a channel tells nothing of its writer's place in the server, which their roles say
		if m.Member == nil && m.GuildID != "" {
			if member, err := b.session.State.Member(m.GuildID, m.Author.ID); err == nil {
				m.Member = member
			} else if member, err := b.session.GuildMember(m.GuildID, m.Author.ID, discordgo.WithContext(ctx)); err == nil {
				member.GuildID = m.GuildID
				b.session.State.MemberAdd(member)
				m.Member = member
			}
		}
		out, ok := b.message(m, false)
		if !ok {
			continue
		}
		// What calls for no answer is handed on all the same, as what was said in the chat; what calls for one is answered once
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
			Msg("Messages sent to Discord while the bot was offline were caught up on")
	}
}

// The messages a catch up handed on before that nothing answered, sent since the time and handed on fewer times than so many, once
// they waited long enough for an answer, oldest first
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
			// A message that is gone, or a channel the bot no longer reads, is answered no more
			b.link.Log().Debug().Str("channel", each.channel).Err(err).Msg("A missed message of Discord could not be read again")
			continue
		}
		if channel, err := b.channel(each.channel); err == nil && m.GuildID == "" {
			m.GuildID = channel.GuildID
		}
		out = append(out, m)
	}
	return out
}

// The messages of the catch-up channels, of the threads in them and of the direct chats the bot had, past the last the bot saw in each
// and sent since the time: the newest of each, a channel at a time in turn, at most so many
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

// The channels a catch up reads, in the order Discord made them: those the profile names by id or by name, every channel of every
// server for a star, the answered and the free chats where it names none, and every direct chat the bot had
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
				b.link.Log().Debug().Str("channel", name).Err(err).Msg("A catch-up channel of Discord could not be read")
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

// The channels of every server the bot is in that people write or post in, as copies the state of the gateway does not change
func (b *bot) serverChannels() []*discordgo.Channel {
	b.session.State.RLock()
	defer b.session.State.RUnlock()
	var out []*discordgo.Channel
	for _, guild := range b.session.State.Guilds {
		for _, channel := range guild.Channels {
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

// The channel and the threads in it that may hold messages sent since the time: those Discord keeps open, and those it archived since.
// A forum holds no messages of its own, only those of its posts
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
			b.link.Log().Debug().Str("channel", channel.ID).Err(err).Msg("The archived threads of a channel of Discord could not be read")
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

// The newest messages of a channel past the last the bot saw there and sent since the time, at most so many, oldest first
func (b *bot) after(ctx context.Context, channel *discordgo.Channel, since time.Time, most int) []*discordgo.Message {
	anchor := snowflake(since)
	b.mu.Lock()
	if book := b.kept(); book != nil && past(book.Seen[channel.ID].Last, anchor) {
		anchor = book.Seen[channel.ID].Last
	}
	b.mu.Unlock()
	// A channel whose newest message is no newer is not read
	if channel.LastMessageID != "" && !past(channel.LastMessageID, anchor) {
		return nil
	}
	var found []*discordgo.Message
	before := ""
	for len(found) < most {
		asked := min(most-len(found), 100)
		page, err := b.session.ChannelMessages(channel.ID, asked, before, "", "", discordgo.WithContext(ctx))
		if err != nil {
			b.link.Log().Debug().Str("channel", channel.ID).Err(err).Msg("A channel of Discord could not be read for missed messages")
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

// Whether the bot answered the message already: a reply of its own to it soon after it, or a message of its own in the thread started
// under it. A line that says icebath is down answers nothing
func (b *bot) replied(ctx context.Context, m *discordgo.Message) bool {
	self := b.self()
	answers := func(later *discordgo.Message, inThread bool) bool {
		if later.Author == nil || later.Author.ID != self || downNotice.MatchString(strings.ToLower(later.Content)) {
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
