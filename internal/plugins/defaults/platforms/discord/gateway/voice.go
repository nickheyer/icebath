package gateway

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	discordconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/discord/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/discord/voice"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/speech/native"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How often a voice channel is looked after, how often the path to the voice server is kept open while nothing is said, how long the
// bot stays deaf after it spoke so it does not hear the room play its own voice back, and how many looks in a row someone has to
// speak over the bot before it stops for them
const (
	roomTick = 200 * time.Millisecond
	roomKeep = 15 * time.Second
	roomEcho = 400 * time.Millisecond
	roomOver = 2
)

// How long an acknowledgement takes to come in over what plays, and how long the hum that loops as the background of a profile without
// a sound of its own lasts
const (
	ackFade   = 40 * time.Millisecond
	humLength = 4 * time.Second
)

// Most speech a room holds ahead of what it plays: a voice that makes speech faster than it is said waits past this, so little is made
// in vain of a reply that is cut
const talkAhead = 20 * time.Second

// Most acknowledgements kept as sound, each made once for the voice that said it
const acksKept = 64

// The release of Discord's library for encrypted calls that icebath fetches, whose functions it was written against
const daveRelease = "https://github.com/discord/libdave/releases/download/v1.2.2/cpp/"

// That release for each kind of computer it is built for, with where its archive holds the library
var daveAssets = map[string]struct {
	asset speech.Asset
	path  string
}{
	"linux/amd64": {speech.Asset{Name: "libdave-Linux-X64-boringssl.zip", Size: 3923845,
		SHA256: "e9688ba3a1b0908e5e7aa037f400a2f59c69c98677a83a857ed0f2849c338312"}, "lib/libdave.so"},
	"linux/arm64": {speech.Asset{Name: "libdave-Linux-ARM64-boringssl.zip", Size: 3536950,
		SHA256: "8e33063ef1509b03e1e777aa3bf6e97bbecccc0b9e52cc92b14e6827aad3c3cd"}, "lib/libdave.so"},
	"darwin/arm64": {speech.Asset{Name: "libdave-macOS-ARM64-boringssl.zip", Size: 1129593,
		SHA256: "800e3b48879394f71c768af3b00fbf41ea7aa7b5e2971601dd3f2855886b7be4"}, "lib/libdave.dylib"},
	"darwin/amd64": {speech.Asset{Name: "libdave-macOS-X64-boringssl.zip", Size: 1238121,
		SHA256: "f5f8cbbc852846804e9124c19d04ac64e9b02d0e4a4de3048dba479a5a062e0f"}, "lib/libdave.dylib"},
	"windows/amd64": {speech.Asset{Name: "libdave-Windows-X64-boringssl.zip", Size: 984034,
		SHA256: "65ff3b5c2f0575b31521fee40ee6375c2cef877bb75ac6ea02fa9a7cc464d81a"}, "bin/libdave.dll"},
}

// Discord's library for encrypted calls once it is loaded, which stays loaded for as long as icebath runs
var (
	daveLoading sync.Mutex
	daveLoaded  voice.E2EE
)

// A voice channel the bot is in
type room struct {
	server string
	call   *voice.Call

	mu sync.Mutex
	// What hears the room, nil when it can't be heard, and what ends the looking after it
	receiver *voice.Receiver
	stop     context.CancelFunc
	// The chat what is said goes to, whose replies are read aloud here
	chat gateway.Chat
	// The bot got into the channel, and left it on purpose
	joined, left bool
	// When something was last said or heard
	active time.Time
	// Someone spoke over the bot, which stopped for them: the next thing heard says so
	cut bool
	// A reply to the room is being worked on, through which the room is not quiet however long it takes
	working bool
	// The file the background was read from, so it is read again only once the profile names another
	bedded bool
	bed    string
}

// The bot's own gateway as a call needs it
type mainGateway struct{ session *discordgo.Session }

func (m mainGateway) Voice(server, channel string, mute, deaf bool) (err error) {
	// Discord's library fails hard on a gateway that is down, which is an error like any other here
	defer func() {
		if recover() != nil {
			err = errors.New("the bot's connection to Discord is down")
		}
	}()
	return m.session.ChannelVoiceJoinManual(server, channel, mute, deaf)
}

// The voice channel of the server the bot is in, nil for none
func (b *bot) room(server string) *room {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.rooms[server]
}

// What lets one join or leave of a server run at a time
func (b *bot) gate(server string) *sync.Mutex {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.gates == nil {
		b.gates = map[string]*sync.Mutex{}
	}
	gate := b.gates[server]
	if gate == nil {
		gate = &sync.Mutex{}
		b.gates[server] = gate
	}
	return gate
}

