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

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	discordconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/discord/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/discord/voice"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/discord/voice/voicetest"
	"github.com/nickheyer/icebath/v2/internal/speech"
)

// Calls that are on no end to end encryption, as the stand-in voice server has them
type unkeyed struct{}

func (unkeyed) Version() int { return 0 }

func (unkeyed) Open(int, string, string) (voice.Session, error) { return nil, io.EOF }

// Discord as the bot's own gateway and its web requests: what the bot is told of voice comes back as Discord's events, and what it
// posts is kept
type discord struct {
	bot    *bot
	server *voicetest.Server
	mu     sync.Mutex
	posted []string
}

func (d *discord) Voice(server, channel string, mute, deaf bool) error {
	// Discord may answer before the telling returns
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

// Waits until the bot posted something that holds the words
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
			t.Fatalf("the bot never wrote %q, only %s", words, posted)
		}
	}
}

// A bot in a server with a voice channel Ada sits in, a stand-in voice server behind it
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

// Lets everyone in the server talk in its voice channels
func permit(t *testing.T, b *bot) {
	t.Helper()
	if err := b.session.State.RoleAdd("g", &discordgo.Role{ID: "g", Permissions: discordgo.PermissionVoiceConnect | discordgo.PermissionVoiceSpeak}); err != nil {
		t.Fatal(err)
	}
}

// One frame of sound at the rate, every sample the same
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
	var _ gateway.Caller = b
	var _ gateway.Talker = b
	var _ gateway.Worker = b
	// A join needs a server, the person in one of its voice channels, and the bot let into that channel
	for person, where := range map[string]gateway.Chat{"7": {ID: "d", Kind: gateway.Direct}, "9": chat} {
		if _, err := b.Join(ctx, where, gateway.Person{ID: person}); err == nil || !strings.Contains(err.Error(), "/voice join") {
			t.Fatalf("%s joined from %+v: %v", person, where, err)
		}
	}
	if _, err := b.Join(ctx, chat, ada); err == nil || !strings.Contains(err.Error(), "Connect and Speak") || !strings.Contains(err.Error(), "Lounge") {
		t.Fatalf("a bot that may not talk joined: %v", err)
	}
	if _, in := b.Room(chat); in {
		t.Fatal("a bot that joined nothing is in a room")
	}
	if _, talks := b.Talk(ctx, chat); talks {
		t.Fatal("a bot that joined nothing talks")
	}
	permit(t, b)
	// A recording left from before icebath stopped is let go once the first room is joined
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
		t.Fatalf("a recording nobody will hand on was kept: %v", err)
	}
	if room.Name != "Lounge" || len(room.People) != 1 || room.People[0].Name != "Countess" || room.Chat.ID != "c" {
		t.Fatalf("joined %+v", room)
	}
	if said := server.Opened(0); said["server_id"] != "g" || said["user_id"] != "1" || said["token"] != "token-1" {
		t.Fatalf("the bot said of itself %v", said)
	}
	if again, in := b.Room(gateway.Chat{ID: "t", Scope: "g"}); !in || again.Name != "Lounge" {
		t.Fatalf("the room of the server is %+v, %v", again, in)
	}
	if _, in := b.Room(gateway.Chat{ID: "x", Scope: "other"}); in {
		t.Fatal("the bot is in a room of a server it never joined")
	}
	// What a person says there arrives as a recording of theirs in the chat, marked as spoken to the bot
	frames := make([][]byte, 30)
	for i := range frames {
		frames[i] = voicetest.Packed(4000)
	}
	server.Say(42, "7", frames...)
	spoken := heard.Next(t)
	if !spoken.Spoken || !spoken.Mentioned || spoken.Cut || spoken.Chat.ID != "c" || spoken.From.ID != "7" || spoken.From.Name != "Countess" ||
		len(spoken.From.Roles) != 1 || len(spoken.Files) != 1 || spoken.Files[0].Kind != gateway.Voice {
		t.Fatalf("what was said arrived as %+v", spoken)
	}
	wave, err := speech.ReadWave(spoken.Files[0].Path)
	if err != nil || wave.Rate != 16000 || wave.Channels != 1 || wave.Width != 2 || len(wave.Frames) != 30*320*2 ||
		int16(binary.LittleEndian.Uint16(wave.Frames[len(wave.Frames)/2:])) != 4000 || spoken.Files[0].Seconds != 0.6 {
		t.Fatalf("the recording is %+v of %v seconds, %v", wave, spoken.Files[0].Seconds, err)
	}
	os.Remove(spoken.Files[0].Path)
	// A reply is played in the room as it is made: samples as they come, and a file once it is whole
	if _, talks := b.Talk(ctx, gateway.Chat{ID: "elsewhere", Scope: "g"}); talks {
		t.Fatal("a chat the room does not answer is read aloud there")
	}
	talk, talks := b.Talk(ctx, gateway.Chat{ID: "c", Thread: "t", Scope: "g"})
	if !talks {
		t.Fatal("the chat of the room is not read aloud there")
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
			t.Fatalf("packet %d of the reply carried %v, not %v", i, played[i][12:], want)
		}
	}
	// A reply that is cut is not played at all
	cut, _ := b.Talk(ctx, chat)
	cut.Clip("wav", 0)
	cut.Write(speech.WAV(flat(3000, 16000), 16000, 1, 2))
	cut.Close(true)
	if !server.Quiet(300 * time.Millisecond) {
		t.Fatal("a reply that was cut plays")
	}
	// A voice that makes speech faster than it is said waits once the room holds enough ahead, and a cut ends the wait
	long, _ := b.Talk(ctx, chat)
	long.Clip("pcm", 48000)
	written := make(chan struct{})
	go func() {
		long.Write(make([]byte, 21*48000*2))
		close(written)
	}()
	select {
	case <-written:
		t.Fatal("speech far ahead of what plays was not waited with")
	case <-time.After(300 * time.Millisecond):
	}
	long.Close(true)
	select {
	case <-written:
	case <-time.After(voicetest.Patience):
		t.Fatal("a cut left a write waiting")
	}
	long.Write(flat(9, 48000))
	long.Clip("wav", 0)
	for deadline := time.Now().Add(voicetest.Patience); !server.Quiet(300 * time.Millisecond); {
		if time.Now().After(deadline) {
			t.Fatal("a reply that was cut plays on")
		}
	}
	// While the bot works on a reply the background plays, a short word is said once the work takes long, and both end with the work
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
		t.Fatal("the bot never said that it works")
	}
	b.Working(ctx, chat, gateway.WorkEnded)
	for deadline := time.Now().Add(voicetest.Patience); !server.Quiet(300 * time.Millisecond); {
		if time.Now().After(deadline) {
			t.Fatal("the background plays on after the work ended")
		}
	}
	// Leaving hands on what was said and not handed on yet, and the bot is in no room after it. The bot hears again a moment after it
	// spoke, which is waited for
	time.Sleep(time.Second)
	server.Say(42, "", frames...)
	time.Sleep(300 * time.Millisecond)
	if left, err := b.Leave(ctx, gateway.Chat{ID: "t", Scope: "g"}); !left || err != nil {
		t.Fatalf("left %v, %v", left, err)
	}
	if last := heard.Next(t); !last.Spoken || last.From.ID != "7" {
		t.Fatalf("what was said last arrived as %+v", last)
	} else {
		os.Remove(last.Files[0].Path)
	}
	if _, in := b.Room(chat); in {
		t.Fatal("a bot that left is in a room")
	}
	if left, _ := b.Leave(ctx, chat); left {
		t.Fatal("a bot in no room left one")
	}
	fake.mu.Lock()
	posted := len(fake.posted)
	fake.mu.Unlock()
	if posted != 0 {
		t.Fatalf("a bot that was asked to leave wrote %v", fake.posted)
	}
	// A bot taken out of its channel tells the chat, which goes back to text
	if _, err := b.Join(ctx, chat, ada); err != nil {
		t.Fatal(err)
	}
	b.voiceState(&discordgo.VoiceStateUpdate{VoiceState: &discordgo.VoiceState{GuildID: "g", UserID: "1"}})
	fake.wrote(t, "out of the voice channel")
	if _, in := b.Room(chat); in {
		t.Fatal("a bot taken out of its channel is in a room")
	}
}

