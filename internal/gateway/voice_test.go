package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
)

// Speech of the test's own: recordings say what the test wrote them to say, and replies are read into files that name what they say
type voices struct {
	dir string
	// What each recording says by its file's name, a recording missing here failing
	says map[string]string
	// Replies read into files, and those read aloud while written, as the sentences each took
	spoke []string
	read  []*recital
	mute  bool
	// Voice messages made of recordings of another kind
	made []string
}

func (v *voices) Platforms(*config.Config) []Platform { return nil }

// recorded starts each test recording, followed by the recording's name. Its bytes never appear in text, like real audio.
const recorded = "\x01\x02recording "

func (v *voices) Transcribe(_ context.Context, _ *config.Config, path string, _ bool) (string, error) {
	data, _ := os.ReadFile(path)
	said, known := v.says[strings.TrimPrefix(string(data), recorded)]
	if !known {
		return "", errors.New("the recording is no audio")
	}
	return said, nil
}

func (v *voices) Length(context.Context, *config.Config, string) (time.Duration, bool) {
	return 7 * time.Second, true
}

func (v *voices) Speaks(*config.Config) bool { return !v.mute }

func (v *voices) Speak(_ context.Context, _ *config.Config, platform, text string) ([]File, error) {
	v.spoke = append(v.spoke, platform+": "+text)
	path := filepath.Join(v.dir, "reply.ogg")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		return nil, err
	}
	return []File{{Kind: Voice, Name: "reply.ogg", Path: path}}, nil
}

// A voice message of another kind is made of a recording by writing the kind and what the recording holds into a file beside it, as the
// tests know no sound. A recording that holds the word broken is one nothing can be made of
func (v *voices) Voiced(_ context.Context, _ *config.Config, path, format string) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(data), "broken") {
		return "", false
	}
	if strings.HasPrefix(string(data), format+":") {
		return path, true
	}
	made := filepath.Join(v.dir, "made-"+strconv.Itoa(len(v.made))+"."+format)
	if err := os.WriteFile(made, append([]byte(format+":"), data...), 0o600); err != nil {
		return "", false
	}
	v.made = append(v.made, made)
	return made, true
}

func (v *voices) Read(_ context.Context, _ *config.Config, _ string, into Talk) Reading {
	made := &recital{into: into}
	v.read = append(v.read, made)
	return made
}

// A reply read aloud while written, as what it was given
type recital struct {
	into Talk
	did  []string
	// It was ended before all of it was read
	cut bool
}

func (r *recital) Feed(delta string) { r.did = append(r.did, "feed "+delta) }
func (r *recital) Restart()          { r.did = append(r.did, "restart") }
func (r *recital) Flush()            { r.did = append(r.did, "flush") }
func (r *recital) Close(cut bool) {
	r.did, r.cut = append(r.did, "close"), cut
	r.into.Close(cut)
}

// A host with speech and the settings of speech, and a folder recordings are written into
func speaking(t *testing.T, conn Connection) (*Gateway, *Link, *echo, *voices, *config.Config) {
	t.Helper()
	g, link, agent, _, cfg := routed(t)
	if conn != nil {
		link.conn = conn
	}
	none := func(*config.Config) []config.Option { return nil }
	speechconfig.Register(cfg, none, none, none, none, func() []config.Option { return nil })
	speech := &voices{dir: t.TempDir(), says: map[string]string{}}
	g.Register(speech)
	return g, link, agent, speech, cfg
}

// A voice message a user sent, whose recording says the text
func (v *voices) note(t *testing.T, chat Chat, user, name, says string) Message {
	t.Helper()
	path := filepath.Join(v.dir, name)
	if err := os.WriteFile(path, []byte(recorded+name), 0o600); err != nil {
		t.Fatal(err)
	}
	if says != "\x00" {
		v.says[name] = says
	}
	message := wrote(chat, user, "")
	message.ID, message.Files = "m"+name, []File{{Kind: Voice, Name: name, Path: path}}
	return message
}