// Lets go of the room when it is still the one of its server
func (b *bot) forget(r *room) {
	b.mu.Lock()
	if b.rooms[r.server] == r {
		delete(b.rooms, r.server)
	}
	b.mu.Unlock()
}

// Discord's library for encrypted calls: the release icebath was written against, fetched the first time, else one the computer has
func (b *bot) dave(ctx context.Context) (voice.E2EE, error) {
	daveLoading.Lock()
	defer daveLoading.Unlock()
	if daveLoaded != nil {
		return daveLoaded, nil
	}
	var failure error
	if pinned, ok := daveAssets[runtime.GOOS+"/"+runtime.GOARCH]; ok && b.speech != nil {
		pinned.asset.URL = daveRelease + pinned.asset.Name
		tree, err := b.speech.Tree(ctx, b.link.Env(), pinned.asset)
		if err == nil {
			daveLoaded, err = voice.LoadDave(filepath.Join(tree, filepath.FromSlash(pinned.path)))
		}
		if err == nil {
			return daveLoaded, nil
		}
		failure = err
	}
	for _, name := range []string{"dave", "libdave"} {
		if found := native.Find(name); found != "" {
			loaded, err := voice.LoadDave(found)
			if err == nil {
				daveLoaded = loaded
				return loaded, nil
			}
			failure = err
		}
	}
	if failure == nil {
		failure = errors.New("it is not made for this kind of computer")
	}
	detail := failure.Error()
	if missing, ok := errors.AsType[*voice.Missing](failure); ok {
		detail = missing.Detail
	}
	return nil, fmt.Errorf("Discord encrypts every call, and the library that does it could not be loaded: %s. Send /voice join to try again.",
		strings.TrimSuffix(detail, "."))
}

// Why the bot could not join a voice channel, in words that say what to do
func joinFailure(err error, name string) error {
	if missing, ok := errors.AsType[*voice.Missing](err); ok && missing.Library == "libopus" {
		return fmt.Errorf("The Opus library is needed to talk in a voice channel, and it could not be loaded: %s", strs.Sentence(missing.Detail))
	}
	if errors.Is(err, voice.ErrSlow) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("Discord did not let the bot into %s in time. Check that it may connect there, then send /voice join again.", name)
	}
	return fmt.Errorf("The bot could not join %s: %s", name, strs.Full(err.Error()))
}

// Joins the voice channel the person is in, with what is said there going to the chat. A bot already in a channel of the server moves
// to the person's, and answers the chat it was last asked from
func (b *bot) Join(ctx context.Context, chat gateway.Chat, person gateway.Person) (gateway.Room, error) {
	if chat.Scope == "" {
		return gateway.Room{}, errors.New("Voice channels belong to servers. Send /voice join in a channel of the server whose voice " +
			"channel you are in.")
	}
	state, err := b.session.State.VoiceState(chat.Scope, person.ID)
	if err != nil || state == nil || state.ChannelID == "" {
		return gateway.Room{}, errors.New("You are in no voice channel of this server. Join one, then send /voice join again.")
	}
	if b.self() == "" {
		return gateway.Room{}, errors.New("The bot is still signing in to Discord. Send /voice join again in a moment.")
	}
	name := b.roomName(state.ChannelID)
	const needed = discordgo.PermissionVoiceConnect | discordgo.PermissionVoiceSpeak
	if may, err := b.session.State.UserChannelPermissions(b.self(), state.ChannelID); err == nil {
		if may&needed != needed {
			return gateway.Room{}, fmt.Errorf("The bot may not talk in %s. Give it the Connect and Speak permissions there, then send /voice "+
				"join again.", name)
		}
		if may&discordgo.PermissionVoiceMoveMembers == 0 && b.full(chat.Scope, state.ChannelID) {
			return gateway.Room{}, fmt.Errorf("Nobody more fits in %s. Send /voice join again once someone left it, or give the bot the Move "+
				"Members permission, which lets it into a full channel.", name)
		}
	}
	gate := b.gate(chat.Scope)
	gate.Lock()
	defer gate.Unlock()
	if r := b.room(chat.Scope); r != nil && r.call.Connected() {
		if r.call.Channel() != state.ChannelID {
			r.call.Move(ctx, state.ChannelID)
			if r.call.Channel() != state.ChannelID || !r.call.Connected() {
				return gateway.Room{}, fmt.Errorf("Discord did not move the bot to %s in time. Check that it may connect there, then send /voice "+
					"join again.", name)
			}
			b.stage(ctx, r, chat)
		}
		b.bind(r, chat)
		return b.describe(r), nil
	} else if r != nil {
		// A call that fell and has not come back is let go for the one joined now, as a server has one call
		if bound := b.depart(ctx, r); bound.ID != chat.ID {
			b.link.Hung(bound)
		}
	} else {
		b.sweep()
	}
	e2ee, err := b.dave(ctx)
	if err != nil {
		return gateway.Room{}, err
	}
	r := &room{server: chat.Scope, chat: chat, active: time.Now()}
	main := b.main
	if main == nil {
		main = mainGateway{b.session}
	}
	r.call, err = voice.Join(ctx, voice.Options{Main: main, Dialer: b.session.Dialer, E2EE: e2ee, Codec: b.codec, Log: b.link.Log(),
		Self: b.self(), Server: chat.Scope, Lead: b.link.Config.GetDuration(discordconfig.VoiceLead), Ended: func() { b.ended(r) }},
		state.ChannelID)
	if err != nil {
		return gateway.Room{}, joinFailure(err, name)
	}
	// What Discord answers reaches the call through the room, so the room is known before the call joins
	b.mu.Lock()
	if b.rooms == nil {
		b.rooms = map[string]*room{}
	}
	b.rooms[chat.Scope] = r
	b.mu.Unlock()
	if err := r.call.Connect(ctx); err != nil {
		b.forget(r)
		return gateway.Room{}, joinFailure(err, name)
	}
	b.stage(ctx, r, chat)
	b.furnish(ctx, r)
	attending, stop := context.WithCancel(b.link.Context())
	receiver, err := r.call.Listen(func() string { return b.sole(r) })
	if err != nil {
		b.link.Log().Warn().Str("channel", name).Err(err).Msg("The voice channel can't be heard, so the bot only speaks there")
	}
	r.mu.Lock()
	over := r.left
	if !over {
		r.joined, r.receiver, r.stop, r.active = true, receiver, stop, time.Now()
	}
	r.mu.Unlock()
	if over {
		// The call ended as soon as it began, such as when Discord took the bot out at once, so nothing is left to look after
		stop()
		if receiver != nil {
			receiver.Stop()
		}
		return gateway.Room{}, fmt.Errorf("The call in %s ended as the bot joined it. Send /voice join to try again.", name)
	}
	go b.attend(attending, r)
	return b.describe(r), nil
}

