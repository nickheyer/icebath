package icebath

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2/connecthttp"

	"github.com/nickheyer/icebath/v2/internal/speech"
	speechv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1/speechv1connect"
	"github.com/nickheyer/icebath/v2/pkg/vad"
)

// clipLength is how long the scripted voice's clip lasts, which every sentence of a reply is read as.
const clipLength = 300 * time.Millisecond

// Levels of the audio the tests speak into a microphone, as RMS from 0 to 32767, and how many 30 ms frames an utterance lasts.
const (
	silentLevel  = 0
	speechLevel  = 1000
	shoutLevel   = 6000
	speechFrames = 20
)

// voiceRig is the server the voice tests share, with the mock model provider and two scripted speech programs: a recognizer that hears
// whatever the test last wrote to the heard file, and a voice that reads every sentence as the same short WAV clip.
type voiceRig struct {
	*journey
	// heard is the file the recognizer reads its transcript from
	heard string
}

// newVoiceRig starts the server for the voice tests, adds the scripted recognizer and voice to the profile and picks them.
func newVoiceRig(t *testing.T) *voiceRig {
	t.Helper()
	j := begin(t, ClientOptions{Label: Label{Name: "voice-tour", Kind: KindDesktop}})
	dir := t.TempDir()
	rig := &voiceRig{journey: j, heard: filepath.Join(dir, "heard.txt")}
	rig.says(t, "")
	tone := make([]int16, vad.Rate*int(clipLength/time.Millisecond)/1000)
	for i := range tone {
		tone[i] = speechLevel
		if i%2 == 1 {
			tone[i] = -speechLevel
		}
	}
	wav := filepath.Join(dir, "clip.wav")
	if err := os.WriteFile(wav, speech.WAV(vad.Bytes(tone), vad.Rate, 1, 2), 0o600); err != nil {
		t.Fatal(err)
	}
	listen, voice := scriptedCommands(rig.heard, wav)
	speeches := speechv1connect.NewSpeechServiceClient(j.c.Conn())
	ctx := timed(t)
	defer step(t, "the scripted recognizer and voice added and picked")()
	if _, err := speeches.AddProgram(ctx, &speechv1.AddProgramRequest{Kind: speechv1.Kind_KIND_RECOGNIZER, Name: "tour-ear",
		Command: listen}); err != nil {
		t.Fatalf("SpeechService.AddProgram(recognizer) failed: %v", err)
	}
	if _, err := speeches.AddProgram(ctx, &speechv1.AddProgramRequest{Kind: speechv1.Kind_KIND_VOICE, Name: "tour-voice",
		Command: voice}); err != nil {
		t.Fatalf("SpeechService.AddProgram(voice) failed: %v", err)
	}
	if _, err := speeches.ChangeProgram(ctx, &speechv1.ChangeProgramRequest{Kind: speechv1.Kind_KIND_VOICE, Name: "tour-voice",
		Field: "output_format", Value: "wav"}); err != nil {
		t.Fatalf("SpeechService.ChangeProgram(output_format) failed: %v", err)
	}
	for kind, name := range map[speechv1.Kind]string{speechv1.Kind_KIND_RECOGNIZER: "tour-ear", speechv1.Kind_KIND_VOICE: "tour-voice"} {
		if _, err := speeches.Choose(ctx, &speechv1.ChooseRequest{Kind: kind, Service: name}); err != nil {
			t.Fatalf("SpeechService.Choose(%s) failed: %v", name, err)
		}
	}
	return rig
}

// scriptedCommands returns the commands of the scripted recognizer, which prints the heard file, and of the scripted voice, which copies
// the WAV clip to where the server wants the speech. Each names the file arguments the server requires, {input_path} and
// {output_path}, without reading the input.
func scriptedCommands(heard, wav string) (listen, voice string) {
	if runtime.GOOS == "windows" {
		return `type "` + heard + `" & rem {input_path}`, `copy /y "` + wav + `" {output_path} >NUL & rem {input_path}`
	}
	return "cat '" + heard + "' && : {input_path}", "cp '" + wav + "' {output_path} && : {input_path}"
}

