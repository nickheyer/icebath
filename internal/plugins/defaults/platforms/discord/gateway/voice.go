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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	discordconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/discord/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/discord/voice"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/internal/speech/native"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Polling interval, UDP keepalive interval, post-speech echo suppression window, and consecutive barge-in ticks required to interrupt.
const (
	roomTick = 200 * time.Millisecond
	roomKeep = 15 * time.Second
	roomEcho = 400 * time.Millisecond
	roomOver = 2
)

// Fade-in duration for acknowledgment clips and length of the generated ambient hum loop.
const (
	ackFade   = 40 * time.Millisecond
	humLength = 4 * time.Second
)

// Maximum buffered TTS audio ahead of playback so interrupted replies waste little synthesis.
const talkAhead = 20 * time.Second

// Maximum cached acknowledgment audio clips.
const acksKept = 64

// Base release URL for the pinned libdave binary archive.
const daveRelease = "https://github.com/discord/libdave/releases/download/v1.2.2/cpp/"

// daveAsset is a pinned libdave release asset and the library's path inside it.
type daveAsset struct {
	asset speech.Asset
	path  string
}

// daveAssets returns the map from GOOS/GOARCH to the pinned libdave release asset.
var daveAssets = sync.OnceValue(func() map[string]daveAsset {
	return map[string]daveAsset{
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
})

// Loaded libdave instance, cached for the process lifetime.
var (
	daveLoading sync.Mutex
	daveLoaded  voice.E2EE
)

// room tracks an active bot voice channel session in a guild.
type room struct {
	server string
	call   *voice.Call

	mu sync.Mutex
	// Audio receiver (nil if listening failed) and cancel func for attend().
	receiver *voice.Receiver
	stop     context.CancelFunc
	// Bound text channel. Its messages are read aloud in this voice channel.
	chat gateway.Chat
	// Set once Join completes, and set when leaving or disconnected.
	joined, left bool
	// Timestamp of last outbound or inbound audio activity.
	active time.Time
	// True after a user interrupts bot speech so the next utterance carries Cut=true.
	cut bool
	// True while the agent is generating a reply, preventing idle timeout.
	working bool
	// Tracks whether ambient bed audio has been loaded and from which file path.
	bedded bool
	bed    string
}

// mainGateway adapts discordgo.Session to voice.Main.
type mainGateway struct{ session *discordgo.Session }

func (m mainGateway) Voice(server, channel string, mute, deaf bool) (err error) {
	// discordgo panics if the gateway websocket is down, so convert to a normal error.
	defer func() {
		if recover() != nil {
			err = errors.New("the Discord gateway connection is down")
		}
	}()
	return m.session.ChannelVoiceJoinManual(server, channel, mute, deaf)
}

// room returns the active voice room for server, or nil.
func (b *bot) room(server string) *room {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.rooms[server]
}

// gate returns the per-guild mutex serializing voice join and leave operations.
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

// forget removes r from b.rooms if it is still the registered room for its server.
func (b *bot) forget(r *room) {
	b.mu.Lock()
	if b.rooms[r.server] == r {
		delete(b.rooms, r.server)
	}
	b.mu.Unlock()
}

// dave loads libdave by downloading the pinned release asset or falling back to a local library.
func (b *bot) dave(ctx context.Context) (voice.E2EE, error) {
	daveLoading.Lock()
	defer daveLoading.Unlock()
	if daveLoaded != nil {
		return daveLoaded, nil
	}
	var failure error
	if pinned, ok := daveAssets()[runtime.GOOS+"/"+runtime.GOARCH]; ok && b.speech != nil {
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
		failure = errors.New("no release binary is available for this OS and architecture")
	}
	detail := failure.Error()
	if missing, ok := errors.AsType[*voice.Missing](failure); ok {
		detail = missing.Detail
	}
	return nil, fmt.Errorf("Discord encrypts voice calls, and the encryption library could not be loaded: %s. Send /voice join to try again.",
		strings.TrimSuffix(detail, "."))
}

// joinFailure formats a user-facing error explaining why joining a voice channel failed.
func joinFailure(err error, name string) error {
	if missing, ok := errors.AsType[*voice.Missing](err); ok && missing.Library == "libopus" {
		return fmt.Errorf("The Opus library is required for voice channels and could not be loaded: %s", strs.Sentence(missing.Detail))
	}
	if errors.Is(err, voice.ErrSlow) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("Discord did not let the bot join %s in time. Check that it has permission to connect there, then send /voice join again.", name)
	}
	return fmt.Errorf("Could not join %s: %s", name, strs.Full(err.Error()))
}