// Whether the voice channel holds as many people as it lets in, which only a bot with the Move Members permission joins
func (b *bot) full(server, id string) bool {
	channel, err := b.channel(id)
	if err != nil || channel.Type != discordgo.ChannelTypeGuildVoice || channel.UserLimit <= 0 {
		return false
	}
	guild, err := b.session.State.Guild(server)
	if err != nil {
		return false
	}
	self, in := b.self(), 0
	b.session.State.RLock()
	defer b.session.State.RUnlock()
	for _, state := range guild.VoiceStates {
		if state.ChannelID == id && state.UserID != self {
			in++
		}
	}
	return in >= channel.UserLimit
}

// Has the bot speak on a stage it came onto, where Discord lets it in as one who listens: it takes the floor where it may moderate the
// stage, else asks for it, and the chat is told when people hear it only once a moderator lets it speak
func (b *bot) stage(ctx context.Context, r *room, chat gateway.Chat) {
	id := r.call.Channel()
	channel, err := b.channel(id)
	if err != nil || channel.Type != discordgo.ChannelTypeGuildStageVoice {
		return
	}
	may, err := b.session.State.UserChannelPermissions(b.self(), id)
	if err != nil {
		return
	}
	body := map[string]any{"channel_id": id}
	asked := may&discordgo.PermissionVoiceMuteMembers == 0
	switch {
	case !asked:
		body["suppress"] = false
	case may&discordgo.PermissionVoiceRequestToSpeak != 0:
		body["request_to_speak_timestamp"] = time.Now().UTC().Format(time.RFC3339)
	default:
		b.note(chat, "The bot listens on the stage "+channel.Name+" and may not ask to speak there, so nobody hears its replies. Invite it "+
			"up as a speaker to hear them.")
		return
	}
	endpoint := discordgo.EndpointGuild(r.server) + "/voice-states/@me"
	if _, err := b.session.Request("PATCH", endpoint, body, discordgo.WithContext(ctx)); err != nil {
		b.link.Log().Warn().Str("channel", channel.Name).Err(err).Msg("The bot could not take the floor on a stage")
		return
	}
	if asked {
		b.note(chat, "The bot asked to speak on the stage "+channel.Name+". Invite it up as a speaker so people hear its replies.")
	}
}