// says makes the recognizer hear text in the next utterance it transcribes.
func (r *voiceRig) says(t *testing.T, text string) {
	t.Helper()
	if err := os.WriteFile(r.heard, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// options returns the options of a conversation that hears mic, plays WAV files on speaker, reads replies aloud, ends an utterance after
// 300 ms of quiet, lets the user talk over a reply from its first frame, ends the capture after such an interruption after 300 ms of
// quiet, and tells heard its events.
func (r *voiceRig) options(mic *microphone, speaker *loudspeaker, heard *voiceHeard) VoiceOptions {
	speak, on := true, true
	threshold, silence, grace, closing := int32(200), 0.3, 0.0, int32(300)
	return VoiceOptions{Source: mic, Sink: speaker, Output: []*speechv1.AudioFormat{{Encoding: speechv1.Encoding_ENCODING_FILE,
		Container: "wav"}}, Speak: &speak, Endpointing: &speechv1.Endpointing{SilenceThreshold: &threshold, SilenceSeconds: &silence},
		Barging: &speechv1.Barging{Enabled: &on, GraceSeconds: &grace, ClosingMs: &closing}, Events: heard.hear}
}

// microphone is a source the test speaks into. It may be opened and closed many times, and a test speaks into it once it is open.
type microphone struct {
	mu     sync.Mutex
	blocks chan []int16
	// running is closed while the microphone is open
	running       chan struct{}
	starts, stops int
}

// newMicrophone returns a closed microphone.
func newMicrophone() *microphone {
	return &microphone{running: make(chan struct{})}
}

func (m *microphone) Start(context.Context) (<-chan []int16, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.blocks == nil {
		m.blocks = make(chan []int16, 4096)
		m.starts++
		close(m.running)
	}
	return m.blocks, nil
}

func (m *microphone) Stop() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.blocks != nil {
		close(m.blocks)
		m.blocks = nil
		m.stops++
		m.running = make(chan struct{})
	}
	return nil
}

func (m *microphone) Live() bool { return true }

func (m *microphone) Err() error { return nil }

// awaitOpen waits until the helper opened the microphone.
func (m *microphone) awaitOpen(t *testing.T) {
	t.Helper()
	m.mu.Lock()
	running := m.running
	m.mu.Unlock()
	select {
	case <-running:
	case <-timed(t).Done():
		t.Fatal("the helper never opened the microphone")
	}
}

// speak waits until the microphone is open and hears count 30 ms frames at level.
func (m *microphone) speak(t *testing.T, level int16, count int) {
	t.Helper()
	m.awaitOpen(t)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.blocks == nil {
		t.Fatal("the helper closed the microphone while the test spoke")
	}
	for range count {
		frame := make([]int16, vad.Frame)
		for i := range frame {
			frame[i] = level
		}
		m.blocks <- frame
	}
}

// opened returns how often the microphone was opened and closed.
func (m *microphone) opened() (starts, stops int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.starts, m.stops
}

// errSpeakerCut is what the test's speaker returns for a write to a clip a cut dropped.
var errSpeakerCut = errors.New("The clip was cut.")

// loudspeaker is a sink the test plays: it keeps every clip and its audio, and a clip sounds when the test says so.
type loudspeaker struct {
	mu    sync.Mutex
	clips []*heardClip
	cuts  int
	more  chan struct{}
}

// heardClip is a clip the helper gave the test's speaker.
type heardClip struct {
	format  *speechv1.AudioFormat
	sounded func(time.Duration, bool, bool)
	data    []byte
	// ended is set once the helper ended the clip, and finished once it sounded to its end or was cut
	ended, finished bool
}

// newLoudspeaker returns a speaker with no clips.
func newLoudspeaker() *loudspeaker {
	return &loudspeaker{more: make(chan struct{}, 1)}
}

func (l *loudspeaker) Tells() bool { return true }

func (l *loudspeaker) Clip(format *speechv1.AudioFormat, sounded func(time.Duration, bool, bool)) error {
	l.mu.Lock()
	l.clips = append(l.clips, &heardClip{format: format, sounded: sounded})
	l.mu.Unlock()
	poke(l.more)
	return nil
}

func (l *loudspeaker) Write(data []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.clips) == 0 || l.clips[len(l.clips)-1].finished {
		return errSpeakerCut
	}
	c := l.clips[len(l.clips)-1]
	c.data = append(c.data, data...)
	return nil
}