// Join connects the bot to the caller's current voice channel and binds replies from chat to that room.
// If the bot is already in a different voice channel on the same server, it moves to the caller's channel.
func (b *bot) Join(ctx context.Context, chat gateway.Chat, person gateway.Person) (gateway.Room, error) {
	if chat.Scope == "" {
		return gateway.Room{}, errors.New("Voice channels belong to servers. Send /voice join in a server channel while you are in that server's voice " +
			"channel.")
	}
	state, err := b.session.State.VoiceState(chat.Scope, person.ID)
	if err != nil || state == nil || state.ChannelID == "" {
		return gateway.Room{}, errors.New("You are not in a voice channel on this server. Join one, then send /voice join again.")
	}
	if b.self() == "" {
		return gateway.Room{}, errors.New("The bot is still connecting to Discord. Send /voice join again in a moment.")
	}
	name := b.roomName(state.ChannelID)
	const needed = discordgo.PermissionVoiceConnect | discordgo.PermissionVoiceSpeak
	if may, err := b.session.State.UserChannelPermissions(b.self(), state.ChannelID); err == nil {
		if may&needed != needed {
			return gateway.Room{}, fmt.Errorf("The bot does not have permission to speak in %s. Grant it Connect and Speak permissions there, then send /voice "+
				"join again.", name)
		}
		if may&discordgo.PermissionVoiceMoveMembers == 0 && b.full(chat.Scope, state.ChannelID) {
			return gateway.Room{}, fmt.Errorf("%s is full. Send /voice join again after someone leaves, or grant the bot Move Members permission "+
				"to join full channels.", name)
		}
	}
	gate := b.gate(chat.Scope)
	gate.Lock()
	defer gate.Unlock()
	if r := b.room(chat.Scope); r != nil && r.call.Connected() {
		if r.call.Channel() != state.ChannelID {
			r.call.Move(ctx, state.ChannelID)
			if r.call.Channel() != state.ChannelID || !r.call.Connected() {
				return gateway.Room{}, fmt.Errorf("Discord did not move the bot to %s in time. Check that it has permission to connect there, then send /voice "+
					"join again.", name)
			}
			b.stage(ctx, r, chat)
		}
		b.bind(r, chat)
		return b.describe(r), nil
	} else if r != nil {
		// Replace a disconnected room before creating a new call for this server.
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
	// Register the room before Connect so incoming voice state/server events reach r.call.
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
		b.link.Log().Warn().Str("channel", name).Err(err).Msg("Could not listen to voice channel, bot will only speak")
	}
	r.mu.Lock()
	if r.left {
		r.mu.Unlock()
		// Clean up if the call ended before Join finished.
		stop()
		if receiver != nil {
			receiver.Stop()
		}
		return gateway.Room{}, fmt.Errorf("The call in %s ended while the bot was joining. Send /voice join to try again.", name)
	}
	r.joined, r.receiver, r.stop, r.active = true, receiver, stop, time.Now()
	r.mu.Unlock()
	go b.attend(attending, r)
	return b.describe(r), nil
}

// full reports whether voice channel id has reached its user limit.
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

// stage unsuppresses the bot on stage channels if permitted, or requests permission to speak.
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
		b.note(chat, "The bot is listening on stage "+channel.Name+" and cannot request to speak, so replies will not be audible. Invite it "+
			"as a stage speaker to enable audio replies.")
		return
	}
	endpoint := discordgo.EndpointGuild(r.server) + "/voice-states/@me"
	if _, err := b.session.Request("PATCH", endpoint, body, discordgo.WithContext(ctx)); err != nil {
		b.link.Log().Warn().Str("channel", channel.Name).Err(err).Msg("Failed to unsuppress or request to speak on stage")
		return
	}
	if asked {
		b.note(chat, "The bot requested to speak on stage "+channel.Name+". Invite it as a stage speaker to enable audio replies.")
	}
}

// sweep deletes stale voice recording files left from previous runs once no rooms are active.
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

// bind attaches chat to room r, discarding buffered audio and releasing any previously bound chat.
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