// Lets go of the recordings no room handed on before icebath stopped, once no room is left that could still hand any on
func (b *bot) sweep() {
	b.mu.Lock()
	rooms := len(b.rooms)
	b.mu.Unlock()
	if rooms > 0 {
		return
	}
	dir := filepath.Join(b.link.Folder(), "heard")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() && time.Since(info.ModTime()) > time.Hour {
			os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}

// Has what is said in the room go to the chat. The chat it went to before goes back to text alone, and what was heard for it is let go
func (b *bot) bind(r *room, chat gateway.Chat) {
	r.mu.Lock()
	before, receiver := r.chat, r.receiver
	r.chat, r.active = chat, time.Now()
	r.mu.Unlock()
	if before.ID == chat.ID {
		return
	}
	if receiver != nil {
		receiver.Discard()
	}
	b.link.Hung(before)
}

// Leaves the voice channel of the chat's server, false when the bot is in none there
func (b *bot) Leave(ctx context.Context, chat gateway.Chat) (bool, error) {
	if chat.Scope == "" {
		return false, nil
	}
	gate := b.gate(chat.Scope)
	gate.Lock()
	defer gate.Unlock()
	r := b.room(chat.Scope)
	if r == nil {
		return false, nil
	}
	// The chat the room answered goes back to text alone, which the host sees to for the chat that asked
	if bound := b.depart(ctx, r); bound.ID != chat.ID {
		b.link.Hung(bound)
	}
	return true, nil
}

// Leaves the room: what people said and was not handed on yet goes to the chat first. Gives the chat the room answered
func (b *bot) depart(ctx context.Context, r *room) gateway.Chat {
	r.mu.Lock()
	r.left = true
	receiver, stop, chat := r.receiver, r.stop, r.chat
	r.receiver = nil
	r.mu.Unlock()
	if stop != nil {
		stop()
	}
	if receiver != nil {
		for _, said := range receiver.Flush() {
			b.said(r, chat, said)
		}
		receiver.Stop()
	}
	r.call.Leave(ctx)
	b.forget(r)
	return chat
}

// The call of the room is over, however that came about. One the bot did not end itself, having been taken out of the channel or
// having lost it for good, has its chat go back to text alone and told so, and what people said there before it ended still reaches
// the chat
func (b *bot) ended(r *room) {
	b.forget(r)
	r.mu.Lock()
	told := r.joined && !r.left
	r.left = true
	receiver, stop, chat := r.receiver, r.stop, r.chat
	r.receiver = nil
	r.mu.Unlock()
	if stop != nil {
		stop()
	}
	if !told || b.link.Context().Err() != nil {
		if receiver != nil {
			receiver.Stop()
		}
		return
	}
	b.link.Hung(chat)
	if receiver != nil {
		for _, said := range receiver.Flush() {
			b.said(r, chat, said)
		}
		receiver.Stop()
	}
	b.note(chat, "The bot is out of the voice channel now, so replies come as text alone. Send /voice join to have it come back.")
}

// Leaves every voice channel, as when the connection closes
func (b *bot) hangUp() {
	b.mu.Lock()
	rooms := make([]*room, 0, len(b.rooms))
	for _, r := range b.rooms {
		rooms = append(rooms, r)
	}
	b.mu.Unlock()
	for _, r := range rooms {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		b.depart(ctx, r)
		cancel()
	}
}

// Writes a line in the chat that no session wrote
func (b *bot) note(chat gateway.Chat, text string) {
	if _, err := b.Send(b.link.Context(), chat, gateway.Outgoing{Text: text}); err != nil {
		b.link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("A chat could not be told of its voice channel")
	}
}

// Something was said or heard in the room, so it is not quiet
func (r *room) touch() {
	r.mu.Lock()
	r.active = time.Now()
	r.mu.Unlock()
}

// What a voice channel is called
func (b *bot) roomName(id string) string {
	if channel, err := b.channel(id); err == nil && channel.Name != "" {
		return channel.Name
	}
	return "the voice channel"
}

// Who is in the voice channel beside the bot, by id, with what Discord told of each
func (b *bot) present(r *room) map[string]*discordgo.Member {
	out := map[string]*discordgo.Member{}
	guild, err := b.session.State.Guild(r.server)
	if err != nil {
		return out
	}
	channel, self := r.call.Channel(), b.self()
	b.session.State.RLock()
	defer b.session.State.RUnlock()
	for _, state := range guild.VoiceStates {
		if state.ChannelID == channel && state.UserID != self {
			out[state.UserID] = state.Member
		}
	}
	return out
}

// The one person in the voice channel the profile lets talk to the agent in the chat the room answers, empty when there is none or more
// than one: whose speech it is that Discord did not say
func (b *bot) sole(r *room) string {
	r.mu.Lock()
	chat := r.chat
	r.mu.Unlock()
	var heard []string
	for id, member := range b.present(r) {
		if b.link.Lets(chat, b.listener(r.server, id, member)) {
			heard = append(heard, id)
		}
	}
	if len(heard) != 1 {
		return ""
	}
	return heard[0]
}

// The person of the id in the voice channel as the host knows people who write, with the names of their roles beside their ids
func (b *bot) listener(server, id string, member *discordgo.Member) gateway.Person {
	person := b.speaker(server, id, member)
	person.Roles = b.roleNames(server, person.Roles)
	return person
}

// The person of the id in the server, as the host knows people: from what the voice channel told, else what Discord tells when asked
func (b *bot) speaker(server, id string, member *discordgo.Member) gateway.Person {
	if member == nil || member.User == nil {
		if cached, err := b.session.State.Member(server, id); err == nil {
			member = cached
		} else if asked, err := b.session.GuildMember(server, id, discordgo.WithContext(b.link.Context())); err == nil {
			asked.GuildID = server
			b.session.State.MemberAdd(asked)
			member = asked
		}
	}
	if member == nil || member.User == nil {
		return gateway.Person{ID: id}
	}
	return b.person(member.User, member, false)
}

// The room as the host tells of it
func (b *bot) describe(r *room) gateway.Room {
	r.mu.Lock()
	receiver, chat := r.receiver, r.chat
	r.mu.Unlock()
	out := gateway.Room{Name: b.roomName(r.call.Channel()), Chat: chat}
	speaking := map[string]bool{}
	if receiver != nil {
		speaking = receiver.Speaking(2 * time.Second)
	}
	for id, member := range b.present(r) {
		person := b.speaker(r.server, id, member)
		out.People = append(out.People, gateway.RoomPerson{Name: strs.Filled(person.Name, id), Speaking: speaking[id]})
	}
	// People by name, so a room reads the same each time it is told of
	slices.SortFunc(out.People, func(a, b gateway.RoomPerson) int {
		return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return out
}

// The room of the chat's server the bot is in
func (b *bot) Room(chat gateway.Chat) (gateway.Room, bool) {
	r := b.room(chat.Scope)
	if chat.Scope == "" || r == nil || !r.call.Connected() {
		return gateway.Room{}, false
	}
	return b.describe(r), true
}

// Looks after a room for as long as the bot is in it: hands on what people said, keeps the path to the voice server open, and leaves
// once nothing was said for longer than the profile has the bot stay
func (b *bot) attend(ctx context.Context, r *room) {
	tick := time.NewTicker(roomTick)
	defer tick.Stop()
	kept := time.Now()
	var deaf time.Time
	over := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.call.Done():
			return
		case <-tick.C:
		}
		cfg := b.link.Config
		if time.Since(kept) >= roomKeep {
			kept = time.Now()
			if r.call.Connected() {
				r.call.Keep()
			}
		}
		mixer := r.call.Mixer()
		mixer.Unstick(cfg.GetDuration(discordconfig.VoiceWait))
		r.mu.Lock()
		receiver, chat := r.receiver, r.chat
		r.mu.Unlock()
		if receiver != nil {
			voicing := mixer.Voicing()
			switch {
			case cfg.GetBool(discordconfig.VoiceOver):
				// Someone who speaks over the bot has it stop, and what they say tells the agent it was cut off
				receiver.Resume()
				if voicing && len(receiver.Speaking(roomTick+roomTick/2)) > 0 {
					if over++; over >= roomOver {
						r.call.Stop()
						r.mu.Lock()
						r.cut = true
						r.mu.Unlock()
						over = 0
					}
				} else {
					over = 0
				}
			case voicing:
				receiver.Pause()
				deaf = time.Now().Add(roomEcho)
			case time.Now().After(deaf):
				receiver.Resume()
			}
			for _, said := range receiver.Heard() {
				r.touch()
				b.said(r, chat, said)
			}
		}
		r.mu.Lock()
		if r.working || mixer.Speaking() {
			r.active = time.Now()
		}
		quiet := time.Since(r.active)
		r.mu.Unlock()
		if idle := cfg.GetDuration(discordconfig.VoiceIdle); idle > 0 && quiet > idle {
			b.hang(r, idle)
			return
		}
	}
}

// Leaves a room nothing was said in for long, and tells its chat, which goes back to text alone
func (b *bot) hang(r *room, idle time.Duration) {
	gate := b.gate(r.server)
	gate.Lock()
	defer gate.Unlock()
	if b.room(r.server) != r {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(b.link.Context()), 10*time.Second)
	defer cancel()
	chat := b.depart(ctx, r)
	b.link.Hung(chat)
	b.note(chat, "Left the voice channel, as nothing was said there for "+strs.About(idle)+". Send /voice join to have the bot come back.")
}

// Hands what a person said in the room to the host, as a recording of the chat the room answers
func (b *bot) said(r *room, chat gateway.Chat, said voice.Utterance) {
	sound := voice.Speech(said.PCM)
	wav := speech.WAV(sound, 16000, 1, 2)
	dir := filepath.Join(b.link.Folder(), "heard")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		b.link.Log().Warn().Err(err).Msg("What was said in a voice channel could not be kept")
		return
	}
	file, err := os.CreateTemp(dir, "said-*.wav")
	if err != nil {
		b.link.Log().Warn().Err(err).Msg("What was said in a voice channel could not be kept")
		return
	}
	_, err = file.Write(wav)
	if closing := file.Close(); err == nil {
		err = closing
	}
	if err != nil {
		os.Remove(file.Name())
		b.link.Log().Warn().Err(err).Msg("What was said in a voice channel could not be kept")
		return
	}
	r.mu.Lock()
	cut := r.cut
	r.cut = false
	r.mu.Unlock()
	b.link.Receive(gateway.Message{Chat: chat, From: b.listener(r.server, said.User, b.present(r)[said.User]), Spoken: true,
		Mentioned: true, Cut: cut, Files: []gateway.File{{Kind: gateway.Voice, Name: "speech.wav", MIME: "audio/wav", Path: file.Name(),
			Size: int64(len(wav)), Seconds: float64(len(sound)) / (2 * 16000)}}})
}