func (l *loudspeaker) End() {
	l.mu.Lock()
	if len(l.clips) > 0 {
		l.clips[len(l.clips)-1].ended = true
	}
	l.mu.Unlock()
	poke(l.more)
}

func (l *loudspeaker) Cut() {
	l.mu.Lock()
	l.cuts++
	var cut []*heardClip
	for _, c := range l.clips {
		if !c.finished {
			c.finished = true
			cut = append(cut, c)
		}
	}
	l.mu.Unlock()
	for _, c := range cut {
		c.sounded(0, true, false)
	}
	poke(l.more)
}

// ended waits until the clips from the from-th on include count clips the helper ended, and returns those.
func (l *loudspeaker) ended(t *testing.T, from, count int) []*heardClip {
	t.Helper()
	defer step(t, "clips of the reply on the speaker")()
	ctx := timed(t)
	for {
		l.mu.Lock()
		var got []*heardClip
		for _, c := range l.clips[min(from, len(l.clips)):] {
			if c.ended && len(got) < count {
				got = append(got, c)
			}
		}
		l.mu.Unlock()
		if len(got) == count {
			return got
		}
		select {
		case <-l.more:
		case <-ctx.Done():
			t.Fatalf("the speaker got %d ended clips from clip %d within the test's bound, want %d", len(got), from, count)
		}
	}
}

// sound has c sound to its end after played, unless it was cut.
func (l *loudspeaker) sound(c *heardClip, played time.Duration) {
	l.finish(c, played, false)
}

// stopShort has c stop before its end after played, as when nothing can play it, unless it was cut.
func (l *loudspeaker) stopShort(c *heardClip, played time.Duration) {
	l.finish(c, played, true)
}

// finish ends c after played, short of its end when short is set, unless it was cut.
func (l *loudspeaker) finish(c *heardClip, played time.Duration, short bool) {
	l.mu.Lock()
	if c.finished {
		l.mu.Unlock()
		return
	}
	c.finished = true
	l.mu.Unlock()
	c.sounded(played, true, short)
}

// soundAll has every clip the helper ended sound to its end.
func (l *loudspeaker) soundAll() {
	l.mu.Lock()
	var ended []*heardClip
	for _, c := range l.clips {
		if c.ended && !c.finished {
			ended = append(ended, c)
		}
	}
	l.mu.Unlock()
	for _, c := range ended {
		l.sound(c, clipLength)
	}
}

// cutCount returns how often the helper cut the speaker.
func (l *loudspeaker) cutCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cuts
}

// voiceHeard keeps what a conversation told the test, which the test reads in order.
type voiceHeard struct {
	mu     sync.Mutex
	events []*speechv1.DuplexEvent
	read   int
	more   chan struct{}
}

// newVoiceHeard returns an empty record.
func newVoiceHeard() *voiceHeard {
	return &voiceHeard{more: make(chan struct{}, 1)}
}

// hear keeps an event, never waiting.
func (h *voiceHeard) hear(e *speechv1.DuplexEvent) {
	h.mu.Lock()
	h.events = append(h.events, e)
	h.mu.Unlock()
	poke(h.more)
}

// poll returns the first event not read yet that want takes, reading past the others, or nil when none came yet.
func (h *voiceHeard) poll(want func(*speechv1.DuplexEvent) bool) *speechv1.DuplexEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	for h.read < len(h.events) {
		e := h.events[h.read]
		h.read++
		if want(e) {
			return e
		}
	}
	return nil
}

// await returns the first event not read yet that want takes, and fails the test, saying what it waited for, when none comes within
// the test's bound.
func (h *voiceHeard) await(t *testing.T, what string, want func(*speechv1.DuplexEvent) bool) *speechv1.DuplexEvent {
	t.Helper()
	defer step(t, "the conversation tells "+what)()
	ctx := timed(t)
	for {
		if e := h.poll(want); e != nil {
			return e
		}
		select {
		case <-h.more:
		case <-ctx.Done():
			t.Fatalf("the conversation did not tell %s within the test's bound, and told %s", what, h.told())
		}
	}
}

// sentencesTold waits until the conversation told at least count sentences of its replies, and returns them all in order.
func (h *voiceHeard) sentencesTold(t *testing.T, count int) []string {
	t.Helper()
	defer step(t, "the sentences of the reply")()
	ctx := timed(t)
	for {
		if told := h.sentences(); len(told) >= count {
			return told
		}
		select {
		case <-h.more:
		case <-ctx.Done():
			t.Fatalf("the conversation told %d sentences within the test's bound, want %d", len(h.sentences()), count)
		}
	}
}