func TestVoiceMessagesAreHeardAndAnswered(t *testing.T) {
	conn := &forum{}
	g, link, agent, speech, cfg := speaking(t, conn)
	direct := Chat{ID: "u1", Kind: Direct}
	posts := func() []string {
		conn.mu.Lock()
		defer conn.mu.Unlock()
		return slices.Clone(conn.posted)
	}
	answer := func(message Message) string {
		t.Helper()
		talk(t, g, link, message)
		g.catchUp(g.ctx, link, kept(t, g, link, message))
		return agent.heard()
	}
	// The agent reads what the message says, and the words are posted back into the chat
	first := speech.note(t, direct, "u1", "one.ogg", "what is the weather")
	got := answer(first)
	// The recording is kept among the sound of the profile's media caches, where the agent's commands find it
	recording := agent.said().Files[0]
	want := "[The user sent a voice message of 7 seconds, kept at " + recording.Path + ", which says:] \"what is the weather\""
	if got != want || recording.Kind != Voice || filepath.Dir(recording.Path) != filepath.Join(cfg.ProfileDir("default"), "cache", "audio") ||
		!strings.HasSuffix(recording.Path, ".ogg") {
		t.Fatalf("sent %q with %+v", got, recording)
	}
	if said := posts(); len(said) != 2 || said[0] != "u1 🎙️ \"what is the weather\"" || !strings.HasPrefix(said[1], "u1 You said ") {
		t.Fatalf("posted %q", said)
	}
	// A recording no words are heard in says so, as does one nothing could be made of, and neither is posted back
	silent := speech.note(t, direct, "u1", "two.ogg", "")
	if got := answer(silent); !strings.Contains(got, "in which no words could be heard") {
		t.Fatalf("sent %q", got)
	}
	broken := speech.note(t, direct, "u1", "three.ogg", "\x00")
	if got := answer(broken); !strings.Contains(got, "that could not be turned into text. The recording is no audio.") {
		t.Fatalf("sent %q", got)
	}
	if said := posts(); len(said) != 4 {
		t.Fatalf("posted %q", said)
	}
	// A profile that turns no recordings into text names the recording, and one that shows no transcripts posts none
	if err := cfg.Set(speechconfig.STTEnabled, false); err != nil {
		t.Fatal(err)
	}
	plain := speech.note(t, direct, "u1", "four.ogg", "never read")
	if got := answer(plain); got != "[The user sent a voice message of 7 seconds, kept at "+agent.said().Files[0].Path+"]" {
		t.Fatalf("sent %q", got)
	}
	if err := cfg.Set(speechconfig.STTEnabled, true); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(speechconfig.EchoTranscripts, false); err != nil {
		t.Fatal(err)
	}
	before := len(posts())
	answer(speech.note(t, direct, "u1", "five.ogg", "quietly"))
	if said := posts(); len(said) != before+1 {
		t.Fatalf("posted %q", said[before:])
	}
	if len(speech.spoke) != 0 {
		t.Fatalf("read aloud unasked: %q", speech.spoke)
	}
}