func TestVoiceChannelsGoQuiet(t *testing.T) {
	// The shortest stay the setting takes
	b, _, fake, _ := voiced(t, map[string]any{discordconfig.VoiceIdle: time.Second})
	permit(t, b)
	chat := gateway.Chat{ID: "c", Kind: gateway.Channel, Scope: "g"}
	if _, err := b.Join(context.Background(), chat, gateway.Person{ID: "7"}); err != nil {
		t.Fatal(err)
	}
	// A room the bot works on a reply for is not quiet, however long the work takes
	b.Working(context.Background(), chat, gateway.WorkBegan)
	time.Sleep(2200 * time.Millisecond)
	if _, in := b.Room(chat); !in {
		t.Fatal("the bot left a room it was working on a reply for")
	}
	b.Working(context.Background(), chat, gateway.WorkEnded)
	// Nothing is said for longer than the profile has the bot stay, so it leaves and says so
	fake.wrote(t, "nothing was said there")
	if _, in := b.Room(chat); in {
		t.Fatal("a bot that left a quiet room is in it")
	}
}

func TestSoundOfAnyKind(t *testing.T) {
	b, _ := offline(t, nil)
	// A recording of two sides becomes one voice at the rate of a call, and what is no recording needs a program this bot has none of
	stereo := make([]byte, 0, 8)
	for _, sample := range []int16{100, 300, 500, 700} {
		stereo = binary.LittleEndian.AppendUint16(stereo, uint16(sample))
	}
	pcm, err := b.decode(context.Background(), speech.WAV(stereo, 48000, 2, 2), "WAV")
	if err != nil || len(pcm) != 8 || int16(binary.LittleEndian.Uint16(pcm[4:])) != 200 {
		t.Fatalf("decoded %v, %v", pcm, err)
	}
	if _, err := b.decode(context.Background(), []byte("ID3 not sound"), "mp3"); err == nil {
		t.Fatal("sound of a kind nothing here reads was decoded")
	}
}