// sentences returns the sentences of the replies the conversation told, in order.
func (h *voiceHeard) sentences() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, e := range h.events {
		if s := e.GetSentence(); s != nil {
			out = append(out, s.GetText())
		}
	}
	return out
}

// told lists the kinds of the events the conversation told, for a failure message.
func (h *voiceHeard) told() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var kinds []string
	for _, e := range h.events {
		kind := strings.TrimPrefix(fmt.Sprintf("%T", e.GetEvent()), "*speechv1.DuplexEvent_")
		if stage := e.GetState(); stage != nil {
			kind = stage.GetStage().String()
		}
		kinds = append(kinds, kind)
	}
	return strings.Join(kinds, ", ")
}

// atStage takes the event that moves the conversation to stage.
func atStage(stage speechv1.VoiceStage) func(*speechv1.DuplexEvent) bool {
	return func(e *speechv1.DuplexEvent) bool { return e.GetState().GetStage() == stage }
}

// told takes the event that has what pick picks.
func told[T comparable](pick func(*speechv1.DuplexEvent) T) func(*speechv1.DuplexEvent) bool {
	return func(e *speechv1.DuplexEvent) bool {
		var zero T
		return pick(e) != zero
	}
}

// played sounds every clip of the reply the helper gave speaker to its end until the conversation tells what want takes.
func played(t *testing.T, speaker *loudspeaker, heard *voiceHeard, what string,
	want func(*speechv1.DuplexEvent) bool) *speechv1.DuplexEvent {
	t.Helper()
	defer step(t, "the reply played until "+what)()
	ctx := timed(t)
	for {
		speaker.soundAll()
		if e := heard.poll(want); e != nil {
			return e
		}
		select {
		case <-speaker.more:
		case <-heard.more:
		case <-ctx.Done():
			t.Fatalf("the conversation did not tell %s within the test's bound while its reply played, and told %s", what, heard.told())
		}
	}
}

// ended waits until a helper is gone.
func ended(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	defer step(t, what+" gone")()
	select {
	case <-done:
	case <-timed(t).Done():
		t.Fatalf("%s did not end within the test's bound", what)
	}
}

// must fails the test when a control of a helper failed.
func must(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s failed: %v", what, err)
	}
}

// talked presses, speaks into mic while the conversation listens, which the recognizer hears as said, and releases, and returns the
// submission of what it heard.
func (r *voiceRig) talked(t *testing.T, conv *Conversation, mic *microphone, heard *voiceHeard, said string) *speechv1.Submitted {
	t.Helper()
	r.says(t, said)
	must(t, "Press", conv.Press())
	heard.await(t, "listening after the press", atStage(speechv1.VoiceStage_VOICE_STAGE_LISTENING))
	mic.speak(t, speechLevel, speechFrames)
	must(t, "Release", conv.Release())
	transcribed := heard.await(t, "the transcript", told((*speechv1.DuplexEvent).GetTranscribed)).GetTranscribed()
	if transcribed.GetText() != said {
		t.Fatalf("the server transcribed %+v, want %q", transcribed, said)
	}
	return heard.await(t, "the submission", told((*speechv1.DuplexEvent).GetSubmitted)).GetSubmitted()
}

// stopped stops conv, waits until it is gone, and checks that the server ended it as stopped and that the microphone was let go.
func stopped(t *testing.T, conv *Conversation, mic *microphone, heard *voiceHeard) {
	t.Helper()
	must(t, "Stop", conv.Stop())
	end := heard.await(t, "the end", told((*speechv1.DuplexEvent).GetEnded)).GetEnded()
	if end.GetReason() != speechv1.EndReason_END_REASON_STOPPED {
		t.Errorf("the conversation ended with %v, want END_REASON_STOPPED", end)
	}
	ended(t, conv.Done(), "the conversation")
	if err := conv.Err(); err != nil {
		t.Errorf("Err() = %v after the server stopped the conversation, want nil", err)
	}
	if starts, stops := mic.opened(); starts == 0 || starts != stops {
		t.Errorf("the microphone was opened %d times and closed %d times, want it closed after every opening", starts, stops)
	}
	if err := conv.Press(); !errors.Is(err, ErrVoiceEnded) {
		t.Errorf("Press() after the end = %v, want ErrVoiceEnded", err)
	}
}

