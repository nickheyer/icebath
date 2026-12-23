package gateway

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	discordconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/discord/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/discord/voice"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/discord/voice/voicetest"
	"github.com/lotekrelay/icebath/v2/internal/speech"
)

// unkeyed disables E2EE for voice gateway tests against the mock server.
type unkeyed struct{}

func (unkeyed) Version() int { return 0 }

func (unkeyed) Open(int, string, string) (voice.Session, error) { return nil, io.EOF }

// discord simulates Discord gateway voice events and HTTP message requests for voice tests.
type discord struct {
	bot    *bot
	server *voicetest.Server
	mu     sync.Mutex
	posted []string
}

func (d *discord) Voice(server, channel string, mute, deaf bool) error {
	// Discord may deliver voice events before ChannelVoiceJoinManual returns.
	d.bot.voiceState(&discordgo.VoiceStateUpdate{VoiceState: &discordgo.VoiceState{GuildID: server, ChannelID: channel, UserID: "1",
		SessionID: "session-1"}})
	if channel != "" {
		d.bot.voiceServer(&discordgo.VoiceServerUpdate{GuildID: server, Token: "token-1", Endpoint: d.server.Endpoint()})
	}
	return nil
}

func (d *discord) RoundTrip(request *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(request.Body)
	d.mu.Lock()
	d.posted = append(d.posted, request.URL.Path+" "+string(body))
	d.mu.Unlock()
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"id":"m100","channel_id":"c"}`)), Request: request}, nil
}

// wrote waits until a recorded HTTP request contains text.
func (d *discord) wrote(t *testing.T, words string) {
	t.Helper()
	for deadline := time.Now().Add(voicetest.Patience); ; time.Sleep(10 * time.Millisecond) {
		d.mu.Lock()
		posted := strings.Join(d.posted, "\n")
		d.mu.Unlock()
		if strings.Contains(posted, words) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("bot never posted %q; got: %s", words, posted)
		}
	}
}

// voiced sets up a test bot connected to a mock voice server with user Ada in voice channel Lounge.
func voiced(t *testing.T, values map[string]any) (*bot, *gatewaytest.Heard, *discord, *voicetest.Server) {
	t.Helper()
	settings := map[string]any{discordconfig.VoiceLead: time.Duration(0)}
	for key, value := range values {
		settings[key] = value
	}
	b, heard := offline(t, settings)
	server := voicetest.Start(t)
	fake := &discord{bot: b, server: server}
	b.main, b.codec = fake, &voice.Codec{Encoder: func() (voice.Encoder, error) { return voicetest.Codec{}, nil },
		Decoder: func() (voice.Decoder, error) { return voicetest.Codec{}, nil }}
	b.session.Dialer, b.session.Client = server.Dialer(), &http.Client{Transport: fake}
	daveLoading.Lock()
	before := daveLoaded
	daveLoaded = unkeyed{}
	daveLoading.Unlock()
	t.Cleanup(func() {
		b.hangUp()
		daveLoading.Lock()
		daveLoaded = before
		daveLoading.Unlock()
	})
	if err := b.session.State.ChannelAdd(&discordgo.Channel{ID: "v", GuildID: "g", Name: "Lounge", Type: discordgo.ChannelTypeGuildVoice}); err != nil {
		t.Fatal(err)
	}
	guild, err := b.session.State.Guild("g")
	if err != nil {
		t.Fatal(err)
	}
	b.session.State.Lock()
	guild.VoiceStates = append(guild.VoiceStates, &discordgo.VoiceState{GuildID: "g", ChannelID: "v", UserID: "7",
		Member: &discordgo.Member{GuildID: "g", Nick: "Countess", Roles: []string{"r1"}, User: &discordgo.User{ID: "7", Username: "ada"}}})
	b.session.State.Unlock()
	return b, heard, fake, server
}

// permit grants Connect and Speak permissions in the test guild.
func permit(t *testing.T, b *bot) {
	t.Helper()
	if err := b.session.State.RoleAdd("g", &discordgo.Role{ID: "g", Permissions: discordgo.PermissionVoiceConnect | discordgo.PermissionVoiceSpeak}); err != nil {
		t.Fatal(err)
	}
}

// flat returns one 20 ms frame of constant PCM sample values at rate.
func flat(sample int16, rate int) []byte {
	out := make([]byte, 0, rate/50*2)
	for range rate / 50 {
		out = binary.LittleEndian.AppendUint16(out, uint16(sample))
	}
	return out
}

func TestVoiceChannels(t *testing.T) {
	b, heard, fake, server := voiced(t, map[string]any{discordconfig.VoiceEffects: true, discordconfig.VoiceAmbient: true,
		discordconfig.VoiceAckPhrases: []string{"Hold on."}})
	ctx := context.Background()
	chat := gateway.Chat{ID: "c", Kind: gateway.Channel, Title: "#general", Scope: "g"}
	ada := gateway.Person{ID: "7", Name: "Countess"}
	_, asCaller := any(b).(gateway.Caller)
	_, asTalker := any(b).(gateway.Talker)
	_, asWorker := any(b).(gateway.Worker)
	if !asCaller || !asTalker || !asWorker {
		t.Fatalf("the chat app is a gateway.Caller %t, a gateway.Talker %t and a gateway.Worker %t, want all three", asCaller, asTalker,
			asWorker)
	}
	// Join requires a guild chat, a user in a voice channel, and Connect/Speak permissions.
	for person, where := range map[string]gateway.Chat{"7": {ID: "d", Kind: gateway.Direct}, "9": chat} {
		if _, err := b.Join(ctx, where, gateway.Person{ID: person}); err == nil || !strings.Contains(err.Error(), "/voice join") {
			t.Fatalf("Join(%s, %+v) should fail: %v", person, where, err)
		}
	}
	if _, err := b.Join(ctx, chat, ada); err == nil || !strings.Contains(err.Error(), "Connect and Speak") || !strings.Contains(err.Error(), "Lounge") {
		t.Fatalf("Join without permissions should fail: %v", err)
	}
	if _, in := b.Room(chat); in {
		t.Fatal("Room should be false before joining")
	}
	if _, talks := b.Talk(ctx, chat); talks {
		t.Fatal("Talk should be false before joining")
	}
	permit(t, b)
	// Stale recordings from a prior process are cleaned up on the first join.
	stale := filepath.Join(b.link.Folder(), "heard", "said-old.wav")
	if err := os.MkdirAll(filepath.Dir(stale), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte("RIFF"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(stale, time.Now().Add(-2*time.Hour), time.Now().Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	room, err := b.Join(ctx, chat, ada)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale recording was not removed: %v", err)
	}
	if room.Name != "Lounge" || len(room.People) != 1 || room.People[0].Name != "Countess" || room.Chat.ID != "c" {
		t.Fatalf("unexpected room: %+v", room)
	}
	if said := server.Opened(0); said["server_id"] != "g" || said["user_id"] != "1" || said["token"] != "token-1" {
		t.Fatalf("unexpected identify payload: %v", said)
	}
	if again, in := b.Room(gateway.Chat{ID: "t", Scope: "g"}); !in || again.Name != "Lounge" {
		t.Fatalf("unexpected room for server: %+v, %v", again, in)
	}
	if _, in := b.Room(gateway.Chat{ID: "x", Scope: "other"}); in {
		t.Fatal("Room returned true for an unjoined guild")
	}
	// User speech arrives as a voice message with the speaker's roles and 16 kHz mono WAV audio.
	frames := make([][]byte, 30)
	for i := range frames {
		frames[i] = voicetest.Packed(4000)
	}
	server.Say(42, "7", frames...)
	spoken := heard.Next(t)
	if !spoken.Spoken || !spoken.Mentioned || spoken.Cut || spoken.Chat.ID != "c" || spoken.From.ID != "7" || spoken.From.Name != "Countess" ||
		len(spoken.From.Roles) != 1 || len(spoken.Files) != 1 || spoken.Files[0].Kind != gateway.Voice {
		t.Fatalf("unexpected spoken message: %+v", spoken)
	}
	recorded, err := os.ReadFile(spoken.Files[0].Path)
	if err != nil {
		t.Fatal(err)
	}
	wave, err := speech.ParseWave(recorded)
	if err != nil || wave.Rate != 16000 || wave.Channels != 1 || wave.Width != 2 || len(wave.Frames) != 30*320*2 ||
		int16(binary.LittleEndian.Uint16(wave.Frames[len(wave.Frames)/2:])) != 4000 || spoken.Files[0].Seconds != 0.6 {
		t.Fatalf("unexpected recording: %+v (%v seconds), err=%v", wave, spoken.Files[0].Seconds, err)
	}
	os.Remove(spoken.Files[0].Path)
	// Replies play in the bound chat: streaming PCM immediately and WAV files once decoded.
	if _, talks := b.Talk(ctx, gateway.Chat{ID: "elsewhere", Scope: "g"}); talks {
		t.Fatal("Talk returned true for an unbound chat")
	}
	talk, talks := b.Talk(ctx, gateway.Chat{ID: "c", Thread: "t", Scope: "g"})
	if !talks {
		t.Fatal("Talk returned false for the bound chat")
	}
	if err := talk.Clip("pcm", 24000); err != nil {
		t.Fatal(err)
	}
	talk.Write(flat(1000, 24000))
	talk.Clip("wav", 0)
	talk.Write(speech.WAV(flat(2000, 16000), 16000, 1, 2))
	talk.Close(false)
	played := server.Played(7)
	for i, want := range [][]byte{voicetest.Packed(1000), voicetest.Packed(2000), {0xf8, 0xff, 0xfe}} {
		if !bytes.Equal(played[i][12:], want) {
			t.Fatalf("packet %d = %v, want %v", i, played[i][12:], want)
		}
	}
	// Interrupted replies discard buffered audio without playing.
	cut, _ := b.Talk(ctx, chat)
	cut.Clip("wav", 0)
	cut.Write(speech.WAV(flat(3000, 16000), 16000, 1, 2))
	cut.Close(true)
	if !server.Quiet(300 * time.Millisecond) {
		t.Fatal("cut reply played audio")
	}
	// Fast synthesis blocks once buffered audio exceeds talkAhead and unblocks immediately on cut.
	long, _ := b.Talk(ctx, chat)
	long.Clip("pcm", 48000)
	written := make(chan struct{})
	go func() {
		long.Write(make([]byte, 21*48000*2))
		close(written)
	}()
	select {
	case <-written:
		t.Fatal("Write did not block past talkAhead")
	case <-time.After(300 * time.Millisecond):
	}
	long.Close(true)
	select {
	case <-written:
	case <-time.After(voicetest.Patience):
		t.Fatal("Close(true) did not unblock Write")
	}
	long.Write(flat(9, 48000))
	long.Clip("wav", 0)
	for deadline := time.Now().Add(voicetest.Patience); !server.Quiet(300 * time.Millisecond); {
		if time.Now().After(deadline) {
			t.Fatal("cut reply kept playing")
		}
	}
	// Ambient bed plays while working, an acknowledgment phrase plays on WorkLong, and both stop on WorkEnded.
	b.mu.Lock()
	b.acks = map[string][]byte{"\x00Hold on.": bytes.Repeat(flat(8000, 96000), 3)}
	b.mu.Unlock()
	b.Working(ctx, chat, gateway.WorkBegan)
	server.Played(15)
	b.Working(ctx, chat, gateway.WorkLong)
	acknowledged := false
	for deadline := time.Now().Add(voicetest.Patience); !acknowledged && time.Now().Before(deadline); {
		sample := server.Played(1)[0][12:]
		acknowledged = len(sample) == 3 && int16(binary.LittleEndian.Uint16(sample[1:])) > 4000
	}
	if !acknowledged {
		t.Fatal("acknowledgment phrase was not played")
	}
	b.Working(ctx, chat, gateway.WorkEnded)
	for deadline := time.Now().Add(voicetest.Patience); !server.Quiet(300 * time.Millisecond); {
		if time.Now().After(deadline) {
			t.Fatal("ambient bed kept playing after WorkEnded")
		}
	}
	// Leave flushes buffered utterances and clears the active room. Wait past the echo-suppression window first.
	time.Sleep(time.Second)
	server.Say(42, "", frames...)
	time.Sleep(300 * time.Millisecond)
	if left, err := b.Leave(ctx, gateway.Chat{ID: "t", Scope: "g"}); !left || err != nil {
		t.Fatalf("Leave = %v, %v", left, err)
	}
	if last := heard.Next(t); !last.Spoken || last.From.ID != "7" {
		t.Fatalf("unexpected flushed utterance: %+v", last)
	} else {
		os.Remove(last.Files[0].Path)
	}
	if _, in := b.Room(chat); in {
		t.Fatal("Room still returned true after Leave")
	}
	if left, _ := b.Leave(ctx, chat); left {
		t.Fatal("Leave returned true when not in a room")
	}
	fake.mu.Lock()
	posted := len(fake.posted)
	fake.mu.Unlock()
	if posted != 0 {
		t.Fatalf("Leave unexpectedly posted notices: %v", fake.posted)
	}
	// Unexpected disconnection notifies the chat that replies return to text only.
	if _, err := b.Join(ctx, chat, ada); err != nil {
		t.Fatal(err)
	}
	b.voiceState(&discordgo.VoiceStateUpdate{VoiceState: &discordgo.VoiceState{GuildID: "g", UserID: "1"}})
	fake.wrote(t, "left the voice channel")
	if _, in := b.Room(chat); in {
		t.Fatal("Room still returned true after disconnect")
	}
}

func TestVoiceChannelsGoQuiet(t *testing.T) {
	// Minimum idle duration for the test.
	b, _, fake, _ := voiced(t, map[string]any{discordconfig.VoiceIdle: time.Second})
	permit(t, b)
	chat := gateway.Chat{ID: "c", Kind: gateway.Channel, Scope: "g"}
	if _, err := b.Join(context.Background(), chat, gateway.Person{ID: "7"}); err != nil {
		t.Fatal(err)
	}
	// Active reply generation prevents idle disconnect.
	b.Working(context.Background(), chat, gateway.WorkBegan)
	time.Sleep(2200 * time.Millisecond)
	if _, in := b.Room(chat); !in {
		t.Fatal("bot left voice room while working on a reply")
	}
	b.Working(context.Background(), chat, gateway.WorkEnded)
	// Once idle past VoiceIdle, the bot leaves and notifies the chat.
	fake.wrote(t, "of silence")
	if _, in := b.Room(chat); in {
		t.Fatal("bot still in room after idle disconnect")
	}
}

func TestSoundOfAnyKind(t *testing.T) {
	b, _ := offline(t, nil)
	// Stereo WAV downmixes to mono 48 kHz. Non-WAV formats fail without ffmpeg.
	stereo := make([]byte, 0, 8)
	for _, sample := range []int16{100, 300, 500, 700} {
		stereo = binary.LittleEndian.AppendUint16(stereo, uint16(sample))
	}
	pcm, err := b.decode(context.Background(), speech.WAV(stereo, 48000, 2, 2), "WAV")
	if err != nil || len(pcm) != 8 || int16(binary.LittleEndian.Uint16(pcm[4:])) != 200 {
		t.Fatalf("decoded %v, err=%v", pcm, err)
	}
	if _, err := b.decode(context.Background(), []byte("ID3 not sound"), "mp3"); err == nil {
		t.Fatal("expected error decoding mp3 without ffmpeg")
	}
}