// Leave disconnects the bot from the active voice channel in chat's server, returning false if not in one.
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
	// Release the previously bound chat if Leave was invoked from a different channel.
	if bound := b.depart(ctx, r); bound.ID != chat.ID {
		b.link.Hung(bound)
	}
	return true, nil
}

// depart stops listening, flushes pending utterances, leaves the voice call, and returns the bound chat.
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

// ended handles unexpected call termination, flushing pending utterances and notifying the bound chat.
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
	b.note(chat, "The bot left the voice channel, so replies will appear as text only. Send /voice join to reconnect.")
}

// hangUp leaves all active voice channels, e.g. on gateway shutdown.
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

// note sends a system notice to chat.
func (b *bot) note(chat gateway.Chat, text string) {
	if _, err := b.Send(b.link.Context(), chat, gateway.Outgoing{Text: text}); err != nil {
		b.link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("Failed to send voice channel notice to chat")
	}
}

// touch updates the room's last activity timestamp.
func (r *room) touch() {
	r.mu.Lock()
	r.active = time.Now()
	r.mu.Unlock()
}

// roomName returns the voice channel name or a fallback label.
func (b *bot) roomName(id string) string {
	if channel, err := b.channel(id); err == nil && channel.Name != "" {
		return channel.Name
	}
	return "the voice channel"
}

// present returns a map of other user IDs currently in r's voice channel to their guild member metadata.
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

// sole returns the user ID if exactly one permitted speaker is in the voice channel, used to attribute unannounced SSRCs.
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

// listener returns a gateway.Person for a voice channel participant with resolved role names.
func (b *bot) listener(server, id string, member *discordgo.Member) gateway.Person {
	person := b.speaker(server, id, member)
	person.Roles = b.roleNames(server, person.Roles)
	return person
}

// speaker builds a gateway.Person for id from member or guild cache/API.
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
	return b.person(member.User, member, false, false)
}

// describe builds a gateway.Room snapshot with sorted participants and speaking indicators.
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
	// Sort participants by name for stable room listings.
	slices.SortFunc(out.People, func(a, b gateway.RoomPerson) int {
		return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return out
}

// Room returns the active voice room for chat's server, if connected.
func (b *bot) Room(chat gateway.Chat) (gateway.Room, bool) {
	r := b.room(chat.Scope)
	if chat.Scope == "" || r == nil || !r.call.Connected() {
		return gateway.Room{}, false
	}
	return b.describe(r), true
}

// attend monitors a voice room: forwarding utterances, sending keepalives, managing echo/barge-in, and disconnecting after idle timeout.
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
				// Interrupt bot playback when a user talks over it, flagging the next utterance as cut.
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

// hang disconnects an idle voice room and notifies its bound chat.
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
	b.note(chat, "Left the voice channel after "+strs.About(idle)+" of silence. Send /voice join to reconnect.")
}

// said downsamples an utterance to 16 kHz mono WAV, saves it, and forwards it to the host.
func (b *bot) said(r *room, chat gateway.Chat, said voice.Utterance) {
	sound := voice.Speech(said.PCM)
	wav := speech.WAV(sound, 16000, 1, 2)
	dir := filepath.Join(b.link.Folder(), "heard")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		b.link.Log().Warn().Err(err).Msg("Failed to save voice channel recording")
		return
	}
	file, err := os.CreateTemp(dir, "said-*.wav")
	if err != nil {
		b.link.Log().Warn().Err(err).Msg("Failed to save voice channel recording")
		return
	}
	_, err = file.Write(wav)
	if closing := file.Close(); err == nil {
		err = closing
	}
	if err != nil {
		os.Remove(file.Name())
		b.link.Log().Warn().Err(err).Msg("Failed to save voice channel recording")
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

// furnish configures mixer volumes and loads the ambient background audio if enabled.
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
				Msg("Failed to load ambient voice audio, falling back to default hum")
		}
	}
	if len(bed) == 0 {
		bed = voice.Hum(humLength)
	}
	mixer.Ambient(bed)
}