func TestRepliesAreReadAloud(t *testing.T) {
	conn := &forum{}
	g, link, agent, speech, cfg := speaking(t, conn)
	direct := Chat{ID: "u1", Kind: Direct}
	sends := func() int {
		conn.mu.Lock()
		defer conn.mu.Unlock()
		return len(conn.posted)
	}
	answer := func(message Message) {
		t.Helper()
		talk(t, g, link, message)
		g.catchUp(g.ctx, link, kept(t, g, link, message))
	}
	command := func(text, want string) {
		t.Helper()
		talk(t, g, link, wrote(direct, "u1", text))
		if !strings.Contains(conn.last(), want) {
			t.Fatalf("%s said %q", text, conn.last())
		}
	}
	if err := cfg.Set(speechconfig.EchoTranscripts, false); err != nil {
		t.Fatal(err)
	}
	// Nothing is read aloud until the chat or the profile asks for it
	answer(speech.note(t, direct, "u1", "one.ogg", "hello"))
	if len(speech.spoke) != 0 {
		t.Fatalf("read aloud unasked: %q", speech.spoke)
	}
	// On, a voice message is answered with one, the text beside it, and what was written is answered in writing
	command("/voice on", "A voice message you send is answered with one.")
	before := sends()
	answer(speech.note(t, direct, "u1", "two.ogg", "tell me more"))
	if len(speech.spoke) != 1 || !strings.HasPrefix(speech.spoke[0], "testapp: You said ") || sends() != before+1 {
		t.Fatalf("read %q in %d posts", speech.spoke, sends()-before)
	}
	if _, err := os.Stat(filepath.Join(speech.dir, "reply.ogg")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the file of a reply read aloud was kept: %v", err)
	}
	answer(wrote(direct, "u1", "typed this time"))
	if len(speech.spoke) != 1 {
		t.Fatalf("a typed message was answered aloud: %q", speech.spoke)
	}
	// With tts every reply is read, unless it carries a recording of its own or the voice can't speak
	command("/voice tts", "Every reply is read aloud")
	command("/voice status", "Voice replies are on for every reply.")
	answer(wrote(direct, "u1", "typed again"))
	if len(speech.spoke) != 2 {
		t.Fatalf("read %q", speech.spoke)
	}
	own := filepath.Join(speech.dir, "song.mp3")
	if err := os.WriteFile(own, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	agent.mu.Lock()
	agent.answer = "Here it is.\nMEDIA:" + own
	agent.mu.Unlock()
	answer(wrote(direct, "u1", "sing"))
	speech.mute = true
	agent.mu.Lock()
	agent.answer = ""
	agent.mu.Unlock()
	answer(wrote(direct, "u1", "and now"))
	speech.mute = false
	if len(speech.spoke) != 2 {
		t.Fatalf("read %q", speech.spoke)
	}
	// Off, and the bare command, which flips the choice and says what there is
	command("/voice off", "Replies come as text alone.")
	answer(speech.note(t, direct, "u1", "three.ogg", "anyone"))
	command("/voice", "Voice replies are on.\n\n- `/voice on`")
	command("/voice", "Voice replies are off.")
	command("/voice loud", "There is no /voice loud.")
	command("/voice join", "has no rooms the bot can talk in")
	if len(speech.spoke) != 2 {
		t.Fatalf("read %q", speech.spoke)
	}
	// A chat that never chose follows the profile, which has every reply read aloud, to what was said and to what was written
	if err := cfg.Set(speechconfig.SpeakReplies, true); err != nil {
		t.Fatal(err)
	}
	other := Chat{ID: "u2", Kind: Direct}
	answer(speech.note(t, other, "u2", "four.ogg", "hi there"))
	answer(wrote(other, "u2", "typed"))
	if len(speech.spoke) != 4 {
		t.Fatalf("read %q", speech.spoke)
	}
	// An app nobody hears a recording on reads nothing aloud, and says so when asked to
	link.Platform.Soundless = true
	answer(wrote(other, "u2", "typed again"))
	talk(t, g, link, wrote(other, "u2", "/voice on"))
	if len(speech.spoke) != 4 || !strings.Contains(conn.last(), "can't play recordings") {
		t.Fatalf("read %q on an app that plays nothing, and said %q", speech.spoke, conn.last())
	}
	link.Platform.Soundless = false
	// The choice is kept with the profile's sessions
	g.mu.Lock()
	g.voiced = nil
	g.mu.Unlock()
	if mode := g.voiceMode(g.ctx, link, direct); mode != voiceOff {
		t.Fatalf("the chat's choice came back as %q", mode)
	}
}

// A connection with a room the bot can sit in, which keeps what is played there
type lounge struct {
	forum
	in     bool
	played []string
	closed []bool
	// The chat what is said in the room goes to, and the stages of the work the room was told of
	bound  Chat
	stages []int
}

func (l *lounge) Join(_ context.Context, chat Chat, person Person) (Room, error) {
	if person.ID == "u9" {
		return Room{}, errors.New("You are in no room. Join one, then send /voice join again")
	}
	l.in, l.bound = true, chat
	return Room{Name: "Lounge", Chat: chat}, nil
}

func (l *lounge) Working(_ context.Context, _ Chat, stage int) { l.stages = append(l.stages, stage) }

func (l *lounge) Leave(context.Context, Chat) (bool, error) {
	was := l.in
	l.in = false
	return was, nil
}

func (l *lounge) Room(Chat) (Room, bool) {
	return Room{Name: "Lounge", People: []RoomPerson{{Name: "Ann", Speaking: true}, {Name: "Bo"}}, Chat: l.bound}, l.in
}

func (l *lounge) Talk(context.Context, Chat) (Talk, bool) { return playing{l}, l.in }

// What plays one reply in the room
type playing struct {
	room *lounge
}

func (p playing) Clip(format string, rate int) error { return nil }

func (p playing) Write(data []byte) error {
	p.room.played = append(p.room.played, string(data))
	return nil
}

func (p playing) Close(cut bool) error {
	p.room.closed = append(p.room.closed, cut)
	return nil
}

func TestRoomsPeopleTalkIn(t *testing.T) {
	conn := &lounge{}
	g, link, agent, speech, cfg := speaking(t, conn)
	group := Chat{ID: "g1", Kind: Group, Scope: "s1"}
	command := func(user, text, want string) {
		t.Helper()
		message := wrote(group, user, text)
		if err := g.converse(g.ctx, link, message, true, nil); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(conn.last(), want) {
			t.Fatalf("%s said %q", text, conn.last())
		}
	}
	command("u9", "/voice join", "You are in no room. Join one, then send /voice join again.")
	command("u1", "/voice leave", "The bot is in no room here.")
	command("u1", "/voice join", "Joined the room **Lounge**.")
	command("u1", "/voice status", "Voice replies are on for every reply.\n\nThe bot is in the room Lounge with 2 people.\n- Ann, speaking now\n- Bo")
	// What is said in the room arrives as a recording, is written into the chat and answered as that user's message
	said := speech.note(t, group, "u1", "said.wav", "what time is it")
	said.Spoken, said.Mentioned = true, true
	heard, ok := g.overheard(g.ctx, link, said)
	if !ok || heard.Text != "what time is it" || len(heard.Files) != 0 || conn.last() != "g1 🎙️ **Person u1:** what time is it" {
		t.Fatalf("heard %+v, %v, wrote %q", heard, ok, conn.last())
	}
	if _, err := os.Stat(said.Files[0].Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the recording was kept: %v", err)
	}
	// Silence, what can't be heard and the same words heard again come to nothing
	for name, says := range map[string]string{"quiet.wav": "", "noise.wav": "\x00", "again.wav": "What time is it?"} {
		again := speech.note(t, group, "u1", name, says)
		again.Spoken = true
		if _, ok := g.overheard(g.ctx, link, again); ok {
			t.Fatalf("%s came to something", name)
		}
	}
	// The reply is read aloud in the room while it is written, and posted in the chat as text alone
	if err := g.converse(g.ctx, link, heard, true, nil); err != nil {
		t.Fatal(err)
	}
	// The session is told of the room with the first message after the bot came into it, and not again while the room stays as it is
	const room = "[You are in the voice room Lounge with 2 people. What people say there reaches you as their messages here, and your " +
		"replies are read aloud to them, so write the way one speaks.\n- Ann, speaking now\n- Bo]\n\n"
	if got := agent.heard(); got != room+"[Person u1] what time is it" {
		t.Fatalf("sent %q", got)
	}
	if said := agent.said(); !said.Spoken || said.Cut {
		t.Fatalf("what was said aloud was sent as %+v", said)
	}
	over := wrote(group, "u1", "and tomorrow")
	over.Spoken, over.Cut = true, true
	if err := g.converse(g.ctx, link, over, true, nil); err != nil {
		t.Fatal(err)
	}
	if got, said := agent.heard(), agent.said(); got != "[Person u1] and tomorrow" || !said.Spoken || !said.Cut {
		t.Fatalf("sent %q as %+v", got, said)
	}
	r := kept(t, g, link, heard)
	f := &follow{link: link, route: r}
	before := len(conn.posted)
	// The room hears that the bot works on the reply: once that it began, once that it takes long, and once that it ended
	g.heard(g.ctx, f, Event{Busy: true})
	g.heard(g.ctx, f, Event{Busy: true})
	g.heard(g.ctx, f, Event{Activity: "Reading a file"})
	g.heard(g.ctx, f, Event{Activity: "Reading another"})
	g.heard(g.ctx, f, Event{Delta: "It is "})
	g.heard(g.ctx, f, Event{Restart: true, Delta: "It is noon."})
	g.heard(g.ctx, f, Event{Message: r.Sent + 1, Text: "It is noon."})
	g.heard(g.ctx, f, Event{Idle: true})
	g.heard(g.ctx, f, Event{Idle: true})
	if !slices.Equal(conn.stages, []int{WorkBegan, WorkLong, WorkEnded}) {
		t.Fatalf("the room was told of the work as %v", conn.stages)
	}
	if len(speech.read) != 1 || !slices.Equal(speech.read[0].did, []string{"feed It is ", "restart", "feed It is noon.", "flush", "close"}) {
		t.Fatalf("read %+v", speech.read)
	}
	if len(speech.spoke) != 0 || len(conn.posted) != before+1 || !slices.Equal(conn.closed, []bool{false}) {
		t.Fatalf("spoke %q, posted %q, closed %v", speech.spoke, conn.posted[before:], conn.closed)
	}
	// A reply that came whole is read whole
	g.heard(g.ctx, f, Event{Message: r.Sent + 1, Text: "Half past."})
	g.heard(g.ctx, f, Event{Idle: true})
	if len(speech.read) != 2 || !slices.Equal(speech.read[1].did, []string{"feed Half past.", "flush", "close"}) {
		t.Fatalf("read %+v", speech.read[len(speech.read)-1])
	}
	// A reply that is stopped is read no further: what was to be read of it is dropped at once
	g.heard(g.ctx, f, Event{Busy: true})
	g.heard(g.ctx, f, Event{Delta: "A long story begins. "})
	g.heard(g.ctx, f, Event{Notice: "Stopped.", Cut: true})
	g.heard(g.ctx, f, Event{Idle: true})
	if last := speech.read[len(speech.read)-1]; !last.cut || !slices.Equal(conn.closed[len(conn.closed)-1:], []bool{true}) {
		t.Fatalf("a stopped reply was read on: %+v, closed %v", last, conn.closed)
	}
	// What someone the profile does not let in says there is not listened to, and nobody is told
	if err := cfg.Set(accessconfig.Of(gatewayconfig.Platform("testapp"), accessconfig.AllowFrom), []string{"u1"}); err != nil {
		t.Fatal(err)
	}
	stranger := speech.note(t, group, "u7", "stranger.wav", "let me in")
	stranger.ID, stranger.Spoken, stranger.Mentioned = "", true, true
	posted := len(conn.posted)
	g.receive(link, stranger)
	if _, err := os.Stat(stranger.Files[0].Path); !errors.Is(err, os.ErrNotExist) || len(conn.posted) != posted {
		t.Fatalf("a stranger was listened to: %v, posted %q", err, conn.posted[posted:])
	}
	// The room is told of from wherever in the server it is asked for, with the chat it answers
	elsewhere := Chat{ID: "g2", Kind: Group, Scope: "s1", Title: "#elsewhere"}
	if err := g.converse(g.ctx, link, wrote(elsewhere, "u1", "/voice status"), true, nil); err != nil {
		t.Fatal(err)
	}
	conn.bound.Title = "#general"
	if err := g.converse(g.ctx, link, wrote(elsewhere, "u1", "/voice status"), true, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(conn.last(), "Speech from the room is transcribed in #general.") {
		t.Fatalf("status elsewhere said %q", conn.last())
	}
	// A room that closed by itself, and one the bot is told to leave, put the chat back to text alone, which the session is told
	link.Hung(group)
	if mode := g.voiceMode(g.ctx, link, group); mode != voiceOff {
		t.Fatalf("after the room closed the chat reads replies %q", mode)
	}
	g.setVoiceMode(g.ctx, link, group, voiceAll)
	command("u1", "/voice leave", "Left the room.")
	if mode := g.voiceMode(g.ctx, link, group); mode != voiceOff || conn.in {
		t.Fatalf("after leaving the chat reads replies %q", mode)
	}
	if err := g.converse(g.ctx, link, wrote(group, "u1", "still there"), true, nil); err != nil {
		t.Fatal(err)
	}
	if got := agent.heard(); got != "[You are in no voice room any more, so your replies are read as text.]\n\n[Person u1] still there" {
		t.Fatalf("after the room was left the session was sent %q", got)
	}
	// A reply nobody hears tells the room nothing of the work on it
	stages := len(conn.stages)
	g.heard(g.ctx, f, Event{Busy: true})
	g.heard(g.ctx, f, Event{Activity: "Reading a file"})
	g.heard(g.ctx, f, Event{Idle: true})
	if len(conn.stages) != stages {
		t.Fatalf("a reply that is not read aloud told the room %v", conn.stages[stages:])
	}
}

func TestTextsThatAreAlike(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want float64
	}{{"abcd", "abcd", 1}, {"abcd", "wxyz", 0}, {"", "", 1}, {"what time is it now", "what time is it", 30.0 / 34}} {
		if got := alike(c.a, c.b); got < c.want-0.001 || got > c.want+0.001 {
			t.Errorf("alike(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

// A connection that tells what each file it was sent held as it was sent
type carrier struct {
	wire
	files []string
}

func (c *carrier) Send(ctx context.Context, chat Chat, message Outgoing) (Sent, error) {
	c.mu.Lock()
	for _, file := range message.Files {
		body, _, err := (&Link{}).Open(ctx, File{Path: file.Path})
		held := "unread"
		if err == nil {
			data := make([]byte, 64)
			n, _ := body.Read(data)
			body.Close()
			held = string(data[:n])
		}
		c.files = append(c.files, file.Kind+" "+file.Name+" "+file.MIME+" "+strconv.FormatInt(file.Size, 10)+" "+held)
	}
	c.mu.Unlock()
	return c.wire.Send(ctx, chat, message)
}

// What the connection was sent since it was last asked
func (c *carrier) sent() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.files
	c.files = nil
	return out
}

func TestVoiceMessagesAreTheKindAnAppPlays(t *testing.T) {
	conn := &carrier{}
	g, link, _, speech, _ := speaking(t, conn)
	chat := Chat{ID: "u1", Kind: Direct}
	file := func(name, holds string) string {
		t.Helper()
		path := filepath.Join(speech.dir, name)
		if err := os.WriteFile(path, []byte(holds), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	song, ready, broken := file("song.mp3", "a song"), file("ready.ogg", "ogg:ready"), file("broken.wav", "broken")
	reply := "Listen. [[audio_as_voice]]\nMEDIA:" + song + "\nMEDIA:" + ready + "\nMEDIA:" + broken
	// An app that plays sound of any kind as a voice message is sent what the reply named
	if _, err := g.post(g.ctx, link, chat, reply, "", false); err != nil {
		t.Fatal(err)
	}
	if got := conn.sent(); !slices.Equal(got, []string{"voice song.mp3  6 a song", "voice ready.ogg  9 ogg:ready", "voice broken.wav  6 broken"}) {
		t.Fatalf("an app that plays any sound was sent %q", got)
	}
	// An app that plays one kind is sent that kind: what is of another is made into it, what is of it already goes as it is, and so
	// does what nothing can be made of
	link.Platform.VoiceFormat = "ogg"
	if _, err := g.post(g.ctx, link, chat, reply, "", false); err != nil {
		t.Fatal(err)
	}
	if got := conn.sent(); !slices.Equal(got, []string{"voice song.ogg audio/ogg 10 ogg:a song", "voice ready.ogg audio/ogg 9 ogg:ready",
		"voice broken.wav  6 broken"}) {
		t.Fatalf("an app that plays Ogg was sent %q", got)
	}
	// What was made is gone once it was sent, and what the reply named stays
	if len(speech.made) != 1 {
		t.Fatalf("%d voice messages were made", len(speech.made))
	}
	if _, err := os.Stat(speech.made[0]); !os.IsNotExist(err) {
		t.Errorf("a voice message made to be sent was kept: %v", err)
	}
	for _, path := range []string{song, ready, broken} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("a file the reply named went: %v", err)
		}
	}
	// A recording longer than the app plays as a voice message is left the kind it is
	link.Platform.VoiceLongest = 5 * time.Second
	if _, err := g.post(g.ctx, link, chat, "[[audio_as_voice]] MEDIA:"+song, "", false); err != nil {
		t.Fatal(err)
	}
	if got := conn.sent(); !slices.Equal(got, []string{"voice song.mp3  6 a song"}) || len(speech.made) != 1 {
		t.Fatalf("a recording too long to be a voice message was sent as %q", got)
	}
	link.Platform.VoiceLongest = 10 * time.Second
	// Sound a reply names without asking for a voice message goes as the sound it is
	if _, err := g.post(g.ctx, link, chat, "MEDIA:"+song, "", false); err != nil {
		t.Fatal(err)
	}
	if got := conn.sent(); !slices.Equal(got, []string{"audio song.mp3  6 a song"}) {
		t.Fatalf("sound nobody asked to hear as a voice message was sent as %q", got)
	}
	// A reply read aloud is a voice message whatever it was read into
	link.Platform.VoiceFormat = ".M4A"
	if _, _, err := g.posts(g.ctx, link, chat, "Hello.", sending{role: Answer}, File{Kind: Audio, Name: "reply.mp3", Path: song}); err != nil {
		t.Fatal(err)
	}
	if got := conn.sent(); !slices.Equal(got, []string{"voice reply.m4a audio/mp4 10 m4a:a song"}) {
		t.Fatalf("a reply read aloud was sent as %q", got)
	}
	// A recording kept at an address is read to be made into a voice message, where the address may be read
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("far sound")) }))
	defer server.Close()
	link.Platform.VoiceFormat = "amr"
	far := "[[audio_as_voice]] MEDIA:" + server.URL + "/far.mp3"
	if _, err := g.post(g.ctx, link, chat, far, "", false); err != nil {
		t.Fatal(err)
	}
	if got := conn.sent(); !slices.Equal(got, []string{"voice far.mp3  0 unread"}) {
		t.Fatalf("a recording of a private network was sent as %q", got)
	}
	link.Config = link.Config.With(&config.Layer{Values: map[string]any{webconfig.PrivateURLs: true}})
	if _, err := g.post(g.ctx, link, chat, far, "", false); err != nil {
		t.Fatal(err)
	}
	if got := conn.sent(); !slices.Equal(got, []string{"voice far.amr audio/amr 13 amr:far sound"}) {
		t.Fatalf("a recording kept at an address was sent as %q", got)
	}
	left, _ := filepath.Glob(filepath.Join(terminal.Scratch(link.Config.ProfileDir("default")), "icebath-voice-*"))
	if len(left) != 0 {
		t.Errorf("what was read to make a voice message was kept: %q", left)
	}
}
