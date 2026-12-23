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

	"github.com/lotekrelay/icebath/v2/internal/config"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
)

// voices is a test speech engine. Each recording says the words that the test set for it, and Speak writes each reply into a file that
// contains the reply text
type voices struct {
	dir string
	// says maps each recording file name to its words. Transcribe fails for a recording that is missing from the map
	says map[string]string
	// spoke lists each reply that Speak read into files, with its platform, and read lists each reading for a reply read aloud while the
	// agent wrote it. mute makes Speaks report false
	spoke []string
	read  []*recital
	mute  bool
	// made lists the voice message files that Voiced converted from another format
	made []string
}

func (v *voices) Platforms(*config.Config) []Platform { return nil }

// recorded starts each test recording, followed by the recording's name. Its bytes never appear in text, like real audio.
const recorded = "\x01\x02recording "

func (v *voices) Transcribe(_ context.Context, _ *config.Config, path string, _ bool) (string, error) {
	data, _ := os.ReadFile(path)
	said, known := v.says[strings.TrimPrefix(string(data), recorded)]
	if !known {
		return "", errors.New("the recording has no audio")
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

// Voiced converts a recording by writing the format and the recording bytes into a new file beside it, because the tests have no real
// sound. A recording that already starts with the format prefix comes back unchanged, and a recording that contains the word broken
// cannot be converted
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

// recital is a test Reading that records each call it receives
type recital struct {
	into Talk
	did  []string
	// cut reports whether Close cut the reading short
	cut bool
}

func (r *recital) Feed(delta string) { r.did = append(r.did, "feed "+delta) }
func (r *recital) Restart()          { r.did = append(r.did, "restart") }
func (r *recital) Flush()            { r.did = append(r.did, "flush") }
func (r *recital) Close(cut bool) {
	r.did, r.cut = append(r.did, "close"), cut
	r.into.Close(cut)
}

// speaking returns a routed test host with a test speech engine and the speech settings. The engine writes recordings into a temporary
// folder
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

// note writes a recording file named name and returns a voice message from user in chat that carries the recording. Transcribe returns
// says for that recording, and fails when says is \x00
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
	// Deliver transcript to the agent and echo it to the chat.
	first := speech.note(t, direct, "u1", "one.ogg", "what is the weather")
	got := answer(first)
	// Recordings are kept by their bytes in the profile's retained inputs folder, which the note names.
	recording := agent.said().Files[0]
	want := "\"what is the weather\"\n[Voice message of 7 seconds, kept at " + recording.Path + "]"
	if got != want || recording.Kind != Voice || filepath.Dir(filepath.Dir(recording.Path)) != retainedRoot(cfg) ||
		!strings.HasSuffix(recording.Path, ".ogg") {
		t.Fatalf("sent %q with %+v", got, recording)
	}
	if said := posts(); len(said) != 2 || said[0] != "u1 🎙️ \"what is the weather\"" || !strings.HasPrefix(said[1], "u1 You said ") {
		t.Fatalf("posted %q", said)
	}
	// Empty transcripts and transcription errors are reported to the agent without echoing to chat.
	silent := speech.note(t, direct, "u1", "two.ogg", "")
	if got := answer(silent); !strings.Contains(got, "no speech detected") {
		t.Fatalf("sent %q", got)
	}
	broken := speech.note(t, direct, "u1", "three.ogg", "\x00")
	if got := answer(broken); !strings.Contains(got, "which could not be transcribed automatically]") {
		t.Fatalf("sent %q", got)
	}
	if said := posts(); len(said) != 4 {
		t.Fatalf("posted %q", said)
	}
	// When STT is disabled, send the path without a transcript; when EchoTranscripts is disabled, omit the chat echo.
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
	// Nothing is read aloud until enabled by chat or profile settings.
	answer(speech.note(t, direct, "u1", "one.ogg", "hello"))
	if len(speech.spoke) != 0 {
		t.Fatalf("read aloud unasked: %q", speech.spoke)
	}
	// /voice on answers voice messages with voice + text, and typed messages with text only.
	command("/voice on", "voice messages receive voice replies.")
	before := sends()
	answer(speech.note(t, direct, "u1", "two.ogg", "tell me more"))
	if len(speech.spoke) != 1 || !strings.HasPrefix(speech.spoke[0], "testapp: You said ") || sends() != before+1 {
		t.Fatalf("read %q in %d posts", speech.spoke, sends()-before)
	}
	if _, err := os.Stat(filepath.Join(speech.dir, "reply.ogg")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary speech file was not removed: %v", err)
	}
	answer(wrote(direct, "u1", "typed this time"))
	if len(speech.spoke) != 1 {
		t.Fatalf("typed message was spoken aloud: %q", speech.spoke)
	}
	// /voice tts speaks every reply except those with audio attachments or when TTS is disabled.
	command("/voice tts", "All replies will now be spoken aloud")
	command("/voice status", "Voice replies are on for all replies.")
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
	// Test /voice off, toggle with no argument, unknown argument, and join without voice room support.
	command("/voice off", "replies are text only.")
	answer(speech.note(t, direct, "u1", "three.ogg", "anyone"))
	command("/voice", "Voice replies are on.\n\n- `/voice on`")
	command("/voice", "Voice replies are off.")
	command("/voice loud", "Unknown option /voice loud.")
	command("/voice join", "does not support voice rooms")
	if len(speech.spoke) != 2 {
		t.Fatalf("read %q", speech.spoke)
	}
	// Chats without an explicit mode inherit profile-level TTS settings.
	if err := cfg.Set(speechconfig.SpeakReplies, true); err != nil {
		t.Fatal(err)
	}
	other := Chat{ID: "u2", Kind: Direct}
	answer(speech.note(t, other, "u2", "four.ogg", "hi there"))
	answer(wrote(other, "u2", "typed"))
	if len(speech.spoke) != 4 {
		t.Fatalf("read %q", speech.spoke)
	}
	// Soundless platforms skip TTS and report why on /voice on.
	link.Platform.Soundless = true
	answer(wrote(other, "u2", "typed again"))
	talk(t, g, link, wrote(other, "u2", "/voice on"))
	if len(speech.spoke) != 4 || !strings.Contains(conn.last(), "can't play recordings") {
		t.Fatalf("spoke=%q on soundless platform, reply=%q", speech.spoke, conn.last())
	}
	link.Platform.Soundless = false
	// The session store keeps the chat mode
	g.mu.Lock()
	g.voiced = nil
	g.mu.Unlock()
	if mode := g.voiceMode(g.ctx, link, direct); mode != voiceOff {
		t.Fatalf("the chat's choice came back as %q", mode)
	}
	// The store keeps the mode as a JSON string because the routing table accepts only JSON entries. An entry that is not a JSON string
	// does not count as a mode, so the chat follows the profile
	store, err := g.store(link.Config)
	if err != nil {
		t.Fatal(err)
	}
	routes, err := store.Routes(g.ctx, voiceScope(link.Platform.Name))
	if err != nil {
		t.Fatal(err)
	}
	if entry := routes[voiceKey(link, direct)]; entry != `"off"` {
		t.Fatalf("the chat's choice is stored as %q", entry)
	}
	if err := store.SetRoute(g.ctx, voiceScope(link.Platform.Name), voiceKey(link, other), `{"mode":"off"}`); err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	g.voiced = nil
	g.mu.Unlock()
	if mode := g.voiceMode(g.ctx, link, other); mode != voiceAll {
		t.Fatalf("a stored entry that is not a JSON string came back as the choice %q", mode)
	}
}

// lounge is a test connection with a voice room for the bot. It records the audio played in the room
type lounge struct {
	forum
	in     bool
	played []string
	closed []bool
	// bound is the chat that receives the room speech, and stages lists the work stages that the room received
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

// playing is the test Talk for one reply in the room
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
	command("u1", "/voice leave", "Not currently in a voice room here.")
	command("u1", "/voice join", "Joined room **Lounge**.")
	command("u1", "/voice status", "Voice replies are on for all replies.\n\nIn voice room Lounge with 2 people.\n- Ann, speaking now\n- Bo")
	// Room speech arrives as audio recordings; transcribe, echo to chat, and forward as user message.
	said := speech.note(t, group, "u1", "said.wav", "what time is it")
	said.Spoken, said.Mentioned = true, true
	heard, ok := g.overheard(g.ctx, link, said)
	if !ok || heard.Text != "what time is it" || len(heard.Files) != 0 || conn.last() != "g1 🎙️ **Person u1:** what time is it" {
		t.Fatalf("heard %+v, %v, wrote %q", heard, ok, conn.last())
	}
	if _, err := os.Stat(said.Files[0].Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recording file was not deleted: %v", err)
	}
	// Silence, failed transcriptions, and near-duplicate recent utterances are dropped.
	for name, says := range map[string]string{"quiet.wav": "", "noise.wav": "\x00", "again.wav": "What time is it?"} {
		again := speech.note(t, group, "u1", name, says)
		again.Spoken = true
		if _, ok := g.overheard(g.ctx, link, again); ok {
			t.Fatalf("%s unexpectedly produced a message", name)
		}
	}
	// Stream reply to the voice room while sending text to the chat.
	if err := g.converse(g.ctx, link, heard, true, nil); err != nil {
		t.Fatal(err)
	}
	// Room notice is injected once after joining and omitted while room membership stays unchanged.
	const room = "[You are in voice room Lounge with 2 people. Speech from the room arrives as messages here, and your " +
		"replies are spoken aloud, so write conversationally.\n- Ann, speaking now\n- Bo]\n\n"
	if got := agent.heard(); got != room+"[Person u1] what time is it" {
		t.Fatalf("sent %q", got)
	}
	if said := agent.said(); !said.Spoken || said.Cut {
		t.Fatalf("spoken Said = %+v", said)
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
	// Work stages emit once per transition: WorkBegan, WorkLong, WorkEnded.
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
		t.Fatalf("stages = %v", conn.stages)
	}
	if len(speech.read) != 1 || !slices.Equal(speech.read[0].did, []string{"feed It is ", "restart", "feed It is noon.", "flush", "close"}) {
		t.Fatalf("read %+v", speech.read)
	}
	if len(speech.spoke) != 0 || len(conn.posted) != before+1 || !slices.Equal(conn.closed, []bool{false}) {
		t.Fatalf("spoke %q, posted %q, closed %v", speech.spoke, conn.posted[before:], conn.closed)
	}
	// Non-streamed completed replies are read in full.
	g.heard(g.ctx, f, Event{Message: r.Sent + 1, Text: "Half past."})
	g.heard(g.ctx, f, Event{Idle: true})
	if len(speech.read) != 2 || !slices.Equal(speech.read[1].did, []string{"feed Half past.", "flush", "close"}) {
		t.Fatalf("read %+v", speech.read[len(speech.read)-1])
	}
	// Stopping a reply immediately cuts off reading.
	g.heard(g.ctx, f, Event{Busy: true})
	g.heard(g.ctx, f, Event{Delta: "A long story begins. "})
	g.heard(g.ctx, f, Event{Notice: "Stopped.", Cut: true})
	g.heard(g.ctx, f, Event{Idle: true})
	if last := speech.read[len(speech.read)-1]; !last.cut || !slices.Equal(conn.closed[len(conn.closed)-1:], []bool{true}) {
		t.Fatalf("reading was not cut: %+v, closed=%v", last, conn.closed)
	}
	// Reject and delete room speech from unauthorized senders.
	if err := cfg.Set(accessconfig.Of(gatewayconfig.Platform("testapp"), accessconfig.AllowFrom), []string{"u1"}); err != nil {
		t.Fatal(err)
	}
	stranger := speech.note(t, group, "u7", "stranger.wav", "let me in")
	stranger.ID, stranger.Spoken, stranger.Mentioned = "", true, true
	posted := len(conn.posted)
	g.receive(link, stranger)
	if _, err := os.Stat(stranger.Files[0].Path); !errors.Is(err, os.ErrNotExist) || len(conn.posted) != posted {
		t.Fatalf("unauthorized room audio not discarded: err=%v posted=%q", err, conn.posted[posted:])
	}
	// /voice status from another chat shows the active room and transcription channel.
	elsewhere := Chat{ID: "g2", Kind: Group, Scope: "s1", Title: "#elsewhere"}
	if err := g.converse(g.ctx, link, wrote(elsewhere, "u1", "/voice status"), true, nil); err != nil {
		t.Fatal(err)
	}
	conn.bound.Title = "#general"
	if err := g.converse(g.ctx, link, wrote(elsewhere, "u1", "/voice status"), true, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(conn.last(), "Speech from the room is transcribed in #general.") {
		t.Fatalf("status elsewhere = %q", conn.last())
	}
	// Leaving or disconnecting from the room resets voice mode to off and notifies the session.
	link.Hung(group)
	if mode := g.voiceMode(g.ctx, link, group); mode != voiceOff {
		t.Fatalf("mode after Hung = %q", mode)
	}
	g.setVoiceMode(g.ctx, link, group, voiceAll)
	command("u1", "/voice leave", "Left the voice room; replies are text only.")
	if mode := g.voiceMode(g.ctx, link, group); mode != voiceOff || conn.in {
		t.Fatalf("mode after leave = %q, conn.in=%v", mode, conn.in)
	}
	if err := g.converse(g.ctx, link, wrote(group, "u1", "still there"), true, nil); err != nil {
		t.Fatal(err)
	}
	if got := agent.heard(); got != "[You are no longer in a voice room; replies are sent as text.]\n\n[Person u1] still there" {
		t.Fatalf("after leaving room, sent %q", got)
	}
	// Work stages are not sent when voice replies are off.
	stages := len(conn.stages)
	g.heard(g.ctx, f, Event{Busy: true})
	g.heard(g.ctx, f, Event{Activity: "Reading a file"})
	g.heard(g.ctx, f, Event{Idle: true})
	if len(conn.stages) != stages {
		t.Fatalf("unexpected stages sent when silent: %v", conn.stages[stages:])
	}
}

// Verify that streamed room speech buffers and redacts secrets before feeding TTS.
func TestARoomNeverHearsASecretBeforeItIsMasked(t *testing.T) {
	conn := &lounge{}
	g, link, _, speech, _ := speaking(t, conn)
	group := Chat{ID: "g1", Kind: Group, Scope: "s1"}
	if err := g.converse(g.ctx, link, wrote(group, "u1", "/voice join"), true, nil); err != nil {
		t.Fatal(err)
	}
	asked := wrote(group, "u1", "what is the key?")
	asked.Mentioned = true
	if err := g.converse(g.ctx, link, asked, true, nil); err != nil {
		t.Fatal(err)
	}
	r := kept(t, g, link, asked)
	f := &follow{link: link, route: r}
	key := "sk-" + "a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8s9T0"
	text := "Here is the key: " + key + " and keep it safe."
	heard := func() []string {
		t.Helper()
		if len(speech.read) == 0 {
			t.Fatal("nothing was read aloud")
		}
		var fed []string
		for _, did := range speech.read[len(speech.read)-1].did {
			if piece, ok := strings.CutPrefix(did, "feed "); ok {
				fed = append(fed, piece)
			}
		}
		return fed
	}
	g.heard(g.ctx, f, Event{Busy: true})
	for _, piece := range dribbled(text, 7) {
		g.heard(g.ctx, f, Event{Delta: piece})
	}
	before := len(conn.posted)
	g.heard(g.ctx, f, Event{Message: r.Sent + 1, Text: text})
	g.heard(g.ctx, f, Event{Idle: true})
	fed := heard()
	said := strings.Join(fed, "")
	if len(fed) < 2 || !strings.HasPrefix(said, "Here is the key: ") || !strings.HasSuffix(said, " and keep it safe.") {
		t.Fatalf("the room heard %q", fed)
	}
	if len(conn.posted) == before || !strings.HasSuffix(conn.posted[len(conn.posted)-1], " and keep it safe.") {
		t.Fatalf("the chat was sent %q", conn.posted[before:])
	}
	// Completed single-message replies are spoken in one chunk, redacted.
	g.heard(g.ctx, f, Event{Busy: true})
	g.heard(g.ctx, f, Event{Message: r.Sent + 1, Text: "Again: " + key})
	g.heard(g.ctx, f, Event{Idle: true})
	whole := heard()
	if len(whole) != 1 || !strings.HasPrefix(whole[0], "Again: ") {
		t.Fatalf("room heard %q", whole)
	}
	posted := slices.Clone(conn.posted[before:])
	if raw := rawRuns(slices.Concat(fed, whole, posted), key[len("sk-"):]); len(raw) > 0 {
		t.Fatalf("leaked key fragments %q: fed=%q whole=%q sent=%q", raw, fed, whole, posted)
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

// carrier is a test connection that records each file it receives: the kind, name, media type, size and first bytes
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

// sent returns the files that the connection received since the last call, and clears the list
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
	// Platforms supporting any format receive voice attachments unmodified.
	if _, err := g.post(g.ctx, link, chat, reply, "", false); err != nil {
		t.Fatal(err)
	}
	if got := conn.sent(); !slices.Equal(got, []string{"voice song.mp3  6 a song", "voice ready.ogg  9 ogg:ready", "voice broken.wav  6 broken"}) {
		t.Fatalf("sent %q", got)
	}
	// Platforms requiring a specific VoiceFormat convert incompatible clips and keep matching or unconvertible ones.
	link.Platform.VoiceFormat = "ogg"
	if _, err := g.post(g.ctx, link, chat, reply, "", false); err != nil {
		t.Fatal(err)
	}
	if got := conn.sent(); !slices.Equal(got, []string{"voice song.ogg audio/ogg 10 ogg:a song", "voice ready.ogg audio/ogg 9 ogg:ready",
		"voice broken.wav  6 broken"}) {
		t.Fatalf("sent %q", got)
	}
	// Temporary converted files are removed after sending while source files remain.
	if len(speech.made) != 1 {
		t.Fatalf("converted file count = %d, want 1", len(speech.made))
	}
	if _, err := os.Stat(speech.made[0]); !os.IsNotExist(err) {
		t.Errorf("temporary converted file was not deleted: %v", err)
	}
	for _, path := range []string{song, ready, broken} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("source file missing: %v", err)
		}
	}
	// Clips exceeding VoiceLongest skip conversion.
	link.Platform.VoiceLongest = 5 * time.Second
	if _, err := g.post(g.ctx, link, chat, "[[audio_as_voice]] MEDIA:"+song, "", false); err != nil {
		t.Fatal(err)
	}
	if got := conn.sent(); !slices.Equal(got, []string{"voice song.mp3  6 a song"}) || len(speech.made) != 1 {
		t.Fatalf("oversized voice clip sent as %q", got)
	}
	link.Platform.VoiceLongest = 10 * time.Second
	// Audio without [[audio_as_voice]] is sent as plain audio.
	if _, err := g.post(g.ctx, link, chat, "MEDIA:"+song, "", false); err != nil {
		t.Fatal(err)
	}
	if got := conn.sent(); !slices.Equal(got, []string{"audio song.mp3  6 a song"}) {
		t.Fatalf("plain audio sent as %q", got)
	}
	// Spoken replies are always sent as voice notes regardless of source format.
	link.Platform.VoiceFormat = ".M4A"
	if _, _, err := g.posts(g.ctx, link, chat, "Hello.", sending{role: Answer}, File{Kind: Audio, Name: "reply.mp3", Path: song}); err != nil {
		t.Fatal(err)
	}
	if got := conn.sent(); !slices.Equal(got, []string{"voice reply.m4a audio/mp4 10 m4a:a song"}) {
		t.Fatalf("spoken reply sent as %q", got)
	}
	// Remote audio URLs are downloaded and converted when web settings permit the URL.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("far sound")) }))
	defer server.Close()
	link.Platform.VoiceFormat = "amr"
	far := "[[audio_as_voice]] MEDIA:" + server.URL + "/far.mp3"
	if _, err := g.post(g.ctx, link, chat, far, "", false); err != nil {
		t.Fatal(err)
	}
	if got := conn.sent(); !slices.Equal(got, []string{"voice far.mp3  0 unread"}) {
		t.Fatalf("private URL sent as %q", got)
	}
	link.Config = link.Config.With(&config.Layer{Values: map[string]any{webconfig.PrivateURLs: true}})
	if _, err := g.post(g.ctx, link, chat, far, "", false); err != nil {
		t.Fatal(err)
	}
	if got := conn.sent(); !slices.Equal(got, []string{"voice far.amr audio/amr 13 amr:far sound"}) {
		t.Fatalf("URL voice clip sent as %q", got)
	}
	left, _ := filepath.Glob(filepath.Join(terminal.Scratch(link.Config.ProfileDir("default")), "icebath-voice-*"))
	if len(left) != 0 {
		t.Errorf("temporary voice download remained: %q", left)
	}
}

type namedLounge struct {
	lounge
}

func (n *namedLounge) Identity() Person { return Person{ID: "bot", Name: "Ice", Bot: true} }

func TestSpokenAndClaimedVoiceCommandsCheckPermissions(t *testing.T) {
	conn := &namedLounge{}
	g, link, agent, speech, cfg := speaking(t, conn)
	section := gatewayconfig.Platform("testapp")
	if err := cfg.Set(accessconfig.Of(section, accessconfig.AllowFrom), []string{"u1", "admin1"}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(accessconfig.Of(section, accessconfig.GroupCommandAdmins), []string{"admin1"}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(speechconfig.EchoTranscripts, false); err != nil {
		t.Fatal(err)
	}
	group := Chat{ID: "g1", Kind: Group, Scope: "s1"}

	// Spoken room audio that transcribes to a restricted command is refused instead of muting the chat or reaching the agent.
	spokenMute := speech.note(t, group, "u1", "mute.wav", "/mute 5m")
	spokenMute.ID, spokenMute.Spoken, spokenMute.Mentioned = "", true, true
	g.receive(link, spokenMute)
	if g.Muted("default", "testapp", group).On || !strings.Contains(conn.last(), "Only command admins can run /mute") {
		t.Fatalf("spoken /mute: muted=%v last=%q", g.Muted("default", "testapp", group).On, conn.last())
	}
	spokenNew := speech.note(t, group, "u1", "new.wav", "[2026-11-29T12:00:00Z] /new")
	spokenNew.ID, spokenNew.Spoken, spokenNew.Mentioned = "", true, true
	g.receive(link, spokenNew)
	if len(agent.sent) != 0 || !strings.Contains(conn.last(), "Only command admins can run /new") {
		t.Fatalf("spoken /new: sent=%q last=%q", agent.sent, conn.last())
	}
	spokenWho := speech.note(t, group, "u1", "who.wav", "/whoami")
	spokenWho.ID, spokenWho.Spoken, spokenWho.Mentioned = "", true, true
	g.receive(link, spokenWho)
	if len(agent.sent) != 0 || !strings.Contains(conn.last(), "u1") {
		t.Fatalf("spoken /whoami: sent=%q last=%q", agent.sent, conn.last())
	}

	// An unmentioned group voice message parked with a command caption is re-authorized when claimed via @Ice.
	parked := speech.note(t, group, "u1", "parked.ogg", "hello")
	parked.Text = "[2026-11-29T12:00:00Z] /mute 5m"
	g.receive(link, parked)
	claim := wrote(group, "u1", "@Ice")
	claim.Mentioned = true
	g.receive(link, claim)
	if g.Muted("default", "testapp", group).On || len(agent.sent) != 0 || !strings.Contains(conn.last(), "Only command admins can run /mute") {
		t.Fatalf("claimed non-admin /mute: muted=%v sent=%q last=%q", g.Muted("default", "testapp", group).On, agent.sent, conn.last())
	}

	// An admin's parked command caption passes re-authorization and runs as a gateway command when claimed.
	adminParked := speech.note(t, group, "admin1", "admin.ogg", "hello")
	adminParked.Text = "/mute 5m"
	g.receive(link, adminParked)
	adminClaim := wrote(group, "admin1", "@Ice")
	adminClaim.Mentioned = true
	g.receive(link, adminClaim)
	if !g.Muted("default", "testapp", group).On || len(agent.sent) != 0 {
		t.Fatalf("claimed admin /mute: muted=%v sent=%q last=%q", g.Muted("default", "testapp", group).On, agent.sent, conn.last())
	}
}