// TestVoice drives every voice helper against one embedded server whose recognizer and voice are scripted programs and whose model
// is the mock provider, with a microphone and a speaker the test plays, so no test opens an audio device.
func TestVoice(t *testing.T) {
	rig := newVoiceRig(t)
	t.Run("PushToTalk", rig.pushToTalk)
	t.Run("PlayedAudioIsReportedAsItSounded", rig.playedReports)
	t.Run("ASentenceWhoseClipStoppedShortIsNotHeard", rig.stoppedShort)
	t.Run("HandsFreeTurnWithABargeIn", rig.bargeIn)
	t.Run("DictationTheServerEnds", rig.dictation)
	t.Run("OpenAndPushOverHTTP1", rig.pushed)
	t.Run("CancelledConversation", rig.cancelled)
	t.Run("ReadAloud", rig.readAloud)
	t.Run("WakeListenerTheServerRefuses", rig.wakeRefused)
	t.Run("AConversationIsWatched", func(t *testing.T) { conversationWatched(t, rig) })
}

// pushToTalk verifies a push-to-talk turn over a Duplex stream: a press opens the microphone, the release sends what it heard and ends
// the utterance, the server transcribes it and starts a session with it, the reply's clips reach the speaker in order, the server goes
// back to waiting for a press once each sentence was reported done, and a stop ends the conversation and closes the microphone.
func (r *voiceRig) pushToTalk(t *testing.T) {
	ctx := timed(t)
	mic, speaker, heard := newMicrophone(), newLoudspeaker(), newVoiceHeard()
	conv, err := r.c.PushToTalk(ctx, r.options(mic, speaker, heard))
	if err != nil {
		t.Fatalf("PushToTalk failed: %v", err)
	}
	defer conv.Close()
	if conv.Transport() != VoiceDuplex || conv.ID() == "" || conv.Ready().GetTrigger() != speechv1.Trigger_TRIGGER_PUSH {
		t.Fatalf("the conversation runs over %v as %q with %v, want a push-to-talk conversation over Duplex", conv.Transport(), conv.ID(),
			conv.Ready())
	}
	heard.await(t, "the stage that waits for a press", atStage(speechv1.VoiceStage_VOICE_STAGE_IDLE))
	if starts, _ := mic.opened(); starts != 0 {
		t.Errorf("the microphone was opened %d times before the press, want it closed while the conversation waits for a press", starts)
	}
	submitted := r.talked(t, conv, mic, heard, sayHello)
	if !submitted.GetNewSession() || submitted.GetSessionId() == "" || submitted.GetInterrupted() {
		t.Errorf("the submission is %+v, want a new session and no interruption", submitted)
	}
	played(t, speaker, heard, "the stage that waits for a press again", atStage(speechv1.VoiceStage_VOICE_STAGE_IDLE))
	speaker.mu.Lock()
	clips := slices.Clone(speaker.clips)
	speaker.mu.Unlock()
	if len(clips) == 0 || len(clips) != len(heard.sentences()) {
		t.Errorf("the speaker got %d clips for %d sentences, want one clip a sentence", len(clips), len(heard.sentences()))
	}
	for _, c := range clips {
		if c.format.GetEncoding() != speechv1.Encoding_ENCODING_FILE || c.format.GetContainer() != "wav" || len(c.data) == 0 {
			t.Errorf("the speaker got a clip in %v with %d bytes, want the voice's WAV file", c.format, len(c.data))
		}
	}
	if conv.Session() != submitted.GetSessionId() {
		t.Errorf("Session() = %q, want %q", conv.Session(), submitted.GetSessionId())
	}
	stopped(t, conv, mic, heard)
}