// Sets the room's sound as the profile has it: how loud speech and the background are, and the background itself where the profile
// has one play
func (b *bot) furnish(ctx context.Context, r *room) {
	cfg := b.link.Config
	mixer := r.call.Mixer()
	mixer.Tune(cast.ToFloat64(cfg.Get(discordconfig.VoiceAmbientVolume)), cast.ToFloat64(cfg.Get(discordconfig.VoiceDuckVolume)),
		cast.ToFloat64(cfg.Get(discordconfig.VoiceVolume)))
	if !cfg.GetBool(discordconfig.VoiceEffects) || !cfg.GetBool(discordconfig.VoiceAmbient) {
		return
	}
	path := strings.TrimSpace(cfg.GetString(discordconfig.VoiceAmbientFile))
	r.mu.Lock()
	fresh := !r.bedded || r.bed != path
	r.bedded, r.bed = true, path
	r.mu.Unlock()
	if !fresh {
		return
	}
	var bed []byte
	if path != "" {
		data, err := os.ReadFile(path)
		if err == nil {
			bed, err = b.decode(ctx, data, strings.TrimPrefix(filepath.Ext(path), "."))
		}
		if err != nil || len(bed) == 0 {
			b.link.Log().Warn().Str("file", path).Err(err).
				Msg("The background sound of the voice channels could not be read, so the hum of icebath plays")
		}
	}
	if len(bed) == 0 {
		bed = voice.Hum(humLength)
	}
	mixer.Ambient(bed)
}