// decode converts WAV directly or other audio formats via ffmpeg into 48 kHz stereo PCM.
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
			// Mix channels down to mono for speech synthesis playback.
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
		return nil, errors.New("this audio format is not supported")
	}
	job := b.speech.Job(b.link.Config)
	ffmpeg := job.FFmpeg(ctx)
	if ffmpeg == "" {
		return nil, errors.New("ffmpeg is required to play this audio format in a voice channel, and it is not installed")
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
		return nil, fmt.Errorf("ffmpeg failed to decode audio: %s", speech.Detail(captured, err))
	}
	return os.ReadFile(out)
}

// Talk opens a playback stream for one reply in the voice room bound to chat.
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

// talking streams synthesized speech for one reply to a voice room's mixer.
type talking struct {
	bot  *bot
	room *room
	line *voice.Line

	mu sync.Mutex
	// Upsampler for streaming PCM clips (nil when buffering an encoded audio file).
	samples *voice.Upsampler
	// Buffered bytes and format extension for non-PCM audio files.
	file []byte
	kind string
}

// dropped reports whether this speech stream was interrupted and cut.
func (t *talking) dropped() bool {
	select {
	case <-t.line.Done():
		return true
	default:
		return false
	}
}

// Clip starts a new audio segment (streaming PCM or a buffered file), returning ErrTalkCut if interrupted.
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

// Write appends audio data to the active clip, returning ErrTalkCut if interrupted.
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

// ahead blocks while buffered speech exceeds talkAhead or until the stream or call ends.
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

// played decodes and writes a buffered audio file to the mixer line, aborting immediately if cut (caller holds t.mu).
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
			t.bot.link.Log().Warn().Err(err).Msg("Failed to play speech in voice channel")
		}
		return
	}
	t.line.Write(pcm)
	t.room.touch()
}

func (t *talking) Close(cut bool) error {
	if cut {
		// Cut the mixer line first so any blocked Write unblocks immediately.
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

// Working updates voice activity effects (ambient bed and delayed acknowledgment phrases) while the agent processes a reply.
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

// affirm plays a random configured acknowledgment phrase over the mixer while the agent is still working.
func (b *bot) affirm(r *room) {
	var phrases []string
	for _, phrase := range b.link.Config.GetStringSlice(discordconfig.VoiceAckPhrases) {
		if phrase = strings.TrimSpace(phrase); phrase != "" {
			phrases = append(phrases, phrase)
		}
	}
	// Skip if all configured phrases were cleared.
	if len(phrases) == 0 {
		return
	}
	pcm := b.phrase(b.link.Context(), phrases[rand.IntN(len(phrases))])
	// Skip playback if work already finished or speech playback has started.
	r.mu.Lock()
	working := r.working
	r.mu.Unlock()
	if len(pcm) == 0 || !working || !r.call.Connected() || r.call.Mixer().Voicing() {
		return
	}
	r.call.Mixer().Layer(pcm, ackFade)
	r.touch()
}

// voiceOf returns a cache key covering the settings, voice, model, and speed of provider, the voice that reads replies aloud.
func voiceOf(cfg *config.Config, provider string) string {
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

// phrase synthesizes and caches a 48 kHz stereo PCM clip for text using the current TTS voice.
func (b *bot) phrase(ctx context.Context, text string) []byte {
	cfg := b.link.Config
	provider := speech.Chosen(cfg, speechconfig.TTSProvider)
	if provider == speechconfig.AutoVoice {
		// A clip is kept under the voice Automatic selects, so a clip one voice made is never played once another reads replies.
		if b.speech == nil {
			return nil
		}
		spoken := b.speech.Reading(cfg).Speaking()
		if spoken.Hindrance != nil {
			return nil
		}
		provider = spoken.Name
	}
	key := voiceOf(cfg, provider) + "\x00" + text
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
		b.link.Log().Debug().Str("error", made.Error).Msg("Failed to synthesize voice acknowledgment")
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
		// Clean up any TTS output files created outside the temp directory.
		os.Remove(path)
		if err != nil {
			b.link.Log().Debug().Err(err).Msg("Failed to decode voice acknowledgment")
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

// voiceState handles Discord voice state updates for the bot and channel participants.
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
		receiver.Refresh("voice channel participant changed")
	}
}

// voiceServer forwards Discord voice server updates to the active guild room's call.
func (b *bot) voiceServer(update *discordgo.VoiceServerUpdate) {
	if update == nil {
		return
	}
	if r := b.room(update.GuildID); r != nil {
		r.call.Server(update.Token, update.Endpoint)
	}
}