// playedReports verifies that the server takes what the speaker played from the conversation's reports: once the first sentence of a
// reply sounded to its end and the program hushed the reply, the server tells the cut with exactly that sentence as heard.
func (r *voiceRig) playedReports(t *testing.T) {
	ctx := timed(t)
	mic, speaker, heard := newMicrophone(), newLoudspeaker(), newVoiceHeard()
	conv, err := r.c.PushToTalk(ctx, r.options(mic, speaker, heard))
	if err != nil {
		t.Fatalf("PushToTalk failed: %v", err)
	}
	defer conv.Close()
	heard.await(t, "the stage that waits for a press", atStage(speechv1.VoiceStage_VOICE_STAGE_IDLE))
	// A long reply still plays after its first sentence.
	r.talked(t, conv, mic, heard, sayStory)
	first := speaker.ended(t, 0, 1)[0]
	speaker.sound(first, clipLength)
	must(t, "Hush", conv.Hush())
	cut := heard.await(t, "the cut", told((*speechv1.DuplexEvent).GetCut)).GetCut()
	sentences := heard.sentences()
	if len(sentences) == 0 || !cut.GetHushed() || cut.GetHeard() != sentences[0] {
		t.Errorf("the server cut the reply with %+v after the sentences %q, want a hush that heard the first", cut, sentences)
	}
	if speaker.cutCount() == 0 {
		t.Error("the speaker was never cut")
	}
	stopped(t, conv, mic, heard)
}

// stoppedShort verifies that a sentence whose clip the speaker could not play to its end is reported with what sounded of it and not
// as done: the conversation says at the start that it reports playback, the first sentence's clip stops short before anything of it
// sounded, the second sounds to its end, and the hush that follows hears the second sentence and nothing of the first.
func (r *voiceRig) stoppedShort(t *testing.T) {
	ctx := timed(t)
	mic, speaker, heard := newMicrophone(), newLoudspeaker(), newVoiceHeard()
	conv, err := r.c.PushToTalk(ctx, r.options(mic, speaker, heard))
	if err != nil {
		t.Fatalf("PushToTalk failed: %v", err)
	}
	defer conv.Close()
	heard.await(t, "the stage that waits for a press", atStage(speechv1.VoiceStage_VOICE_STAGE_IDLE))
	r.talked(t, conv, mic, heard, sayStory)
	clips := speaker.ended(t, 0, 2)
	sentences := heard.sentencesTold(t, 2)
	speaker.stopShort(clips[0], 0)
	speaker.sound(clips[1], clipLength)
	must(t, "Hush", conv.Hush())
	cut := heard.await(t, "the cut", told((*speechv1.DuplexEvent).GetCut)).GetCut()
	if !cut.GetHushed() || cut.GetHeard() != sentences[1] || strings.Contains(cut.GetHeard(), sentences[0]) {
		t.Errorf("the server cut the reply with %+v after the sentences %q, want a hush that heard the second sentence and not the first",
			cut, sentences[:2])
	}
	stopped(t, conv, mic, heard)
}

// bargeIn verifies a hands-free turn in which the user talks over the reply: the conversation listens from the start, the server ends
// the utterance where the user went quiet, the reply plays, the user talks over its third sentence after two sounded to their end, the
// server's detector cuts the reply and the speaker goes quiet at once, and what the user said next reaches the session marked as an
// interruption that heard exactly the two sentences that played.
func (r *voiceRig) bargeIn(t *testing.T) {
	ctx := timed(t)
	mic, speaker, heard := newMicrophone(), newLoudspeaker(), newVoiceHeard()
	conv, err := r.c.HandsFree(ctx, r.options(mic, speaker, heard))
	if err != nil {
		t.Fatalf("HandsFree failed: %v", err)
	}
	defer conv.Close()
	heard.await(t, "listening from the start", atStage(speechv1.VoiceStage_VOICE_STAGE_LISTENING))
	r.says(t, sayStory)
	mic.speak(t, speechLevel, speechFrames)
	mic.speak(t, silentLevel, 15)
	submitted := heard.await(t, "the submission", told((*speechv1.DuplexEvent).GetSubmitted)).GetSubmitted()
	if submitted.GetText() != sayStory || submitted.GetInterrupted() {
		t.Fatalf("the submission is %+v, want %q without an interruption", submitted, sayStory)
	}
	clips := speaker.ended(t, 0, 3)
	sentences := heard.sentencesTold(t, 3)
	speaker.sound(clips[0], clipLength)
	speaker.sound(clips[1], clipLength)
	want := sentences[0] + " " + sentences[1]
	r.says(t, sayWait)
	mic.speak(t, shoutLevel, 12)
	cut := heard.await(t, "the cut", told((*speechv1.DuplexEvent).GetCut)).GetCut()
	if cut.GetPhase() != speechv1.CutPhase_CUT_PHASE_PLAYBACK || cut.GetByClient() || cut.GetHushed() || cut.GetHeard() != want {
		t.Errorf("the server cut the reply with %+v, want its detector to cut the playback after %q", cut, want)
	}
	if speaker.cutCount() == 0 {
		t.Error("the speaker kept playing after the cut")
	}
	mic.speak(t, silentLevel, 15)
	interrupted := heard.await(t, "the interruption", func(e *speechv1.DuplexEvent) bool {
		return e.GetSubmitted().GetInterrupted()
	}).GetSubmitted()
	if interrupted.GetText() != sayWait || interrupted.GetHeard() != want {
		t.Errorf("the interruption is %+v, want %q heard after %q", interrupted, sayWait, want)
	}
	stopped(t, conv, mic, heard)
}