// Sound of any kind as the 48 kHz stereo a call plays: a plain recording is read here, anything else by ffmpeg
func (b *bot) decode(ctx context.Context, data []byte, kind string) ([]byte, error) {
	kind = strings.ToLower(strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, kind))
	if wave, err := speech.ParseWave(data); err == nil && wave.Width == 2 {
		mono := wave.Frames
		if wave.Channels > 1 {
			// The sides of each sample are put together, as speech has one voice
			mono = make([]byte, 0, len(wave.Frames)/wave.Channels)
			for at := 0; at+2*wave.Channels <= len(wave.Frames); at += 2 * wave.Channels {
				sum := 0
				for side := range wave.Channels {
					sum += int(int16(binary.LittleEndian.Uint16(wave.Frames[at+2*side:])))
				}
				mono = binary.LittleEndian.AppendUint16(mono, uint16(int16(sum/wave.Channels)))
			}
		}
		return voice.NewUpsampler(wave.Rate).Write(mono), nil
	}
	if b.speech == nil {
		return nil, errors.New("nothing here reads sound of that kind")
	}
	job := b.speech.Job(b.link.Config)
	ffmpeg := job.FFmpeg(ctx)
	if ffmpeg == "" {
		return nil, errors.New("ffmpeg is needed to play this voice in a voice channel, and this computer has none")
	}
	dir, err := os.MkdirTemp(job.Scratch(), "icebath-discord-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	in, out := filepath.Join(dir, "in."+strs.Filled(kind, "audio")), filepath.Join(dir, "out.pcm")
	if err := os.WriteFile(in, data, 0o600); err != nil {
		return nil, err
	}
	argv := []string{ffmpeg, "-v", "error", "-y", "-i", in, "-f", "s16le", "-ar", "48000", "-ac", "2", out}
	if captured, err := speech.Run(ctx, argv, 30*time.Second, job.Environ(nil)); err != nil {
		return nil, fmt.Errorf("ffmpeg could not read the sound: %s", strs.Head(speech.Detail(captured, err), 300))
	}
	return os.ReadFile(out)
}

// Opens what plays the speech of one reply in the room that answers the chat, false when the bot is in none for it
func (b *bot) Talk(ctx context.Context, chat gateway.Chat) (gateway.Talk, bool) {
	r := b.room(chat.Scope)
	if chat.Scope == "" || r == nil || !r.call.Connected() {
		return nil, false
	}
	r.mu.Lock()
	bound := r.chat.ID == chat.ID
	r.mu.Unlock()
	if !bound {
		return nil, false
	}
	b.furnish(ctx, r)
	r.touch()
	return &talking{bot: b, room: r, line: r.call.Mixer().Line()}, true
}

// The speech of one reply as the room plays it: sound that arrives as samples is played as it comes, and a whole file once it is read
type talking struct {
	bot  *bot
	room *room
	line *voice.Line

	mu sync.Mutex
	// What turns the samples of the clip under way into the sound of a call, nil while the clip is a file
	samples *voice.Upsampler
	// The bytes of the file the clip under way is, and what kind of file
	file []byte
	kind string
}

// Whether the speech was cut, after which nothing written to it is kept or played
func (t *talking) dropped() bool {
	select {
	case <-t.line.Done():
		return true
	default:
		return false
	}
}

// Speech that was cut takes no more clips, which ends the reading of the reply quietly
func (t *talking) Clip(format string, rate int) error {
	if t.dropped() {
		return gateway.ErrTalkCut
	}
	t.mu.Lock()
	t.played()
	t.samples, t.kind = nil, ""
	if format == "pcm" {
		t.samples = voice.NewUpsampler(rate)
	} else {
		t.kind = format
	}
	t.mu.Unlock()
	t.ahead()
	return nil
}

// Speech that was cut takes no more sound, which ends the reading of the reply quietly
func (t *talking) Write(data []byte) error {
	if t.dropped() {
		return gateway.ErrTalkCut
	}
	t.mu.Lock()
	if t.samples == nil {
		t.file = append(t.file, data...)
		t.mu.Unlock()
		return nil
	}
	t.line.Write(t.samples.Write(data))
	t.mu.Unlock()
	t.room.touch()
	t.ahead()
	if t.dropped() {
		return gateway.ErrTalkCut
	}
	return nil
}

// Waits while the room holds more speech than is worth making ahead of what it plays, no longer than the speech lasts or is wanted
func (t *talking) ahead() {
	for t.line.Held() > talkAhead {
		select {
		case <-t.line.Done():
			return
		case <-t.room.call.Done():
			return
		case <-time.After(roomTick):
		}
	}
}

// Plays the file the clip under way is, now that all of it arrived. Called with the talk held: the reading of the file ends as soon as
// the speech is cut, so a cut never waits for it
func (t *talking) played() {
	data, kind := t.file, t.kind
	t.file, t.kind = nil, ""
	if t.dropped() || len(data) == 0 {
		return
	}
	ctx, cancel := context.WithCancel(t.bot.link.Context())
	defer cancel()
	go func() {
		select {
		case <-t.line.Done():
			cancel()
		case <-ctx.Done():
		}
	}()
	pcm, err := t.bot.decode(ctx, data, kind)
	if err != nil {
		if ctx.Err() == nil {
			t.bot.link.Log().Warn().Err(err).Msg("Speech could not be played in the voice channel")
		}
		return
	}
	t.line.Write(pcm)
	t.room.touch()
}