// dictation verifies live dictation that the server ends: the microphone streams, the server hears the user go quiet and says so, the
// dictation sends the end, the final transcript arrives, and the microphone is closed without the program ending the audio.
func (r *voiceRig) dictation(t *testing.T) {
	ctx := timed(t)
	mic := newMicrophone()
	var mu sync.Mutex
	var events []*speechv1.Heard
	said := "Remember to water the plants."
	r.says(t, said)
	d, err := r.c.Dictate(ctx, DictationOptions{Source: mic, Endpoint: true, Events: func(heard *speechv1.Heard) {
		mu.Lock()
		events = append(events, heard)
		mu.Unlock()
	}})
	if err != nil {
		t.Fatalf("Dictate failed: %v", err)
	}
	defer d.Close()
	mic.speak(t, speechLevel, speechFrames)
	// The profile's voice.silence_duration of 3 seconds is 100 frames.
	mic.speak(t, silentLevel, 110)
	ended(t, d.Done(), "the dictation")
	if err := d.Err(); err != nil {
		t.Fatalf("the dictation failed: %v", err)
	}
	if final := d.Transcript(); !final.GetSuccess() || final.GetText() != said {
		t.Errorf("the final transcript is %+v, want %q", final, said)
	}
	mu.Lock()
	endpointed := slices.ContainsFunc(events, func(heard *speechv1.Heard) bool { return heard.GetEnded() })
	mu.Unlock()
	if !endpointed {
		t.Error("the server never said it heard the user stop")
	}
	if starts, stops := mic.opened(); starts != 1 || stops != 1 {
		t.Errorf("the microphone was opened %d times and closed %d times, want once each", starts, stops)
	}
}

// pushed verifies that a conversation over a connection that speaks HTTP/1 only, where a Duplex stream cannot run, opens over Open and
// sends its half with ordered Push calls, and that a whole push-to-talk turn runs over it.
func (r *voiceRig) pushed(t *testing.T) {
	mux := http.NewServeMux()
	connecthttp.Mount(mux, r.srv.e.Services())
	front := httptest.NewUnstartedServer(mux)
	front.Config.Protocols = new(http.Protocols)
	front.Config.Protocols.SetHTTP1(true)
	front.Start()
	t.Cleanup(front.Close)
	ctx := timed(t)
	// A client that waits without a limit keeps the plain transport, which speaks HTTP/1 to an http address.
	remote, err := Remote(ctx, front.URL, ClientOptions{Label: Label{Name: "voice-tour-http1", Kind: KindDesktop},
		Wait: func() time.Duration { return 0 }})
	if err != nil {
		t.Fatalf("Remote() over HTTP/1 failed: %v", err)
	}
	defer remote.Close()
	mic, speaker, heard := newMicrophone(), newLoudspeaker(), newVoiceHeard()
	conv, err := remote.PushToTalk(ctx, r.options(mic, speaker, heard))
	if err != nil {
		t.Fatalf("PushToTalk over HTTP/1 failed: %v", err)
	}
	defer conv.Close()
	if conv.Transport() != VoicePush {
		t.Fatalf("the conversation runs over %v on an HTTP/1 connection, want VoicePush", conv.Transport())
	}
	heard.await(t, "the stage that waits for a press", atStage(speechv1.VoiceStage_VOICE_STAGE_IDLE))
	if submitted := r.talked(t, conv, mic, heard, sayHello); !submitted.GetNewSession() {
		t.Errorf("the submission is %+v, want a new session", submitted)
	}
	played(t, speaker, heard, "the stage that waits for a press again", atStage(speechv1.VoiceStage_VOICE_STAGE_IDLE))
	stopped(t, conv, mic, heard)
}

// cancelled verifies that a conversation whose context ends stops on the server at once, closes the microphone, cuts the speaker and
// reports the context's cause.
func (r *voiceRig) cancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(timed(t))
	defer cancel()
	mic, speaker, heard := newMicrophone(), newLoudspeaker(), newVoiceHeard()
	conv, err := r.c.PushToTalk(ctx, r.options(mic, speaker, heard))
	if err != nil {
		t.Fatalf("PushToTalk failed: %v", err)
	}
	defer conv.Close()
	heard.await(t, "the stage that waits for a press", atStage(speechv1.VoiceStage_VOICE_STAGE_IDLE))
	must(t, "Press", conv.Press())
	heard.await(t, "listening after the press", atStage(speechv1.VoiceStage_VOICE_STAGE_LISTENING))
	mic.speak(t, speechLevel, 5)
	id := conv.ID()
	cancel()
	ended(t, conv.Done(), "the cancelled conversation")
	if err := conv.Err(); !errors.Is(err, context.Canceled) {
		t.Errorf("Err() = %v, want the context's cause", err)
	}
	if end := conv.Ended(); end.GetReason() != speechv1.EndReason_END_REASON_STOPPED {
		t.Errorf("the server ended the conversation with %v, want END_REASON_STOPPED", end)
	}
	if starts, stops := mic.opened(); starts == 0 || starts != stops {
		t.Errorf("the microphone was opened %d times and closed %d times, want it closed", starts, stops)
	}
	if speaker.cutCount() == 0 {
		t.Error("the speaker was not cut")
	}
	listed, err := speechv1connect.NewVoiceServiceClient(r.c.Conn()).Conversations(timed(t), &speechv1.ConversationsRequest{})
	if err != nil {
		t.Fatalf("VoiceService.Conversations failed: %v", err)
	}
	if slices.ContainsFunc(listed.GetConversations(), func(c *speechv1.Conversation) bool { return c.GetId() == id }) {
		t.Errorf("the server still lists the cancelled conversation %s", id)
	}
}

// readAloud verifies that a text read aloud reaches the speaker as the voice's clip and ends once the clip sounded.
func (r *voiceRig) readAloud(t *testing.T) {
	speaker := newLoudspeaker()
	s, err := r.c.ReadAloud(timed(t), "Reading aloud works.", SpeechOptions{Sink: speaker})
	if err != nil {
		t.Fatalf("ReadAloud failed: %v", err)
	}
	defer s.Close()
	clip := speaker.ended(t, 0, 1)[0]
	if clip.format.GetEncoding() != speechv1.Encoding_ENCODING_FILE || clip.format.GetContainer() != "wav" || len(clip.data) == 0 {
		t.Errorf("the speaker got a clip in %v with %d bytes, want the voice's WAV file", clip.format, len(clip.data))
	}
	speaker.sound(clip, clipLength)
	ended(t, s.Done(), "the reading")
	if err := s.Err(); err != nil {
		t.Errorf("the reading failed: %v", err)
	}
	if s.Played() != clipLength {
		t.Errorf("Played() = %s, want %s", s.Played(), clipLength)
	}
}

// wakeRefused verifies that a wake-word listener the server does not start, here because no wake-word engine can listen, is refused
// with the server's reason and opens no microphone.
func (r *voiceRig) wakeRefused(t *testing.T) {
	mic := newMicrophone()
	w, err := r.c.ListenForWake(timed(t), WakeOptions{Source: mic})
	if err == nil {
		w.Close()
		t.Fatal("ListenForWake started a listener on a server whose wake word cannot listen")
	}
	refusal, ok := errors.AsType[*WakeRefusal](err)
	if !ok || refusal.Arming.GetReason() == "" || refusal.Error() == "" {
		t.Fatalf("ListenForWake failed with %v, want *WakeRefusal with the server's reason", err)
	}
	if starts, _ := mic.opened(); starts != 0 {
		t.Errorf("the microphone was opened %d times for a refused listener", starts)
	}
}