func (t *talking) Close(cut bool) error {
	if cut {
		// The line goes first, which ends a write that waits on it
		t.line.Cut()
		t.mu.Lock()
		t.file, t.kind, t.samples = nil, "", nil
		t.mu.Unlock()
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.played()
	t.line.End()
	return nil
}

// Lets the people in the room hear that the bot works on a reply to them, where the profile has voice effects: the background plays
// from the start of the work to its end, and a short word is said once the work takes more than writing
func (b *bot) Working(ctx context.Context, chat gateway.Chat, stage int) {
	r := b.room(chat.Scope)
	if chat.Scope == "" || r == nil {
		return
	}
	r.mu.Lock()
	bound := r.chat.ID == chat.ID
	r.mu.Unlock()
	if !bound {
		return
	}
	cfg := b.link.Config
	effects := cfg.GetBool(discordconfig.VoiceEffects)
	r.mu.Lock()
	r.working, r.active = stage != gateway.WorkEnded, time.Now()
	r.mu.Unlock()
	switch stage {
	case gateway.WorkBegan:
		if effects && cfg.GetBool(discordconfig.VoiceAmbient) {
			b.furnish(ctx, r)
			r.call.Mixer().Bed(true)
		}
	case gateway.WorkLong:
		if effects && cfg.GetBool(discordconfig.VoiceAck) {
			go b.affirm(r)
		}
	case gateway.WorkEnded:
		r.call.Mixer().Bed(false)
	}
}

// Says one of the profile's acknowledgements in the room, over whatever plays there
func (b *bot) affirm(r *room) {
	var phrases []string
	for _, phrase := range b.link.Config.GetStringSlice(discordconfig.VoiceAckPhrases) {
		if phrase = strings.TrimSpace(phrase); phrase != "" {
			phrases = append(phrases, phrase)
		}
	}
	// A profile that cleared every phrase has the bot say nothing
	if len(phrases) == 0 {
		return
	}
	pcm := b.phrase(b.link.Context(), phrases[rand.IntN(len(phrases))])
	// The word may take a while to make: one ready only after the work ended, or once the reply is being said, is said no more
	r.mu.Lock()
	working := r.working
	r.mu.Unlock()
	if len(pcm) == 0 || !working || !r.call.Connected() || r.call.Mixer().Voicing() {
		return
	}
	r.call.Mixer().Layer(pcm, ackFade)
	r.touch()
}

// The voice the profile speaks with, as what it said is kept under: the service with every setting of it that is no secret, and the
// voice, model and speed the profile names; nothing while no service is named
func voiceOf(cfg *config.Config) string {
	provider := cfg.GetString(speechconfig.TTSProvider)
	if provider == "" {
		return ""
	}
	parts := []string{provider}
	if section, ok := cfg.Section(speechconfig.TTS + "." + provider); ok {
		for _, setting := range section.Settings {
			if !setting.Secret {
				parts = append(parts, cfg.GetString(setting.Key))
			}
		}
	}
	for _, key := range []string{speechconfig.PluginVoice, speechconfig.PluginModel, speechconfig.Speed} {
		parts = append(parts, cfg.GetString(key))
	}
	return strings.Join(parts, "\x01")
}

// A phrase as sound in the voice the profile speaks with, made once for each voice and kept; nothing when the voice can't speak now
func (b *bot) phrase(ctx context.Context, text string) []byte {
	cfg := b.link.Config
	key := voiceOf(cfg) + "\x00" + text
	b.mu.Lock()
	known, ok := b.acks[key]
	b.mu.Unlock()
	if ok {
		return known
	}
	if b.speech == nil {
		return nil
	}
	job := b.speech.Job(cfg)
	job.Platform = discordconfig.Name
	if !job.CanSpeak() {
		return nil
	}
	dir, err := os.MkdirTemp(job.Scratch(), "icebath-discord-")
	if err != nil {
		return nil
	}
	defer os.RemoveAll(dir)
	made := job.TextToSpeech(ctx, speech.Call{Text: text, OutputPath: filepath.Join(dir, "word.mp3"), Speech: true})
	if !made.Success {
		b.link.Log().Debug().Str("error", made.Error).Msg("An acknowledgement could not be said")
		return nil
	}
	var pcm []byte
	for _, path := range made.FilePaths {
		data, err := os.ReadFile(path)
		if err == nil {
			var sound []byte
			if sound, err = b.decode(ctx, data, strings.TrimPrefix(filepath.Ext(path), ".")); err == nil {
				pcm = append(pcm, sound...)
			}
		}
		// What the voice wrote outside the folder made for it goes with it
		os.Remove(path)
		if err != nil {
			b.link.Log().Debug().Err(err).Msg("An acknowledgement could not be played")
			return nil
		}
	}
	b.mu.Lock()
	if b.acks == nil || len(b.acks) >= acksKept {
		b.acks = map[string][]byte{}
	}
	b.acks[key] = pcm
	b.mu.Unlock()
	return pcm
}

// Discord said where someone is in voice: the bot's own place moves its call on, and anyone coming into its channel or going from it
// changes who the call's keys are shared with
func (b *bot) voiceState(update *discordgo.VoiceStateUpdate) {
	if update == nil || update.VoiceState == nil {
		return
	}
	r := b.room(update.GuildID)
	if r == nil {
		return
	}
	if update.UserID == b.self() {
		r.call.State(update.ChannelID, update.SessionID)
		return
	}
	before := ""
	if update.BeforeUpdate != nil {
		before = update.BeforeUpdate.ChannelID
	}
	channel := r.call.Channel()
	if before == update.ChannelID || channel == "" || before != channel && update.ChannelID != channel {
		return
	}
	r.mu.Lock()
	receiver := r.receiver
	r.mu.Unlock()
	if receiver != nil {
		receiver.Refresh("someone came into the voice channel or left it")
	}
}

// Discord said which voice server takes the call of a server
func (b *bot) voiceServer(update *discordgo.VoiceServerUpdate) {
	if update == nil {
		return
	}
	if r := b.room(update.GuildID); r != nil {
		r.call.Server(update.Token, update.Endpoint)
	}
}
